package repo

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/odvcencio/graft/pkg/entity"
	"github.com/odvcencio/graft/pkg/merge"
	"github.com/odvcencio/graft/pkg/object"
)

// ThreeWayFileResult holds the outcome of a three-way merge for a single file.
type ThreeWayFileResult struct {
	Path            string
	Content         []byte
	Mode            string
	Status          string // "clean", "conflict", "added", "deleted", "unchanged"
	Conflicts       int
	EntityConflicts []merge.EntityConflictDetail
	Diagnostics     []merge.Diagnostic
	Confidence      string
}

// ThreeWayMergeResult holds the outcome of a complete three-way tree merge.
type ThreeWayMergeResult struct {
	Files           []ThreeWayFileResult
	DeletedPaths    []string
	HasConflicts    bool
	TotalConflicts  int
	ConflictDetails []string // paths with conflicts (for rebase error messages)
}

// threeWayTreeMerge performs a three-way merge across all files in three trees
// (base, ours, theirs). This is the shared logic used by merge, rebase cherry-pick,
// and rebase squash/fixup.
//
// The caller provides three maps of TreeFileEntry indexed by path, as returned
// by indexByPath(r.FlattenTree(...)).
func (r *Repo) threeWayTreeMerge(
	baseMap, oursMap, theirsMap map[string]TreeFileEntry,
) (*ThreeWayMergeResult, error) {
	allPaths := collectAllPaths(baseMap, oursMap, theirsMap)

	result := &ThreeWayMergeResult{}

	for _, path := range allPaths {
		_, inBase := baseMap[path]
		_, inOurs := oursMap[path]
		_, inTheirs := theirsMap[path]

		switch {
		case inBase && inOurs && inTheirs:
			// In all three: three-way merge (content and executable mode).
			baseMode := normalizeFileMode(baseMap[path].Mode)
			oursMode := normalizeFileMode(oursMap[path].Mode)
			theirsMode := normalizeFileMode(theirsMap[path].Mode)
			mergedMode, modeConflict := mergeThreeWayMode(baseMode, oursMode, theirsMode)

			if oursMap[path].BlobHash == theirsMap[path].BlobHash {
				if mergedMode == oursMode && !modeConflict {
					// Same content and mode, no merge needed.
					result.Files = append(result.Files, ThreeWayFileResult{
						Path:   path,
						Status: "unchanged",
					})
					continue
				}
				content, err := r.readBlobData(oursMap[path].BlobHash)
				if err != nil {
					return nil, err
				}
				status := "clean"
				conflicts := 0
				confidence := merge.MergeConfidenceStructuralClean
				if modeConflict {
					status = "conflict"
					conflicts = 1
					confidence = merge.MergeConfidenceConflictRequired
					result.HasConflicts = true
					result.TotalConflicts++
					result.ConflictDetails = append(result.ConflictDetails, path)
				}
				result.Files = append(result.Files, ThreeWayFileResult{
					Path:       path,
					Content:    content,
					Mode:       mergedMode,
					Status:     status,
					Conflicts:  conflicts,
					Confidence: confidence,
				})
				continue
			}
			if oursMap[path].BlobHash == baseMap[path].BlobHash {
				// Only theirs changed content -- take theirs with merged mode.
				content, err := r.readBlobData(theirsMap[path].BlobHash)
				if err != nil {
					return nil, err
				}
				status := "clean"
				conflicts := 0
				confidence := merge.MergeConfidenceStructuralClean
				if modeConflict {
					status = "conflict"
					conflicts = 1
					confidence = merge.MergeConfidenceConflictRequired
					result.HasConflicts = true
					result.TotalConflicts++
					result.ConflictDetails = append(result.ConflictDetails, path)
				}
				result.Files = append(result.Files, ThreeWayFileResult{
					Path:       path,
					Content:    content,
					Mode:       mergedMode,
					Status:     status,
					Conflicts:  conflicts,
					Confidence: confidence,
				})
				continue
			}
			if theirsMap[path].BlobHash == baseMap[path].BlobHash {
				// Only ours changed content -- keep ours unless theirs changed mode.
				if mergedMode == oursMode && !modeConflict {
					result.Files = append(result.Files, ThreeWayFileResult{
						Path:   path,
						Status: "unchanged",
					})
					continue
				}
				content, err := r.readBlobData(oursMap[path].BlobHash)
				if err != nil {
					return nil, err
				}
				status := "clean"
				conflicts := 0
				confidence := merge.MergeConfidenceStructuralClean
				if modeConflict {
					status = "conflict"
					conflicts = 1
					confidence = merge.MergeConfidenceConflictRequired
					result.HasConflicts = true
					result.TotalConflicts++
					result.ConflictDetails = append(result.ConflictDetails, path)
				}
				result.Files = append(result.Files, ThreeWayFileResult{
					Path:       path,
					Content:    content,
					Mode:       mergedMode,
					Status:     status,
					Conflicts:  conflicts,
					Confidence: confidence,
				})
				continue
			}
			// Both changed -- do full structural merge (preferring persisted v2 chunks).
			baseEntry := baseMap[path]
			mergeResult, err := r.mergeFileEntries(path, &baseEntry, oursMap[path], theirsMap[path])
			if err != nil {
				return nil, fmt.Errorf("merge %q: %w", path, err)
			}
			status := "clean"
			conflicts := mergeResult.ConflictCount
			confidence := mergeResult.Confidence
			if mergeResult.HasConflicts || modeConflict {
				status = "conflict"
				if modeConflict && !mergeResult.HasConflicts {
					conflicts = 1
					confidence = merge.MergeConfidenceConflictRequired
				}
				result.HasConflicts = true
				result.TotalConflicts += conflicts
				result.ConflictDetails = append(result.ConflictDetails, path)
			}
			result.Files = append(result.Files, ThreeWayFileResult{
				Path:            path,
				Content:         mergeResult.Merged,
				Mode:            mergedMode,
				Status:          status,
				Conflicts:       conflicts,
				EntityConflicts: mergeResult.EntityConflicts,
				Diagnostics:     mergeResult.Diagnostics,
				Confidence:      confidence,
			})

		case !inBase && !inOurs && inTheirs:
			// New in theirs only: add.
			content, err := r.readBlobData(theirsMap[path].BlobHash)
			if err != nil {
				return nil, err
			}
			result.Files = append(result.Files, ThreeWayFileResult{
				Path:       path,
				Content:    content,
				Mode:       normalizeFileMode(theirsMap[path].Mode),
				Status:     "added",
				Confidence: merge.MergeConfidenceStructuralClean,
			})

		case !inBase && inOurs && inTheirs:
			// Added in both.
			if oursMap[path].BlobHash == theirsMap[path].BlobHash &&
				normalizeFileMode(oursMap[path].Mode) == normalizeFileMode(theirsMap[path].Mode) {
				result.Files = append(result.Files, ThreeWayFileResult{
					Path:   path,
					Status: "unchanged",
				})
				continue
			}
			if oursMap[path].BlobHash == theirsMap[path].BlobHash {
				// Same content, conflicting executable modes added concurrently.
				oursData, err := r.readBlobData(oursMap[path].BlobHash)
				if err != nil {
					return nil, err
				}
				result.HasConflicts = true
				result.TotalConflicts++
				result.ConflictDetails = append(result.ConflictDetails, path)
				result.Files = append(result.Files, ThreeWayFileResult{
					Path:       path,
					Content:    oursData,
					Mode:       normalizeFileMode(oursMap[path].Mode),
					Status:     "conflict",
					Conflicts:  1,
					Confidence: merge.MergeConfidenceConflictRequired,
				})
				continue
			}
			mergeResult, err := r.mergeFileEntries(path, nil, oursMap[path], theirsMap[path])
			if err != nil {
				return nil, fmt.Errorf("merge %q: %w", path, err)
			}
			status := "clean"
			if mergeResult.HasConflicts {
				status = "conflict"
				result.HasConflicts = true
				result.TotalConflicts += mergeResult.ConflictCount
				result.ConflictDetails = append(result.ConflictDetails, path)
			}
			result.Files = append(result.Files, ThreeWayFileResult{
				Path:            path,
				Content:         mergeResult.Merged,
				Mode:            normalizeFileMode(oursMap[path].Mode),
				Status:          status,
				Conflicts:       mergeResult.ConflictCount,
				EntityConflicts: mergeResult.EntityConflicts,
				Diagnostics:     mergeResult.Diagnostics,
				Confidence:      mergeResult.Confidence,
			})

		case inBase && inOurs && !inTheirs:
			// Deleted by theirs.
			if oursMap[path].BlobHash == baseMap[path].BlobHash &&
				normalizeFileMode(oursMap[path].Mode) == normalizeFileMode(baseMap[path].Mode) {
				// Ours unchanged -- clean delete.
				result.Files = append(result.Files, ThreeWayFileResult{
					Path:       path,
					Status:     "deleted",
					Confidence: merge.MergeConfidenceStructuralClean,
				})
				result.DeletedPaths = append(result.DeletedPaths, path)
			} else {
				// Delete-vs-modify conflict.
				result.HasConflicts = true
				result.TotalConflicts++
				result.ConflictDetails = append(result.ConflictDetails, path)
				oursData, err := r.readBlobData(oursMap[path].BlobHash)
				if err != nil {
					return nil, err
				}
				content := oursData
				if !isBinaryContent(oursData) {
					content = renderFileConflict(oursData, nil)
				}
				result.Files = append(result.Files, ThreeWayFileResult{
					Path:       path,
					Content:    content,
					Mode:       normalizeFileMode(oursMap[path].Mode),
					Status:     "conflict",
					Conflicts:  1,
					Confidence: merge.MergeConfidenceConflictRequired,
				})
			}

		case inBase && !inOurs && inTheirs:
			// Deleted by ours.
			if theirsMap[path].BlobHash == baseMap[path].BlobHash &&
				normalizeFileMode(theirsMap[path].Mode) == normalizeFileMode(baseMap[path].Mode) {
				// Theirs unchanged -- keep deletion.
				result.Files = append(result.Files, ThreeWayFileResult{
					Path:       path,
					Status:     "deleted",
					Confidence: merge.MergeConfidenceStructuralClean,
				})
				result.DeletedPaths = append(result.DeletedPaths, path)
			} else {
				// Delete-vs-modify conflict.
				result.HasConflicts = true
				result.TotalConflicts++
				result.ConflictDetails = append(result.ConflictDetails, path)
				theirsData, err := r.readBlobData(theirsMap[path].BlobHash)
				if err != nil {
					return nil, err
				}
				content := theirsData
				if !isBinaryContent(theirsData) {
					content = renderFileConflict(nil, theirsData)
				}
				result.Files = append(result.Files, ThreeWayFileResult{
					Path:       path,
					Content:    content,
					Mode:       normalizeFileMode(theirsMap[path].Mode),
					Status:     "conflict",
					Conflicts:  1,
					Confidence: merge.MergeConfidenceConflictRequired,
				})
			}

		case !inBase && inOurs && !inTheirs:
			// Only in ours, not involved in merge target.
			result.Files = append(result.Files, ThreeWayFileResult{
				Path:   path,
				Status: "unchanged",
			})

		case inBase && !inOurs && !inTheirs:
			// Both deleted -- already gone.
			result.Files = append(result.Files, ThreeWayFileResult{
				Path:       path,
				Status:     "deleted",
				Confidence: merge.MergeConfidenceStructuralClean,
			})
			result.DeletedPaths = append(result.DeletedPaths, path)
		}
	}

	return result, nil
}

