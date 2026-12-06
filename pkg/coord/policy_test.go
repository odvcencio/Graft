package coord

import "testing"

func TestEvaluateClaimPolicy_Allow(t *testing.T) {
	decision, err := EvaluateClaimPolicy(ClaimPolicyInput{
		Attempt: ClaimPolicyAttempt{Mode: ClaimEditing},
		Repo:    ClaimPolicyRepo{ConflictMode: "advisory"},
		Entity:  ClaimPolicyEntity{Key: "decl:function_definition::Foo:func Foo():0", File: "foo.go"},
	})
	if err != nil {
		t.Fatalf("EvaluateClaimPolicy: %v", err)
	}
	if decision.Action != "Allow" {
		t.Fatalf("decision action = %q, want Allow", decision.Action)
	}
	if decision.Rule != "DefaultAllow" {
		t.Fatalf("decision rule = %q, want DefaultAllow", decision.Rule)
	}
}

func TestEvaluateClaimPolicy_ProtectedEntity(t *testing.T) {
	decision, err := EvaluateClaimPolicy(ClaimPolicyInput{
		Attempt: ClaimPolicyAttempt{Mode: ClaimEditing},
		Repo:    ClaimPolicyRepo{ConflictMode: "advisory"},
		Entity: ClaimPolicyEntity{
			Key:       "decl:function_definition::MergeFiles:func MergeFiles():0",
			File:      "merge.go",
			Protected: true,
		},
	})
	if err != nil {
		t.Fatalf("EvaluateClaimPolicy: %v", err)
	}
	if decision.Action != "HardBlock" {
		t.Fatalf("decision action = %q, want HardBlock", decision.Action)
	}
	if decision.Code != "protected_entity" {
		t.Fatalf("decision code = %q, want protected_entity", decision.Code)
	}
}

func TestEvaluateClaimPolicy_ConflictModes(t *testing.T) {
	tests := []struct {
		name         string
		conflictMode string
		wantAction   string
		wantForce    bool
	}{
		{name: "advisory", conflictMode: "advisory", wantAction: "Advisory", wantForce: false},
		{name: "soft block", conflictMode: "soft_block", wantAction: "SoftBlock", wantForce: true},
		{name: "hard block", conflictMode: "hard_block", wantAction: "HardBlock", wantForce: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			decision, err := EvaluateClaimPolicy(ClaimPolicyInput{
				Attempt: ClaimPolicyAttempt{Mode: ClaimEditing},
				Repo:    ClaimPolicyRepo{ConflictMode: tt.conflictMode},
				Entity:  ClaimPolicyEntity{Key: "decl:function_definition::Foo:func Foo():0", File: "foo.go"},
				ExistingClaim: ClaimPolicyExistingClaim{
					Exists:    true,
					SameAgent: false,
					Mode:      ClaimEditing,
					HeldBy:    "agent-b",
					HeldByID:  "b",
				},
				Owner: ClaimPolicyOwner{
					Alive: true,
				},
			})
			if err != nil {
				t.Fatalf("EvaluateClaimPolicy: %v", err)
			}
			if decision.Action != tt.wantAction {
				t.Fatalf("decision action = %q, want %q", decision.Action, tt.wantAction)
			}
			if decision.RequireForce != tt.wantForce {
				t.Fatalf("decision require_force = %v, want %v", decision.RequireForce, tt.wantForce)
			}
		})
	}
}

func TestAcquireClaimConflictIncludesPolicyDecision(t *testing.T) {
	c := newTestCoordinator(t)
	c.Config.ConflictMode = "soft_block"

	id1, err := c.RegisterAgent(AgentInfo{Name: "agent-a", Workspace: "graft", Host: "test"})
	if err != nil {
		t.Fatalf("RegisterAgent agent-a: %v", err)
	}
	id2, err := c.RegisterAgent(AgentInfo{Name: "agent-b", Workspace: "graft", Host: "test"})
	if err != nil {
		t.Fatalf("RegisterAgent agent-b: %v", err)
	}

	req := ClaimRequest{
		EntityKey: "decl:function_definition::Foo:func Foo():0",
		File:      "foo.go",
		Mode:      ClaimEditing,
	}
	if err := c.AcquireClaim(id1, req); err != nil {
		t.Fatalf("AcquireClaim agent-a: %v", err)
	}

	err = c.AcquireClaim(id2, req)
	conflict, ok := err.(*ClaimConflictError)
	if !ok {
		t.Fatalf("expected ClaimConflictError, got %T: %v", err, err)
	}
	if conflict.Decision == nil {
		t.Fatal("expected policy decision on conflict")
	}
	if conflict.Decision.Action != "SoftBlock" {
		t.Fatalf("conflict decision = %q, want SoftBlock", conflict.Decision.Action)
	}
	if !conflict.Decision.RequireForce {
		t.Fatal("expected soft block to require force")
	}
}

