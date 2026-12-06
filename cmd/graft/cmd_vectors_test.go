package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/repo"
	"github.com/odvcencio/graft/pkg/tqindex"
)

func initVectorsTestRepo(t *testing.T) (*repo.Repo, string, [3]object.Hash) {
	t.Helper()
	dir := t.TempDir()
	r, err := repo.Init(dir)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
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

	// Small tweak to VerifyJWTToken -> Delta-TQ residual.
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
	c2, err := r.Commit("small jwt claim check tweak", "Tester <test@example.com>")
	if err != nil {
		t.Fatalf("Commit 2: %v", err)
	}

	// Major rewrite of OpenPostgresPool -> high drift.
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

	return r, dir, [3]object.Hash{c1, c2, c3}
}

func runVectorsCLI(args ...string) (string, error) {
	var out bytes.Buffer
	cmd := newVectorsCmd()
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestVectorsRegisteredOnRootCmd(t *testing.T) {
	root := newRootCmd()
	vectorsCmd, _, err := root.Find([]string{"vectors"})
	if err != nil || vectorsCmd == nil || vectorsCmd.Name() != "vectors" {
		t.Fatalf("root.Find(vectors) = (%v, %v), want vectors command", vectorsCmd, err)
	}
	for _, sub := range []string{"stats", "index", "verify"} {
		found, _, err := root.Find([]string{"vectors", sub})
		if err != nil || found == nil || found.Name() != sub {
			t.Fatalf("root.Find(vectors %s) = (%v, %v), want %s subcommand", sub, found, err, sub)
		}
	}
}

func TestVectorsStatsAndPackSidecars(t *testing.T) {
	// First check empty repo (no commits, no vectors.gtqv yet).
	emptyDir := t.TempDir()
	if _, err := repo.Init(emptyDir); err != nil {
		t.Fatalf("repo.Init empty: %v", err)
	}
	restoreEmpty := chdirForTest(t, emptyDir)
	rawEmpty, err := runVectorsCLI("stats", "--json")
	restoreEmpty()
	if err != nil {
		t.Fatalf("vectors stats (empty): %v\nraw: %s", err, rawEmpty)
	}
	var emptyStats JSONVectorsStatsOutput
	if err := json.Unmarshal([]byte(rawEmpty), &emptyStats); err != nil {
		t.Fatalf("unmarshal empty stats: %v\nraw: %s", err, rawEmpty)
	}
	if emptyStats.SchemaVersion != JSONSchemaVersion {
		t.Fatalf("schemaVersion = %d, want %d", emptyStats.SchemaVersion, JSONSchemaVersion)
	}
	if emptyStats.Exists || emptyStats.TotalChunks != 0 || emptyStats.IndexBytes != 0 || emptyStats.PackSidecarCount != 0 {
		t.Fatalf("unexpected empty stats: %+v", emptyStats)
	}

	// Now test populated repo with keyframes, Delta-TQ residuals, and pack sidecars.
	r, dir, _ := initVectorsTestRepo(t)
	restore := chdirForTest(t, dir)
	defer restore()

	rawStats, err := runVectorsCLI("stats", "--json")
	if err != nil {
		t.Fatalf("vectors stats --json: %v\nraw: %s", err, rawStats)
	}
	var stats JSONVectorsStatsOutput
	if err := json.Unmarshal([]byte(rawStats), &stats); err != nil {
		t.Fatalf("unmarshal stats: %v\nraw: %s", err, rawStats)
	}
	if stats.SchemaVersion != JSONSchemaVersion {
		t.Fatalf("schemaVersion = %d, want %d", stats.SchemaVersion, JSONSchemaVersion)
	}
	if !stats.Exists || stats.IndexBytes <= 0 {
		t.Fatalf("expected existing vectors.gtqv with bytes > 0, got %+v", stats)
	}
	if stats.TotalChunks < 4 {
		t.Fatalf("totalChunks = %d, want >= 4", stats.TotalChunks)
	}
	if stats.Keyframes+stats.Deltas != stats.TotalChunks {
		t.Fatalf("keyframes (%d) + deltas (%d) != totalChunks (%d)", stats.Keyframes, stats.Deltas, stats.TotalChunks)
	}
	if stats.Deltas < 1 {
		t.Fatalf("expected >= 1 Delta-TQ residual from small tweak commit, got %+v", stats)
	}
	if stats.Tier0Chunks != stats.TotalChunks || stats.Tier1Chunks != 0 {
		t.Fatalf("expected all Tier-0 chunks, got tier0=%d tier1=%d total=%d", stats.Tier0Chunks, stats.Tier1Chunks, stats.TotalChunks)
	}

	// Run GC to emit a pack .gtqv sidecar and verify stats reports it.
	if _, err := r.GC(); err != nil {
		t.Fatalf("r.GC: %v", err)
	}
	rawAfterGC, err := runVectorsCLI("stats", "--json")
	if err != nil {
		t.Fatalf("vectors stats after GC: %v", err)
	}
	var afterGC JSONVectorsStatsOutput
	if err := json.Unmarshal([]byte(rawAfterGC), &afterGC); err != nil {
		t.Fatalf("unmarshal stats after GC: %v", err)
	}
	if afterGC.PackSidecarCount < 1 || afterGC.PackSidecarBytes <= 0 {
		t.Fatalf("expected pack sidecars after GC, got %+v", afterGC)
	}
	if len(afterGC.PackSidecars) != afterGC.PackSidecarCount {
		t.Fatalf("len(PackSidecars)=%d != PackSidecarCount=%d", len(afterGC.PackSidecars), afterGC.PackSidecarCount)
	}

	// Verify human-readable text output also succeeds and contains key metrics.
	textOut, err := runVectorsCLI("stats")
	if err != nil {
		t.Fatalf("vectors stats (text): %v", err)
	}
	for _, want := range []string{"GTQV vector index:", "total chunks:", "keyframes:", "delta-tq:", "pack sidecars:"} {
		if !strings.Contains(textOut, want) {
			t.Fatalf("text output missing %q:\n%s", want, textOut)
		}
	}
}

func TestVectorsIndexBackfillAndHistory(t *testing.T) {
	r, dir, commits := initVectorsTestRepo(t)
	restore := chdirForTest(t, dir)
	defer restore()

	// Remove vectors.gtqv to simulate a repository needing backfill.
	if err := os.Remove(r.VectorsIndexPath()); err != nil {
		t.Fatalf("remove vectors.gtqv: %v", err)
	}

	// Backfill HEAD only.
	rawHead, err := runVectorsCLI("index", "--batch-size", "1", "--concurrency", "2", "--json")
	if err != nil {
		t.Fatalf("vectors index --json: %v\nraw: %s", err, rawHead)
	}
	var headOut JSONVectorsIndexOutput
	if err := json.Unmarshal([]byte(rawHead), &headOut); err != nil {
		t.Fatalf("unmarshal head index output: %v\nraw: %s", err, rawHead)
	}
	if headOut.SchemaVersion != JSONSchemaVersion || !headOut.OK {
		t.Fatalf("unexpected head index output: %+v", headOut)
	}
	if headOut.Head != string(commits[2]) {
		t.Fatalf("head = %q, want %q", headOut.Head, commits[2])
	}
	if headOut.History || headOut.CommitsScanned != 1 {
		t.Fatalf("expected HEAD-only scan (1 commit), got %+v", headOut)
	}
	if headOut.IndexedChunks != 2 || headOut.TotalChunks != 2 {
		t.Fatalf("expected 2 HEAD chunks indexed, got %+v", headOut)
	}
	if headOut.CacheHits != 0 || headOut.CacheMisses != 2 {
		t.Fatalf("expected two cold cache misses, got %+v", headOut)
	}

	// Re-running HEAD backfill should be idempotent (0 newly indexed chunks).
	rawRepeat, err := runVectorsCLI("index", "--json")
	if err != nil {
		t.Fatalf("vectors index repeat: %v", err)
	}
	var repeatOut JSONVectorsIndexOutput
	if err := json.Unmarshal([]byte(rawRepeat), &repeatOut); err != nil {
		t.Fatalf("unmarshal repeat output: %v", err)
	}
	if repeatOut.IndexedChunks != 0 || repeatOut.TotalChunks != 2 || repeatOut.CacheMisses != 0 {
		t.Fatalf("expected idempotent repeat (0 new, 2 total), got %+v", repeatOut)
	}

	// Remove vectors.gtqv and backfill full commit history.
	if err := os.Remove(r.VectorsIndexPath()); err != nil {
		t.Fatalf("remove vectors.gtqv before history: %v", err)
	}
	rawHist, err := runVectorsCLI("index", "--history", "--max-commits", "10", "--json")
	if err != nil {
		t.Fatalf("vectors index --history --json: %v\nraw: %s", err, rawHist)
	}
	var histOut JSONVectorsIndexOutput
	if err := json.Unmarshal([]byte(rawHist), &histOut); err != nil {
		t.Fatalf("unmarshal history index output: %v\nraw: %s", err, rawHist)
	}
	if !histOut.History || histOut.CommitsScanned != 3 {
		t.Fatalf("expected 3 commits scanned in history mode, got %+v", histOut)
	}
	if histOut.IndexedChunks < 4 || histOut.TotalChunks < 4 {
		t.Fatalf("expected >= 4 historical chunks indexed, got %+v", histOut)
	}
	if histOut.CacheHits != 2 || histOut.CacheHits+histOut.CacheMisses != histOut.IndexedChunks {
		t.Fatalf("expected two persistent hits when rebuilding GTQV, got %+v", histOut)
	}

	// Confirm Delta-TQ residuals were populated by oldest-to-newest history backfill.
	rawStats, err := runVectorsCLI("stats", "--json")
	if err != nil {
		t.Fatalf("vectors stats after history backfill: %v", err)
	}
	var stats JSONVectorsStatsOutput
	if err := json.Unmarshal([]byte(rawStats), &stats); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	if stats.Deltas < 1 {
		t.Fatalf("expected Delta-TQ residuals after --history backfill, got %+v", stats)
	}
}

func TestVectorsIndexNeuralEnvAndFallback(t *testing.T) {
	r, dir, _ := initVectorsTestRepo(t)
	restore := chdirForTest(t, dir)
	defer restore()

	// Case 1: --neural without GRAFT_EMBEDDING_URL fails clearly.
	t.Setenv("GRAFT_EMBEDDING_URL", "")
	if _, err := runVectorsCLI("index", "--neural"); err == nil {
		t.Fatal("expected error for --neural when GRAFT_EMBEDDING_URL is unset")
	} else if !strings.Contains(err.Error(), "GRAFT_EMBEDDING_URL") {
		t.Fatalf("expected error mentioning GRAFT_EMBEDDING_URL, got %v", err)
	}

	// Case 2: --neural --fallback without GRAFT_EMBEDDING_URL degrades gracefully to Tier-0.
	if err := os.Remove(r.VectorsIndexPath()); err != nil {
		t.Fatalf("remove vectors.gtqv: %v", err)
	}
	rawFB, err := runVectorsCLI("index", "--neural", "--fallback", "--json")
	if err != nil {
		t.Fatalf("vectors index --neural --fallback: %v\nraw: %s", err, rawFB)
	}
	var fbOut JSONVectorsIndexOutput
	if err := json.Unmarshal([]byte(rawFB), &fbOut); err != nil {
		t.Fatalf("unmarshal fallback output: %v", err)
	}
	if !fbOut.FallbackUsed || fbOut.Tier != tqindex.TierStructural || fbOut.IndexedChunks < 2 {
		t.Fatalf("expected Tier-0 fallback indexing, got %+v", fbOut)
	}

	// Case 3: --neural with a live OpenAI-compatible HTTP endpoint upgrades chunks to Tier-1.
	embVec := make([]float32, tqindex.DefaultDim)
	for i := range embVec {
		embVec[i] = float32((i%13)+1) / 100.0
	}
	okServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !strings.HasSuffix(req.URL.Path, "/v1/embeddings") {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"embedding": embVec},
			},
		})
	}))
	defer okServer.Close()

	t.Setenv("GRAFT_EMBEDDING_URL", okServer.URL)
	t.Setenv("GRAFT_EMBEDDING_MODEL", "mock-embed-v1")

	rawNeural, err := runVectorsCLI("index", "--neural", "--json")
	if err != nil {
		t.Fatalf("vectors index --neural with mock server: %v\nraw: %s", err, rawNeural)
	}
	var neuralOut JSONVectorsIndexOutput
	if err := json.Unmarshal([]byte(rawNeural), &neuralOut); err != nil {
		t.Fatalf("unmarshal neural output: %v", err)
	}
	if neuralOut.Tier != tqindex.TierNeural || neuralOut.FallbackUsed || neuralOut.IndexedChunks < 2 {
		t.Fatalf("expected Tier-1 neural indexing, got %+v", neuralOut)
	}

	rawStats, err := runVectorsCLI("stats", "--json")
	if err != nil {
		t.Fatalf("vectors stats after neural index: %v", err)
	}
	var stats JSONVectorsStatsOutput
	if err := json.Unmarshal([]byte(rawStats), &stats); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	if stats.Tier1Chunks < 2 {
		t.Fatalf("expected Tier1Chunks >= 2 after --neural index, got %+v", stats)
	}

	// Case 4: Failing HTTP server -> --neural fails, --neural --fallback degrades cleanly.
	failServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Error(w, "upstream unavailable", http.StatusInternalServerError)
	}))
	defer failServer.Close()
	t.Setenv("GRAFT_EMBEDDING_URL", failServer.URL)

	if err := os.Remove(r.VectorsIndexPath()); err != nil {
		t.Fatalf("remove vectors.gtqv: %v", err)
	}
	if _, err := runVectorsCLI("index", "--neural"); err == nil {
		t.Fatal("expected error for --neural when HTTP server returns 500")
	}

	rawRuntimeFB, err := runVectorsCLI("index", "--neural", "--fallback", "--json")
	if err != nil {
		t.Fatalf("vectors index --neural --fallback with failing server: %v\nraw: %s", err, rawRuntimeFB)
	}
	var runtimeFBOut JSONVectorsIndexOutput
	if err := json.Unmarshal([]byte(rawRuntimeFB), &runtimeFBOut); err != nil {
		t.Fatalf("unmarshal runtime fallback output: %v", err)
	}
	if !runtimeFBOut.FallbackUsed || runtimeFBOut.Tier != tqindex.TierStructural || runtimeFBOut.IndexedChunks < 2 {
		t.Fatalf("expected runtime circuit-breaker fallback to Tier-0, got %+v", runtimeFBOut)
	}
}

