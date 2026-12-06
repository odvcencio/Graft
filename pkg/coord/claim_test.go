package coord

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/odvcencio/graft/pkg/entity"
)

func TestAcquireAndListClaims(t *testing.T) {
	c := newTestCoordinator(t)
	id, _ := c.RegisterAgent(AgentInfo{Name: "claimer", Workspace: "graft", Host: "test"})

	err := c.AcquireClaim(id, ClaimRequest{
		EntityKey: "decl:function_definition::DiffFiles:func DiffFiles():0",
		File:      "pkg/diff/diff.go",
		Mode:      ClaimEditing,
	})
	if err != nil {
		t.Fatalf("AcquireClaim: %v", err)
	}

	claims, err := c.ListClaims()
	if err != nil {
		t.Fatalf("ListClaims: %v", err)
	}
	if len(claims) != 1 {
		t.Fatalf("expected 1 claim, got %d", len(claims))
	}
	if claims[0].AgentName != "claimer" {
		t.Errorf("claim agent = %q, want claimer", claims[0].AgentName)
	}
}

func TestAcquireClaimConflict(t *testing.T) {
	c := newTestCoordinator(t)

	id1, _ := c.RegisterAgent(AgentInfo{Name: "agent-1", Workspace: "graft", Host: "test"})
	id2, _ := c.RegisterAgent(AgentInfo{Name: "agent-2", Workspace: "graft", Host: "test"})

	req := ClaimRequest{
		EntityKey: "decl:function_definition::Merge:func Merge():0",
		File:      "pkg/merge/merge.go",
		Mode:      ClaimEditing,
	}

	if err := c.AcquireClaim(id1, req); err != nil {
		t.Fatalf("first claim: %v", err)
	}

	err := c.AcquireClaim(id2, req)
	if err == nil {
		t.Fatal("expected conflict error on second claim")
	}
	conflict, ok := err.(*ClaimConflictError)
	if !ok {
		t.Fatalf("expected ClaimConflictError, got %T: %v", err, err)
	}
	if conflict.HeldBy != "agent-1" {
		t.Errorf("conflict held by %q, want agent-1", conflict.HeldBy)
	}
}

func TestReleaseClaim(t *testing.T) {
	c := newTestCoordinator(t)
	id, _ := c.RegisterAgent(AgentInfo{Name: "releaser", Workspace: "graft", Host: "test"})

	req := ClaimRequest{
		EntityKey: "decl:function_definition::Foo:func Foo():0",
		File:      "foo.go",
		Mode:      ClaimEditing,
	}
	if err := c.AcquireClaim(id, req); err != nil {
		t.Fatalf("AcquireClaim: %v", err)
	}

	keyHash := EntityKeyHash(req.EntityKey)
	if err := c.ReleaseClaim(keyHash); err != nil {
		t.Fatalf("ReleaseClaim: %v", err)
	}

	claims, _ := c.ListClaims()
	if len(claims) != 0 {
		t.Fatalf("expected 0 claims after release, got %d", len(claims))
	}
}

func TestTransferClaim(t *testing.T) {
	c := newTestCoordinator(t)
	id1, _ := c.RegisterAgent(AgentInfo{Name: "owner", Workspace: "graft", Host: "test"})
	id2, _ := c.RegisterAgent(AgentInfo{Name: "receiver", Workspace: "graft", Host: "test"})

	entityKey := "decl:function_definition::Transfer:func Transfer():0"
	if err := c.AcquireClaim(id1, ClaimRequest{EntityKey: entityKey, File: "t.go", Mode: ClaimEditing}); err != nil {
		t.Fatalf("AcquireClaim: %v", err)
	}

	keyHash := EntityKeyHash(entityKey)
	if err := c.TransferClaim(keyHash, id1, id2); err != nil {
		t.Fatalf("TransferClaim: %v", err)
	}

	claims, _ := c.ListClaims()
	if len(claims) != 1 {
		t.Fatalf("expected 1 claim, got %d", len(claims))
	}
	if claims[0].Agent != id2 {
		t.Errorf("claim agent = %s, want %s", claims[0].Agent, id2)
	}
}

func TestTransferClaim_WrongOwner(t *testing.T) {
	c := newTestCoordinator(t)
	id1, _ := c.RegisterAgent(AgentInfo{Name: "owner", Workspace: "graft", Host: "test"})
	id2, _ := c.RegisterAgent(AgentInfo{Name: "other", Workspace: "graft", Host: "test"})

	entityKey := "decl:function_definition::Owned:func Owned():0"
	c.AcquireClaim(id1, ClaimRequest{EntityKey: entityKey, File: "o.go", Mode: ClaimEditing})

	keyHash := EntityKeyHash(entityKey)
	err := c.TransferClaim(keyHash, id2, id1) // id2 doesn't own it
	if err == nil {
		t.Fatal("expected error transferring claim not owned by caller")
	}
}

