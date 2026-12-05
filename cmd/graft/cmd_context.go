package main

import (
	"fmt"
	"sort"
	"strings"

	"github.com/odvcencio/graft/pkg/codegraph"
	"github.com/spf13/cobra"
)

func newContextCmd() *cobra.Command {
	var budget int
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "context <path::entity>",
		Short: "Token-budgeted context for an entity: itself, its dependencies, and its dependents",
		Long: `Assemble a token-budgeted context window for a single entity — the entity
body, the symbols it depends on, and the entities that depend on it — for
feeding to an LLM.

The selector is <path::entity>, where entity is either the entity's name or
its full identity key:

  graft context pkg/codegraph/xref.go::BuildXrefIndex
  graft context pkg/codegraph/xref.go::BuildXrefIndex --budget 1500 --json

Dependency and dependent edges come from graft's Layer 1 multi-language
codegraph index across 206 tree-sitter grammars.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			res, err := buildContext(args[0], budget)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if jsonOutput {
				return writeJSON(out, entityContextResultToJSON(*res))
			}
			renderContext(out, res)
			return nil
		},
	}

	cmd.Flags().IntVar(&budget, "budget", 2000, "approximate token budget for the assembled context")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "emit JSON instead of text")
	return cmd
}

// buildContext resolves the target entity, derives its dependencies and
// dependents via Layer 1 pkg/codegraph, and packs them into the token budget.
func buildContext(selector string, budget int) (*codegraph.EntityContextResult, error) {
	r, err := openRepo(".")
	if err != nil {
		return nil, err
	}
	return codegraph.BuildEntityContext(r, selector, budget)
}

func renderContext(out interface{ Write([]byte) (int, error) }, res *codegraph.EntityContextResult) {
	w := func(format string, a ...any) { fmt.Fprintf(out, format, a...) }

	trunc := ""
	if res.Truncated {
		trunc = " (truncated to fit budget)"
	}
	w("context: %s\n", res.Target.Name)
	w("budget: %d tokens, used ~%d%s\n\n", res.BudgetTokens, res.UsedTokens, trunc)

	w("# target\n%s\n\n", bodyOrSig(res.Target))

	w("# dependencies (%d)\n", len(res.Dependencies))
	renderSections(w, res.Dependencies)
	w("\n# dependents (%d)\n", len(res.Dependents))
	renderSections(w, res.Dependents)
}

func renderSections(w func(string, ...any), secs []codegraph.ContextSection) {
	if len(secs) == 0 {
		w("  (none)\n")
		return
	}
	sort.SliceStable(secs, func(i, j int) bool { return secs[i].Name < secs[j].Name })
	for _, s := range secs {
		if s.SignatureOnly {
			w("- %s  [signature-only]\n", s.Name)
			if s.Signature != "" {
				w("    %s\n", s.Signature)
			}
			continue
		}
		w("- %s\n", s.Name)
		for _, line := range strings.Split(strings.TrimRight(s.Body, "\n"), "\n") {
			w("    %s\n", line)
		}
	}
}

func bodyOrSig(s codegraph.ContextSection) string {
	if s.SignatureOnly {
		return s.Signature
	}
	return s.Body
}
