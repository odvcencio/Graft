package repo

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/odvcencio/graft/pkg/entity"
	"github.com/odvcencio/graft/pkg/object"
)

var (
	// ErrInvalidEntitySelector indicates a malformed selector. Selectors must
	// be in the form "<path::entity_key>".
	ErrInvalidEntitySelector = errors.New("invalid entity selector")
	// ErrEntityNotFound indicates that the selected entity could not be
	// attributed in the scanned history.
	ErrEntityNotFound = errors.New("entity not found")
)

// EntityBlame holds attribution details for a selected entity.
type EntityBlame struct {
	Path       string
	EntityKey  string
	Author     string
	CommitHash object.Hash
	Message    string
}

// BlameEntity returns the most recent commit on the current first-parent
// history where the selected entity changed relative to its parent.
//
// selector format: "<path::entity_key>".
func (r *Repo) BlameEntity(selector string, limit int) (*EntityBlame, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("blame: limit must be greater than 0")
	}

	pathSpec, entityKey, err := parseEntitySelector(selector)
	if err != nil {
		return nil, err
	}

	relPath, err := r.repoRelPath(pathSpec)
	if err != nil {
		return nil, fmt.Errorf("blame: resolve path %q: %w", pathSpec, err)
	}
	relPath = filepath.ToSlash(filepath.Clean(relPath))
	if relPath == "." || strings.TrimSpace(relPath) == "" {
		return nil, fmt.Errorf("blame: path is required in selector %q", selector)
	}
	if isOutsideRepo(relPath) {
		return nil, fmt.Errorf("blame: path %q is outside repository", pathSpec)
	}

	headHash, err := r.ResolveRef("HEAD")
	if err != nil {
		return nil, fmt.Errorf("blame: cannot resolve HEAD: %w", err)
	}

	shallow, _ := r.ShallowState()

	currentHash := headHash
	scanned := 0
	sawEntity := false
	locator := entityLocator{Path: relPath, Key: entityKey}

	for currentHash != "" && scanned < limit {
		scanned++

		commit, err := r.Store.ReadCommit(currentHash)
		if err != nil {
			return nil, fmt.Errorf("blame: read commit %s: %w", currentHash, err)
		}

		currentEntries, err := r.treeEntriesByPath(commit.TreeHash)
		if err != nil {
			return nil, fmt.Errorf("blame: %w", err)
		}

		currentCache := newCommitEntityCache(currentEntries)
		currentEntity, inCurrent, err := r.findEntityByLocator(currentCache, currentHash, locator)
		if err != nil {
			return nil, fmt.Errorf("blame: %w", err)
		}

		if inCurrent {
			sawEntity = true
			parentHash := firstParentHash(commit)
			parentIsShallow := parentHash != "" && shallow != nil && shallow.IsShallow(parentHash)
			if parentHash == "" || parentIsShallow {
				return &EntityBlame{
					Path:       relPath,
					EntityKey:  entityKey,
					Author:     commit.Author,
					CommitHash: currentHash,
					Message:    commit.Message,
				}, nil
			}

			parentCommit, err := r.Store.ReadCommit(parentHash)
			if err != nil {
				return nil, fmt.Errorf("blame: read parent commit %s: %w", parentHash, err)
			}

			parentEntries, err := r.treeEntriesByPath(parentCommit.TreeHash)
			if err != nil {
				return nil, fmt.Errorf("blame: %w", err)
			}
			parentCache := newCommitEntityCache(parentEntries)

			parentEntity, inParent, err := r.resolveParentEntity(
				currentEntity,
				parentHash,
				parentCache,
				changedCandidatePaths(parentEntries, currentEntries, ""),
				currentCache,
			)
			if err != nil {
				return nil, fmt.Errorf("blame: %w", err)
			}
			if !inParent || parentEntity.BodyHash != currentEntity.BodyHash {
				return &EntityBlame{
					Path:       relPath,
					EntityKey:  entityKey,
					Author:     commit.Author,
					CommitHash: currentHash,
					Message:    commit.Message,
				}, nil
			}

			locator = parentEntity.Locator
		}

		parentHash := firstParentHash(commit)
		if parentHash == "" {
			break
		}
		if shallow != nil && shallow.IsShallow(parentHash) {
			break
		}
		currentHash = parentHash
	}

	selectorLabel := relPath + "::" + entityKey
	if sawEntity {
		return nil, fmt.Errorf("%w: %s (no change found within %d commits)", ErrEntityNotFound, selectorLabel, scanned)
	}
	return nil, fmt.Errorf("%w: %s (not found within %d commits)", ErrEntityNotFound, selectorLabel, scanned)
}

