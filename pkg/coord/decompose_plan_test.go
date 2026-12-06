package coord

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestMaterializeDecompositionPlanEndToEnd(t *testing.T) {
	c := newTestCoordinator(t)

	writeAndCommitFiles(t, c, map[string]string{
		"go.mod": "module example.com/matplan\n\ngo 1.24\n",
		"pkg/contracts/store.go": `package contracts

type Store interface {
	SaveOrder(o Order) error
	LoadOrder(id string) (Order, error)
}

type Order struct {
	ID     string
	Amount int
}
`,
		"pkg/orders/service.go": `package orders

import "example.com/matplan/pkg/contracts"

func NormalizeOrderID(id string) string {
	return id
}

func CreateOrder(store contracts.Store, o contracts.Order) error {
	o.ID = NormalizeOrderID(o.ID)
	return store.SaveOrder(o)
}
`,
		"pkg/billing/engine.go": `package billing

import "example.com/matplan/pkg/contracts"

func ComputeTax(o contracts.Order) int {
	return o.Amount / 10
}

func ChargeOrder(store contracts.Store, o contracts.Order) error {
	o.Amount += ComputeTax(o)
	return store.SaveOrder(o)
}
`,
		"py/reporting/summary.py": `def compute_daily_revenue(amounts):
    return sum(amounts)

def format_daily_report(amounts):
    total = compute_daily_revenue(amounts)
    return f"revenue={total}"
`,
	}, "initial multi-package repo")

	ctx := context.Background()
	plan, err := c.Decompose(ctx, DecomposeOptions{
		NumShards:      3,
		BudgetTokens:   2000,
		HistoryCommits: -1,
	})
	if err != nil {
		t.Fatalf("Decompose: %v", err)
	}
	if len(plan.ContractPhase) < 2 {
		t.Fatalf("expected >= 2 contract chunks, got %d (%+v)", len(plan.ContractPhase), plan.ContractPhase)
	}
	if len(plan.Shards) != 3 {
		t.Fatalf("expected 3 work shards, got %d", len(plan.Shards))
	}

	mat, err := c.MaterializeDecompositionPlan(ctx, "Phase 1 refactor", plan)
	if err != nil {
		t.Fatalf("MaterializeDecompositionPlan: %v", err)
	}

	if mat.PlanID == "" {
		t.Fatal("expected non-empty PlanID")
	}
	if mat.Title != "Phase 1 refactor" {
		t.Errorf("Title = %q, want %q", mat.Title, "Phase 1 refactor")
	}
	if mat.ContractTaskID == "" {
		t.Fatal("expected non-empty ContractTaskID")
	}
	if len(mat.ShardTaskIDs) != len(plan.Shards) {
		t.Fatalf("len(ShardTaskIDs) = %d, want %d", len(mat.ShardTaskIDs), len(plan.Shards))
	}
	if len(mat.Tasks) != 1+len(plan.Shards) {
		t.Fatalf("len(Tasks) = %d, want %d", len(mat.Tasks), 1+len(plan.Shards))
	}

	// Verify persisted Plan via GetPlan.
	persistedPlan, err := c.GetPlan(mat.PlanID)
	if err != nil {
		t.Fatalf("GetPlan(%q): %v", mat.PlanID, err)
	}
	if persistedPlan.Title != "Phase 1 refactor" {
		t.Errorf("persisted plan Title = %q, want %q", persistedPlan.Title, "Phase 1 refactor")
	}
	if persistedPlan.Status != "active" {
		t.Errorf("persisted plan Status = %q, want active", persistedPlan.Status)
	}
	for _, wantMeta := range []string{
		"total_chunks=",
		"contracts=",
		"shards=",
		"isolation=",
	} {
		if !strings.Contains(persistedPlan.Description, wantMeta) {
			t.Errorf("plan description missing metadata %q:\n%s", wantMeta, persistedPlan.Description)
		}
	}
	if len(persistedPlan.Steps) != 1+len(plan.Shards) {
		t.Fatalf("persisted plan Steps = %d, want %d", len(persistedPlan.Steps), 1+len(plan.Shards))
	}
	if persistedPlan.Steps[0].ID != "contract-phase" {
		t.Errorf("first plan step ID = %q, want contract-phase", persistedPlan.Steps[0].ID)
	}

	// Verify persisted Tasks via ListTasks and ListTasksByPlan.
	allTasks, err := c.ListTasks()
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if len(allTasks) != 1+len(plan.Shards) {
		t.Fatalf("ListTasks returned %d tasks, want %d", len(allTasks), 1+len(plan.Shards))
	}
	// Contract task must sort first by priority.
	if allTasks[0].ID != mat.ContractTaskID {
		t.Errorf("highest priority task = %q, want contract task %q", allTasks[0].ID, mat.ContractTaskID)
	}

	planTasks, err := c.ListTasksByPlan(mat.PlanID)
	if err != nil {
		t.Fatalf("ListTasksByPlan: %v", err)
	}
	if len(planTasks) != 1+len(plan.Shards) {
		t.Fatalf("ListTasksByPlan returned %d tasks, want %d", len(planTasks), 1+len(plan.Shards))
	}

	byID := make(map[string]*Task, len(planTasks))
	for _, tk := range planTasks {
		byID[tk.ID] = tk
	}

	// Verify Phase 1 Contract task details.
	contractTask := byID[mat.ContractTaskID]
	if contractTask == nil {
		t.Fatalf("contract task %q not found in ListTasksByPlan", mat.ContractTaskID)
	}
	if contractTask.PlanID != mat.PlanID || contractTask.PlanStepID != "contract-phase" {
		t.Errorf("contract task plan link = (%q, %q), want (%q, contract-phase)",
			contractTask.PlanID, contractTask.PlanStepID, mat.PlanID)
	}
	if contractTask.Status != "pending" {
		t.Errorf("contract task Status = %q, want pending", contractTask.Status)
	}
	if deps := TaskDependsOn(contractTask); len(deps) != 0 {
		t.Errorf("contract task should have no dependencies, got %v", deps)
	}
	wantContractFiles, wantContractKeys, _, wantContractToks := collectChunkScope(plan.ContractPhase, nil)
	if got := TaskScopedFiles(contractTask); !reflect.DeepEqual(got, wantContractFiles) {
		t.Errorf("contract task files = %v, want %v", got, wantContractFiles)
	}
	if got := TaskScopedEntities(contractTask); !reflect.DeepEqual(got, wantContractKeys) {
		t.Errorf("contract task entities = %v, want %v", got, wantContractKeys)
	}
	if !strings.Contains(contractTask.Description, "Estimated-Tokens:") {
		t.Errorf("contract task description missing Estimated-Tokens:\n%s", contractTask.Description)
	}
	if mat.Tasks[0].EstimatedTokens != wantContractToks {
		t.Errorf("contract summary EstimatedTokens = %d, want %d", mat.Tasks[0].EstimatedTokens, wantContractToks)
	}

	// Verify Phase 2 WorkShard tasks depend on ContractTaskID and carry exact files/entity keys.
	for i, sh := range plan.Shards {
		taskID := mat.ShardTaskIDs[i]
		tk := byID[taskID]
		if tk == nil {
			t.Fatalf("shard task %q (shard %s) not found in ListTasksByPlan", taskID, sh.ID)
		}
		if tk.PlanID != mat.PlanID {
			t.Errorf("shard %s task PlanID = %q, want %q", sh.ID, tk.PlanID, mat.PlanID)
		}
		if tk.PlanStepID != sh.ID {
			t.Errorf("shard %s task PlanStepID = %q, want %q", sh.ID, tk.PlanStepID, sh.ID)
		}
		if tk.Status != "blocked" {
			t.Errorf("shard %s task Status = %q, want blocked (waiting on contract task)", sh.ID, tk.Status)
		}

		deps := TaskDependsOn(tk)
		if !reflect.DeepEqual(deps, []string{mat.ContractTaskID}) {
			t.Errorf("shard %s task DependsOn = %v, want [%s]", sh.ID, deps, mat.ContractTaskID)
		}
		if !strings.Contains(tk.Description, "Depends-On: "+mat.ContractTaskID) {
			t.Errorf("shard %s description missing Depends-On line:\n%s", sh.ID, tk.Description)
		}

		wantFiles := append([]string(nil), sh.Files...)
		sort.Strings(wantFiles)
		if got := TaskScopedFiles(tk); !reflect.DeepEqual(got, wantFiles) {
			t.Errorf("shard %s scoped files = %v, want %v", sh.ID, got, wantFiles)
		}

		var wantKeys []string
		for _, ch := range sh.Chunks {
			wantKeys = append(wantKeys, ch.Key)
		}
		sort.Strings(wantKeys)
		if got := TaskScopedEntities(tk); !reflect.DeepEqual(got, wantKeys) {
			t.Errorf("shard %s scoped entities = %v, want %v", sh.ID, got, wantKeys)
		}

		summary := mat.Tasks[i+1]
		if summary.TaskID != taskID || summary.Phase != "shard" || summary.ShardID != sh.ID {
			t.Errorf("shard %s summary mismatch: %+v", sh.ID, summary)
		}
		if !reflect.DeepEqual(summary.DependsOn, []string{mat.ContractTaskID}) {
			t.Errorf("shard %s summary DependsOn = %v, want [%s]", sh.ID, summary.DependsOn, mat.ContractTaskID)
		}
		if !reflect.DeepEqual(summary.EntityKeys, wantKeys) {
			t.Errorf("shard %s summary EntityKeys = %v, want %v", sh.ID, summary.EntityKeys, wantKeys)
		}
	}
}

