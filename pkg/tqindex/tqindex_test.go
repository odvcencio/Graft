package tqindex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/odvcencio/graft/pkg/object"
)

func fakeHash(tag string) object.Hash {
	sum := sha256.Sum256([]byte(tag))
	return object.Hash(hex.EncodeToString(sum[:]))
}

func TestStructuralEmbedderAndMatryoshkaFastScanRanking(t *testing.T) {
	ctx := context.Background()
	emb := NewStructuralEmbedder()
	idx := NewIndex(filepath.Join(t.TempDir(), "vectors.gtqv"), DefaultCodec())

	chunks := []ChunkInput{
		{
			ChunkHash:   fakeHash("jwt-verify"),
			Path:        "pkg/auth/jwt.go",
			IdentityKey: "decl:function_declaration::VerifyJWTToken:0",
			Name:        "VerifyJWTToken",
			DeclKind:    "function_declaration",
			Signature:   "func VerifyJWTToken(token string, publicKey []byte) (*Claims, error)",
			Body:        "func VerifyJWTToken(token string, publicKey []byte) (*Claims, error) { parsed, err := parseJWT(token); if err != nil { return nil, err }; return validateSignature(parsed, publicKey) }",
		},
		{
			ChunkHash:   fakeHash("postgres-pool"),
			Path:        "pkg/db/postgres.go",
			IdentityKey: "decl:function_declaration::ConnectPostgresPool:0",
			Name:        "ConnectPostgresPool",
			DeclKind:    "function_declaration",
			Signature:   "func ConnectPostgresPool(dsn string, maxConns int) (*sql.DB, error)",
			Body:        "func ConnectPostgresPool(dsn string, maxConns int) (*sql.DB, error) { db, err := sql.Open(\"postgres\", dsn); db.SetMaxOpenConns(maxConns); return db, err }",
		},
		{
			ChunkHash:   fakeHash("rate-limiter"),
			Path:        "pkg/middleware/ratelimit.py",
			IdentityKey: "decl:function_definition::allow_token_bucket:0",
			Name:        "allow_token_bucket",
			DeclKind:    "function_definition",
			Signature:   "def allow_token_bucket(client_ip, rate, burst):",
			Body:        "def allow_token_bucket(client_ip, rate, burst):\n    tokens = refill_bucket(client_ip, rate, burst)\n    return tokens >= 1\n",
		},
		{
			ChunkHash:   fakeHash("pack-delta"),
			Path:        "pkg/object/pack_delta.go",
			IdentityKey: "decl:function_declaration::ApplyDelta:0",
			Name:        "ApplyDelta",
			DeclKind:    "function_declaration",
			Signature:   "func ApplyDelta(base, delta []byte) ([]byte, error)",
			Body:        "func ApplyDelta(base, delta []byte) ([]byte, error) { return applyCopyInsertInstructions(base, delta) }",
		},
	}

	for _, c := range chunks {
		rec, inserted, err := idx.UpsertChunk(ctx, c, emb)
		if err != nil {
			t.Fatalf("UpsertChunk(%s): %v", c.Name, err)
		}
		if !inserted || rec.IsDelta {
			t.Fatalf("expected keyframe insert for %s, got inserted=%v isDelta=%v", c.Name, inserted, rec.IsDelta)
		}
	}

	if err := idx.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	reopened, err := Open(idx.path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if reopened.Len() != len(chunks) {
		t.Fatalf("reopened Len = %d want %d", reopened.Len(), len(chunks))
	}

	queries := []struct {
		query string
		want  object.Hash
	}{
		{"validate jwt token signature claims", fakeHash("jwt-verify")},
		{"postgres sql database connection pool", fakeHash("postgres-pool")},
		{"token bucket rate limiter client ip", fakeHash("rate-limiter")},
		{"apply pack delta copy insert instructions", fakeHash("pack-delta")},
	}

	for _, useFastScan := range []bool{false, true} {
		mode := "matryoshka"
		if useFastScan {
			mode = "fastscan"
		}
		for _, tc := range queries {
			hits, err := reopened.Search(ctx, tc.query, emb, SearchOptions{
				TopK:        3,
				UseFastScan: useFastScan,
			})
			if err != nil {
				t.Fatalf("%s Search(%q): %v", mode, tc.query, err)
			}
			if len(hits) == 0 || hits[0].ChunkHash != tc.want {
				t.Fatalf("%s Search(%q): top hit = %+v, want chunk %s", mode, tc.query, hits, tc.want)
			}
		}
	}
}

func TestDeltaTQLineageCompressionAndSemanticDrift(t *testing.T) {
	ctx := context.Background()
	emb := NewStructuralEmbedder()
	idx := NewIndex(filepath.Join(t.TempDir(), "lineage.gtqv"), DefaultCodec())

	v1 := ChunkInput{
		ChunkHash:   fakeHash("v1"),
		Path:        "pkg/cache/lru.go",
		IdentityKey: "decl:function_declaration::EvictLRU:0",
		Name:        "EvictLRU",
		DeclKind:    "function_declaration",
		Signature:   "func (c *Cache) EvictLRU(limit int) int",
		Body:        "func (c *Cache) EvictLRU(limit int) int { evicted := 0; for len(c.entries) > limit { c.removeOldest(); evicted++ }; return evicted }",
	}
	rec1, _, err := idx.UpsertChunk(ctx, v1, emb)
	if err != nil {
		t.Fatalf("Upsert v1: %v", err)
	}
	if rec1.IsDelta || len(rec1.MatryoshkaCode) == 0 {
		t.Fatalf("expected keyframe for v1, got %+v", rec1)
	}

	// Small tweak: should encode as compact 2-bit Delta-TQ residual with low drift.
	v2 := v1
	v2.ChunkHash = fakeHash("v2")
	v2.ParentChunkHash = v1.ChunkHash
	v2.Body = "func (c *Cache) EvictLRU(limit int) int { evicted := 0; for len(c.entries) > limit { c.removeOldest(); evicted++; c.metrics.Inc() }; return evicted }"
	rec2, _, err := idx.UpsertChunk(ctx, v2, emb)
	if err != nil {
		t.Fatalf("Upsert v2: %v", err)
	}
	if !rec2.IsDelta {
		t.Fatalf("expected compact Delta-TQ residual for small edit, got keyframe (drift=%.3f)", rec2.SemanticDrift)
	}
	if len(rec2.DeltaCode) >= len(rec1.MatryoshkaCode) {
		t.Fatalf("expected DeltaCode (%d B) < MatryoshkaCode (%d B)", len(rec2.DeltaCode), len(rec1.MatryoshkaCode))
	}
	if rec2.SemanticDrift <= 0 || rec2.SemanticDrift >= DefaultDeltaDriftThreshold {
		t.Fatalf("unexpected small-edit drift %.4f", rec2.SemanticDrift)
	}

	// Complete algorithmic rewrite: drift exceeds threshold -> promoted to keyframe.
	v3 := v1
	v3.ChunkHash = fakeHash("v3")
	v3.ParentChunkHash = v2.ChunkHash
	v3.Body = "func (c *Cache) EvictLRU(limit int) int { return sendHTTPWebhookTelemetryGraphQL(c.endpoint, limit, tlsHandshakeCertificate) }"
	rec3, _, err := idx.UpsertChunk(ctx, v3, emb)
	if err != nil {
		t.Fatalf("Upsert v3: %v", err)
	}
	if rec3.SemanticDrift <= rec2.SemanticDrift {
		t.Fatalf("expected rewrite drift (%.4f) > small-edit drift (%.4f)", rec3.SemanticDrift, rec2.SemanticDrift)
	}

	if err := idx.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	reopened, err := Open(idx.path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	sim12, ok := reopened.PairwiseSimilarity(v1.ChunkHash, v2.ChunkHash)
	if !ok || sim12 < 0.70 {
		t.Fatalf("expected high similarity between v1 and delta-reconstructed v2, got sim=%.4f ok=%v", sim12, ok)
	}
}

func TestGTQVChecksumRejectsCorruption(t *testing.T) {
	idx := NewIndex("", DefaultCodec())
	_, _, err := idx.UpsertChunk(context.Background(), ChunkInput{
		ChunkHash: fakeHash("a"),
		Path:      "a.go",
		Name:      "Alpha",
		Body:      "func Alpha() {}",
	}, NewStructuralEmbedder())
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	raw, err := idx.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	if _, _, err := UnmarshalGTQV(raw); err != nil {
		t.Fatalf("UnmarshalGTQV valid: %v", err)
	}
	corrupt := append([]byte(nil), raw...)
	corrupt[len(corrupt)/2] ^= 0xFF
	if _, _, err := UnmarshalGTQV(corrupt); err == nil {
		t.Fatal("expected checksum error on corrupted GTQV bytes")
	}
}

func TestHTTPEmbedderAndFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		// Return a 768d embedding to exercise deterministic 768d -> 384d projection.
		vec := make([]float32, 768)
		for i := range vec {
			vec[i] = float32((i%13)-6) * 0.1
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"embedding": vec}},
		})
	}))
	defer srv.Close()

	httpEmb, err := NewHTTPEmbedder(HTTPConfig{BaseURL: srv.URL, Model: "eos-code-768"})
	if err != nil {
		t.Fatalf("NewHTTPEmbedder: %v", err)
	}
	vec, err := httpEmb.EmbedQuery(context.Background(), "verify signature")
	if err != nil {
		t.Fatalf("EmbedQuery: %v", err)
	}
	if len(vec) != DefaultDim {
		t.Fatalf("projected dim = %d want %d", len(vec), DefaultDim)
	}

	// Verify FallbackEmbedder degrades cleanly to Tier-0 if HTTP endpoint fails
	// and stamps records with actual TierStructural (0), never TierNeural (1).
	badEmb, _ := NewHTTPEmbedder(HTTPConfig{BaseURL: "http://127.0.0.1:1"})
	fb := &FallbackEmbedder{Primary: badEmb, Secondary: NewStructuralEmbedder()}
	fbVec, tier, err := fb.EmbedQueryWithTier(context.Background(), "verify signature")
	if err != nil || len(fbVec) != DefaultDim || tier != TierStructural {
		t.Fatalf("fallback failed: len=%d tier=%d err=%v", len(fbVec), tier, err)
	}
	idx := NewIndex("", DefaultCodec())
	rec, _, err := idx.UpsertChunk(context.Background(), ChunkInput{
		ChunkHash: fakeHash("fb-chunk"),
		Path:      "a.go",
		Name:      "Verify",
		Body:      "func Verify() {}",
	}, fb)
	if err != nil || rec.Tier != TierStructural {
		t.Fatalf("expected fallback record Tier=%d, got %+v err=%v", TierStructural, rec, err)
	}
}

