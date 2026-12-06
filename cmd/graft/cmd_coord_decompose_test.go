package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/odvcencio/graft/pkg/coord"
	"github.com/odvcencio/graft/pkg/repo"
)

func setupCoordDecomposeTestRepo(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())

	dir := t.TempDir()
	r, err := repo.Init(dir)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}

	files := map[string]string{
		"go.mod": "module example.com/clidecompose\n\ngo 1.24\n",
		"pkg/contracts/types.go": `package contracts

type Repository interface {
	GetItem(id string) (Item, error)
	PutItem(item Item) error
}

type Item struct {
	ID    string
	Price int
}
`,
		"pkg/catalog/catalog.go": `package catalog

import "example.com/clidecompose/pkg/contracts"

func NormalizeItemID(id string) string {
	return id
}

func FetchCatalogItem(r contracts.Repository, id string) (contracts.Item, error) {
	id = NormalizeItemID(id)
	return r.GetItem(id)
}
`,
		"pkg/checkout/checkout.go": `package checkout

import "example.com/clidecompose/pkg/contracts"

func ApplyDiscount(price int) int {
	return price - 5
}

func CompleteCheckout(r contracts.Repository, item contracts.Item) error {
	item.Price = ApplyDiscount(item.Price)
	return r.PutItem(item)
}
`,
		"py/reporting/summary.py": `def compute_daily_revenue(amounts):
    return sum(amounts)

def format_daily_report(amounts):
    total = compute_daily_revenue(amounts)
    return f"revenue={total}"
`,
	}

	var paths []string
	for rel, content := range files {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
		paths = append(paths, rel)
	}
	if err := r.Add(paths); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if _, err := r.Commit("initial multi-lang commit", "Tester <test@example.com>"); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	return dir
}

func TestCoordDecomposeJSON(t *testing.T) {
	dir := setupCoordDecomposeTestRepo(t)
	restore := chdirForTest(t, dir)
	defer restore()

	var out bytes.Buffer
	cmd := newCoordCmd()
	cmd.SilenceUsage = true
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{
		"decompose",
		"--shards", "3",
		"--budget-tokens", "2000",
		"--commits", "25",
		"--semantic-threshold", "0.78",
		"--json",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("graft coord decompose --json: %v\nraw: %s", err, out.String())
	}

	var result JSONCoordDecomposeOutput
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("json.Unmarshal: %v\nraw: %s", err, out.String())
	}
	if result.SchemaVersion != JSONSchemaVersion {
		t.Errorf("schemaVersion = %d, want %d", result.SchemaVersion, JSONSchemaVersion)
	}
	if result.DecompositionPlan == nil {
		t.Fatalf("expected non-nil DecompositionPlan in JSON output")
	}
	if result.ContractCount < 2 {
		t.Errorf("expected >= 2 contract chunks (Repository, Item), got %d (%+v)", result.ContractCount, result.ContractPhase)
	}
	if result.ShardCount != 3 {
		t.Errorf("expected 3 implementation shards, got %d", result.ShardCount)
	}
	if result.TotalChunks != 8 {
		t.Errorf("expected 8 total chunks, got %d", result.TotalChunks)
	}
	if result.IsolationRatio <= 0.5 {
		t.Errorf("expected IsolationRatio > 0.5, got %.4f", result.IsolationRatio)
	}
	if result.Materialized != nil {
		t.Errorf("expected Materialized == nil when --create-plan is not set, got %+v", result.Materialized)
	}
}

func TestCoordDecomposeHumanAndPathFilter(t *testing.T) {
	dir := setupCoordDecomposeTestRepo(t)
	restore := chdirForTest(t, dir)
	defer restore()

	t.Run("human output", func(t *testing.T) {
		var out bytes.Buffer
		cmd := newCoordCmd()
		cmd.SilenceUsage = true
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{"decompose", "--shards", "3"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("graft coord decompose: %v", err)
		}
		text := out.String()
		for _, want := range []string{
			"Codebase Decomposition Plan",
			"Phase 1: Contract Chunks (land first)",
			"Phase 2: Parallel Work Shards",
			"pkg/contracts/types.go::Repository",
			"Shard 1 (shard-1):",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("human output missing %q:\n%s", want, text)
			}
		}
	})

	t.Run("path prefix filter", func(t *testing.T) {
		var out bytes.Buffer
		cmd := newCoordCmd()
		cmd.SilenceUsage = true
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{"decompose", "--path", "py/reporting", "--commits", "0", "--json"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("graft coord decompose --path: %v", err)
		}
		var result JSONCoordDecomposeOutput
		if err := json.Unmarshal(out.Bytes(), &result); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		if result.TotalChunks != 2 {
			t.Errorf("expected 2 chunks under py/reporting, got %d", result.TotalChunks)
		}
		if result.PathPrefix != "py/reporting" {
			t.Errorf("PathPrefix = %q, want py/reporting", result.PathPrefix)
		}
	})

	t.Run("invalid flags rejected", func(t *testing.T) {
		for _, args := range [][]string{
			{"decompose", "--shards", "-1"},
			{"decompose", "--budget-tokens", "0"},
			{"decompose", "--commits", "-5"},
			{"decompose", "--semantic-threshold", "1.5"},
		} {
			var out bytes.Buffer
			cmd := newCoordCmd()
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			cmd.SetOut(&out)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(args)
			if err := cmd.Execute(); err == nil {
				t.Errorf("expected error for args %v, got nil", args)
			}
		}
	})
}

