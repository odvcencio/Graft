package main

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/odvcencio/graft/pkg/repo"
)

func TestMCPSemanticToolDefs(t *testing.T) {
	defs := mcpSemanticToolDefs()
	if len(defs) != 2 {
		t.Fatalf("len(mcpSemanticToolDefs()) = %d, want 2", len(defs))
	}

	byName := make(map[string]mcpTool, len(defs))
	for _, d := range defs {
		byName[d.Name] = d
	}

	searchTool, ok := byName["graft_ci_semantic_search"]
	if !ok {
		t.Fatal("missing graft_ci_semantic_search tool def")
	}
	searchProps, _ := searchTool.InputSchema["properties"].(map[string]any)
	for _, param := range []string{"query", "top_k", "min_score", "fastscan", "hybrid", "history", "max_commits", "path_prefix", "kind"} {
		if _, exists := searchProps[param]; !exists {
			t.Errorf("graft_ci_semantic_search missing schema property %q", param)
		}
	}
	reqFields, _ := searchTool.InputSchema["required"].([]string)
	if len(reqFields) != 1 || reqFields[0] != "query" {
		t.Fatalf("graft_ci_semantic_search required = %#v, want [query]", reqFields)
	}

	driftTool, ok := byName["graft_ci_semantic_drift"]
	if !ok {
		t.Fatal("missing graft_ci_semantic_drift tool def")
	}
	driftProps, _ := driftTool.InputSchema["properties"].(map[string]any)
	for _, param := range []string{"limit", "min_drift", "entity"} {
		if _, exists := driftProps[param]; !exists {
			t.Errorf("graft_ci_semantic_drift missing schema property %q", param)
		}
	}
}

func TestMCPSemanticDispatchUnknownTool(t *testing.T) {
	res, handled, err := mcpDispatchSemanticTool(context.Background(), nil, "graft_ci_entities", nil)
	if handled || err != nil || res != nil {
		t.Fatalf("unknown tool returned (%#v, %v, %v), want (nil, false, nil)", res, handled, err)
	}
}

