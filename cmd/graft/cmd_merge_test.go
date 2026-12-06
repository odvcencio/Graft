package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/odvcencio/graft/pkg/merge"
	"github.com/odvcencio/graft/pkg/repo"
	"github.com/spf13/cobra"
)

func TestMergeReportToJSONIncludesConfidence(t *testing.T) {
	report := &repo.MergeReport{
		Files: []repo.FileMergeReport{{
			Path:       "main.go",
			Status:     "clean",
			Confidence: merge.MergeConfidenceStructuralClean,
		}},
	}

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	if err := mergeReportToJSON(cmd, report, "preview", "feature", "main", false); err != nil {
		t.Fatalf("mergeReportToJSON: %v", err)
	}

	var result JSONMergeOutput
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("output is not valid JSON: %v\nraw: %s", err, out.String())
	}
	if len(result.Files) != 1 {
		t.Fatalf("len(files) = %d, want 1", len(result.Files))
	}
	if result.Files[0].Confidence != merge.MergeConfidenceStructuralClean {
		t.Fatalf("confidence = %q, want %q", result.Files[0].Confidence, merge.MergeConfidenceStructuralClean)
	}
}

func TestMergeCmdWholeTreeCrossFileMoveAndSemanticDuplicateJSON(t *testing.T) {
	dir := t.TempDir()
	r, err := repo.Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	baseA := `package svc

func KeepInA() int {
	return 1
}

func ComputeTax(amount int, rate int) int {
	subtotal := amount * rate
	return subtotal / 100
}
`
	baseB := `package svc

func ExistingInB() string {
	return "b"
}
`
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(baseA), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.go"), []byte(baseB), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Add([]string{"a.go", "b.go"}); err != nil {
		t.Fatal(err)
	}
	baseHash, err := r.Commit("base", "Tester <test@example.com>")
	if err != nil {
		t.Fatal(err)
	}

	// Branch "theirs": edits ComputeTax in a.go + adds RetryWithBackoff in retry_theirs.go.
	if err := r.CreateBranch("theirs", baseHash); err != nil {
		t.Fatal(err)
	}
	if err := r.Checkout("theirs"); err != nil {
		t.Fatal(err)
	}
	theirsA := `package svc

func KeepInA() int {
	return 42
}

func ComputeTax(amount int, rate int) int {
	subtotal := amount * rate
	if subtotal < 0 {
		return 0
	}
	return subtotal / 100
}
`
	theirsRetry := `package svc

func RetryWithBackoff(maxAttempts int, delayMs int, fn func() error) error {
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := fn(); err == nil {
			return nil
		} else {
			lastErr = err
		}
		sleepBackoff(delayMs, attempt)
	}
	return lastErr
}
`
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(theirsA), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "retry_theirs.go"), []byte(theirsRetry), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Add([]string{"a.go", "retry_theirs.go"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Commit("theirs edits ComputeTax and adds retry helper", "Tester <test@example.com>"); err != nil {
		t.Fatal(err)
	}

	// Branch "main" (ours): moves ComputeTax a.go -> b.go + adds near-duplicate ExecuteRetryBackoff.
	if err := r.Checkout("main"); err != nil {
		t.Fatal(err)
	}
	oursA := `package svc

func KeepInA() int {
	return 1
}
`
	oursB := `package svc

func ExistingInB() string {
	return "b"
}

func ComputeTax(amount int, rate int) int {
	subtotal := amount * rate
	return subtotal / 100
}
`
	oursRetry := `package svc

func ExecuteRetryBackoff(maxAttempts int, delayMs int, fn func() error) error {
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := fn(); err == nil {
			return nil
		} else {
			lastErr = err
		}
		sleepBackoff(delayMs, attempt)
	}
	return lastErr
}
`
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(oursA), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.go"), []byte(oursB), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "retry_ours.go"), []byte(oursRetry), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Add([]string{"a.go", "b.go", "retry_ours.go"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Commit("ours moves ComputeTax and adds retry helper", "Tester <test@example.com>"); err != nil {
		t.Fatal(err)
	}

	t.Chdir(dir)

	// 1. Human dry-run preview prints move resolution and semantic-duplicate advisory.
	var humanPreviewOut bytes.Buffer
	previewCmd := newMergeCmd()
	previewCmd.SetOut(&humanPreviewOut)
	previewCmd.SetErr(&humanPreviewOut)
	previewCmd.SetArgs([]string{"--dry-run", "theirs"})
	if err := previewCmd.Execute(); err != nil {
		t.Fatalf("graft merge --dry-run theirs: %v\noutput:\n%s", err, humanPreviewOut.String())
	}
	if !strings.Contains(humanPreviewOut.String(), "move: ComputeTax (a.go -> b.go") {
		t.Fatalf("expected human preview to report cross-file move, got:\n%s", humanPreviewOut.String())
	}
	if !strings.Contains(humanPreviewOut.String(), "advisory: [semantic-duplicate-candidate]") {
		t.Fatalf("expected human preview to report semantic-duplicate advisory, got:\n%s", humanPreviewOut.String())
	}

	var explainedText bytes.Buffer
	explainCmd := newMergeCmd()
	explainCmd.SetOut(&explainedText)
	explainCmd.SetArgs([]string{"--dry-run", "--explain", "theirs"})
	if err := explainCmd.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Resolved [cross-file-move-edit] a.go -> b.go, ComputeTax (decl:function_declaration::ComputeTax:0)",
		"Non-blocking advisory [semantic-duplicate-candidate] retry_ours.go::ExecuteRetryBackoff and retry_theirs.go::RetryWithBackoff",
		"TurboQuant cosine similarity at or above 0.88",
	} {
		if !strings.Contains(explainedText.String(), want) {
			t.Errorf("explained preview missing %q:\n%s", want, explainedText.String())
		}
	}

	// The JSON explanation adds one field to the existing preview output.
	legacyPreview := mergePreviewFields(t, "--dry-run", "--json", "theirs")
	explainedPreview := mergePreviewFields(t, "--dry-run", "--json", "--explain", "theirs")
	if _, ok := legacyPreview["explanation"]; ok {
		t.Fatal("legacy JSON contains explanation without --explain")
	}
	if _, ok := explainedPreview["explanation"]; !ok {
		t.Fatal("explained preview omitted explanation")
	}
	delete(explainedPreview, "explanation")
	if !reflect.DeepEqual(legacyPreview, explainedPreview) {
		t.Fatal("--explain changed existing JSON preview fields")
	}

	// 2. Real merge returns both the existing JSON metadata and the explanation.
	var jsonOut bytes.Buffer
	mergeCmd := newMergeCmd()
	mergeCmd.SetOut(&jsonOut)
	mergeCmd.SetErr(&jsonOut)
	mergeCmd.SetArgs([]string{"--json", "--explain", "theirs"})
	if err := mergeCmd.Execute(); err != nil {
		t.Fatalf("graft merge --json theirs: %v\noutput:\n%s", err, jsonOut.String())
	}

	var parsed struct {
		JSONMergeOutput
		Explanation mergeExplanation `json:"explanation"`
	}
	if err := json.Unmarshal(jsonOut.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal merge --json output: %v\nraw:\n%s", err, jsonOut.String())
	}
	if parsed.Action != "merge" {
		t.Fatalf("action = %q, want %q", parsed.Action, "merge")
	}
	if parsed.HasConflicts {
		t.Fatalf("expected clean merge in JSON output, got conflicts: %+v", parsed)
	}
	if parsed.MergeCommit == "" {
		t.Fatalf("expected MergeCommit in JSON output, got empty")
	}
	if len(parsed.CrossFileMoves) != 1 {
		t.Fatalf("expected 1 cross_file_moves entry, got %+v", parsed.CrossFileMoves)
	}
	if parsed.CrossFileMoves[0].FromPath != "a.go" || parsed.CrossFileMoves[0].ToPath != "b.go" || parsed.CrossFileMoves[0].Name != "ComputeTax" {
		t.Fatalf("unexpected cross_file_moves[0]: %+v", parsed.CrossFileMoves[0])
	}
	if len(parsed.SemanticDuplicates) == 0 {
		t.Fatalf("expected semantic_duplicates advisory in JSON output")
	}
	if parsed.SemanticDuplicates[0].Code != "semantic-duplicate-candidate" {
		t.Fatalf("unexpected semantic_duplicates[0]: %+v", parsed.SemanticDuplicates[0])
	}
	explanation := parsed.Explanation
	if len(explanation.Resolutions) != 1 || explanation.Resolutions[0].Kind != "cross-file-move-edit" ||
		explanation.Resolutions[0].CrossFileMoveResolution != parsed.CrossFileMoves[0] {
		t.Errorf("unexpected resolutions: %+v", explanation.Resolutions)
	}
	if len(explanation.Advisories) == 0 || explanation.Advisories[0].Blocking || explanation.Advisories[0].Reason == "" ||
		explanation.Advisories[0].SemanticDuplicateAdvisory != parsed.SemanticDuplicates[0] {
		t.Errorf("unexpected advisories: %+v", explanation.Advisories)
	}
	if len(explanation.Conflicts) != 0 {
		t.Errorf("unexpected conflicts in clean merge: %+v", explanation.Conflicts)
	}

	gotB, err := os.ReadFile(filepath.Join(dir, "b.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotB), "if subtotal < 0") {
		t.Fatalf("expected merged edit in b.go, got:\n%s", gotB)
	}
}

