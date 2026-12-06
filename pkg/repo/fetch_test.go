package repo

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/remote"
	"github.com/odvcencio/graft/pkg/tqindex"
)

// initRepoWithCommit creates a temp repo, writes a file, stages it, and
// commits. Returns the repo and the commit hash.
func initRepoWithCommit(t *testing.T, name string, content []byte, msg string) (*Repo, object.Hash) {
	t.Helper()
	r := initRepoWithFile(t, name, content)
	h, err := r.Commit(msg, "test-author")
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	return r, h
}

// setupRemotePair creates a "remote" repo with a commit and a "local" repo
// configured with the remote as "origin". Returns (local, remote, commitHash).
func setupRemotePair(t *testing.T) (*Repo, *Repo, object.Hash) {
	t.Helper()

	// Create the "remote" repo with a commit.
	remoteRepo, commitHash := initRepoWithCommit(t,
		"hello.go",
		[]byte("package main\n\nfunc hello() {}\n"),
		"initial commit",
	)

	// Create the "local" repo.
	localDir := t.TempDir()
	localRepo, err := Init(localDir)
	if err != nil {
		t.Fatalf("Init local: %v", err)
	}

	// Configure the local repo to point at the remote.
	if err := localRepo.SetRemote("origin", remoteRepo.RootDir); err != nil {
		t.Fatalf("SetRemote: %v", err)
	}

	return localRepo, remoteRepo, commitHash
}

// TestFetch_UpdatesTrackingRefs verifies that Fetch creates remote-tracking
// refs under refs/remotes/<name>/ for every branch and tag in the remote.
func TestFetch_UpdatesTrackingRefs(t *testing.T) {
	local, _, commitHash := setupRemotePair(t)

	result, err := local.Fetch("origin")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	// The remote has refs/heads/main pointing at commitHash.
	trackingRef := "refs/remotes/origin/heads/main"
	got, err := local.ResolveRef(trackingRef)
	if err != nil {
		t.Fatalf("ResolveRef(%q): %v", trackingRef, err)
	}
	if got != commitHash {
		t.Errorf("tracking ref = %q, want %q", got, commitHash)
	}

	// Verify result metadata.
	if result.RemoteName != "origin" {
		t.Errorf("RemoteName = %q, want %q", result.RemoteName, "origin")
	}
	if result.ObjectCount == 0 {
		t.Error("ObjectCount should be > 0 after first fetch")
	}
	if len(result.UpdatedRefs) == 0 {
		t.Error("UpdatedRefs should not be empty after first fetch")
	}

	// Verify the specific ref update entry.
	found := false
	for _, ru := range result.UpdatedRefs {
		if ru.Name == trackingRef {
			found = true
			if ru.NewHash != commitHash {
				t.Errorf("RefUpdate.NewHash = %q, want %q", ru.NewHash, commitHash)
			}
			if ru.OldHash != "" {
				t.Errorf("RefUpdate.OldHash = %q, want empty (new ref)", ru.OldHash)
			}
		}
	}
	if !found {
		t.Errorf("no RefUpdate for %q", trackingRef)
	}
}