func TestIndexConcurrentUpsertWithParentRaceSafe(t *testing.T) {
	ctx := context.Background()
	emb := NewStructuralEmbedder()
	idx := NewIndex(filepath.Join(t.TempDir(), "concurrent.gtqv"), DefaultCodec())

	parent := ChunkInput{
		ChunkHash: fakeHash("parent"),
		Path:      "svc.go",
		Name:      "Process",
		DeclKind:  "function_declaration",
		Body:      "func Process(x int) int { return x + 1 }",
	}
	if _, _, err := idx.UpsertChunk(ctx, parent, emb); err != nil {
		t.Fatalf("Upsert parent: %v", err)
	}

	errCh := make(chan error, 16)
	for g := 0; g < 16; g++ {
		go func(id int) {
			child := ChunkInput{
				ChunkHash:       fakeHash(fmt.Sprintf("child-%d", id)),
				ParentChunkHash: parent.ChunkHash,
				Path:            "svc.go",
				Name:            "Process",
				DeclKind:        "function_declaration",
				Body:            fmt.Sprintf("func Process(x int) int { return x + %d }", id+2),
			}
			_, _, err := idx.UpsertChunk(ctx, child, emb)
			errCh <- err
		}(g)
	}
	for g := 0; g < 16; g++ {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent UpsertChunk failed: %v", err)
		}
	}
	if err := idx.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// Verify --kind declaration filter matches all declarations.
	hits, err := idx.Search(ctx, "process", emb, SearchOptions{TopK: 5, DeclKind: "declaration"})
	if err != nil || len(hits) == 0 {
		t.Fatalf("Search with DeclKind=declaration failed: hits=%d err=%v", len(hits), err)
	}
}

