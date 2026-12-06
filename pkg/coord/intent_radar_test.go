package coord

import (
	"fmt"
	"math"
	"sync"
	"testing"

	"github.com/odvcencio/graft/pkg/tqindex"
)

func TestIntentTQ_EncodeSizeAndDeterminism(t *testing.T) {
	tq1, err := EncodeIntentTQ(
		"exponential backoff HTTP retry helper with jitter and context cancellation",
		"pkg/auth/retry.go",
		"decl:function_declaration::RetryHTTPWithBackoff:0",
	)
	if err != nil {
		t.Fatalf("EncodeIntentTQ: %v", err)
	}
	wantSize := tqindex.DefaultCodec().Matryoshka.EncodedSize()
	if len(tq1) != wantSize {
		t.Fatalf("len(IntentTQ) = %d, want Matryoshka EncodedSize %d", len(tq1), wantSize)
	}
	if len(tq1) < 120 || len(tq1) > 180 {
		t.Fatalf("len(IntentTQ) = %d, expected compact ~148-byte Matryoshka encoding", len(tq1))
	}

	tq2, err := EncodeIntentTQ(
		"exponential backoff HTTP retry helper with jitter and context cancellation",
		"pkg/other/different_file.go",
		"decl:function_declaration::DifferentName:0",
	)
	if err != nil {
		t.Fatalf("EncodeIntentTQ second: %v", err)
	}
	if string(tq1) != string(tq2) {
		t.Fatalf("expected deterministic identical IntentTQ for identical intent across different files")
	}

	if _, err := EncodeIntentTQ("", "", ""); err == nil {
		t.Fatal("expected error encoding empty intent/file/entityKey")
	}

	// Fallback to file + entityKey when intent is empty.
	fallbackTQ, err := EncodeIntentTQ("", "pkg/auth/jwt.go", "decl:function_declaration::VerifyJWTToken:0")
	if err != nil {
		t.Fatalf("EncodeIntentTQ fallback: %v", err)
	}
	if len(fallbackTQ) != wantSize {
		t.Fatalf("fallback len = %d, want %d", len(fallbackTQ), wantSize)
	}
}

func TestIntentTQ_CollisionAcrossDifferentFilesAndNewHelpers(t *testing.T) {
	intentA := "HTTP client retry helper with exponential backoff jitter and context cancellation"
	intentB := "exponential backoff HTTP client retry helper with jitter and context cancellation"
	intentC := "SQLite WAL B-tree page compaction and vacuum checkpoint scheduler"

	tqA, err := EncodeIntentTQ(intentA, "pkg/auth/retry.go", "decl:function_declaration::RetryHTTPWithBackoff:0")
	if err != nil {
		t.Fatalf("EncodeIntentTQ A: %v", err)
	}
	tqB, err := EncodeIntentTQ(intentB, "pkg/netutil/backoff.go", "decl:function_declaration::DoExponentialBackoff:0")
	if err != nil {
		t.Fatalf("EncodeIntentTQ B: %v", err)
	}
	tqC, err := EncodeIntentTQ(intentC, "pkg/storage/compaction.go", "decl:function_declaration::CompactBTreePages:0")
	if err != nil {
		t.Fatalf("EncodeIntentTQ C: %v", err)
	}

	activeClaims := []ClaimInfo{
		{
			EntityKey: "decl:function_declaration::RetryHTTPWithBackoff:0",
			File:      "pkg/auth/retry.go",
			Agent:     "agent-a",
			AgentName: "alice",
			Mode:      ClaimBodyEdit,
			Intent:    intentA,
			IntentTQ:  tqA,
		},
		{
			EntityKey: "decl:function_declaration::CompactBTreePages:0",
			File:      "pkg/storage/compaction.go",
			Agent:     "agent-c",
			AgentName: "charlie",
			Mode:      ClaimBodyEdit,
			Intent:    intentC,
			IntentTQ:  tqC,
		},
		{
			// Self claim should always be ignored.
			EntityKey: "decl:function_declaration::SelfHelper:0",
			File:      "pkg/netutil/self.go",
			Agent:     "agent-b",
			AgentName: "bob",
			Mode:      ClaimBodyEdit,
			Intent:    intentB,
			IntentTQ:  tqB,
		},
	}

	collisions, err := ScanIntentCollisions(tqB, "agent-b", activeClaims, 0)
	if err != nil {
		t.Fatalf("ScanIntentCollisions: %v", err)
	}
	if len(collisions) != 1 {
		t.Fatalf("expected 1 collision (agent-a), got %d: %+v", len(collisions), collisions)
	}
	col := collisions[0]
	if col.OtherAgentID != "agent-a" || col.OtherAgentName != "alice" {
		t.Fatalf("unexpected colliding agent: %+v", col)
	}
	if col.OtherFile != "pkg/auth/retry.go" {
		t.Fatalf("OtherFile = %q, want pkg/auth/retry.go", col.OtherFile)
	}
	if col.CosineSim < DefaultIntentCollisionThreshold {
		t.Fatalf("CosineSim = %.4f, want >= %.2f", col.CosineSim, DefaultIntentCollisionThreshold)
	}
}

