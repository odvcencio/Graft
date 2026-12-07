package coord

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	graftrepo "github.com/odvcencio/graft/pkg/repo"
)

func TestAudit_DeregisterAgentPreservesTransferredClaim(t *testing.T) {
	dir := t.TempDir()
	r, err := graftrepo.Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	c := New(r, DefaultConfig)
	agentA, err := c.RegisterAgent(AgentInfo{Name: "Agent A", Workspace: "main", Host: "local"})
	if err != nil {
		t.Fatal(err)
	}
	agentB, err := c.RegisterAgent(AgentInfo{Name: "Agent B", Workspace: "main", Host: "local"})
	if err != nil {
		t.Fatal(err)
	}

	req := ClaimRequest{
		EntityKey: "pkg/foo.go:func:Bar",
		File:      "pkg/foo.go",
		Mode:      ClaimEditing,
	}
	if err := c.AcquireClaim(agentA, req); err != nil {
		t.Fatalf("AcquireClaim: %v", err)
	}
	keyHash := EntityKeyHash(req.EntityKey)
	if err := c.TransferClaim(keyHash, agentA, agentB); err != nil {
		t.Fatalf("TransferClaim: %v", err)
	}

	// Explicitly calling ReleaseClaimIfOwned as old owner must NOT release agentB's lease.
	if err := c.ReleaseClaimIfOwned(keyHash, agentA); err != nil {
		t.Fatalf("ReleaseClaimIfOwned(agentA): %v", err)
	}
	if err := c.DeregisterAgent(agentA); err != nil {
		t.Fatalf("DeregisterAgent(agentA): %v", err)
	}

	claims, err := c.ListClaims()
	if err != nil {
		t.Fatalf("ListClaims: %v", err)
	}
	if len(claims) != 1 || claims[0].Agent != agentB {
		t.Fatalf("expected claim to remain owned by %s, got %+v", agentB, claims)
	}
}

func TestAudit_RelayClientFailsFastOnTerminalHTTPStatus(t *testing.T) {
	var attempts int
	client := relayTestClient(t, RelayConfig{MinBackoff: time.Millisecond, MaxBackoff: 2 * time.Millisecond}, func(req *http.Request) (*http.Response, error) {
		attempts++
		return relayTestResponse(http.StatusUnauthorized, "application/json", io.NopCloser(strings.NewReader(`{"error":"unauthorized"}`))), nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := client.Run(ctx, func(RelayEvent) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected terminal 401 error, got %v", err)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (must not loop forever on 401)", attempts)
	}
}
