package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/odvcencio/graft/pkg/entity"
	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/repo"
	"github.com/odvcencio/graft/pkg/tqindex"
	"github.com/spf13/cobra"
)

// JSONVectorPackSidecarStat describes one packfile .gtqv sidecar on disk.
type JSONVectorPackSidecarStat struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// JSONVectorsStatsOutput is the top-level JSON output for "graft vectors stats --json".
type JSONVectorsStatsOutput struct {
	SchemaVersion    int                         `json:"schemaVersion,omitempty"`
	Path             string                      `json:"path"`
	Exists           bool                        `json:"exists"`
	TotalChunks      int                         `json:"totalChunks"`
	Keyframes        int                         `json:"keyframes"`
	Deltas           int                         `json:"deltas"`
	Tier0Chunks      int                         `json:"tier0Chunks"`
	Tier1Chunks      int                         `json:"tier1Chunks"`
	IndexBytes       int64                       `json:"indexBytes"`
	PackSidecarCount int                         `json:"packSidecarCount"`
	PackSidecarBytes int64                       `json:"packSidecarBytes"`
	PackSidecars     []JSONVectorPackSidecarStat `json:"packSidecars,omitempty"`
}

// JSONVectorsIndexOutput is the top-level JSON output for "graft vectors index --json".
type JSONVectorsIndexOutput struct {
	SchemaVersion  int    `json:"schemaVersion,omitempty"`
	OK             bool   `json:"ok"`
	Path           string `json:"path"`
	Head           string `json:"head"`
	History        bool   `json:"history"`
	CommitsScanned int    `json:"commitsScanned"`
	IndexedChunks  int    `json:"indexedChunks"`
	TotalChunks    int    `json:"totalChunks"`
	Embedder       string `json:"embedder"`
	Tier           uint8  `json:"tier"`
	Neural         bool   `json:"neural"`
	FallbackUsed   bool   `json:"fallbackUsed,omitempty"`
	CacheHits      int    `json:"cacheHits"`
	CacheMisses    int    `json:"cacheMisses"`
}

// JSONVectorVerifyFile holds the GTQV verification result for one file on disk.
type JSONVectorVerifyFile struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	Exists  bool   `json:"exists"`
	Bytes   int64  `json:"bytes"`
	Records int    `json:"records"`
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
}

// JSONVectorsVerifyOutput is the top-level JSON output for "graft vectors verify --json".
type JSONVectorsVerifyOutput struct {
	SchemaVersion int                    `json:"schemaVersion,omitempty"`
	OK            bool                   `json:"ok"`
	CheckedFiles  int                    `json:"checkedFiles"`
	FailedFiles   int                    `json:"failedFiles"`
	TotalRecords  int                    `json:"totalRecords"`
	Files         []JSONVectorVerifyFile `json:"files"`
}

func newVectorsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "vectors",
		Short: "Inspect, backfill, and verify the TurboQuant GTQV semantic vector index",
	}

	cmd.AddCommand(newVectorsStatsCmd())
	cmd.AddCommand(newVectorsIndexCmd())
	cmd.AddCommand(newVectorsVerifyCmd())
	return cmd
}

func newVectorsStatsCmd() *cobra.Command {
	var jsonFlag bool

	cmd := &cobra.Command{
		Use:   "stats",
		Short: "Show statistics for the repository GTQV vector index and pack sidecars",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := openRepoForCommand(cmd, ".")
			if err != nil {
				return err
			}
			stats, err := collectVectorStats(r)
			if err != nil {
				return err
			}
			if jsonFlag {
				return writeJSON(cmd.OutOrStdout(), stats)
			}

			out := cmd.OutOrStdout()
			status := "not created"
			if stats.Exists {
				status = "exists"
			}
			fmt.Fprintf(out, "GTQV vector index: %s (%s)\n", stats.Path, status)
			fmt.Fprintf(out, "  total chunks:    %d\n", stats.TotalChunks)
			fmt.Fprintf(out, "  keyframes:       %d\n", stats.Keyframes)
			fmt.Fprintf(out, "  delta-tq:        %d\n", stats.Deltas)
			fmt.Fprintf(out, "  tier-0 (AST):    %d\n", stats.Tier0Chunks)
			fmt.Fprintf(out, "  tier-1 (neural): %d\n", stats.Tier1Chunks)
			fmt.Fprintf(out, "  index bytes:     %d\n", stats.IndexBytes)
			fmt.Fprintf(out, "  pack sidecars:   %d (%d bytes)\n", stats.PackSidecarCount, stats.PackSidecarBytes)
			return nil
		},
	}

	cmd.Flags().BoolVar(&jsonFlag, "json", false, "output in JSON format")
	return cmd
}