func TestIntentTQ_UnrelatedIntentsDoNotFalseAlert(t *testing.T) {
	samples := []struct {
		agent  string
		file   string
		key    string
		intent string
	}{
		{"a1", "pkg/auth/jwt.go", "decl:func::VerifyJWT", "verify RS256 JSON web token cryptographic signature and expiration claims"},
		{"a2", "pkg/db/pool.go", "decl:func::OpenPool", "postgres database connection pool idle timeout and prepared statement cache"},
		{"a3", "pkg/net/ratelimit.go", "decl:func::AllowToken", "sliding window token bucket rate limiter per client IP address"},
		{"a4", "pkg/pack/lz4.go", "decl:func::CompressBlock", "LZ4 block compression and CRC32 checksum framing for packfile stream"},
		{"a5", "pkg/ui/layout.go", "decl:func::ComputeGrid", "responsive flexbox CSS grid viewport measurement and typography kerning"},
	}

	claims := make([]ClaimInfo, 0, len(samples))
	for _, s := range samples {
		tq, err := EncodeIntentTQ(s.intent, s.file, s.key)
		if err != nil {
			t.Fatalf("EncodeIntentTQ(%s): %v", s.agent, err)
		}
		claims = append(claims, ClaimInfo{
			EntityKey: s.key,
			File:      s.file,
			Agent:     s.agent,
			AgentName: s.agent,
			Mode:      ClaimBodyEdit,
			Intent:    s.intent,
			IntentTQ:  tq,
		})
	}

	for _, cl := range claims {
		collisions, err := ScanIntentCollisions(cl.IntentTQ, cl.Agent, claims, DefaultIntentCollisionThreshold)
		if err != nil {
			t.Fatalf("ScanIntentCollisions(%s): %v", cl.Agent, err)
		}
		if len(collisions) != 0 {
			t.Fatalf("false-alert collision for %s (%q): %+v", cl.Agent, cl.Intent, collisions)
		}
	}
}

func TestIntentTQ_RankingAndConcurrentRace(t *testing.T) {
	exactIntent := "parse RFC3339 timestamp with timezone offset normalization"
	nearIntent := "parse RFC3339 timestamp with timezone offset normalization and validation"

	tqExact, err := EncodeIntentTQ(exactIntent, "pkg/timeutil/parse.go", "decl:func::ParseTS")
	if err != nil {
		t.Fatalf("EncodeIntentTQ exact: %v", err)
	}
	tqNear, err := EncodeIntentTQ(nearIntent, "pkg/clock/rfc3339.go", "decl:func::NormalizeTS")
	if err != nil {
		t.Fatalf("EncodeIntentTQ near: %v", err)
	}

	active := []ClaimInfo{
		{
			EntityKey: "decl:func::NormalizeTS",
			File:      "pkg/clock/rfc3339.go",
			Agent:     "agent-near",
			AgentName: "near",
			Mode:      ClaimBodyEdit,
			Intent:    nearIntent,
			IntentTQ:  tqNear,
		},
		{
			EntityKey: "decl:func::ParseTS",
			File:      "pkg/timeutil/parse.go",
			Agent:     "agent-exact",
			AgentName: "exact",
			Mode:      ClaimBodyEdit,
			Intent:    exactIntent,
			IntentTQ:  tqExact,
		},
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			q, err := EncodeIntentTQ(exactIntent, fmt.Sprintf("pkg/worker%d/ts.go", idx), fmt.Sprintf("decl:func::W%d", idx))
			if err != nil {
				t.Errorf("EncodeIntentTQ worker %d: %v", idx, err)
				return
			}
			cols, err := ScanIntentCollisions(q, fmt.Sprintf("worker-%d", idx), active, DefaultIntentCollisionThreshold)
			if err != nil {
				t.Errorf("ScanIntentCollisions worker %d: %v", idx, err)
				return
			}
			if len(cols) < 1 {
				t.Errorf("worker %d expected at least 1 collision, got 0", idx)
				return
			}
			if cols[0].OtherAgentID != "agent-exact" {
				t.Errorf("worker %d top collision = %q, want agent-exact", idx, cols[0].OtherAgentID)
			}
			if len(cols) == 2 && cols[0].CosineSim < cols[1].CosineSim {
				t.Errorf("worker %d collisions not sorted descending: %.4f < %.4f", idx, cols[0].CosineSim, cols[1].CosineSim)
			}
		}(i)
	}
	wg.Wait()
}