func TestVectorsVerifyPassAndCorruptDetection(t *testing.T) {
	// Empty repo without vectors.gtqv should pass verify cleanly.
	emptyDir := t.TempDir()
	if _, err := repo.Init(emptyDir); err != nil {
		t.Fatalf("repo.Init empty: %v", err)
	}
	restoreEmpty := chdirForTest(t, emptyDir)
	rawEmpty, err := runVectorsCLI("verify", "--json")
	restoreEmpty()
	if err != nil {
		t.Fatalf("vectors verify (empty): %v\nraw: %s", err, rawEmpty)
	}
	var emptyReport JSONVectorsVerifyOutput
	if err := json.Unmarshal([]byte(rawEmpty), &emptyReport); err != nil {
		t.Fatalf("unmarshal empty verify report: %v", err)
	}
	if !emptyReport.OK || emptyReport.CheckedFiles != 1 || emptyReport.FailedFiles != 0 || emptyReport.Files[0].Exists {
		t.Fatalf("unexpected empty verify report: %+v", emptyReport)
	}

	// Populated repo + GC pack sidecar should pass verify.
	r, dir, _ := initVectorsTestRepo(t)
	if _, err := r.GC(); err != nil {
		t.Fatalf("r.GC: %v", err)
	}
	restore := chdirForTest(t, dir)
	defer restore()

	rawOK, err := runVectorsCLI("verify", "--json")
	if err != nil {
		t.Fatalf("vectors verify --json: %v\nraw: %s", err, rawOK)
	}
	var okReport JSONVectorsVerifyOutput
	if err := json.Unmarshal([]byte(rawOK), &okReport); err != nil {
		t.Fatalf("unmarshal ok report: %v\nraw: %s", err, rawOK)
	}
	if okReport.SchemaVersion != JSONSchemaVersion || !okReport.OK || okReport.FailedFiles != 0 {
		t.Fatalf("unexpected ok report: %+v", okReport)
	}
	if okReport.CheckedFiles < 2 || okReport.TotalRecords < 4 {
		t.Fatalf("expected >=2 checked files (index + sidecar) and >=4 records, got %+v", okReport)
	}

	// Corrupt vectors.gtqv by flipping a byte in the payload -> verify must fail with exit code 4 and report error.
	vecPath := r.VectorsIndexPath()
	origBytes, err := os.ReadFile(vecPath)
	if err != nil {
		t.Fatalf("read vectors.gtqv: %v", err)
	}
	corruptBytes := append([]byte(nil), origBytes...)
	corruptBytes[len(corruptBytes)-1] ^= 0xff
	if err := os.WriteFile(vecPath, corruptBytes, 0o644); err != nil {
		t.Fatalf("write corrupt vectors.gtqv: %v", err)
	}

	rawCorrupt, err := runVectorsCLI("verify", "--json")
	if err == nil {
		t.Fatalf("expected error verifying corrupt vectors.gtqv, got nil\nraw: %s", rawCorrupt)
	}
	if code := commandExitCode(err); code != exitVerificationFailure {
		t.Fatalf("exit code = %d, want %d (err=%v)", code, exitVerificationFailure, err)
	}
	var corruptReport JSONVectorsVerifyOutput
	if err := json.Unmarshal([]byte(rawCorrupt), &corruptReport); err != nil {
		t.Fatalf("unmarshal corrupt report: %v\nraw: %s", err, rawCorrupt)
	}
	if corruptReport.OK || corruptReport.FailedFiles != 1 {
		t.Fatalf("expected OK=false FailedFiles=1, got %+v", corruptReport)
	}
	if corruptReport.Files[0].OK || corruptReport.Files[0].Error == "" {
		t.Fatalf("expected index file failure detail, got %+v", corruptReport.Files[0])
	}

	// Restore valid vectors.gtqv and corrupt a pack .gtqv sidecar instead.
	if err := os.WriteFile(vecPath, origBytes, 0o644); err != nil {
		t.Fatalf("restore vectors.gtqv: %v", err)
	}
	sidecars := listPackGTQVSidecars(r)
	if len(sidecars) == 0 {
		t.Fatal("expected at least one pack .gtqv sidecar")
	}
	if err := os.WriteFile(sidecars[0].Path, []byte("NOT-A-VALID-GTQV"), 0o644); err != nil {
		t.Fatalf("corrupt pack sidecar: %v", err)
	}

	rawSidecarCorrupt, err := runVectorsCLI("verify", "--json")
	if err == nil {
		t.Fatalf("expected error verifying corrupt pack sidecar, got nil\nraw: %s", rawSidecarCorrupt)
	}
	if code := commandExitCode(err); code != exitVerificationFailure {
		t.Fatalf("exit code = %d, want %d", code, exitVerificationFailure)
	}
	var sidecarReport JSONVectorsVerifyOutput
	if err := json.Unmarshal([]byte(rawSidecarCorrupt), &sidecarReport); err != nil {
		t.Fatalf("unmarshal sidecar corrupt report: %v\nraw: %s", err, rawSidecarCorrupt)
	}
	if sidecarReport.OK || sidecarReport.FailedFiles != 1 {
		t.Fatalf("expected OK=false FailedFiles=1, got %+v", sidecarReport)
	}
	foundSidecarFail := false
	for _, f := range sidecarReport.Files {
		if f.Kind == "pack_sidecar" && !f.OK && f.Error != "" {
			foundSidecarFail = true
			break
		}
	}
	if !foundSidecarFail {
		t.Fatalf("expected pack_sidecar failure in report, got %+v", sidecarReport.Files)
	}
}
