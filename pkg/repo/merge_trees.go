package repo

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/odvcencio/graft/pkg/diff3"
	"github.com/odvcencio/graft/pkg/entity"
	"github.com/odvcencio/graft/pkg/merge"
	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/tqindex"
)

const (
	// CrossFileMoveMinCosine is the TurboQuant cosine similarity threshold for
	// matching a moved declaration across files when BodyHash and SkeletonHash differ.
	CrossFileMoveMinCosine float32 = 0.85
	// CrossFileMoveMinMargin requires a unique semantic match over the runner-up.
	CrossFileMoveMinMargin float32 = 0.05
	// SemanticDuplicateMinCosine is the TurboQuant cosine similarity threshold for
	// emitting a non-blocking semantic-duplicate-candidate advisory during MergeTrees.
	SemanticDuplicateMinCosine float32 = 0.88
)

// CrossFileMoveResolution records a declaration moved to another file on one
// side while concurrently edited in its original file on the other side.
type CrossFileMoveResolution struct {
	FromPath    string `json:"from_path"`
	ToPath      string `json:"to_path"`
	IdentityKey string `json:"identity_key"`
	Name        string `json:"name"`
	MovedBy     string `json:"moved_by"` // "ours" or "theirs"
	MatchTier   string `json:"match_tier"`
	HasConflict bool   `json:"has_conflict"`
}

// SemanticDuplicateAdvisory warns when ours and theirs concurrently add
// distinct declarations whose TurboQuant embeddings are highly similar.
type SemanticDuplicateAdvisory struct {
	OursPath        string  `json:"ours_path"`
	OursKey         string  `json:"ours_key"`
	OursName        string  `json:"ours_name"`
	TheirsPath      string  `json:"theirs_path"`
	TheirsKey       string  `json:"theirs_key"`
	TheirsName      string  `json:"theirs_name"`
	CosineSim       float32 `json:"cosine_sim"`
	Code            string  `json:"code"`
	AdvisoryMessage string  `json:"message"`
}

// TreeMergeResult extends ThreeWayMergeResult with whole-tree structural
// lineage resolutions and semantic advisories.
type TreeMergeResult struct {
	*ThreeWayMergeResult
	CrossFileMoves     []CrossFileMoveResolution   `json:"cross_file_moves,omitempty"`
	SemanticDuplicates []SemanticDuplicateAdvisory `json:"semantic_duplicates,omitempty"`
}

type movedDeclRef struct {
	path      string
	ent       *entity.Entity
	vec       []float32
	bodyLen   int
	bodyLines int
}

