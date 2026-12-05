package repo

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/odvcencio/graft/pkg/entity"
	"github.com/odvcencio/graft/pkg/merge"
	"github.com/odvcencio/graft/pkg/object"
)

// CherryPickEntityResult captures the outcome of an entity-scoped cherry-pick.
type CherryPickEntityResult struct {
	Path         string
	EntityKey    string
	TargetCommit object.Hash
	CommitHash   object.Hash
	Message      string
}

type cherryPickFileState struct {
	entry  TreeFileEntry
	data   []byte
	exists bool
	mode   string
}

// CherryPickEntity applies only the selected entity delta from target commit
// (first-parent diff target^..target) onto current HEAD via a structural
// three-way merge.
func (r *Repo) CherryPickEntity(selector string, targetHash object.Hash) (*CherryPickEntityResult, error) {
	targetHash = object.Hash(strings.TrimSpace(string(targetHash)))
	if targetHash == "" {
		return nil, fmt.Errorf("cherry-pick entity: target commit is required")
	}

	pathSpec, entityKey, err := parseEntitySelector(selector)
	if err != nil {
		return nil, err
	}

	relPath, err := r.repoRelPath(pathSpec)
	if err != nil {
		return nil, fmt.Errorf("cherry-pick entity: resolve path %q: %w", pathSpec, err)
	}
	relPath = filepath.ToSlash(filepath.Clean(relPath))
	if relPath == "." || strings.TrimSpace(relPath) == "" {
		return nil, fmt.Errorf("cherry-pick entity: path is required in selector %q", selector)
	}
	if isOutsideRepo(relPath) {
		return nil, fmt.Errorf("cherry-pick entity: path %q is outside repository", pathSpec)
	}
	selectorLabel := relPath + "::" + entityKey

	targetCommit, err := r.Store.ReadCommit(targetHash)
	if err != nil {
		return nil, fmt.Errorf("cherry-pick entity: read target commit %s: %w", targetHash, err)
	}
	if len(targetCommit.Parents) == 0 {
		return nil, fmt.Errorf("cherry-pick entity: commit %s has no parent; cannot derive delta", targetHash)
	}

	parentHash := targetCommit.Parents[0]
	parentCommit, err := r.Store.ReadCommit(parentHash)
	if err != nil {
		return nil, fmt.Errorf("cherry-pick entity: read parent commit %s: %w", parentHash, err)
	}

	headHash, err := r.ResolveRef("HEAD")
	if err != nil {
		return nil, fmt.Errorf("cherry-pick entity: resolve HEAD: %w", err)
	}
	headCommit, err := r.Store.ReadCommit(headHash)
	if err != nil {
		return nil, fmt.Errorf("cherry-pick entity: read HEAD commit %s: %w", headHash, err)
	}

	baseState, err := r.fileStateAtCommit(parentHash, parentCommit, relPath)
	if err != nil {
		return nil, err
	}
	targetState, err := r.fileStateAtCommit(targetHash, targetCommit, relPath)
	if err != nil {
		return nil, err
	}
	oursState, err := r.fileStateAtCommit(headHash, headCommit, relPath)
	if err != nil {
		return nil, err
	}
	if !oursState.exists {
		return nil, fmt.Errorf("cherry-pick entity: path %q does not exist at HEAD", relPath)
	}

	theirsData, theirsEL, baseEL, err := r.buildSelectedEntityDeltaFile(relPath, selectorLabel, entityKey, baseState, targetState)
	if err != nil {
		return nil, err
	}

	oursEL, err := r.extractCherryPickStateList(relPath, oursState)
	if err != nil {
		return nil, fmt.Errorf("cherry-pick entity: HEAD %w", err)
	}

	mergeResult, err := merge.MergeEntityLists(relPath, baseState.data, oursState.data, theirsData, baseEL, oursEL, theirsEL)
	if err != nil {
		return nil, fmt.Errorf("cherry-pick entity: merge %q: %w", selectorLabel, err)
	}
	if mergeResult.HasConflicts {
		return nil, fmt.Errorf(
			"cherry-pick entity: conflict applying %q from %s onto HEAD %s",
			selectorLabel,
			targetHash,
			headHash,
		)
	}
	if bytes.Equal(mergeResult.Merged, oursState.data) {
		return nil, fmt.Errorf("cherry-pick entity: no changes to apply for %q", selectorLabel)
	}

	absPath := filepath.Join(r.RootDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		return nil, fmt.Errorf("cherry-pick entity: mkdir %q: %w", filepath.Dir(absPath), err)
	}
	if err := os.WriteFile(absPath, mergeResult.Merged, filePermFromMode(oursState.mode)); err != nil {
		return nil, fmt.Errorf("cherry-pick entity: write %q: %w", relPath, err)
	}

	if err := r.Add([]string{relPath}); err != nil {
		return nil, fmt.Errorf("cherry-pick entity: stage %q: %w", relPath, err)
	}

	author := strings.TrimSpace(targetCommit.Author)
	if author == "" {
		author = "graft-cherry-pick"
	}

	message := fmt.Sprintf("cherry-pick %s --entity %s", shortHash(targetHash), selectorLabel)
	commitHash, err := r.Commit(message, author)
	if err != nil {
		return nil, fmt.Errorf("cherry-pick entity: commit: %w", err)
	}

	return &CherryPickEntityResult{
		Path:         relPath,
		EntityKey:    entityKey,
		TargetCommit: targetHash,
		CommitHash:   commitHash,
		Message:      message,
	}, nil
}

