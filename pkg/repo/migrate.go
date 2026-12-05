package repo

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/odvcencio/graft/pkg/entity"
	"github.com/odvcencio/graft/pkg/object"
)

// MigrateOptions configures repository migration to RepositoryFormatVersion 2.
type MigrateOptions struct {
	DryRun bool
}

// MigrationReport summarizes the work performed (or planned under DryRun) by Migrate.
type MigrationReport struct {
	Path                string `json:"path"`
	DryRun              bool   `json:"dryRun"`
	Migrated            bool   `json:"migrated"`
	FromVersion         int    `json:"fromVersion"`
	ToVersion           int    `json:"toVersion"`
	ScannedCommits      int    `json:"scannedCommits"`
	ChunkBackedBlobs    int    `json:"chunkBackedBlobs"`
	DeduplicatedBlobs   int    `json:"deduplicatedBlobs"`
	ReclaimedBytes      int64  `json:"reclaimedBytes"`
	UpgradedIndexFiles  int    `json:"upgradedIndexFiles"`
}

// Migrate upgrades a v0 or v1 Graft repository to RepositoryFormatVersion 2:
//  1. Registers chunk-backed blob mappings (BlobHash -> EntityListHash) for all
//     verified historical tree entries without rewriting CommitHash/TreeHash.
//  2. Upgrades staged entries in .graft/index to enriched v2 chunk metadata.
//  3. Removes redundant loose raw TypeBlob files whose bytes are losslessly
//     reconstructible from persisted EntityListObj chunks.
//  4. Updates .graft/config to format version 2 (chunk_store + binary_index)
//     and rewrites .graft/index in binary GIDX v2 format.
func (r *Repo) Migrate(opts MigrateOptions) (*MigrationReport, error) {
	var out *MigrationReport
	err := r.withRepositoryLock("migrate", func() error {
		var migErr error
		out, migErr = r.migrateLocked(opts)
		return migErr
	})
	return out, err
}

