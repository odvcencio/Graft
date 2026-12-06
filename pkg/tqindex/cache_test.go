package tqindex

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/odvcencio/graft/pkg/object"
)

type cacheTestEmbedder struct {
	*StructuralEmbedder
	name  string
	calls atomic.Int32
	embed func(context.Context, ChunkInput) ([]float32, error)
}

func (e *cacheTestEmbedder) Name() string { return e.name }

func (e *cacheTestEmbedder) EmbedChunk(ctx context.Context, in ChunkInput) ([]float32, error) {
	e.calls.Add(1)
	if e.embed != nil {
		return e.embed(ctx, in)
	}
	return e.StructuralEmbedder.EmbedChunk(ctx, in)
}

func TestCachePersistenceAndModelIsolation(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "objects", "embed_cache.json")
	open := func() *EmbeddingCache {
		t.Helper()
		c, err := OpenEmbeddingCache(path)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	embed := func(c *EmbeddingCache, provider Embedder, in ChunkInput) []float32 {
		t.Helper()
		vec, err := c.WrapEmbedder(provider).EmbedChunk(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		return vec
	}

	first, concurrent := open(), open()
	a := &cacheTestEmbedder{StructuralEmbedder: NewStructuralEmbedder(), name: "provider:model-a"}
	b := &cacheTestEmbedder{StructuralEmbedder: NewStructuralEmbedder(), name: "provider:model-b"}
	in := ChunkInput{
		ChunkHash: object.HashObject(object.TypeEntity, []byte("FindToken")),
		Path:      "token.go", IdentityKey: "FindToken", Name: "FindToken",
	}
	aVector := embed(first, a, in)
	aVector[0] = 2
	hitVector := embed(first, a, in)
	if hitVector[0] == 2 {
		t.Fatal("editing a returned vector changed the cache")
	}
	hitVector[0] = 2
	embed(concurrent, b, in)
	for _, c := range []*EmbeddingCache{first, concurrent} {
		if err := c.Save(); err != nil {
			t.Fatal(err)
		}
	}

	reopened := open()
	if vec := embed(reopened, a, in); vec[0] == 2 {
		t.Fatal("editing a cache hit changed the persisted vector")
	}
	embed(reopened, b, in)
	in.Path = "renamed/token.go"
	embed(reopened, a, in)
	in.ChunkHash = object.HashObject(object.TypeEntity, []byte("changed"))
	embed(reopened, a, in)
	hits, misses := reopened.Stats()
	if a.calls.Load() != 3 || b.calls.Load() != 1 || hits != 2 || misses != 2 {
		t.Fatalf("provider calls a=%d b=%d, cache hits=%d misses=%d; want 3, 1, 2, 2", a.calls.Load(), b.calls.Load(), hits, misses)
	}
}

func TestCacheBatchConcurrencyAndLineage(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	idx := NewIndex("", nil)
	emb := &cacheTestEmbedder{StructuralEmbedder: NewStructuralEmbedder(), name: "test"}
	started := make(chan string, 3)
	release := make(chan struct{}, 3)
	emb.embed = func(ctx context.Context, in ChunkInput) ([]float32, error) {
		started <- in.Body
		select {
		case <-release:
			return emb.StructuralEmbedder.EmbedChunk(ctx, in)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	var inputs []ChunkInput
	for _, body := range []string{"return tokenClaims", "return tokenClaims", "return verifyTokenClaims"} {
		inputs = append(inputs, ChunkInput{
			ChunkHash: object.HashObject(object.TypeEntity, []byte(body)),
			Name:      "VerifyToken", IdentityKey: "VerifyToken", Path: "token.go", Body: body,
		})
	}
	inputs[2].ParentChunkHash = inputs[0].ChunkHash
	type result struct {
		count int
		err   error
	}
	done := make(chan result, 1)
	go func() {
		count, err := idx.UpsertChunkBatch(ctx, inputs, emb, 2)
		done <- result{count, err}
	}()
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("two workers did not start before the deadline")
		}
	}
	for range 2 {
		release <- struct{}{}
	}
	res := <-done
	if res.count != 2 || res.err != nil || emb.calls.Load() != 2 {
		t.Fatalf("batch = (%d, %v) with %d calls; want 2 unique chunks and 2 calls", res.count, res.err, emb.calls.Load())
	}
	if child, ok := idx.Get(inputs[2].ChunkHash); !ok || !child.IsDelta || child.ParentChunkHash != inputs[0].ChunkHash {
		t.Fatalf("child record = %+v; want delta against parent", child)
	}
}

func TestCacheBatchFailureLeavesIndexUnchanged(t *testing.T) {
	ctx := context.Background()
	idx := NewIndex("", nil)
	emb := &cacheTestEmbedder{StructuralEmbedder: NewStructuralEmbedder(), name: "test"}
	failure := errors.New("embedding service unavailable")
	emb.embed = func(ctx context.Context, in ChunkInput) ([]float32, error) {
		if in.Name == "Broken" {
			return nil, failure
		}
		return emb.StructuralEmbedder.EmbedChunk(ctx, in)
	}
	inputs := []ChunkInput{
		{ChunkHash: object.HashObject(object.TypeEntity, []byte("good")), Name: "Good"},
		{ChunkHash: object.HashObject(object.TypeEntity, []byte("broken")), Name: "Broken"},
	}
	n, err := idx.UpsertChunkBatch(ctx, inputs, emb, 1)
	if !errors.Is(err, failure) || n != 0 || idx.Len() != 0 {
		t.Fatalf("failed batch = (%d, %v), index length %d; want no inserts and provider error", n, err, idx.Len())
	}
}