func newVectorsIndexCmd() *cobra.Command {
	var (
		history     bool
		maxCommits  int
		neural      bool
		fallback    bool
		jsonFlag    bool
		batchSize   int
		concurrency int
	)

	cmd := &cobra.Command{
		Use:   "index",
		Short: "Incrementally backfill TurboQuant chunk vectors for HEAD or commit history",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if maxCommits < 0 {
				return usageError(cmd, fmt.Errorf("--max-commits must be non-negative, got %d", maxCommits))
			}
			if batchSize <= 0 || concurrency <= 0 {
				return usageError(cmd, fmt.Errorf("--batch-size and --concurrency must be positive"))
			}

			r, err := openRepoForCommand(cmd, ".")
			if err != nil {
				return err
			}
			headHash, err := r.ResolveRef("HEAD")
			if err != nil {
				return fmt.Errorf("vectors index: resolve HEAD: %w", err)
			}

			emb, fallbackUsed, err := resolveVectorsEmbedder(neural, fallback)
			if err != nil {
				return err
			}

			idx, err := r.OpenVectorIndex()
			if err != nil {
				return err
			}
			cachePath := filepath.Join(filepath.Dir(r.VectorsIndexPath()), "embed_cache.json")
			cache, err := tqindex.OpenEmbeddingCache(cachePath)
			if err != nil {
				return err
			}
			emb = cache.WrapEmbedder(emb)
			commits, err := vectorCommits(r, headHash, history, maxCommits)
			if err != nil {
				return fmt.Errorf("vectors index: %w", err)
			}
			indexed, indexErr := indexVectorCommits(cmd.Context(), r, idx, commits, emb, batchSize, concurrency)
			// Keep successful embeddings available for retries even if a batch failed.
			if err := errors.Join(indexErr, cache.Save()); err != nil {
				return fmt.Errorf("vectors index: %w", err)
			}
			if err := idx.Save(); err != nil {
				return fmt.Errorf("vectors index: %w", err)
			}

			// Detect runtime circuit-breaker degradation on FallbackEmbedder.
			if fb, ok := emb.(*tqindex.FallbackEmbedder); ok && fb.Tier() == tqindex.TierStructural {
				fallbackUsed = true
			}

			cacheHits, cacheMisses := cache.Stats()
			commitsScanned := len(commits)
			result := JSONVectorsIndexOutput{
				OK:             true,
				Path:           r.VectorsIndexPath(),
				Head:           string(headHash),
				History:        history,
				CommitsScanned: commitsScanned,
				IndexedChunks:  indexed,
				TotalChunks:    idx.Len(),
				Embedder:       emb.Name(),
				Tier:           emb.Tier(),
				Neural:         neural,
				FallbackUsed:   fallbackUsed,
				CacheHits:      cacheHits,
				CacheMisses:    cacheMisses,
			}

			if jsonFlag {
				return writeJSON(cmd.OutOrStdout(), result)
			}

			out := cmd.OutOrStdout()
			mode := "HEAD"
			if history {
				mode = fmt.Sprintf("history (%d commit(s))", commitsScanned)
			}
			fmt.Fprintf(out, "indexed %d new chunk vector(s) across %s (%d total in %s)\n",
				result.IndexedChunks, mode, result.TotalChunks, result.Path)
			fmt.Fprintf(out, "  embedder: %s (tier-%d)\n", result.Embedder, result.Tier)
			fmt.Fprintf(out, "  embedding cache: %d hit(s), %d miss(es)\n", cacheHits, cacheMisses)
			if result.FallbackUsed {
				fmt.Fprintf(out, "  note: neural embedder unavailable; fell back to Tier-0 structural embeddings\n")
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&history, "history", false, "walk commit history from HEAD to backfill historical chunks and Delta-TQ lineage")
	cmd.Flags().IntVar(&maxCommits, "max-commits", 200, "maximum number of commits to walk with --history")
	cmd.Flags().BoolVar(&neural, "neural", false, "use Tier-1 neural HTTP embedder configured by GRAFT_EMBEDDING_URL")
	cmd.Flags().BoolVar(&fallback, "fallback", false, "when used with --neural, fall back to Tier-0 structural embeddings if GRAFT_EMBEDDING_URL is unset or fails")
	cmd.Flags().IntVar(&batchSize, "batch-size", 64, "maximum number of chunks to process per batch")
	cmd.Flags().IntVar(&concurrency, "concurrency", 4, "maximum number of concurrent embedding workers")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "output in JSON format")
	return cmd
}