// BlameFile returns blame results for every declaration entity in the file at
// the given path using a single-pass history walk over persisted chunk metadata
// (falling back to tree-sitter extraction only on legacy v1 commits).
func (r *Repo) BlameFile(path string, limit int) ([]EntityBlame, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("blame: limit must be greater than 0")
	}

	relPath, err := r.repoRelPath(path)
	if err != nil {
		return nil, fmt.Errorf("blame: resolve path %q: %w", path, err)
	}
	relPath = filepath.ToSlash(filepath.Clean(relPath))
	if relPath == "." || strings.TrimSpace(relPath) == "" {
		return nil, fmt.Errorf("blame: path is required")
	}
	if isOutsideRepo(relPath) {
		return nil, fmt.Errorf("blame: path %q is outside repository", path)
	}

	headHash, err := r.ResolveRef("HEAD")
	if err != nil {
		return nil, fmt.Errorf("blame: cannot resolve HEAD: %w", err)
	}

	headCommit, err := r.Store.ReadCommit(headHash)
	if err != nil {
		return nil, fmt.Errorf("blame: read HEAD commit %s: %w", headHash, err)
	}

	headEntries, err := r.treeEntriesByPath(headCommit.TreeHash)
	if err != nil {
		return nil, fmt.Errorf("blame: %w", err)
	}

	headEntry, found := headEntries[relPath]
	if !found {
		return nil, fmt.Errorf("blame: file %q not found in HEAD", relPath)
	}

	el, _, err := r.ReadOrExtractEntityList(headEntry)
	if err != nil {
		return nil, fmt.Errorf("blame: extract entities from %q: %w", relPath, err)
	}

	type pendingTarget struct {
		index   int
		origKey string
		locator entityLocator
		saw     bool
	}

	var targets []*pendingTarget
	for i := range el.Entities {
		ent := &el.Entities[i]
		if ent.Kind != entity.KindDeclaration {
			continue
		}
		key := ent.IdentityKey()
		targets = append(targets, &pendingTarget{
			index:   len(targets),
			origKey: key,
			locator: entityLocator{Path: relPath, Key: key},
		})
	}
	if len(targets) == 0 {
		return nil, nil
	}

	resolved := make([]*EntityBlame, len(targets))
	remaining := len(targets)
	shallow, _ := r.ShallowState()

	currentHash := headHash
	currentCommit := headCommit
	currentEntries := headEntries
	scanned := 0

	for currentHash != "" && scanned < limit && remaining > 0 {
		scanned++
		currentCache := newCommitEntityCache(currentEntries)

		parentHash := firstParentHash(currentCommit)
		parentIsShallow := parentHash != "" && shallow != nil && shallow.IsShallow(parentHash)

		var (
			parentCommit  *object.CommitObj
			parentEntries map[string]TreeFileEntry
			parentCache   *commitEntityCache
			changedPaths  []string
		)
		if parentHash != "" && !parentIsShallow {
			parentCommit, err = r.Store.ReadCommit(parentHash)
			if err != nil {
				return nil, fmt.Errorf("blame: read parent commit %s: %w", parentHash, err)
			}
			parentEntries, err = r.treeEntriesByPath(parentCommit.TreeHash)
			if err != nil {
				return nil, fmt.Errorf("blame: %w", err)
			}
			parentCache = newCommitEntityCache(parentEntries)
			changedPaths = changedCandidatePaths(parentEntries, currentEntries, "")
		}

		for _, t := range targets {
			if resolved[t.index] != nil {
				continue
			}
			curEnt, inCurrent, err := r.findEntityByLocator(currentCache, currentHash, t.locator)
			if err != nil {
				return nil, fmt.Errorf("blame: %w", err)
			}
			if !inCurrent {
				continue
			}
			t.saw = true

			if parentHash == "" || parentIsShallow {
				resolved[t.index] = &EntityBlame{
					Path:       relPath,
					EntityKey:  t.origKey,
					Author:     currentCommit.Author,
					CommitHash: currentHash,
					Message:    currentCommit.Message,
				}
				remaining--
				continue
			}

			// Fast shortcut: if the tracked path's BlobHash did not change
			// between parent and current, the entity cannot have changed here.
			if pEntry, pOK := parentEntries[t.locator.Path]; pOK {
				if cEntry, cOK := currentEntries[t.locator.Path]; cOK && pEntry.BlobHash == cEntry.BlobHash {
					continue
				}
			}

			parentEnt, inParent, err := r.resolveParentEntity(curEnt, parentHash, parentCache, changedPaths, currentCache)
			if err != nil {
				return nil, fmt.Errorf("blame: %w", err)
			}
			if !inParent || parentEnt.BodyHash != curEnt.BodyHash {
				resolved[t.index] = &EntityBlame{
					Path:       relPath,
					EntityKey:  t.origKey,
					Author:     currentCommit.Author,
					CommitHash: currentHash,
					Message:    currentCommit.Message,
				}
				remaining--
				continue
			}
			t.locator = parentEnt.Locator
		}

		if parentHash == "" || parentIsShallow || remaining == 0 {
			break
		}
		currentHash = parentHash
		currentCommit = parentCommit
		currentEntries = parentEntries
	}

	results := make([]EntityBlame, 0, len(targets))
	for _, b := range resolved {
		if b != nil {
			results = append(results, *b)
		}
	}
	return results, nil
}

func parseEntitySelector(selector string) (pathSpec, entityKey string, err error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return "", "", fmt.Errorf("%w: expected <path::entity_key>", ErrInvalidEntitySelector)
	}

	parts := strings.SplitN(selector, "::", 2)
	if len(parts) != 2 {
		return "", "", fmt.Errorf("%w: expected <path::entity_key>, got %q", ErrInvalidEntitySelector, selector)
	}

	pathSpec = strings.TrimSpace(parts[0])
	entityKey = strings.TrimSpace(parts[1])
	if pathSpec == "" || entityKey == "" {
		return "", "", fmt.Errorf("%w: expected <path::entity_key>, got %q", ErrInvalidEntitySelector, selector)
	}

	return pathSpec, entityKey, nil
}

func firstParentHash(c *object.CommitObj) object.Hash {
	if c == nil || len(c.Parents) == 0 {
		return ""
	}
	return c.Parents[0]
}
