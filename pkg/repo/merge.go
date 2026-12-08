package repo

import (
	"bytes"
	"container/heap"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/odvcencio/graft/pkg/merge"
	"github.com/odvcencio/graft/pkg/object"
)

// FileMergeReport records the merge outcome for a single file.
type FileMergeReport struct {
	Path            string
	Status          string // "clean", "conflict", "added", "deleted"
	EntityCount     int
	ConflictCount   int
	EntityConflicts []merge.EntityConflictDetail
	Diagnostics     []merge.Diagnostic
	Confidence      string
}

// MergeReport is the overall result of a repository-level merge.
type MergeReport struct {
	Files              []FileMergeReport
	HasConflicts       bool
	TotalConflicts     int
	MergeCommit        object.Hash // set if auto-committed (clean merge)
	IsFastForward      bool        // true if fast-forward (no merge commit created)
	CrossFileMoves     []CrossFileMoveResolution
	SemanticDuplicates []SemanticDuplicateAdvisory
}

type mergeConflictState struct {
	path       string
	baseHash   object.Hash
	oursHash   object.Hash
	theirsHash object.Hash
	mode       string
}

const (
	maxMergeBaseBFSSteps = 1_000_000
	maxMergeBaseBFSDepth = 1_000_000
)

// These vars allow tests to tighten safety limits without affecting
// production defaults.
var (
	mergeBaseBFSStepsLimit = maxMergeBaseBFSSteps
	mergeBaseBFSDepthLimit = maxMergeBaseBFSDepth
)

type mergeBaseTraversalQueueItem struct {
	hash  object.Hash
	depth int
}

func mergeBaseTraversalLimits() (maxSteps int, maxDepth int) {
	maxSteps = normalizeMergeBaseTraversalLimit(mergeBaseBFSStepsLimit, maxMergeBaseBFSSteps)
	maxDepth = normalizeMergeBaseTraversalLimit(mergeBaseBFSDepthLimit, maxMergeBaseBFSDepth)

	return maxSteps, maxDepth
}

func normalizeMergeBaseTraversalLimit(limit, hardMax int) int {
	// Keep safety defaults as hard bounds; test hooks may only tighten.
	if limit <= 0 || limit > hardMax {
		return hardMax
	}
	return limit
}

func mergeBaseStepsLimitError(limit int) error {
	return fmt.Errorf("find merge base: traversal exceeded maximum steps (%d)", limit)
}

func mergeBaseDepthLimitError(limit int) error {
	return fmt.Errorf("find merge base: traversal exceeded maximum depth (%d)", limit)
}

// FindMergeBase finds a common ancestor of two commits. It uses cached
// generation numbers for pruning, fast ancestor checks for linear histories,
// and a memoized pair cache for repeated queries.
func (r *Repo) FindMergeBase(a, b object.Hash) (object.Hash, error) {
	if a == "" || b == "" {
		return "", nil
	}
	if a == b {
		return a, nil
	}

	state := r.getMergeTraversalState()
	if cached, ok := state.loadMergeBase(a, b); ok {
		if cached.found {
			return cached.base, nil
		}
		return "", nil
	}

	genA, err := state.generation(r, a)
	if err != nil {
		return "", err
	}
	genB, err := state.generation(r, b)
	if err != nil {
		return "", err
	}

	// Fast path: one side already contains the other.
	if genA <= genB {
		isAncestor, err := r.isAncestorWithGeneration(state, a, b, genA, genB)
		if err != nil {
			return "", err
		}
		if isAncestor {
			state.storeMergeBase(a, b, a, true)
			return a, nil
		}
		isAncestor, err = r.isAncestorWithGeneration(state, b, a, genB, genA)
		if err != nil {
			return "", err
		}
		if isAncestor {
			state.storeMergeBase(a, b, b, true)
			return b, nil
		}
	} else {
		isAncestor, err := r.isAncestorWithGeneration(state, b, a, genB, genA)
		if err != nil {
			return "", err
		}
		if isAncestor {
			state.storeMergeBase(a, b, b, true)
			return b, nil
		}
		isAncestor, err = r.isAncestorWithGeneration(state, a, b, genA, genB)
		if err != nil {
			return "", err
		}
		if isAncestor {
			state.storeMergeBase(a, b, a, true)
			return a, nil
		}
	}

	base, found, err := r.findMergeBaseWithPruning(state, a, b, genA, genB)
	if err != nil {
		return "", err
	}
	state.storeMergeBase(a, b, base, found)
	if !found {
		return "", nil
	}
	return base, nil
}

func (r *Repo) isAncestorWithGeneration(state *mergeBaseTraversalState, ancestor, descendant object.Hash, ancestorGeneration, descendantGeneration uint64) (bool, error) {
	if ancestor == descendant {
		return true, nil
	}
	if ancestorGeneration > descendantGeneration {
		return false, nil
	}

	maxSteps, maxDepth := mergeBaseTraversalLimits()
	visited := map[object.Hash]struct{}{descendant: {}}
	queue := []mergeBaseTraversalQueueItem{{hash: descendant, depth: 0}}
	steps := 0

	for len(queue) > 0 {
		item := queue[0]
		queue = queue[1:]

		steps++
		if steps > maxSteps {
			return false, mergeBaseStepsLimitError(maxSteps)
		}
		if item.depth > maxDepth {
			return false, mergeBaseDepthLimitError(maxDepth)
		}

		cur := item.hash
		if cur == ancestor {
			return true, nil
		}

		curGeneration, err := state.generation(r, cur)
		if err != nil {
			if errors.Is(err, ErrShallowBoundary) {
				continue
			}
			return false, err
		}
		if curGeneration <= ancestorGeneration {
			continue
		}

		commit, err := state.readCommit(r, cur)
		if err != nil {
			if errors.Is(err, ErrShallowBoundary) {
				continue
			}
			return false, err
		}
		for _, p := range commit.Parents {
			if p == "" {
				continue
			}
			if _, seen := visited[p]; seen {
				continue
			}
			parentGeneration, err := state.generation(r, p)
			if err != nil {
				if errors.Is(err, ErrShallowBoundary) {
					continue
				}
				return false, err
			}
			if parentGeneration < ancestorGeneration {
				continue
			}
			childDepth := item.depth + 1
			if childDepth > maxDepth {
				return false, mergeBaseDepthLimitError(maxDepth)
			}
			visited[p] = struct{}{}
			queue = append(queue, mergeBaseTraversalQueueItem{hash: p, depth: childDepth})
		}
	}

	return false, nil
}

