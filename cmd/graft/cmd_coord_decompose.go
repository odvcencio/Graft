package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/odvcencio/graft/pkg/coord"
	"github.com/odvcencio/graft/pkg/entity"
	"github.com/spf13/cobra"
)

// JSONCoordDecomposeOutput is the versioned JSON payload for "graft coord decompose --json".
type JSONCoordDecomposeOutput struct {
	SchemaVersion int `json:"schemaVersion,omitempty"`
	*coord.DecompositionPlan
	Materialized *coord.MaterializedDecomposition `json:"materialized,omitempty"`
}

func newCoordDecomposeCmd(jsonFlag *bool) *cobra.Command {
	var (
		numShards         int
		budgetTokens      int
		historyCommits    int
		pathPrefix        string
		semanticThreshold float32
		createPlanTitle   string
	)

	cmd := &cobra.Command{
		Use:   "decompose",
		Short: "Decompose repository into contract-first parallel work shards",
		Long: `Build a 3-channel weighted chunk coupling graph (syntactic call/type xrefs,
TurboQuant semantic similarity, and temporal co-change history), isolate
high-fan-in interface/type contract chunks into Phase 1, and partition remaining
implementation chunks into min-cut bounded-token work shards for Phase 2.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if numShards < 0 {
				return fmt.Errorf("--shards must be >= 0, got %d", numShards)
			}
			if budgetTokens <= 0 {
				return fmt.Errorf("--budget-tokens must be > 0, got %d", budgetTokens)
			}
			if historyCommits < 0 {
				return fmt.Errorf("--commits must be >= 0, got %d", historyCommits)
			}
			if semanticThreshold <= 0 || semanticThreshold > 1 {
				return fmt.Errorf("--semantic-threshold must be in (0, 1], got %g", semanticThreshold)
			}

			c, _, err := openCoordinatorForCommand(cmd)
			if err != nil {
				return err
			}

			commitsOpt := historyCommits
			if cmd.Flags().Changed("commits") && historyCommits == 0 {
				commitsOpt = -1 // explicitly disable temporal history walk
			}

			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}

			plan, err := c.Decompose(ctx, coord.DecomposeOptions{
				NumShards:         numShards,
				BudgetTokens:      budgetTokens,
				HistoryCommits:    commitsOpt,
				PathPrefix:        pathPrefix,
				SemanticThreshold: semanticThreshold,
			})
			if err != nil {
				return fmt.Errorf("decompose: %w", err)
			}

			var materialized *coord.MaterializedDecomposition
			if strings.TrimSpace(createPlanTitle) != "" {
				materialized, err = c.MaterializeDecompositionPlan(ctx, createPlanTitle, plan)
				if err != nil {
					return fmt.Errorf("materialize plan: %w", err)
				}
			}

			out := cmd.OutOrStdout()
			if jsonFlag != nil && *jsonFlag {
				return writeJSON(out, JSONCoordDecomposeOutput{
					DecompositionPlan: plan,
					Materialized:      materialized,
				})
			}
			renderDecompositionPlan(out, plan)
			if materialized != nil {
				renderMaterializedDecomposition(out, materialized)
			}
			return nil
		},
	}

	cmd.Flags().IntVar(&numShards, "shards", 0, "target number of Phase-2 implementation shards (0 = auto)")
	cmd.Flags().IntVar(&budgetTokens, "budget-tokens", 4000, "token budget per Phase-2 work shard")
	cmd.Flags().IntVar(&historyCommits, "commits", 50, "number of commits to scan for temporal co-change coupling (0 = disable)")
	cmd.Flags().StringVar(&pathPrefix, "path", "", "limit decomposition to files under this repo-relative path prefix")
	cmd.Flags().Float32Var(&semanticThreshold, "semantic-threshold", 0.78, "minimum TurboQuant cosine similarity for semantic edges")
	cmd.Flags().StringVar(&createPlanTitle, "create-plan", "", "materialize decomposition into a coordination plan and tasks with the given title")

	return cmd
}

func renderDecompositionPlan(out io.Writer, plan *coord.DecompositionPlan) {
	if plan == nil || plan.TotalChunks == 0 {
		fmt.Fprintln(out, "No code declarations found to decompose.")
		return
	}

	implCount := plan.TotalChunks - plan.ContractCount
	fmt.Fprintln(out, "Codebase Decomposition Plan")
	fmt.Fprintln(out, strings.Repeat("=", 48))
	if plan.PathPrefix != "" {
		fmt.Fprintf(out, "Path:     %s\n", plan.PathPrefix)
	}
	fmt.Fprintf(out, "Chunks:   %d total (%d contract, %d implementation)\n",
		plan.TotalChunks, plan.ContractCount, implCount)
	fmt.Fprintf(out, "Shards:   %d parallel work shard(s) (budget %d tokens/shard)\n",
		plan.ShardCount, plan.BudgetTokens)
	fmt.Fprintf(out, "Coupling: total=%.2f cut=%.2f isolation=%.1f%%\n",
		plan.TotalEdgeWeight, plan.CrossShardCutWeight, plan.IsolationRatio*100)

	fmt.Fprintln(out)
	fmt.Fprintln(out, "Phase 1: Contract Chunks (land first)")
	fmt.Fprintln(out, strings.Repeat("-", 48))
	if len(plan.ContractPhase) == 0 {
		fmt.Fprintln(out, "  (none)")
	} else {
		for _, ch := range plan.ContractPhase {
			kind := entity.ShortDeclKind(ch.DeclKind)
			if kind == "" {
				kind = "decl"
			}
			reason := ""
			if ch.Reason != "" {
				reason = " — " + ch.Reason
			}
			fmt.Fprintf(out, "  [%-9s] %s::%s (%d tok, fan-in=%d)%s\n",
				kind, ch.File, ch.Name, ch.Tokens, ch.ContractScore, reason)
		}
	}

	fmt.Fprintln(out)
	fmt.Fprintln(out, "Phase 2: Parallel Work Shards")
	fmt.Fprintln(out, strings.Repeat("-", 48))
	if len(plan.Shards) == 0 {
		fmt.Fprintln(out, "  (none)")
		return
	}

	for _, sh := range plan.Shards {
		fmt.Fprintf(out, "Shard %d (%s): %d chunk(s), %d file(s), ~%d / %d tokens, internal=%.2f, cross=%.2f\n",
			sh.Index+1, sh.ID, len(sh.Chunks), len(sh.Files),
			sh.EstimatedTokens, plan.BudgetTokens, sh.InternalWeight, sh.CrossShardWeight)
		if len(sh.ContractDeps) > 0 {
			fmt.Fprintf(out, "  Contract deps: %s\n", strings.Join(sh.ContractDeps, ", "))
		}
		fmt.Fprintln(out, "  Chunks:")
		for _, ch := range sh.Chunks {
			kind := entity.ShortDeclKind(ch.DeclKind)
			if kind == "" {
				kind = "decl"
			}
			fmt.Fprintf(out, "    - %s::%s [%s] (%d tok)\n", ch.File, ch.Name, kind, ch.Tokens)
		}
		if len(sh.CrossShardEdges) > 0 {
			fmt.Fprintf(out, "  Cross-shard edges (%d):\n", len(sh.CrossShardEdges))
			for _, e := range sh.CrossShardEdges {
				fmt.Fprintf(out, "    - %s <-> %s (%s)\n", e.From, e.To, formatCouplingEdgeBreakdown(e))
			}
		}
	}
}

func formatCouplingEdgeBreakdown(e coord.CouplingEdge) string {
	parts := []string{fmt.Sprintf("w=%.2f", e.Weight)}
	if e.SyntacticWeight > 0 {
		parts = append(parts, fmt.Sprintf("syn=%.2f", e.SyntacticWeight))
	}
	if e.SemanticWeight > 0 {
		parts = append(parts, fmt.Sprintf("tq=%.2f cos=%.2f", e.SemanticWeight, e.SemanticCosine))
	}
	if e.TemporalWeight > 0 {
		parts = append(parts, fmt.Sprintf("hist=%.2f n=%d", e.TemporalWeight, e.CoChangeCount))
	}
	return strings.Join(parts, ", ")
}

func renderMaterializedDecomposition(out io.Writer, mat *coord.MaterializedDecomposition) {
	if mat == nil {
		return
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Materialized Coordination Plan")
	fmt.Fprintln(out, strings.Repeat("-", 48))
	fmt.Fprintf(out, "Plan ID:       %s (%s)\n", mat.PlanID, mat.Title)
	if mat.ContractTaskID != "" {
		fmt.Fprintf(out, "Contract Task: %s\n", mat.ContractTaskID)
	} else {
		fmt.Fprintln(out, "Contract Task: (none)")
	}
	fmt.Fprintf(out, "Shard Tasks:   %d\n", len(mat.ShardTaskIDs))
	for _, ts := range mat.Tasks {
		if ts.Phase != "shard" {
			continue
		}
		deps := ""
		if len(ts.DependsOn) > 0 {
			deps = fmt.Sprintf(", depends-on=%s", strings.Join(ts.DependsOn, ","))
		}
		fmt.Fprintf(out, "  - %s -> task %s [%s] (%d file(s), %d entity(s), ~%d tok%s)\n",
			ts.ShardID, ts.TaskID, ts.Status, len(ts.Files), len(ts.EntityKeys), ts.EstimatedTokens, deps)
	}
}
