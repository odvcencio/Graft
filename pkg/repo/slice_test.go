package repo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/odvcencio/graft/pkg/entity"
	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/tqindex"
)

func initSliceTestRepo(t *testing.T, files map[string]string) (*Repo, object.Hash) {
	t.Helper()
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	paths := make([]string, 0, len(files))
	for rel, content := range files {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("MkdirAll %s: %v", rel, err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile %s: %v", rel, err)
		}
		paths = append(paths, rel)
	}
	if err := r.Add(paths); err != nil {
		t.Fatalf("Add: %v", err)
	}
	commitHash, err := r.Commit("initial slice test commit", "tester <tester@example.com>")
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	commitObj, err := r.Store.ReadCommit(commitHash)
	if err != nil {
		t.Fatalf("ReadCommit: %v", err)
	}
	return r, commitObj.TreeHash
}

func TestSliceReadZeroDiskCheckout(t *testing.T) {
	files := map[string]string{
		"pkg/mathutil/math.go": `package mathutil

func Double(x int) int {
	return x * 2
}

func Compute(x int) int {
	return Double(x) + 1
}

func Unused() int {
	return 42
}
`,
		"cmd/app/main.go": `package main

import "example.com/pkg/mathutil"

func RunApp(n int) int {
	return mathutil.Compute(n)
}
`,
	}

	r, baseTree := initSliceTestRepo(t, files)

	// Delete ALL working-tree files on disk to prove ReadSlice requires zero disk checkout.
	for rel := range files {
		if err := os.Remove(filepath.Join(r.RootDir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("remove %s: %v", rel, err)
		}
	}

	slice, err := r.ReadSlice(context.Background(), baseTree, []string{
		"pkg/mathutil/math.go::Compute",
	}, SliceOptions{})
	if err != nil {
		t.Fatalf("ReadSlice: %v", err)
	}

	if slice.BaseTree != baseTree {
		t.Fatalf("BaseTree = %s, want %s", slice.BaseTree, baseTree)
	}
	if slice.BudgetTokens != DefaultSliceBudgetTokens {
		t.Fatalf("BudgetTokens = %d, want %d", slice.BudgetTokens, DefaultSliceBudgetTokens)
	}
	if len(slice.Targets) != 1 {
		t.Fatalf("len(Targets) = %d, want 1", len(slice.Targets))
	}
	target := slice.Targets[0]
	if target.Path != "pkg/mathutil/math.go" || target.Name != "Compute" {
		t.Fatalf("unexpected target: %+v", target)
	}
	if target.IdentityKey == "" || target.BodyHash == "" || target.SignatureHash == "" {
		t.Fatalf("expected non-empty IdentityKey/BodyHash/SignatureHash, got %+v", target)
	}
	if !strings.Contains(target.Body, "Double(x) + 1") {
		t.Fatalf("unexpected target body: %q", target.Body)
	}
	if target.StartLine <= 0 || target.EndLine < target.StartLine {
		t.Fatalf("invalid line range: %d..%d", target.StartLine, target.EndLine)
	}

	// Verify 1-hop contracts contain both callee (Double) and caller (RunApp),
	// and do NOT contain unrelated Unused().
	foundCallee := false
	foundCaller := false
	for _, c := range slice.Contracts {
		switch c.Name {
		case "Double":
			if c.Relation == "callee" && c.Path == "pkg/mathutil/math.go" && c.Signature != "" {
				foundCallee = true
			}
		case "RunApp":
			if c.Relation == "caller" && c.Path == "cmd/app/main.go" && c.Signature != "" {
				foundCaller = true
			}
		case "Unused":
			t.Errorf("unexpected unrelated contract Unused in %+v", slice.Contracts)
		}
	}
	if !foundCallee {
		t.Fatalf("expected callee contract Double in %+v", slice.Contracts)
	}
	if !foundCaller {
		t.Fatalf("expected caller contract RunApp in %+v", slice.Contracts)
	}

	// Verify selector by exact IdentityKey and by bare file path (all declarations).
	byKey, err := r.ReadSlice(context.Background(), baseTree, []string{
		"pkg/mathutil/math.go::" + target.IdentityKey,
	}, SliceOptions{})
	if err != nil {
		t.Fatalf("ReadSlice by identity key: %v", err)
	}
	if len(byKey.Targets) != 1 || byKey.Targets[0].BodyHash != target.BodyHash {
		t.Fatalf("byKey targets mismatch: %+v", byKey.Targets)
	}

	wholeFile, err := r.ReadSlice(context.Background(), baseTree, []string{
		"pkg/mathutil/math.go",
	}, SliceOptions{})
	if err != nil {
		t.Fatalf("ReadSlice by file path: %v", err)
	}
	if len(wholeFile.Targets) != 3 {
		t.Fatalf("wholeFile targets = %d, want 3 declarations", len(wholeFile.Targets))
	}
}

func TestSliceReadBudgetAndExemplars(t *testing.T) {
	files := map[string]string{
		"auth/token.go": `package auth

func ValidateToken(raw string) bool {
	return len(raw) > 10
}

func VerifySessionToken(token string) bool {
	return len(token) > 10 && token[0] == 's'
}

func ParseJWTHeader(header string) string {
	return header
}
`,
		"billing/invoice.go": `package billing

func ComputeInvoiceTotal(items []int) int {
	total := 0
	for _, v := range items {
		total += v
	}
	return total
}
`,
	}

	r, baseTree := initSliceTestRepo(t, files)

	// Ensure vectors are indexed in GTQV (Commit also auto-indexes them).
	emb := tqindex.NewStructuralEmbedder()
	if _, err := r.IndexTreeVectors(context.Background(), baseTree, "", emb); err != nil {
		t.Fatalf("IndexTreeVectors: %v", err)
	}
	vecIdx, err := r.OpenVectorIndex()
	if err != nil {
		t.Fatalf("OpenVectorIndex: %v", err)
	}
	if vecIdx.Len() == 0 {
		t.Fatal("expected non-zero indexed vectors in GTQV")
	}

	slice, err := r.ReadSlice(context.Background(), baseTree, []string{"auth/token.go::ValidateToken"}, SliceOptions{
		BudgetTokens:     4000,
		IncludeExemplars: true,
		ExemplarTopK:     2,
		Embedder:         emb,
	})
	if err != nil {
		t.Fatalf("ReadSlice with exemplars: %v", err)
	}
	if len(slice.Exemplars) == 0 {
		t.Fatal("expected at least 1 semantic exemplar from GTQV index")
	}
	for _, ex := range slice.Exemplars {
		if ex.Path == "auth/token.go" && ex.IdentityKey == slice.Targets[0].IdentityKey {
			t.Errorf("exemplars must exclude target chunk itself: %+v", ex)
		}
		if ex.ChunkHash == "" {
			t.Errorf("exemplar missing ChunkHash: %+v", ex)
		}
	}

	// Very tight budget should mark Truncated=true and omit exemplars/contracts beyond budget.
	tight, err := r.ReadSlice(context.Background(), baseTree, []string{"auth/token.go::ValidateToken"}, SliceOptions{
		BudgetTokens:     1,
		IncludeExemplars: true,
		ExemplarTopK:     2,
		Embedder:         emb,
	})
	if err != nil {
		t.Fatalf("ReadSlice tight budget: %v", err)
	}
	if !tight.Truncated {
		t.Fatalf("expected Truncated=true with tight budget, got %+v", tight)
	}
	if len(tight.Exemplars) != 0 {
		t.Fatalf("expected 0 exemplars under 1-token budget, got %d", len(tight.Exemplars))
	}
}

func TestSliceApplyChunkPatchsetCASRejection(t *testing.T) {
	files := map[string]string{
		"calc.go": `package calc

func Add(a, b int) int {
	return a + b
}
`,
	}
	r, baseTree := initSliceTestRepo(t, files)

	slice, err := r.ReadSlice(context.Background(), baseTree, []string{"calc.go::Add"}, SliceOptions{})
	if err != nil {
		t.Fatalf("ReadSlice: %v", err)
	}
	target := slice.Targets[0]

	// 1. Stale ExpectedBodyHash must fail with structured ChunkPatchConflictError.
	_, err = r.ApplyChunkPatchset(baseTree, []ChunkPatch{
		{
			Path:             "calc.go",
			IdentityKey:      target.IdentityKey,
			ExpectedBodyHash: "deadbeef00000000000000000000000000000000000000000000000000000000",
			Action:           ChunkPatchReplace,
			NewBody:          "func Add(a, b int) int {\n\treturn a + b + 1\n}",
		},
	})
	if !errors.Is(err, ErrPatchConflict) {
		t.Fatalf("err = %v, want ErrPatchConflict", err)
	}
	var conflictErr *ChunkPatchConflictError
	if !errors.As(err, &conflictErr) {
		t.Fatalf("expected *ChunkPatchConflictError, got %T", err)
	}
	if conflictErr.Path != "calc.go" || conflictErr.Field != "body_hash" || conflictErr.ActualHash != target.BodyHash {
		t.Fatalf("unexpected conflict details: %+v", conflictErr)
	}

	// 2. Stale ExpectedSignatureHash must also fail with structured ChunkPatchConflictError.
	_, err = r.ApplyChunkPatchset(baseTree, []ChunkPatch{
		{
			Path:                  "calc.go",
			IdentityKey:           target.IdentityKey,
			ExpectedBodyHash:      target.BodyHash,
			ExpectedSignatureHash: "stale-sig-hash",
			Action:                ChunkPatchReplace,
			NewBody:               "func Add(a, b int) int {\n\treturn a + b + 1\n}",
		},
	})
	if !errors.Is(err, ErrPatchConflict) {
		t.Fatalf("err = %v, want ErrPatchConflict", err)
	}
	if !errors.As(err, &conflictErr) || conflictErr.Field != "signature_hash" || conflictErr.ActualHash != target.SignatureHash {
		t.Fatalf("unexpected signature conflict details: %+v", conflictErr)
	}
}

func TestSliceApplyChunkPatchsetSyntaxGate(t *testing.T) {
	files := map[string]string{
		"broken.go": `package broken

func Valid() int {
	return 1
}
`,
	}
	r, baseTree := initSliceTestRepo(t, files)

	slice, err := r.ReadSlice(context.Background(), baseTree, []string{"broken.go::Valid"}, SliceOptions{})
	if err != nil {
		t.Fatalf("ReadSlice: %v", err)
	}
	target := slice.Targets[0]

	brokenBody := "func Valid() int {\n\treturn ((\n"
	_, err = r.ApplyChunkPatchset(baseTree, []ChunkPatch{
		{
			Path:             "broken.go",
			IdentityKey:      target.IdentityKey,
			ExpectedBodyHash: target.BodyHash,
			Action:           ChunkPatchReplace,
			NewBody:          brokenBody,
		},
	})
	if !errors.Is(err, ErrPatchSyntaxError) {
		t.Fatalf("err = %v, want ErrPatchSyntaxError", err)
	}
	var syntaxErr *ChunkPatchSyntaxError
	if !errors.As(err, &syntaxErr) || syntaxErr.Path != "broken.go" {
		t.Fatalf("unexpected syntax error details: %+v", syntaxErr)
	}

	// With AllowSyntaxErrors=true, patch succeeds and reports diagnostics.
	res, err := r.ApplyChunkPatchset(baseTree, []ChunkPatch{
		{
			Path:              "broken.go",
			IdentityKey:       target.IdentityKey,
			ExpectedBodyHash:  target.BodyHash,
			Action:            ChunkPatchReplace,
			NewBody:           brokenBody,
			AllowSyntaxErrors: true,
		},
	})
	if err != nil {
		t.Fatalf("ApplyChunkPatchset with AllowSyntaxErrors=true failed: %v", err)
	}
	if res.NewTreeHash == "" || res.NewTreeHash == baseTree {
		t.Fatalf("expected new tree hash, got %s", res.NewTreeHash)
	}
	if len(res.Diagnostics) == 0 {
		t.Fatalf("expected diagnostics when AllowSyntaxErrors=true")
	}
}

func TestSliceApplyChunkPatchsetMultiFileAndPureObjectStore(t *testing.T) {
	for _, chunkStoreEnabled := range []bool{true, false} {
		name := "v2_chunk_store"
		if !chunkStoreEnabled {
			name = "v1_blob_store"
		}
		t.Run(name, func(t *testing.T) {
			files := map[string]string{
				"pkg/a/a.go": `package a

func Alpha(x int) int {
	return x + 1
}

func Deprecated() int {
	return 0
}
`,
				"pkg/b/b.go": `package b

func Beta() string {
	return "v1"
}
`,
				"untouched.go": `package root

func KeepMe() bool {
	return true
}
`,
			}

			r, baseTree := initSliceTestRepo(t, files)
			if !chunkStoreEnabled {
				if err := r.SetRepositoryFeature("chunk_store", false); err != nil {
					t.Fatalf("disable chunk_store: %v", err)
				}
			}

			// Snapshot working tree and .graft/index bytes before patching.
			origIndex, err := os.ReadFile(filepath.Join(r.GraftDir, "index"))
			if err != nil {
				t.Fatalf("read index: %v", err)
			}
			origA, err := os.ReadFile(filepath.Join(r.RootDir, "pkg/a/a.go"))
			if err != nil {
				t.Fatalf("read pkg/a/a.go: %v", err)
			}

			slice, err := r.ReadSlice(context.Background(), baseTree, []string{
				"pkg/a/a.go::Alpha",
				"pkg/a/a.go::Deprecated",
				"pkg/b/b.go::Beta",
			}, SliceOptions{})
			if err != nil {
				t.Fatalf("ReadSlice: %v", err)
			}
			if len(slice.Targets) != 3 {
				t.Fatalf("len(Targets) = %d, want 3", len(slice.Targets))
			}

			res, err := r.ApplyChunkPatchset(baseTree, []ChunkPatch{
				{
					Path:                  "pkg/a/a.go",
					IdentityKey:           slice.Targets[0].IdentityKey,
					ExpectedBodyHash:      slice.Targets[0].BodyHash,
					ExpectedSignatureHash: slice.Targets[0].SignatureHash,
					Action:                ChunkPatchReplace,
					NewBody:               "func Alpha(x, y int) int {\n\treturn x + y\n}",
				},
				{
					Path:             "pkg/a/a.go",
					IdentityKey:      slice.Targets[1].IdentityKey,
					ExpectedBodyHash: slice.Targets[1].BodyHash,
					Action:           ChunkPatchDelete,
				},
				{
					Path:        "pkg/b/b.go",
					IdentityKey: slice.Targets[2].IdentityKey,
					Action:      ChunkPatchInsert,
					NewBody:     "func Gamma() string {\n\treturn \"gamma\"\n}",
				},
			})
			if err != nil {
				t.Fatalf("ApplyChunkPatchset: %v", err)
			}

			if res.BaseTree != baseTree {
				t.Fatalf("BaseTree = %s, want %s", res.BaseTree, baseTree)
			}
			if res.NewTreeHash == "" || res.NewTreeHash == baseTree {
				t.Fatalf("expected distinct NewTreeHash, got %s", res.NewTreeHash)
			}
			if len(res.ModifiedPaths) != 2 || res.ModifiedPaths[0] != "pkg/a/a.go" || res.ModifiedPaths[1] != "pkg/b/b.go" {
				t.Fatalf("ModifiedPaths = %v", res.ModifiedPaths)
			}

			// Verify signature changes: Alpha modified, Deprecated removed, Gamma added.
			sigByName := make(map[string]SignatureChangeDetail)
			for _, sc := range res.SignatureChanges {
				sigByName[sc.Name] = sc
			}
			if sc, ok := sigByName["Alpha"]; !ok || sc.ChangeType != "modified" || sc.OldSignatureHash == sc.NewSignatureHash {
				t.Fatalf("expected modified signature change for Alpha, got %+v", res.SignatureChanges)
			}
			if sc, ok := sigByName["Deprecated"]; !ok || sc.ChangeType != "removed" {
				t.Fatalf("expected removed signature change for Deprecated, got %+v", res.SignatureChanges)
			}
			if sc, ok := sigByName["Gamma"]; !ok || sc.ChangeType != "added" {
				t.Fatalf("expected added signature change for Gamma, got %+v", res.SignatureChanges)
			}

			// Verify working directory and .graft/index were NOT touched.
			afterIndex, err := os.ReadFile(filepath.Join(r.GraftDir, "index"))
			if err != nil {
				t.Fatalf("read index after patch: %v", err)
			}
			if string(afterIndex) != string(origIndex) {
				t.Fatal(".graft/index was modified by ApplyChunkPatchset")
			}
			afterA, err := os.ReadFile(filepath.Join(r.RootDir, "pkg/a/a.go"))
			if err != nil {
				t.Fatalf("read pkg/a/a.go after patch: %v", err)
			}
			if string(afterA) != string(origA) {
				t.Fatal("working tree file pkg/a/a.go was modified by ApplyChunkPatchset")
			}

			// Verify NewTreeHash is fully readable via FlattenTree + Store.ReadBlob.
			entries, err := r.FlattenTree(res.NewTreeHash)
			if err != nil {
				t.Fatalf("FlattenTree(NewTreeHash): %v", err)
			}
			byPath := indexByPath(entries)
			if len(byPath) != 3 {
				t.Fatalf("expected 3 files in new tree, got %d", len(byPath))
			}

			blobA, err := r.Store.ReadBlob(byPath["pkg/a/a.go"].BlobHash)
			if err != nil {
				t.Fatalf("ReadBlob(pkg/a/a.go): %v", err)
			}
			textA := string(blobA.Data)
			if !strings.Contains(textA, "func Alpha(x, y int) int") || strings.Contains(textA, "Deprecated") {
				t.Fatalf("unexpected pkg/a/a.go contents:\n%s", textA)
			}
			if byPath["pkg/a/a.go"].EntityListHash == "" {
				t.Fatal("expected non-empty EntityListHash for patched pkg/a/a.go")
			}

			blobB, err := r.Store.ReadBlob(byPath["pkg/b/b.go"].BlobHash)
			if err != nil {
				t.Fatalf("ReadBlob(pkg/b/b.go): %v", err)
			}
			textB := string(blobB.Data)
			if !strings.Contains(textB, "func Beta()") || !strings.Contains(textB, "func Gamma()") {
				t.Fatalf("unexpected pkg/b/b.go contents:\n%s", textB)
			}

			blobUntouched, err := r.Store.ReadBlob(byPath["untouched.go"].BlobHash)
			if err != nil {
				t.Fatalf("ReadBlob(untouched.go): %v", err)
			}
			if !strings.Contains(string(blobUntouched.Data), "func KeepMe()") {
				t.Fatalf("unexpected untouched.go contents:\n%s", string(blobUntouched.Data))
			}

			// Chain a second ReadSlice directly against NewTreeHash (zero disk checkout).
			chained, err := r.ReadSlice(context.Background(), res.NewTreeHash, []string{"pkg/b/b.go::Gamma"}, SliceOptions{})
			if err != nil {
				t.Fatalf("ReadSlice on NewTreeHash: %v", err)
			}
			if len(chained.Targets) != 1 || chained.Targets[0].Name != "Gamma" {
				t.Fatalf("unexpected chained slice targets: %+v", chained.Targets)
			}
		})
	}
}

func TestSliceApplyChunkPatchsetSubChunkCollapse(t *testing.T) {
	// Build a large Go function exceeding DefaultSubChunkLineThreshold (120 lines)
	// with switch cases so entity.Extract decomposes it into sub-chunks.
	var sb strings.Builder
	sb.WriteString("package big\n\nfunc Dispatch(code int) int {\n\tswitch code {\n")
	for i := 0; i < 45; i++ {
		fmt.Fprintf(&sb, "\tcase %d:\n\t\tv := %d\n\t\treturn v * 2\n", i, i)
	}
	sb.WriteString("\tdefault:\n\t\treturn -1\n\t}\n}\n")
	src := sb.String()

	// Confirm the fixture actually triggers sub-chunking.
	el, err := entity.Extract("big.go", []byte(src))
	if err != nil {
		t.Fatalf("entity.Extract: %v", err)
	}
	subCount := 0
	for i := range el.Entities {
		if el.Entities[i].IsSubChunk() {
			subCount++
		}
	}
	if subCount < 2 {
		t.Fatalf("expected fixture to produce >= 2 sub-chunks, got %d", subCount)
	}

	r, baseTree := initSliceTestRepo(t, map[string]string{"big.go": src})

	// ReadSlice for parent declaration should return the collapsed whole body.
	slice, err := r.ReadSlice(context.Background(), baseTree, []string{"big.go::Dispatch"}, SliceOptions{})
	if err != nil {
		t.Fatalf("ReadSlice parent of sub-chunked decl: %v", err)
	}
	if len(slice.Targets) != 1 {
		t.Fatalf("len(Targets) = %d, want 1", len(slice.Targets))
	}
	target := slice.Targets[0]
	if !strings.Contains(target.Body, "case 44:") || !strings.Contains(target.Body, "default:") {
		t.Fatalf("expected collapsed full body for Dispatch, got len=%d", len(target.Body))
	}

	// Replace the parent declaration cleanly; CollapseSubChunks must prevent leftover sub-chunks.
	res, err := r.ApplyChunkPatchset(baseTree, []ChunkPatch{
		{
			Path:             "big.go",
			IdentityKey:      target.IdentityKey,
			ExpectedBodyHash: target.BodyHash,
			Action:           ChunkPatchReplace,
			NewBody:          "func Dispatch(code int) int {\n\treturn code * 2\n}",
		},
	})
	if err != nil {
		t.Fatalf("ApplyChunkPatchset on sub-chunked parent: %v", err)
	}

	entries, err := r.FlattenTree(res.NewTreeHash)
	if err != nil {
		t.Fatalf("FlattenTree: %v", err)
	}
	byPath := indexByPath(entries)
	blob, err := r.Store.ReadBlob(byPath["big.go"].BlobHash)
	if err != nil {
		t.Fatalf("ReadBlob: %v", err)
	}
	got := string(blob.Data)
	if strings.Contains(got, "case 44:") || !strings.Contains(got, "return code * 2") {
		t.Fatalf("expected clean collapsed replacement, got:\n%s", got)
	}
	// Body-only change should report zero signature changes.
	if len(res.SignatureChanges) != 0 {
		t.Fatalf("expected 0 signature changes for body-only edit, got %+v", res.SignatureChanges)
	}
}

func TestSliceRejectsReservedVCSDirsAndCaseCollisions(t *testing.T) {
	files := map[string]string{
		"pkg/calc.go": `package pkg

func Calc(x int) int {
	return x + 1
}
`,
	}
	r, baseTree := initSliceTestRepo(t, files)

	reservedPaths := []string{
		".graft/config",
		".git/hooks/pre-commit",
		".got/HEAD",
		".gts/index.json",
		"sub/.GRAFT/evil.go",
		"sub/.Git/config",
	}

	for _, p := range reservedPaths {
		if _, err := r.ReadSlice(context.Background(), baseTree, []string{p}, SliceOptions{}); err == nil {
			t.Errorf("ReadSlice(%q) succeeded, want reserved VCS dir rejection", p)
		}
		if _, err := r.ReadSlice(context.Background(), baseTree, []string{p + "::Foo"}, SliceOptions{}); err == nil {
			t.Errorf("ReadSlice(%q::Foo) succeeded, want reserved VCS dir rejection", p)
		}
		if _, err := r.ApplyChunkPatchset(baseTree, []ChunkPatch{
			{
				Path:    p,
				Action:  ChunkPatchInsert,
				NewBody: "malicious",
			},
		}); err == nil {
			t.Errorf("ApplyChunkPatchset(%q) succeeded, want reserved VCS dir rejection", p)
		}
	}

	// Case-collision within the same patchset batch.
	if _, err := r.ApplyChunkPatchset(baseTree, []ChunkPatch{
		{Path: "pkg/NewFile.go", Action: ChunkPatchInsert, NewBody: "package pkg\n\nfunc A() {}\n"},
		{Path: "pkg/newfile.go", Action: ChunkPatchInsert, NewBody: "package pkg\n\nfunc B() {}\n"},
	}); err == nil {
		t.Fatal("expected case-collision error for pkg/NewFile.go vs pkg/newfile.go")
	}

	// Case-collision against an existing file in baseTree.
	if _, err := r.ApplyChunkPatchset(baseTree, []ChunkPatch{
		{Path: "pkg/Calc.go", Action: ChunkPatchInsert, NewBody: "package pkg\n\nfunc Other() {}\n"},
	}); err == nil {
		t.Fatal("expected case-collision error for pkg/Calc.go against existing pkg/calc.go")
	}
}

func TestSliceRejectsFileDirTreeClobbering(t *testing.T) {
	files := map[string]string{
		"pkg/sub/a.go": `package sub

func A() int {
	return 1
}
`,
	}
	r, baseTree := initSliceTestRepo(t, files)

	// 1. Inserting a file at an existing directory path must fail (never clobber subtree).
	if _, err := r.ApplyChunkPatchset(baseTree, []ChunkPatch{
		{
			Path:    "pkg/sub",
			Action:  ChunkPatchInsert,
			NewBody: "not a directory",
		},
	}); err == nil {
		t.Fatal("expected error when patching file at existing directory path pkg/sub")
	}

	// 2. Inserting a file under an existing regular file must fail (never clobber file).
	if _, err := r.ApplyChunkPatchset(baseTree, []ChunkPatch{
		{
			Path:    "pkg/sub/a.go/child.go",
			Action:  ChunkPatchInsert,
			NewBody: "package child\n\nfunc Child() {}\n",
		},
	}); err == nil {
		t.Fatal("expected error when patching file under existing regular file pkg/sub/a.go")
	}

	// 3. Batch containing both parent path and nested child path must fail.
	if _, err := r.ApplyChunkPatchset(baseTree, []ChunkPatch{
		{Path: "pkg/newdir", Action: ChunkPatchInsert, NewBody: "file"},
		{Path: "pkg/newdir/nested.go", Action: ChunkPatchInsert, NewBody: "package newdir\n\nfunc X() {}\n"},
	}); err == nil {
		t.Fatal("expected error when batch contains conflicting file and directory path pkg/newdir")
	}

	// 4. Direct updateTreeWithFiles defense-in-depth checks.
	dummyBlob, err := r.Store.WriteBlob(&object.Blob{Data: []byte("x")})
	if err != nil {
		t.Fatalf("WriteBlob: %v", err)
	}
	if _, err := r.updateTreeWithFiles(baseTree, map[string]object.TreeEntry{
		"pkg/sub": {Name: "sub", Mode: object.TreeModeFile, BlobHash: dummyBlob},
	}); err == nil {
		t.Fatal("updateTreeWithFiles must reject overwriting directory pkg/sub with file")
	}
	if _, err := r.updateTreeWithFiles(baseTree, map[string]object.TreeEntry{
		"pkg/sub/a.go/nested": {Name: "nested", Mode: object.TreeModeFile, BlobHash: dummyBlob},
	}); err == nil {
		t.Fatal("updateTreeWithFiles must reject overwriting file pkg/sub/a.go with directory")
	}
}

func TestSliceExemplarQueryUTF8Truncation(t *testing.T) {
	// Place multi-byte runes (2-byte, 3-byte, 4-byte) across the 2048-byte truncation boundary.
	for _, sample := range []string{"é", "日", "🚀"} {
		for pad := 0; pad < 4; pad++ {
			body := strings.Repeat("a", pad) + strings.Repeat(sample, 1200)
			q := buildSliceExemplarQuery([]SliceTargetChunk{
				{
					Name:      "UnicodeFunc",
					Signature: "func UnicodeFunc()",
					Body:      body,
				},
			})
			if !utf8.ValidString(q) {
				t.Fatalf("buildSliceExemplarQuery produced invalid UTF-8 for sample=%q pad=%d", sample, pad)
			}
			if len(q) > 2048 {
				t.Fatalf("query len = %d, want <= 2048", len(q))
			}
		}
	}
}