func TestIntentTQ_AcquireClaimWithReportIntegration(t *testing.T) {
	c := newTestCoordinator(t)
	idA, err := c.RegisterAgent(AgentInfo{Name: "agent-a", Workspace: "graft", Host: "test"})
	if err != nil {
		t.Fatalf("RegisterAgent A: %v", err)
	}
	idB, err := c.RegisterAgent(AgentInfo{Name: "agent-b", Workspace: "graft", Host: "test"})
	if err != nil {
		t.Fatalf("RegisterAgent B: %v", err)
	}
	idC, err := c.RegisterAgent(AgentInfo{Name: "agent-c", Workspace: "graft", Host: "test"})
	if err != nil {
		t.Fatalf("RegisterAgent C: %v", err)
	}

	// Agent A claims a new helper in pkg/auth/retry.go.
	repA, err := c.AcquireClaimWithReport(idA, ClaimRequest{
		EntityKey: "decl:function_declaration::RetryHTTPWithBackoff:0",
		File:      "pkg/auth/retry.go",
		Mode:      ClaimBodyEdit,
		Intent:    "HTTP client retry helper with exponential backoff jitter and context cancellation",
	})
	if err != nil {
		t.Fatalf("AcquireClaimWithReport A: %v", err)
	}
	if repA.Claim == nil || len(repA.Claim.IntentTQ) == 0 {
		t.Fatalf("expected persisted IntentTQ on claim A, got %+v", repA.Claim)
	}
	if len(repA.IntentCollisions) != 0 {
		t.Fatalf("expected 0 collisions for first claim, got %+v", repA.IntentCollisions)
	}

	// Agent B proposes a semantically equivalent helper in a completely different file.
	repB, err := c.AcquireClaimWithReport(idB, ClaimRequest{
		EntityKey: "decl:function_declaration::BackoffHTTPRequest:0",
		File:      "pkg/netutil/backoff.go",
		Mode:      ClaimBodyEdit,
		Intent:    "exponential backoff HTTP client retry helper with jitter and context cancellation",
	})
	if err != nil {
		t.Fatalf("AcquireClaimWithReport B: %v", err)
	}
	if len(repB.IntentCollisions) != 1 {
		t.Fatalf("expected 1 intent collision for B, got %+v", repB.IntentCollisions)
	}
	if repB.IntentCollisions[0].OtherAgentID != idA {
		t.Fatalf("OtherAgentID = %q, want %q", repB.IntentCollisions[0].OtherAgentID, idA)
	}
	if repB.IntentCollisions[0].CosineSim < DefaultIntentCollisionThreshold {
		t.Fatalf("CosineSim = %.4f, want >= %.2f", repB.IntentCollisions[0].CosineSim, DefaultIntentCollisionThreshold)
	}

	// Agent C proposes an unrelated helper in another file -> zero collisions.
	repC, err := c.AcquireClaimWithReport(idC, ClaimRequest{
		EntityKey: "decl:function_declaration::VacuumCheckpoint:0",
		File:      "pkg/storage/vacuum.go",
		Mode:      ClaimBodyEdit,
		Intent:    "SQLite WAL B-tree page compaction and vacuum checkpoint scheduler",
	})
	if err != nil {
		t.Fatalf("AcquireClaimWithReport C: %v", err)
	}
	if len(repC.IntentCollisions) != 0 {
		t.Fatalf("expected 0 collisions for unrelated intent C, got %+v", repC.IntentCollisions)
	}
}

func TestIntentTQ_RejectsMalformedPayloadAndGuardsNaN(t *testing.T) {
	c := newTestCoordinator(t)
	id, _ := c.RegisterAgent(AgentInfo{Name: "bad-tq", Workspace: "graft", Host: "test"})
	entityKey := "decl:function_declaration::CorruptTQ:0"

	if _, err := c.AcquireClaimWithReport(id, ClaimRequest{
		EntityKey: entityKey,
		File:      "corrupt.go",
		Mode:      ClaimBodyEdit,
		IntentTQ:  []byte("not-a-valid-matryoshka-payload"),
	}); err == nil {
		t.Fatal("expected error rejecting malformed IntentTQ payload")
	}
	if cl, err := c.LoadClaim(entityKey); err != nil || cl != nil {
		t.Fatalf("malformed IntentTQ must not persist claim, got (%+v, %v)", cl, err)
	}

	// NaN / Inf guards.
	if got := clampCosineSim(float32(math.NaN())); got != 0 {
		t.Fatalf("clampCosineSim(NaN) = %v, want 0", got)
	}
	if got := clampCosineSim(float32(math.Inf(1))); got != 0 {
		t.Fatalf("clampCosineSim(+Inf) = %v, want 0", got)
	}
	if got := clampCosineSim(float32(math.Inf(-1))); got != 0 {
		t.Fatalf("clampCosineSim(-Inf) = %v, want 0", got)
	}
	if normalizeFloat32L2([]float32{float32(math.NaN()), 1.0}) {
		t.Fatal("normalizeFloat32L2 should reject NaN vector")
	}
	if normalizeFloat32L2([]float32{float32(math.Inf(1)), 1.0}) {
		t.Fatal("normalizeFloat32L2 should reject Inf vector")
	}
	if normalizeFloat32L2([]float32{0, 0, 0}) {
		t.Fatal("normalizeFloat32L2 should reject zero vector")
	}
}