func (r *Repo) findMergeBaseWithPruning(state *mergeBaseTraversalState, a, b object.Hash, genA, genB uint64) (object.Hash, bool, error) {
	maxSteps, maxDepth := mergeBaseTraversalLimits()

	visitedA := map[object.Hash]struct{}{a: {}}
	visitedB := map[object.Hash]struct{}{b: {}}
	depthA := map[object.Hash]int{a: 0}
	depthB := map[object.Hash]int{b: 0}

	queueA := mergeBaseMaxHeap{{hash: a, generation: genA}}
	queueB := mergeBaseMaxHeap{{hash: b, generation: genB}}
	heap.Init(&queueA)
	heap.Init(&queueB)

	best := object.Hash("")
	var bestGeneration uint64
	steps := 0

	for queueA.Len() > 0 || queueB.Len() > 0 {
		if best != "" {
			topA, okA := queueA.Peek()
			topB, okB := queueB.Peek()
			if (!okA || topA.generation < bestGeneration) && (!okB || topB.generation < bestGeneration) {
				break
			}
		}

		traverseA := false
		switch {
		case queueA.Len() == 0:
			traverseA = false
		case queueB.Len() == 0:
			traverseA = true
		default:
			topA := queueA[0]
			topB := queueB[0]
			if topA.generation > topB.generation {
				traverseA = true
			} else if topA.generation < topB.generation {
				traverseA = false
			} else {
				traverseA = topA.hash <= topB.hash
			}
		}

		var item mergeBaseQueueItem
		if traverseA {
			item = heap.Pop(&queueA).(mergeBaseQueueItem)
		} else {
			item = heap.Pop(&queueB).(mergeBaseQueueItem)
		}

		steps++
		if steps > maxSteps {
			return "", false, mergeBaseStepsLimitError(maxSteps)
		}
		if best != "" && item.generation < bestGeneration {
			continue
		}

		itemDepth := 0
		if traverseA {
			itemDepth = depthA[item.hash]
		} else {
			itemDepth = depthB[item.hash]
		}
		if itemDepth > maxDepth {
			return "", false, mergeBaseDepthLimitError(maxDepth)
		}

		if traverseA {
			if _, seen := visitedB[item.hash]; seen {
				best, bestGeneration = chooseBetterMergeBase(best, bestGeneration, item.hash, item.generation)
			}
		} else {
			if _, seen := visitedA[item.hash]; seen {
				best, bestGeneration = chooseBetterMergeBase(best, bestGeneration, item.hash, item.generation)
			}
		}

		commit, err := state.readCommit(r, item.hash)
		if err != nil {
			if errors.Is(err, ErrShallowBoundary) {
				continue
			}
			return "", false, err
		}

		for _, p := range commit.Parents {
			if p == "" {
				continue
			}

			parentGeneration, err := state.generation(r, p)
			if err != nil {
				if errors.Is(err, ErrShallowBoundary) {
					continue
				}
				return "", false, err
			}
			if best != "" && parentGeneration < bestGeneration {
				continue
			}

			childDepth := itemDepth + 1
			if childDepth > maxDepth {
				return "", false, mergeBaseDepthLimitError(maxDepth)
			}

			if traverseA {
				if _, seen := visitedA[p]; seen {
					continue
				}
				visitedA[p] = struct{}{}
				depthA[p] = childDepth
				heap.Push(&queueA, mergeBaseQueueItem{hash: p, generation: parentGeneration})
				if _, seen := visitedB[p]; seen {
					best, bestGeneration = chooseBetterMergeBase(best, bestGeneration, p, parentGeneration)
				}
			} else {
				if _, seen := visitedB[p]; seen {
					continue
				}
				visitedB[p] = struct{}{}
				depthB[p] = childDepth
				heap.Push(&queueB, mergeBaseQueueItem{hash: p, generation: parentGeneration})
				if _, seen := visitedA[p]; seen {
					best, bestGeneration = chooseBetterMergeBase(best, bestGeneration, p, parentGeneration)
				}
			}
		}
	}

	if best == "" {
		return "", false, nil
	}
	return best, true, nil
}

func chooseBetterMergeBase(best object.Hash, bestGeneration uint64, candidate object.Hash, candidateGeneration uint64) (object.Hash, uint64) {
	if best == "" {
		return candidate, candidateGeneration
	}
	if candidateGeneration > bestGeneration {
		return candidate, candidateGeneration
	}
	if candidateGeneration < bestGeneration {
		return best, bestGeneration
	}
	if candidate < best {
		return candidate, candidateGeneration
	}
	return best, bestGeneration
}

