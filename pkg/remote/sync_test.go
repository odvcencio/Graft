package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"

	"github.com/odvcencio/graft/pkg/object"
)

func TestFetchIntoStoreBatchThenGetFallback(t *testing.T) {
	remoteRoot := t.TempDir()
	remoteStore := object.NewStore(remoteRoot)

	blobHash, err := remoteStore.WriteBlob(&object.Blob{Data: []byte("hello\n")})
	if err != nil {
		t.Fatal(err)
	}
	treeHash, err := remoteStore.WriteTree(&object.TreeObj{Entries: []object.TreeEntry{{Name: "README.md", BlobHash: blobHash}}})
	if err != nil {
		t.Fatal(err)
	}
	commitHash, err := remoteStore.WriteCommit(&object.CommitObj{
		TreeHash:  treeHash,
		Author:    "Alice <alice@example.com>",
		Timestamp: 1700000000,
		Message:   "init",
	})
	if err != nil {
		t.Fatal(err)
	}

	commitType, commitData, err := remoteStore.Read(commitHash)
	if err != nil {
		t.Fatal(err)
	}
	treeType, treeData, err := remoteStore.Read(treeHash)
	if err != nil {
		t.Fatal(err)
	}
	blobType, blobData, err := remoteStore.Read(blobHash)
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/graft/alice/repo/objects/batch":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"objects": []map[string]any{
					{"hash": string(commitHash), "type": string(commitType), "data": commitData},
					{"hash": string(treeHash), "type": string(treeType), "data": treeData},
				},
				"truncated": true,
			})
			return
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/graft/alice/repo/objects/"):
			h := object.Hash(path.Base(r.URL.Path))
			if h != blobHash {
				http.Error(w, "object not found", http.StatusNotFound)
				return
			}
			w.Header().Set("X-Object-Type", string(blobType))
			_, _ = w.Write(blobData)
			return
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer ts.Close()

	client, err := NewClient(ts.URL + "/graft/alice/repo")
	if err != nil {
		t.Fatal(err)
	}
	localStore := object.NewStore(t.TempDir())

	written, err := FetchIntoStore(context.Background(), client, localStore, []object.Hash{commitHash}, nil)
	if err != nil {
		t.Fatalf("FetchIntoStore: %v", err)
	}
	if written != 3 {
		t.Fatalf("written = %d, want 3", written)
	}

	for _, h := range []object.Hash{commitHash, treeHash, blobHash} {
		if !localStore.Has(h) {
			t.Fatalf("missing expected object %s", h)
		}
	}
}