func TestCoordDecomposeCreatePlanJSON(t *testing.T) {
	dir := setupCoordDecomposeTestRepo(t)
	restore := chdirForTest(t, dir)
	defer restore()

	var out bytes.Buffer
	cmd := newCoordCmd()
	cmd.SilenceUsage = true
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{
		"decompose",
		"--shards", "3",
		"--budget-tokens", "2000",
		"--create-plan", "Phase 1 refactor",
		"--json",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("graft coord decompose --create-plan --json: %v\nraw: %s", err, out.String())
	}

	var result JSONCoordDecomposeOutput
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("json.Unmarshal: %v\nraw: %s", err, out.String())
	}
	if result.SchemaVersion != JSONSchemaVersion {
		t.Errorf("schemaVersion = %d, want %d", result.SchemaVersion, JSONSchemaVersion)
	}
	if result.DecompositionPlan == nil {
		t.Fatal("expected non-nil DecompositionPlan")
	}
	mat := result.Materialized
	if mat == nil {
		t.Fatalf("expected non-nil materialized payload in JSON output:\n%s", out.String())
	}
	if mat.PlanID == "" {
		t.Fatal("expected non-empty materialized plan_id")
	}
	if mat.Title != "Phase 1 refactor" {
		t.Errorf("materialized title = %q, want %q", mat.Title, "Phase 1 refactor")
	}
	if mat.ContractTaskID == "" {
		t.Fatal("expected non-empty materialized contract_task_id")
	}
	if len(mat.ShardTaskIDs) != 3 {
		t.Fatalf("len(shard_task_ids) = %d, want 3", len(mat.ShardTaskIDs))
	}
	if len(mat.Tasks) != 4 {
		t.Fatalf("len(tasks) = %d, want 4 (1 contract + 3 shards)", len(mat.Tasks))
	}

	// Verify the plan and tasks were genuinely persisted in refs/coord/.
	r, err := repo.Open(dir)
	if err != nil {
		t.Fatalf("repo.Open: %v", err)
	}
	c := coord.New(r, coord.DefaultConfig)

	persistedPlan, err := c.GetPlan(mat.PlanID)
	if err != nil {
		t.Fatalf("GetPlan(%q): %v", mat.PlanID, err)
	}
	if persistedPlan.Title != "Phase 1 refactor" {
		t.Errorf("persisted plan title = %q, want %q", persistedPlan.Title, "Phase 1 refactor")
	}

	tasks, err := c.ListTasksByPlan(mat.PlanID)
	if err != nil {
		t.Fatalf("ListTasksByPlan: %v", err)
	}
	if len(tasks) != 4 {
		t.Fatalf("ListTasksByPlan returned %d tasks, want 4", len(tasks))
	}

	contractTask, err := c.GetTask(mat.ContractTaskID)
	if err != nil {
		t.Fatalf("GetTask(contract): %v", err)
	}
	if contractTask.PlanStepID != "contract-phase" {
		t.Errorf("contract task PlanStepID = %q, want contract-phase", contractTask.PlanStepID)
	}
	if len(coord.TaskScopedEntities(contractTask)) < 2 {
		t.Errorf("expected >= 2 contract scoped entities, got %v", coord.TaskScopedEntities(contractTask))
	}

	for _, shardTaskID := range mat.ShardTaskIDs {
		st, err := c.GetTask(shardTaskID)
		if err != nil {
			t.Fatalf("GetTask(%q): %v", shardTaskID, err)
		}
		if got := coord.TaskDependsOn(st); !reflect.DeepEqual(got, []string{mat.ContractTaskID}) {
			t.Errorf("shard task %q depends-on = %v, want [%s]", shardTaskID, got, mat.ContractTaskID)
		}
		if len(coord.TaskScopedFiles(st)) == 0 {
			t.Errorf("shard task %q has no scoped files", shardTaskID)
		}
		if len(coord.TaskScopedEntities(st)) == 0 {
			t.Errorf("shard task %q has no scoped entity keys", shardTaskID)
		}
	}
}

func TestCoordDecomposeCreatePlanHuman(t *testing.T) {
	dir := setupCoordDecomposeTestRepo(t)
	restore := chdirForTest(t, dir)
	defer restore()

	var out bytes.Buffer
	cmd := newCoordCmd()
	cmd.SilenceUsage = true
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{
		"decompose",
		"--shards", "3",
		"--create-plan", "Human refactor plan",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("graft coord decompose --create-plan: %v\nraw: %s", err, out.String())
	}

	text := out.String()
	for _, want := range []string{
		"Codebase Decomposition Plan",
		"Materialized Coordination Plan",
		"Plan ID:",
		"(Human refactor plan)",
		"Contract Task:",
		"Shard Tasks:   3",
		"depends-on=",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("human output missing %q:\n%s", want, text)
		}
	}

	r, err := repo.Open(dir)
	if err != nil {
		t.Fatalf("repo.Open: %v", err)
	}
	c := coord.New(r, coord.DefaultConfig)
	plans, err := c.ListPlans()
	if err != nil {
		t.Fatalf("ListPlans: %v", err)
	}
	if len(plans) != 1 || plans[0].Title != "Human refactor plan" {
		t.Fatalf("expected 1 persisted plan titled 'Human refactor plan', got %+v", plans)
	}
	tasks, err := c.ListTasksByPlan(plans[0].ID)
	if err != nil {
		t.Fatalf("ListTasksByPlan: %v", err)
	}
	if len(tasks) != 4 {
		t.Fatalf("expected 4 persisted tasks, got %d", len(tasks))
	}
}