func (r *Repo) migrateLocked(opts MigrateOptions) (*MigrationReport, error) {
	cfg, err := r.ReadRepositoryConfig()
	if err != nil {
		return nil, err
	}
	if cfg.RepositoryFormatVersion > RepositoryFormatVersion {
		return nil, fmt.Errorf("cannot downgrade repository format %d to %d", cfg.RepositoryFormatVersion, RepositoryFormatVersion)
	}

	report := &MigrationReport{
		Path:        r.repositoryConfigPath(),
		DryRun:      opts.DryRun,
		FromVersion: cfg.RepositoryFormatVersion,
		ToVersion:   RepositoryFormatVersion,
	}

	// 1. Collect all reachable commits from refs to discover historical (BlobHash, EntityListHash) pairs.
	refs, err := r.ListRefs("")
	if err != nil {
		return nil, fmt.Errorf("migrate: list refs: %w", err)
	}

	visitedCommits := make(map[object.Hash]struct{})
	visitedTrees := make(map[object.Hash]struct{})
	verifiedPairs := make(map[object.Hash]object.Hash) // BlobHash -> EntityListHash

	var walkTree func(treeHash object.Hash) error
	walkTree = func(treeHash object.Hash) error {
		if treeHash == "" {
			return nil
		}
		if _, seen := visitedTrees[treeHash]; seen {
			return nil
		}
		visitedTrees[treeHash] = struct{}{}

		tr, err := r.Store.ReadTree(treeHash)
		if err != nil {
			return nil // skip non-tree refs (e.g. coord blobs)
		}
		for _, e := range tr.Entries {
			if e.IsDir {
				if err := walkTree(e.SubtreeHash); err != nil {
					return err
				}
				continue
			}
			if e.BlobHash == "" || e.EntityListHash == "" {
				continue
			}
			if _, ok := verifiedPairs[e.BlobHash]; ok {
				continue
			}
			if r.canReconstructBlobFromEntityList(e.BlobHash, e.EntityListHash) {
				verifiedPairs[e.BlobHash] = e.EntityListHash
			}
		}
		return nil
	}

	commitStack := make([]object.Hash, 0, len(refs))
	for _, h := range refs {
		if h != "" {
			commitStack = append(commitStack, h)
		}
	}
	for len(commitStack) > 0 {
		ch := commitStack[len(commitStack)-1]
		commitStack = commitStack[:len(commitStack)-1]
		if _, seen := visitedCommits[ch]; seen {
			continue
		}
		objType, data, err := r.Store.Read(ch)
		if err != nil {
			continue
		}
		if objType == object.TypeTag {
			if tag, tagErr := object.UnmarshalTag(data); tagErr == nil && tag.TargetHash != "" {
				commitStack = append(commitStack, tag.TargetHash)
			}
			continue
		}
		if objType != object.TypeCommit {
			continue
		}
		visitedCommits[ch] = struct{}{}
		commit, err := object.UnmarshalCommit(data)
		if err != nil {
			continue
		}
		if err := walkTree(commit.TreeHash); err != nil {
			return nil, err
		}
		for _, p := range commit.Parents {
			if p != "" {
				commitStack = append(commitStack, p)
			}
		}
	}
	report.ScannedCommits = len(visitedCommits)

	// 2. Inspect and upgrade current staging entries (.graft/index).
	stg, err := r.ReadStaging()
	if err != nil {
		return nil, fmt.Errorf("migrate: read staging: %w", err)
	}

	if !opts.DryRun {
		r.Store.BeginChunkBlobBatch()
	}

	paths := make([]string, 0, len(stg.Entries))
	for p := range stg.Entries {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	for _, p := range paths {
		entry := stg.Entries[p]
		if entry == nil || entry.BlobHash == "" || entry.Mode == object.TreeModeModule {
			continue
		}
		if _, alreadyVerified := verifiedPairs[entry.BlobHash]; alreadyVerified {
			continue
		}
		if entry.EntityListHash != "" && r.canReconstructBlobFromEntityList(entry.BlobHash, entry.EntityListHash) {
			verifiedPairs[entry.BlobHash] = entry.EntityListHash
			continue
		}
		blob, err := r.Store.ReadBlob(entry.BlobHash)
		if err != nil || len(blob.Data) == 0 || isBinaryContent(blob.Data) {
			continue
		}
		el, extErr := entity.Extract(p, blob.Data)
		if extErr != nil || len(el.Entities) == 0 || !bytes.Equal(entity.Reconstruct(el), blob.Data) {
			continue
		}
		report.UpgradedIndexFiles++
		if opts.DryRun {
			verifiedPairs[entry.BlobHash] = "dry-run"
			continue
		}
		elHash, err := r.writeEntityListWithBlob(p, entry.BlobHash, el, true)
		if err != nil {
			_ = r.Store.EndChunkBlobBatch()
			return nil, fmt.Errorf("migrate staging %q: %w", p, err)
		}
		entry.EntityListHash = elHash
		verifiedPairs[entry.BlobHash] = elHash
	}

	if !opts.DryRun {
		realPairs := make(map[object.Hash]object.Hash, len(verifiedPairs))
		for bh, elh := range verifiedPairs {
			if elh != "" && elh != "dry-run" {
				realPairs[bh] = elh
			}
		}
		if err := r.Store.RegisterChunkBlobs(realPairs); err != nil {
			_ = r.Store.EndChunkBlobBatch()
			return nil, fmt.Errorf("migrate: register chunk blobs: %w", err)
		}
		if err := r.Store.EndChunkBlobBatch(); err != nil {
			return nil, fmt.Errorf("migrate: flush chunk blobs: %w", err)
		}
	}

	report.ChunkBackedBlobs = len(verifiedPairs)

	// 3. Deduplicate redundant loose raw TypeBlob files covered by verified EntityListObjs.
	sortedBlobs := make([]object.Hash, 0, len(verifiedPairs))
	for bh := range verifiedPairs {
		sortedBlobs = append(sortedBlobs, bh)
	}
	sort.Slice(sortedBlobs, func(i, j int) bool { return sortedBlobs[i] < sortedBlobs[j] })

	storeRoot := r.CommonDir
	if storeRoot == "" {
		storeRoot = r.GraftDir
	}
	for _, bh := range sortedBlobs {
		loosePath := filepath.Join(storeRoot, "objects", string(bh[:2]), string(bh[2:]))
		info, statErr := os.Stat(loosePath)
		if statErr != nil {
			continue
		}
		if !opts.DryRun {
			if !r.Store.HasChunkBackedBlob(bh) {
				continue
			}
			if rmErr := os.Remove(loosePath); rmErr != nil {
				continue
			}
		}
		report.DeduplicatedBlobs++
		report.ReclaimedBytes += info.Size()
	}

	if opts.DryRun {
		report.Migrated = cfg.RepositoryFormatVersion < RepositoryFormatVersion || report.DeduplicatedBlobs > 0 || report.UpgradedIndexFiles > 0
		return report, nil
	}

	// 4. Update .graft/config to format v2 and rewrite .graft/index.
	if cfg.CreatedAt == "" {
		cfg.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if cfg.CreatedBy == "" || cfg.CreatedBy == "legacy" {
		cfg.CreatedBy = repositoryConfigCreatedByDefault
	}
	if cfg.ObjectHash == "" {
		cfg.ObjectHash = DefaultRepositoryObjectHash
	}
	if cfg.Features == nil {
		cfg.Features = map[string]bool{}
	}
	cfg.SchemaVersion = RepositoryConfigSchemaVersion
	cfg.RepositoryFormatVersion = RepositoryFormatVersion
	cfg.Features["chunk_store"] = true
	cfg.Features["binary_index"] = true
	if _, ok := cfg.Features["coord_refs"]; !ok {
		cfg.Features["coord_refs"] = true
	}
	if _, ok := cfg.Features["lfs"]; !ok {
		cfg.Features["lfs"] = true
	}
	if _, ok := cfg.Features["modules"]; !ok {
		cfg.Features["modules"] = true
	}

	if err := r.WriteRepositoryConfig(cfg); err != nil {
		return nil, fmt.Errorf("migrate: write config: %w", err)
	}
	if len(stg.Entries) > 0 || fileExists(r.indexPath()) {
		if err := r.WriteStaging(stg); err != nil {
			return nil, fmt.Errorf("migrate: write staging: %w", err)
		}
	}

	integrity := r.VerifyIntegrity()
	if !integrity.OK {
		return nil, fmt.Errorf("migrate: post-migration integrity check failed (%d diagnostics)", len(integrity.Diagnostics))
	}

	report.Migrated = report.FromVersion < RepositoryFormatVersion || report.DeduplicatedBlobs > 0 || report.UpgradedIndexFiles > 0
	return report, nil
}

func (r *Repo) canReconstructBlobFromEntityList(blobHash, entityListHash object.Hash) bool {
	el, err := r.Store.ReadEntityList(entityListHash)
	if err != nil || len(el.EntityRefs) == 0 {
		return false
	}
	var buf bytes.Buffer
	for _, ref := range el.EntityRefs {
		ent, err := r.Store.ReadEntity(ref)
		if err != nil {
			return false
		}
		buf.Write(ent.Body)
	}
	return object.HashObject(object.TypeBlob, buf.Bytes()) == blobHash
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
