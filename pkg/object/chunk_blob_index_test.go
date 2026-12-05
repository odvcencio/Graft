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
