package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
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
	if err := mergeReportToJSON(cmd, report, "preview", "feature", "main"); err != nil {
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

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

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

	// 2. Real merge with --json returns cross_file_moves and semantic_duplicates cleanly.
	var jsonOut bytes.Buffer
	mergeCmd := newMergeCmd()
	mergeCmd.SetOut(&jsonOut)
	mergeCmd.SetErr(&jsonOut)
	mergeCmd.SetArgs([]string{"--json", "theirs"})
	if err := mergeCmd.Execute(); err != nil {
		t.Fatalf("graft merge --json theirs: %v\noutput:\n%s", err, jsonOut.String())
	}

	var parsed JSONMergeOutput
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

	gotB, err := os.ReadFile(filepath.Join(dir, "b.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotB), "if subtotal < 0") {
		t.Fatalf("expected merged edit in b.go, got:\n%s", gotB)
	}
}