func TestForceAcquireClaimTransfersOwnership(t *testing.T) {
	c := newTestCoordinator(t)
	id1, _ := c.RegisterAgent(AgentInfo{Name: "owner", Workspace: "graft", Host: "test"})
	id2, _ := c.RegisterAgent(AgentInfo{Name: "forcer", Workspace: "graft", Host: "test"})

	req := ClaimRequest{
		EntityKey: "decl:function_definition::Forced:func Forced():0",
		File:      "forced.go",
		Mode:      ClaimEditing,
	}
	if err := c.AcquireClaim(id1, req); err != nil {
		t.Fatalf("AcquireClaim owner: %v", err)
	}

	result, err := c.ForceAcquireClaim(id2, req, id1)
	if err != nil {
		t.Fatalf("ForceAcquireClaim: %v", err)
	}
	if result == nil || !result.Transferred {
		t.Fatal("expected transferred force claim result")
	}
	if result.PreviousAgentID != id1 {
		t.Fatalf("PreviousAgentID = %q, want %q", result.PreviousAgentID, id1)
	}
	if result.PreviousAgentName != "owner" {
		t.Fatalf("PreviousAgentName = %q, want owner", result.PreviousAgentName)
	}

	claim, err := c.LoadClaim(req.EntityKey)
	if err != nil {
		t.Fatalf("LoadClaim: %v", err)
	}
	if claim == nil {
		t.Fatal("expected active claim after force acquire")
	}
	if claim.Agent != id2 {
		t.Fatalf("claim.Agent = %q, want %q", claim.Agent, id2)
	}
	if claim.AgentName != "forcer" {
		t.Fatalf("claim.AgentName = %q, want forcer", claim.AgentName)
	}
}

func TestForceAcquireClaimMismatchReturnsConflict(t *testing.T) {
	c := newTestCoordinator(t)
	id1, _ := c.RegisterAgent(AgentInfo{Name: "owner", Workspace: "graft", Host: "test"})
	id2, _ := c.RegisterAgent(AgentInfo{Name: "forcer", Workspace: "graft", Host: "test"})

	req := ClaimRequest{
		EntityKey: "decl:function_definition::Mismatch:func Mismatch():0",
		File:      "mismatch.go",
		Mode:      ClaimEditing,
	}
	if err := c.AcquireClaim(id1, req); err != nil {
		t.Fatalf("AcquireClaim owner: %v", err)
	}

	_, err := c.ForceAcquireClaim(id2, req, "someone-else")
	conflict, ok := err.(*ClaimConflictError)
	if !ok {
		t.Fatalf("expected ClaimConflictError, got %T: %v", err, err)
	}
	if conflict.HeldByID != id1 {
		t.Fatalf("HeldByID = %q, want %q", conflict.HeldByID, id1)
	}
	if conflict.Decision == nil {
		t.Fatal("expected decision on mismatch conflict")
	}
}

func TestWatchingClaimDoesNotBlock(t *testing.T) {
	c := newTestCoordinator(t)
	id1, _ := c.RegisterAgent(AgentInfo{Name: "watcher", Workspace: "graft", Host: "test"})
	id2, _ := c.RegisterAgent(AgentInfo{Name: "editor", Workspace: "graft", Host: "test"})

	entityKey := "decl:function_definition::Bar:func Bar():0"

	// Watching claim
	if err := c.AcquireClaim(id1, ClaimRequest{EntityKey: entityKey, File: "bar.go", Mode: ClaimWatching}); err != nil {
		t.Fatalf("watch claim: %v", err)
	}

	// Editing claim should succeed (watching doesn't block)
	if err := c.AcquireClaim(id2, ClaimRequest{EntityKey: entityKey, File: "bar.go", Mode: ClaimEditing}); err != nil {
		t.Fatalf("edit claim should not be blocked by watcher: %v", err)
	}
}

func TestMultipleAgentsWatchSameEntity(t *testing.T) {
	c := newTestCoordinator(t)
	id1, _ := c.RegisterAgent(AgentInfo{Name: "watcher-1", Workspace: "graft", Host: "test"})
	id2, _ := c.RegisterAgent(AgentInfo{Name: "watcher-2", Workspace: "graft", Host: "test"})

	entityKey := "decl:function_definition::Baz:func Baz():0"

	// First agent watches
	if err := c.AcquireClaim(id1, ClaimRequest{EntityKey: entityKey, File: "baz.go", Mode: ClaimWatching}); err != nil {
		t.Fatalf("first watch: %v", err)
	}

	// Second agent watches same entity
	if err := c.AcquireClaim(id2, ClaimRequest{EntityKey: entityKey, File: "baz.go", Mode: ClaimWatching}); err != nil {
		t.Fatalf("second watch: %v", err)
	}

	// Both watches should persist
	watches, err := c.ListWatches()
	if err != nil {
		t.Fatalf("ListWatches: %v", err)
	}
	if len(watches) != 2 {
		t.Fatalf("expected 2 watches, got %d", len(watches))
	}

	// Verify both agents are represented
	agents := map[string]bool{}
	for _, w := range watches {
		agents[w.Agent] = true
	}
	if !agents[id1] {
		t.Error("missing watch for watcher-1")
	}
	if !agents[id2] {
		t.Error("missing watch for watcher-2")
	}

	// Release one watch -- other should remain
	if err := c.ReleaseWatch(EntityKeyHash(entityKey), id1); err != nil {
		t.Fatalf("ReleaseWatch: %v", err)
	}
	watches, _ = c.ListWatches()
	if len(watches) != 1 {
		t.Fatalf("expected 1 watch after release, got %d", len(watches))
	}
	if watches[0].Agent != id2 {
		t.Errorf("remaining watch agent = %q, want %q", watches[0].Agent, id2)
	}
}