// MergeTrees performs a pure object-store whole-tree structural 3-way merge
// between baseTree, oursTree, and theirsTree without touching the working tree.
//
// Beyond per-file structural merging, MergeTrees:
//  1. Resolves cross-file declaration moves + concurrent edits by matching
//     deleted/added declarations across files via BodyHash -> SkeletonHash ->
//     TurboQuant Matryoshka cosine similarity (>= 0.85), merging the concurrent
//     edit directly into the destination file and stripping moved declarations
//     from the source file (handling multi-decl moves and source-file deletions).
//  2. Emits non-blocking semantic-duplicate-candidate advisories when ours and
//     theirs concurrently introduce distinct declarations with TQ similarity >= 0.88.
func (r *Repo) MergeTrees(baseTree, oursTree, theirsTree object.Hash) (*TreeMergeResult, error) {
	baseEntries, err := r.FlattenTree(baseTree)
	if err != nil {
		return nil, fmt.Errorf("merge trees: flatten base: %w", err)
	}
	oursEntries, err := r.FlattenTree(oursTree)
	if err != nil {
		return nil, fmt.Errorf("merge trees: flatten ours: %w", err)
	}
	theirsEntries, err := r.FlattenTree(theirsTree)
	if err != nil {
		return nil, fmt.Errorf("merge trees: flatten theirs: %w", err)
	}

	baseMap := indexByPath(baseEntries)
	oursMap := indexByPath(oursEntries)
	theirsMap := indexByPath(theirsEntries)

	res, err := r.threeWayTreeMerge(baseMap, oursMap, theirsMap)
	if err != nil {
		return nil, err
	}

	out := &TreeMergeResult{ThreeWayMergeResult: res}

	fileByPath := make(map[string]*ThreeWayFileResult, len(res.Files))
	for i := range res.Files {
		fileByPath[res.Files[i].Path] = &res.Files[i]
	}

	emb := tqindex.NewStructuralEmbedder()
	oursDeleted, oursAdded, oursModified := r.collectTreeDeclDeltas(baseMap, oursMap, emb)
	theirsDeleted, theirsAdded, theirsModified := r.collectTreeDeclDeltas(baseMap, theirsMap, emb)

	movedAddedOurs := make(map[string]bool)
	movedAddedTheirs := make(map[string]bool)
	removedOursBySource := make(map[string]map[string]bool)
	removedTheirsBySource := make(map[string]map[string]bool)

	// 1a. Ours moved decl from fileA -> fileB while theirs modified it in fileA.
	r.applyCrossFileMoveEdits(out, fileByPath, oursMap, oursDeleted, oursAdded, theirsModified, "ours", movedAddedOurs, removedOursBySource)
	// 1b. Theirs moved decl from fileA -> fileB while ours modified it in fileA.
	r.applyCrossFileMoveEdits(out, fileByPath, theirsMap, theirsDeleted, theirsAdded, oursModified, "theirs", movedAddedTheirs, removedTheirsBySource)

	// Re-merge each affected source file ONCE with the cumulative set of moved
	// declarations removed so multi-declaration moves never resurrect earlier moves.
	allAffectedSources := make(map[string]struct{}, len(removedOursBySource)+len(removedTheirsBySource))
	for p := range removedOursBySource {
		allAffectedSources[p] = struct{}{}
	}
	for p := range removedTheirsBySource {
		allAffectedSources[p] = struct{}{}
	}
	sortedSources := make([]string, 0, len(allAffectedSources))
	for p := range allAffectedSources {
		sortedSources = append(sortedSources, p)
	}
	sort.Strings(sortedSources)

	for _, srcPath := range sortedSources {
		combinedRemoved := make(map[string]bool)
		movedBy := "ours"
		if len(removedTheirsBySource[srcPath]) > 0 && len(removedOursBySource[srcPath]) == 0 {
			movedBy = "theirs"
		}
		for k := range removedOursBySource[srcPath] {
			combinedRemoved[k] = true
		}
		for k := range removedTheirsBySource[srcPath] {
			combinedRemoved[k] = true
		}
		moverMap, editorMap := oursMap, theirsMap
		if movedBy == "theirs" {
			moverMap, editorMap = theirsMap, oursMap
		}
		_ = r.remergeSourceWithoutMovedDecls(fileByPath, baseMap, moverMap, editorMap, srcPath, combinedRemoved, movedBy, out)
	}

	// 2. Detect semantic-duplicate additions across non-moved oursAdded and theirsAdded.
	out.SemanticDuplicates = detectSemanticDuplicates(oursAdded, theirsAdded, movedAddedOurs, movedAddedTheirs)

	return out, nil
}