func (r *Repo) mergeFileEntries(path string, baseEntry *TreeFileEntry, oursEntry, theirsEntry TreeFileEntry) (*merge.MergeResult, error) {
	oursEL, oursOK, _ := r.ReadPersistedEntityList(oursEntry)
	theirsEL, theirsOK, _ := r.ReadPersistedEntityList(theirsEntry)
	if oursOK && theirsOK {
		if baseEntry == nil {
			emptyBase := &entity.EntityList{Language: oursEL.Language, Path: path}
			return merge.MergeEntityLists(path, nil, oursEL.Source, theirsEL.Source, emptyBase, oursEL, theirsEL)
		}
		if baseEL, baseOK, _ := r.ReadPersistedEntityList(*baseEntry); baseOK {
			return merge.MergeEntityLists(path, baseEL.Source, oursEL.Source, theirsEL.Source, baseEL, oursEL, theirsEL)
		}
	}

	var baseData []byte
	var err error
	if baseEntry != nil {
		baseData, err = r.readBlobData(baseEntry.BlobHash)
		if err != nil {
			return nil, err
		}
	}
	oursData, err := r.readBlobData(oursEntry.BlobHash)
	if err != nil {
		return nil, err
	}
	theirsData, err := r.readBlobData(theirsEntry.BlobHash)
	if err != nil {
		return nil, err
	}
	return merge.MergeFiles(path, baseData, oursData, theirsData)
}

