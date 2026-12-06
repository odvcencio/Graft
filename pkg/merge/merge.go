// Package merge implements graft's structural merge engine, which operates at
// the entity level (functions, types, imports). Cross-entity matching — clean
// merges of independent additions, deletions, and renames — works for any
// language gotreesitter can parse. Deeper intra-entity set-union merging
// (struct fields, import blocks) is language-specific: most complete for Go,
// partial for Rust and TypeScript, and a line-level diff3 fallback elsewhere.
package merge

import (
	"bytes"
	"path/filepath"
	"strings"

	"github.com/odvcencio/graft/pkg/diff3"
	"github.com/odvcencio/graft/pkg/entity"
)

// MergeStats tracks counts of entity dispositions during a structural merge.
type MergeStats struct {
	TotalEntities  int
	Unchanged      int
	OursModified   int
	TheirsModified int
	BothModified   int
	Added          int
	Deleted        int
	Conflicts      int
}

const (
	MergeConfidenceStructuralClean           = "structural_clean"
	MergeConfidenceStructuralWithDiagnostics = "structural_with_diagnostics"
	MergeConfidenceTextFallback              = "text_fallback"
	MergeConfidenceConflictRequired          = "conflict_required"
)

// MergeResult holds the output of a structural three-way merge.
type MergeResult struct {
	Merged          []byte
	HasConflicts    bool
	ConflictCount   int
	Stats           MergeStats
	EntityConflicts []EntityConflictDetail
	Diagnostics     []Diagnostic
	Confidence      string
}

// MergeFiles performs a structural three-way merge of source files.
// It extracts entities from base, ours, and theirs, matches them by identity,
// resolves each entity's disposition, and reconstructs the merged output.
func MergeFiles(path string, base, ours, theirs []byte) (*MergeResult, error) {
	if isBinaryContent(base) || isBinaryContent(ours) || isBinaryContent(theirs) {
		return mergeBinaryFallback(base, ours, theirs), nil
	}

	baseEL, baseErr := entity.Extract(path, base)
	oursEL, oursErr := entity.Extract(path, ours)
	theirsEL, theirsErr := entity.Extract(path, theirs)
	if baseErr != nil || oursErr != nil || theirsErr != nil {
		return mergeTextFallback(base, ours, theirs), nil
	}
	return MergeEntityLists(path, base, ours, theirs, baseEL, oursEL, theirsEL)
}