func (r *Repo) collectTreeDeclDeltas(
	baseMap, sideMap map[string]TreeFileEntry,
	emb tqindex.Embedder,
) (deleted, added, modified []movedDeclRef) {
	ctx := context.Background()
	paths := collectAllPaths(baseMap, sideMap, nil)
	for _, p := range paths {
		bEntry, inBase := baseMap[p]
		sEntry, inSide := sideMap[p]
		if inBase && inSide && bEntry.BlobHash == sEntry.BlobHash {
			continue
		}
		var bEL, sEL *entity.EntityList
		if inBase {
			bEL, _, _ = r.ReadOrExtractEntityList(bEntry)
			bEL = entity.CollapseSubChunks(bEL, nil)
		}
		if inSide {
			sEL, _, _ = r.ReadOrExtractEntityList(sEntry)
			sEL = entity.CollapseSubChunks(sEL, nil)
		}
		var bDecls, sDecls map[string]*entity.Entity
		if bEL != nil {
			bDecls = entity.BuildEntityMap(bEL)
		}
		if sEL != nil {
			sDecls = entity.BuildEntityMap(sEL)
		}

		// Iterate in deterministic slice order (never random Go map order).
		if bEL != nil {
			for i := range bEL.Entities {
				be := &bEL.Entities[i]
				if be.Kind != entity.KindDeclaration || be.Name == "" || be.IsSubChunk() {
					continue
				}
				key := be.IdentityKey()
				se, stillThere := sDecls[key]
				if !stillThere {
					in := tqindex.ChunkInputFromEntity("", "", be)
					vec, _ := emb.EmbedChunk(ctx, in)
					bodyStr := string(be.Body)
					deleted = append(deleted, movedDeclRef{
						path:      p,
						ent:       be,
						vec:       vec,
						bodyLen:   len(strings.TrimSpace(bodyStr)),
						bodyLines: strings.Count(bodyStr, "\n") + 1,
					})
				} else if se.BodyHash != be.BodyHash {
					in := tqindex.ChunkInputFromEntity("", "", se)
					vec, _ := emb.EmbedChunk(ctx, in)
					bodyStr := string(se.Body)
					modified = append(modified, movedDeclRef{
						path:      p,
						ent:       se,
						vec:       vec,
						bodyLen:   len(strings.TrimSpace(bodyStr)),
						bodyLines: strings.Count(bodyStr, "\n") + 1,
					})
				}
			}
		}
		if sEL != nil {
			for i := range sEL.Entities {
				se := &sEL.Entities[i]
				if se.Kind != entity.KindDeclaration || se.Name == "" || se.IsSubChunk() {
					continue
				}
				key := se.IdentityKey()
				if _, existed := bDecls[key]; !existed {
					in := tqindex.ChunkInputFromEntity("", "", se)
					vec, _ := emb.EmbedChunk(ctx, in)
					bodyStr := string(se.Body)
					added = append(added, movedDeclRef{
						path:      p,
						ent:       se,
						vec:       vec,
						bodyLen:   len(strings.TrimSpace(bodyStr)),
						bodyLines: strings.Count(bodyStr, "\n") + 1,
					})
				}
			}
		}
	}
	return deleted, added, modified
}

func (r *Repo) applyCrossFileMoveEdits(
	out *TreeMergeResult,
	fileByPath map[string]*ThreeWayFileResult,
	moverMap map[string]TreeFileEntry,
	moverDeleted, moverAdded, editorModified []movedDeclRef,
	movedBy string,
	movedAddedKeys map[string]bool,
	removedBySource map[string]map[string]bool,
) {
	if len(moverDeleted) == 0 || len(moverAdded) == 0 || len(editorModified) == 0 {
		return
	}

	edByPathKey := make(map[string]movedDeclRef, len(editorModified))
	for _, ed := range editorModified {
		edByPathKey[ed.path+"\x00"+ed.ent.IdentityKey()] = ed
	}

	usedAdded := make(map[int]bool)
	for _, del := range moverDeleted {
		ed, editedOnOtherSide := edByPathKey[del.path+"\x00"+del.ent.IdentityKey()]
		if !editedOnOtherSide {
			continue
		}

		delExt := strings.ToLower(filepath.Ext(del.path))
		bestIdx := -1
		bestTier := ""
		bestScore := float32(-1)
		secondScore := float32(-1)
		exactBodyMatches := 0
		exactSkelMatches := 0

		for i, add := range moverAdded {
			if usedAdded[i] || add.path == del.path {
				continue
			}
			if delExt != "" && !strings.EqualFold(filepath.Ext(add.path), delExt) {
				continue
			}
			if add.ent.DeclKind != "" && del.ent.DeclKind != "" && add.ent.DeclKind != del.ent.DeclKind {
				continue
			}
			if del.ent.BodyHash != "" && del.ent.BodyHash == add.ent.BodyHash {
				exactBodyMatches++
				bestIdx, bestTier, bestScore = i, "body_hash", 1.0
				continue
			}
			if exactBodyMatches > 0 {
				continue
			}
			if del.ent.SkeletonHash != "" && del.ent.SkeletonHash == add.ent.SkeletonHash &&
				(del.bodyLen >= 64 || del.bodyLines >= 3) && (add.bodyLen >= 64 || add.bodyLines >= 3) {
				exactSkelMatches++
				bestIdx, bestTier, bestScore = i, "skeleton_hash", 0.99
				continue
			}
			if exactSkelMatches > 0 {
				continue
			}
			if del.bodyLen < 64 && del.bodyLines < 3 {
				continue
			}
			if add.bodyLen < 64 && add.bodyLines < 3 {
				continue
			}
			_, cos := tqindex.ComputeDrift(del.vec, add.vec)
			if cos > bestScore {
				secondScore = bestScore
				bestScore = cos
				bestIdx = i
				bestTier = "tq_semantic"
			} else if cos > secondScore {
				secondScore = cos
			}
		}

		if bestIdx < 0 {
			continue
		}
		if exactBodyMatches > 1 || (exactBodyMatches == 0 && exactSkelMatches > 1) {
			continue
		}
		if bestTier == "tq_semantic" {
			if bestScore < CrossFileMoveMinCosine {
				continue
			}
			if secondScore >= CrossFileMoveMinCosine && bestScore-secondScore < CrossFileMoveMinMargin {
				continue
			}
		}

		usedAdded[bestIdx] = true
		dest := moverAdded[bestIdx]
		movedAddedKeys[dest.path+"\x00"+dest.ent.IdentityKey()] = true

		var mergedBody []byte
		hasConflict := false
		if del.ent.BodyHash == dest.ent.BodyHash {
			mergedBody = ed.ent.Body
		} else {
			d3 := diff3.Merge(del.ent.Body, dest.ent.Body, ed.ent.Body)
			mergedBody = d3.Merged
			hasConflict = d3.HasConflicts
		}

		if err := r.patchMergedFileDecl(fileByPath, moverMap, dest.path, dest.ent.IdentityKey(), mergedBody, false, hasConflict, out); err != nil {
			continue
		}
		if removedBySource[del.path] == nil {
			removedBySource[del.path] = make(map[string]bool)
		}
		removedBySource[del.path][del.ent.IdentityKey()] = true

		out.CrossFileMoves = append(out.CrossFileMoves, CrossFileMoveResolution{
			FromPath:    del.path,
			ToPath:      dest.path,
			IdentityKey: del.ent.IdentityKey(),
			Name:        dest.ent.Name,
			MovedBy:     movedBy,
			MatchTier:   bestTier,
			HasConflict: hasConflict,
		})
	}
}

