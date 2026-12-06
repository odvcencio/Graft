package object

import (
	"os"
	"path/filepath"
	"testing"
)

func TestChunkBlobIndexCorruptFailsClosedAndVerifyRejects(t *testing.T) {
	root := t.TempDir()
	s := NewStore(root)

	body := []byte("package demo\n\nfunc Foo() {}\n")
	entHash, err := s.WriteEntity(&EntityObj{Kind: "declaration", Name: "Foo", Body: body})
	if err != nil {
		t.Fatalf("WriteEntity: %v", err)
	}
	blobHash := HashObject(TypeBlob, body)
	elHash, err := s.WriteEntityList(&EntityListObj{
		Language:   "go",
		Path:       "demo.go",
		BlobHash:   blobHash,
		EntityRefs: []Hash{entHash},
	})
	if err != nil {
		t.Fatalf("WriteEntityList: %v", err)
	}
	if err := s.RegisterChunkBlob(blobHash, elHash); err != nil {
		t.Fatalf("RegisterChunkBlob: %v", err)
	}

	// Corrupt chunk_blobs.idx on disk.
	idxPath := filepath.Join(root, "objects", "chunk_blobs.idx")
	raw, err := os.ReadFile(idxPath)
	if err != nil {
		t.Fatalf("read idx: %v", err)
	}
	raw[len(raw)-1] ^= 0xFF
	if err := os.WriteFile(idxPath, raw, 0o644); err != nil {
		t.Fatalf("write corrupt idx: %v", err)
	}

	// A fresh Store must fail closed on Verify and refuse to overwrite on RegisterChunkBlob.
	s2 := NewStore(root)
	if _, err := s2.Verify(); err == nil {
		t.Fatal("expected Verify() to fail on corrupt chunk_blobs.idx")
	}
	if err := s2.RegisterChunkBlob(blobHash, elHash); err == nil {
		t.Fatal("expected RegisterChunkBlob() to fail closed on corrupt chunk_blobs.idx")
	}
}

func TestChunkBlobIndexBatchMergesConcurrentStoreUpdates(t *testing.T) {
	root := t.TempDir()
	s1 := NewStore(root)
	s2 := NewStore(root)

	makeMapping := func(s *Store, src string) (Hash, Hash) {
		b := []byte(src)
		eh, err := s.WriteEntity(&EntityObj{Kind: "declaration", Name: "F", Body: b})
		if err != nil {
			t.Fatalf("WriteEntity: %v", err)
		}
		bh := HashObject(TypeBlob, b)
		elh, err := s.WriteEntityList(&EntityListObj{Language: "go", Path: "f.go", BlobHash: bh, EntityRefs: []Hash{eh}})
		if err != nil {
			t.Fatalf("WriteEntityList: %v", err)
		}
		return bh, elh
	}

	bh1, elh1 := makeMapping(s1, "package p\nfunc One() {}\n")
	bh2, elh2 := makeMapping(s2, "package p\nfunc Two() {}\n")

	s1.BeginChunkBlobBatch()
	if err := s1.RegisterChunkBlob(bh1, elh1); err != nil {
		t.Fatalf("s1 RegisterChunkBlob: %v", err)
	}
	// Concurrent second Store registers bh2 directly to disk while s1's batch is open.
	if err := s2.RegisterChunkBlob(bh2, elh2); err != nil {
		t.Fatalf("s2 RegisterChunkBlob: %v", err)
	}
	if err := s1.EndChunkBlobBatch(); err != nil {
		t.Fatalf("s1 EndChunkBlobBatch: %v", err)
	}

	// Fresh reader must see BOTH mappings preserved.
	s3 := NewStore(root)
	if _, ok := s3.LookupChunkBackedBlob(bh1); !ok {
		t.Fatalf("lost mapping bh1 after concurrent batch flush")
	}
	if _, ok := s3.LookupChunkBackedBlob(bh2); !ok {
		t.Fatalf("lost mapping bh2 after concurrent batch flush")
	}
}