type vectorCommit struct {
	hash object.Hash
	*object.CommitObj
}

func vectorCommits(r *repo.Repo, head object.Hash, history bool, limit int) ([]vectorCommit, error) {
	if !history {
		limit = 1
	} else if limit <= 0 {
		limit = 200
	}
	var commits []vectorCommit
	for head != "" && len(commits) < limit {
		commit, err := r.Store.ReadCommit(head)
		if err != nil {
			if len(commits) == 0 {
				return nil, fmt.Errorf("read HEAD commit: %w", err)
			}
			break
		}
		commits = append(commits, vectorCommit{hash: head, CommitObj: commit})
		if len(commit.Parents) == 0 {
			break
		}
		head = commit.Parents[0]
	}
	slices.Reverse(commits)
	return commits, nil
}

func (c vectorCommit) parentTree(r *repo.Repo) object.Hash {
	if len(c.Parents) > 0 {
		if parent, err := r.Store.ReadCommit(c.Parents[0]); err == nil {
			return parent.TreeHash
		}
	}
	return ""
}

func indexVectorCommits(ctx context.Context, r *repo.Repo, idx *tqindex.Index, commits []vectorCommit, emb tqindex.Embedder, batchSize, concurrency int) (int, error) {
	var indexed int
	var batch []tqindex.ChunkInput
	flush := func() error {
		n, err := idx.UpsertChunkBatch(ctx, batch, emb, concurrency)
		indexed += n
		batch = batch[:0]
		return err
	}
	for i, commit := range commits {
		err := walkVectorTree(ctx, r, commit.TreeHash, commit.parentTree(r), i > 0, func(in tqindex.ChunkInput) error {
			if !idx.HasAtTier(in.ChunkHash, emb.Tier()) {
				batch = append(batch, in)
				if len(batch) == batchSize {
					return flush()
				}
			}
			return nil
		})
		if err != nil {
			return indexed, err
		}
		if err := flush(); err != nil {
			return indexed, err
		}
	}
	return indexed, nil
}

// walkVectorTree visits every declaration on the first commit, then only
// changed files on later commits. The parent tree supplies Delta-TQ lineage.
func walkVectorTree(ctx context.Context, r *repo.Repo, tree, parentTree object.Hash, skipUnchanged bool, visit func(tqindex.ChunkInput) error) error {
	entries, err := r.FlattenTree(tree)
	if err != nil {
		return err
	}
	parents := make(map[string]repo.TreeFileEntry)
	if parentTree != "" {
		if parentEntries, err := r.FlattenTree(parentTree); err == nil {
			for _, entry := range parentEntries {
				parents[entry.Path] = entry
			}
		}
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.BlobHash == "" || entry.Mode == object.TreeModeModule {
			continue
		}
		parent := parents[entry.Path]
		unchanged := parent.BlobHash == entry.BlobHash && parent.EntityListHash == entry.EntityListHash
		if skipUnchanged && unchanged {
			continue
		}
		chunks := vectorChunksForEntry(r, entry)
		parentByKey := make(map[string]object.Hash)
		if len(chunks) > 0 && parent.BlobHash != "" && !unchanged {
			for _, in := range vectorChunksForEntry(r, parent) {
				parentByKey[in.IdentityKey] = in.ChunkHash
			}
		}
		for _, in := range chunks {
			if hash := parentByKey[in.IdentityKey]; hash != in.ChunkHash {
				in.ParentChunkHash = hash
			}
			if err := visit(in); err != nil {
				return err
			}
		}
	}
	return nil
}

