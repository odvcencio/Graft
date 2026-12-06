package repo

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSkeletonContinuityBlameAcrossMoveAndRename(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	// Commit 1: original ProcessOrder in order.go by Alice.
	v1 := []byte("package shop\n\nfunc ProcessOrder(ord *Order) error {\n\t// original doc\n\tif ord == nil {\n\t\treturn ErrEmpty\n\t}\n\treturn persist(ord)\n}\n")
	if err := os.WriteFile(filepath.Join(dir, "order.go"), v1, 0o644); err != nil {
		t.Fatalf("write order.go: %v", err)
	}
	if err := r.Add([]string{"order.go"}); err != nil {
		t.Fatalf("Add c1: %v", err)
	}
	c1, err := r.Commit("add ProcessOrder", "Alice <alice@example.com>")
	if err != nil {
		t.Fatalf("Commit c1: %v", err)
	}

	// Commit 2: Bob moves ProcessOrder -> checkout.go, renames it to HandleOrder,
	// renames parameter ord -> item, and changes comments (BodyHash & Signature
	// both differ, but SkeletonHash matches!).
	v2 := []byte("package shop\n\nfunc HandleOrder(item *Order) error {\n\t/* moved and renamed parameter */\n\tif item == nil {\n\t\treturn ErrEmpty\n\t}\n\treturn persist(item)\n}\n")
	if err := r.Remove([]string{"order.go"}, false); err != nil {
		t.Fatalf("Remove order.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "checkout.go"), v2, 0o644); err != nil {
		t.Fatalf("write checkout.go: %v", err)
	}
	if err := r.Add([]string{"checkout.go"}); err != nil {
		t.Fatalf("Add c2: %v", err)
	}
	c2, err := r.Commit("move and rename HandleOrder", "Bob <bob@example.com>")
	if err != nil {
		t.Fatalf("Commit c2: %v", err)
	}

	// Commit 3: Carol touches an unrelated file; HandleOrder must still track
	// back through c2 -> c1 in LogByEntity!
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# shop\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	if err := r.Add([]string{"README.md"}); err != nil {
		t.Fatalf("Add c3: %v", err)
	}
	c3, err := r.Commit("docs", "Carol <carol@example.com>")
	if err != nil {
		t.Fatalf("Commit c3: %v", err)
	}

	logs, err := r.LogByEntity(c3, 10, "checkout.go", "decl:function_declaration::HandleOrder:0")
	if err != nil {
		t.Fatalf("LogByEntity: %v", err)
	}
	if len(logs) != 2 {
		t.Fatalf("expected 2 commits in entity lineage across move+rename (c2 and c1), got %d: %+v", len(logs), logs)
	}
	if logs[0].Hash != c2 || logs[1].Hash != c1 {
		t.Fatalf("unexpected lineage commits: got [%s, %s], want [%s, %s]", logs[0].Hash, logs[1].Hash, c2, c1)
	}

	blames, err := r.BlameFile("checkout.go", 10)
	if err != nil {
		t.Fatalf("BlameFile: %v", err)
	}
	if len(blames) != 1 || blames[0].CommitHash != c2 {
		t.Fatalf("unexpected BlameFile result: %+v", blames)
	}
}
