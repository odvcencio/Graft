package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/odvcencio/graft/pkg/coord"
	"github.com/odvcencio/graft/pkg/entity"
	"github.com/odvcencio/graft/pkg/repo"
)

func initCoordClaimV4TestRepo(t *testing.T, files map[string]string) (*repo.Repo, *coord.Coordinator, string) {
	t.Helper()
	dir := t.TempDir()
	r, err := repo.Init(dir)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}

	paths := make([]string, 0, len(files))
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("MkdirAll %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile %s: %v", rel, err)
		}
		paths = append(paths, rel)
	}
	if len(paths) > 0 {
		if err := r.Add(paths); err != nil {
			t.Fatalf("r.Add: %v", err)
		}
		if _, err := r.Commit("initial", "tester"); err != nil {
			t.Fatalf("r.Commit: %v", err)
		}
	}

	return r, coord.New(r, coord.DefaultConfig), dir
}

func runCoordClaimCmd(args ...string) (string, error) {
	var out bytes.Buffer
	cmd := newCoordCmd()
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestCoordClaimBodyEditAndIntentCollisionRadar(t *testing.T) {
	_, c, dir := initCoordClaimV4TestRepo(t, map[string]string{
		"pkg/auth/retry.go": `package auth

func RetryHTTPWithBackoff(url string) error {
	return nil
}
`,
		"pkg/netutil/backoff.go": `package netutil

func BackoffHTTPRequest(url string) error {
	return nil
}
`,
	})

	idA, err := c.RegisterAgent(coord.AgentInfo{Name: "agent-a", Workspace: "graft", Host: "test"})
	if err != nil {
		t.Fatalf("RegisterAgent A: %v", err)
	}
	idB, err := c.RegisterAgent(coord.AgentInfo{Name: "agent-b", Workspace: "graft", Host: "test"})
	if err != nil {
		t.Fatalf("RegisterAgent B: %v", err)
	}

	restore := chdirForTest(t, dir)
	defer restore()

	// 1. Agent A acquires a body_edit claim with --intent and auto-resolved signature hash.
	t.Setenv("GRAFT_COORD_AGENT_ID", idA)
	rawA, err := runCoordClaimCmd(
		"--json", "claim", "decl:function_declaration::RetryHTTPWithBackoff:0",
		"--file", "pkg/auth/retry.go",
		"--mode", "body_edit",
		"--intent", "HTTP client retry helper with exponential backoff jitter and context cancellation",
	)
	if err != nil {
		t.Fatalf("coord claim A: %v\nraw: %s", err, rawA)
	}
	var resA JSONCoordClaimOutput
	if err := json.Unmarshal([]byte(rawA), &resA); err != nil {
		t.Fatalf("json.Unmarshal A: %v\nraw: %s", err, rawA)
	}
	wantSigA := entity.ComputeSignatureHash("func RetryHTTPWithBackoff(url string) error")
	if resA.SchemaVersion != JSONSchemaVersion {
		t.Fatalf("schemaVersion = %d, want %d", resA.SchemaVersion, JSONSchemaVersion)
	}
	if resA.Status != "claimed" || resA.Mode != coord.ClaimBodyEdit {
		t.Fatalf("unexpected status/mode: %+v", resA)
	}
	if !resA.SignatureInvariant {
		t.Fatalf("expected signature_invariant=true for body_edit, got %+v", resA)
	}
	if resA.ExpectedSignatureHash != wantSigA {
		t.Fatalf("expected_signature_hash = %q, want %q", resA.ExpectedSignatureHash, wantSigA)
	}
	if len(resA.IntentCollisions) != 0 {
		t.Fatalf("expected 0 intent collisions for first agent, got %+v", resA.IntentCollisions)
	}

	// Explicit --expected-sig-hash overrides auto-resolution.
	rawExplicit, err := runCoordClaimCmd(
		"--json", "claim", "decl:function_declaration::ExplicitHelper:0",
		"--file", "pkg/auth/explicit.go",
		"--mode", "body_edit",
		"--expected-sig-hash", "sig-pinned-v1",
	)
	if err != nil {
		t.Fatalf("coord claim explicit sig: %v\nraw: %s", err, rawExplicit)
	}
	var resExplicit JSONCoordClaimOutput
	if err := json.Unmarshal([]byte(rawExplicit), &resExplicit); err != nil {
		t.Fatalf("json.Unmarshal explicit: %v", err)
	}
	if !resExplicit.SignatureInvariant || resExplicit.ExpectedSignatureHash != "sig-pinned-v1" {
		t.Fatalf("unexpected explicit body_edit result: %+v", resExplicit)
	}

	// 2. Agent B claims a different entity in a different file with a semantically overlapping --intent.
	t.Setenv("GRAFT_COORD_AGENT_ID", idB)
	rawB, err := runCoordClaimCmd(
		"--json", "claim", "decl:function_declaration::BackoffHTTPRequest:0",
		"--file", "pkg/netutil/backoff.go",
		"--mode", "body_edit",
		"--intent", "exponential backoff HTTP client retry helper with jitter and context cancellation",
	)
	if err != nil {
		t.Fatalf("coord claim B: %v\nraw: %s", err, rawB)
	}
	var resB JSONCoordClaimOutput
	if err := json.Unmarshal([]byte(rawB), &resB); err != nil {
		t.Fatalf("json.Unmarshal B: %v\nraw: %s", err, rawB)
	}
	if !resB.SignatureInvariant {
		t.Fatalf("expected signature_invariant=true for B, got %+v", resB)
	}
	if len(resB.IntentCollisions) != 1 {
		t.Fatalf("expected 1 intent collision for B, got %+v", resB.IntentCollisions)
	}
	col := resB.IntentCollisions[0]
	if col.OtherAgentID != idA || col.OtherAgentName != "agent-a" || col.OtherFile != "pkg/auth/retry.go" {
		t.Fatalf("unexpected intent collision metadata: %+v", col)
	}
	if col.CosineSim < coord.DefaultIntentCollisionThreshold {
		t.Fatalf("cosine_sim = %.4f, want >= %.2f", col.CosineSim, coord.DefaultIntentCollisionThreshold)
	}
	if resB.PolicyDecision == nil || resB.PolicyDecision.Action != "Advisory" || resB.PolicyDecision.Code != "intent_collision" {
		t.Fatalf("expected Advisory intent_collision policy decision, got %+v", resB.PolicyDecision)
	}

	// 3. Human-readable output surfaces intent collisions clearly.
	humanB, err := runCoordClaimCmd(
		"claim", "decl:function_declaration::BackoffHTTPRequest:0",
		"--file", "pkg/netutil/backoff.go",
		"--mode", "body_edit",
		"--intent", "exponential backoff HTTP client retry helper with jitter and context cancellation",
	)
	if err != nil {
		t.Fatalf("coord claim human B: %v\nraw: %s", err, humanB)
	}
	for _, wantSub := range []string{"Claimed:", "Signature invariant: true", "Intent collisions (1):", "agent=agent-a", "file=pkg/auth/retry.go", "similarity="} {
		if !strings.Contains(humanB, wantSub) {
			t.Fatalf("human output missing %q:\n%s", wantSub, humanB)
		}
	}

	// 4. Unknown --mode fails validation cleanly.
	if _, err := runCoordClaimCmd("claim", "decl:function_declaration::Bad:0", "--mode", "bogus"); err == nil {
		t.Fatal("expected error for invalid --mode bogus")
	}
}

func TestCoordClaimSignatureEditDetectsCallerBodyEdit(t *testing.T) {
	_, c, dir := initCoordClaimV4TestRepo(t, map[string]string{
		"auth/token.go": `package auth

func FormatToken(user string) string {
	return "tok:" + user
}
`,
		"api/handler.go": `package api

import "example.com/auth"

func HandleLogin(user string) string {
	return auth.FormatToken(user)
}
`,
	})

	idCaller, err := c.RegisterAgent(coord.AgentInfo{Name: "caller-agent", Workspace: "graft", Host: "test"})
	if err != nil {
		t.Fatalf("RegisterAgent caller: %v", err)
	}
	idSig, err := c.RegisterAgent(coord.AgentInfo{Name: "sig-agent", Workspace: "graft", Host: "test"})
	if err != nil {
		t.Fatalf("RegisterAgent sig: %v", err)
	}

	// Caller agent holds an active body_edit claim on HandleLogin (1-hop caller of FormatToken).
	if err := c.AcquireClaim(idCaller, coord.ClaimRequest{
		EntityKey: "decl:function_declaration::HandleLogin:0",
		File:      "api/handler.go",
		Mode:      coord.ClaimBodyEdit,
	}); err != nil {
		t.Fatalf("AcquireClaim caller body_edit: %v", err)
	}

	restore := chdirForTest(t, dir)
	defer restore()

	// 1. Default advisory mode: signature_edit succeeds and surfaces AffectedCallerClaims + Advisory policy decision.
	t.Setenv("GRAFT_COORD_AGENT_ID", idSig)
	rawSig, err := runCoordClaimCmd(
		"--json", "claim", "decl:function_declaration::FormatToken:0",
		"--file", "auth/token.go",
		"--mode", "signature_edit",
	)
	if err != nil {
		t.Fatalf("coord claim signature_edit advisory: %v\nraw: %s", err, rawSig)
	}
	var resSig JSONCoordClaimOutput
	if err := json.Unmarshal([]byte(rawSig), &resSig); err != nil {
		t.Fatalf("json.Unmarshal signature_edit: %v\nraw: %s", err, rawSig)
	}
	if resSig.Status != "claimed" || resSig.Mode != coord.ClaimSignatureEdit || resSig.SignatureInvariant {
		t.Fatalf("unexpected signature_edit result: %+v", resSig)
	}
	if len(resSig.AffectedCallerClaims) != 1 {
		t.Fatalf("expected 1 affected caller claim, got %+v", resSig.AffectedCallerClaims)
	}
	caller := resSig.AffectedCallerClaims[0]
	if caller.AgentID != idCaller || caller.AgentName != "caller-agent" || caller.ClaimMode != coord.ClaimBodyEdit || caller.CallerFile != "api/handler.go" {
		t.Fatalf("unexpected affected caller claim: %+v", caller)
	}
	if resSig.PolicyDecision == nil || resSig.PolicyDecision.Action != "Advisory" || resSig.PolicyDecision.Code != "signature_caller_impact" {
		t.Fatalf("expected Advisory signature_caller_impact decision, got %+v", resSig.PolicyDecision)
	}

	// Human output surfaces affected caller claims clearly.
	humanSig, err := runCoordClaimCmd(
		"claim", "decl:function_declaration::FormatToken:0",
		"--file", "auth/token.go",
		"--mode", "signature_edit",
	)
	if err != nil {
		t.Fatalf("coord claim signature_edit human: %v\nraw: %s", err, humanSig)
	}
	for _, wantSub := range []string{"Affected caller claims (1):", "agent=caller-agent", "mode=body_edit", "api/handler.go", "Policy: Advisory (signature_caller_impact)"} {
		if !strings.Contains(humanSig, wantSub) {
			t.Fatalf("human signature_edit output missing %q:\n%s", wantSub, humanSig)
		}
	}

	// 2. Under soft_block policy, signature_edit is blocked and emits structured JSON policy_decision.
	if err := c.ReleaseClaim(coord.EntityKeyHash("decl:function_declaration::FormatToken:0")); err != nil {
		t.Fatalf("ReleaseClaim: %v", err)
	}
	if err := c.WriteRepoConfig(&coord.RepoCoordConfig{ConflictMode: "soft_block"}); err != nil {
		t.Fatalf("WriteRepoConfig soft_block: %v", err)
	}
	rawBlocked, err := runCoordClaimCmd(
		"--json", "claim", "decl:function_declaration::FormatToken:0",
		"--file", "auth/token.go",
		"--mode", "signature_edit",
	)
	if err == nil {
		t.Fatalf("expected soft_block error on signature_edit, got success:\n%s", rawBlocked)
	}
	var conflict *coord.ClaimConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected *coord.ClaimConflictError, got %T: %v", err, err)
	}
	var resBlocked JSONCoordClaimOutput
	if uErr := json.Unmarshal([]byte(rawBlocked), &resBlocked); uErr != nil {
		t.Fatalf("json.Unmarshal blocked: %v\nraw: %s", uErr, rawBlocked)
	}
	if resBlocked.Status != "blocked" || resBlocked.PolicyDecision == nil || resBlocked.PolicyDecision.Action != "SoftBlock" || resBlocked.PolicyDecision.Code != "signature_caller_impact" || !resBlocked.PolicyDecision.RequireForce {
		t.Fatalf("unexpected blocked signature_edit JSON: %+v", resBlocked)
	}
}