func TestClaimsForFile(t *testing.T) {
	c := newTestCoordinator(t)
	id, _ := c.RegisterAgent(AgentInfo{Name: "filer", Workspace: "graft", Host: "test"})

	c.AcquireClaim(id, ClaimRequest{EntityKey: "decl:function_definition::A:func A():0", File: "a.go", Mode: ClaimEditing})
	c.AcquireClaim(id, ClaimRequest{EntityKey: "decl:function_definition::B:func B():0", File: "b.go", Mode: ClaimEditing})

	claims, err := c.ClaimsForFile("a.go")
	if err != nil {
		t.Fatalf("ClaimsForFile: %v", err)
	}
	if len(claims) != 1 {
		t.Fatalf("expected 1 claim for a.go, got %d", len(claims))
	}
	if claims[0].File != "a.go" {
		t.Errorf("claim file = %q, want a.go", claims[0].File)
	}

	// b.go should also have exactly 1
	claimsB, _ := c.ClaimsForFile("b.go")
	if len(claimsB) != 1 {
		t.Fatalf("expected 1 claim for b.go, got %d", len(claimsB))
	}

	// nonexistent file should return 0
	claimsC, _ := c.ClaimsForFile("c.go")
	if len(claimsC) != 0 {
		t.Fatalf("expected 0 claims for c.go, got %d", len(claimsC))
	}
}

func TestAcquireClaim_PublishesFeedEvent(t *testing.T) {
	c := newTestCoordinator(t)
	id, _ := c.RegisterAgent(AgentInfo{Name: "cedar"})
	err := c.AcquireClaim(id, ClaimRequest{
		EntityKey: "decl:func::Foo",
		File:      "pkg/foo.go",
		Mode:      ClaimEditing,
	})
	if err != nil {
		t.Fatal(err)
	}
	events, _ := c.WalkFeed("", 10)
	found := false
	for _, ev := range events {
		if ev.Event == "claim_acquired" {
			found = true
			if ev.Detail["file"] != "pkg/foo.go" {
				t.Errorf("file = %v, want %q", ev.Detail["file"], "pkg/foo.go")
			}
		}
	}
	if !found {
		t.Error("no claim_acquired event found")
	}
}

func TestReleaseClaim_PublishesFeedEvent(t *testing.T) {
	c := newTestCoordinator(t)
	id, _ := c.RegisterAgent(AgentInfo{Name: "cedar"})
	_ = c.AcquireClaim(id, ClaimRequest{
		EntityKey: "decl:func::Foo",
		File:      "pkg/foo.go",
		Mode:      ClaimEditing,
	})
	claims, _ := c.ListClaims()
	if len(claims) == 0 {
		t.Fatal("no claims found")
	}
	err := c.ReleaseClaim(claims[0].EntityKeyHash)
	if err != nil {
		t.Fatal(err)
	}
	events, _ := c.WalkFeed("", 10)
	found := false
	for _, ev := range events {
		if ev.Event == "claim_released" {
			found = true
		}
	}
	if !found {
		t.Error("no claim_released event found")
	}
}

func TestAcquireClaimConcurrentRace(t *testing.T) {
	c := newTestCoordinator(t)
	const numAgents = 10
	entityKey := "decl:function_definition::RaceTarget:func RaceTarget():0"

	// Pre-register all agents to avoid data race on c.AgentID
	agentIDs := make([]string, numAgents)
	agentNames := make([]string, numAgents)
	for i := 0; i < numAgents; i++ {
		name := fmt.Sprintf("agent-%d", i)
		agentNames[i] = name
		id, err := c.RegisterAgent(AgentInfo{Name: name, Workspace: "graft", Host: "test"})
		if err != nil {
			t.Fatalf("RegisterAgent %d: %v", i, err)
		}
		agentIDs[i] = id
	}

	var wg sync.WaitGroup
	wins := make(chan string, numAgents)

	for i := 0; i < numAgents; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			err := c.AcquireClaim(agentIDs[n], ClaimRequest{EntityKey: entityKey, File: "race.go", Mode: ClaimEditing})
			if err == nil {
				wins <- agentNames[n]
			}
		}(i)
	}

	wg.Wait()
	close(wins)

	winners := 0
	for range wins {
		winners++
	}
	// At least one agent should win the claim. Due to the non-CAS nature
	// of AcquireClaim's initial write (UpdateRef, not UpdateRefCAS), in a
	// race condition multiple goroutines may "win" by overwriting. The key
	// property is that the final state is consistent (exactly one owner).
	if winners < 1 {
		t.Fatalf("expected at least 1 winner, got %d", winners)
	}

	// Verify final consistency: exactly one claim with one owner
	claims, err := c.ListClaims()
	if err != nil {
		t.Fatalf("ListClaims: %v", err)
	}
	if len(claims) != 1 {
		t.Fatalf("expected exactly 1 claim in final state, got %d", len(claims))
	}
}