func TestMCPSemanticSearchTool(t *testing.T) {
	r, dir, commits := initVectorsTestRepo(t)

	// Add a struct declaration in a subdirectory to test path_prefix and kind filters.
	subDir := filepath.Join(dir, "pkg", "billing")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	billingSrc := `package billing

type InvoiceLedger struct {
	AccountID string
	AmountUSD int64
}

func ComputeInvoiceSubtotal(items []int64) int64 {
	var total int64
	for _, v := range items {
		total += v
	}
	return total
}
`
	if err := os.WriteFile(filepath.Join(subDir, "invoice.go"), []byte(billingSrc), 0o644); err != nil {
		t.Fatalf("write invoice.go: %v", err)
	}
	if err := r.Add([]string{"pkg/billing/invoice.go"}); err != nil {
		t.Fatalf("Add invoice.go: %v", err)
	}
	if _, err := r.Commit("add billing invoice ledger", "Tester <test@example.com>"); err != nil {
		t.Fatalf("Commit 4: %v", err)
	}

	ctx := context.Background()

	// Missing required query should be handled and return an error.
	if _, handled, err := mcpDispatchSemanticTool(ctx, r, "graft_ci_semantic_search", map[string]any{}); !handled || err == nil {
		t.Fatalf("empty query = (handled=%v, err=%v), want (true, non-nil)", handled, err)
	}

	// Invalid top_k should return an error.
	if _, handled, err := mcpDispatchSemanticTool(ctx, r, "graft_ci_semantic_search", map[string]any{
		"query": "jwt",
		"top_k": 0,
	}); !handled || err == nil {
		t.Fatalf("top_k=0 = (handled=%v, err=%v), want (true, non-nil)", handled, err)
	}

	// HEAD search in both Matryoshka and FastScan modes should rank auth.go #1.
	for _, fast := range []bool{false, true} {
		raw, handled, err := mcpDispatchSemanticTool(ctx, r, "graft_ci_semantic_search", map[string]any{
			"query":    "verify jwt token signature claims",
			"top_k":    5,
			"fastscan": fast,
		})
		if !handled || err != nil {
			t.Fatalf("semantic_search(fastscan=%v): handled=%v err=%v", fast, handled, err)
		}
		m := mustMCPVersionedMap(t, raw)
		results, ok := m["results"].([]repo.SemanticSearchResult)
		if !ok || len(results) == 0 {
			t.Fatalf("semantic_search(fastscan=%v) results = %#v, want non-empty", fast, m["results"])
		}
		if results[0].Path != "auth.go" {
			t.Fatalf("semantic_search(fastscan=%v) top hit = %+v, want auth.go", fast, results[0])
		}
	}

	// History search should retrieve historical Postgres pool chunk from commits[0].
	histRaw, handled, err := mcpDispatchSemanticTool(ctx, r, "graft_ci_semantic_search", map[string]any{
		"query":       "connect postgres database max open connections",
		"top_k":       5,
		"history":     true,
		"max_commits": 10,
	})
	if !handled || err != nil {
		t.Fatalf("semantic_search(history=true): handled=%v err=%v", handled, err)
	}
	histMap := mustMCPVersionedMap(t, histRaw)
	histResults := histMap["results"].([]repo.SemanticSearchResult)
	foundHistorical := false
	for _, hit := range histResults {
		if hit.Path == "db.go" && hit.CommitHash == commits[0] {
			foundHistorical = true
			break
		}
	}
	if !foundHistorical {
		t.Fatalf("expected historical c1 db.go match, got %+v", histResults)
	}

	// path_prefix + kind + top_k filters.
	filteredRaw, handled, err := mcpDispatchSemanticTool(ctx, r, "graft_ci_semantic_search", map[string]any{
		"query":       "invoice ledger account amount",
		"path_prefix": "pkg/billing",
		"kind":        "type",
		"top_k":       1,
	})
	if !handled || err != nil {
		t.Fatalf("semantic_search(filtered): handled=%v err=%v", handled, err)
	}
	filteredMap := mustMCPVersionedMap(t, filteredRaw)
	filteredResults := filteredMap["results"].([]repo.SemanticSearchResult)
	if len(filteredResults) != 1 || filteredResults[0].Path != "pkg/billing/invoice.go" {
		t.Fatalf("expected single pkg/billing/invoice.go type hit, got %+v", filteredResults)
	}

	// min_score > 1.0 should filter out all hits cleanly (returning empty slice, not nil).
	emptyRaw, handled, err := mcpDispatchSemanticTool(ctx, r, "graft_ci_semantic_search", map[string]any{
		"query":     "verify jwt token",
		"min_score": 1.5,
	})
	if !handled || err != nil {
		t.Fatalf("semantic_search(high min_score): handled=%v err=%v", handled, err)
	}
	emptyMap := mustMCPVersionedMap(t, emptyRaw)
	if intFromMCPNumber(t, emptyMap["count"]) != 0 {
		t.Fatalf("expected 0 hits for min_score=1.5, got %#v", emptyMap)
	}

	// Passing nil repo should auto-open from cwd.
	restore := chdirForTest(t, dir)
	defer restore()
	autoRaw, handled, err := mcpDispatchSemanticTool(nil, nil, "graft_ci_semantic_search", map[string]any{
		"query": "verify jwt token",
	})
	if !handled || err != nil {
		t.Fatalf("semantic_search(nil repo): handled=%v err=%v", handled, err)
	}
	mustMCPVersionedMap(t, autoRaw)
}

func TestMCPSemanticHybridHistory(t *testing.T) {
	t.Setenv("GRAFT_EMBEDDING_URL", "")
	r, _, commits := initVectorsTestRepo(t)
	if err := os.Remove(r.VectorsIndexPath()); err != nil {
		t.Fatal(err)
	}
	raw, handled, err := mcpDispatchSemanticTool(context.Background(), r, "graft_ci_semantic_search", map[string]any{
		"query": "OpenPostgresPool", "hybrid": true, "history": true,
		"path_prefix": "db.go", "kind": "func", "top_k": 2,
	})
	if !handled || err != nil {
		t.Fatalf("hybrid history search: handled=%t, err=%v", handled, err)
	}
	results := mustMCPVersionedMap(t, raw)["results"].([]repo.SemanticSearchResult)
	for _, hit := range results {
		if hit.Path != "db.go" || hit.Score <= 0 || hit.Score > float32(3.0/61) {
			t.Fatalf("unexpected hybrid history hit: %+v", hit)
		}
		if hit.CommitHash == commits[0] {
			return
		}
	}
	t.Fatalf("hybrid history results = %+v; want a hit from %s", results, commits[0])
}