// conflictDetailsString returns a comma-separated string of conflicted paths
// suitable for error messages.
func (r *ThreeWayMergeResult) conflictDetailsString() string {
	return strings.Join(r.ConflictDetails, ", ")
}

// applyThreeWayResult writes the merge results to the working directory:
// writing changed/conflicted/added files and removing deleted files.
func (r *Repo) applyThreeWayResult(result *ThreeWayMergeResult) error {
	for _, f := range result.Files {
		if f.Status == "unchanged" || f.Status == "deleted" {
			continue
		}
		if err := writeWorktreeFileSafe(r.RootDir, f.Path, f.Content, filePermFromMode(f.Mode)); err != nil {
			return fmt.Errorf("write %q: %w", f.Path, err)
		}
	}

	for _, path := range result.DeletedPaths {
		if err := removeWorktreeFileSafe(r.RootDir, path); err != nil {
			return fmt.Errorf("remove %q: %w", path, err)
		}
		absPath := filepath.Join(r.RootDir, filepath.FromSlash(path))
		r.removeEmptyParents(filepath.Dir(absPath))
	}

	return nil
}

func mergeThreeWayMode(baseMode, oursMode, theirsMode string) (string, bool) {
	if oursMode == theirsMode {
		return oursMode, false
	}
	if oursMode == baseMode {
		return theirsMode, false
	}
	if theirsMode == baseMode {
		return oursMode, false
	}
	return oursMode, true
}