// saveMergeState writes pre-merge state files so that MergeAbort can restore
// the original state. It writes MERGE_HEAD (the branch being merged) and
// ORIG_HEAD (the HEAD hash before the merge).
func (r *Repo) saveMergeState(origHead, mergeHead object.Hash) error {
	origHeadPath := filepath.Join(r.GraftDir, "ORIG_HEAD")
	if err := os.WriteFile(origHeadPath, []byte(string(origHead)+"\n"), 0o644); err != nil {
		return fmt.Errorf("write ORIG_HEAD: %w", err)
	}
	mergeHeadPath := filepath.Join(r.GraftDir, "MERGE_HEAD")
	if err := os.WriteFile(mergeHeadPath, []byte(string(mergeHead)+"\n"), 0o644); err != nil {
		return fmt.Errorf("write MERGE_HEAD: %w", err)
	}
	return nil
}

// cleanMergeState removes the merge state files (MERGE_HEAD, ORIG_HEAD).
func (r *Repo) cleanMergeState() {
	os.Remove(filepath.Join(r.GraftDir, "MERGE_HEAD"))
	os.Remove(filepath.Join(r.GraftDir, "ORIG_HEAD"))
}

// IsMergeInProgress returns true if a merge is currently in progress
// (MERGE_HEAD exists).
func (r *Repo) IsMergeInProgress() bool {
	_, err := os.Stat(filepath.Join(r.GraftDir, "MERGE_HEAD"))
	return err == nil
}

// MergeAbort cancels an in-progress merge and restores the working tree
// to the pre-merge state.
func (r *Repo) MergeAbort() error {
	if !r.IsMergeInProgress() {
		return fmt.Errorf("merge abort: no merge in progress")
	}

	// Read original HEAD.
	origHeadData, err := os.ReadFile(filepath.Join(r.GraftDir, "ORIG_HEAD"))
	if err != nil {
		return fmt.Errorf("merge abort: read ORIG_HEAD: %w", err)
	}
	origHead := object.Hash(strings.TrimSpace(string(origHeadData)))

	// Restore ONLY merge-touched paths from ORIG_HEAD so unrelated unstaged edits survive abort.
	origCommit, err := r.Store.ReadCommit(origHead)
	if err != nil {
		return fmt.Errorf("merge abort: read orig commit: %w", err)
	}
	var mergeCommit *object.CommitObj
	if mergeHeadData, mhErr := os.ReadFile(filepath.Join(r.GraftDir, "MERGE_HEAD")); mhErr == nil {
		mh := object.Hash(strings.TrimSpace(string(mergeHeadData)))
		if mh != "" {
			mergeCommit, _ = r.Store.ReadCommit(mh)
		}
	}
	if err := r.restoreMergeTouchedPaths(origCommit, mergeCommit); err != nil {
		return fmt.Errorf("merge abort: restore: %w", err)
	}

	// Restore branch ref to original HEAD.
	head, err := r.Head()
	if err != nil {
		return fmt.Errorf("merge abort: read HEAD: %w", err)
	}
	if strings.HasPrefix(head, "refs/") {
		currentRef, _ := r.ResolveRef(head)
		if err := r.UpdateRefCAS(head, origHead, currentRef); err != nil {
			return fmt.Errorf("merge abort: restore ref: %w", err)
		}
	} else {
		if err := r.setHeadDetached(origHead); err != nil {
			return fmt.Errorf("merge abort: set HEAD: %w", err)
		}
	}

	// Clean up merge state files.
	r.cleanMergeState()
	r.invalidateStatusCache()

	return nil
}

// checkoutTreeDelta applies ONLY the path differences between fromCommit and
// toCommit to the working tree and staging index, preserving unrelated unstaged edits.
func (r *Repo) checkoutTreeDelta(fromCommit, toCommit *object.CommitObj) error {
	fromFiles, err := r.FlattenTree(fromCommit.TreeHash)
	if err != nil {
		return fmt.Errorf("flatten source tree: %w", err)
	}
	toFiles, err := r.FlattenTree(toCommit.TreeHash)
	if err != nil {
		return fmt.Errorf("flatten target tree: %w", err)
	}
	fromMap := indexByPath(fromFiles)
	toMap := indexByPath(toFiles)

	stg, err := r.ReadStaging()
	if err != nil {
		return fmt.Errorf("read staging: %w", err)
	}

	// Remove files deleted in target tree.
	for p := range fromMap {
		if isSidecarPath(p) {
			continue
		}
		if _, inTo := toMap[p]; !inTo {
			if err := removeWorktreeFileSafe(r.RootDir, p); err != nil {
				return fmt.Errorf("remove %q: %w", p, err)
			}
			removeEmptyParentsSafe(r.RootDir, p)
			delete(stg.Entries, p)
		}
	}

	// Write only files added or changed (blob or mode) in target tree.
	sparseEnabled := r.IsSparseEnabled()
	for _, f := range toFiles {
		if isSidecarPath(f.Path) {
			continue
		}
		if prev, existed := fromMap[f.Path]; existed &&
			prev.BlobHash == f.BlobHash &&
			normalizeFileMode(prev.Mode) == normalizeFileMode(f.Mode) {
			continue
		}
		if sparseEnabled && !r.matchesSparsePatterns(f.Path) {
			stg.Entries[f.Path] = &StagingEntry{
				Path:           f.Path,
				BlobHash:       f.BlobHash,
				EntityListHash: f.EntityListHash,
				Mode:           normalizeFileMode(f.Mode),
				SkipWorktree:   true,
				ModTime:        0,
				Size:           -1,
			}
			continue
		}
		blob, err := r.Store.ReadBlob(f.BlobHash)
		if err != nil {
			return fmt.Errorf("read blob for %q: %w", f.Path, err)
		}
		if err := writeWorktreeFileSafe(r.RootDir, f.Path, blob.Data, filePermFromMode(f.Mode)); err != nil {
			return fmt.Errorf("write %q: %w", f.Path, err)
		}
		absPath, err := r.safeWorktreePath(f.Path)
		if err != nil {
			return err
		}
		info, err := os.Stat(absPath)
		if err != nil {
			return fmt.Errorf("stat %q: %w", f.Path, err)
		}
		entry := &StagingEntry{
			Path:           f.Path,
			BlobHash:       f.BlobHash,
			EntityListHash: f.EntityListHash,
		}
		setStagingEntryStat(entry, info, normalizeFileMode(f.Mode))
		stg.Entries[f.Path] = entry
	}

	return r.WriteStaging(stg)
}

