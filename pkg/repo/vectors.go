package repo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/odvcencio/graft/pkg/entity"
	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/tqindex"
)

const vectorsIndexFileName = "vectors.gtqv"

// VectorsIndexPath returns the path to the repository's GTQV chunk vector index.
func (r *Repo) VectorsIndexPath() string {
	base := r.CommonDir
	if base == "" {
		base = r.GraftDir
	}
	return filepath.Join(base, "objects", vectorsIndexFileName)
}

// OpenVectorIndex opens (or initializes in memory) the repository's GTQV index.
func (r *Repo) OpenVectorIndex() (*tqindex.Index, error) {
	return tqindex.Open(r.VectorsIndexPath())
}

// IndexTreeVectors incrementally embeds declaration chunks in treeHash into
// .graft/objects/vectors.gtqv. When parentTreeHash is non-empty, unchanged files
// are skipped and modified declarations are linked to their parent ChunkHash so
// TurboQuant encodes compact Delta-TQ lineage residuals with exact SemanticDrift.
func (r *Repo) IndexTreeVectors(ctx context.Context, treeHash, parentTreeHash object.Hash, emb tqindex.Embedder) (int, error) {
	if treeHash == "" {
		return 0, nil
	}
	if emb == nil {
		emb = tqindex.NewStructuralEmbedder()
	}
	idx, err := r.OpenVectorIndex()
	if err != nil {
		return 0, err
	}
	indexed, err := r.indexTreeVectorsInto(ctx, idx, treeHash, parentTreeHash, emb)
	if err != nil {
		return indexed, err
	}
	if err := idx.Save(); err != nil {
		return indexed, err
	}
	return indexed, nil
}

func (r *Repo) indexTreeVectorsInto(ctx context.Context, idx *tqindex.Index, treeHash, parentTreeHash object.Hash, emb tqindex.Embedder) (int, error) {
	entries, err := r.FlattenTree(treeHash)
	if err != nil {
		return 0, err
	}
	var parentMap map[string]TreeFileEntry
	if parentTreeHash != "" {
		if parentEntries, pErr := r.FlattenTree(parentTreeHash); pErr == nil {
			parentMap = indexByPath(parentEntries)
		}
	}

	indexed := 0
	for _, entry := range entries {
		if entry.BlobHash == "" || entry.Mode == object.TreeModeModule {
			continue
		}
		parentEntry, hadParent := parentMap[entry.Path]
		if hadParent && parentEntry.BlobHash == entry.BlobHash && parentEntry.EntityListHash == entry.EntityListHash {
			// File unchanged from parent tree; skip unless no entity is indexed yet.
			continue
		}
		el, chunkHashes, err := r.loadEntitiesAndChunkHashes(entry)
		if err != nil || el == nil || len(el.Entities) == 0 {
			continue
		}

		// Map parent identityKey -> parent chunk hash for Delta-TQ lineage links.
		var parentChunkByKey map[string]object.Hash
		if hadParent && (parentEntry.EntityListHash != "" || parentEntry.BlobHash != "") {
			if pel, pHashes, pErr := r.loadEntitiesAndChunkHashes(parentEntry); pErr == nil && pel != nil {
				parentChunkByKey = make(map[string]object.Hash, len(pel.Entities))
				for i := range pel.Entities {
					pe := &pel.Entities[i]
					if pe.Kind != entity.KindDeclaration {
						continue
					}
					if i < len(pHashes) && pHashes[i] != "" {
						parentChunkByKey[pe.IdentityKey()] = pHashes[i]
					}
				}
			}
		}

		for i := range el.Entities {
			ent := &el.Entities[i]
			if ent.Kind != entity.KindDeclaration || ent.Name == "" {
				continue
			}
			ch := chunkHashes[i]
			if ch == "" {
				continue
			}
			if idx.HasAtTier(ch, emb.Tier()) {
				continue
			}
			in := tqindex.ChunkInputFromEntity(entry.Path, ch, ent)
			if parentChunkByKey != nil {
				if pch, ok := parentChunkByKey[in.IdentityKey]; ok && pch != ch {
					in.ParentChunkHash = pch
				}
			}
			_, inserted, err := idx.UpsertChunk(ctx, in, emb)
			if err != nil {
				return indexed, err
			}
			if inserted {
				indexed++
			}
		}
	}
	return indexed, nil
}