func TestHasChunkBackedBlobReturnsFalseWhenEntityRefMissing(t *testing.T) {
	root := t.TempDir()
	s := NewStore(root)

	part1 := []byte("package demo\n\n")
	part2 := []byte("func Foo() int { return 7 }\n")
	fullBody := append(append([]byte(nil), part1...), part2...)

	e1, err := s.WriteEntity(&EntityObj{Kind: "interstitial", Body: part1})
	if err != nil {
		t.Fatalf("WriteEntity e1: %v", err)
	}
	e2, err := s.WriteEntity(&EntityObj{Kind: "declaration", Name: "Foo", Body: part2})
	if err != nil {
		t.Fatalf("WriteEntity e2: %v", err)
	}
	blobHash := HashObject(TypeBlob, fullBody)
	elHash, err := s.WriteEntityList(&EntityListObj{
		Language:   "go",
		Path:       "demo.go",
		BlobHash:   blobHash,
		EntityRefs: []Hash{e1, e2},
	})
	if err != nil {
		t.Fatalf("WriteEntityList: %v", err)
	}
	if !s.HasChunkBackedBlob(blobHash) {
		t.Fatalf("expected HasChunkBackedBlob(%s) == true when all EntityRefs present", blobHash)
	}
	if !s.Has(blobHash) {
		t.Fatalf("expected Has(%s) == true when all EntityRefs present", blobHash)
	}

	// Remove the second EntityObj from disk so the EntityListObj is incomplete.
	if err := os.Remove(s.objectPath(e2)); err != nil {
		t.Fatalf("remove e2: %v", err)
	}

	if s.HasChunkBackedBlob(blobHash) {
		t.Fatalf("expected HasChunkBackedBlob(%s) == false when EntityRef %s is missing", blobHash, e2)
	}
	if s.Has(blobHash) {
		t.Fatalf("expected Has(%s) == false when EntityRef %s is missing", blobHash, e2)
	}

	// Store.Write(TypeBlob, fullBody) must NOT take the chunk-backed fast-path skip
	// when a chunk is missing; it must persist the raw blob so ReadBlob succeeds.
	writtenHash, err := s.Write(TypeBlob, fullBody)
	if err != nil {
		t.Fatalf("Write(TypeBlob): %v", err)
	}
	if writtenHash != blobHash {
		t.Fatalf("writtenHash = %s, want %s", writtenHash, blobHash)
	}
	if _, err := os.Stat(s.objectPath(blobHash)); err != nil {
		t.Fatalf("expected raw blob persisted on disk when chunk missing: %v", err)
	}
	gotBlob, err := s.ReadBlob(blobHash)
	if err != nil {
		t.Fatalf("ReadBlob after fallback write: %v", err)
	}
	if string(gotBlob.Data) != string(fullBody) {
		t.Fatalf("ReadBlob data = %q, want %q", gotBlob.Data, fullBody)
	}

	// TryRegisterChunkBlob must also return false when a chunk is missing.
	sFresh := NewStore(t.TempDir())
	if _, err := sFresh.Write(TypeEntity, MarshalEntity(&EntityObj{Kind: "interstitial", Body: part1})); err != nil {
		t.Fatal(err)
	}
	elData := MarshalEntityList(&EntityListObj{
		Language:   "go",
		Path:       "demo.go",
		BlobHash:   blobHash,
		EntityRefs: []Hash{e1, e2},
	})
	if _, err := sFresh.Write(TypeEntityList, elData); err != nil {
		t.Fatal(err)
	}
	if ok, err := sFresh.TryRegisterChunkBlob(blobHash, elHash); err != nil || ok {
		t.Fatalf("TryRegisterChunkBlob with missing chunk = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := sFresh.Write(TypeEntity, MarshalEntity(&EntityObj{Kind: "declaration", Name: "Foo", Body: part2})); err != nil {
		t.Fatal(err)
	}
	if ok, err := sFresh.TryRegisterChunkBlob(blobHash, elHash); err != nil || !ok {
		t.Fatalf("TryRegisterChunkBlob with all chunks = (%v, %v), want (true, nil)", ok, err)
	}
	if !NewStore(sFresh.root).HasChunkBackedBlob(blobHash) {
		t.Fatalf("expected fresh Store to see registered chunk-backed blob %s", blobHash)
	}
}
