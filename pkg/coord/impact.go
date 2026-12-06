package coord

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/odvcencio/graft/pkg/codegraph"
)

// LeaseMode uses the same values as coordination claims.
type LeaseMode = ClaimMode

const (
	LeaseModeEditing       = ClaimEditing
	LeaseModeWatching      = ClaimWatching
	LeaseModeBodyEdit      = ClaimBodyEdit
	LeaseModeSignatureEdit = ClaimSignatureEdit
)

type CrossRepoSignatureImpact struct {
	EntityKey               string                         `json:"entity_key"`
	AffectedRepos           []string                       `json:"affected_repos"`
	Callers                 []codegraph.FederatedImpactHit `json:"callers"`
	RequiresContractSignOff bool                           `json:"requires_contract_sign_off"`
	Warnings                []string                       `json:"warnings,omitempty"`
}

// CheckCrossRepoSignatureLease reports downstream callers that need contract
// sign-off before a signature edit. The key may be qualified as repo::entity
// or repo::file::entity to distinguish declarations that share an identity key.
func CheckCrossRepoSignatureLease(workspaces map[string]string, entityKey string, mode LeaseMode) (*CrossRepoSignatureImpact, error) {
	key := strings.TrimSpace(entityKey)
	impact := &CrossRepoSignatureImpact{
		EntityKey: key, AffectedRepos: []string{}, Callers: []codegraph.FederatedImpactHit{},
	}
	if mode != LeaseModeSignatureEdit {
		return impact, nil
	}
	if key == "" {
		return nil, fmt.Errorf("entity key is required for a signature edit")
	}
	graph, err := codegraph.BuildFederatedGraph(workspaces)
	if err != nil {
		return nil, err
	}
	impact.Warnings = graph.Warnings

	var sourceRepo, sourceFile string
	if prefix, rest, found := strings.Cut(key, "::"); found && !strings.HasPrefix(key, "decl:") {
		if graph.Repos[prefix] != nil {
			sourceRepo, key = prefix, rest
		} else if filepath.Ext(prefix) == "" || !strings.HasPrefix(rest, "decl:") {
			return nil, fmt.Errorf("signature lease source workspace %q could not be indexed", prefix)
		}
	}
	if prefix, rest, found := strings.Cut(key, "::"); found && !strings.HasPrefix(key, "decl:") {
		sourceFile, key = filepath.ToSlash(filepath.Clean(prefix)), rest
	}
	if key == "" {
		return nil, fmt.Errorf("entity key is required for a signature edit")
	}
	symbolName := extractNameFromKey(key)
	structural := strings.HasPrefix(key, "decl:")

	affected := make(map[string]bool)
	seen := make(map[codegraph.FederatedImpactHit]bool)
	for _, name := range graph.RepoNames {
		if sourceRepo != "" && name != sourceRepo {
			continue
		}
		fr := graph.Repos[name]
		queries := make(map[string]bool)
		for _, sym := range fr.Symbols {
			if sourceFile != "" && sym.File != sourceFile {
				continue
			}
			query := sym.Name
			if sym.Language == "go" && fr.ModulePath != "" {
				query = codegraph.QualifiedSymbolName(fr.ModulePath, sym.PkgDir, sym.Name)
			}
			if key == sym.Key || key == query || (!structural && (symbolName == sym.Name || key == sym.DisplayName())) {
				queries[query] = true
			}
		}
		for _, query := range slices.Sorted(maps.Keys(queries)) {
			for _, caller := range graph.FindCrossRepoCallers(name, query) {
				if seen[caller] {
					continue
				}
				seen[caller] = true
				affected[caller.TargetRepo] = true
				impact.Callers = append(impact.Callers, caller)
			}
		}
	}
	for name := range affected {
		impact.AffectedRepos = append(impact.AffectedRepos, name)
	}
	slices.Sort(impact.AffectedRepos)
	impact.RequiresContractSignOff = len(impact.Callers) > 0
	return impact, nil
}