func (r *Repo) remergeSourceWithoutMovedDecls(
	fileByPath map[string]*ThreeWayFileResult,
	baseMap, moverMap, editorMap map[string]TreeFileEntry,
	path string,
	removedKeys map[string]bool,
	movedBy string,
	out *TreeMergeResult,
) error {
	fres, ok := fileByPath[path]
	if !ok || len(removedKeys) == 0 {
		return nil
	}
	baseEntry, inBase := baseMap[path]
	moverEntry, inMover := moverMap[path]
	editorEntry, inEditor := editorMap[path]

	// Case 1: mover deleted the entire source file (e.g. single-function file whose
	// only declaration was moved to another file while editor edited that function).
	if inBase && !inMover && inEditor {
		bEL, _, bErr := r.ReadOrExtractEntityList(baseEntry)
		eEL, _, eErr := r.ReadOrExtractEntityList(editorEntry)
		if bErr == nil && eErr == nil && bEL != nil && eEL != nil {
			bFiltered := filterOutEntityKeys(entity.CollapseSubChunks(bEL, nil), removedKeys)
			eFiltered := filterOutEntityKeys(entity.CollapseSubChunks(eEL, nil), removedKeys)
			if !hasRemainingEditsOutsideRemoved(bFiltered, eFiltered) {
				fres.Content = nil
				fres.Status = "deleted"
				fres.Conflicts = 0
				fres.EntityConflicts = nil
				fres.Confidence = merge.MergeConfidenceStructuralClean
				appendUniquePath(&out.DeletedPaths, path)
				recomputeTreeConflictSummary(out.ThreeWayMergeResult)
				return nil
			}
			// Editor still made unmoved changes in the deleted file: keep conflict
			// only on the remaining unmoved content.
			rem := entity.Reconstruct(eFiltered)
			if movedBy == "ours" {
				fres.Content = renderFileConflict(nil, rem)
			} else {
				fres.Content = renderFileConflict(rem, nil)
			}
			recomputeTreeConflictSummary(out.ThreeWayMergeResult)
			return nil
		}
	}

	if !inBase || !inMover || !inEditor {
		for k := range removedKeys {
			_ = r.patchMergedFileDecl(fileByPath, baseMap, path, k, nil, true, false, out)
		}
		return nil
	}

	bEL, _, err := r.ReadOrExtractEntityList(baseEntry)
	if err != nil || bEL == nil {
		return err
	}
	mEL, _, err := r.ReadOrExtractEntityList(moverEntry)
	if err != nil || mEL == nil {
		return err
	}
	eEL, _, err := r.ReadOrExtractEntityList(editorEntry)
	if err != nil || eEL == nil {
		return err
	}

	bFiltered := filterOutEntityKeys(entity.CollapseSubChunks(bEL, nil), removedKeys)
	mFiltered := filterOutEntityKeys(entity.CollapseSubChunks(mEL, nil), removedKeys)
	eFiltered := filterOutEntityKeys(entity.CollapseSubChunks(eEL, nil), removedKeys)

	var oursEL, theirsEL *entity.EntityList
	if movedBy == "ours" {
		oursEL, theirsEL = mFiltered, eFiltered
	} else {
		oursEL, theirsEL = eFiltered, mFiltered
	}

	mr, err := merge.MergeEntityLists(
		path,
		entity.Reconstruct(bFiltered),
		entity.Reconstruct(oursEL),
		entity.Reconstruct(theirsEL),
		bFiltered,
		oursEL,
		theirsEL,
	)
	if err != nil {
		return err
	}
	fres.Content = mr.Merged
	fres.Conflicts = mr.ConflictCount
	fres.EntityConflicts = mr.EntityConflicts
	fres.Diagnostics = mr.Diagnostics
	fres.Confidence = mr.Confidence
	if mr.HasConflicts {
		fres.Status = "conflict"
	} else {
		fres.Status = "clean"
	}
	recomputeTreeConflictSummary(out.ThreeWayMergeResult)
	return nil
}

