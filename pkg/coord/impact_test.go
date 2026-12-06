package coord

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAnalyzeImpact(t *testing.T) {
	// Set up a provider workspace with a graft repo and export index.
	root := t.TempDir()

	// Provider workspace: has exported functions.
	providerDir := filepath.Join(root, "provider")
	os.MkdirAll(filepath.Join(providerDir, "pkg", "handler"), 0o755)

	os.WriteFile(filepath.Join(providerDir, "go.mod"), []byte(`module github.com/example/provider
go 1.25
`), 0o644)

	os.WriteFile(filepath.Join(providerDir, "pkg", "handler", "handler.go"), []byte(`package handler

func HandleRequest(name string) string {
	return "hello " + name
}
`), 0o644)

	// Create a graft repo in the provider dir.
	r := newTestRepoWithCommit(t, map[string]string{
		"pkg/handler/handler.go": `package handler

func HandleRequest(name string) string {
	return "hello " + name
}
`,
	})

	// Consumer workspace: imports and calls provider functions.
	consumerDir := filepath.Join(root, "consumer")
	os.MkdirAll(consumerDir, 0o755)
	os.WriteFile(filepath.Join(consumerDir, "go.mod"), []byte(`module github.com/example/consumer
go 1.25
require github.com/example/provider v1.0.0
`), 0o644)

	os.WriteFile(filepath.Join(consumerDir, "main.go"), []byte(`package main

import (
	"github.com/example/provider/pkg/handler"
)

func process() {
	handler.HandleRequest("test")
}
`), 0o644)

	// Set up coordinator with the provider repo.
	c := New(r, DefaultConfig)

	// Build and save export index.
	exportIdx, err := BuildExportIndex(r)
	if err != nil {
		t.Fatalf("BuildExportIndex: %v", err)
	}
	if err := c.SaveExportIndex(exportIdx); err != nil {
		t.Fatalf("SaveExportIndex: %v", err)
	}

	// We need a go.mod in the provider repo root for module path resolution.
	os.WriteFile(filepath.Join(r.RootDir, "go.mod"), []byte(`module github.com/example/provider
go 1.25
`), 0o644)

	// Define workspaces. Map the provider workspace to the repo root.
	workspaces := map[string]string{
		"provider": r.RootDir,
		"consumer": consumerDir,
	}

	// Simulate a change to HandleRequest.
	changes := []EntityChange{
		{
			Key:    "func:HandleRequest",
			File:   "pkg/handler/handler.go",
			Change: "signature_changed",
		},
	}

	report, err := c.AnalyzeImpact(changes, workspaces)
	if err != nil {
		t.Fatalf("AnalyzeImpact: %v", err)
	}

	// Consumer should be affected.
	consumerImpact, ok := report.Workspaces["consumer"]
	if !ok {
		t.Fatal("expected consumer workspace to be impacted")
	}

	if len(consumerImpact.Callers) == 0 {
		t.Error("expected at least one caller in consumer workspace")
	}

	// Verify the caller is from main.go:process
	foundCaller := false
	for _, caller := range consumerImpact.Callers {
		if caller == "main.go:process:8" {
			foundCaller = true
		}
	}
	if !foundCaller {
		t.Errorf("expected caller main.go:process:8, got %v", consumerImpact.Callers)
	}
}

func TestAnalyzeImpact_NoExportedChanges(t *testing.T) {
	root := t.TempDir()

	r := newTestRepoWithCommit(t, map[string]string{
		"internal.go": `package main

func helperFunc() {}
`,
	})

	// Write go.mod for the repo so workspace graph can be built.
	os.WriteFile(filepath.Join(r.RootDir, "go.mod"), []byte(`module github.com/example/myrepo
go 1.25
`), 0o644)

	// Create a consumer workspace that depends on myrepo.
	consumerDir := filepath.Join(root, "consumer")
	os.MkdirAll(consumerDir, 0o755)
	os.WriteFile(filepath.Join(consumerDir, "go.mod"), []byte(`module github.com/example/consumer
go 1.25
require github.com/example/myrepo v1.0.0
`), 0o644)

	c := New(r, DefaultConfig)

	exportIdx, err := BuildExportIndex(r)
	if err != nil {
		t.Fatalf("BuildExportIndex: %v", err)
	}
	c.SaveExportIndex(exportIdx)

	changes := []EntityChange{
		{
			Key:    "func:helperFunc",
			File:   "internal.go",
			Change: "body_changed",
		},
	}

	report, err := c.AnalyzeImpact(changes, map[string]string{
		"myrepo":   r.RootDir,
		"consumer": consumerDir,
	})
	if err != nil {
		t.Fatalf("AnalyzeImpact: %v", err)
	}

	if len(report.Workspaces) != 0 {
		t.Errorf("expected no workspace impacts for unexported change, got %d", len(report.Workspaces))
	}
}