// restoreMergeTouchedPaths restores only paths touched by an in-progress merge
// back to origCommit, leaving unrelated unstaged worktree edits intact.
func (r *Repo) restoreMergeTouchedPaths(origCommit, mergeCommit *object.CommitObj) error {
	origFiles, err := r.FlattenTree(origCommit.TreeHash)
	if err != nil {
		return fmt.Errorf("flatten orig tree: %w", err)
	}
	origMap := indexByPath(origFiles)
	stg, err := r.ReadStaging()
	if err != nil {
		return fmt.Errorf("read staging: %w", err)
	}

	touched := make(map[string]struct{})
	if mergeCommit != nil {
		if mergeFiles, mErr := r.FlattenTree(mergeCommit.TreeHash); mErr == nil {
			mergeMap := indexByPath(mergeFiles)
			for p, mf := range mergeMap {
				of, inOrig := origMap[p]
				if !inOrig || of.BlobHash != mf.BlobHash || normalizeFileMode(of.Mode) != normalizeFileMode(mf.Mode) {
					touched[p] = struct{}{}
				}
			}
			for p := range origMap {
				if _, inMerge := mergeMap[p]; !inMerge {
					touched[p] = struct{}{}
				}
			}
		}
	}
	for p, se := range stg.Entries {
		of, inOrig := origMap[p]
		if se.Conflict || !inOrig || se.BlobHash != of.BlobHash || normalizeFileMode(se.Mode) != normalizeFileMode(of.Mode) {
			touched[p] = struct{}{}
		}
	}
	for p := range origMap {
		if isSidecarPath(p) {
			continue
		}
		if _, inStg := stg.Entries[p]; !inStg {
			touched[p] = struct{}{}
		}
	}

	for p := range touched {
		if isSidecarPath(p) {
			continue
		}
		of, inOrig := origMap[p]
		if !inOrig {
			if err := removeWorktreeFileSafe(r.RootDir, p); err != nil {
				return fmt.Errorf("remove %q: %w", p, err)
			}
			removeEmptyParentsSafe(r.RootDir, p)
			delete(stg.Entries, p)
			continue
		}
		blob, err := r.Store.ReadBlob(of.BlobHash)
		if err != nil {
			return fmt.Errorf("read blob for %q: %w", p, err)
		}
		if err := writeWorktreeFileSafe(r.RootDir, p, blob.Data, filePermFromMode(of.Mode)); err != nil {
			return fmt.Errorf("write %q: %w", p, err)
		}
		absPath, err := r.safeWorktreePath(p)
		if err != nil {
			return err
		}
		info, err := os.Stat(absPath)
		if err != nil {
			return fmt.Errorf("stat %q: %w", p, err)
		}
		entry := &StagingEntry{
			Path:           of.Path,
			BlobHash:       of.BlobHash,
			EntityListHash: of.EntityListHash,
		}
		setStagingEntryStat(entry, info, normalizeFileMode(of.Mode))
		stg.Entries[p] = entry
	}
	return r.WriteStaging(stg)
}

// mergeReportInput holds the resolved inputs needed to build a merge report.
// This is produced by buildMergeReport and consumed by both Merge (which applies
// the result) and MergePreview (which just returns the report).
type mergeReportInput struct {
	report          *MergeReport
	mergeResult     *ThreeWayMergeResult
	modResult       *ModuleMergeResult
	headHash        object.Hash
	branchHash      object.Hash
	conflictedFiles []mergeConflictState
	deletedPaths    []string
}