func BenchmarkGTQVSearch1000Chunks(b *testing.B) {
	ctx := context.Background()
	emb := NewStructuralEmbedder()
	idx := NewIndex("", DefaultCodec())
	for i := 0; i < 1000; i++ {
		_, _, err := idx.UpsertChunk(ctx, ChunkInput{
			ChunkHash:   fakeHash(fmt.Sprintf("chunk-%d", i)),
			Path:        fmt.Sprintf("pkg/mod%d/file_%d.go", i%20, i),
			IdentityKey: fmt.Sprintf("decl:function_declaration::HandleBatch%d:0", i),
			Name:        fmt.Sprintf("HandleBatch%d", i),
			DeclKind:    "function_declaration",
			Signature:   fmt.Sprintf("func HandleBatch%d(ctx context.Context, items []Record) error", i),
			Body:        fmt.Sprintf("func HandleBatch%d(ctx context.Context, items []Record) error { return processShard(%d, items) }", i, i),
		}, emb)
		if err != nil {
			b.Fatalf("UpsertChunk: %v", err)
		}
	}
	qVec, _ := emb.EmbedQuery(ctx, "handle batch process shard items")
	// Warm corpus once before timing queries.
	_ = idx.SearchByVector(qVec, SearchOptions{TopK: 10})

	b.Run("MatryoshkaTwoStage", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			hits := idx.SearchByVector(qVec, SearchOptions{TopK: 10})
			if len(hits) != 10 {
				b.Fatalf("len=%d", len(hits))
			}
		}
	})
	b.Run("FastScanSIMD", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			hits := idx.SearchByVector(qVec, SearchOptions{TopK: 10, UseFastScan: true})
			if len(hits) != 10 {
				b.Fatalf("len=%d", len(hits))
			}
		}
	})
}