// Use the same chunk identities as the repository vector index, including
// full bodies for declarations split into subchunks in the stored entity list.
func vectorChunksForEntry(r *repo.Repo, entry repo.TreeFileEntry) []tqindex.ChunkInput {
	el, _, err := r.ReadOrExtractEntityList(entry)
	if err != nil || el == nil {
		return nil
	}
	collapsed := entity.CollapseSubChunks(el, nil)
	var refs []object.Hash
	if entry.EntityListHash != "" && len(collapsed.Entities) == len(el.Entities) {
		if list, err := r.Store.ReadEntityList(entry.EntityListHash); err == nil && len(list.EntityRefs) == len(collapsed.Entities) {
			refs = list.EntityRefs
		}
	}
	var chunks []tqindex.ChunkInput
	for i := range collapsed.Entities {
		ent := &collapsed.Entities[i]
		if ent.Kind != entity.KindDeclaration || ent.IsSubChunk() || ent.Name == "" {
			continue
		}
		var hash object.Hash
		if refs != nil {
			hash = refs[i]
		} else {
			obj := &object.EntityObj{
				Kind:          ent.Kind.String(),
				DeclKind:      ent.DeclKind,
				Name:          ent.Name,
				Receiver:      ent.Receiver,
				Body:          ent.Body,
				BodyHash:      object.Hash(ent.BodyHash),
				SignatureHash: ent.SignatureHash,
				SkeletonHash:  ent.SkeletonHash,
				IdentityKey:   ent.IdentityKey(),
				Ordinal:       ent.Ordinal,
				Signature:     ent.Signature,
				StartLine:     ent.StartLine,
				EndLine:       ent.EndLine,
				ParentKey:     ent.ParentKey,
				SubChunkKind:  ent.SubChunkKind,
				SubChunkLabel: ent.SubChunkLabel,
			}
			hash = object.HashObject(object.TypeEntity, object.MarshalEntity(obj))
		}
		if hash != "" {
			chunks = append(chunks, tqindex.ChunkInputFromEntity(entry.Path, hash, ent))
		}
	}
	return chunks
}

func newVectorsVerifyCmd() *cobra.Command {
	var jsonFlag bool

	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Verify GTQV checksums, quantizer bounds, and delta chains for vectors.gtqv and pack sidecars",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := openRepoForCommand(cmd, ".")
			if err != nil {
				return err
			}

			report := verifyVectorFiles(r)
			if jsonFlag {
				if err := writeJSON(cmd.OutOrStdout(), report); err != nil {
					return err
				}
				if !report.OK {
					return verificationFailureError(fmt.Errorf("vectors verify: %d GTQV file(s) failed verification", report.FailedFiles))
				}
				return nil
			}

			out := cmd.OutOrStdout()
			for _, f := range report.Files {
				if !f.OK {
					fmt.Fprintf(out, "FAIL [%s] %s: %s\n", f.Kind, f.Path, f.Error)
					continue
				}
				if !f.Exists {
					fmt.Fprintf(out, "ok   [%s] %s (not present)\n", f.Kind, f.Path)
					continue
				}
				fmt.Fprintf(out, "ok   [%s] %s (%d record(s), %d bytes)\n", f.Kind, f.Path, f.Records, f.Bytes)
			}
			if !report.OK {
				return verificationFailureError(fmt.Errorf("vectors verify: %d GTQV file(s) failed verification", report.FailedFiles))
			}
			fmt.Fprintf(out, "verified %d GTQV file(s), %d total record(s)\n", report.CheckedFiles, report.TotalRecords)
			return nil
		},
	}

	cmd.Flags().BoolVar(&jsonFlag, "json", false, "output in JSON format")
	return cmd
}

func resolveVectorsEmbedder(neural, fallback bool) (tqindex.Embedder, bool, error) {
	if !neural {
		return tqindex.NewStructuralEmbedder(), false, nil
	}
	httpEmb, err := tqindex.NewHTTPEmbedderFromEnv()
	if err != nil {
		if !fallback {
			return nil, false, fmt.Errorf("vectors index --neural: %w", err)
		}
		return tqindex.NewStructuralEmbedder(), true, nil
	}
	if httpEmb == nil {
		if !fallback {
			return nil, false, fmt.Errorf("vectors index --neural: GRAFT_EMBEDDING_URL is not set (set GRAFT_EMBEDDING_URL or pass --fallback for Tier-0 structural embeddings)")
		}
		return tqindex.NewStructuralEmbedder(), true, nil
	}
	if fallback {
		return &tqindex.FallbackEmbedder{
			Primary:   httpEmb,
			Secondary: tqindex.NewStructuralEmbedder(),
		}, false, nil
	}
	return httpEmb, false, nil
}