// TestFetch_DoesNotTouchWorkingTree verifies that Fetch does not modify the
// local working directory or HEAD.
func TestFetch_DoesNotTouchWorkingTree(t *testing.T) {
	local, _, _ := setupRemotePair(t)

	// Record working tree state before fetch.
	entriesBefore, err := os.ReadDir(local.RootDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	headBefore, _ := local.Head()

	if _, err := local.Fetch("origin"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	// HEAD should be unchanged (still unborn or whatever it was).
	headAfter, _ := local.Head()
	if headAfter != headBefore {
		t.Errorf("HEAD changed: %q -> %q", headBefore, headAfter)
	}

	// No new files should appear in the working tree (only .graft/ allowed).
	entriesAfter, err := os.ReadDir(local.RootDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	beforeSet := make(map[string]bool)
	for _, e := range entriesBefore {
		beforeSet[e.Name()] = true
	}
	for _, e := range entriesAfter {
		if !beforeSet[e.Name()] && e.Name() != ".graft" {
			t.Errorf("unexpected file in working tree after fetch: %q", e.Name())
		}
	}

	// The local branch refs/heads/main should NOT be created by fetch.
	_, err = local.ResolveRef("refs/heads/main")
	if err == nil {
		t.Error("Fetch should NOT create local branch refs/heads/main")
	}
}

// TestFetch_AlreadyUpToDate verifies that fetching an already-up-to-date repo
// is a no-op (no new refs updated, zero objects written).
func TestFetch_AlreadyUpToDate(t *testing.T) {
	local, _, _ := setupRemotePair(t)

	// First fetch.
	result1, err := local.Fetch("origin")
	if err != nil {
		t.Fatalf("first Fetch: %v", err)
	}
	if len(result1.UpdatedRefs) == 0 {
		t.Fatal("first fetch should update refs")
	}

	// Second fetch: should be a no-op.
	result2, err := local.Fetch("origin")
	if err != nil {
		t.Fatalf("second Fetch: %v", err)
	}
	if len(result2.UpdatedRefs) != 0 {
		t.Errorf("second fetch should update 0 refs, got %d", len(result2.UpdatedRefs))
	}
	// Object count may be 0 since nothing new to copy.
	if result2.ObjectCount != 0 {
		t.Errorf("second fetch ObjectCount = %d, want 0", result2.ObjectCount)
	}
}

// TestFetch_NoRemoteConfigured verifies that Fetch returns a clear error
// when the named remote is not configured.
func TestFetch_NoRemoteConfigured(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	_, err = r.Fetch("origin")
	if err == nil {
		t.Fatal("Fetch should fail when remote is not configured")
	}
	// Error should mention the remote name.
	if got := err.Error(); !contains(got, "origin") {
		t.Errorf("error should mention remote name, got: %s", got)
	}
}

// TestFetch_CopiesFullObjectGraph verifies that after fetch the local store
// contains the full object graph (commit, tree, blobs) from the remote.
func TestFetch_CopiesFullObjectGraph(t *testing.T) {
	local, remote, commitHash := setupRemotePair(t)

	if _, err := local.Fetch("origin"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	// Read the commit from local store.
	commit, err := local.Store.ReadCommit(commitHash)
	if err != nil {
		t.Fatalf("ReadCommit from local: %v", err)
	}

	// Verify tree is present.
	if !local.Store.Has(commit.TreeHash) {
		t.Errorf("local store missing tree %s", commit.TreeHash)
	}

	// Walk the tree and verify all blobs are present.
	tree, err := local.Store.ReadTree(commit.TreeHash)
	if err != nil {
		t.Fatalf("ReadTree: %v", err)
	}
	for _, entry := range tree.Entries {
		if entry.IsDir {
			if !local.Store.Has(entry.SubtreeHash) {
				t.Errorf("local store missing subtree %s", entry.SubtreeHash)
			}
		} else {
			if !local.Store.Has(entry.BlobHash) {
				t.Errorf("local store missing blob %s for %s", entry.BlobHash, entry.Name)
			}
		}
	}

	// Verify the remote commit is readable too.
	remoteCommit, err := remote.Store.ReadCommit(commitHash)
	if err != nil {
		t.Fatalf("ReadCommit from remote: %v", err)
	}
	if commit.Message != remoteCommit.Message {
		t.Errorf("commit message mismatch: local=%q, remote=%q", commit.Message, remoteCommit.Message)
	}
}

// TestFetch_MultipleCommits verifies fetch after the remote advances with
// additional commits.
func TestFetch_MultipleCommits(t *testing.T) {
	local, remoteRepo, _ := setupRemotePair(t)

	// First fetch.
	if _, err := local.Fetch("origin"); err != nil {
		t.Fatalf("first Fetch: %v", err)
	}

	// Advance the remote with a second commit.
	if err := os.WriteFile(
		filepath.Join(remoteRepo.RootDir, "hello.go"),
		[]byte("package main\n\nfunc hello() { println(\"v2\") }\n"),
		0o644,
	); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := remoteRepo.Add([]string{"hello.go"}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	newHash, err := remoteRepo.Commit("second commit", "test-author")
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}

	// Second fetch should pick up the new commit.
	result, err := local.Fetch("origin")
	if err != nil {
		t.Fatalf("second Fetch: %v", err)
	}
	if result.ObjectCount == 0 {
		t.Error("expected new objects from second fetch")
	}
	if len(result.UpdatedRefs) == 0 {
		t.Error("expected updated refs from second fetch")
	}

	// Tracking ref should now point at the new commit.
	got, err := local.ResolveRef("refs/remotes/origin/heads/main")
	if err != nil {
		t.Fatalf("ResolveRef: %v", err)
	}
	if got != newHash {
		t.Errorf("tracking ref = %q, want %q", got, newHash)
	}

	// New commit should be readable from local store.
	c, err := local.Store.ReadCommit(newHash)
	if err != nil {
		t.Fatalf("ReadCommit: %v", err)
	}
	if c.Message != "second commit" {
		t.Errorf("commit message = %q, want %q", c.Message, "second commit")
	}
}

// TestFetch_DefaultRemoteName verifies that passing "" defaults to "origin".
func TestFetch_DefaultRemoteName(t *testing.T) {
	local, _, _ := setupRemotePair(t)

	result, err := local.Fetch("")
	if err != nil {
		t.Fatalf("Fetch with empty name: %v", err)
	}
	if result.RemoteName != "origin" {
		t.Errorf("RemoteName = %q, want %q", result.RemoteName, "origin")
	}
}

// TestFetch_RemoteTags verifies that remote tags are fetched under
// refs/remotes/<name>/tags/<tag>.
func TestFetch_RemoteTags(t *testing.T) {
	local, remoteRepo, commitHash := setupRemotePair(t)

	// Create a tag in the remote repo.
	if err := remoteRepo.UpdateRef("refs/tags/v1.0", commitHash); err != nil {
		t.Fatalf("create remote tag: %v", err)
	}

	result, err := local.Fetch("origin")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	// Verify the tag tracking ref exists.
	trackingRef := "refs/remotes/origin/tags/v1.0"
	got, err := local.ResolveRef(trackingRef)
	if err != nil {
		t.Fatalf("ResolveRef(%q): %v", trackingRef, err)
	}
	if got != commitHash {
		t.Errorf("tag tracking ref = %q, want %q", got, commitHash)
	}

	// Verify it appears in the result.
	found := false
	for _, ru := range result.UpdatedRefs {
		if ru.Name == trackingRef {
			found = true
		}
	}
	if !found {
		t.Errorf("tag tracking ref %q not in UpdatedRefs", trackingRef)
	}
}

// TestFetch_LocalRegistersChunkBackedBlobsFormatV2 verifies that fetching from
// a Format v2 local repository registers (BlobHash -> EntityListHash) in
// chunk_blobs.idx and preserves deduplicated chunk-backed blobs without writing
// redundant loose raw TypeBlob files.
func TestFetch_LocalRegistersChunkBackedBlobsFormatV2(t *testing.T) {
	goSrc := []byte("package demo\n\nimport \"fmt\"\n\nfunc Hello(name string) string {\n\treturn fmt.Sprintf(\"hello %s\", name)\n}\n")
	remoteRepo, commitHash := initRepoWithCommit(t, "hello.go", goSrc, "v2 initial commit")

	remoteCommit, err := remoteRepo.Store.ReadCommit(commitHash)
	if err != nil {
		t.Fatalf("ReadCommit remote: %v", err)
	}
	remoteEntries, err := remoteRepo.FlattenTree(remoteCommit.TreeHash)
	if err != nil {
		t.Fatalf("FlattenTree remote: %v", err)
	}
	var goEntry TreeFileEntry
	for _, e := range remoteEntries {
		if e.Path == "hello.go" {
			goEntry = e
			break
		}
	}
	if goEntry.BlobHash == "" || goEntry.EntityListHash == "" {
		t.Fatalf("expected v2 remote tree entry with BlobHash & EntityListHash, got %+v", goEntry)
	}
	if !remoteRepo.Store.HasChunkBackedBlob(goEntry.BlobHash) {
		t.Fatalf("expected remote repo to store hello.go as chunk-backed blob")
	}

	localDir := t.TempDir()
	localRepo, err := Init(localDir)
	if err != nil {
		t.Fatalf("Init local: %v", err)
	}
	if err := localRepo.SetRemote("origin", remoteRepo.RootDir); err != nil {
		t.Fatalf("SetRemote: %v", err)
	}

	if _, err := localRepo.Fetch("origin"); err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	// Re-open local repo from disk to ensure chunk_blobs.idx was flushed cleanly.
	reopened, err := Open(localDir)
	if err != nil {
		t.Fatalf("Open local: %v", err)
	}
	gotELHash, ok := reopened.Store.LookupChunkBackedBlob(goEntry.BlobHash)
	if !ok {
		t.Fatalf("expected fetched v2 blob %s to be registered in chunk_blobs.idx", goEntry.BlobHash)
	}
	if gotELHash != goEntry.EntityListHash {
		t.Fatalf("LookupChunkBackedBlob = %s, want %s", gotELHash, goEntry.EntityListHash)
	}
	if !reopened.Store.HasChunkBackedBlob(goEntry.BlobHash) {
		t.Fatalf("expected HasChunkBackedBlob(%s) == true after local fetch", goEntry.BlobHash)
	}

	// No redundant loose raw TypeBlob should have been written on disk.
	looseBlobPath := filepath.Join(reopened.GraftDir, "objects", string(goEntry.BlobHash[:2]), string(goEntry.BlobHash[2:]))
	if _, statErr := os.Stat(looseBlobPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected deduplicated fetch without loose TypeBlob at %s, got statErr=%v", looseBlobPath, statErr)
	}

	blob, err := reopened.Store.ReadBlob(goEntry.BlobHash)
	if err != nil {
		t.Fatalf("ReadBlob after fetch: %v", err)
	}
	if string(blob.Data) != string(goSrc) {
		t.Fatalf("ReadBlob data = %q, want %q", blob.Data, goSrc)
	}

	integrity := reopened.VerifyIntegrity()
	if !integrity.OK {
		t.Fatalf("VerifyIntegrity failed after local v2 fetch: %+v", integrity.Diagnostics)
	}
}

func TestFetch_LocalSidecarSemanticSearch(t *testing.T) {
	verifyFetchSidecarSemanticSearch(t, false)
}

func TestFetch_HTTPSidecarSemanticSearch(t *testing.T) {
	verifyFetchSidecarSemanticSearch(t, true)
}

func verifyFetchSidecarSemanticSearch(t *testing.T, overHTTP bool) {
	t.Helper()
	src, commitHash := initRepoWithCommit(t, "oauth.go", []byte(`package app

func VerifyOAuthSignature(token string, key []byte) error {
	return validateJWTOAuthClaims(token, key)
}
`), "add OAuth signature verification")
	summary, err := src.GC()
	if err != nil || summary.PackFile == "" {
		t.Fatalf("GC did not create a pack: %v, %v", summary, err)
	}
	name := strings.TrimSuffix(summary.PackFile, ".pack") + ".gtqv"
	packed, err := os.ReadFile(filepath.Join(src.VectorPackDir(), name))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(src.VectorsIndexPath()); err != nil {
		t.Fatal(err)
	}

	dst, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	remoteURL := src.RootDir
	if overHTTP {
		remoteURL = mockSidecarFetch(t, src, commitHash, true, remote.PackSidecar{Name: name, Data: packed})
	}
	if err := dst.SetRemote("origin", remoteURL); err != nil {
		t.Fatal(err)
	}
	result, err := dst.Fetch("origin")
	if err != nil || result.ObjectCount == 0 {
		t.Fatalf("initial fetch = %v, error %v", result, err)
	}
	if h, err := dst.ResolveRef("refs/remotes/origin/heads/main"); err != nil || h != commitHash {
		t.Fatalf("tracking ref = %q, error %v, want %q", h, err, commitHash)
	}
	dstSidecar := filepath.Join(dst.VectorPackDir(), name)
	if got, err := os.ReadFile(dstSidecar); err != nil || !bytes.Equal(got, packed) {
		t.Fatalf("fetched sidecar bytes differ from source, error %v", err)
	}
	idx, err := dst.OpenVectorIndex()
	if err != nil {
		t.Fatal(err)
	}
	if idx.PrimaryLen() != 0 || idx.SidecarLen() != 1 {
		t.Fatalf("primary vectors = %d, sidecar vectors = %d, want 0 and 1", idx.PrimaryLen(), idx.SidecarLen())
	}
	// Index.Search embeds the query and searches existing records without backfilling chunks.
	hits, err := idx.Search(t.Context(), "verify oauth jwt signature claims", tqindex.NewStructuralEmbedder(), tqindex.SearchOptions{TopK: 1})
	if err != nil || len(hits) != 1 || hits[0].Path != "oauth.go" || !dst.Store.Has(hits[0].ChunkHash) {
		t.Fatalf("semantic search = %+v, error %v, want fetched oauth.go chunk", hits, err)
	}
	if _, err := os.Stat(dst.VectorsIndexPath()); !os.IsNotExist(err) {
		t.Fatalf("fetch or search wrote a primary index: %v", err)
	}

	if err := os.Remove(dstSidecar); err != nil {
		t.Fatal(err)
	}
	result, err = dst.Fetch("origin")
	if err != nil || result.ObjectCount != 0 || len(result.UpdatedRefs) != 0 {
		t.Fatalf("up-to-date fetch = %v, error %v", result, err)
	}
	if got, err := os.ReadFile(dstSidecar); err != nil || !bytes.Equal(got, packed) {
		t.Fatalf("up-to-date fetch did not restore the missing sidecar, error %v", err)
	}
}

const testRepoHTTPBase = "/graft/alice/repo"

type repoHTTPTestTransport struct{ http.Handler }

func (tr repoHTTPTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	w := httptest.NewRecorder()
	tr.ServeHTTP(w, req)
	return w.Result(), nil
}

func mockRepoHTTP(t *testing.T, handler http.Handler) string {
	t.Helper()
	// These tests exercise the normal client constructor with an in-process HTTP handler.
	previous := http.DefaultTransport
	http.DefaultTransport = repoHTTPTestTransport{handler}
	t.Cleanup(func() { http.DefaultTransport = previous })
	return "https://orchard.example" + testRepoHTTPBase
}

func mockSidecarFetch(t *testing.T, src *Repo, head object.Hash, supported bool, sidecar remote.PackSidecar) string {
	t.Helper()
	objects, err := remote.CollectObjectsForPush(src.Store, []object.Hash{head}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pack, err := remote.EncodePackTransportToBytes(objects)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+testRepoHTTPBase+"/refs", func(w http.ResponseWriter, _ *http.Request) {
		if supported {
			w.Header().Set("Graft-Capabilities", "pack,"+remote.CapGTQVSidecars)
		} else {
			w.Header().Set("Graft-Capabilities", "pack")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]map[string]object.Hash{"refs": {"heads/main": head}})
	})
	mux.HandleFunc("POST "+testRepoHTTPBase+"/objects/batch", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-graft-pack")
		_, _ = w.Write(pack)
	})
	if supported {
		mux.HandleFunc("GET "+testRepoHTTPBase+"/sidecars", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]remote.SidecarInfo{{Name: sidecar.Name, Size: int64(len(sidecar.Data))}})
		})
		mux.HandleFunc("GET "+testRepoHTTPBase+"/sidecars/"+sidecar.Name, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(sidecar.Data)
		})
	}
	return mockRepoHTTP(t, mux)
}