// buildMergeReport runs the merge pipeline up through report generation:
// resolve refs, find merge base, flatten trees, three-way merge, and
// module merge. It does NOT write to the working tree, staging, or refs.
//
// If the merge is a fast-forward, it returns a report with IsFastForward=true
// and all other fields empty — the caller decides whether to actually advance
// HEAD.
func (r *Repo) buildMergeReport(branchName string) (*mergeReportInput, error) {
	// 1. Resolve HEAD and branch.
	headHash, err := r.ResolveRef("HEAD")
	if err != nil {
		return nil, fmt.Errorf("merge: resolve HEAD: %w", err)
	}
	branchHash, err := r.ResolveRef("refs/heads/" + branchName)
	if err != nil {
		return nil, fmt.Errorf("merge: resolve branch %q: %w", branchName, err)
	}

	// 2. Find merge base.
	baseHash, err := r.FindMergeBase(headHash, branchHash)
	if err != nil {
		return nil, fmt.Errorf("merge: %w", err)
	}

	// 3. Fast-forward detection: if merge base == HEAD, we can fast-forward.
	if baseHash == headHash {
		return &mergeReportInput{
			report: &MergeReport{
				IsFastForward: true,
			},
			headHash:   headHash,
			branchHash: branchHash,
		}, nil
	}

	// 4. Flatten all three trees.
	headCommit, err := r.Store.ReadCommit(headHash)
	if err != nil {
		return nil, fmt.Errorf("merge: read head commit: %w", err)
	}
	branchCommit, err := r.Store.ReadCommit(branchHash)
	if err != nil {
		return nil, fmt.Errorf("merge: read branch commit: %w", err)
	}

	oursFiles, oursModules, err := r.FlattenTreeWithModules(headCommit.TreeHash)
	if err != nil {
		return nil, fmt.Errorf("merge: flatten ours tree: %w", err)
	}
	theirsFiles, theirsModules, err := r.FlattenTreeWithModules(branchCommit.TreeHash)
	if err != nil {
		return nil, fmt.Errorf("merge: flatten theirs tree: %w", err)
	}

	// Base tree may be empty if this is the first merge (no common ancestor).
	var baseTreeHash object.Hash
	var baseFiles []TreeFileEntry
	var baseModules []TreeModuleEntry
	if baseHash != "" {
		baseCommit, err := r.Store.ReadCommit(baseHash)
		if err != nil {
			return nil, fmt.Errorf("merge: read base commit: %w", err)
		}
		baseTreeHash = baseCommit.TreeHash
		baseFiles, baseModules, err = r.FlattenTreeWithModules(baseCommit.TreeHash)
		if err != nil {
			return nil, fmt.Errorf("merge: flatten base tree: %w", err)
		}
	}

	// Index files by path.
	baseMap := indexByPath(baseFiles)
	oursMap := indexByPath(oursFiles)
	theirsMap := indexByPath(theirsFiles)

	// 5. Run whole-tree structural merge (including cross-file move+edit
	// resolution and semantic-duplicate advisories) when a base tree exists,
	// falling back to threeWayTreeMerge for unrelated histories without a base.
	var mergeResult *ThreeWayMergeResult
	var crossFileMoves []CrossFileMoveResolution
	var semanticDuplicates []SemanticDuplicateAdvisory
	if baseTreeHash != "" && headCommit.TreeHash != "" && branchCommit.TreeHash != "" {
		treeMergeResult, err := r.MergeTrees(baseTreeHash, headCommit.TreeHash, branchCommit.TreeHash)
		if err != nil {
			return nil, fmt.Errorf("merge: %w", err)
		}
		mergeResult = treeMergeResult.ThreeWayMergeResult
		crossFileMoves = treeMergeResult.CrossFileMoves
		semanticDuplicates = treeMergeResult.SemanticDuplicates
	} else {
		var err error
		mergeResult, err = r.threeWayTreeMerge(baseMap, oursMap, theirsMap)
		if err != nil {
			return nil, fmt.Errorf("merge: %w", err)
		}
	}

	// Build the MergeReport and collect data for applying.
	report := &MergeReport{
		HasConflicts:       mergeResult.HasConflicts,
		TotalConflicts:     mergeResult.TotalConflicts,
		CrossFileMoves:     crossFileMoves,
		SemanticDuplicates: semanticDuplicates,
	}

	var conflictedFiles []mergeConflictState
	var deletedPaths []string

	for i := range mergeResult.Files {
		f := &mergeResult.Files[i]
		if f.Status != "unchanged" && f.Status != "deleted" && f.Mode == "" {
			if ours, ok := oursMap[f.Path]; ok && ours.Mode != "" {
				f.Mode = normalizeFileMode(ours.Mode)
			} else if theirs, ok := theirsMap[f.Path]; ok && theirs.Mode != "" {
				f.Mode = normalizeFileMode(theirs.Mode)
			}
		}
		switch f.Status {
		case "unchanged":
			// No action needed; file didn't change relative to ours.
			continue
		case "clean":
			report.Files = append(report.Files, FileMergeReport{
				Path:        f.Path,
				Status:      "clean",
				EntityCount: f.Conflicts,
				Diagnostics: f.Diagnostics,
				Confidence:  f.Confidence,
			})
		case "conflict":
			report.Files = append(report.Files, FileMergeReport{
				Path:            f.Path,
				Status:          "conflict",
				ConflictCount:   f.Conflicts,
				EntityConflicts: f.EntityConflicts,
				Diagnostics:     f.Diagnostics,
				Confidence:      f.Confidence,
			})
			// Determine blob hashes for conflict state.
			var bh, oh, th object.Hash
			if base, ok := baseMap[f.Path]; ok {
				bh = base.BlobHash
			}
			if ours, ok := oursMap[f.Path]; ok {
				oh = ours.BlobHash
			}
			if theirs, ok := theirsMap[f.Path]; ok {
				th = theirs.BlobHash
			}
			conflictedFiles = append(conflictedFiles, mergeConflictState{
				path: f.Path, baseHash: bh, oursHash: oh, theirsHash: th, mode: f.Mode,
			})
		case "added":
			report.Files = append(report.Files, FileMergeReport{
				Path:       f.Path,
				Status:     "added",
				Confidence: f.Confidence,
			})
		case "deleted":
			report.Files = append(report.Files, FileMergeReport{
				Path:       f.Path,
				Status:     "deleted",
				Confidence: f.Confidence,
			})
			deletedPaths = append(deletedPaths, f.Path)
		}
	}

	// 5b. Merge module (gitlink) entries.
	baseModMap := indexModulesByPath(baseModules)
	oursModMap := indexModulesByPath(oursModules)
	theirsModMap := indexModulesByPath(theirsModules)

	modResult, err := r.mergeModuleEntries(baseModMap, oursModMap, theirsModMap)
	if err != nil {
		return nil, fmt.Errorf("merge modules: %w", err)
	}

	if modResult.HasConflicts {
		report.HasConflicts = true
		for _, c := range modResult.Conflicts {
			report.TotalConflicts++
			report.Files = append(report.Files, FileMergeReport{
				Path:          c.Path,
				Status:        "conflict",
				ConflictCount: 1,
				Confidence:    merge.MergeConfidenceConflictRequired,
			})
		}
	}

	return &mergeReportInput{
		report:          report,
		mergeResult:     mergeResult,
		modResult:       modResult,
		headHash:        headHash,
		branchHash:      branchHash,
		conflictedFiles: conflictedFiles,
		deletedPaths:    deletedPaths,
	}, nil
}