// AnalyzeImpact computes cross-repo impact for a set of entity changes.
// It combines the Go go.mod workspace dependency graph, the Layer 1
// 206-language FederatedGraph cross-reference engine, export indices, and the
// claim registry to determine which workspaces and agents are affected by the
// changes — across Go, TypeScript, Python, Rust, Java, and all other supported
// languages, even when workspaces have no go.mod.
//
// workspaces maps workspace name -> absolute directory path.
func (c *Coordinator) AnalyzeImpact(changes []EntityChange, workspaces map[string]string) (*ImpactReport, error) {
	report := &ImpactReport{
		Workspaces: make(map[string]WorkspaceImpact),
	}

	if len(changes) == 0 || len(workspaces) == 0 {
		return report, nil
	}

	// 1. Build Go go.mod workspace dependency graph for workspaces that have go.mod.
	goWorkspaces := make(map[string]string)
	for wsName, wsPath := range workspaces {
		if _, err := os.Stat(filepath.Join(wsPath, "go.mod")); err == nil {
			goWorkspaces[wsName] = wsPath
		}
	}
	var graph *WorkspaceGraph
	if len(goWorkspaces) > 0 {
		g, err := BuildWorkspaceGraph(goWorkspaces)
		if err != nil {
			return nil, fmt.Errorf("build workspace graph: %w", err)
		}
		graph = g
	}

	// 2. Build the Layer 1 multi-language FederatedGraph across all workspaces.
	fedGraph, _ := codegraph.BuildFederatedGraph(workspaces)

	// 3. Determine the current workspace name by matching our repo dir.
	currentWorkspace := identifyCurrentWorkspace(c.Repo.RootDir, workspaces)

	// 4. Load the export index to identify which changes affect public API.
	exportIdx, err := c.LoadExportIndex()
	if err != nil {
		// No saved export index -- build one from current HEAD if available.
		exportIdx, err = BuildExportIndex(c.Repo)
		if err != nil {
			if fedGraph != nil && fedGraph.Repos[currentWorkspace] != nil && fedGraph.Repos[currentWorkspace].Exports != nil {
				exportIdx = fedGraph.Repos[currentWorkspace].Exports
			} else {
				return nil, fmt.Errorf("build export index: %w", err)
			}
		}
	}
	var fedCurrentExports *ExportIndex
	if fedGraph != nil && fedGraph.Repos[currentWorkspace] != nil {
		fedCurrentExports = fedGraph.Repos[currentWorkspace].Exports
	}

	// 5. Identify which changes affect exported entities.
	var exportedChanges []EntityChange
	for _, change := range changes {
		if isExportedChange(change, exportIdx) || (fedCurrentExports != nil && isExportedInIndex(change, fedCurrentExports)) {
			exportedChanges = append(exportedChanges, change)
		}
	}

	if len(exportedChanges) == 0 {
		// No exported entities changed -- no cross-repo impact.
		return report, nil
	}

	// Accumulate callers per downstream workspace in a set for deterministic dedup.
	wsCallers := make(map[string]map[string]struct{})
	addCaller := func(wsName, caller string) {
		if wsName == "" || wsName == currentWorkspace || caller == "" {
			return
		}
		if wsCallers[wsName] == nil {
			wsCallers[wsName] = make(map[string]struct{})
		}
		wsCallers[wsName][caller] = struct{}{}
	}

	// 6. Pass 1: Go go.mod dependency graph xrefs (preserves exact existing Go behavior).
	if graph != nil {
		downstreamNames := graph.DependentsOf(currentWorkspace)
		if len(downstreamNames) > 0 {
			currentModulePath := ""
			gomodPath := filepath.Join(c.Repo.RootDir, "go.mod")
			if deps, err := ParseGoModDeps(gomodPath); err == nil {
				currentModulePath = deps.Module
			}

			for _, wsName := range downstreamNames {
				wsPath, ok := workspaces[wsName]
				if !ok {
					continue
				}

				wsModulePath := ""
				wsGomod := filepath.Join(wsPath, "go.mod")
				if deps, err := ParseGoModDeps(wsGomod); err == nil {
					wsModulePath = deps.Module
				}

				xrefIdx, err := BuildXrefIndex(wsPath, wsModulePath)
				if err != nil {
					continue // skip workspaces we can't scan
				}

				for _, change := range exportedChanges {
					qualNames := buildQualifiedNames(change, exportIdx, currentModulePath)
					for _, qn := range qualNames {
						if sites, ok := xrefIdx.Refs[qn]; ok {
							for _, site := range sites {
								caller := fmt.Sprintf("%s:%s:%d", site.File, site.Entity, site.Line)
								addCaller(wsName, caller)
							}
						}
					}
				}
			}
		}
	}

	// 7. Pass 2: Multi-language FederatedGraph cross-repo callers (TypeScript,
	// Python, Rust, Java, Go, etc. — even without go.mod).
	if fedGraph != nil {
		for _, change := range exportedChanges {
			symName := extractNameFromKey(change.Key)
			if symName == "" {
				continue
			}
			hits := fedGraph.FindCrossRepoCallers(currentWorkspace, symName)
			for _, hit := range hits {
				caller := fmt.Sprintf("%s:%s:%d", hit.File, hit.Entity, hit.Line)
				addCaller(hit.TargetRepo, caller)
			}
		}
	}

	// 8. Build deterministic WorkspaceImpact entries and check affected agents.
	wsNames := make([]string, 0, len(wsCallers))
	for wsName := range wsCallers {
		wsNames = append(wsNames, wsName)
	}
	sort.Strings(wsNames)

	for _, wsName := range wsNames {
		callerSet := wsCallers[wsName]
		if len(callerSet) == 0 {
			continue
		}
		callers := make([]string, 0, len(callerSet))
		for caller := range callerSet {
			callers = append(callers, caller)
		}
		sort.Strings(callers)

		impact := WorkspaceImpact{
			Callers: callers,
		}

		affectedAgents := c.findAffectedAgents(callers)
		if len(affectedAgents) > 0 {
			sort.Strings(affectedAgents)
			impact.AgentsAffected = affectedAgents
		}

		report.Workspaces[wsName] = impact
	}

	return report, nil
}