func TestMaterializeDecompositionPlanDefaultTitleAndNoContracts(t *testing.T) {
	c := newTestCoordinator(t)

	plan := &DecompositionPlan{
		BudgetTokens:   1000,
		TotalChunks:    2,
		ContractCount:  0,
		ShardCount:     2,
		IsolationRatio: 1.0,
		ContractPhase:  nil,
		Shards: []WorkShard{
			{
				ID:              "shard-1",
				Index:           0,
				Files:           []string{"pkg/a/a.go"},
				EstimatedTokens: 120,
				Chunks: []ShardChunk{
					{
						ID:     "pkg/a/a.go::decl:function_declaration::Alpha",
						File:   "pkg/a/a.go",
						Name:   "Alpha",
						Key:    "decl:function_declaration::Alpha",
						Tokens: 120,
					},
				},
			},
			{
				ID:              "shard-2",
				Index:           1,
				Files:           []string{"pkg/b/b.go"},
				EstimatedTokens: 90,
				Chunks: []ShardChunk{
					{
						ID:     "pkg/b/b.go::decl:function_declaration::Beta",
						File:   "pkg/b/b.go",
						Name:   "Beta",
						Key:    "decl:function_declaration::Beta",
						Tokens: 90,
					},
				},
			},
		},
	}

	mat, err := c.MaterializeDecompositionPlan(context.Background(), "   ", plan)
	if err != nil {
		t.Fatalf("MaterializeDecompositionPlan: %v", err)
	}
	if mat.Title != defaultDecomposedPlanTitle {
		t.Errorf("Title = %q, want default %q", mat.Title, defaultDecomposedPlanTitle)
	}
	if mat.ContractTaskID != "" {
		t.Errorf("expected empty ContractTaskID when no contracts, got %q", mat.ContractTaskID)
	}
	if len(mat.ShardTaskIDs) != 2 || len(mat.Tasks) != 2 {
		t.Fatalf("expected 2 shard tasks, got ShardTaskIDs=%d Tasks=%d", len(mat.ShardTaskIDs), len(mat.Tasks))
	}

	persistedPlan, err := c.GetPlan(mat.PlanID)
	if err != nil {
		t.Fatalf("GetPlan: %v", err)
	}
	if persistedPlan.Title != defaultDecomposedPlanTitle {
		t.Errorf("persisted Title = %q, want %q", persistedPlan.Title, defaultDecomposedPlanTitle)
	}
	if len(persistedPlan.Steps) != 2 {
		t.Fatalf("expected 2 steps, got %d", len(persistedPlan.Steps))
	}

	for i, tid := range mat.ShardTaskIDs {
		tk, err := c.GetTask(tid)
		if err != nil {
			t.Fatalf("GetTask(%q): %v", tid, err)
		}
		if tk.Status != "pending" {
			t.Errorf("shard %d status = %q, want pending (no contract blocker)", i+1, tk.Status)
		}
		if deps := TaskDependsOn(tk); len(deps) != 0 {
			t.Errorf("shard %d expected no dependencies, got %v", i+1, deps)
		}
	}
}