// loadEntitiesAndChunkHashes loads the EntityList for a tree entry along with a
// deterministic object.Hash per entity (reusing persisted EntityRefs when available,
// or deriving the canonical EntityObj hash for legacy/unpersisted entries).
func (r *Repo) loadEntitiesAndChunkHashes(entry TreeFileEntry) (*entity.EntityList, []object.Hash, error) {
	el, _, err := r.ReadOrExtractEntityList(entry)
	if err != nil || el == nil {
		return nil, nil, err
	}
	hashes := make([]object.Hash, len(el.Entities))
	if entry.EntityListHash != "" {
		if elo, lErr := r.Store.ReadEntityList(entry.EntityListHash); lErr == nil && len(elo.EntityRefs) == len(el.Entities) {
			copy(hashes, elo.EntityRefs)
			return el, hashes, nil
		}
	}
	for i := range el.Entities {
		ent := &el.Entities[i]
		eObj := &object.EntityObj{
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
		hashes[i] = object.HashObject(object.TypeEntity, object.MarshalEntity(eObj))
	}
	return el, hashes, nil
}

// IndexHistoryVectors walks up to maxCommits reachable from startCommit in
// oldest-to-newest order so parent chunks are indexed before child chunks,
// populating Delta-TQ lineage residuals across commit history.
func (r *Repo) IndexHistoryVectors(ctx context.Context, startCommit object.Hash, maxCommits int, emb tqindex.Embedder) (int, int, error) {
	if startCommit == "" {
		return 0, 0, nil
	}
	if maxCommits <= 0 {
		maxCommits = 200
	}
	if emb == nil {
		emb = tqindex.NewStructuralEmbedder()
	}

	type commitNode struct {
		hash   object.Hash
		commit *object.CommitObj
	}
	var chain []commitNode
	cur := startCommit
	for len(chain) < maxCommits && cur != "" {
		c, err := r.Store.ReadCommit(cur)
		if err != nil {
			break
		}
		chain = append(chain, commitNode{hash: cur, commit: c})
		if len(c.Parents) == 0 {
			break
		}
		cur = c.Parents[0]
	}

	idx, err := r.OpenVectorIndex()
	if err != nil {
		return 0, 0, err
	}
	totalIndexed := 0
	// Walk oldest -> newest so parents exist in idx before children.
	for i := len(chain) - 1; i >= 0; i-- {
		node := chain[i]
		var parentTree object.Hash
		if len(node.commit.Parents) > 0 {
			if pc, pErr := r.Store.ReadCommit(node.commit.Parents[0]); pErr == nil {
				parentTree = pc.TreeHash
			}
		}
		n, err := r.indexTreeVectorsInto(ctx, idx, node.commit.TreeHash, parentTree, emb)
		if err != nil {
			return totalIndexed, len(chain), err
		}
		totalIndexed += n
	}
	if err := idx.Save(); err != nil {
		return totalIndexed, len(chain), err
	}
	return totalIndexed, len(chain), nil
}

// SemanticSearchOptions configures TurboQuant semantic chunk search.
type SemanticSearchOptions struct {
	TopK        int
	MinScore    float32
	UseFastScan bool
	History     bool
	MaxCommits  int
	PathPrefix  string
	DeclKind    string
	Embedder    tqindex.Embedder
}

// SemanticSearchResult holds one semantic search match bound to its chunk and
// optional historical commit context.
type SemanticSearchResult struct {
	ChunkHash     object.Hash `json:"chunk_hash"`
	Path          string      `json:"path"`
	IdentityKey   string      `json:"identity_key"`
	DeclKind      string      `json:"decl_kind,omitempty"`
	Signature     string      `json:"signature,omitempty"`
	Score         float32     `json:"score"`
	Tier          uint8       `json:"tier"`
	SemanticDrift float32     `json:"semantic_drift,omitempty"`
	CommitHash    object.Hash `json:"commit_hash,omitempty"`
	CommitMessage string      `json:"commit_message,omitempty"`
}

// SemanticSearch runs TurboQuant semantic retrieval over HEAD (or across commit
// history when opts.History is true), automatically backfilling missing chunks.
func (r *Repo) SemanticSearch(ctx context.Context, query string, opts SemanticSearchOptions) ([]SemanticSearchResult, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("semantic search: empty query")
	}
	headHash, err := r.ResolveRef("HEAD")
	if err != nil {
		return nil, fmt.Errorf("semantic search: resolve HEAD: %w", err)
	}
	emb := opts.Embedder
	if emb == nil {
		emb = tqindex.DefaultEmbedder()
	}

	idx, err := r.OpenVectorIndex()
	if err != nil {
		return nil, err
	}

	allowed := make(map[object.Hash]struct{})
	chunkCommit := make(map[object.Hash]object.Hash)
	commitMsg := make(map[object.Hash]string)

	if opts.History {
		maxCommits := opts.MaxCommits
		if maxCommits <= 0 {
			maxCommits = 200
		}
		type commitNode struct {
			hash   object.Hash
			commit *object.CommitObj
		}
		var chain []commitNode
		cur := headHash
		for len(chain) < maxCommits && cur != "" {
			c, cErr := r.Store.ReadCommit(cur)
			if cErr != nil {
				break
			}
			chain = append(chain, commitNode{hash: cur, commit: c})
			commitMsg[cur] = firstLine(c.Message)
			if len(c.Parents) == 0 {
				break
			}
			cur = c.Parents[0]
		}
		for i := len(chain) - 1; i >= 0; i-- {
			node := chain[i]
			var parentTree object.Hash
			if len(node.commit.Parents) > 0 {
				if pc, pErr := r.Store.ReadCommit(node.commit.Parents[0]); pErr == nil {
					parentTree = pc.TreeHash
				}
			}
			if _, err := r.indexTreeVectorsInto(ctx, idx, node.commit.TreeHash, parentTree, emb); err != nil {
				return nil, err
			}
			entries, _ := r.FlattenTree(node.commit.TreeHash)
			for _, e := range entries {
				el, hashes, lErr := r.loadEntitiesAndChunkHashes(e)
				if lErr != nil || el == nil {
					continue
				}
				for j, ent := range el.Entities {
					if ent.Kind != entity.KindDeclaration || hashes[j] == "" {
						continue
					}
					allowed[hashes[j]] = struct{}{}
					if _, exists := chunkCommit[hashes[j]]; !exists {
						chunkCommit[hashes[j]] = node.hash
					}
				}
			}
		}
	} else {
		headCommit, err := r.Store.ReadCommit(headHash)
		if err != nil {
			return nil, fmt.Errorf("semantic search: read HEAD commit: %w", err)
		}
		if _, err := r.indexTreeVectorsInto(ctx, idx, headCommit.TreeHash, "", emb); err != nil {
			return nil, err
		}
		entries, err := r.FlattenTree(headCommit.TreeHash)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			el, hashes, lErr := r.loadEntitiesAndChunkHashes(e)
			if lErr != nil || el == nil {
				continue
			}
			for j, ent := range el.Entities {
				if ent.Kind != entity.KindDeclaration || hashes[j] == "" {
					continue
				}
				allowed[hashes[j]] = struct{}{}
			}
		}
	}

	_ = idx.Save()

	hits, err := idx.Search(ctx, query, emb, tqindex.SearchOptions{
		TopK:        opts.TopK,
		MinScore:    opts.MinScore,
		UseFastScan: opts.UseFastScan,
		PathPrefix:  opts.PathPrefix,
		DeclKind:    opts.DeclKind,
		Allowed:     allowed,
	})
	if err != nil {
		return nil, err
	}

	results := make([]SemanticSearchResult, 0, len(hits))
	for _, h := range hits {
		res := SemanticSearchResult{
			ChunkHash:     h.ChunkHash,
			Path:          h.Path,
			IdentityKey:   h.IdentityKey,
			DeclKind:      h.DeclKind,
			Signature:     h.Signature,
			Score:         h.Score,
			Tier:          h.Tier,
			SemanticDrift: h.SemanticDrift,
		}
		if ch, ok := chunkCommit[h.ChunkHash]; ok {
			res.CommitHash = ch
			res.CommitMessage = commitMsg[ch]
		}
		results = append(results, res)
	}
	return results, nil
}