// MergeEntityLists performs a structural three-way merge using pre-extracted or
// persisted EntityLists (avoiding redundant tree-sitter parses on base/ours/theirs
// when v2 chunk objects are already in the repository store).
func MergeEntityLists(path string, base, ours, theirs []byte, baseEL, oursEL, theirsEL *entity.EntityList) (*MergeResult, error) {
	if isBinaryContent(base) || isBinaryContent(ours) || isBinaryContent(theirs) {
		return mergeBinaryFallback(base, ours, theirs), nil
	}
	if baseEL == nil || oursEL == nil || theirsEL == nil {
		return mergeTextFallback(base, ours, theirs), nil
	}
	if (len(base) > 0 && !hasDeclaration(baseEL)) || !hasDeclaration(oursEL) || !hasDeclaration(theirsEL) {
		// If any non-empty side has no declaration entities, structural matching
		// becomes unreliable. Prefer a safe line-level three-way merge.
		return mergeTextFallback(base, ours, theirs), nil
	}

	// Normalize sub-chunk granularity across base/ours/theirs so a declaration
	// crossing the 120-line/4KiB threshold on one side never produces duplicate
	// sub-chunk insertions or header-only 3-way merges.
	norm := entity.NormalizeSubChunkGranularity(baseEL, oursEL, theirsEL)
	baseEL, oursEL, theirsEL = norm[0], norm[1], norm[2]

	matches := MatchEntities(baseEL, oursEL, theirsEL)

	language := DetectLanguage(path)

	var resolved []ResolvedEntity
	var stats MergeStats
	var entityConflicts []EntityConflictDetail
	stats.TotalEntities = len(matches)

	for _, m := range matches {
		switch m.Disposition {
		case Unchanged:
			if m.Base != nil {
				resolved = append(resolved, ResolvedEntity{
					Entity: *m.Base,
				})
			}
			// If base is nil (both deleted from empty), skip.
			stats.Unchanged++

		case OursOnly:
			resolved = append(resolved, ResolvedEntity{
				Entity: *m.Ours,
			})
			stats.OursModified++

		case TheirsOnly:
			resolved = append(resolved, ResolvedEntity{
				Entity: *m.Theirs,
			})
			stats.TheirsModified++

		case BothSame:
			resolved = append(resolved, ResolvedEntity{
				Entity: *m.Ours,
			})
			stats.BothModified++

		case AddedOurs:
			resolved = append(resolved, ResolvedEntity{
				Entity: *m.Ours,
			})
			stats.Added++

		case AddedTheirs:
			resolved = append(resolved, ResolvedEntity{
				Entity: *m.Theirs,
			})
			stats.Added++

		case DeletedOurs, DeletedTheirs:
			// Interstitials whose identity keys shifted because a new entity
			// was inserted between their neighbors are not truly deleted —
			// keep the base version to preserve whitespace separators.
			if m.Base != nil && m.Base.Kind == entity.KindInterstitial {
				resolved = append(resolved, ResolvedEntity{
					Entity: *m.Base,
				})
				stats.Unchanged++
			} else {
				// Real deletion — omit from output.
				stats.Deleted++
			}

		case Conflict:
			re := resolveConflict(m, language)
			resolved = append(resolved, re)
			if re.Conflict {
				stats.Conflicts++
				entityConflicts = append(entityConflicts, buildConflictDetail(m, ConflictTypeBothModified))
			} else {
				stats.BothModified++
			}

		case DeleteVsModify:
			re := resolveDeleteVsModify(m)
			resolved = append(resolved, re)
			stats.Conflicts++
			entityConflicts = append(entityConflicts, buildConflictDetail(m, ConflictTypeDeleteVsModify))

		case RenamedOurs:
			re := resolveRenamed(m, language, true)
			resolved = append(resolved, re)
			if re.Conflict {
				stats.Conflicts++
				entityConflicts = append(entityConflicts, buildConflictDetail(m, ConflictTypeRenameConflict))
			} else {
				stats.OursModified++
			}

		case RenamedTheirs:
			re := resolveRenamed(m, language, false)
			resolved = append(resolved, re)
			if re.Conflict {
				stats.Conflicts++
				entityConflicts = append(entityConflicts, buildConflictDetail(m, ConflictTypeRenameConflict))
			} else {
				stats.TheirsModified++
			}
		}
	}

	merged := Reconstruct(resolved)

	conflictCount := 0
	for _, re := range resolved {
		if re.Conflict {
			conflictCount++
		}
	}

	result := &MergeResult{
		Merged:          merged,
		HasConflicts:    conflictCount > 0,
		ConflictCount:   conflictCount,
		Stats:           stats,
		EntityConflicts: entityConflicts,
	}

	// Run post-merge language rules.
	if language != "" {
		for _, rule := range DefaultRegistry.RulesFor(language) {
			diags := rule.Apply(&MergeRuleContext{
				Base:     baseEL.Entities,
				Ours:     oursEL.Entities,
				Theirs:   theirsEL.Entities,
				Matched:  matches,
				Result:   result,
				Language: language,
				Path:     path,
			})
			result.Diagnostics = append(result.Diagnostics, diags...)
		}
	}

	// Cross-entity validation: a symbol renamed or removed on one side but still
	// referenced by the other, left undefined in the merged output, is a
	// silently-broken "clean" merge. Surface it as a conflict.
	if !result.HasConflicts {
		if diags := crossEntityOrphanDiagnostics(path, result.Merged, ours, theirs, matches); len(diags) > 0 {
			result.HasConflicts = true
			result.ConflictCount += len(diags)
			result.Diagnostics = append(result.Diagnostics, diags...)
		}
	}
	result.Confidence = classifyStructuralMergeConfidence(result)

	// Post-merge validation gate: if the structural merge introduced a syntax
	// error that neither input side had, do not present it as clean. Fall back
	// to a line-level three-way merge and flag it, so non-parsing output is
	// never written as a clean structural merge.
	if !result.HasConflicts && mergeIntroducedSyntaxError(path, result.Merged, ours, theirs) {
		fb := mergeTextFallback(base, ours, theirs)
		fb.Diagnostics = append(fb.Diagnostics, Diagnostic{
			Severity: DiagWarning,
			Message:  "structural merge produced invalid syntax; fell back to line-level merge",
			Rule:     "post-merge-syntax-gate",
		})
		fb.Confidence = MergeConfidenceTextFallback
		if fb.HasConflicts {
			fb.Confidence = MergeConfidenceConflictRequired
		}
		return fb, nil
	}

	return result, nil
}

