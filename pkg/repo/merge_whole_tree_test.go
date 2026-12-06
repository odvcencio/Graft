package repo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMergeResolvesCrossFileMoveAndConcurrentEdit(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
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
		t.Fatalf("write base a.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.go"), []byte(baseB), 0o644); err != nil {
		t.Fatalf("write base b.go: %v", err)
	}
	if err := r.Add([]string{"a.go", "b.go"}); err != nil {
		t.Fatalf("Add base: %v", err)
	}
	baseCommitHash, err := r.Commit("base", "Tester <test@example.com>")
	if err != nil {
		t.Fatalf("Commit base: %v", err)
	}

	// Branch "theirs": edits KeepInA and ComputeTax in a.go.
	if err := r.CreateBranch("theirs", baseCommitHash); err != nil {
		t.Fatalf("CreateBranch theirs: %v", err)
	}
	if err := r.Checkout("theirs"); err != nil {
		t.Fatalf("Checkout theirs: %v", err)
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
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(theirsA), 0o644); err != nil {
		t.Fatalf("write theirs a.go: %v", err)
	}
	if err := r.Add([]string{"a.go"}); err != nil {
		t.Fatalf("Add theirs: %v", err)
	}
	if _, err := r.Commit("theirs edits ComputeTax in a.go", "Tester <test@example.com>"); err != nil {
		t.Fatalf("Commit theirs: %v", err)
	}

	// Branch "main" (ours): moves ComputeTax from a.go to b.go.
	if err := r.Checkout("main"); err != nil {
		t.Fatalf("Checkout main: %v", err)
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
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(oursA), 0o644); err != nil {
		t.Fatalf("write ours a.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.go"), []byte(oursB), 0o644); err != nil {
		t.Fatalf("write ours b.go: %v", err)
	}
	if err := r.Add([]string{"a.go", "b.go"}); err != nil {
		t.Fatalf("Add ours: %v", err)
	}
	if _, err := r.Commit("ours moves ComputeTax to b.go", "Tester <test@example.com>"); err != nil {
		t.Fatalf("Commit ours: %v", err)
	}

	// MergePreview should report clean whole-tree resolution with CrossFileMoves.
	preview, err := r.MergePreview("theirs")
	if err != nil {
		t.Fatalf("MergePreview: %v", err)
	}
	if preview.HasConflicts {
		t.Fatalf("expected clean MergePreview, got conflicts: %+v", preview)
	}
	if len(preview.CrossFileMoves) != 1 {
		t.Fatalf("expected 1 preview CrossFileMove, got %+v", preview.CrossFileMoves)
	}

	// Real Merge should auto-commit cleanly and apply merged content to working tree.
	report, err := r.Merge("theirs")
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if report.HasConflicts {
		t.Fatalf("expected clean cross-file move+edit merge, got conflicts: %+v", report)
	}
	if report.MergeCommit == "" {
		t.Fatalf("expected auto-committed MergeCommit, got empty hash")
	}
	if len(report.CrossFileMoves) != 1 {
		t.Fatalf("expected 1 CrossFileMove in MergeReport, got %+v", report.CrossFileMoves)
	}
	mv := report.CrossFileMoves[0]
	if mv.FromPath != "a.go" || mv.ToPath != "b.go" || mv.Name != "ComputeTax" || mv.MovedBy != "ours" || mv.HasConflict {
		t.Fatalf("unexpected CrossFileMove: %+v", mv)
	}

	gotA, err := os.ReadFile(filepath.Join(dir, "a.go"))
	if err != nil {
		t.Fatalf("read merged a.go: %v", err)
	}
	if strings.Contains(string(gotA), "ComputeTax") {
		t.Fatalf("expected ComputeTax removed from a.go, got:\n%s", gotA)
	}
	if !strings.Contains(string(gotA), "return 42") {
		t.Fatalf("expected KeepInA edit preserved in a.go, got:\n%s", gotA)
	}

	gotB, err := os.ReadFile(filepath.Join(dir, "b.go"))
	if err != nil {
		t.Fatalf("read merged b.go: %v", err)
	}
	if !strings.Contains(string(gotB), "if subtotal < 0") {
		t.Fatalf("expected theirs's edit to ComputeTax merged into b.go, got:\n%s", gotB)
	}
}

func TestMergeSurfacesSemanticDuplicateAdvisoryNonBlocking(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	if err := os.WriteFile(filepath.Join(dir, "base.go"), []byte("package util\n\nfunc Base() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Add([]string{"base.go"}); err != nil {
		t.Fatal(err)
	}
	baseHash, err := r.Commit("base", "Tester <test@example.com>")
	if err != nil {
		t.Fatal(err)
	}

	if err := r.CreateBranch("theirs", baseHash); err != nil {
		t.Fatal(err)
	}
	if err := r.Checkout("theirs"); err != nil {
		t.Fatal(err)
	}
	theirsHelper := `package util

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
	if err := os.WriteFile(filepath.Join(dir, "retry_theirs.go"), []byte(theirsHelper), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Add([]string{"retry_theirs.go"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Commit("add retry helper theirs", "Tester <test@example.com>"); err != nil {
		t.Fatal(err)
	}

	if err := r.Checkout("main"); err != nil {
		t.Fatal(err)
	}
	oursHelper := `package util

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
	if err := os.WriteFile(filepath.Join(dir, "retry_ours.go"), []byte(oursHelper), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Add([]string{"retry_ours.go"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Commit("add retry helper ours", "Tester <test@example.com>"); err != nil {
		t.Fatal(err)
	}

	report, err := r.Merge("theirs")
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if report.HasConflicts {
		t.Fatalf("semantic duplicate advisory must be non-blocking, got conflicts: %+v", report)
	}
	if report.MergeCommit == "" {
		t.Fatalf("expected auto-committed MergeCommit, got empty hash")
	}
	if len(report.SemanticDuplicates) == 0 {
		t.Fatalf("expected SemanticDuplicates advisory in MergeReport")
	}
	if report.SemanticDuplicates[0].Code != "semantic-duplicate-candidate" {
		t.Fatalf("unexpected semantic duplicate advisory: %+v", report.SemanticDuplicates[0])
	}
}
