package tqindex

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/odvcencio/graft/pkg/object"
)

// EmbeddingCache stores unquantized chunk vectors independently of the GTQV
// index so an index rebuild can reuse them with the current lineage.
type EmbeddingCache struct {
	mu      sync.Mutex
	path    string
	entries map[string][]float32
	pending map[string][]float32
	hits    int
	misses  int
}

// OpenEmbeddingCache loads the cache or starts an empty cache at path.
func OpenEmbeddingCache(path string) (*EmbeddingCache, error) {
	entries, err := readEmbeddingCache(path)
	if err != nil {
		return nil, err
	}
	return &EmbeddingCache{path: path, entries: entries, pending: make(map[string][]float32)}, nil
}

func readEmbeddingCache(path string) (map[string][]float32, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return make(map[string][]float32), nil
	}
	if err != nil {
		return nil, fmt.Errorf("open embedding cache: %w", err)
	}
	defer file.Close()

	entries := make(map[string][]float32)
	if err := json.NewDecoder(file).Decode(&entries); err != nil {
		return nil, fmt.Errorf("decode embedding cache: %w", err)
	}
	if entries == nil {
		return make(map[string][]float32), nil
	}
	return entries, nil
}

// Stats reports cache lookups. Chunks already present in GTQV need no lookup.
func (c *EmbeddingCache) Stats() (hits, misses int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses
}

// WrapEmbedder caches chunk embeddings and leaves query embedding unchanged.
// Each fallback provider uses its own key, so a fallback result cannot mask a
// primary provider that recovers on the next run.
func (c *EmbeddingCache) WrapEmbedder(emb Embedder) Embedder {
	if fb, ok := emb.(*FallbackEmbedder); ok {
		var primary Embedder
		if fb.Primary != nil {
			primary = c.WrapEmbedder(fb.Primary)
		}
		return &FallbackEmbedder{Primary: primary, Secondary: c.WrapEmbedder(fb.Secondary)}
	}
	if _, ok := emb.(TierReportingEmbedder); ok {
		// Unknown tier-reporting embedders may mix multiple providers.
		return emb
	}

	var endpoint string
	if httpEmb, ok := emb.(*HTTPEmbedder); ok {
		endpoint = httpEmb.cfg.BaseURL
	}
	provider := sha256.Sum256(fmt.Appendf(nil, "%q %q %d %d", endpoint, emb.Name(), emb.Tier(), emb.Dim()))
	return &cachedEmbedder{Embedder: emb, cache: c, providerModel: fmt.Sprintf("%x", provider)}
}

type cachedEmbedder struct {
	Embedder
	cache         *EmbeddingCache
	providerModel string
}

func (e *cachedEmbedder) EmbedChunk(ctx context.Context, in ChunkInput) ([]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if in.ChunkHash == "" {
		return e.Embedder.EmbedChunk(ctx, in)
	}
	// Built-in providers include the path in their input. A rename must not
	// reuse an embedding from the old path even when the chunk hash survives.
	key := string(in.ChunkHash) + ":" + e.providerModel + ":" + in.Path
	c := e.cache
	c.mu.Lock()
	vec, found := c.entries[key]
	if found && len(vec) == e.Dim() && ValidateFiniteVector(vec) == nil {
		c.hits++
		c.mu.Unlock()
		return append([]float32(nil), vec...), nil
	}
	c.misses++
	c.mu.Unlock()

	vec, err := e.Embedder.EmbedChunk(ctx, in)
	if err != nil {
		return nil, err
	}
	if len(vec) != e.Dim() {
		return nil, fmt.Errorf("embedding cache: got vector dimension %d, want %d", len(vec), e.Dim())
	}
	if err := ValidateFiniteVector(vec); err != nil {
		return nil, err
	}
	stored := append([]float32(nil), vec...)
	c.mu.Lock()
	c.entries[key] = stored
	c.pending[key] = stored
	c.mu.Unlock()
	return vec, nil
}

// Save merges entries from other processes and atomically replaces the cache.
func (c *EmbeddingCache) Save() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pending) == 0 {
		return nil
	}

	dir := filepath.Dir(c.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	lockPath := c.path + ".lock"
	lock, err := acquireGTQVFileLock(lockPath)
	if err != nil {
		return err
	}
	defer func() {
		_ = lock.Close()
		_ = os.Remove(lockPath)
	}()

	entries, err := readEmbeddingCache(c.path)
	if err != nil {
		return err
	}
	for key, vec := range c.pending {
		entries[key] = vec
	}

	tmp, err := os.CreateTemp(dir, ".tmp-embed-cache-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if err := json.NewEncoder(tmp).Encode(entries); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), c.path); err != nil {
		return err
	}
	if dirFile, err := os.Open(dir); err == nil {
		_ = dirFile.Sync()
		_ = dirFile.Close()
	}
	c.entries = entries
	clear(c.pending)
	return nil
}

// UpsertChunkBatch embeds missing chunks with at most concurrency workers,
// then inserts them in input order so parents in the batch precede children.
// An embedder shared by multiple workers must be safe for concurrent calls.
func (idx *Index) UpsertChunkBatch(ctx context.Context, inputs []ChunkInput, emb Embedder, concurrency int) (int, error) {
	if concurrency <= 0 {
		return 0, fmt.Errorf("tqindex: embedding concurrency must be positive")
	}
	if emb == nil {
		emb = NewStructuralEmbedder()
	}
	seen := make(map[object.Hash]bool, len(inputs))
	ready := make([]ChunkInput, 0, len(inputs))
	for _, in := range inputs {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if in.ChunkHash == "" {
			return 0, fmt.Errorf("tqindex: empty chunk hash")
		}
		if !seen[in.ChunkHash] && !idx.HasAtTier(in.ChunkHash, emb.Tier()) {
			ready = append(ready, in)
			seen[in.ChunkHash] = true
		}
	}
	if len(ready) == 0 {
		return 0, ctx.Err()
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	dim := idx.Codec().Dim()
	vectors := make([]batchEmbedding, len(ready))
	jobs := make(chan int)
	var workers sync.WaitGroup
	for range min(concurrency, len(ready)) {
		workers.Go(func() {
			for i := range jobs {
				if ctx.Err() != nil {
					return
				}
				in := ready[i]
				vec, tier, err := embedChunkActual(ctx, emb, in)
				if err == nil && len(vec) != dim {
					err = fmt.Errorf("got vector dimension %d, want %d", len(vec), dim)
				}
				if err == nil {
					err = ValidateFiniteVector(vec)
				}
				if err != nil {
					cancel(fmt.Errorf("embed chunk %s (%s): %w", in.IdentityKey, in.Path, err))
					return
				}
				vectors[i] = batchEmbedding{Embedder: emb, vector: vec, tier: tier}
			}
		})
	}
dispatch:
	for i := range ready {
		select {
		case jobs <- i:
		case <-ctx.Done():
			break dispatch
		}
	}
	close(jobs)
	workers.Wait()
	if err := context.Cause(ctx); err != nil {
		return 0, err
	}

	indexed := 0
	for i, in := range ready {
		if err := ctx.Err(); err != nil {
			return indexed, err
		}
		_, inserted, err := idx.UpsertChunk(ctx, in, vectors[i])
		if err != nil {
			return indexed, err
		}
		if inserted {
			indexed++
		}
	}
	return indexed, nil
}

type batchEmbedding struct {
	Embedder
	vector []float32
	tier   uint8
}

func (e batchEmbedding) Tier() uint8 { return e.tier }

func (e batchEmbedding) EmbedChunk(context.Context, ChunkInput) ([]float32, error) {
	return e.vector, nil
}