func TestMaterializeDecompositionPlanValidationAndEmpty(t *testing.T) {
	c := newTestCoordinator(t)

	if _, err := c.MaterializeDecompositionPlan(context.Background(), "bad", nil); err == nil {
		t.Fatal("expected error for nil plan")
	}

	var nilCoord Coordinator
	if _, err := nilCoord.MaterializeDecompositionPlan(context.Background(), "bad", &DecompositionPlan{}); err == nil {
		t.Fatal("expected error for coordinator with nil Repo")
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.MaterializeDecompositionPlan(canceledCtx, "canceled", &DecompositionPlan{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Empty decomposition plan should still create a valid empty Plan.
	mat, err := c.MaterializeDecompositionPlan(context.Background(), "Empty repo", &DecompositionPlan{IsolationRatio: 1.0})
	if err != nil {
		t.Fatalf("MaterializeDecompositionPlan empty: %v", err)
	}
	if mat.PlanID == "" {
		t.Fatal("expected PlanID for empty plan")
	}
	if mat.ContractTaskID != "" || len(mat.ShardTaskIDs) != 0 || len(mat.Tasks) != 0 {
		t.Errorf("expected no tasks for empty plan, got %+v", mat)
	}
	p, err := c.GetPlan(mat.PlanID)
	if err != nil {
		t.Fatalf("GetPlan empty: %v", err)
	}
	if p.Title != "Empty repo" || len(p.Steps) != 0 {
		t.Errorf("unexpected empty plan: %+v", p)
	}
}