func TestAnalyzeImpact_EmptyChanges(t *testing.T) {
	c := newTestCoordinator(t)

	report, err := c.AnalyzeImpact(nil, nil)
	if err != nil {
		t.Fatalf("AnalyzeImpact: %v", err)
	}
	if len(report.Workspaces) != 0 {
		t.Errorf("expected no impacts, got %d", len(report.Workspaces))
	}
}

func TestAnalyzeImpact_WithAffectedAgents(t *testing.T) {
	root := t.TempDir()

	// Provider
	r := newTestRepoWithCommit(t, map[string]string{
		"pkg/api/api.go": `package api

func Serve() error {
	return nil
}
`,
	})

	os.WriteFile(filepath.Join(r.RootDir, "go.mod"), []byte(`module github.com/example/provider
go 1.25
`), 0o644)

	// Consumer with a caller
	consumerDir := filepath.Join(root, "consumer")
	os.MkdirAll(consumerDir, 0o755)
	os.WriteFile(filepath.Join(consumerDir, "go.mod"), []byte(`module github.com/example/consumer
go 1.25
require github.com/example/provider v1.0.0
`), 0o644)

	os.WriteFile(filepath.Join(consumerDir, "server.go"), []byte(`package main

import "github.com/example/provider/pkg/api"

func StartServer() {
	api.Serve()
}
`), 0o644)

	c := New(r, DefaultConfig)

	// Register an agent and claim the caller entity.
	agentID, err := c.RegisterAgent(AgentInfo{
		Name:      "consumer-agent",
		Workspace: "consumer",
		Host:      "test",
	})
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}

	err = c.AcquireClaim(agentID, ClaimRequest{
		EntityKey: "func:StartServer",
		File:      "server.go",
		Mode:      ClaimEditing,
	})
	if err != nil {
		t.Fatalf("AcquireClaim: %v", err)
	}

	// Build and save export index.
	exportIdx, err := BuildExportIndex(r)
	if err != nil {
		t.Fatalf("BuildExportIndex: %v", err)
	}
	c.SaveExportIndex(exportIdx)

	workspaces := map[string]string{
		"provider": r.RootDir,
		"consumer": consumerDir,
	}

	changes := []EntityChange{
		{
			Key:    "func:Serve",
			File:   "pkg/api/api.go",
			Change: "signature_changed",
		},
	}

	report, err := c.AnalyzeImpact(changes, workspaces)
	if err != nil {
		t.Fatalf("AnalyzeImpact: %v", err)
	}

	impact, ok := report.Workspaces["consumer"]
	if !ok {
		t.Fatal("expected consumer in impact report")
	}

	if len(impact.AgentsAffected) == 0 {
		t.Error("expected affected agents")
	}

	foundAgent := false
	for _, a := range impact.AgentsAffected {
		if a == "consumer-agent" {
			foundAgent = true
		}
	}
	if !foundAgent {
		t.Errorf("expected consumer-agent in affected agents, got %v", impact.AgentsAffected)
	}
}