func classifyStructuralMergeConfidence(result *MergeResult) string {
	if result == nil {
		return ""
	}
	if result.HasConflicts {
		return MergeConfidenceConflictRequired
	}
	if len(result.Diagnostics) > 0 {
		return MergeConfidenceStructuralWithDiagnostics
	}
	return MergeConfidenceStructuralClean
}

// resolveConflict handles entities where both sides modified differently.
// For import blocks, it uses set-union merge. For struct and interface
// declarations, it uses set-union field/member merge. For other declarations,
// it attempts a line-level diff3 merge; if that fails, it produces a conflict.
func resolveConflict(m MatchedEntity, language string) ResolvedEntity {
	oursBody := m.Ours.Body
	theirsBody := m.Theirs.Body

	// Import blocks get set-union merge.
	if m.Ours.Kind == entity.KindImportBlock {
		var baseBody []byte
		if m.Base != nil {
			baseBody = m.Base.Body
		}
		merged, hasConflicts := MergeImports(baseBody, oursBody, theirsBody, language)
		if hasConflicts {
			e := *m.Ours
			return ResolvedEntity{
				Entity:     e,
				Conflict:   true,
				OursBody:   oursBody,
				TheirsBody: theirsBody,
			}
		}
		e := *m.Ours
		e.Body = merged
		return ResolvedEntity{Entity: e}
	}

	// Struct declarations get set-union field merge.
	if isStructBody(m.Ours.DeclKind, language, oursBody) {
		var baseBody []byte
		if m.Base != nil {
			baseBody = m.Base.Body
		}
		merged, hasConflicts := MergeStructFields(baseBody, oursBody, theirsBody, language)
		if !hasConflicts {
			e := *m.Ours
			e.Body = merged
			return ResolvedEntity{Entity: e}
		}
		// Fall through to diff3 — MergeStructFields may signal conflict
		// for type changes on the same field.
	}

	// Interface declarations get set-union member merge.
	if isInterfaceBody(m.Ours.DeclKind, language, oursBody) {
		var baseBody []byte
		if m.Base != nil {
			baseBody = m.Base.Body
		}
		merged, hasConflicts := MergeInterfaceMembers(baseBody, oursBody, theirsBody, language)
		if !hasConflicts {
			e := *m.Ours
			e.Body = merged
			return ResolvedEntity{Entity: e}
		}
		// Fall through to diff3 — MergeInterfaceMembers may signal conflict
		// for signature changes on the same member.
	}

	// Declarations and other entities: try diff3 line merge on entity bodies.
	var baseBody []byte
	if m.Base != nil {
		baseBody = m.Base.Body
	}
	result := diff3.Merge(baseBody, oursBody, theirsBody)
	if !result.HasConflicts {
		// Clean merge — use the diff3 result.
		e := *m.Ours
		e.Body = normalizeMergedEntityBody(baseBody, oursBody, theirsBody, result.Merged)
		return ResolvedEntity{Entity: e}
	}

	// Unresolvable conflict — mark it.
	e := *m.Ours
	return ResolvedEntity{
		Entity:     e,
		Conflict:   true,
		OursBody:   oursBody,
		TheirsBody: theirsBody,
	}
}

// isStructBody checks if a declaration body represents a struct.
// For Go, type_declaration can be either a struct or interface, so we
// inspect the body content to distinguish.
func isStructBody(declKind, language string, body []byte) bool {
	switch language {
	case "go":
		if declKind != "type_declaration" {
			return false
		}
		return bytes.Contains(body, []byte(" struct {")) || bytes.Contains(body, []byte(" struct{"))
	case "rust":
		return declKind == "struct_item"
	default:
		return false
	}
}

// isInterfaceBody checks if a declaration body represents an interface.
// For Go, type_declaration can be either a struct or interface, so we
// inspect the body content to distinguish.
func isInterfaceBody(declKind, language string, body []byte) bool {
	switch language {
	case "go":
		if declKind != "type_declaration" {
			return false
		}
		return bytes.Contains(body, []byte(" interface {")) || bytes.Contains(body, []byte(" interface{"))
	case "typescript", "javascript":
		if declKind == "interface_declaration" {
			return true
		}
		if declKind == "export_statement" {
			return bytes.Contains(body, []byte("interface "))
		}
		return false
	default:
		return false
	}
}

