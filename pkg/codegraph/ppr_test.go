package codegraph

import (
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/odvcencio/graft/pkg/repo"
)

func TestPersonalizedPageRankRedistributesDanglingMass(t *testing.T) {
	// Restart at 0 and 2. Node 1 receives rank from 0 and has no outgoing edge.
	ranks := personalizedPageRank([][]int{{1}, nil, nil, nil}, []int{0, 2})
	want := 1 / (2 + pprDamping)
	if math.Abs(ranks[0]-want) > 1e-6 || math.Abs(ranks[1]-pprDamping*want) > 1e-6 ||
		math.Abs(ranks[2]-want) > 1e-6 || ranks[3] != 0 {
		t.Fatalf("ranks = %v, want [%g %g %g 0]", ranks, want, pprDamping*want, want)
	}
}

func TestPackBudgetedContextRanksBothDirections(t *testing.T) {
	r := contextTestRepo(t, map[string]string{
		"work.py": "def distant():\n    return 1\n\ndef leaf():\n    return distant()\n\n" +
			"def focus():\n    return leaf()\n\ndef caller():\n    return focus()\n\n" +
			"def refreshCache():\n    return 2\n\ndef unrelated():\n    return 3\n",
		"elsewhere/other.py": "def leaf():\n    return 4\n",
	})
	opts := BudgetedContextOptions{
		Repo: r, Seeds: []string{"work.py::focus"}, BudgetTokens: 1000, Query: "refresh cache",
	}
	got, err := PackBudgetedContext(opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Items) != 5 || got.Items[0].Name != "work.py::focus" {
		t.Fatalf("ranked items = %+v", got.Items)
	}
	items := map[string]BudgetedContextItem{}
	for _, item := range got.Items {
		items[item.Name] = item
	}
	focus := items["work.py::focus"]
	caller, leaf := items["work.py::caller"], items["work.py::leaf"]
	distant, lexical := items["work.py::distant"], items["work.py::refreshCache"]
	if !focus.Seed || caller.Reasons.Direct <= 0 || leaf.Reasons.Direct <= 0 ||
		distant.Reasons.Direct != 0 || distant.Reasons.PPR <= 0 ||
		lexical.Reasons.PPR != 0 || lexical.Reasons.Lexical <= 0 {
		t.Fatalf("unexpected score breakdowns: %+v", items)
	}
	opts.Seeds = []string{"work.py::caller", "work.py::focus", "work.py::caller"}
	first, err := PackBudgetedContext(opts)
	if err != nil {
		t.Fatal(err)
	}
	opts.Seeds = []string{"work.py::focus", "work.py::caller"}
	second, err := PackBudgetedContext(opts)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Items[0].Seed || !first.Items[1].Seed || !reflect.DeepEqual(first, second) {
		t.Fatalf("seed order or duplicates changed the result: %+v vs %+v", first, second)
	}
}

func TestPackBudgetedContextStrictBudget(t *testing.T) {
	r := contextTestRepo(t, map[string]string{
		"main.go": "package main\n\nfunc focus() { enormousDependency(); omitted() }\n" +
			"func enormousDependency() { /* " + strings.Repeat("long body ", 100) + " */ }\n" +
			"func omitted() { /* " + strings.Repeat("long body ", 100) + " */ }\n",
	})
	opts := BudgetedContextOptions{Repo: r, Seeds: []string{"main.go::focus"}, Query: "enormous dependency", BudgetTokens: 1000}
	full, err := PackBudgetedContext(opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(full.Items) != 3 || full.Items[1].Name != "main.go::enormousDependency" {
		t.Fatalf("ranked items = %+v", full.Items)
	}
	opts.BudgetTokens = full.Items[0].Tokens + EstimateTokens("func enormousDependency()")
	packed, err := PackBudgetedContext(opts)
	if err != nil {
		t.Fatal(err)
	}
	if !packed.Truncated || packed.Omitted != 1 || packed.UsedTokens != opts.BudgetTokens || len(packed.Items) != 2 {
		t.Fatalf("packed result = %+v", packed)
	}
	if packed.Items[0].SignatureOnly || !packed.Items[1].SignatureOnly ||
		packed.Items[1].Signature == "" || packed.Items[1].Body != "" {
		t.Fatalf("packed items = %+v", packed.Items)
	}

	opts.BudgetTokens = 1
	tiny, err := PackBudgetedContext(opts)
	if err != nil {
		t.Fatal(err)
	}
	if tiny.UsedTokens != 0 || len(tiny.Items) != 0 || tiny.Omitted != 3 || !tiny.Truncated {
		t.Fatalf("tiny result = %+v", tiny)
	}
}

func TestPackBudgetedContextPrefersQualifiedCallee(t *testing.T) {
	r := contextTestRepo(t, map[string]string{
		"go.mod":         "module example.com/context\n\ngo 1.25.1\n",
		"main.go":        "package main\n\nimport \"example.com/context/dep\"\n\nfunc focus() { dep.Run() }\nfunc Run() {}\n",
		"dep/run.go":     "package dep\n\nfunc Run() {}\n",
		"another/run.go": "package another\n\nfunc Run() {}\n",
	})
	result, err := PackBudgetedContext(BudgetedContextOptions{
		Repo: r, Seeds: []string{"main.go::focus"}, BudgetTokens: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Items) != 2 || result.Items[1].Name != "dep/run.go::Run" || result.Items[1].Reasons.Direct <= 0 {
		t.Fatalf("qualified call resolved incorrectly: %+v", result.Items)
	}
}

func contextTestRepo(t *testing.T, files map[string]string) *repo.Repo {
	t.Helper()
	dir := t.TempDir()
	r, err := repo.Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return r
}