func hasRemainingEditsOutsideRemoved(baseFiltered, editorFiltered *entity.EntityList) bool {
	bMap := entity.BuildEntityMap(baseFiltered)
	eMap := entity.BuildEntityMap(editorFiltered)
	if len(bMap) != len(eMap) {
		return true
	}
	for k, be := range bMap {
		if be.Kind != entity.KindDeclaration {
			continue
		}
		ee, ok := eMap[k]
		if !ok || ee.BodyHash != be.BodyHash {
			return true
		}
	}
	return false
}

func appendUniquePath(paths *[]string, p string) {
	for _, existing := range *paths {
		if existing == p {
			return
		}
	}
	*paths = append(*paths, p)
	sort.Strings(*paths)
}

func filterOutEntityKeys(el *entity.EntityList, keys map[string]bool) *entity.EntityList {
	if el == nil {
		return nil
	}
	cp := *el
	cp.Entities = make([]entity.Entity, 0, len(el.Entities))
	for _, ent := range el.Entities {
		if ent.Kind == entity.KindDeclaration && keys[ent.IdentityKey()] {
			continue
		}
		cp.Entities = append(cp.Entities, ent)
	}
	return &cp
}

func (r *Repo) patchMergedFileDecl(
	fileByPath map[string]*ThreeWayFileResult,
	fallbackMap map[string]TreeFileEntry,
	path, identityKey string,
	replacementBody []byte,
	remove bool,
	hasConflict bool,
	out *TreeMergeResult,
) error {
	fres, ok := fileByPath[path]
	if !ok {
		return fmt.Errorf("file %s not in merge result", path)
	}
	src := fres.Content
	if len(src) == 0 {
		if entry, exists := fallbackMap[path]; exists && entry.BlobHash != "" {
			data, err := r.readBlobData(entry.BlobHash)
			if err != nil {
				return err
			}
			src = data
		}
	}
	if len(src) == 0 {
		return fmt.Errorf("empty source for %s", path)
	}

	el, err := entity.Extract(path, src)
	if err != nil || el == nil {
		return fmt.Errorf("extract %s: %w", path, err)
	}
	el = entity.CollapseSubChunks(el, nil)

	changed := false
	newEntities := make([]entity.Entity, 0, len(el.Entities))
	for _, ent := range el.Entities {
		if ent.Kind == entity.KindDeclaration && ent.IdentityKey() == identityKey {
			changed = true
			if remove {
				continue
			}
			ent.Body = replacementBody
			ent.BodyHash = ""
		}
		newEntities = append(newEntities, ent)
	}
	if !changed {
		return nil
	}
	el.Entities = newEntities
	fres.Content = entity.Reconstruct(el)
	if hasConflict {
		if fres.Status != "conflict" {
			fres.Status = "conflict"
			out.HasConflicts = true
			out.TotalConflicts++
			out.ConflictDetails = append(out.ConflictDetails, path)
		}
		fres.Conflicts++
		fres.Confidence = merge.MergeConfidenceConflictRequired
	} else if fres.Status == "unchanged" || fres.Status == "conflict" {
		if fres.Status == "conflict" && remove && !containsConflictMarkers(fres.Content) {
			fres.Status = "clean"
			fres.Conflicts = 0
			fres.EntityConflicts = nil
			fres.Confidence = merge.MergeConfidenceStructuralClean
			recomputeTreeConflictSummary(out.ThreeWayMergeResult)
		} else if fres.Status == "unchanged" {
			fres.Status = "clean"
			fres.Confidence = merge.MergeConfidenceStructuralClean
		}
	}
	return nil
}