func TestFetch_HTTPSidecarCapabilityAndCorruption(t *testing.T) {
	for _, supported := range []bool{false, true} {
		name := "legacy server"
		if supported {
			name = "corrupt sidecar"
		}
		t.Run(name, func(t *testing.T) {
			dst, src, head := setupRemotePair(t)
			bad := remote.PackSidecar{Name: "pack-corrupt.gtqv", Data: []byte("invalid GTQV")}
			if err := dst.SetRemote("origin", mockSidecarFetch(t, src, head, supported, bad)); err != nil {
				t.Fatal(err)
			}
			_, fetchErr := dst.FetchContext(t.Context(), "origin")
			tracking, refErr := dst.ResolveRef("refs/remotes/origin/heads/main")
			if supported {
				if fetchErr == nil || !strings.Contains(fetchErr.Error(), bad.Name) || refErr == nil {
					t.Fatalf("fetch error = %v, tracking ref = %q (%v), want rejection before updating refs", fetchErr, tracking, refErr)
				}
			} else if fetchErr != nil || refErr != nil || tracking != head {
				t.Fatalf("legacy fetch error = %v, tracking ref = %q (%v), want %q", fetchErr, tracking, refErr, head)
			}
			if _, err := os.Stat(filepath.Join(dst.VectorPackDir(), bad.Name)); !os.IsNotExist(err) {
				t.Fatalf("unexpected sidecar on disk: %v", err)
			}
		})
	}
}