func vectorPackDir(r *repo.Repo) string {
	base := r.CommonDir
	if base == "" {
		base = r.GraftDir
	}
	return filepath.Join(base, "objects", "pack")
}

func listPackGTQVSidecars(r *repo.Repo) []JSONVectorPackSidecarStat {
	packDir := vectorPackDir(r)
	entries, err := os.ReadDir(packDir)
	if err != nil {
		return nil
	}
	var sidecars []JSONVectorPackSidecarStat
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".gtqv") || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		p := filepath.Join(packDir, e.Name())
		var size int64
		if info, infoErr := e.Info(); infoErr == nil {
			size = info.Size()
		}
		sidecars = append(sidecars, JSONVectorPackSidecarStat{
			Name:  e.Name(),
			Path:  p,
			Bytes: size,
		})
	}
	sort.Slice(sidecars, func(i, j int) bool {
		return sidecars[i].Name < sidecars[j].Name
	})
	return sidecars
}

func collectVectorStats(r *repo.Repo) (JSONVectorsStatsOutput, error) {
	vecPath := r.VectorsIndexPath()
	stats := JSONVectorsStatsOutput{
		Path: vecPath,
	}

	if info, err := os.Stat(vecPath); err == nil {
		stats.Exists = true
		stats.IndexBytes = info.Size()
		raw, readErr := os.ReadFile(vecPath)
		if readErr != nil {
			return stats, fmt.Errorf("vectors stats: read %s: %w", vecPath, readErr)
		}
		_, recs, parseErr := tqindex.UnmarshalGTQV(raw)
		if parseErr != nil {
			return stats, fmt.Errorf("vectors stats: parse %s: %w (run `graft vectors verify` for details)", vecPath, parseErr)
		}
		stats.TotalChunks = len(recs)
		for _, rec := range recs {
			if rec.IsDelta {
				stats.Deltas++
			} else {
				stats.Keyframes++
			}
			switch rec.Tier {
			case tqindex.TierStructural:
				stats.Tier0Chunks++
			case tqindex.TierNeural:
				stats.Tier1Chunks++
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return stats, fmt.Errorf("vectors stats: stat %s: %w", vecPath, err)
	}

	sidecars := listPackGTQVSidecars(r)
	stats.PackSidecarCount = len(sidecars)
	for _, sc := range sidecars {
		stats.PackSidecarBytes += sc.Bytes
	}
	if len(sidecars) > 0 {
		stats.PackSidecars = sidecars
	}
	return stats, nil
}

func verifyVectorFiles(r *repo.Repo) JSONVectorsVerifyOutput {
	vecPath := r.VectorsIndexPath()
	report := JSONVectorsVerifyOutput{
		OK:    true,
		Files: make([]JSONVectorVerifyFile, 0, 1),
	}

	checkFile := func(kind, name, path string) {
		entry := JSONVectorVerifyFile{
			Kind: kind,
			Name: name,
			Path: path,
			OK:   true,
		}
		if info, err := os.Stat(path); err == nil {
			entry.Exists = true
			entry.Bytes = info.Size()
		} else if !errors.Is(err, os.ErrNotExist) {
			entry.OK = false
			entry.Error = err.Error()
		}
		if entry.OK {
			records, err := tqindex.VerifyFile(path)
			if err != nil {
				entry.OK = false
				entry.Error = err.Error()
			} else {
				entry.Records = records
				report.TotalRecords += records
			}
		}
		report.CheckedFiles++
		if !entry.OK {
			report.OK = false
			report.FailedFiles++
		}
		report.Files = append(report.Files, entry)
	}

	checkFile("index", filepath.Base(vecPath), vecPath)
	for _, sc := range listPackGTQVSidecars(r) {
		checkFile("pack_sidecar", sc.Name, sc.Path)
	}
	return report
}