// resolveDeleteVsModify handles the case where one side deleted and the other
// modified. This is always a conflict.
func resolveDeleteVsModify(m MatchedEntity) ResolvedEntity {
	var oursBody, theirsBody []byte
	if m.Ours != nil {
		oursBody = m.Ours.Body
	}
	if m.Theirs != nil {
		theirsBody = m.Theirs.Body
	}

	// Use base entity as the shell.
	e := *m.Base
	return ResolvedEntity{
		Entity:     e,
		Conflict:   true,
		OursBody:   oursBody,
		TheirsBody: theirsBody,
	}
}

// resolveRenamed handles an entity that was renamed by one side.
// If oursRenamed is true, ours performed the rename; otherwise theirs did.
//
// The renamed side provides the new name/key. If the other side also modified
// the body, a diff3 merge of the bodies is attempted. If that fails, it is
// a conflict. If only the rename happened (no body modification on the other
// side), the renamed version is used directly.
func resolveRenamed(m MatchedEntity, language string, oursRenamed bool) ResolvedEntity {
	var baseBody []byte
	if m.Base != nil {
		baseBody = m.Base.Body
	}

	if oursRenamed {
		// Ours renamed. Check if theirs also modified the body.
		theirsModified := m.Theirs != nil && m.Base != nil && m.Theirs.BodyHash != m.Base.BodyHash
		if !theirsModified {
			// Only rename, no body conflict — use ours version.
			e := *m.Ours
			return ResolvedEntity{Entity: e}
		}
		// Theirs modified body + ours renamed. Try diff3 merge.
		result := diff3.Merge(baseBody, m.Ours.Body, m.Theirs.Body)
		if !result.HasConflicts {
			e := *m.Ours
			e.Body = normalizeMergedEntityBody(baseBody, m.Ours.Body, m.Theirs.Body, result.Merged)
			return ResolvedEntity{Entity: e}
		}
		// Conflict.
		e := *m.Ours
		return ResolvedEntity{
			Entity:     e,
			Conflict:   true,
			OursBody:   m.Ours.Body,
			TheirsBody: m.Theirs.Body,
		}
	}

	// Theirs renamed. Check if ours also modified the body.
	oursModified := m.Ours != nil && m.Base != nil && m.Ours.BodyHash != m.Base.BodyHash
	if !oursModified {
		// Only rename, no body conflict — use theirs version.
		e := *m.Theirs
		return ResolvedEntity{Entity: e}
	}
	// Ours modified body + theirs renamed. Try diff3 merge.
	result := diff3.Merge(baseBody, m.Ours.Body, m.Theirs.Body)
	if !result.HasConflicts {
		e := *m.Theirs
		e.Body = normalizeMergedEntityBody(baseBody, m.Ours.Body, m.Theirs.Body, result.Merged)
		return ResolvedEntity{Entity: e}
	}
	// Conflict.
	e := *m.Theirs
	return ResolvedEntity{
		Entity:     e,
		Conflict:   true,
		OursBody:   m.Ours.Body,
		TheirsBody: m.Theirs.Body,
	}
}

func normalizeMergedEntityBody(base, ours, theirs, merged []byte) []byte {
	if shouldTrimSyntheticTrailingNewline(base, ours, theirs, merged) {
		return merged[:len(merged)-1]
	}
	return merged
}

func shouldTrimSyntheticTrailingNewline(base, ours, theirs, merged []byte) bool {
	if len(merged) == 0 || merged[len(merged)-1] != '\n' {
		return false
	}
	// Only trim when all input variants lacked trailing newline. This preserves
	// legitimate trailing newlines for declarations where newline is semantic.
	return !hasTrailingNewline(base) && !hasTrailingNewline(ours) && !hasTrailingNewline(theirs)
}

func hasTrailingNewline(b []byte) bool {
	return len(b) > 0 && b[len(b)-1] == '\n'
}

// DetectLanguage returns the language name based on file extension.
func DetectLanguage(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".go":
		return "go"
	case ".py":
		return "python"
	case ".rs":
		return "rust"
	case ".ts", ".tsx":
		return "typescript"
	case ".js", ".jsx":
		return "javascript"
	case ".c", ".h":
		return "c"
	case ".cpp", ".cc", ".cxx", ".hpp":
		return "cpp"
	case ".java":
		return "java"
	default:
		return ""
	}
}

func mergeTextFallback(base, ours, theirs []byte) *MergeResult {
	result := diff3.Merge(base, ours, theirs)
	merged, conflictCount := resolveTextConflicts(result)
	stats := MergeStats{TotalEntities: 1}
	if conflictCount > 0 {
		stats.Conflicts = conflictCount
	} else {
		stats.BothModified = 1
	}
	return &MergeResult{
		Merged:        merged,
		HasConflicts:  conflictCount > 0,
		ConflictCount: conflictCount,
		Stats:         stats,
		Confidence:    fallbackConfidence(conflictCount > 0),
	}
}