func TestAnalyzeImpact_MultiLanguageWithoutGoMod(t *testing.T) {
	root := t.TempDir()

	// TypeScript provider repo (NO go.mod!)
	providerRepo := newTestRepoWithCommit(t, map[string]string{
		"src/format.ts": `export function formatInvoiceCode(id: string): string {
  return "INV-" + id;
}

function internalOnly(): string {
  return "private";
}
`,
	})

	// TypeScript consumer workspace (NO go.mod!)
	tsConsumerDir := filepath.Join(root, "ts-consumer")
	if err := os.MkdirAll(filepath.Join(tsConsumerDir, "src"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tsConsumerDir, "src", "render.ts"), []byte(`import { formatInvoiceCode } from "@acme/provider/format";

export function renderOrderBadge(orderId: string): string {
  return formatInvoiceCode(orderId);
}
`), 0o644); err != nil {
		t.Fatalf("WriteFile render.ts: %v", err)
	}

	c := New(providerRepo, DefaultConfig)

	// Claim the downstream TypeScript caller entity to verify agent impact correlation works across languages.
	agentID, err := c.RegisterAgent(AgentInfo{
		Name:      "frontend-agent",
		Workspace: "ts-consumer",
		Host:      "test",
	})
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	if err := c.AcquireClaim(agentID, ClaimRequest{
		EntityKey: "func:renderOrderBadge",
		File:      "src/render.ts",
		Mode:      ClaimEditing,
	}); err != nil {
		t.Fatalf("AcquireClaim: %v", err)
	}

	workspaces := map[string]string{
		"ts-provider": providerRepo.RootDir,
		"ts-consumer": tsConsumerDir,
	}

	changes := []EntityChange{
		{
			Key:    "func:formatInvoiceCode",
			File:   "src/format.ts",
			Change: "signature_changed",
		},
	}

	report, err := c.AnalyzeImpact(changes, workspaces)
	if err != nil {
		t.Fatalf("AnalyzeImpact (TypeScript, no go.mod): %v", err)
	}

	impact, ok := report.Workspaces["ts-consumer"]
	if !ok {
		t.Fatalf("expected ts-consumer workspace to be impacted, got %+v", report.Workspaces)
	}
	if len(impact.Callers) != 1 || impact.Callers[0] != "src/render.ts:renderOrderBadge:4" {
		t.Fatalf("ts-consumer callers = %v, want [src/render.ts:renderOrderBadge:4]", impact.Callers)
	}
	if len(impact.AgentsAffected) != 1 || impact.AgentsAffected[0] != "frontend-agent" {
		t.Fatalf("ts-consumer affected agents = %v, want [frontend-agent]", impact.AgentsAffected)
	}
}