// MergePreview runs the full merge pipeline without writing to the working
// tree, staging area, or refs. It returns a MergeReport describing what a
// real merge would produce.
func (r *Repo) MergePreview(branchName string) (*MergeReport, error) {
	input, err := r.buildMergeReport(branchName)
	if err != nil {
		return nil, err
	}
	return input.report, nil
}

// Merge merges the named branch into the current HEAD.
//
// Algorithm:
//  1. Resolve current HEAD and branch name to commit hashes
//  2. FindMergeBase(headHash, branchHash)
//  3. Fast-forward detection: if HEAD is ancestor of target, just advance HEAD
//  4. Flatten all three trees (base, ours=HEAD, theirs=branch)
//  5. For each file, perform the appropriate merge action via threeWayTreeMerge
//  6. If clean: write files, stage, auto-commit with two parents
//  7. If conflicts: write conflict-marker files, save merge state, do NOT commit
func (r *Repo) Merge(branchName string) (*MergeReport, error) {
	var report *MergeReport
	err := r.withRepositoryLock("merge", func() error {
		var mergeErr error
		report, mergeErr = r.merge(branchName)
		return mergeErr
	})
	return report, err
}

func (r *Repo) merge(branchName string) (*MergeReport, error) {
	input, err := r.buildMergeReport(branchName)
	if err != nil {
		return nil, err
	}

	report := input.report

	// Preflight working tree and staging under the repository lock so merges
	// cannot silently overwrite uncommitted local edits or fold unrelated staged
	// changes into the merge commit.
	affectedPaths := make(map[string]bool)
	if input.mergeResult != nil {
		for _, f := range input.mergeResult.Files {
			if f.Status != "unchanged" {
				affectedPaths[f.Path] = true
			}
		}
	}
	for _, p := range input.deletedPaths {
		affectedPaths[p] = true
	}
	if report.IsFastForward {
		if headCommit, err := r.Store.ReadCommit(input.headHash); err == nil {
			if branchCommit, err := r.Store.ReadCommit(input.branchHash); err == nil {
				headFiles, _ := r.FlattenTree(headCommit.TreeHash)
				branchFiles, _ := r.FlattenTree(branchCommit.TreeHash)
				headMap := indexByPath(headFiles)
				branchMap := indexByPath(branchFiles)
				for p, bf := range branchMap {
					if hf, ok := headMap[p]; !ok || hf.BlobHash != bf.BlobHash || hf.Mode != bf.Mode {
						affectedPaths[p] = true
					}
				}
				for p := range headMap {
					if _, ok := branchMap[p]; !ok {
						affectedPaths[p] = true
					}
				}
			}
		}
	}
	if err := r.preflightMergeWorktree(affectedPaths); err != nil {
		return nil, err
	}

	// Fast-forward: delegate to the fast-forward handler.
	if report.IsFastForward {
		return r.mergeFastForward(branchName, input.headHash, input.branchHash)
	}

	// Save pre-merge state for possible --abort.
	if err := r.saveMergeState(input.headHash, input.branchHash); err != nil {
		return nil, fmt.Errorf("merge: save state: %w", err)
	}

	// Collect merged file data for writing.
	type mergedFile struct {
		path    string
		content []byte
		mode    string
	}
	var mergedFiles []mergedFile
	for _, f := range input.mergeResult.Files {
		if f.Status == "unchanged" || f.Status == "deleted" {
			continue
		}
		mergedFiles = append(mergedFiles, mergedFile{
			path: f.Path, content: f.Content, mode: f.Mode,
		})
	}

	// 6/7. Write files to working directory using root-confined safe writes.
	for _, mf := range mergedFiles {
		if err := writeWorktreeFileSafe(r.RootDir, mf.path, mf.content, filePermFromMode(mf.mode)); err != nil {
			return nil, fmt.Errorf("merge: write %q: %w", mf.path, err)
		}
	}

	// Remove deleted files.
	for _, path := range input.deletedPaths {
		absPath, err := r.safeWorktreePath(path)
		if err != nil {
			return nil, fmt.Errorf("merge: unsafe delete path %q: %w", path, err)
		}
		if err := os.Remove(absPath); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("merge: remove %q: %w", path, err)
		}
		r.removeEmptyParents(filepath.Dir(absPath))
	}

	if !report.HasConflicts {
		// Stage all merged files and commit.
		var pathsToAdd []string
		for _, mf := range mergedFiles {
			pathsToAdd = append(pathsToAdd, mf.path)
		}
		if len(pathsToAdd) > 0 {
			if err := r.add(pathsToAdd, nil, AddOptions{}); err != nil {
				return nil, fmt.Errorf("merge: stage: %w", err)
			}
		}

		// Stage resolved module entries and remove deleted files/modules.
		needsStagingWrite := len(input.deletedPaths) > 0 ||
			len(input.modResult.Resolved) > 0 ||
			len(input.modResult.Removed) > 0
		if needsStagingWrite {
			stg, err := r.ReadStaging()
			if err != nil {
				return nil, fmt.Errorf("merge: read staging: %w", err)
			}
			for _, p := range input.deletedPaths {
				delete(stg.Entries, p)
			}
			for modPath, commitHash := range input.modResult.Resolved {
				stg.Entries[modPath] = &StagingEntry{
					Path:     modPath,
					BlobHash: commitHash,
					Mode:     object.TreeModeModule,
				}
			}
			for _, modPath := range input.modResult.Removed {
				delete(stg.Entries, modPath)
			}
			if err := r.WriteStaging(stg); err != nil {
				return nil, fmt.Errorf("merge: write staging: %w", err)
			}
		}

		// Create merge commit with two parents using the resolved author.
		author := r.ResolveAuthor()
		mergeHash, err := r.commitMerge(
			fmt.Sprintf("Merge branch '%s'", branchName),
			author,
			input.headHash,
			input.branchHash,
		)
		if err != nil {
			return nil, fmt.Errorf("merge: commit: %w", err)
		}
		report.MergeCommit = mergeHash

		// Clean up merge state and run post-merge hook.
		r.cleanMergeState()
		_ = r.RunHook(HookPostMerge)
	} else {
		if err := r.stageConflictState(input.conflictedFiles, input.deletedPaths); err != nil {
			return nil, fmt.Errorf("merge: stage conflicts: %w", err)
		}
	}

	return report, nil
}