func TestMCPSemanticDriftTool(t *testing.T) {
	r, _, commits := initVectorsTestRepo(t)
	ctx := context.Background()

	// Invalid args should fail clearly.
	if _, handled, err := mcpDispatchSemanticTool(ctx, r, "graft_ci_semantic_drift", map[string]any{
		"limit": 0,
	}); !handled || err == nil {
		t.Fatalf("limit=0 = (handled=%v, err=%v), want (true, non-nil)", handled, err)
	}
	if _, handled, err := mcpDispatchSemanticTool(ctx, r, "graft_ci_semantic_drift", map[string]any{
		"min_drift": -0.1,
	}); !handled || err == nil {
		t.Fatalf("min_drift=-0.1 = (handled=%v, err=%v), want (true, non-nil)", handled, err)
	}

	// Full drift history should rank c3 rewrite drift higher than c2 small tweak.
	raw, handled, err := mcpDispatchSemanticTool(ctx, r, "graft_ci_semantic_drift", map[string]any{})
	if !handled || err != nil {
		t.Fatalf("semantic_drift: handled=%v err=%v", handled, err)
	}
	m := mustMCPVersionedMap(t, raw)
	if m["head"] != string(commits[2]) {
		t.Fatalf("head = %#v, want %q", m["head"], commits[2])
	}
	driftCommits, ok := m["commits"].([]JSONLogSemanticDriftCommit)
	if !ok || len(driftCommits) < 3 {
		t.Fatalf("commits = %#v, want >= 3 commits", m["commits"])
	}
	var d2, d3 float32
	for _, c := range driftCommits {
		if c.Hash == string(commits[1]) {
			d2 = c.MaxDrift
		}
		if c.Hash == string(commits[2]) {
			d3 = c.MaxDrift
		}
	}
	if d3 <= d2 {
		t.Fatalf("expected c3 rewrite drift (%.4f) > c2 tweak drift (%.4f)", d3, d2)
	}

	// min_drift halfway between d2 and d3 should include c3 and exclude c2.
	midThreshold := (d2 + d3) / 2
	minRaw, handled, err := mcpDispatchSemanticTool(ctx, r, "graft_ci_semantic_drift", map[string]any{
		"min_drift": midThreshold,
	})
	if !handled || err != nil {
		t.Fatalf("semantic_drift(min_drift): handled=%v err=%v", handled, err)
	}
	minMap := mustMCPVersionedMap(t, minRaw)
	minCommits := minMap["commits"].([]JSONLogSemanticDriftCommit)
	hasC2, hasC3 := false, false
	for _, c := range minCommits {
		if c.Hash == string(commits[1]) {
			hasC2 = true
		}
		if c.Hash == string(commits[2]) {
			hasC3 = true
		}
	}
	if hasC2 || !hasC3 {
		t.Fatalf("min_drift=%.4f filter: hasC2=%v hasC3=%v, want hasC2=false hasC3=true", midThreshold, hasC2, hasC3)
	}

	// entity filter (path::name) should return only commits touching auth.go::VerifyJWTToken (not c3).
	entRaw, handled, err := mcpDispatchSemanticTool(ctx, r, "graft_ci_semantic_drift", map[string]any{
		"entity": "auth.go::VerifyJWTToken",
	})
	if !handled || err != nil {
		t.Fatalf("semantic_drift(entity): handled=%v err=%v", handled, err)
	}
	entMap := mustMCPVersionedMap(t, entRaw)
	if entMap["entity"] != "auth.go::VerifyJWTToken" {
		t.Fatalf("entity = %#v, want auth.go::VerifyJWTToken", entMap["entity"])
	}
	entCommits := entMap["commits"].([]JSONLogSemanticDriftCommit)
	if len(entCommits) == 0 {
		t.Fatal("expected >= 1 commit for auth.go::VerifyJWTToken")
	}
	for _, c := range entCommits {
		if c.Hash == string(commits[2]) {
			t.Fatalf("entity filter unexpectedly included db-only commit c3: %+v", c)
		}
	}

	// limit=1 should return at most 1 commit.
	limRaw, handled, err := mcpDispatchSemanticTool(ctx, r, "graft_ci_semantic_drift", map[string]any{
		"limit": 1,
	})
	if !handled || err != nil {
		t.Fatalf("semantic_drift(limit=1): handled=%v err=%v", handled, err)
	}
	limMap := mustMCPVersionedMap(t, limRaw)
	if intFromMCPNumber(t, limMap["count"]) != 1 {
		t.Fatalf("expected count=1 for limit=1, got %#v", limMap)
	}

	// Concurrent invocations under -race should be race-free.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				if _, _, err := mcpDispatchSemanticTool(ctx, r, "graft_ci_semantic_search", map[string]any{
					"query": "verify jwt token",
					"top_k": 3,
				}); err != nil {
					t.Errorf("concurrent search %d: %v", idx, err)
				}
			} else {
				if _, _, err := mcpDispatchSemanticTool(ctx, r, "graft_ci_semantic_drift", map[string]any{
					"limit": 5,
				}); err != nil {
					t.Errorf("concurrent drift %d: %v", idx, err)
				}
			}
		}(i)
	}
	wg.Wait()
}