func TestAnalyzeImpact_MixedGoAndPythonDeduplicated(t *testing.T) {
	root := t.TempDir()

	// Provider repo has both Go (with go.mod) and Python exports.
	providerRepo := newTestRepoWithCommit(t, map[string]string{
		"go.mod": `module github.com/acme/shared
go 1.25
`,
		"pkg/auth/auth.go": `package auth

func VerifySession(tok string) bool {
	return tok != ""
}
`,
		"py/auth.py": `def verify_token_v2(tok):
    return len(tok) > 0
`,
	})

	// Go consumer with go.mod (found by BOTH Go go.mod pass AND FederatedGraph pass -> must deduplicate!)
	goConsumerDir := filepath.Join(root, "go-consumer")
	if err := os.MkdirAll(goConsumerDir, 0o755); err != nil {
		t.Fatalf("MkdirAll goConsumer: %v", err)
	}
	if err := os.WriteFile(filepath.Join(goConsumerDir, "go.mod"), []byte(`module github.com/acme/go-consumer
go 1.25
require github.com/acme/shared v1.0.0
`), 0o644); err != nil {
		t.Fatalf("WriteFile go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(goConsumerDir, "main.go"), []byte(`package main

import "github.com/acme/shared/pkg/auth"

func CheckAuth() bool {
	return auth.VerifySession("abc")
}
`), 0o644); err != nil {
		t.Fatalf("WriteFile main.go: %v", err)
	}

	// Python consumer WITHOUT go.mod
	pyConsumerDir := filepath.Join(root, "py-consumer")
	if err := os.MkdirAll(pyConsumerDir, 0o755); err != nil {
		t.Fatalf("MkdirAll pyConsumer: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pyConsumerDir, "service.py"), []byte(`from py.auth import verify_token_v2

def authorize(tok):
    return verify_token_v2(tok)
`), 0o644); err != nil {
		t.Fatalf("WriteFile service.py: %v", err)
	}

	c := New(providerRepo, DefaultConfig)
	report, err := c.AnalyzeImpact([]EntityChange{
		{Key: "func:VerifySession", File: "pkg/auth/auth.go", Change: "signature_changed"},
		{Key: "func:verify_token_v2", File: "py/auth.py", Change: "signature_changed"},
	}, map[string]string{
		"shared":      providerRepo.RootDir,
		"go-consumer": goConsumerDir,
		"py-consumer": pyConsumerDir,
	})
	if err != nil {
		t.Fatalf("AnalyzeImpact mixed: %v", err)
	}

	goImp, ok := report.Workspaces["go-consumer"]
	if !ok {
		t.Fatalf("expected go-consumer impact, got %+v", report.Workspaces)
	}
	if len(goImp.Callers) != 1 || goImp.Callers[0] != "main.go:CheckAuth:6" {
		t.Fatalf("go-consumer callers = %v, want deduplicated [main.go:CheckAuth:6]", goImp.Callers)
	}

	pyImp, ok := report.Workspaces["py-consumer"]
	if !ok {
		t.Fatalf("expected py-consumer impact, got %+v", report.Workspaces)
	}
	if len(pyImp.Callers) != 1 || pyImp.Callers[0] != "service.py:authorize:4" {
		t.Fatalf("py-consumer callers = %v, want [service.py:authorize:4]", pyImp.Callers)
	}
}

func TestCheckCrossRepoSignatureLease(t *testing.T) {
	provider := newTestRepoWithCommit(t, map[string]string{
		"go.mod":         "module example.org/provider\n",
		"api/api.go":     "package api\nfunc Format() string { return \"api\" }\nfunc local() string { return Format() }\n",
		"other/other.go": "package other\nfunc Format() string { return \"other\" }\n",
	})
	consumer := t.TempDir()
	for file, content := range map[string]string{
		"go.mod":  "module example.org/consumer\n",
		"main.go": "package main\nimport (\n \"example.org/provider/api\"\n \"example.org/provider/other\"\n)\nfunc useAPI() string { return api.Format() }\nfunc useOther() string { return other.Format() }\n",
	} {
		if err := os.WriteFile(filepath.Join(consumer, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	workspaces := map[string]string{"api-provider": provider.RootDir, "consumer": consumer}
	const entityKey = "api-provider::api/api.go::decl:function_declaration::Format:0"

	impact, err := CheckCrossRepoSignatureLease(workspaces, entityKey, LeaseModeSignatureEdit)
	if err != nil {
		t.Fatal(err)
	}
	if !impact.RequiresContractSignOff || len(impact.AffectedRepos) != 1 || impact.AffectedRepos[0] != "consumer" {
		t.Fatalf("signature lease impact: %+v", impact)
	}
	if len(impact.Callers) != 1 || impact.Callers[0].Entity != "useAPI" || impact.Callers[0].SourceRepo != "api-provider" {
		t.Fatalf("signature lease callers: %+v", impact.Callers)
	}

	for _, tc := range []struct {
		name, key string
		mode      LeaseMode
	}{
		{"body edit", entityKey, LeaseModeBodyEdit},
		{"local only", "decl:function_declaration::local:0", LeaseModeSignatureEdit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			impact, err := CheckCrossRepoSignatureLease(workspaces, tc.key, tc.mode)
			if err != nil || impact.RequiresContractSignOff || len(impact.Callers) != 0 || len(impact.AffectedRepos) != 0 {
				t.Fatalf("unexpected cross-repo impact: %+v, %v", impact, err)
			}
		})
	}
}

func TestCheckCrossRepoSignatureLeaseTypeScript(t *testing.T) {
	provider := newTestRepoWithCommit(t, map[string]string{
		"format.ts": "export function formatBadge(id: string): string { return id; }\n",
	})
	consumer := t.TempDir()
	if err := os.WriteFile(filepath.Join(consumer, "render.ts"), []byte(
		"import { formatBadge } from \"@acme/provider/format\";\nexport function render(id: string) { return formatBadge(id); }\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	impact, err := CheckCrossRepoSignatureLease(
		map[string]string{"provider": provider.RootDir, "consumer": consumer},
		"decl:export_statement::formatBadge:0", LeaseModeSignatureEdit,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !impact.RequiresContractSignOff || len(impact.Callers) != 1 || impact.Callers[0].Entity != "render" {
		t.Fatalf("TypeScript signature lease impact: %+v", impact)
	}
}