func TestMCPCoordClaimV4EndToEnd(t *testing.T) {
	// 1. Verify graft_coord_claim schema includes mode, intent, and expected_signature_hash.
	var claimTool *mcpTool
	for _, tool := range mcpToolDefs() {
		if tool.Name == "graft_coord_claim" {
			tc := tool
			claimTool = &tc
			break
		}
	}
	if claimTool == nil {
		t.Fatal("graft_coord_claim missing from mcpToolDefs()")
	}
	props, ok := claimTool.InputSchema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("graft_coord_claim properties wrong type: %#v", claimTool.InputSchema["properties"])
	}
	for _, field := range []string{"entity_key", "file", "mode", "intent", "expected_signature_hash"} {
		if _, exists := props[field]; !exists {
			t.Fatalf("graft_coord_claim schema missing property %q: %#v", field, props)
		}
	}

	_, c, dir := initCoordClaimV4TestRepo(t, map[string]string{
		"pkg/auth/retry.go": `package auth

func RetryHTTPWithBackoff(url string) error {
	return nil
}
`,
		"pkg/netutil/backoff.go": `package netutil

func BackoffHTTPRequest(url string) error {
	return nil
}
`,
		"auth/token.go": `package auth

func FormatToken(user string) string {
	return "tok:" + user
}
`,
		"api/handler.go": `package api

import "example.com/auth"

func HandleLogin(user string) string {
	return auth.FormatToken(user)
}
`,
	})

	idA, err := c.RegisterAgent(coord.AgentInfo{Name: "mcp-a", Workspace: "graft", Host: "test"})
	if err != nil {
		t.Fatalf("RegisterAgent A: %v", err)
	}
	idB, err := c.RegisterAgent(coord.AgentInfo{Name: "mcp-b", Workspace: "graft", Host: "test"})
	if err != nil {
		t.Fatalf("RegisterAgent B: %v", err)
	}

	restore := chdirForTest(t, dir)
	defer restore()

	// 2. Agent A claims body_edit with intent via MCP.
	t.Setenv("GRAFT_COORD_AGENT_ID", idA)
	resAAny, err := mcpDispatchAll(false, "graft_coord_claim", map[string]any{
		"entity_key": "decl:function_declaration::RetryHTTPWithBackoff:0",
		"file":       "pkg/auth/retry.go",
		"mode":       "body_edit",
		"intent":     "HTTP client retry helper with exponential backoff jitter and context cancellation",
	})
	if err != nil {
		t.Fatalf("mcp graft_coord_claim A: %v", err)
	}
	resA, ok := resAAny.(JSONCoordClaimOutput)
	if !ok {
		t.Fatalf("result type = %T, want JSONCoordClaimOutput", resAAny)
	}
	wantSigA := entity.ComputeSignatureHash("func RetryHTTPWithBackoff(url string) error")
	if resA.SchemaVersion != JSONSchemaVersion || resA.Status != "claimed" || resA.Mode != coord.ClaimBodyEdit {
		t.Fatalf("unexpected MCP claim A: %+v", resA)
	}
	if !resA.SignatureInvariant || resA.ExpectedSignatureHash != wantSigA {
		t.Fatalf("unexpected MCP body_edit invariance A: %+v", resA)
	}

	// Agent A also claims HandleLogin in body_edit with explicit expected_signature_hash.
	resCallerAny, err := mcpDispatchAll(false, "graft_coord_claim", map[string]any{
		"entity_key":              "decl:function_declaration::HandleLogin:0",
		"file":                    "api/handler.go",
		"mode":                    "body_edit",
		"expected_signature_hash": "custom-sig-hash",
	})
	if err != nil {
		t.Fatalf("mcp graft_coord_claim caller: %v", err)
	}
	resCaller := resCallerAny.(JSONCoordClaimOutput)
	if !resCaller.SignatureInvariant || resCaller.ExpectedSignatureHash != "custom-sig-hash" {
		t.Fatalf("unexpected MCP explicit hash result: %+v", resCaller)
	}

	// 3. Agent B claims body_edit with overlapping intent via MCP -> catches intent collision.
	t.Setenv("GRAFT_COORD_AGENT_ID", idB)
	resBAny, err := mcpDispatchAll(false, "graft_coord_claim", map[string]any{
		"entity_key": "decl:function_declaration::BackoffHTTPRequest:0",
		"file":       "pkg/netutil/backoff.go",
		"mode":       "body_edit",
		"intent":     "exponential backoff HTTP client retry helper with jitter and context cancellation",
	})
	if err != nil {
		t.Fatalf("mcp graft_coord_claim B: %v", err)
	}
	resB := resBAny.(JSONCoordClaimOutput)
	if !resB.SignatureInvariant || len(resB.IntentCollisions) != 1 || resB.IntentCollisions[0].OtherAgentID != idA {
		t.Fatalf("expected MCP intent collision with A, got %+v", resB)
	}
	if resB.PolicyDecision == nil || resB.PolicyDecision.Code != "intent_collision" {
		t.Fatalf("expected intent_collision policy decision, got %+v", resB.PolicyDecision)
	}

	// 4. Agent B claims FormatToken in signature_edit via MCP -> detects HandleLogin caller body_edit.
	resSigAny, err := mcpDispatchAll(false, "graft_coord_claim", map[string]any{
		"entity_key": "decl:function_declaration::FormatToken:0",
		"file":       "auth/token.go",
		"mode":       "signature_edit",
	})
	if err != nil {
		t.Fatalf("mcp graft_coord_claim signature_edit: %v", err)
	}
	resSig := resSigAny.(JSONCoordClaimOutput)
	if resSig.Mode != coord.ClaimSignatureEdit || resSig.SignatureInvariant {
		t.Fatalf("unexpected MCP signature_edit result: %+v", resSig)
	}
	if len(resSig.AffectedCallerClaims) != 1 || resSig.AffectedCallerClaims[0].AgentID != idA || resSig.AffectedCallerClaims[0].ClaimMode != coord.ClaimBodyEdit {
		t.Fatalf("expected affected caller claim from A, got %+v", resSig.AffectedCallerClaims)
	}
	if resSig.PolicyDecision == nil || resSig.PolicyDecision.Action != "Advisory" || resSig.PolicyDecision.Code != "signature_caller_impact" {
		t.Fatalf("expected Advisory signature_caller_impact decision, got %+v", resSig.PolicyDecision)
	}

	// Verify JSON serialization preserves required keys.
	encoded, err := json.Marshal(resSig)
	if err != nil {
		t.Fatalf("json.Marshal resSig: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("json.Unmarshal resSig map: %v", err)
	}
	for _, key := range []string{"status", "entity_key", "mode", "signature_invariant", "intent_collisions", "affected_caller_claims"} {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("serialized MCP response missing key %q: %s", key, string(encoded))
		}
	}

	// 5. Under hard_block, MCP signature_edit returns ClaimConflictError with HardBlock decision.
	if err := c.ReleaseClaim(coord.EntityKeyHash("decl:function_declaration::FormatToken:0")); err != nil {
		t.Fatalf("ReleaseClaim: %v", err)
	}
	if err := c.WriteRepoConfig(&coord.RepoCoordConfig{ConflictMode: "hard_block"}); err != nil {
		t.Fatalf("WriteRepoConfig hard_block: %v", err)
	}
	_, err = mcpDispatchAll(false, "graft_coord_claim", map[string]any{
		"entity_key": "decl:function_declaration::FormatToken:0",
		"file":       "auth/token.go",
		"mode":       "signature_edit",
	})
	var conflict *coord.ClaimConflictError
	if !errors.As(err, &conflict) || conflict.Decision == nil || conflict.Decision.Action != "HardBlock" || conflict.Decision.Code != "signature_caller_impact" {
		t.Fatalf("expected HardBlock signature_caller_impact error, got: %v", err)
	}

	// 6. Invalid mode rejected by MCP.
	if _, err := mcpDispatchAll(false, "graft_coord_claim", map[string]any{
		"entity_key": "decl:function_declaration::InvalidMode:0",
		"mode":       "nope",
	}); err == nil {
		t.Fatal("expected error for invalid MCP mode")
	}
}
