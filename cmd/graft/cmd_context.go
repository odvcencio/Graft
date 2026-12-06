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
	var query string
	var jsonOutput, semantic bool

	cmd := &cobra.Command{
		Use:   "context <path::entity>",
		Short: "Pack ranked code context for an entity into a token budget",
		Long: `Pack ranked source bodies and signatures into an approximate token budget.
Rank declarations by their proximity in the Layer 1 call graph and their
overlap with the task query. Use --semantic to add similarity scores from
the repository's Tier-0 vector index when available.

The selector is <path::entity>, where entity is either the entity's name or
its full identity key:

  graft context pkg/codegraph/xref.go::BuildXrefIndex
  graft context pkg/codegraph/xref.go::BuildXrefIndex --budget 1500 --query "resolve imports" --semantic --json

Use --budget 0 for the legacy target, dependencies, and dependents view.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if budget < 0 {
				return fmt.Errorf("token budget must be non-negative")
			}
			if budget > 0 {
				return runBudgetedContext(cmd, args[0], budget, query, semantic, jsonOutput)
			}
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

	cmd.Flags().IntVar(&budget, "budget", 2000, "approximate token budget for source text (0 for legacy output)")
	cmd.Flags().StringVar(&query, "query", "", "task description for ranking")
	cmd.Flags().BoolVar(&semantic, "semantic", false, "score the task query or target name with the Tier-0 vector index")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "emit JSON instead of text")
	return cmd
}

func runBudgetedContext(cmd *cobra.Command, selector string, budget int, query string, semantic, jsonOutput bool) error {
	r, err := openRepo(".")
	if err != nil {
		return err
	}
	opts := codegraph.BudgetedContextOptions{
		Repo: r, Seeds: []string{selector}, BudgetTokens: budget, Query: query,
	}
	if semantic {
		opts.VectorIndex, err = r.OpenVectorIndex()
		if err != nil {
			return fmt.Errorf("open vector index: %w", err)
		}
	}
	result, err := codegraph.PackBudgetedContext(opts)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if jsonOutput {
		// Keep the focus in the versioned target field and include each body once.
		response := struct {
			SchemaVersion int                            `json:"schemaVersion"`
			Target        *codegraph.BudgetedContextItem `json:"target"`
			codegraph.BudgetedContextResult
		}{BudgetedContextResult: *result}
		if len(result.Items) > 0 && result.Items[0].Seed {
			response.Target = &result.Items[0]
			response.Items = result.Items[1:]
		}
		return writeJSON(out, response)
	}

	fmt.Fprintf(out, "context: %s\nbudget: %d/%d estimated tokens used, %d omitted\n", selector, result.UsedTokens, result.BudgetTokens, result.Omitted)
	for _, item := range result.Items {
		mode := "body"
		if item.SignatureOnly {
			mode = "signature"
		}
		fmt.Fprintf(out, "\n# %s [%s, %d tokens]\n", item.Name, mode, item.Tokens)
		fmt.Fprintf(out, "score %.4f (direct %.4f, PPR %.4f, semantic %.4f, lexical %.4f)\n",
			item.Score, item.Reasons.Direct, item.Reasons.PPR, item.Reasons.Semantic, item.Reasons.Lexical)
		fmt.Fprintln(out, bodyOrSig(item.ContextSection))
	}
	return nil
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