// identifyCurrentWorkspace finds the workspace name that matches the given
// repo directory path.
func identifyCurrentWorkspace(repoDir string, workspaces map[string]string) string {
	absRepo, err := filepath.Abs(repoDir)
	if err != nil {
		return ""
	}
	for name, wsPath := range workspaces {
		absWs, err := filepath.Abs(wsPath)
		if err != nil {
			continue
		}
		if absRepo == absWs {
			return name
		}
	}
	// Fallback: use directory basename.
	return filepath.Base(absRepo)
}

// isExportedInIndex reports whether change matches a symbol explicitly present
// in exportIdx (without applying Go-only uppercase heuristics).
func isExportedInIndex(change EntityChange, exportIdx *ExportIndex) bool {
	if exportIdx == nil {
		return false
	}
	for _, pkgEntities := range exportIdx.Packages {
		for key := range pkgEntities {
			if matchesEntityKey(change.Key, key) {
				return true
			}
		}
	}
	return false
}

// isExportedChange checks if an entity change affects an exported symbol
// by looking it up in the export index.
func isExportedChange(change EntityChange, exportIdx *ExportIndex) bool {
	if exportIdx == nil {
		return false
	}

	if isExportedInIndex(change, exportIdx) {
		return true
	}

	// Fallback: check if the entity name looks exported (starts with uppercase).
	name := extractNameFromKey(change.Key)
	return isExported(name)
}

// matchesEntityKey checks if a change key matches an export key.
// Change keys from the feed use the format "decl:kind::Name:ordinal".
// Export keys use formats like "func:Name", "type:Name", "method:Recv.Name".
func matchesEntityKey(changeKey, exportKey string) bool {
	// Direct match.
	if changeKey == exportKey {
		return true
	}

	// Extract name from change key and export key and compare.
	changeName := extractNameFromKey(changeKey)
	exportName := extractNameFromKey(exportKey)

	if changeName != "" && exportName != "" && changeName == exportName {
		return true
	}

	return false
}

// extractNameFromKey extracts the entity name from various key formats.
func extractNameFromKey(key string) string {
	// Handle export index keys: "func:Name", "type:Name", "method:Recv.Name",
	// "var:Name", "const:Name"
	if strings.HasPrefix(key, "func:") {
		return strings.TrimPrefix(key, "func:")
	}
	if strings.HasPrefix(key, "type:") {
		return strings.TrimPrefix(key, "type:")
	}
	if strings.HasPrefix(key, "method:") {
		rest := strings.TrimPrefix(key, "method:")
		if idx := strings.LastIndex(rest, "."); idx >= 0 {
			return rest[idx+1:]
		}
		return rest
	}
	if strings.HasPrefix(key, "var:") {
		return strings.TrimPrefix(key, "var:")
	}
	if strings.HasPrefix(key, "const:") {
		return strings.TrimPrefix(key, "const:")
	}

	// Handle graft entity keys: "decl:kind:receiver:Name:ordinal"
	if strings.HasPrefix(key, "decl:") {
		parts := strings.SplitN(key, ":", 5)
		if len(parts) >= 4 {
			return parts[3] // Name field
		}
	}

	return key
}

// buildQualifiedNames builds fully qualified symbol names for looking up
// in xref indices. For example, a function "HandleRequest" in package
// "pkg/handler" with module path "github.com/example/provider" becomes
// "github.com/example/provider/pkg/handler.HandleRequest".
func buildQualifiedNames(change EntityChange, exportIdx *ExportIndex, modulePath string) []string {
	var names []string

	entityName := extractNameFromKey(change.Key)
	if entityName == "" {
		return nil
	}

	for pkgPath, pkgEntities := range exportIdx.Packages {
		for key := range pkgEntities {
			exportName := extractNameFromKey(key)
			if exportName == entityName {
				// Build qualified name.
				var qualName string
				if modulePath != "" && pkgPath != "" {
					qualName = modulePath + "/" + pkgPath + "." + entityName
				} else if modulePath != "" {
					qualName = modulePath + "." + entityName
				} else if pkgPath != "" {
					qualName = pkgPath + "." + entityName
				} else {
					qualName = entityName
				}
				names = append(names, qualName)
			}
		}
	}

	return names
}

// findAffectedAgents checks the claim registry for agents editing entities
// that appear in the caller list.
func (c *Coordinator) findAffectedAgents(callers []string) []string {
	claims, err := c.ListClaims()
	if err != nil {
		return nil
	}

	agentSet := make(map[string]struct{})
	for _, claim := range claims {
		claimName := extractNameFromKey(claim.EntityKey)
		for _, caller := range callers {
			// caller format: "file:entity:line"
			parts := strings.SplitN(caller, ":", 3)
			if len(parts) >= 2 {
				callerEntity := parts[1]
				if claimName == callerEntity {
					agentSet[claim.AgentName] = struct{}{}
				}
			}
		}
	}

	var agents []string
	for name := range agentSet {
		agents = append(agents, name)
	}
	return agents
}