func TestEvaluateClaimPolicy_SignatureEditCallerImpact(t *testing.T) {
	tests := []struct {
		name         string
		mode         ClaimMode
		conflictMode string
		callerCount  int
		wantAction   string
		wantCode     string
		wantForce    bool
	}{
		{
			name:         "signature_edit caller impact advisory",
			mode:         ClaimSignatureEdit,
			conflictMode: "advisory",
			callerCount:  2,
			wantAction:   "Advisory",
			wantCode:     "signature_caller_impact",
			wantForce:    false,
		},
		{
			name:         "signature_edit caller impact soft_block",
			mode:         ClaimSignatureEdit,
			conflictMode: "soft_block",
			callerCount:  1,
			wantAction:   "SoftBlock",
			wantCode:     "signature_caller_impact",
			wantForce:    true,
		},
		{
			name:         "signature_edit caller impact hard_block",
			mode:         ClaimSignatureEdit,
			conflictMode: "hard_block",
			callerCount:  3,
			wantAction:   "HardBlock",
			wantCode:     "signature_caller_impact",
			wantForce:    false,
		},
		{
			name:         "signature_edit zero callers allowed",
			mode:         ClaimSignatureEdit,
			conflictMode: "hard_block",
			callerCount:  0,
			wantAction:   "Allow",
			wantCode:     "allow",
			wantForce:    false,
		},
		{
			name:         "body_edit allowed even with conflict mode hard_block",
			mode:         ClaimBodyEdit,
			conflictMode: "hard_block",
			callerCount:  0,
			wantAction:   "Allow",
			wantCode:     "allow",
			wantForce:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			decision, err := EvaluateClaimPolicy(ClaimPolicyInput{
				Attempt: ClaimPolicyAttempt{
					Mode:              tt.mode,
					CallerImpactCount: tt.callerCount,
				},
				Repo:   ClaimPolicyRepo{ConflictMode: tt.conflictMode},
				Entity: ClaimPolicyEntity{Key: "decl:function_declaration::Helper:0", File: "helper.go"},
			})
			if err != nil {
				t.Fatalf("EvaluateClaimPolicy: %v", err)
			}
			if decision.Action != tt.wantAction {
				t.Fatalf("Action = %q, want %q (rule=%s)", decision.Action, tt.wantAction, decision.Rule)
			}
			if decision.Code != tt.wantCode {
				t.Fatalf("Code = %q, want %q", decision.Code, tt.wantCode)
			}
			if decision.RequireForce != tt.wantForce {
				t.Fatalf("RequireForce = %v, want %v", decision.RequireForce, tt.wantForce)
			}
		})
	}
}

func TestEvaluateClaimPolicy_IntentCollisionScore(t *testing.T) {
	high, err := EvaluateClaimPolicy(ClaimPolicyInput{
		Attempt: ClaimPolicyAttempt{
			Mode:                 ClaimBodyEdit,
			IntentCollisionScore: 0.88,
		},
		Repo:   ClaimPolicyRepo{ConflictMode: "advisory"},
		Entity: ClaimPolicyEntity{Key: "decl:function_declaration::RetryHelper:0", File: "pkg/net/retry.go"},
	})
	if err != nil {
		t.Fatalf("EvaluateClaimPolicy high collision: %v", err)
	}
	if high.Action != "Advisory" || high.Code != "intent_collision" || high.Rule != "IntentCollisionAdvisory" {
		t.Fatalf("unexpected high intent collision decision: %+v", high)
	}

	low, err := EvaluateClaimPolicy(ClaimPolicyInput{
		Attempt: ClaimPolicyAttempt{
			Mode:                 ClaimBodyEdit,
			IntentCollisionScore: 0.42,
		},
		Repo:   ClaimPolicyRepo{ConflictMode: "advisory"},
		Entity: ClaimPolicyEntity{Key: "decl:function_declaration::RetryHelper:0", File: "pkg/net/retry.go"},
	})
	if err != nil {
		t.Fatalf("EvaluateClaimPolicy low collision: %v", err)
	}
	if low.Action != "Allow" || low.Rule != "DefaultAllow" {
		t.Fatalf("expected Allow for low intent collision score, got: %+v", low)
	}
}