// mergeFastForward performs a fast-forward merge: HEAD is an ancestor of the
// target, so we simply update HEAD and check out the target tree.
func (r *Repo) mergeFastForward(branchName string, headHash, branchHash object.Hash) (report *MergeReport, err error) {
	var tx *Transaction
	defer func() {
		if err != nil && tx != nil {
			_ = tx.MarkNeedsRepair(err.Error())
		}
	}()

	headCommit, err := r.Store.ReadCommit(headHash)
	if err != nil {
		return nil, fmt.Errorf("merge: read HEAD commit: %w", err)
	}
	branchCommit, err := r.Store.ReadCommit(branchHash)
	if err != nil {
		return nil, fmt.Errorf("merge: read branch commit: %w", err)
	}

	// Update the current branch ref to point to the target.
	head, err := r.Head()
	if err != nil {
		return nil, fmt.Errorf("merge: read HEAD: %w", err)
	}
	targetEntries, err := r.FlattenTree(branchCommit.TreeHash)
	if err != nil {
		return nil, fmt.Errorf("merge: fast-forward flatten target tree: %w", err)
	}
	tx, err = r.BeginTransaction("merge-fast-forward")
	if err != nil {
		return nil, fmt.Errorf("merge: fast-forward begin transaction: %w", err)
	}
	if err := tx.AddRef(headRefForTransaction(head), headHash, branchHash); err != nil {
		return nil, fmt.Errorf("merge: fast-forward record transaction ref: %w", err)
	}
	if err := tx.AddFiles(treeEntryPaths(targetEntries)); err != nil {
		return nil, fmt.Errorf("merge: fast-forward record transaction files: %w", err)
	}
	if err := tx.Prepare(); err != nil {
		return nil, fmt.Errorf("merge: fast-forward prepare transaction: %w", err)
	}

	// Check out ONLY the delta between headCommit and branchCommit so unrelated
	// unstaged edits in the working tree are preserved untouched.
	if err := r.checkoutTreeDelta(headCommit, branchCommit); err != nil {
		return nil, fmt.Errorf("merge: fast-forward checkout: %w", err)
	}

	if strings.HasPrefix(head, "refs/") {
		if err := r.UpdateRefCAS(head, branchHash, headHash); err != nil {
			return nil, fmt.Errorf("merge: update ref %q: %w", head, err)
		}
	} else {
		if err := r.UpdateRefCAS("HEAD", branchHash, headHash); err != nil {
			return nil, fmt.Errorf("merge: update detached HEAD: %w", err)
		}
	}

	r.invalidateStatusCache()
	_ = r.RunHook(HookPostMerge)
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("merge: fast-forward commit transaction: %w", err)
	}

	return &MergeReport{
		IsFastForward: true,
		MergeCommit:   branchHash,
	}, nil
}

func (r *Repo) stageConflictState(conflicted []mergeConflictState, deletedPaths []string) error {
	stg, err := r.ReadStaging()
	if err != nil {
		return fmt.Errorf("read staging: %w", err)
	}

	for _, p := range deletedPaths {
		delete(stg.Entries, p)
	}

	for _, cf := range conflicted {
		absPath := filepath.Join(r.RootDir, filepath.FromSlash(cf.path))
		info, err := os.Stat(absPath)
		if err != nil {
			return fmt.Errorf("stat conflicted file %q: %w", cf.path, err)
		}
		data, err := os.ReadFile(absPath)
		if err != nil {
			return fmt.Errorf("read conflicted file %q: %w", cf.path, err)
		}

		blobHash, err := r.Store.WriteBlob(&object.Blob{Data: data})
		if err != nil {
			return fmt.Errorf("write conflicted blob %q: %w", cf.path, err)
		}

		entry := &StagingEntry{
			Path:           cf.path,
			BlobHash:       blobHash,
			EntityListHash: "",
			Conflict:       true,
			BaseBlobHash:   cf.baseHash,
			OursBlobHash:   cf.oursHash,
			TheirsBlobHash: cf.theirsHash,
		}
		setStagingEntryStat(entry, info, normalizeFileMode(cf.mode))
		stg.Entries[cf.path] = entry
	}

	if err := r.WriteStaging(stg); err != nil {
		return fmt.Errorf("write staging: %w", err)
	}
	return nil
}

