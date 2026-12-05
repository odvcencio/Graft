package coord

import "github.com/odvcencio/graft/pkg/codegraph"

// ContextSection and EntityContextResult alias Layer 1's codegraph context types.
type ContextSection = codegraph.ContextSection
type EntityContextResult = codegraph.EntityContextResult

// EstimateTokens delegates to Layer 1's codegraph token estimator.
func EstimateTokens(s string) int {
	return codegraph.EstimateTokens(s)
}

// QualifiedSymbolName delegates to Layer 1's codegraph symbol formatter.
func QualifiedSymbolName(modulePath, pkgDir, name string) string {
	return codegraph.QualifiedSymbolName(modulePath, pkgDir, name)
}

// AssembleEntityContext delegates to Layer 1's codegraph context packer.
func AssembleEntityContext(target ContextSection, deps, dependents []ContextSection, budgetTokens int) EntityContextResult {
	return codegraph.AssembleEntityContext(target, deps, dependents, budgetTokens)
}
