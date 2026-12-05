package repo

import (
	"context"
	"fmt"
	"sort"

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
	path string
	ent  *entity.Entity
	vec  []float32
}

// MergeTrees performs a pure object-store whole-tree structural 3-way merge
// between baseTree, oursTree, and theirsTree without touching the working tree.
//
// Beyond per-file structural merging, MergeTrees:
//  1. Resolves cross-file declaration moves + concurrent edits by matching
//     deleted/added declarations across files via BodyHash -> SkeletonHash ->
//     TurboQuant Matryoshka cosine similarity (>= 0.85), merging the concurrent
//     edit directly into the destination file and stripping the duplicate from
//     the source file.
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

	// Build merged content index so cross-file move resolution can rewrite
	// source/destination files cleanly in memory.
	fileByPath := make(map[string]*ThreeWayFileResult, len(res.Files))
	for i := range res.Files {
		fileByPath[res.Files[i].Path] = &res.Files[i]
	}

	emb := tqindex.NewStructuralEmbedder()
	oursDeleted, oursAdded, oursModified := r.collectTreeDeclDeltas(baseMap, oursMap, emb)
	theirsDeleted, theirsAdded, theirsModified := r.collectTreeDeclDeltas(baseMap, theirsMap, emb)

	// 1a. Ours moved decl from fileA -> fileB while theirs modified it in fileA.
	r.applyCrossFileMoveEdits(out, fileByPath, baseMap, oursMap, theirsMap, oursDeleted, oursAdded, theirsModified, "ours")
	// 1b. Theirs moved decl from fileA -> fileB while ours modified it in fileA.
	r.applyCrossFileMoveEdits(out, fileByPath, baseMap, theirsMap, oursMap, theirsDeleted, theirsAdded, oursModified, "theirs")

	// 2. Detect semantic-duplicate additions across oursAdded and theirsAdded.
	out.SemanticDuplicates = detectSemanticDuplicates(oursAdded, theirsAdded)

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
		}
		if inSide {
			sEL, _, _ = r.ReadOrExtractEntityList(sEntry)
		}
		var bDecls, sDecls map[string]*entity.Entity
		if bEL != nil {
			bDecls = entity.BuildEntityMap(bEL)
		}
		if sEL != nil {
			sDecls = entity.BuildEntityMap(sEL)
		}

		for key, be := range bDecls {
			if be.Kind != entity.KindDeclaration || be.Name == "" {
				continue
			}
			se, stillThere := sDecls[key]
			if !stillThere {
				vec, _ := emb.EmbedChunk(ctx, tqindex.ChunkInputFromEntity(p, "", be))
				deleted = append(deleted, movedDeclRef{path: p, ent: be, vec: vec})
			} else if se.BodyHash != be.BodyHash {
				vec, _ := emb.EmbedChunk(ctx, tqindex.ChunkInputFromEntity(p, "", se))
				modified = append(modified, movedDeclRef{path: p, ent: se, vec: vec})
			}
		}
		for key, se := range sDecls {
			if se.Kind != entity.KindDeclaration || se.Name == "" {
				continue
			}
			if _, existed := bDecls[key]; !existed {
				vec, _ := emb.EmbedChunk(ctx, tqindex.ChunkInputFromEntity(p, "", se))
				added = append(added, movedDeclRef{path: p, ent: se, vec: vec})
			}
		}
	}
	return deleted, added, modified
}