func renderFileConflict(ours, theirs []byte) []byte {
	var buf bytes.Buffer
	buf.WriteString("<<<<<<< ours\n")
	buf.Write(ours)
	if len(ours) > 0 && ours[len(ours)-1] != '\n' {
		buf.WriteByte('\n')
	}
	buf.WriteString("=======\n")
	buf.Write(theirs)
	if len(theirs) > 0 && theirs[len(theirs)-1] != '\n' {
		buf.WriteByte('\n')
	}
	buf.WriteString(">>>>>>> theirs\n")
	return buf.Bytes()
}

// commitMerge creates a commit with two parents (for merge commits).
// This is similar to Commit() but takes explicit parent hashes instead
// of deriving them from HEAD.
func (r *Repo) commitMerge(message, author string, parent1, parent2 object.Hash) (commitHash object.Hash, err error) {
	var tx *Transaction
	defer func() {
		if err != nil && tx != nil {
			_ = tx.MarkNeedsRepair(err.Error())
		}
	}()

	stg, err := r.ReadStaging()
	if err != nil {
		return "", fmt.Errorf("merge commit: %w", err)
	}
	if len(stg.Entries) == 0 && parent1 == "" && parent2 == "" {
		return "", fmt.Errorf("merge commit: nothing staged")
	}

	treeHash, err := r.BuildTree(stg)
	if err != nil {
		return "", fmt.Errorf("merge commit: %w", err)
	}

	commitObj := &object.CommitObj{
		TreeHash:  treeHash,
		Parents:   []object.Hash{parent1, parent2},
		Author:    author,
		Timestamp: time.Now().Unix(),
		Message:   message,
	}

	commitHash, err = r.Store.WriteCommit(commitObj)
	if err != nil {
		return "", fmt.Errorf("merge commit: write: %w", err)
	}

	// Update current branch ref.
	head, err := r.Head()
	if err != nil {
		return "", fmt.Errorf("merge commit: read HEAD: %w", err)
	}
	tx, err = r.BeginTransaction("merge-commit")
	if err != nil {
		return "", fmt.Errorf("merge commit: begin transaction: %w", err)
	}
	if err := tx.AddRef(headRefForTransaction(head), parent1, commitHash); err != nil {
		return "", fmt.Errorf("merge commit: record transaction ref: %w", err)
	}
	if err := tx.AddFiles(stagingPaths(stg)); err != nil {
		return "", fmt.Errorf("merge commit: record transaction files: %w", err)
	}
	if err := tx.Prepare(); err != nil {
		return "", fmt.Errorf("merge commit: prepare transaction: %w", err)
	}
	if strings.HasPrefix(head, "refs/") {
		if err := r.UpdateRefCAS(head, commitHash, parent1); err != nil {
			return "", fmt.Errorf("merge commit: update ref %q: %w", head, err)
		}
	} else {
		if err := r.UpdateRefCAS("HEAD", commitHash, parent1); err != nil {
			return "", fmt.Errorf("merge commit: update detached HEAD: %w", err)
		}
	}

	r.invalidateStatusCache()

	r.GitShadowSyncSnapshot(message, author)
	r.recordGitShadowCommit(commitHash)
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("merge commit: commit transaction: %w", err)
	}

	return commitHash, nil
}

func headRefForTransaction(head string) string {
	if strings.HasPrefix(head, "refs/") {
		return head
	}
	return "HEAD"
}

func treeEntryPaths(entries []TreeFileEntry) []string {
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		paths = append(paths, entry.Path)
	}
	sort.Strings(paths)
	return paths
}

func stagingPaths(stg *Staging) []string {
	if stg == nil {
		return nil
	}
	paths := make([]string, 0, len(stg.Entries))
	for path := range stg.Entries {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}

// readBlobData reads a blob from the store and returns its raw data.
func (r *Repo) readBlobData(h object.Hash) ([]byte, error) {
	blob, err := r.Store.ReadBlob(h)
	if err != nil {
		return nil, fmt.Errorf("read blob %s: %w", h, err)
	}
	return blob.Data, nil
}

// indexByPath creates a map from file path to TreeFileEntry.
func indexByPath(entries []TreeFileEntry) map[string]TreeFileEntry {
	m := make(map[string]TreeFileEntry, len(entries))
	for _, e := range entries {
		m[e.Path] = e
	}
	return m
}

// indexModulesByPath creates a map from module path to TreeModuleEntry.
func indexModulesByPath(modules []TreeModuleEntry) map[string]TreeModuleEntry {
	m := make(map[string]TreeModuleEntry, len(modules))
	for _, mod := range modules {
		m[mod.Path] = mod
	}
	return m
}

// collectAllPaths returns a sorted, deduplicated list of all file paths
// across three file maps.
func collectAllPaths(base, ours, theirs map[string]TreeFileEntry) []string {
	seen := make(map[string]bool)
	for p := range base {
		seen[p] = true
	}
	for p := range ours {
		seen[p] = true
	}
	for p := range theirs {
		seen[p] = true
	}

	paths := make([]string, 0, len(seen))
	for p := range seen {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

// preflightMergeWorktree verifies before mutating any working-tree or index
// state that no staged changes would be folded into the merge commit and no
// unstaged or untracked local file colliding with merge-affected paths would be
// overwritten.
func (r *Repo) preflightMergeWorktree(affectedPaths map[string]bool) error {
	statuses, err := r.Status()
	if err != nil {
		return fmt.Errorf("merge: preflight status: %w", err)
	}
	for _, st := range statuses {
		if st.IndexStatus != StatusClean {
			return fmt.Errorf("merge: staged changes in %q would be included in merge commit; commit or unstage them first", st.Path)
		}
		if st.WorkStatus != StatusClean && affectedPaths[st.Path] {
			return fmt.Errorf("merge: local changes to %q would be overwritten by merge; commit or stash them first", st.Path)
		}
	}
	return nil
}