func TestBodyEdit_ConcurrentMutuallyCallingFunctionsAndInvariance(t *testing.T) {
	c := newTestCoordinator(t)

	// Write mutually calling functions into the repo working tree so pkg/codegraph sees real call edges.
	alphaSrc := "package mutual\n\nfunc Alpha(n int) int {\n\tif n <= 0 {\n\t\treturn 0\n\t}\n\treturn Beta(n - 1)\n}\n"
	betaSrc := "package mutual\n\nfunc Beta(n int) int {\n\tif n <= 0 {\n\t\treturn 1\n\t}\n\treturn Alpha(n - 1)\n}\n"
	if err := os.WriteFile(filepath.Join(c.Repo.RootDir, "alpha.go"), []byte(alphaSrc), 0o644); err != nil {
		t.Fatalf("write alpha.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(c.Repo.RootDir, "beta.go"), []byte(betaSrc), 0o644); err != nil {
		t.Fatalf("write beta.go: %v", err)
	}

	id1, err := c.RegisterAgent(AgentInfo{Name: "agent-alpha", Workspace: "graft", Host: "test"})
	if err != nil {
		t.Fatalf("RegisterAgent 1: %v", err)
	}
	id2, err := c.RegisterAgent(AgentInfo{Name: "agent-beta", Workspace: "graft", Host: "test"})
	if err != nil {
		t.Fatalf("RegisterAgent 2: %v", err)
	}

	sigAlpha := entity.ComputeSignatureHash("func Alpha(n int) int")
	sigBeta := entity.ComputeSignatureHash("func Beta(n int) int")

	reqAlpha := ClaimRequest{
		EntityKey:             "decl:function_declaration::Alpha:0",
		File:                  "alpha.go",
		Mode:                  ClaimBodyEdit,
		ExpectedSignatureHash: sigAlpha,
	}
	reqBeta := ClaimRequest{
		EntityKey:             "decl:function_declaration::Beta:0",
		File:                  "beta.go",
		Mode:                  ClaimBodyEdit,
		ExpectedSignatureHash: sigBeta,
	}

	var (
		wg         sync.WaitGroup
		rep1, rep2 *ClaimAcquireReport
		err1, err2 error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		rep1, err1 = c.AcquireClaimWithReport(id1, reqAlpha)
	}()
	go func() {
		defer wg.Done()
		rep2, err2 = c.AcquireClaimWithReport(id2, reqBeta)
	}()
	wg.Wait()

	if err1 != nil {
		t.Fatalf("AcquireClaimWithReport Alpha failed: %v", err1)
	}
	if err2 != nil {
		t.Fatalf("AcquireClaimWithReport Beta failed: %v", err2)
	}
	if rep1.Claim == nil || rep2.Claim == nil {
		t.Fatalf("expected non-nil claims: rep1=%+v rep2=%+v", rep1, rep2)
	}
	if !rep1.Claim.SignatureInvariant || !rep2.Claim.SignatureInvariant {
		t.Fatalf("expected SignatureInvariant=true for body_edit leases: %+v %+v", rep1.Claim, rep2.Claim)
	}
	if len(rep1.AffectedCallerClaims) != 0 || len(rep2.AffectedCallerClaims) != 0 {
		t.Fatalf("body_edit leases should not flag caller impacts: rep1=%+v rep2=%+v", rep1.AffectedCallerClaims, rep2.AffectedCallerClaims)
	}

	// Same-entity contention on a body_edit lease must still block another agent.
	if err := c.AcquireClaim(id2, ClaimRequest{
		EntityKey: reqAlpha.EntityKey,
		File:      reqAlpha.File,
		Mode:      ClaimBodyEdit,
	}); err == nil {
		t.Fatal("expected ClaimConflictError when acquiring body_edit on same entity held by another agent")
	} else if _, ok := err.(*ClaimConflictError); !ok {
		t.Fatalf("expected *ClaimConflictError, got %T: %v", err, err)
	}

	// ValidateBodyEditInvariance passes when signature hash is unchanged.
	if err := ValidateBodyEditInvariance(rep1.Claim, sigAlpha); err != nil {
		t.Fatalf("ValidateBodyEditInvariance unchanged signature: %v", err)
	}

	// ValidateBodyEditInvariance flags illegal contract mutation.
	mutatedSig := entity.ComputeSignatureHash("func Alpha(n int, extra string) (int, error)")
	err = ValidateBodyEditInvariance(rep1.Claim, mutatedSig)
	if err == nil {
		t.Fatal("expected ValidateBodyEditInvariance error on signature mutation")
	}
	if !errors.Is(err, ErrSignatureInvarianceViolation) {
		t.Fatalf("expected ErrSignatureInvarianceViolation, got: %v", err)
	}

	// Missing current signature hash on a pinned body_edit lease is also flagged.
	if err := ValidateBodyEditInvariance(rep1.Claim, ""); !errors.Is(err, ErrSignatureInvarianceViolation) {
		t.Fatalf("expected ErrSignatureInvarianceViolation on empty current hash, got: %v", err)
	}

	// SignatureEdit and legacy Editing leases are allowed to mutate signatures.
	sigEditClaim := &ClaimInfo{
		EntityKey:             reqAlpha.EntityKey,
		File:                  reqAlpha.File,
		Mode:                  ClaimSignatureEdit,
		ExpectedSignatureHash: sigAlpha,
	}
	if err := ValidateBodyEditInvariance(sigEditClaim, mutatedSig); err != nil {
		t.Fatalf("signature_edit lease should not fail body_edit invariance check: %v", err)
	}
}

func TestSignatureEdit_DetectsActiveCallerBodyEditClaims(t *testing.T) {
	c := newTestCoordinator(t)

	// Build a real multi-file call graph in c.Repo.RootDir:
	// HandleLogin (api/handler.go) -> FormatToken (util/helper.go)
	// AuditLogin  (api/audit.go)   -> FormatToken (util/helper.go)
	// Unrelated   (other/u.go)     -> no call to FormatToken
	if err := os.MkdirAll(filepath.Join(c.Repo.RootDir, "util"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(c.Repo.RootDir, "api"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(c.Repo.RootDir, "other"), 0o755); err != nil {
		t.Fatal(err)
	}

	mustWriteFile(t, filepath.Join(c.Repo.RootDir, "util", "helper.go"),
		"package util\n\nfunc FormatToken(raw string) string {\n\treturn raw\n}\n")
	mustWriteFile(t, filepath.Join(c.Repo.RootDir, "api", "handler.go"),
		"package api\n\nimport \"example.com/app/util\"\n\nfunc HandleLogin(raw string) string {\n\treturn util.FormatToken(raw)\n}\n")
	mustWriteFile(t, filepath.Join(c.Repo.RootDir, "api", "audit.go"),
		"package api\n\nimport \"example.com/app/util\"\n\nfunc AuditLogin(raw string) string {\n\treturn util.FormatToken(raw)\n}\n")
	mustWriteFile(t, filepath.Join(c.Repo.RootDir, "other", "u.go"),
		"package other\n\nfunc Unrelated() int {\n\treturn 42\n}\n")

	id1, _ := c.RegisterAgent(AgentInfo{Name: "caller-body-agent", Workspace: "graft", Host: "test"})
	id2, _ := c.RegisterAgent(AgentInfo{Name: "caller-edit-agent", Workspace: "graft", Host: "test"})
	id3, _ := c.RegisterAgent(AgentInfo{Name: "unrelated-agent", Workspace: "graft", Host: "test"})
	id4, _ := c.RegisterAgent(AgentInfo{Name: "sig-editor", Workspace: "graft", Host: "test"})

	// Active body_edit and editing claims on callers + one unrelated entity.
	if err := c.AcquireClaim(id1, ClaimRequest{
		EntityKey: "decl:function_declaration::HandleLogin:0",
		File:      "api/handler.go",
		Mode:      ClaimBodyEdit,
	}); err != nil {
		t.Fatalf("AcquireClaim HandleLogin: %v", err)
	}
	if err := c.AcquireClaim(id2, ClaimRequest{
		EntityKey: "decl:function_declaration::AuditLogin:0",
		File:      "api/audit.go",
		Mode:      ClaimEditing,
	}); err != nil {
		t.Fatalf("AcquireClaim AuditLogin: %v", err)
	}
	if err := c.AcquireClaim(id3, ClaimRequest{
		EntityKey: "decl:function_declaration::Unrelated:0",
		File:      "other/u.go",
		Mode:      ClaimBodyEdit,
	}); err != nil {
		t.Fatalf("AcquireClaim Unrelated: %v", err)
	}

	// Agent 4 acquires a signature_edit lease on FormatToken.
	rep, err := c.AcquireClaimWithReport(id4, ClaimRequest{
		EntityKey: "decl:function_declaration::FormatToken:0",
		File:      "util/helper.go",
		Mode:      ClaimSignatureEdit,
	})
	if err != nil {
		t.Fatalf("AcquireClaimWithReport FormatToken: %v", err)
	}
	if rep.Claim == nil || rep.Claim.Mode != ClaimSignatureEdit {
		t.Fatalf("expected persisted signature_edit claim, got %+v", rep.Claim)
	}
	if len(rep.AffectedCallerClaims) != 2 {
		t.Fatalf("expected 2 affected caller claims, got %d: %+v", len(rep.AffectedCallerClaims), rep.AffectedCallerClaims)
	}

	byAgent := map[string]CallerLeaseImpact{}
	for _, imp := range rep.AffectedCallerClaims {
		byAgent[imp.AgentID] = imp
	}
	if imp, ok := byAgent[id1]; !ok || imp.ClaimMode != ClaimBodyEdit || imp.CallerFile != "api/handler.go" {
		t.Fatalf("missing/invalid HandleLogin body_edit caller impact: %+v", byAgent)
	}
	if imp, ok := byAgent[id2]; !ok || imp.ClaimMode != ClaimEditing || imp.CallerFile != "api/audit.go" {
		t.Fatalf("missing/invalid AuditLogin editing caller impact: %+v", byAgent)
	}
	if _, ok := byAgent[id3]; ok {
		t.Fatalf("unrelated agent should not appear in AffectedCallerClaims: %+v", byAgent)
	}
}

func TestSignatureEdit_UsesPersistedRefIndex(t *testing.T) {
	c := newTestCoordinator(t)

	// Persist a RefIndex without needing source files on disk.
	if err := c.SaveRefIndex(&RefIndex{
		ByCallee: map[string][]RefSite{
			"ComputeScore": {
				{FromEntity: "decl:function_declaration::RankCandidates:0", File: "pkg/rank/rank.go", Line: 42},
			},
		},
		ByEntity: map[string][]string{
			"decl:function_declaration::RankCandidates:0": {"ComputeScore"},
		},
	}); err != nil {
		t.Fatalf("SaveRefIndex: %v", err)
	}

	idCaller, _ := c.RegisterAgent(AgentInfo{Name: "ranker", Workspace: "graft", Host: "test"})
	idSig, _ := c.RegisterAgent(AgentInfo{Name: "scorer", Workspace: "graft", Host: "test"})

	if err := c.AcquireClaim(idCaller, ClaimRequest{
		EntityKey: "decl:function_declaration::RankCandidates:0",
		File:      "pkg/rank/rank.go",
		Mode:      ClaimBodyEdit,
	}); err != nil {
		t.Fatalf("AcquireClaim caller: %v", err)
	}

	rep, err := c.AcquireClaimWithReport(idSig, ClaimRequest{
		EntityKey: "decl:function_declaration::ComputeScore:0",
		File:      "pkg/score/score.go",
		Mode:      ClaimSignatureEdit,
	})
	if err != nil {
		t.Fatalf("AcquireClaimWithReport signature_edit: %v", err)
	}
	if len(rep.AffectedCallerClaims) != 1 {
		t.Fatalf("expected 1 affected caller claim from persisted RefIndex, got %+v", rep.AffectedCallerClaims)
	}
	if rep.AffectedCallerClaims[0].CallerLine != 42 || rep.AffectedCallerClaims[0].AgentName != "ranker" {
		t.Fatalf("unexpected caller impact: %+v", rep.AffectedCallerClaims[0])
	}
}

func TestSignatureEdit_PolicyEnforcedWhenUnclaimedAndSameAgentUpgrade(t *testing.T) {
	setup := func(t *testing.T, conflictMode string) (*Coordinator, string, string) {
		t.Helper()
		c := newTestCoordinator(t)
		c.Config.ConflictMode = conflictMode
		if err := c.SaveRefIndex(&RefIndex{
			ByCallee: map[string][]RefSite{
				"FormatToken": {
					{FromEntity: "decl:function_declaration::HandleLogin:0", File: "api.go", Line: 12},
				},
			},
			ByEntity: map[string][]string{
				"decl:function_declaration::HandleLogin:0": {"FormatToken"},
			},
		}); err != nil {
			t.Fatalf("SaveRefIndex: %v", err)
		}
		idCaller, _ := c.RegisterAgent(AgentInfo{Name: "caller-agent", Workspace: "graft", Host: "test"})
		idSig, _ := c.RegisterAgent(AgentInfo{Name: "sig-agent", Workspace: "graft", Host: "test"})
		if err := c.AcquireClaim(idCaller, ClaimRequest{
			EntityKey: "decl:function_declaration::HandleLogin:0",
			File:      "api.go",
			Mode:      ClaimBodyEdit,
		}); err != nil {
			t.Fatalf("AcquireClaim caller: %v", err)
		}
		return c, idCaller, idSig
	}

	// 1. Unclaimed target under hard_block -> blocked, claim NOT persisted.
	t.Run("unclaimed hard_block", func(t *testing.T) {
		c, _, idSig := setup(t, "hard_block")
		targetKey := "decl:function_declaration::FormatToken:0"
		_, err := c.AcquireClaimWithReport(idSig, ClaimRequest{
			EntityKey: targetKey,
			File:      "util.go",
			Mode:      ClaimSignatureEdit,
		})
		conflict, ok := err.(*ClaimConflictError)
		if !ok {
			t.Fatalf("expected *ClaimConflictError, got %T: %v", err, err)
		}
		if conflict.Decision == nil || conflict.Decision.Action != "HardBlock" || conflict.Decision.Code != "signature_caller_impact" {
			t.Fatalf("unexpected decision: %+v", conflict.Decision)
		}
		if cl, _ := c.LoadClaim(targetKey); cl != nil {
			t.Fatalf("blocked signature_edit must not persist claim, got %+v", cl)
		}
	})

	// 2. Unclaimed target under soft_block -> blocked with RequireForce=true, claim NOT persisted.
	t.Run("unclaimed soft_block", func(t *testing.T) {
		c, _, idSig := setup(t, "soft_block")
		targetKey := "decl:function_declaration::FormatToken:0"
		_, err := c.AcquireClaimWithReport(idSig, ClaimRequest{
			EntityKey: targetKey,
			File:      "util.go",
			Mode:      ClaimSignatureEdit,
		})
		conflict, ok := err.(*ClaimConflictError)
		if !ok {
			t.Fatalf("expected *ClaimConflictError, got %T: %v", err, err)
		}
		if conflict.Decision == nil || conflict.Decision.Action != "SoftBlock" || !conflict.Decision.RequireForce || conflict.Decision.Code != "signature_caller_impact" {
			t.Fatalf("unexpected soft_block decision: %+v", conflict.Decision)
		}
		if cl, _ := c.LoadClaim(targetKey); cl != nil {
			t.Fatalf("soft-blocked signature_edit must not persist claim, got %+v", cl)
		}
	})

	// 3. Same-agent upgrade from body_edit -> signature_edit must not be shadowed by SameAgentClaim.
	t.Run("same agent upgrade blocked by caller impact", func(t *testing.T) {
		c, _, idSig := setup(t, "soft_block")
		targetKey := "decl:function_declaration::FormatToken:0"
		if err := c.AcquireClaim(idSig, ClaimRequest{
			EntityKey: targetKey,
			File:      "util.go",
			Mode:      ClaimBodyEdit,
		}); err != nil {
			t.Fatalf("AcquireClaim initial body_edit: %v", err)
		}
		_, err := c.AcquireClaimWithReport(idSig, ClaimRequest{
			EntityKey: targetKey,
			File:      "util.go",
			Mode:      ClaimSignatureEdit,
		})
		conflict, ok := err.(*ClaimConflictError)
		if !ok {
			t.Fatalf("expected *ClaimConflictError on same-agent upgrade, got %T: %v", err, err)
		}
		if conflict.Decision == nil || conflict.Decision.Action != "SoftBlock" || conflict.Decision.Code != "signature_caller_impact" {
			t.Fatalf("unexpected upgrade decision: %+v", conflict.Decision)
		}
		// Original body_edit lease remains untouched.
		cl, err := c.LoadClaim(targetKey)
		if err != nil || cl == nil || cl.Mode != ClaimBodyEdit {
			t.Fatalf("expected original body_edit lease intact, got %+v err=%v", cl, err)
		}
	})
}

func TestClaimModeValidationAndDefaulting(t *testing.T) {
	if !IsWriteClaimMode(ClaimEditing) || !IsWriteClaimMode(ClaimBodyEdit) || !IsWriteClaimMode(ClaimSignatureEdit) {
		t.Fatal("IsWriteClaimMode must be true for editing, body_edit, signature_edit")
	}
	if IsWriteClaimMode(ClaimWatching) || IsWriteClaimMode("") || IsWriteClaimMode("unknown") {
		t.Fatal("IsWriteClaimMode must be false for watching, empty, and unknown modes")
	}

	c := newTestCoordinator(t)
	id, _ := c.RegisterAgent(AgentInfo{Name: "validator", Workspace: "graft", Host: "test"})

	// Empty mode defaults to ClaimEditing.
	rep, err := c.AcquireClaimWithReport(id, ClaimRequest{
		EntityKey: "decl:function_declaration::DefaultMode:0",
		File:      "default.go",
	})
	if err != nil {
		t.Fatalf("AcquireClaimWithReport empty mode: %v", err)
	}
	if rep.Claim.Mode != ClaimEditing {
		t.Fatalf("defaulted mode = %q, want %q", rep.Claim.Mode, ClaimEditing)
	}

	// Unknown mode is rejected (cannot bypass protected checks).
	if _, err := c.AcquireClaimWithReport(id, ClaimRequest{
		EntityKey: "decl:function_declaration::BadMode:0",
		File:      "bad.go",
		Mode:      "bogus_mode",
	}); err == nil {
		t.Fatal("expected error for unknown ClaimMode")
	}
}

func TestBodyEdit_AutoPopulatesExpectedSignatureHash(t *testing.T) {
	c := newTestCoordinator(t)
	mustWriteFile(t, filepath.Join(c.Repo.RootDir, "calc.go"),
		"package calc\n\nfunc Compute(x int) int {\n\treturn x * 2\n}\n")

	id, _ := c.RegisterAgent(AgentInfo{Name: "auto-sig", Workspace: "graft", Host: "test"})
	rep, err := c.AcquireClaimWithReport(id, ClaimRequest{
		EntityKey: "decl:function_declaration::Compute:0",
		File:      "calc.go",
		Mode:      ClaimBodyEdit,
	})
	if err != nil {
		t.Fatalf("AcquireClaimWithReport: %v", err)
	}

	wantSig := entity.ComputeSignatureHash("func Compute(x int) int")
	if rep.Claim.ExpectedSignatureHash != wantSig {
		t.Fatalf("ExpectedSignatureHash = %q, want %q", rep.Claim.ExpectedSignatureHash, wantSig)
	}
	if err := ValidateBodyEditInvariance(rep.Claim, wantSig); err != nil {
		t.Fatalf("ValidateBodyEditInvariance unchanged: %v", err)
	}
	mutated := entity.ComputeSignatureHash("func Compute(x int, y int) int")
	if err := ValidateBodyEditInvariance(rep.Claim, mutated); !errors.Is(err, ErrSignatureInvarianceViolation) {
		t.Fatalf("expected ErrSignatureInvarianceViolation on mutated sig, got: %v", err)
	}
}

func TestAcquireClaimCAS_SingleWinnerUnderContention(t *testing.T) {
	c := newTestCoordinator(t)
	const numAgents = 10
	entityKey := "decl:function_declaration::StrictCAS:0"

	agentIDs := make([]string, numAgents)
	for i := 0; i < numAgents; i++ {
		id, err := c.RegisterAgent(AgentInfo{Name: fmt.Sprintf("cas-%d", i), Workspace: "graft", Host: "test"})
		if err != nil {
			t.Fatalf("RegisterAgent %d: %v", i, err)
		}
		agentIDs[i] = id
	}

	var wg sync.WaitGroup
	errs := make([]error, numAgents)
	for i := 0; i < numAgents; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = c.AcquireClaim(agentIDs[idx], ClaimRequest{
				EntityKey: entityKey,
				File:      "cas.go",
				Mode:      ClaimBodyEdit,
			})
		}(i)
	}
	wg.Wait()

	winners := 0
	conflicts := 0
	for i, err := range errs {
		if err == nil {
			winners++
		} else if _, ok := err.(*ClaimConflictError); ok {
			conflicts++
		} else {
			t.Fatalf("agent %d got unexpected non-conflict error: %v", i, err)
		}
	}
	if winners != 1 {
		t.Fatalf("expected exactly 1 CAS winner, got %d (conflicts=%d)", winners, conflicts)
	}
	if conflicts != numAgents-1 {
		t.Fatalf("expected %d ClaimConflictErrors, got %d", numAgents-1, conflicts)
	}
}

func TestClaimTombstoneIgnoredAndReclaimable(t *testing.T) {
	c := newTestCoordinator(t)
	id, _ := c.RegisterAgent(AgentInfo{Name: "reclaimer", Workspace: "graft", Host: "test"})
	entityKey := "decl:function_declaration::Tombstoned:0"
	keyHash := EntityKeyHash(entityKey)

	// Simulate crash after ReleaseClaim step 1 (tombstone written, ref not deleted).
	tombstone := ClaimInfo{
		EntityKey:     entityKey,
		EntityKeyHash: keyHash,
		File:          "tomb.go",
		Agent:         "",
		AgentName:     "",
		Mode:          ClaimEditing,
	}
	h, err := c.writeJSONBlob(tombstone)
	if err != nil {
		t.Fatalf("write tombstone blob: %v", err)
	}
	if err := c.Repo.UpdateRef(refPath("claims", keyHash), h); err != nil {
		t.Fatalf("write tombstone ref: %v", err)
	}

	if cl, err := c.LoadClaim(entityKey); err != nil || cl != nil {
		t.Fatalf("LoadClaim on tombstone = (%+v, %v), want (nil, nil)", cl, err)
	}
	if claims, err := c.ListClaims(); err != nil || len(claims) != 0 {
		t.Fatalf("ListClaims with tombstone = (%+v, %v), want empty", claims, err)
	}

	// New agent should cleanly claim over the orphaned tombstone.
	rep, err := c.AcquireClaimWithReport(id, ClaimRequest{
		EntityKey: entityKey,
		File:      "tomb.go",
		Mode:      ClaimBodyEdit,
	})
	if err != nil {
		t.Fatalf("AcquireClaimWithReport over tombstone: %v", err)
	}
	if rep.Claim == nil || rep.Claim.Agent != id {
		t.Fatalf("expected reclaimer to own claim, got %+v", rep.Claim)
	}
}

func TestWatchSanitizesMaliciousAgentID(t *testing.T) {
	c := newTestCoordinator(t)
	entityKey := "decl:function_declaration::WatchTarget:0"
	keyHash := EntityKeyHash(entityKey)

	weirdIDs := []string{"../claims/evil", ".", "..", "agent.lock", "a/b/c"}
	for _, agentID := range weirdIDs {
		if err := c.AcquireClaim(agentID, ClaimRequest{
			EntityKey: entityKey,
			File:      "watch.go",
			Mode:      ClaimWatching,
		}); err != nil {
			t.Fatalf("AcquireClaim watch %q: %v", agentID, err)
		}
	}

	// No claim refs should have been created by path-traversal watch agent IDs.
	claims, err := c.ListClaims()
	if err != nil {
		t.Fatalf("ListClaims: %v", err)
	}
	if len(claims) != 0 {
		t.Fatalf("malicious watch agent ID leaked into claims: %+v", claims)
	}

	watches, err := c.ListWatches()
	if err != nil {
		t.Fatalf("ListWatches: %v", err)
	}
	if len(watches) != len(weirdIDs) {
		t.Fatalf("expected %d watches, got %d", len(weirdIDs), len(watches))
	}

	for _, agentID := range weirdIDs {
		if err := c.ReleaseWatch(keyHash, agentID); err != nil {
			t.Fatalf("ReleaseWatch %q: %v", agentID, err)
		}
	}
	watches, _ = c.ListWatches()
	if len(watches) != 0 {
		t.Fatalf("expected 0 watches after release, got %d", len(watches))
	}
}