func TestFetchIntoStoreUsesMultipleBatchRounds(t *testing.T) {
	remoteRoot := t.TempDir()
	remoteStore := object.NewStore(remoteRoot)

	blobHash, err := remoteStore.WriteBlob(&object.Blob{Data: []byte("hello\n")})
	if err != nil {
		t.Fatal(err)
	}
	treeHash, err := remoteStore.WriteTree(&object.TreeObj{Entries: []object.TreeEntry{{Name: "README.md", BlobHash: blobHash}}})
	if err != nil {
		t.Fatal(err)
	}
	commitHash, err := remoteStore.WriteCommit(&object.CommitObj{
		TreeHash:  treeHash,
		Author:    "Alice <alice@example.com>",
		Timestamp: 1700000000,
		Message:   "init",
	})
	if err != nil {
		t.Fatal(err)
	}

	commitType, commitData, err := remoteStore.Read(commitHash)
	if err != nil {
		t.Fatal(err)
	}
	treeType, treeData, err := remoteStore.Read(treeHash)
	if err != nil {
		t.Fatal(err)
	}
	blobType, blobData, err := remoteStore.Read(blobHash)
	if err != nil {
		t.Fatal(err)
	}

	batchCalls := 0
	getCalls := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/graft/alice/repo/objects/batch":
			batchCalls++
			body, readErr := io.ReadAll(r.Body)
			if readErr != nil {
				http.Error(w, "invalid body", http.StatusBadRequest)
				return
			}
			var req struct {
				Haves []string `json:"haves"`
			}
			_ = json.Unmarshal(body, &req)
			haveSet := make(map[string]struct{}, len(req.Haves))
			for _, h := range req.Haves {
				haveSet[strings.TrimSpace(h)] = struct{}{}
			}

			type obj struct {
				Hash string `json:"hash"`
				Type string `json:"type"`
				Data []byte `json:"data"`
			}
			resp := struct {
				Objects   []obj `json:"objects"`
				Truncated bool  `json:"truncated"`
			}{}

			_, hasCommit := haveSet[string(commitHash)]
			_, hasTree := haveSet[string(treeHash)]
			_, hasBlob := haveSet[string(blobHash)]

			switch {
			case !hasCommit:
				resp.Objects = append(resp.Objects, obj{Hash: string(commitHash), Type: string(commitType), Data: commitData})
				resp.Truncated = true
			case !hasTree:
				resp.Objects = append(resp.Objects, obj{Hash: string(treeHash), Type: string(treeType), Data: treeData})
				resp.Truncated = true
			case !hasBlob:
				resp.Objects = append(resp.Objects, obj{Hash: string(blobHash), Type: string(blobType), Data: blobData})
				resp.Truncated = false
			default:
				resp.Truncated = false
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
			return
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/graft/alice/repo/objects/"):
			getCalls++
			http.Error(w, "unexpected get", http.StatusInternalServerError)
			return
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer ts.Close()

	client, err := NewClient(ts.URL + "/graft/alice/repo")
	if err != nil {
		t.Fatal(err)
	}
	localStore := object.NewStore(t.TempDir())

	written, err := FetchIntoStore(context.Background(), client, localStore, []object.Hash{commitHash}, nil)
	if err != nil {
		t.Fatalf("FetchIntoStore: %v", err)
	}
	if written != 3 {
		t.Fatalf("written = %d, want 3", written)
	}
	if batchCalls < 3 {
		t.Fatalf("expected at least 3 batch rounds, got %d", batchCalls)
	}
	if getCalls != 0 {
		t.Fatalf("expected 0 GET fallback calls, got %d", getCalls)
	}
	for _, h := range []object.Hash{commitHash, treeHash, blobHash} {
		if !localStore.Has(h) {
			t.Fatalf("missing expected object %s", h)
		}
	}
}

func TestFetchIntoStoreHonorsCachedServerMaxBatch(t *testing.T) {
	localStore := object.NewStore(t.TempDir())
	blobHash, err := localStore.WriteBlob(&object.Blob{Data: []byte("already local\n")})
	if err != nil {
		t.Fatal(err)
	}

	var gotMaxObjects int
	var batchCalls int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/graft/alice/repo/objects/batch":
			batchCalls++
			var req struct {
				MaxObjects int `json:"max_objects"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "invalid body", http.StatusBadRequest)
				return
			}
			gotMaxObjects = req.MaxObjects
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"objects":   []any{},
				"truncated": false,
			})
			return
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/graft/alice/repo/objects/"):
			http.Error(w, "unexpected get", http.StatusInternalServerError)
			return
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer ts.Close()

	client, err := NewClient(ts.URL + "/graft/alice/repo")
	if err != nil {
		t.Fatal(err)
	}
	client.serverLimits = &ServerLimits{MaxBatch: 2}

	written, err := FetchIntoStoreWithConfig(
		context.Background(),
		client,
		localStore,
		[]object.Hash{blobHash},
		nil,
		FetchConfig{MaxBatchObjects: 100},
	)
	if err != nil {
		t.Fatalf("FetchIntoStoreWithConfig: %v", err)
	}
	if written != 0 {
		t.Fatalf("written = %d, want 0", written)
	}
	if gotMaxObjects != 2 {
		t.Fatalf("max_objects = %d, want 2", gotMaxObjects)
	}
	if batchCalls != 1 {
		t.Fatalf("batchCalls = %d, want 1", batchCalls)
	}
}

func TestFetchIntoStoreRoundLimitExceeded(t *testing.T) {
	remoteRoot := t.TempDir()
	remoteStore := object.NewStore(remoteRoot)

	blobHash, err := remoteStore.WriteBlob(&object.Blob{Data: []byte("hello\n")})
	if err != nil {
		t.Fatal(err)
	}
	blobType, blobData, err := remoteStore.Read(blobHash)
	if err != nil {
		t.Fatal(err)
	}

	batchCalls := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/graft/alice/repo/objects/batch":
			batchCalls++
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"objects": []map[string]any{
					{"hash": string(blobHash), "type": string(blobType), "data": blobData},
				},
				"truncated": true,
			})
			return
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/graft/alice/repo/objects/"):
			http.Error(w, "unexpected get", http.StatusInternalServerError)
			return
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer ts.Close()

	client, err := NewClient(ts.URL + "/graft/alice/repo")
	if err != nil {
		t.Fatal(err)
	}
	localStore := object.NewStore(t.TempDir())

	_, err = FetchIntoStoreWithConfig(
		context.Background(),
		client,
		localStore,
		[]object.Hash{blobHash},
		nil,
		FetchConfig{MaxBatchNegotiationRounds: 1},
	)
	if err == nil {
		t.Fatalf("expected round limit exceeded error")
	}
	if !errors.Is(err, ErrBatchNegotiationRoundLimitExceeded) {
		t.Fatalf("expected ErrBatchNegotiationRoundLimitExceeded, got %v", err)
	}
	if !strings.Contains(err.Error(), "limit=1") {
		t.Fatalf("expected limit details in error, got %v", err)
	}
	if batchCalls != 1 {
		t.Fatalf("expected one batch call before stopping, got %d", batchCalls)
	}
}

func TestResolveFetchConfigNegotiationRoundsBounds(t *testing.T) {
	cfg, err := resolveFetchConfig(FetchConfig{})
	if err != nil {
		t.Fatalf("resolveFetchConfig(default): %v", err)
	}
	if cfg.MaxBatchNegotiationRounds != DefaultMaxBatchNegotiationRounds {
		t.Fatalf("default max rounds = %d, want %d", cfg.MaxBatchNegotiationRounds, DefaultMaxBatchNegotiationRounds)
	}

	_, err = resolveFetchConfig(FetchConfig{
		MaxBatchNegotiationRounds: maxAllowedBatchNegotiationRounds + 1,
	})
	if err == nil {
		t.Fatal("expected out-of-bounds rounds error, got nil")
	}
	want := fmt.Sprintf("between 1 and %d", maxAllowedBatchNegotiationRounds)
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("out-of-bounds rounds error = %q, want to contain %q", err, want)
	}
}

func TestFetchIntoStoreRejectsHashMismatch(t *testing.T) {
	obj := &object.Blob{Data: []byte("data")}
	blobData := object.MarshalBlob(obj)
	blobHash := object.HashObject(object.TypeBlob, blobData)
	badHash := object.Hash(strings.Repeat("a", 64))
	if badHash == blobHash {
		t.Fatalf("test setup produced equal hashes")
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/graft/alice/repo/objects/batch" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"objects": []map[string]any{
					{"hash": string(badHash), "type": string(object.TypeBlob), "data": blobData},
				},
				"truncated": false,
			})
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer ts.Close()

	client, err := NewClient(ts.URL + "/graft/alice/repo")
	if err != nil {
		t.Fatal(err)
	}

	localStore := object.NewStore(t.TempDir())
	_, err = FetchIntoStore(context.Background(), client, localStore, []object.Hash{blobHash}, nil)
	if err == nil {
		t.Fatalf("expected hash mismatch error")
	}
	if !strings.Contains(err.Error(), "hash mismatch") {
		t.Fatalf("expected hash mismatch error, got %v", err)
	}
}

func TestCollectObjectsForPushStopsAtReachableRoots(t *testing.T) {
	store := object.NewStore(t.TempDir())

	blobA, err := store.WriteBlob(&object.Blob{Data: []byte("v1\n")})
	if err != nil {
		t.Fatal(err)
	}
	treeA, err := store.WriteTree(&object.TreeObj{Entries: []object.TreeEntry{{Name: "main.txt", BlobHash: blobA}}})
	if err != nil {
		t.Fatal(err)
	}
	commitA, err := store.WriteCommit(&object.CommitObj{
		TreeHash:  treeA,
		Author:    "Alice",
		Timestamp: 1700000000,
		Message:   "A",
	})
	if err != nil {
		t.Fatal(err)
	}

	blobB, err := store.WriteBlob(&object.Blob{Data: []byte("v2\n")})
	if err != nil {
		t.Fatal(err)
	}
	treeB, err := store.WriteTree(&object.TreeObj{Entries: []object.TreeEntry{{Name: "main.txt", BlobHash: blobB}}})
	if err != nil {
		t.Fatal(err)
	}
	commitB, err := store.WriteCommit(&object.CommitObj{
		TreeHash:  treeB,
		Parents:   []object.Hash{commitA},
		Author:    "Alice",
		Timestamp: 1700000001,
		Message:   "B",
	})
	if err != nil {
		t.Fatal(err)
	}

	objs, err := CollectObjectsForPush(store, []object.Hash{commitB}, []object.Hash{commitA})
	if err != nil {
		t.Fatalf("CollectObjectsForPush: %v", err)
	}

	got := make(map[object.Hash]struct{}, len(objs))
	for _, o := range objs {
		got[o.Hash] = struct{}{}
	}
	for _, h := range []object.Hash{commitB, treeB, blobB} {
		if _, ok := got[h]; !ok {
			t.Fatalf("missing expected object %s", h)
		}
	}
	for _, h := range []object.Hash{commitA, treeA, blobA} {
		if _, ok := got[h]; ok {
			t.Fatalf("unexpected object from stop root history: %s", h)
		}
	}
}

func TestCollectObjectsForPushTraversesTagTargets(t *testing.T) {
	store := object.NewStore(t.TempDir())

	blobHash, err := store.WriteBlob(&object.Blob{Data: []byte("hello\n")})
	if err != nil {
		t.Fatal(err)
	}
	treeHash, err := store.WriteTree(&object.TreeObj{
		Entries: []object.TreeEntry{{Name: "README.md", BlobHash: blobHash}},
	})
	if err != nil {
		t.Fatal(err)
	}
	commitHash, err := store.WriteCommit(&object.CommitObj{
		TreeHash:  treeHash,
		Author:    "Alice",
		Timestamp: 1700000000,
		Message:   "init",
	})
	if err != nil {
		t.Fatal(err)
	}
	tagHash, err := store.WriteTag(&object.TagObj{
		TargetHash: commitHash,
		Data: []byte("object " + string(commitHash) + "\n" +
			"type commit\n" +
			"tag v1.0.0\n\nrelease\n"),
	})
	if err != nil {
		t.Fatal(err)
	}

	objs, err := CollectObjectsForPush(store, []object.Hash{tagHash}, nil)
	if err != nil {
		t.Fatalf("CollectObjectsForPush: %v", err)
	}
	got := make(map[object.Hash]struct{}, len(objs))
	for _, obj := range objs {
		got[obj.Hash] = struct{}{}
	}
	for _, want := range []object.Hash{tagHash, commitHash, treeHash, blobHash} {
		if _, ok := got[want]; !ok {
			t.Fatalf("expected object %s in traversal", want)
		}
	}
}

func TestReachableSetIgnoresMissingRoots(t *testing.T) {
	store := object.NewStore(t.TempDir())
	blobHash, err := store.WriteBlob(&object.Blob{Data: []byte("hello")})
	if err != nil {
		t.Fatal(err)
	}
	set, err := ReachableSet(store, []object.Hash{blobHash, object.Hash(strings.Repeat("f", 64))})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := set[blobHash]; !ok {
		t.Fatalf("expected reachable set to include %s", blobHash)
	}
	if len(set) != 1 {
		t.Fatalf("reachable set len = %d, want 1", len(set))
	}
}

func TestUniqueHashes(t *testing.T) {
	in := []object.Hash{"", "a", "b", "a", "  c  ", "b"}
	got := uniqueHashes(in)
	want := []object.Hash{"a", "b", "c"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("uniqueHashes = %v, want %v", got, want)
	}
}

func TestFetchIntoStoreWithPackTransport(t *testing.T) {
	remoteRoot := t.TempDir()
	remoteStore := object.NewStore(remoteRoot)

	blobHash, err := remoteStore.WriteBlob(&object.Blob{Data: []byte("pack-hello\n")})
	if err != nil {
		t.Fatal(err)
	}
	treeHash, err := remoteStore.WriteTree(&object.TreeObj{Entries: []object.TreeEntry{{Name: "README.md", BlobHash: blobHash}}})
	if err != nil {
		t.Fatal(err)
	}
	commitHash, err := remoteStore.WriteCommit(&object.CommitObj{
		TreeHash:  treeHash,
		Author:    "Alice <alice@example.com>",
		Timestamp: 1700000000,
		Message:   "init pack",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Read the objects to build ObjectRecords for pack encoding.
	commitType, commitData, err := remoteStore.Read(commitHash)
	if err != nil {
		t.Fatal(err)
	}
	treeType, treeData, err := remoteStore.Read(treeHash)
	if err != nil {
		t.Fatal(err)
	}
	blobType, blobData, err := remoteStore.Read(blobHash)
	if err != nil {
		t.Fatal(err)
	}

	records := []ObjectRecord{
		{Hash: commitHash, Type: commitType, Data: commitData},
		{Hash: treeHash, Type: treeType, Data: treeData},
		{Hash: blobHash, Type: blobType, Data: blobData},
	}
	packBytes, err := EncodePackTransportToBytes(records)
	if err != nil {
		t.Fatalf("EncodePackTransportToBytes: %v", err)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/graft/alice/repo/objects/batch":
			accept := r.Header.Get("Accept")
			if !strings.Contains(accept, "application/x-graft-pack") {
				t.Errorf("expected Accept header with application/x-graft-pack, got %q", accept)
			}
			w.Header().Set("Content-Type", "application/x-graft-pack")
			_, _ = w.Write(packBytes)
			return
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/graft/alice/repo/objects/"):
			// Should not need individual object fetches; all objects are in the pack.
			http.Error(w, "unexpected get", http.StatusInternalServerError)
			return
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer ts.Close()

	client, err := NewClient(ts.URL + "/graft/alice/repo")
	if err != nil {
		t.Fatal(err)
	}
	localStore := object.NewStore(t.TempDir())

	written, err := FetchIntoStore(context.Background(), client, localStore, []object.Hash{commitHash}, nil)
	if err != nil {
		t.Fatalf("FetchIntoStore: %v", err)
	}
	if written != 3 {
		t.Fatalf("written = %d, want 3", written)
	}
	for _, h := range []object.Hash{commitHash, treeHash, blobHash} {
		if !localStore.Has(h) {
			t.Fatalf("missing expected object %s", h)
		}
	}
}

func TestWriteVerifiedObjectRegistersChunkBackedBlob(t *testing.T) {
	root := t.TempDir()
	store := object.NewStore(root)

	part1 := []byte("package demo\n\n")
	part2 := []byte("func Add(a, b int) int { return a + b }\n")
	full := append(append([]byte(nil), part1...), part2...)

	e1Data := object.MarshalEntity(&object.EntityObj{Kind: "interstitial", Body: part1})
	e1Hash := object.HashObject(object.TypeEntity, e1Data)
	e2Data := object.MarshalEntity(&object.EntityObj{Kind: "declaration", Name: "Add", Body: part2})
	e2Hash := object.HashObject(object.TypeEntity, e2Data)

	blobHash := object.HashObject(object.TypeBlob, full)
	elData := object.MarshalEntityList(&object.EntityListObj{
		Language:   "go",
		Path:       "add.go",
		BlobHash:   blobHash,
		EntityRefs: []object.Hash{e1Hash, e2Hash},
	})
	elHash := object.HashObject(object.TypeEntityList, elData)

	if _, err := writeVerifiedObject(store, ObjectRecord{Hash: e1Hash, Type: object.TypeEntity, Data: e1Data}); err != nil {
		t.Fatalf("write e1: %v", err)
	}
	if _, err := writeVerifiedObject(store, ObjectRecord{Hash: e2Hash, Type: object.TypeEntity, Data: e2Data}); err != nil {
		t.Fatalf("write e2: %v", err)
	}
	if _, err := writeVerifiedObject(store, ObjectRecord{Hash: elHash, Type: object.TypeEntityList, Data: elData}); err != nil {
		t.Fatalf("write el: %v", err)
	}

	reopened := object.NewStore(root)
	if !reopened.HasChunkBackedBlob(blobHash) {
		t.Fatalf("expected writeVerifiedObject to register chunk-backed blob %s", blobHash)
	}
	got, err := reopened.ReadBlob(blobHash)
	if err != nil {
		t.Fatalf("ReadBlob: %v", err)
	}
	if string(got.Data) != string(full) {
		t.Fatalf("ReadBlob = %q, want %q", got.Data, full)
	}
}

func TestFetchIntoStoreRegistersChunkBackedBlobsV2(t *testing.T) {
	part1 := []byte("package demo\n\n")
	part2 := []byte("func Mul(a, b int) int { return a * b }\n")
	full := append(append([]byte(nil), part1...), part2...)

	e1Data := object.MarshalEntity(&object.EntityObj{Kind: "interstitial", Body: part1})
	e1Hash := object.HashObject(object.TypeEntity, e1Data)
	e2Data := object.MarshalEntity(&object.EntityObj{Kind: "declaration", Name: "Mul", Body: part2})
	e2Hash := object.HashObject(object.TypeEntity, e2Data)

	blobHash := object.HashObject(object.TypeBlob, full)
	elData := object.MarshalEntityList(&object.EntityListObj{
		Language:   "go",
		Path:       "mul.go",
		BlobHash:   blobHash,
		EntityRefs: []object.Hash{e1Hash, e2Hash},
	})
	elHash := object.HashObject(object.TypeEntityList, elData)

	treeData := object.MarshalTree(&object.TreeObj{
		Entries: []object.TreeEntry{{
			Name:           "mul.go",
			Mode:           object.TreeModeFile,
			BlobHash:       blobHash,
			EntityListHash: elHash,
		}},
	})
	treeHash := object.HashObject(object.TypeTree, treeData)

	commitData := object.MarshalCommit(&object.CommitObj{
		TreeHash:  treeHash,
		Author:    "Alice <alice@example.com>",
		Timestamp: 1700000000,
		Message:   "v2 commit",
	})
	commitHash := object.HashObject(object.TypeCommit, commitData)

	// Pack intentionally sends EntityListObj BEFORE EntityObj chunks and omits
	// the raw TypeBlob so the client must register chunk-backed blobs via the
	// deferred chunk tracker and skip fetching the redundant raw blob.
	records := []ObjectRecord{
		{Hash: commitHash, Type: object.TypeCommit, Data: commitData},
		{Hash: treeHash, Type: object.TypeTree, Data: treeData},
		{Hash: elHash, Type: object.TypeEntityList, Data: elData},
		{Hash: e1Hash, Type: object.TypeEntity, Data: e1Data},
		{Hash: e2Hash, Type: object.TypeEntity, Data: e2Data},
	}
	packBytes, err := EncodePackTransportToBytes(records)
	if err != nil {
		t.Fatalf("EncodePackTransportToBytes: %v", err)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/graft/alice/repo/objects/batch":
			w.Header().Set("Content-Type", "application/x-graft-pack")
			_, _ = w.Write(packBytes)
			return
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/graft/alice/repo/objects/"):
			// Must NOT request raw TypeBlob since chunk-backed registration already covers blobHash.
			http.Error(w, "unexpected object fetch", http.StatusNotFound)
			return
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer ts.Close()

	client, err := NewClient(ts.URL + "/graft/alice/repo")
	if err != nil {
		t.Fatal(err)
	}
	localRoot := t.TempDir()
	localStore := object.NewStore(localRoot)

	written, err := FetchIntoStore(context.Background(), client, localStore, []object.Hash{commitHash}, nil)
	if err != nil {
		t.Fatalf("FetchIntoStore: %v", err)
	}
	if written != 5 {
		t.Fatalf("written = %d, want 5", written)
	}

	reopened := object.NewStore(localRoot)
	if !reopened.HasChunkBackedBlob(blobHash) {
		t.Fatalf("expected fetched blob %s to be registered as chunk-backed", blobHash)
	}
	got, err := reopened.ReadBlob(blobHash)
	if err != nil {
		t.Fatalf("ReadBlob: %v", err)
	}
	if string(got.Data) != string(full) {
		t.Fatalf("ReadBlob = %q, want %q", got.Data, full)
	}
}
