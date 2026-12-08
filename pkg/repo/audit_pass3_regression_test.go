package repo

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/remote"
)

func TestPass3ModulePathConfinementAndReciprocalClean(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	// Traversal path in .graftmodules must be rejected at parse/validate time.
	_, err = ParseGraftModules(strings.NewReader("[module \"escape\"]\n\turl = https://example.com/x\n\tpath = ../../outside\n"))
	if err == nil {
		t.Fatalf("expected traversal module path to fail validation")
	}

	// Traversal module name must also be rejected.
	_, err = ParseGraftModules(strings.NewReader("[module \"../escape\"]\n\turl = https://example.com/x\n\tpath = sub/mod\n"))
	if err == nil {
		t.Fatalf("expected traversal module name to fail validation")
	}

	// Pre-existing non-empty directory without reciprocal .graft marker must NOT be wiped.
	modDir := filepath.Join(dir, "vendor", "mod")
	if err := os.MkdirAll(modDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(modDir, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create a valid commit to lock the module to.
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Add([]string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	commitHash, err := r.Commit("init", "tester")
	if err != nil {
		t.Fatal(err)
	}

	if err := r.syncModule(
		ModuleEntry{Name: "mod", URL: "https://example.com/mod", Path: "vendor/mod"},
		ModuleLockEntry{Commit: commitHash},
	); err == nil {
		t.Fatalf("expected syncModule to refuse cleaning unrelated non-empty directory")
	}
	if got, err := os.ReadFile(sentinel); err != nil || string(got) != "precious" {
		t.Fatalf("sentinel file was modified or deleted: err=%v data=%q", err, string(got))
	}
}

func TestPass3LFSPushRejectsUnrequestedOrTraversalOID(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	// Store a real LFS object and commit a pointer to it.
	payload := []byte("real lfs payload bytes")
	oid, err := r.StoreLFSObject(payload)
	if err != nil {
		t.Fatalf("StoreLFSObject: %v", err)
	}
	ptr := fmt.Sprintf("version graft-lfs/1\noid sha256:%s\nsize %d\n", oid, len(payload))
	if err := os.WriteFile(filepath.Join(dir, "big.bin"), []byte(ptr), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Add([]string{"big.bin"}); err != nil {
		t.Fatal(err)
	}
	commitHash, err := r.Commit("add lfs pointer", "tester")
	if err != nil {
		t.Fatal(err)
	}

	// Malicious LFS batch server returns a path-traversal OID pointing to a local secret.
	var uploadHit bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/objects/batch") {
			resp := remote.LFSBatchResponse{
				Objects: []remote.LFSBatchResponseObject{
					{
						OID:  "../..//etc/passwd",
						Size: int64(len(payload)),
						Actions: map[string]remote.LFSAction{
							"upload": {Href: "http://" + req.Host + "/upload"},
						},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		uploadHit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	lfsClient := &remote.LFSClient{
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	}
	if _, err := r.PushLFSObjects(context.Background(), lfsClient, commitHash); err == nil {
		t.Fatalf("expected PushLFSObjects to reject traversal OID from server")
	}
	if uploadHit {
		t.Fatalf("upload endpoint should never have been called for malicious server OID")
	}

	// Also verify ReadLFSObject rejects short and traversal OIDs without panicking.
	if _, err := r.ReadLFSObject("x"); err == nil {
		t.Fatalf("expected short OID to fail")
	}
	if _, err := r.ReadLFSObject("../../etc/passwd"); err == nil {
		t.Fatalf("expected traversal OID to fail")
	}
}

func TestPass3GitReservedAndFastForwardPreservesUnstagedEdits(t *testing.T) {
	if _, err := validateRepoPath(".git/config"); err == nil {
		t.Fatalf("expected .git/config to be rejected as reserved VCS directory")
	}
	if _, err := validateRepoPath(".GIT/HEAD"); err == nil {
		t.Fatalf("expected .GIT/HEAD to be rejected case-insensitively")
	}

	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Add([]string{"a.txt", "b.txt"}); err != nil {
		t.Fatal(err)
	}
	baseHash, err := r.Commit("base", "tester")
	if err != nil {
		t.Fatal(err)
	}

	// Create feature branch changing only a.txt.
	if err := r.CreateBranch("feature", baseHash); err != nil {
		t.Fatal(err)
	}
	if err := r.Checkout("feature"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Add([]string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Commit("change a", "tester"); err != nil {
		t.Fatal(err)
	}

	// Switch back to main and make an UNSTAGED edit to b.txt.
	if err := r.Checkout("main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("local unstaged edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Fast-forward merge feature into main: must update a.txt AND preserve b.txt's unstaged edit!
	report, err := r.Merge("feature")
	if err != nil {
		t.Fatalf("Merge fast-forward: %v", err)
	}
	if !report.IsFastForward {
		t.Fatalf("expected fast-forward merge")
	}
	gotB, err := os.ReadFile(filepath.Join(dir, "b.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotB) != "local unstaged edit\n" {
		t.Fatalf("fast-forward merge clobbered unrelated unstaged edit: got %q", string(gotB))
	}
}

func TestPass3SparseCheckoutPreservesExcludedFilesOnCommit(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "visible"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "hidden"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "visible", "v.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hidden", "h.txt"), []byte("h1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Add([]string{"visible/v.txt", "hidden/h.txt"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Commit("initial", "tester"); err != nil {
		t.Fatal(err)
	}

	if err := r.SparseCheckoutSet([]string{"visible/"}); err != nil {
		t.Fatalf("SparseCheckoutSet: %v", err)
	}
	// hidden/h.txt should not be on disk, but MUST survive in the next commit's tree.
	if _, err := os.Stat(filepath.Join(dir, "hidden", "h.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected hidden/h.txt to be unmaterialized")
	}
	if err := os.WriteFile(filepath.Join(dir, "visible", "v.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Add([]string{"visible/v.txt"}); err != nil {
		t.Fatal(err)
	}
	nextHash, err := r.Commit("update visible only", "tester")
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	commit, err := r.Store.ReadCommit(nextHash)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := r.FlattenTree(commit.TreeHash)
	if err != nil {
		t.Fatal(err)
	}
	foundHidden := false
	for _, e := range entries {
		if e.Path == "hidden/h.txt" {
			foundHidden = true
		}
	}
	if !foundHidden {
		t.Fatalf("sparse checkout commit silently deleted excluded file hidden/h.txt!")
	}
}

func TestPass3TagHeaderMismatchAndZipExecMode(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.Add([]string{"run.sh"}); err != nil {
		t.Fatal(err)
	}
	c1, err := r.Commit("add script", "tester")
	if err != nil {
		t.Fatal(err)
	}

	// Verify ZIP export preserves executable bit.
	var zipBuf bytes.Buffer
	if err := r.Archive(&zipBuf, string(c1), ArchiveOptions{Format: "zip"}); err != nil {
		t.Fatalf("Archive zip: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBuf.Bytes()), int64(zipBuf.Len()))
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	if len(zr.File) != 1 || zr.File[0].Mode()&0o111 == 0 {
		t.Fatalf("expected executable mode in ZIP entry, got %o", zr.File[0].Mode())
	}

	// Verify validateSignedTagHeaders rejects outer TargetHash mismatch.
	sum := sha256.Sum256([]byte("other"))
	otherHash := object.Hash(hex.EncodeToString(sum[:]))
	payload := []byte("object " + string(c1) + "\ntype commit\ntag v1.0.0\ntagger a 0 +0000\n\nmsg\n")
	if err := validateSignedTagHeaders(payload, "v1.0.0", otherHash, r.Store); err == nil {
		t.Fatalf("expected validateSignedTagHeaders to reject mismatched target hash")
	}
	if err := validateSignedTagHeaders(payload, "v2.0.0", c1, r.Store); err == nil {
		t.Fatalf("expected validateSignedTagHeaders to reject mismatched tag name")
	}
}
