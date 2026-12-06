package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/odvcencio/graft/pkg/codegraph"
	"github.com/odvcencio/graft/pkg/repo"
	"github.com/odvcencio/graft/pkg/tqindex"
)

func TestContextCmdJSONIsVersioned(t *testing.T) {
	initContextCmdRepo(t)
	out := executeContextCmd(t, "--budget", "1000", "--query", "helper", "--json")

	var result struct {
		SchemaVersion int
		Target        codegraph.BudgetedContextItem
		codegraph.BudgetedContextResult
	}
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("json.Unmarshal: %v\nraw: %s", err, out)
	}
	if result.SchemaVersion != JSONSchemaVersion {
		t.Fatalf("schemaVersion = %d, want %d", result.SchemaVersion, JSONSchemaVersion)
	}
	if result.Target.Name != "main.go::target" {
		t.Fatalf("target name = %q, want main.go::target", result.Target.Name)
	}
	if result.Target.Body == "" {
		t.Fatalf("target body is empty")
	}
	if result.BudgetTokens != 1000 {
		t.Fatalf("budget_tokens = %d, want 1000", result.BudgetTokens)
	}
	if len(result.Items) != 1 || result.Items[0].Name != "main.go::helper" {
		t.Fatalf("ranked context = %+v", result.Items)
	}
	helper := result.Items[0]
	if !result.Target.Seed || result.Target.Reasons.Direct <= 0 || helper.Reasons.Direct <= 0 ||
		helper.Reasons.PPR <= 0 || helper.Reasons.Lexical <= 0 {
		t.Fatalf("unexpected scores: target %+v, helper %+v", result.Target.Reasons, helper.Reasons)
	}
	if result.UsedTokens != result.Target.Tokens+helper.Tokens || result.Omitted != 0 {
		t.Fatalf("unexpected budget accounting: %+v", result)
	}
}

func TestContextCmdSemanticAndText(t *testing.T) {
	r := initContextCmdRepo(t)
	const query = "refresh cache"
	withoutIndex := executeContextCmd(t, "--query", query, "--semantic", "--json")
	var baseline codegraph.BudgetedContextResult
	if err := json.Unmarshal(withoutIndex, &baseline); err != nil {
		t.Fatal(err)
	}
	if len(baseline.Items) != 2 || baseline.Items[1].Reasons.Semantic != 0 {
		t.Fatalf("expected lexical and graph results without vectors: %s", withoutIndex)
	}

	if err := r.Add([]string{"main.go"}); err != nil {
		t.Fatal(err)
	}
	hash, err := r.Commit("Index declarations", "Tester <test@example.com>")
	if err != nil {
		t.Fatal(err)
	}
	commit, err := r.Store.ReadCommit(hash)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.IndexTreeVectors(t.Context(), commit.TreeHash, "", tqindex.NewStructuralEmbedder()); err != nil {
		t.Fatal(err)
	}

	out := executeContextCmd(t, "--query", query, "--semantic", "--json")
	var result codegraph.BudgetedContextResult
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Items) != 2 || result.Items[1].Name != "main.go::refreshCache" || result.Items[1].Reasons.Semantic <= 0 {
		t.Fatalf("expected positive Tier-0 score for refreshCache: %s", out)
	}

	tiny := executeContextCmd(t, "--budget", "1", "--json")
	var small struct {
		Target *codegraph.BudgetedContextItem
		codegraph.BudgetedContextResult
	}
	if err := json.Unmarshal(tiny, &small); err != nil {
		t.Fatal(err)
	}
	if small.Target != nil || len(small.Items) != 0 || small.UsedTokens != 0 || small.Omitted != 2 {
		t.Fatalf("expected no source to fit one token: %s", tiny)
	}

	out = executeContextCmd(t, "--query", query, "--semantic")
	for _, want := range []string{"estimated tokens used", "/2000", "0 omitted", "main.go::refreshCache", "PPR", "semantic", "lexical"} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("text output missing %q:\n%s", want, out)
		}
	}
}

func TestContextCmdZeroBudgetKeepsLegacyOutput(t *testing.T) {
	initContextCmdRepo(t)
	want, err := buildContext("main.go::target", 0)
	if err != nil {
		t.Fatal(err)
	}
	var wantJSON, wantText bytes.Buffer
	if err := writeJSON(&wantJSON, entityContextResultToJSON(*want)); err != nil {
		t.Fatal(err)
	}
	renderContext(&wantText, want)

	if got := executeContextCmd(t, "--budget", "0", "--query", "cache", "--semantic", "--json"); !bytes.Equal(got, wantJSON.Bytes()) {
		t.Fatalf("legacy JSON changed:\n%s\nwant:\n%s", got, wantJSON.Bytes())
	}
	if got := executeContextCmd(t, "--budget", "0"); !bytes.Equal(got, wantText.Bytes()) {
		t.Fatalf("legacy text changed:\n%s\nwant:\n%s", got, wantText.Bytes())
	}
}

func initContextCmdRepo(t *testing.T) *repo.Repo {
	t.Helper()
	dir := t.TempDir()
	r, err := repo.Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	source := []byte("package main\n\nfunc helper() int { return 1 }\n\nfunc target() int { return helper() }\n\nfunc refreshCache() int { return 2 }\n")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), source, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(chdirForTest(t, dir))
	return r
}

func executeContextCmd(t *testing.T, flags ...string) []byte {
	t.Helper()
	var out bytes.Buffer
	cmd := newContextCmd()
	cmd.SilenceUsage = true
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(append([]string{"main.go::target"}, flags...))
	if err := cmd.Execute(); err != nil {
		t.Fatalf("context %v: %v\nraw: %s", flags, err, out.Bytes())
	}
	return out.Bytes()
}