// stageMergeResult stages all changed/added files from a three-way merge
// result and removes deleted paths from the staging area.
func (r *Repo) stageMergeResult(result *ThreeWayMergeResult) error {
	var pathsToAdd []string
	for _, f := range result.Files {
		if f.Status != "unchanged" && f.Status != "deleted" {
			pathsToAdd = append(pathsToAdd, f.Path)
		}
	}
	if len(pathsToAdd) > 0 {
		if err := r.Add(pathsToAdd); err != nil {
			return fmt.Errorf("stage: %w", err)
		}
	}
	if len(result.DeletedPaths) > 0 {
		stg, err := r.ReadStaging()
		if err != nil {
			return fmt.Errorf("read staging: %w", err)
		}
		for _, p := range result.DeletedPaths {
			delete(stg.Entries, p)
		}
		if err := r.WriteStaging(stg); err != nil {
			return fmt.Errorf("write staging: %w", err)
		}
	}
	return nil
}

// stageSequencerConflicts stages clean changes from a paused cherry-pick, rebase,
// or revert, removes cleanly deleted paths from staging, and records explicit
// Conflict staging entries (base/ours/theirs) for every conflicted path so
// --continue refuses to commit unresolved conflicts.
func (r *Repo) stageSequencerConflicts(result *ThreeWayMergeResult, baseMap, oursMap, theirsMap map[string]TreeFileEntry) error {
	var cleanPaths []string
	var conflictFiles []ThreeWayFileResult
	for _, f := range result.Files {
		switch f.Status {
		case "unchanged", "deleted":
		case "conflict":
			conflictFiles = append(conflictFiles, f)
		default:
			cleanPaths = append(cleanPaths, f.Path)
		}
	}
	if len(cleanPaths) > 0 {
		if err := r.Add(cleanPaths); err != nil {
			return fmt.Errorf("stage clean paths: %w", err)
		}
	}

	stg, err := r.ReadStaging()
	if err != nil {
		return fmt.Errorf("read staging: %w", err)
	}
	for _, p := range result.DeletedPaths {
		delete(stg.Entries, p)
	}
	for _, cf := range conflictFiles {
		absPath, err := r.safeWorktreePath(cf.Path)
		if err != nil {
			return err
		}
		info, err := os.Stat(absPath)
		if err != nil {
			return fmt.Errorf("stat conflicted file %q: %w", cf.Path, err)
		}
		data, err := ReadWorktreeFileSafe(r.RootDir, cf.Path, 0)
		if err != nil {
			return fmt.Errorf("read conflicted file %q: %w", cf.Path, err)
		}
		blobHash, err := r.Store.WriteBlob(&object.Blob{Data: data})
		if err != nil {
			return fmt.Errorf("write conflicted blob %q: %w", cf.Path, err)
		}
		entry := &StagingEntry{
			Path:           cf.Path,
			BlobHash:       blobHash,
			EntityListHash: "",
			Conflict:       true,
			BaseBlobHash:   baseMap[cf.Path].BlobHash,
			OursBlobHash:   oursMap[cf.Path].BlobHash,
			TheirsBlobHash: theirsMap[cf.Path].BlobHash,
		}
		setStagingEntryStat(entry, info, normalizeFileMode(cf.Mode))
		stg.Entries[cf.Path] = entry
	}
	return r.WriteStaging(stg)
}