func TestEvaluateClaimPolicy_ProtectedEntityBodyAndSignatureEdit(t *testing.T) {
	for _, mode := range []ClaimMode{ClaimBodyEdit, ClaimSignatureEdit} {
		decision, err := EvaluateClaimPolicy(ClaimPolicyInput{
			Attempt: ClaimPolicyAttempt{Mode: mode},
			Repo:    ClaimPolicyRepo{ConflictMode: "advisory"},
			Entity: ClaimPolicyEntity{
				Key:       "decl:function_declaration::CriticalMerge:0",
				File:      "merge.go",
				Protected: true,
			},
		})
		if err != nil {
			t.Fatalf("EvaluateClaimPolicy(%s): %v", mode, err)
		}
		if decision.Action != "HardBlock" || decision.Code != "protected_entity" {
			t.Fatalf("mode %s on protected entity = %+v, want HardBlock protected_entity", mode, decision)
		}
	}
}

func TestEvaluateClaimDecision_FeedsCallerImpactAndIntentCollision(t *testing.T) {
	c := newTestCoordinator(t)
	c.Config.ConflictMode = "soft_block"

	if err := c.SaveRefIndex(&RefIndex{
		ByCallee: map[string][]RefSite{
			"ParseAuth": {
				{FromEntity: "decl:function_declaration::HandleAPI:0", File: "api.go", Line: 15},
			},
		},
		ByEntity: map[string][]string{
			"decl:function_declaration::HandleAPI:0": {"ParseAuth"},
		},
	}); err != nil {
		t.Fatalf("SaveRefIndex: %v", err)
	}

	id1, _ := c.RegisterAgent(AgentInfo{Name: "agent-1", Workspace: "graft", Host: "test"})
	id2, _ := c.RegisterAgent(AgentInfo{Name: "agent-2", Workspace: "graft", Host: "test"})

	if err := c.AcquireClaim(id1, ClaimRequest{
		EntityKey: "decl:function_declaration::HandleAPI:0",
		File:      "api.go",
		Mode:      ClaimBodyEdit,
		Intent:    "exponential backoff HTTP client retry helper with jitter and context cancellation",
	}); err != nil {
		t.Fatalf("AcquireClaim agent-1: %v", err)
	}

	// 1. InspectClaimDecision for signature_edit on ParseAuth feeds caller_impact_count = 1.
	sigCtx, err := c.InspectClaimDecision(id2, ClaimRequest{
		EntityKey: "decl:function_declaration::ParseAuth:0",
		File:      "auth.go",
		Mode:      ClaimSignatureEdit,
	})
	if err != nil {
		t.Fatalf("InspectClaimDecision signature_edit: %v", err)
	}
	if sigCtx.Input.Attempt.CallerImpactCount != 1 {
		t.Fatalf("CallerImpactCount = %d, want 1", sigCtx.Input.Attempt.CallerImpactCount)
	}
	if sigCtx.Decision.Action != "SoftBlock" || sigCtx.Decision.Code != "signature_caller_impact" || !sigCtx.Decision.RequireForce {
		t.Fatalf("unexpected signature_edit decision: %+v", sigCtx.Decision)
	}

	// 2. InspectClaimDecision for colliding intent in a different file feeds intent_collision_score >= 0.80.
	intentCtx, err := c.InspectClaimDecision(id2, ClaimRequest{
		EntityKey: "decl:function_declaration::RetryRequest:0",
		File:      "net/retry.go",
		Mode:      ClaimBodyEdit,
		Intent:    "HTTP client retry helper with exponential backoff jitter and context cancellation",
	})
	if err != nil {
		t.Fatalf("InspectClaimDecision intent collision: %v", err)
	}
	if intentCtx.Input.Attempt.IntentCollisionScore < float64(DefaultIntentCollisionThreshold) {
		t.Fatalf("IntentCollisionScore = %.4f, want >= %.2f", intentCtx.Input.Attempt.IntentCollisionScore, DefaultIntentCollisionThreshold)
	}
	if intentCtx.Decision.Action != "Advisory" || intentCtx.Decision.Code != "intent_collision" {
		t.Fatalf("unexpected intent collision decision: %+v", intentCtx.Decision)
	}
}