func mergePreviewFields(t *testing.T, args ...string) map[string]json.RawMessage {
	t.Helper()
	var out bytes.Buffer
	cmd := newMergeCmd()
	cmd.SetOut(&out)
	cmd.SetArgs(args)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(out.Bytes(), &fields); err != nil {
		t.Fatalf("invalid preview JSON: %v\n%s", err, &out)
	}
	return fields
}

func TestMergeCmdExplainConflictedChunk(t *testing.T) {
	dir := t.TempDir()
	r, err := repo.Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	commit := func(value int) {
		t.Helper()
		content := fmt.Sprintf("package example\n\nfunc Value() int {\n\treturn %d\n}\n", value)
		if err := os.WriteFile(filepath.Join(dir, "value.go"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := r.Add([]string{"value.go"}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Commit("change value", "Tester <test@example.com>"); err != nil {
			t.Fatal(err)
		}
	}
	commit(0)
	base, err := r.ResolveRef("HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.CreateBranch("other", base); err != nil {
		t.Fatal(err)
	}
	commit(1)
	if err := r.Checkout("other"); err != nil {
		t.Fatal(err)
	}
	commit(2)
	if err := r.Checkout("main"); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	for _, jsonMode := range []bool{false, true} {
		var out bytes.Buffer
		cmd := newMergeCmd()
		cmd.SetOut(&out)
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		args := []string{"--explain", "other"}
		if jsonMode {
			args = append(args, "--json") // Apply only after the human preview.
		} else {
			args = append(args, "--dry-run")
		}
		cmd.SetArgs(args)
		var conflict *commandError
		if err := cmd.Execute(); !errors.As(err, &conflict) || conflict.exitCode != exitConflict {
			t.Fatalf("merge %v error = %v, want conflict\n%s", args, err, &out)
		}
		if !jsonMode {
			if !strings.Contains(out.String(), "Conflict in value.go::func Value (both modified)") {
				t.Fatalf("missing chunk conflict explanation:\n%s", &out)
			}
			continue
		}
		var parsed struct {
			JSONMergeOutput
			Explanation mergeExplanation `json:"explanation"`
		}
		if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
			t.Fatalf("invalid merge JSON: %v\n%s", err, &out)
		}
		want := mergeConflictExplanation{
			Path: "value.go", Entity: "func Value", IdentityKey: "decl:function_declaration::Value:0", Reason: "both modified",
		}
		if !parsed.HasConflicts || parsed.TotalConflicts != 1 || len(parsed.Explanation.Conflicts) != 1 || parsed.Explanation.Conflicts[0] != want {
			t.Fatalf("unexpected merge conflict explanation: %+v", parsed)
		}
	}
}