func (r *Repo) applyCrossFileMoveEdits(
	out *TreeMergeResult,
	fileByPath map[string]*ThreeWayFileResult,
	baseMap, moverMap, editorMap map[string]TreeFileEntry,
	moverDeleted, moverAdded, editorModified []movedDeclRef,
	movedBy string,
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

		// Find best matching newly added declaration in a DIFFERENT file on mover's side.
		bestIdx := -1
		bestTier := ""
		bestScore := float32(-1)
		for i, add := range moverAdded {
			if usedAdded[i] || add.path == del.path {
				continue
			}
			if add.ent.DeclKind != "" && del.ent.DeclKind != "" && add.ent.DeclKind != del.ent.DeclKind {
				continue
			}
			switch {
			case del.ent.BodyHash != "" && del.ent.BodyHash == add.ent.BodyHash:
				bestIdx, bestTier, bestScore = i, "body_hash", 1.0
			case del.ent.SkeletonHash != "" && del.ent.SkeletonHash == add.ent.SkeletonHash && bestScore < 0.99:
				bestIdx, bestTier, bestScore = i, "skeleton_hash", 0.99
			default:
				_, cos := tqindex.ComputeDrift(del.vec, add.vec)
				if cos >= CrossFileMoveMinCosine && cos > bestScore {
					bestIdx, bestTier, bestScore = i, "tq_semantic", cos
				}
			}
			if bestTier == "body_hash" {
				break
			}
		}
		if bestIdx < 0 {
			continue
		}
		usedAdded[bestIdx] = true
		dest := moverAdded[bestIdx]

		// 3-way merge the declaration body: base=del.ent.Body, ours/theirs = dest.ent.Body vs ed.ent.Body.
		var mergedBody []byte
		hasConflict := false
		if del.ent.BodyHash == dest.ent.BodyHash {
			// Pure move on mover's side; take editor's updated body cleanly!
			mergedBody = ed.ent.Body
		} else {
			d3 := diff3.Merge(del.ent.Body, dest.ent.Body, ed.ent.Body)
			mergedBody = d3.Merged
			hasConflict = d3.HasConflicts
		}

		// Patch destination file content with mergedBody.
		if err := r.patchMergedFileDecl(fileByPath, moverMap, dest.path, dest.ent.IdentityKey(), mergedBody, false, hasConflict, out); err != nil {
			continue
		}
		// Cleanly remove the moved declaration from the source file by re-merging
		// base/ours/theirs without that declaration so any delete-vs-modify conflict
		// is resolved while preserving unrelated concurrent edits in del.path.
		_ = r.remergeSourceWithoutMovedDecl(fileByPath, baseMap, moverMap, editorMap, del.path, del.ent.IdentityKey(), movedBy, out)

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

func (r *Repo) remergeSourceWithoutMovedDecl(
	fileByPath map[string]*ThreeWayFileResult,
	baseMap, moverMap, editorMap map[string]TreeFileEntry,
	path, identityKey, movedBy string,
	out *TreeMergeResult,
) error {
	fres, ok := fileByPath[path]
	if !ok {
		return nil
	}
	baseEntry, inBase := baseMap[path]
	moverEntry, inMover := moverMap[path]
	editorEntry, inEditor := editorMap[path]
	if !inBase || !inMover || !inEditor {
		return r.patchMergedFileDecl(fileByPath, baseMap, path, identityKey, nil, true, false, out)
	}

	bEL, _, err := r.ReadOrExtractEntityList(baseEntry)
	if err != nil || bEL == nil {
		return r.patchMergedFileDecl(fileByPath, baseMap, path, identityKey, nil, true, false, out)
	}
	mEL, _, err := r.ReadOrExtractEntityList(moverEntry)
	if err != nil || mEL == nil {
		return r.patchMergedFileDecl(fileByPath, baseMap, path, identityKey, nil, true, false, out)
	}
	eEL, _, err := r.ReadOrExtractEntityList(editorEntry)
	if err != nil || eEL == nil {
		return r.patchMergedFileDecl(fileByPath, baseMap, path, identityKey, nil, true, false, out)
	}

	bFiltered := filterOutEntityKey(bEL, identityKey)
	mFiltered := filterOutEntityKey(mEL, identityKey)
	eFiltered := filterOutEntityKey(eEL, identityKey)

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
		return r.patchMergedFileDecl(fileByPath, baseMap, path, identityKey, nil, true, false, out)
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

func filterOutEntityKey(el *entity.EntityList, identityKey string) *entity.EntityList {
	if el == nil {
		return nil
	}
	cp := *el
	cp.Entities = make([]entity.Entity, 0, len(el.Entities))
	for _, ent := range el.Entities {
		if ent.Kind == entity.KindDeclaration && ent.IdentityKey() == identityKey {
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
		// If removing the moved declaration resolved a source-file delete-vs-modify conflict,
		// keep status clean when no conflict markers remain.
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

func detectSemanticDuplicates(oursAdded, theirsAdded []movedDeclRef) []SemanticDuplicateAdvisory {
	if len(oursAdded) == 0 || len(theirsAdded) == 0 {
		return nil
	}
	var advisories []SemanticDuplicateAdvisory
	for _, o := range oursAdded {
		for _, th := range theirsAdded {
			// Same path & identity key is handled directly by 3-way entity merge.
			if o.path == th.path && o.ent.IdentityKey() == th.ent.IdentityKey() {
				continue
			}
			if o.ent.DeclKind != "" && th.ent.DeclKind != "" && o.ent.DeclKind != th.ent.DeclKind {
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
			return advisories[i].OursPath < advisories[j].OursPath
		}
		return advisories[i].CosineSim > advisories[j].CosineSim
	})
	return advisories
}
