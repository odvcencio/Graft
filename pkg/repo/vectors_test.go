package repo

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestCommitIndexesVectorsAndSemanticSearchAndDrift(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	authV1 := `package app

func VerifyJWTToken(token string, secret []byte) (string, error) {
	claims, err := parseJWTClaims(token)
	if err != nil {
		return "", err
	}
	return checkJWTSignature(claims, secret)
}
`
	dbV1 := `package app

func OpenPostgresPool(dsn string, maxOpen int) error {
	pool, err := connectPostgresDatabase(dsn)
	if err != nil {
		return err
	}
	pool.SetMaxOpenConnections(maxOpen)
	return nil
}
`
	if err := os.WriteFile(filepath.Join(dir, "auth.go"), []byte(authV1), 0o644); err != nil {
		t.Fatalf("write auth.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "db.go"), []byte(dbV1), 0o644); err != nil {
		t.Fatalf("write db.go: %v", err)
	}
	if err := r.Add([]string{"auth.go", "db.go"}); err != nil {
		t.Fatalf("Add v1: %v", err)
	}
	c1, err := r.Commit("initial auth and postgres", "Tester <test@example.com>")
	if err != nil {
		t.Fatalf("Commit 1: %v", err)
	}

	// Commit 1 should automatically populate .graft/objects/vectors.gtqv in Format v2.
	if _, err := os.Stat(r.VectorsIndexPath()); err != nil {
		t.Fatalf("expected vectors.gtqv after v2 commit: %v", err)
	}

	// Commit 2: small tweak to VerifyJWTToken (low semantic drift -> Delta-TQ residual).
	authV2 := `package app

func VerifyJWTToken(token string, secret []byte) (string, error) {
	claims, err := parseJWTClaims(token)
	if err != nil {
		return "", err
	}
	claims.Checked = true
	return checkJWTSignature(claims, secret)
}
`
	if err := os.WriteFile(filepath.Join(dir, "auth.go"), []byte(authV2), 0o644); err != nil {
		t.Fatalf("write auth.go v2: %v", err)
	}
	if err := r.Add([]string{"auth.go"}); err != nil {
		t.Fatalf("Add v2: %v", err)
	}
	c2, err := r.Commit("small jwt claim flag tweak", "Tester <test@example.com>")
	if err != nil {
		t.Fatalf("Commit 2: %v", err)
	}

	// Commit 3: major rewrite of OpenPostgresPool (high semantic drift).
	dbV3 := `package app

func OpenPostgresPool(dsn string, maxOpen int) error {
	return dispatchKafkaProtobufWebhookTelemetry(dsn, maxOpen, grpcCircuitBreaker)
}
`
	if err := os.WriteFile(filepath.Join(dir, "db.go"), []byte(dbV3), 0o644); err != nil {
		t.Fatalf("write db.go v3: %v", err)
	}
	if err := r.Add([]string{"db.go"}); err != nil {
		t.Fatalf("Add v3: %v", err)
	}
	c3, err := r.Commit("rewrite db pool to webhook telemetry", "Tester <test@example.com>")
	if err != nil {
		t.Fatalf("Commit 3: %v", err)
	}

	ctx := context.Background()

	// Semantic search on HEAD (Matryoshka & FastScan) should find VerifyJWTToken at #1.
	for _, fast := range []bool{false, true} {
		hits, err := r.SemanticSearch(ctx, "verify jwt token signature claims", SemanticSearchOptions{
			TopK:        5,
			UseFastScan: fast,
		})
		if err != nil {
			t.Fatalf("SemanticSearch(fast=%v): %v", fast, err)
		}
		if len(hits) == 0 || hits[0].Path != "auth.go" {
			t.Fatalf("SemanticSearch(fast=%v) top hit = %+v, want auth.go", fast, hits)
		}
	}

	// Semantic history search should still find the historical Postgres connection pool chunk from c1!
	histHits, err := r.SemanticSearch(ctx, "connect postgres database max open connections", SemanticSearchOptions{
		TopK:    5,
		History: true,
	})
	if err != nil {
		t.Fatalf("SemanticSearch(history=true): %v", err)
	}
	foundHistorical := false
	for _, h := range histHits {
		if h.Path == "db.go" && h.CommitHash == c1 {
			foundHistorical = true
			break
		}
	}
	if !foundHistorical {
		t.Fatalf("expected history semantic search to retrieve c1 db.go chunk, got %+v", histHits)
	}

	// Semantic drift log should rank c3's rewrite higher than c2's small tweak.
	drifts, err := r.LogSemanticDrift(ctx, c3, SemanticDriftOptions{Limit: 10})
	if err != nil {
		t.Fatalf("LogSemanticDrift: %v", err)
	}
	var d2, d3 float32
	for _, entry := range drifts {
		if entry.Hash == c2 {
			d2 = entry.MaxDrift
		}
		if entry.Hash == c3 {
			d3 = entry.MaxDrift
		}
	}
	if d3 <= d2 {
		t.Fatalf("expected major rewrite drift c3 (%.4f) > small tweak drift c2 (%.4f)", d3, d2)
	}

	// GC should emit a pack .gtqv sidecar and VerifyIntegrity should pass.
	summary, err := r.GC()
	if err != nil {
		t.Fatalf("GC: %v", err)
	}
	if summary.PackFile != "" {
		sidecar := filepath.Join(r.GraftDir, "objects", "pack", summary.PackFile[:len(summary.PackFile)-len(".pack")]+".gtqv")
		if _, err := os.Stat(sidecar); err != nil {
			t.Fatalf("expected pack .gtqv sidecar at %s: %v", sidecar, err)
		}
	}
	if rep := r.VerifyIntegrity(); !rep.OK {
		t.Fatalf("VerifyIntegrity failed: %+v", rep.Diagnostics)
	}
}
