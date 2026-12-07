package repo

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/pqc"
)

func TestAudit_RefTraversalAndReservedPathsRejected(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	badRefs := []string{
		"refs/heads/../../evil",
		"refs/heads/../HEAD",
		"../outside",
		"refs/heads/a..b",
		"refs/heads/foo.lock",
		"refs/heads/.hidden",
	}
	for _, ref := range badRefs {
		if err := r.UpdateRefCAS(ref, object.Hash("deadbeef"), ""); err == nil {
			t.Errorf("UpdateRefCAS(%q) unexpectedly succeeded", ref)
		}
		if err := r.DeleteRefCAS(ref, object.Hash("deadbeef")); err == nil {
			t.Errorf("DeleteRefCAS(%q) unexpectedly succeeded", ref)
		}
	}

	if err := r.SetRemote("../evil", "https://example.com/a/b"); err == nil {
		t.Fatal("SetRemote with traversal name unexpectedly succeeded")
	}

	for _, p := range []string{".graft/config.json", ".GRAFT/hooks", ".got/HEAD", "a\tb.txt", "a\nb.txt"} {
		if _, err := validateRepoPath(p); err == nil {
			t.Errorf("validateRepoPath(%q) unexpectedly succeeded", p)
		}
	}
}

func TestAudit_MergeBlocksDirtyWorktreeAndUnrelatedStaged(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	writeFile(t, filepath.Join(dir, "a.txt"), []byte("base\n"))
	if err := r.Add([]string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	baseHash, err := r.Commit("base", "tester")
	if err != nil {
		t.Fatal(err)
	}

	if err := r.CreateBranch("feat", baseHash); err != nil {
		t.Fatal(err)
	}
	if err := r.Checkout("feat"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "a.txt"), []byte("feat\n"))
	if err := r.Add([]string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Commit("feat", "tester"); err != nil {
		t.Fatal(err)
	}

	if err := r.Checkout("main"); err != nil {
		t.Fatal(err)
	}
	// Dirty local edit to a.txt must block merge.
	writeFile(t, filepath.Join(dir, "a.txt"), []byte("local dirty\n"))
	if _, err := r.Merge("feat"); err == nil {
		t.Fatal("expected merge to fail when affected file has uncommitted changes")
	}

	// Restore a.txt, stage an unrelated file b.txt -> must also block merge.
	writeFile(t, filepath.Join(dir, "a.txt"), []byte("base\n"))
	writeFile(t, filepath.Join(dir, "b.txt"), []byte("unrelated\n"))
	if err := r.Add([]string{"b.txt"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Merge("feat"); err == nil {
		t.Fatal("expected merge to fail when unrelated staged changes exist")
	}
}

func TestAudit_WorktreeSafety(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	writeFile(t, filepath.Join(dir, "a.txt"), []byte("hello\n"))
	if err := r.Add([]string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	initHash, err := r.Commit("init", "tester")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.CreateBranch("wt1", initHash); err != nil {
		t.Fatal(err)
	}

	// WorktreeAdd into non-empty directory must fail.
	nonEmpty := t.TempDir()
	writeFile(t, filepath.Join(nonEmpty, "keep.txt"), []byte("precious\n"))
	if _, err := r.WorktreeAdd(nonEmpty, "wt1"); err == nil {
		t.Fatal("expected WorktreeAdd into non-empty directory to fail")
	}

	// Valid worktree add.
	wtDir := filepath.Join(t.TempDir(), "wt-clean")
	if _, err := r.WorktreeAdd(wtDir, "wt1"); err != nil {
		t.Fatalf("WorktreeAdd: %v", err)
	}

	// Tamper the worktree metadata gitdir pointer to point at an unrelated directory;
	// WorktreeRemove must refuse to delete the unrelated directory.
	victim := t.TempDir()
	writeFile(t, filepath.Join(victim, "precious.txt"), []byte("do not delete"))
	wtMeta := filepath.Join(r.GraftDir, "worktrees", filepath.Base(wtDir), "gitdir")
	if err := os.WriteFile(wtMeta, []byte(filepath.Join(victim, ".graft")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.WorktreeRemove(victim); err == nil {
		t.Fatal("expected WorktreeRemove to refuse removing unrelated directory without reciprocal .graft pointer")
	}
	if _, err := os.Stat(filepath.Join(victim, "precious.txt")); err != nil {
		t.Fatalf("victim file was unexpectedly removed: %v", err)
	}
}

func TestAudit_ConcurrentRepoLockSerializesSiblingGoroutines(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	var active int32
	var maxActive int32
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := r.WithRepositoryLock("concurrent-test", func() error {
				cur := atomic.AddInt32(&active, 1)
				for {
					prev := atomic.LoadInt32(&maxActive)
					if cur <= prev || atomic.CompareAndSwapInt32(&maxActive, prev, cur) {
						break
					}
				}
				// Reentrant call from same goroutine must succeed without deadlocking.
				if err := r.WithRepositoryLock("nested", func() error {
					time.Sleep(5 * time.Millisecond)
					return nil
				}); err != nil {
					return err
				}
				atomic.AddInt32(&active, -1)
				return nil
			}); err != nil {
				t.Errorf("WithRepositoryLock: %v", err)
			}
		}()
	}
	wg.Wait()
	if got := atomic.LoadInt32(&maxActive); got != 1 {
		t.Fatalf("max concurrent lock holders = %d, want 1", got)
	}
}

func TestAudit_CommitLastTrackedFileDeletion(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	writeFile(t, filepath.Join(dir, "only.txt"), []byte("v1\n"))
	if err := r.Add([]string{"only.txt"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Commit("add only file", "tester"); err != nil {
		t.Fatal(err)
	}
	if err := r.Remove([]string{"only.txt"}, false); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	commitHash, err := r.Commit("delete last file", "tester")
	if err != nil {
		t.Fatalf("Commit deleting last tracked file failed: %v", err)
	}
	c, err := r.Store.ReadCommit(commitHash)
	if err != nil {
		t.Fatal(err)
	}
	files, err := r.FlattenTree(c.TreeHash)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatalf("expected empty tree after deleting last file, got %d files", len(files))
	}
}

func TestAudit_ThreeWayMergeModeOnlyAndBinaryDeleteConflict(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	scriptHash, err := r.Store.WriteBlob(&object.Blob{Data: []byte("#!/bin/sh\necho hi\n")})
	if err != nil {
		t.Fatal(err)
	}
	binV1, err := r.Store.WriteBlob(&object.Blob{Data: []byte{0x00, 0x01, 0x02, 0x03}})
	if err != nil {
		t.Fatal(err)
	}
	binV2Bytes := []byte{0x00, 0x01, 0x02, 0xff}
	binV2, err := r.Store.WriteBlob(&object.Blob{Data: binV2Bytes})
	if err != nil {
		t.Fatal(err)
	}

	base := map[string]TreeFileEntry{
		"run.sh":   {Path: "run.sh", BlobHash: scriptHash, Mode: object.TreeModeFile},
		"data.bin": {Path: "data.bin", BlobHash: binV1, Mode: object.TreeModeFile},
	}
	ours := map[string]TreeFileEntry{
		"run.sh":   {Path: "run.sh", BlobHash: scriptHash, Mode: object.TreeModeFile},
		"data.bin": {Path: "data.bin", BlobHash: binV2, Mode: object.TreeModeFile},
	}
	theirs := map[string]TreeFileEntry{
		"run.sh": {Path: "run.sh", BlobHash: scriptHash, Mode: object.TreeModeExecutable},
	}

	res, err := r.threeWayTreeMerge(base, ours, theirs)
	if err != nil {
		t.Fatalf("threeWayTreeMerge: %v", err)
	}
	if !res.HasConflicts {
		t.Fatal("expected binary delete-vs-modify conflict")
	}
	var gotMode string
	var gotBin []byte
	for _, f := range res.Files {
		switch f.Path {
		case "run.sh":
			if f.Status != "clean" {
				t.Fatalf("run.sh status = %q, want clean", f.Status)
			}
			gotMode = f.Mode
		case "data.bin":
			if f.Status != "conflict" {
				t.Fatalf("data.bin status = %q, want conflict", f.Status)
			}
			gotBin = f.Content
		}
	}
	if gotMode != object.TreeModeExecutable {
		t.Fatalf("run.sh mode = %q, want %q", gotMode, object.TreeModeExecutable)
	}
	if !bytes.Equal(gotBin, binV2Bytes) {
		t.Fatalf("binary conflict was corrupted with text markers: got %x, want %x", gotBin, binV2Bytes)
	}
}

func TestAudit_LoadAllowedSignersSupportsMultipleKeysPerEmail(t *testing.T) {
	priv1, pub1, err := pqc.GenerateHybridKeypair()
	if err != nil {
		t.Fatal(err)
	}
	priv2, pub2, err := pqc.GenerateHybridKeypair()
	if err != nil {
		t.Fatal(err)
	}
	allowedPath := filepath.Join(t.TempDir(), "allowed_signers")
	content := "alice@example.com " + string(bytes.TrimSpace(pub1.MarshalAuthorized())) + "\n" +
		"alice@example.com " + string(bytes.TrimSpace(pub2.MarshalAuthorized())) + "\n"
	if err := os.WriteFile(allowedPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	signers, err := LoadAllowedSigners(allowedPath)
	if err != nil {
		t.Fatalf("LoadAllowedSigners: %v", err)
	}

	c1 := &object.CommitObj{TreeHash: "t1", Author: "alice", Timestamp: 1, Message: "old key"}
	sig1, err := priv1.Sign(object.CommitSigningPayload(c1))
	if err != nil {
		t.Fatal(err)
	}
	c1.Signature = sig1

	c2 := &object.CommitObj{TreeHash: "t2", Author: "alice", Timestamp: 2, Message: "new key"}
	sig2, err := priv2.Sign(object.CommitSigningPayload(c2))
	if err != nil {
		t.Fatal(err)
	}
	c2.Signature = sig2

	for i, c := range []*object.CommitObj{c1, c2} {
		vr, err := VerifyCommitAgainstAllowedSigners(c, signers)
		if err != nil {
			t.Fatalf("commit %d verify err: %v", i, err)
		}
		if !vr.Valid || vr.SignerKey != "alice@example.com" {
			t.Fatalf("commit %d expected valid alice@example.com, got %+v", i, vr)
		}
	}
}

func TestAudit_WalkReachableCommitsIncludesMergeParents(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "a.txt"), []byte("base\n"))
	if err := r.Add([]string{"a.txt"}); err != nil {
		t.Fatal(err)
	}
	baseHash, err := r.Commit("base", "tester")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.CreateBranch("side", baseHash); err != nil {
		t.Fatal(err)
	}
	if err := r.Checkout("side"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "side.txt"), []byte("side\n"))
	if err := r.Add([]string{"side.txt"}); err != nil {
		t.Fatal(err)
	}
	sideHash, err := r.Commit("side commit", "tester")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Checkout("main"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "main.txt"), []byte("main\n"))
	if err := r.Add([]string{"main.txt"}); err != nil {
		t.Fatal(err)
	}
	mainHash, err := r.Commit("main commit", "tester")
	if err != nil {
		t.Fatal(err)
	}
	report, err := r.Merge("side")
	if err != nil {
		t.Fatal(err)
	}

	hashes, err := r.WalkReachableCommits(report.MergeCommit, 0)
	if err != nil {
		t.Fatalf("WalkReachableCommits: %v", err)
	}
	seen := make(map[object.Hash]bool, len(hashes))
	for _, h := range hashes {
		seen[h] = true
	}
	for _, want := range []object.Hash{report.MergeCommit, mainHash, sideHash, baseHash} {
		if !seen[want] {
			t.Fatalf("WalkReachableCommits missed commit %s (got %v)", want, hashes)
		}
	}
}