// SemanticDriftOptions configures commit history semantic drift inspection.
type SemanticDriftOptions struct {
	Limit      int
	MinDrift   float32
	EntityPath string
	EntityKey  string
	Embedder   tqindex.Embedder
}

// ChunkDriftDetail reports semantic drift for one modified chunk inside a commit.
type ChunkDriftDetail struct {
	Path          string  `json:"path"`
	IdentityKey   string  `json:"identity_key"`
	Name          string  `json:"name"`
	SemanticDrift float32 `json:"semantic_drift"`
	CosineSim     float32 `json:"cosine_sim"`
}

// SemanticDriftEntry summarizes semantic drift for a single commit.
type SemanticDriftEntry struct {
	Hash         object.Hash        `json:"hash"`
	Commit       *object.CommitObj  `json:"commit"`
	MaxDrift     float32            `json:"max_drift"`
	AvgDrift     float32            `json:"avg_drift"`
	MinCosine    float32            `json:"min_cosine"`
	ChangedCount int                `json:"changed_chunks"`
	TopChunks    []ChunkDriftDetail `json:"top_chunks,omitempty"`
}

// LogSemanticDrift walks commits starting at startCommit and reports per-commit
// TurboQuant semantic drift across changed declaration chunks.
func (r *Repo) LogSemanticDrift(ctx context.Context, startCommit object.Hash, opts SemanticDriftOptions) ([]SemanticDriftEntry, error) {
	if startCommit == "" {
		return nil, nil
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	emb := opts.Embedder
	if emb == nil {
		emb = tqindex.NewStructuralEmbedder()
	}

	idx, err := r.OpenVectorIndex()
	if err != nil {
		return nil, err
	}

	var out []SemanticDriftEntry
	cur := startCommit
	scanned := 0
	maxScan := limit * 4
	if maxScan < 200 {
		maxScan = 200
	}

	for cur != "" && len(out) < limit && scanned < maxScan {
		scanned++
		commit, err := r.Store.ReadCommit(cur)
		if err != nil {
			break
		}
		var parentTree object.Hash
		if len(commit.Parents) > 0 {
			if pc, pErr := r.Store.ReadCommit(commit.Parents[0]); pErr == nil {
				parentTree = pc.TreeHash
			}
		}

		details, err := r.computeCommitChunkDrift(ctx, idx, parentTree, commit.TreeHash, opts.EntityPath, opts.EntityKey, emb)
		if err != nil {
			return nil, err
		}

		var maxDrift, sumDrift float32
		minCos := float32(1.0)
		for _, d := range details {
			if d.SemanticDrift > maxDrift {
				maxDrift = d.SemanticDrift
			}
			sumDrift += d.SemanticDrift
			if d.CosineSim < minCos {
				minCos = d.CosineSim
			}
		}
		avgDrift := float32(0)
		if len(details) > 0 {
			avgDrift = sumDrift / float32(len(details))
		}
		if opts.MinDrift <= 0 || maxDrift >= opts.MinDrift {
			sort.Slice(details, func(i, j int) bool {
				if details[i].SemanticDrift == details[j].SemanticDrift {
					return details[i].Path < details[j].Path
				}
				return details[i].SemanticDrift > details[j].SemanticDrift
			})
			top := details
			if len(top) > 5 {
				top = top[:5]
			}
			out = append(out, SemanticDriftEntry{
				Hash:         cur,
				Commit:       commit,
				MaxDrift:     maxDrift,
				AvgDrift:     avgDrift,
				MinCosine:    minCos,
				ChangedCount: len(details),
				TopChunks:    top,
			})
		}

		if len(commit.Parents) == 0 {
			break
		}
		cur = commit.Parents[0]
	}

	_ = idx.Save()
	return out, nil
}

func (r *Repo) computeCommitChunkDrift(
	ctx context.Context,
	idx *tqindex.Index,
	parentTree, curTree object.Hash,
	filterPath, filterKey string,
	emb tqindex.Embedder,
) ([]ChunkDriftDetail, error) {
	curEntries, err := r.FlattenTree(curTree)
	if err != nil {
		return nil, err
	}
	var parentMap map[string]TreeFileEntry
	if parentTree != "" {
		if pe, pErr := r.FlattenTree(parentTree); pErr == nil {
			parentMap = indexByPath(pe)
		}
	}

	var details []ChunkDriftDetail
	for _, entry := range curEntries {
		if filterPath != "" && entry.Path != filterPath {
			continue
		}
		pEntry, hadParent := parentMap[entry.Path]
		if hadParent && pEntry.BlobHash == entry.BlobHash && pEntry.EntityListHash == entry.EntityListHash {
			continue
		}
		el, hashes, err := r.loadEntitiesAndChunkHashes(entry)
		if err != nil || el == nil {
			continue
		}

		parentByKey := make(map[string]struct {
			ent  *entity.Entity
			hash object.Hash
		})
		if hadParent {
			if pel, pHashes, pErr := r.loadEntitiesAndChunkHashes(pEntry); pErr == nil && pel != nil {
				for i := range pel.Entities {
					pe := &pel.Entities[i]
					if pe.Kind != entity.KindDeclaration {
						continue
					}
					parentByKey[pe.IdentityKey()] = struct {
						ent  *entity.Entity
						hash object.Hash
					}{ent: pe, hash: pHashes[i]}
				}
			}
		}

		for i := range el.Entities {
			ent := &el.Entities[i]
			if ent.Kind != entity.KindDeclaration || ent.Name == "" {
				continue
			}
			key := ent.IdentityKey()
			if filterKey != "" && key != filterKey && ent.Name != filterKey {
				continue
			}
			ch := hashes[i]
			if ch == "" {
				continue
			}
			pInfo, existed := parentByKey[key]
			if existed && pInfo.ent.BodyHash == ent.BodyHash {
				continue
			}

			var drift, cos float32
			if existed && pInfo.hash != "" {
				if _, _, err := idx.UpsertChunk(ctx, tqindex.ChunkInputFromEntity(entry.Path, pInfo.hash, pInfo.ent), emb); err != nil {
					return nil, err
				}
				in := tqindex.ChunkInputFromEntity(entry.Path, ch, ent)
				in.ParentChunkHash = pInfo.hash
				rec, _, err := idx.UpsertChunk(ctx, in, emb)
				if err != nil {
					return nil, err
				}
				if rec.ParentChunkHash == pInfo.hash && (rec.SemanticDrift > 0 || rec.CosineSim < 1.0) {
					drift = rec.SemanticDrift
					cos = rec.CosineSim
				} else {
					pVec, _ := emb.EmbedChunk(ctx, tqindex.ChunkInputFromEntity(entry.Path, pInfo.hash, pInfo.ent))
					cVec, _ := emb.EmbedChunk(ctx, in)
					drift, cos = tqindex.ComputeDrift(pVec, cVec)
				}
			} else {
				// Newly added declaration has maximal novelty drift = 1.0.
				_, _, _ = idx.UpsertChunk(ctx, tqindex.ChunkInputFromEntity(entry.Path, ch, ent), emb)
				drift = 1.0
				cos = 0.0
			}

			details = append(details, ChunkDriftDetail{
				Path:          entry.Path,
				IdentityKey:   key,
				Name:          ent.Name,
				SemanticDrift: drift,
				CosineSim:     cos,
			})
		}
	}
	return details, nil
}

// writePackVectorSidecar writes a .gtqv sidecar next to packFile containing
// TurboQuant vector records for the repository's indexed chunks.
func (r *Repo) writePackVectorSidecar(packFile string) error {
	if packFile == "" {
		return nil
	}
	idx, err := r.OpenVectorIndex()
	if err != nil || idx.Len() == 0 {
		return err
	}
	raw, err := idx.MarshalBinary()
	if err != nil {
		return err
	}
	base := r.CommonDir
	if base == "" {
		base = r.GraftDir
	}
	sidecarName := strings.TrimSuffix(packFile, ".pack") + ".gtqv"
	sidecarPath := filepath.Join(base, "objects", "pack", sidecarName)
	tmp, err := os.CreateTemp(filepath.Dir(sidecarPath), ".tmp-pack-*.gtqv")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, sidecarPath)
}

func (r *Repo) vectorIndexDiagnostics() []RepositoryDiagnostic {
	vecPath := r.VectorsIndexPath()
	if _, err := tqindex.VerifyFile(vecPath); err != nil {
		return []RepositoryDiagnostic{{
			Severity: DiagnosticError,
			Code:     "vector_index_corrupt",
			Message:  fmt.Sprintf("GTQV vector index invalid: %v", err),
			Path:     vecPath,
			Repair:   "remove .graft/objects/vectors.gtqv and re-run graft grep --semantic to rebuild",
		}}
	}
	return nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		return strings.TrimSpace(s[:idx])
	}
	return s
}