func (r *Repo) fileStateAtCommit(commitHash object.Hash, commit *object.CommitObj, relPath string) (cherryPickFileState, error) {
	if commit == nil {
		return cherryPickFileState{}, nil
	}

	entry, found, err := r.treeEntryAtPath(commit.TreeHash, relPath)
	if err != nil {
		return cherryPickFileState{}, fmt.Errorf("cherry-pick entity: read %q at commit %s: %w", relPath, commitHash, err)
	}
	if !found {
		return cherryPickFileState{
			data:   nil,
			exists: false,
			mode:   object.TreeModeFile,
		}, nil
	}

	fileEntry := TreeFileEntry{
		Path:           relPath,
		BlobHash:       entry.BlobHash,
		EntityListHash: entry.EntityListHash,
		Mode:           entry.Mode,
	}
	if persisted, ok, pErr := r.ReadPersistedEntityList(fileEntry); pErr == nil && ok {
		return cherryPickFileState{
			entry:  fileEntry,
			data:   persisted.Source,
			exists: true,
			mode:   normalizeFileMode(entry.Mode),
		}, nil
	}

	blob, err := r.Store.ReadBlob(entry.BlobHash)
	if err != nil {
		return cherryPickFileState{}, fmt.Errorf("cherry-pick entity: read blob %s (%s): %w", entry.BlobHash, relPath, err)
	}

	return cherryPickFileState{
		entry:  fileEntry,
		data:   blob.Data,
		exists: true,
		mode:   normalizeFileMode(entry.Mode),
	}, nil
}

func (r *Repo) buildSelectedEntityDeltaFile(
	path, selectorLabel, entityKey string,
	baseState, targetState cherryPickFileState,
) ([]byte, *entity.EntityList, *entity.EntityList, error) {
	baseList, _, err := r.extractEntityListAndMap(path, baseState)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("cherry-pick entity: parent %w", err)
	}
	targetList, _, err := r.extractEntityListAndMap(path, targetState)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("cherry-pick entity: target %w", err)
	}
	// When selecting a parent declaration, collapse any sub-chunks under entityKey
	// on both parent and target so the full declaration body is cherry-picked.
	collapseKeys := map[string]bool{entityKey: true}
	baseList = entity.CollapseSubChunks(baseList, collapseKeys)
	targetList = entity.CollapseSubChunks(targetList, collapseKeys)
	baseMap := entity.BuildEntityMap(baseList)
	targetMap := entity.BuildEntityMap(targetList)

	baseEnt, inBase := baseMap[entityKey]
	targetEnt, inTarget := targetMap[entityKey]

	if !inBase && !inTarget {
		return nil, nil, nil, fmt.Errorf("%w: %s (not found in target commit or its parent)", ErrEntityNotFound, selectorLabel)
	}
	if !inBase && inTarget {
		return nil, nil, nil, fmt.Errorf("cherry-pick entity: %q was added in target commit; additions are ambiguous", selectorLabel)
	}
	if inBase && inTarget && baseEnt.BodyHash == targetEnt.BodyHash {
		return nil, nil, nil, fmt.Errorf("cherry-pick entity: target commit does not change %q", selectorLabel)
	}

	rebased := &entity.EntityList{
		Language: baseList.Language,
		Path:     baseList.Path,
		Entities: make([]entity.Entity, 0, len(baseList.Entities)),
	}

	applied := false
	for i := range baseList.Entities {
		ent := baseList.Entities[i]
		if ent.IdentityKey() != entityKey {
			rebased.Entities = append(rebased.Entities, ent)
			continue
		}
		applied = true
		if !inTarget {
			continue
		}

		updated := ent
		updated.Body = append([]byte(nil), targetEnt.Body...)
		updated.Signature = targetEnt.Signature
		updated.ComputeHash()
		rebased.Entities = append(rebased.Entities, updated)
	}
	if !applied {
		return nil, nil, nil, fmt.Errorf("cherry-pick entity: %q is ambiguous in parent commit", selectorLabel)
	}

	reconstructed := entity.Reconstruct(rebased)
	rebased.Source = reconstructed
	return reconstructed, rebased, baseList, nil
}

func (r *Repo) extractCherryPickStateList(path string, state cherryPickFileState) (*entity.EntityList, error) {
	el, _, err := r.extractEntityListAndMap(path, state)
	return el, err
}

func (r *Repo) extractEntityListAndMap(path string, state cherryPickFileState) (*entity.EntityList, map[string]*entity.Entity, error) {
	if !state.exists {
		return &entity.EntityList{Path: path}, map[string]*entity.Entity{}, nil
	}
	if persisted, ok, err := r.ReadPersistedEntityList(state.entry); err == nil && ok {
		return persisted, entity.BuildEntityMap(persisted), nil
	}

	el, err := entity.Extract(path, state.data)
	if err != nil {
		return nil, nil, fmt.Errorf("extract entities from %q: %w", path, err)
	}
	return el, entity.BuildEntityMap(el), nil
}