func mergeBinaryFallback(base, ours, theirs []byte) *MergeResult {
	stats := MergeStats{TotalEntities: 1}
	switch {
	case bytes.Equal(ours, theirs):
		stats.Unchanged = 1
		return &MergeResult{
			Merged:     append([]byte(nil), ours...),
			Stats:      stats,
			Confidence: MergeConfidenceTextFallback,
		}
	case bytes.Equal(base, ours):
		stats.TheirsModified = 1
		return &MergeResult{
			Merged:     append([]byte(nil), theirs...),
			Stats:      stats,
			Confidence: MergeConfidenceTextFallback,
		}
	case bytes.Equal(base, theirs):
		stats.OursModified = 1
		return &MergeResult{
			Merged:     append([]byte(nil), ours...),
			Stats:      stats,
			Confidence: MergeConfidenceTextFallback,
		}
	default:
		// Keep ours bytes intact and force an explicit conflict state.
		stats.Conflicts = 1
		return &MergeResult{
			Merged:        append([]byte(nil), ours...),
			HasConflicts:  true,
			ConflictCount: 1,
			Stats:         stats,
			Confidence:    MergeConfidenceConflictRequired,
		}
	}
}

func fallbackConfidence(hasConflicts bool) string {
	if hasConflicts {
		return MergeConfidenceConflictRequired
	}
	return MergeConfidenceTextFallback
}

func isBinaryContent(data []byte) bool {
	return bytes.IndexByte(data, 0) >= 0
}

// buildConflictDetail creates an EntityConflictDetail from a MatchedEntity.
// It picks the best available entity (ours, theirs, or base) for display name.
func buildConflictDetail(m MatchedEntity, conflictType string) EntityConflictDetail {
	e := bestEntityForDisplay(m)
	return EntityConflictDetail{
		Key:      m.Key,
		Name:     entity.EntityDisplayName(e),
		Kind:     e.Kind,
		DeclKind: e.DeclKind,
		Type:     conflictType,
	}
}

// bestEntityForDisplay returns the most informative entity from a matched set
// for display purposes. Prefers ours, then theirs, then base.
func bestEntityForDisplay(m MatchedEntity) *entity.Entity {
	if m.Ours != nil {
		return m.Ours
	}
	if m.Theirs != nil {
		return m.Theirs
	}
	return m.Base
}

func hasDeclaration(el *entity.EntityList) bool {
	for _, e := range el.Entities {
		if e.Kind == entity.KindDeclaration {
			return true
		}
	}
	return false
}

func resolveTextConflicts(result diff3.Result) ([]byte, int) {
	if !result.HasConflicts {
		return result.Merged, 0
	}

	var merged bytes.Buffer
	conflictCount := 0
	for _, h := range result.Hunks {
		if h.Type != diff3.HunkConflict {
			merged.Write(h.Merged)
			continue
		}
		if canResolveParallelInsertion(h) {
			merged.Write(mergeParallelInsertions(h.Ours, h.Theirs))
			continue
		}
		conflictCount++
		merged.WriteString("<<<<<<< ours\n")
		merged.Write(h.Ours)
		merged.WriteString("=======\n")
		merged.Write(h.Theirs)
		merged.WriteString(">>>>>>> theirs\n")
	}

	return merged.Bytes(), conflictCount
}

// canResolveParallelInsertion returns true when both sides inserted content
// into a region that was empty (whitespace-only) in the base. Graft
// auto-resolves this by concatenating ours then theirs, which is more
// permissive than Git (which would report a conflict). This is intentional
// for entity-aware merges where parallel additions to an empty region are
// common (e.g., both sides adding new functions to an initially empty file).
func canResolveParallelInsertion(h diff3.Hunk) bool {
	return len(bytes.TrimSpace(h.Base)) == 0 &&
		len(bytes.TrimSpace(h.Ours)) > 0 &&
		len(bytes.TrimSpace(h.Theirs)) > 0
}

func mergeParallelInsertions(ours, theirs []byte) []byte {
	ours = append([]byte(nil), ours...)
	if bytes.Equal(bytes.TrimSpace(ours), bytes.TrimSpace(theirs)) {
		return ours
	}
	if len(ours) == 0 {
		return append([]byte(nil), theirs...)
	}
	if len(theirs) == 0 {
		return ours
	}

	out := ours
	if out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	out = append(out, theirs...)
	return out
}