func TestPush_HTTPTransfersSidecarsAfterRefs(t *testing.T) {
	src, commit := initRepoWithCommit(t, "hello.go", []byte("package main\nfunc hello() {}\n"), "initial commit")
	objects, err := remote.CollectObjectsForPush(src.Store, []object.Hash{commit}, nil)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := src.GC()
	if err != nil || summary.PackFile == "" {
		t.Fatalf("GC did not create a pack: %v, %v", summary, err)
	}
	name := strings.TrimSuffix(summary.PackFile, ".pack") + ".gtqv"
	data, err := os.ReadFile(filepath.Join(src.VectorPackDir(), name))
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	var stored []remote.SidecarInfo
	failUpload := true
	server := mockRepoHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		key := req.Method + " " + strings.TrimPrefix(req.URL.Path, testRepoHTTPBase)
		calls = append(calls, key)
		w.Header().Set("Graft-Capabilities", remote.CapGTQVSidecars)
		w.Header().Set("Content-Type", "application/json")
		switch key {
		case "GET /refs", "POST /objects":
			_, _ = io.WriteString(w, "{}")
		case "POST /refs":
			_ = json.NewEncoder(w).Encode(map[string]map[string]object.Hash{"updated": {"heads/main": commit}})
		case "GET /sidecars":
			_ = json.NewEncoder(w).Encode(append([]remote.SidecarInfo{}, stored...))
		case "PUT /sidecars/" + name:
			if failUpload {
				failUpload = false
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"code":"sidecar_write_failed","error":"could not store GTQV sidecar"}`)
				return
			}
			got, err := io.ReadAll(req.Body)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("uploaded sidecar differs: %v", err)
			}
			stored = append(stored, remote.SidecarInfo{Name: name, Size: int64(len(got))})
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected request %q", key)
		}
	}))
	client, err := remote.NewClient(server)
	if err != nil {
		t.Fatal(err)
	}
	empty := object.Hash("")
	updates := []remote.RefUpdate{{Name: "heads/main", Old: &empty, New: &commit}}
	if got, err := src.PushHTTP(t.Context(), client, objects, updates); err == nil || !strings.Contains(err.Error(), "sidecar_write_failed") || got["heads/main"] != commit {
		t.Fatalf("PushHTTP = %v, %v, want published ref and failed sidecar upload", got, err)
	}
	if _, err := src.PushHTTP(t.Context(), client, nil, nil); err != nil {
		t.Fatalf("retry push: %v", err)
	}
	if _, err := src.PushHTTP(t.Context(), client, nil, nil); err != nil {
		t.Fatalf("up-to-date push: %v", err)
	}
	want := []string{"GET /refs", "POST /objects", "POST /refs", "GET /sidecars", "PUT /sidecars/" + name,
		"GET /sidecars", "PUT /sidecars/" + name, "GET /sidecars"}
	if !slices.Equal(calls, want) {
		t.Fatalf("requests = %v, want %v", calls, want)
	}
}

func TestFetch_LocalRejectsCorruptSidecarBeforeUpdatingRefs(t *testing.T) {
	dst, src, _ := setupRemotePair(t)
	if err := os.MkdirAll(src.VectorPackDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	name := "pack-corrupt.gtqv"
	if err := os.WriteFile(filepath.Join(src.VectorPackDir(), name), []byte("invalid GTQV"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := dst.Fetch("origin"); err == nil || !strings.Contains(err.Error(), name) {
		t.Fatalf("fetch error = %v, want rejection of %s", err, name)
	}
	if _, err := dst.ResolveRef("refs/remotes/origin/heads/main"); err == nil {
		t.Fatal("failed fetch advanced a tracking ref")
	}
	if _, err := os.Stat(filepath.Join(dst.VectorPackDir(), name)); !os.IsNotExist(err) {
		t.Fatalf("failed fetch installed a corrupt sidecar: %v", err)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && containsImpl(s, sub)
}

func containsImpl(s, sub string) bool {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