func containsConflictMarkers(data []byte) bool {
	return len(data) > 0 && (indexBytes(data, []byte("<<<<<<<")) >= 0 || indexBytes(data, []byte(">>>>>>>")) >= 0)
}

func indexBytes(haystack, needle []byte) int {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return -1
	}
	for i := 0; i <= len(haystack)-len(needle); i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func recomputeTreeConflictSummary(res *ThreeWayMergeResult) {
	res.HasConflicts = false
	res.TotalConflicts = 0
	res.ConflictDetails = nil
	for _, f := range res.Files {
		if f.Status == "conflict" || f.Conflicts > 0 {
			res.HasConflicts = true
			if f.Conflicts > 0 {
				res.TotalConflicts += f.Conflicts
			} else {
				res.TotalConflicts++
			}
			res.ConflictDetails = append(res.ConflictDetails, f.Path)
		}
	}
}

func detectSemanticDuplicates(oursAdded, theirsAdded []movedDeclRef, movedOurs, movedTheirs map[string]bool) []SemanticDuplicateAdvisory {
	if len(oursAdded) == 0 || len(theirsAdded) == 0 {
		return nil
	}
	var advisories []SemanticDuplicateAdvisory
	for _, o := range oursAdded {
		if o.bodyLen < 64 && o.bodyLines < 3 {
			continue
		}
		if movedOurs[o.path+"\x00"+o.ent.IdentityKey()] {
			continue
		}
		for _, th := range theirsAdded {
			if th.bodyLen < 64 && th.bodyLines < 3 {
				continue
			}
			if movedTheirs[th.path+"\x00"+th.ent.IdentityKey()] {
				continue
			}
			if o.path == th.path && o.ent.IdentityKey() == th.ent.IdentityKey() {
				continue
			}
			if o.ent.DeclKind != "" && th.ent.DeclKind != "" && o.ent.DeclKind != th.ent.DeclKind {
				continue
			}
			// Avoid flagging standard interface method implementations on distinct receivers.
			if o.ent.Receiver != "" && th.ent.Receiver != "" && o.ent.Receiver != th.ent.Receiver && o.ent.Name == th.ent.Name {
				continue
			}
			_, cos := tqindex.ComputeDrift(o.vec, th.vec)
			if cos >= SemanticDuplicateMinCosine {
				advisories = append(advisories, SemanticDuplicateAdvisory{
					OursPath:        o.path,
					OursKey:         o.ent.IdentityKey(),
					OursName:        o.ent.Name,
					TheirsPath:      th.path,
					TheirsKey:       th.ent.IdentityKey(),
					TheirsName:      th.ent.Name,
					CosineSim:       cos,
					Code:            "semantic-duplicate-candidate",
					AdvisoryMessage: fmt.Sprintf("possible duplicate addition: %s::%s and %s::%s (TQ cosine %.2f)", o.path, o.ent.Name, th.path, th.ent.Name, cos),
				})
			}
		}
	}
	sort.Slice(advisories, func(i, j int) bool {
		if advisories[i].CosineSim == advisories[j].CosineSim {
			if advisories[i].OursPath == advisories[j].OursPath {
				return advisories[i].TheirsPath < advisories[j].TheirsPath
			}
			return advisories[i].OursPath < advisories[j].OursPath
		}
		return advisories[i].CosineSim > advisories[j].CosineSim
	})
	return advisories
}
