package repo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMergeTreesResolvesCrossFileMovePlusConcurrentEdit(t *testing.T) {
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
	baseCommit, _ := r.Store.ReadCommit(baseCommitHash)

	// Branch "theirs": edits ComputeTax in a.go AND edits KeepInA in a.go.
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
	theirsCommitHash, err := r.Commit("theirs edits ComputeTax in a.go", "Tester <test@example.com>")
	if err != nil {
		t.Fatalf("Commit theirs: %v", err)
	}
	theirsCommit, _ := r.Store.ReadCommit(theirsCommitHash)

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
	oursCommitHash, err := r.Commit("ours moves ComputeTax to b.go", "Tester <test@example.com>")
	if err != nil {
		t.Fatalf("Commit ours: %v", err)
	}
	oursCommit, _ := r.Store.ReadCommit(oursCommitHash)

	res, err := r.MergeTrees(baseCommit.TreeHash, oursCommit.TreeHash, theirsCommit.TreeHash)
	if err != nil {
		t.Fatalf("MergeTrees: %v", err)
	}
	if res.HasConflicts {
		t.Fatalf("expected clean cross-file move+edit merge, got conflicts: %+v", res.ConflictDetails)
	}
	if len(res.CrossFileMoves) != 1 {
		t.Fatalf("expected 1 CrossFileMove resolution, got %+v", res.CrossFileMoves)
	}
	if res.CrossFileMoves[0].FromPath != "a.go" || res.CrossFileMoves[0].ToPath != "b.go" {
		t.Fatalf("unexpected move resolution: %+v", res.CrossFileMoves[0])
	}

	mergedByPath := make(map[string]string)
	for _, f := range res.Files {
		mergedByPath[f.Path] = string(f.Content)
	}
	if strings.Contains(mergedByPath["a.go"], "ComputeTax") {
		t.Fatalf("expected ComputeTax removed from a.go, got:\n%s", mergedByPath["a.go"])
	}
	if !strings.Contains(mergedByPath["a.go"], "return 42") {
		t.Fatalf("expected theirs's unrelated edit to KeepInA preserved in a.go, got:\n%s", mergedByPath["a.go"])
	}
	if !strings.Contains(mergedByPath["b.go"], "if subtotal < 0") {
		t.Fatalf("expected theirs's edit to ComputeTax merged into destination b.go, got:\n%s", mergedByPath["b.go"])
	}
}

func TestMergeTreesEmitsSemanticDuplicateAdvisory(t *testing.T) {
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
	baseCommit, _ := r.Store.ReadCommit(baseHash)

	// Theirs adds a new retry helper in retry_theirs.go.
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
	theirsHash, err := r.Commit("add retry helper theirs", "Tester <test@example.com>")
	if err != nil {
		t.Fatal(err)
	}
	theirsCommit, _ := r.Store.ReadCommit(theirsHash)

	// Ours independently adds a near-duplicate retry helper in retry_ours.go.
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
	oursHash, err := r.Commit("add retry helper ours", "Tester <test@example.com>")
	if err != nil {
		t.Fatal(err)
	}
	oursCommit, _ := r.Store.ReadCommit(oursHash)

	res, err := r.MergeTrees(baseCommit.TreeHash, oursCommit.TreeHash, theirsCommit.TreeHash)
	if err != nil {
		t.Fatalf("MergeTrees: %v", err)
	}
	if res.HasConflicts {
		t.Fatalf("semantic duplicate advisory must be non-blocking, got conflicts: %+v", res.ConflictDetails)
	}
	if len(res.SemanticDuplicates) == 0 {
		t.Fatalf("expected semantic-duplicate-candidate advisory for concurrent near-identical helpers")
	}
	if res.SemanticDuplicates[0].Code != "semantic-duplicate-candidate" {
		t.Fatalf("unexpected advisory: %+v", res.SemanticDuplicates[0])
	}
}
