package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/repo"
)

func TestMCPSliceToolRegistrationAndLayer1Boundary(t *testing.T) {
	// Verify cmd_mcp_slice.go has ZERO imports of Layer 2 pkg/coord or pkg/coordd.
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "cmd_mcp_slice.go", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatalf("parse cmd_mcp_slice.go imports: %v", err)
	}
	for _, imp := range f.Imports {
		p := strings.Trim(imp.Path.Value, `"`)
		if p == "github.com/odvcencio/graft/pkg/coord" ||
			strings.HasPrefix(p, "github.com/odvcencio/graft/pkg/coord/") ||
			p == "github.com/odvcencio/graft/pkg/coordd" ||
			strings.HasPrefix(p, "github.com/odvcencio/graft/pkg/coordd/") {
			t.Errorf("Layer 1 violation: cmd_mcp_slice.go imports %q", p)
		}
	}

	// Verify both tools appear in tools/list regardless of withCodeintel.
	server := newMCPServer(bytes.NewReader(nil), &bytes.Buffer{}, &bytes.Buffer{})
	res, rpcErr := server.handleRequest(mcpRPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  "tools/list",
	})
	if rpcErr != nil {
		t.Fatalf("tools/list rpcErr: %+v", rpcErr)
	}
	listRes, ok := res.(mcpToolsListResult)
	if !ok {
		t.Fatalf("result type = %T, want mcpToolsListResult", res)
	}
	seen := map[string]bool{}
	for _, tool := range listRes.Tools {
		seen[tool.Name] = true
	}
	if !seen["graft_slice_checkout"] {
		t.Fatal("graft_slice_checkout missing from tools/list")
	}
	if !seen["graft_slice_patch"] {
		t.Fatal("graft_slice_patch missing from tools/list")
	}
}

func TestMCPSliceCheckoutAndPatchEndToEnd(t *testing.T) {
	dir := t.TempDir()
	r, err := repo.Init(dir)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}

	origSrc := `package demo

func Helper(v int) int {
	return v + 10
}

func Greet(name string, v int) string {
	_ = Helper(v)
	return "hi " + name
}
`
	if err := os.WriteFile(filepath.Join(dir, "demo.go"), []byte(origSrc), 0o644); err != nil {
		t.Fatalf("WriteFile demo.go: %v", err)
	}
	if err := r.Add([]string{"demo.go"}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if _, err := r.Commit("initial demo commit", "tester <tester@example.com>"); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	restore := chdirForTest(t, dir)
	defer restore()

	// 1. Checkout slice via mcpDispatchAll (default base_ref="HEAD").
	checkoutAny, err := mcpDispatchAll(false, "graft_slice_checkout", map[string]any{
		"selectors":         []any{"demo.go::Greet"},
		"budget_tokens":     2000,
		"include_exemplars": false,
	})
	if err != nil {
		t.Fatalf("graft_slice_checkout: %v", err)
	}
	checkout := mustMCPVersionedMap(t, checkoutAny)

	baseTree := fmt.Sprintf("%v", checkout["base_tree"])
	if baseTree == "" {
		t.Fatalf("missing base_tree in checkout: %#v", checkout)
	}

	targets, ok := checkout["targets"].([]repo.SliceTargetChunk)
	if !ok || len(targets) != 1 {
		t.Fatalf("unexpected targets: %#v", checkout["targets"])
	}
	greet := targets[0]
	if greet.Name != "Greet" || greet.BodyHash == "" {
		t.Fatalf("unexpected target chunk: %+v", greet)
	}
	contracts, ok := checkout["contracts"].([]repo.SliceContractChunk)
	if !ok || len(contracts) == 0 || contracts[0].Name != "Helper" {
		t.Fatalf("expected Helper contract, got %#v", checkout["contracts"])
	}

	// 2. Patch with stale CAS hash via JSON-RPC handleRequest -> must return isError=true.
	server := newMCPServer(bytes.NewReader(nil), &bytes.Buffer{}, &bytes.Buffer{})
	staleParams, _ := json.Marshal(map[string]any{
		"name": "graft_slice_patch",
		"arguments": map[string]any{
			"base_tree": baseTree,
			"patches": []map[string]any{
				{
					"path":               "demo.go",
					"identity_key":       greet.IdentityKey,
					"expected_body_hash": "0000000000000000000000000000000000000000000000000000000000000000",
					"action":             "replace",
					"new_body":           "func Greet(name string, v int) string {\n\treturn name\n}",
				},
			},
		},
	})
	staleResAny, rpcErr := server.handleRequest(mcpRPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("2"),
		Method:  "tools/call",
		Params:  staleParams,
	})
	if rpcErr != nil {
		t.Fatalf("unexpected rpcErr: %+v", rpcErr)
	}
	staleRes := staleResAny.(mcpToolCallResult)
	if !staleRes.IsError || len(staleRes.Content) == 0 || !strings.Contains(staleRes.Content[0].Text, "CAS conflict") {
		t.Fatalf("expected CAS conflict error result, got %+v", staleRes)
	}

	// 3. Patch with syntax error -> must return isError=true.
	brokenParams, _ := json.Marshal(map[string]any{
		"name": "graft_slice_patch",
		"arguments": map[string]any{
			"base_ref": "HEAD",
			"patches": []map[string]any{
				{
					"path":               "demo.go",
					"identity_key":       greet.IdentityKey,
					"expected_body_hash": greet.BodyHash,
					"action":             "replace",
					"new_body":           "func Greet(name string {\n",
				},
			},
		},
	})
	brokenResAny, rpcErr := server.handleRequest(mcpRPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("3"),
		Method:  "tools/call",
		Params:  brokenParams,
	})
	if rpcErr != nil {
		t.Fatalf("unexpected rpcErr: %+v", rpcErr)
	}
	brokenRes := brokenResAny.(mcpToolCallResult)
	if !brokenRes.IsError || len(brokenRes.Content) == 0 || !strings.Contains(brokenRes.Content[0].Text, "syntax error") {
		t.Fatalf("expected syntax error result, got %+v", brokenRes)
	}

	// 4. Clean patch via JSON-RPC handleRequest -> succeeds, returns new_tree_hash and signature_changes.
	cleanParams, _ := json.Marshal(map[string]any{
		"name": "graft_slice_patch",
		"arguments": map[string]any{
			"base_tree": baseTree,
			"patches": []map[string]any{
				{
					"path":                    "demo.go",
					"identity_key":            greet.IdentityKey,
					"expected_body_hash":      greet.BodyHash,
					"expected_signature_hash": greet.SignatureHash,
					"action":                  "replace",
					"new_body":                "func Greet(name string) string {\n\treturn \"hello \" + name\n}",
				},
			},
		},
	})
	cleanResAny, rpcErr := server.handleRequest(mcpRPCRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("4"),
		Method:  "tools/call",
		Params:  cleanParams,
	})
	if rpcErr != nil {
		t.Fatalf("unexpected rpcErr: %+v", rpcErr)
	}
	cleanRes := cleanResAny.(mcpToolCallResult)
	if cleanRes.IsError || len(cleanRes.Content) == 0 {
		t.Fatalf("expected clean patch success, got %+v", cleanRes)
	}

	var decoded map[string]any
	if err := json.Unmarshal([]byte(cleanRes.Content[0].Text), &decoded); err != nil {
		t.Fatalf("unmarshal patch response: %v", err)
	}
	if intFromMCPNumber(t, decoded["schemaVersion"]) != JSONSchemaVersion {
		t.Fatalf("schemaVersion = %#v, want %d", decoded["schemaVersion"], JSONSchemaVersion)
	}
	newTreeHashStr, _ := decoded["new_tree_hash"].(string)
	if newTreeHashStr == "" || newTreeHashStr == baseTree {
		t.Fatalf("expected new_tree_hash != baseTree, got %q", newTreeHashStr)
	}

	// Verify working tree file on disk is still completely unchanged.
	diskBytes, err := os.ReadFile(filepath.Join(dir, "demo.go"))
	if err != nil {
		t.Fatalf("read disk demo.go: %v", err)
	}
	if string(diskBytes) != origSrc {
		t.Fatal("working tree demo.go was modified by graft_slice_patch")
	}

	// Verify new tree object contains patched content via FlattenTree + Store.ReadBlob.
	entries, err := r.FlattenTree(object.Hash(newTreeHashStr))
	if err != nil {
		t.Fatalf("FlattenTree(new_tree_hash): %v", err)
	}
	if len(entries) != 1 || entries[0].Path != "demo.go" {
		t.Fatalf("unexpected entries: %+v", entries)
	}
	blob, err := r.Store.ReadBlob(entries[0].BlobHash)
	if err != nil {
		t.Fatalf("ReadBlob: %v", err)
	}
	if !strings.Contains(string(blob.Data), `return "hello " + name`) {
		t.Fatalf("unexpected patched blob content:\n%s", string(blob.Data))
	}

	// 5. Patch targeting reserved VCS directory via MCP must fail closed (isError=true).
	for _, forbiddenPath := range []string{".graft/config", ".git/hooks/pre-commit"} {
		badParams, _ := json.Marshal(map[string]any{
			"name": "graft_slice_patch",
			"arguments": map[string]any{
				"base_tree": baseTree,
				"patches": []map[string]any{
					{
						"path":     forbiddenPath,
						"action":   "insert",
						"new_body": "pwned",
					},
				},
			},
		})
		badResAny, rpcErr := server.handleRequest(mcpRPCRequest{
			JSONRPC: "2.0",
			ID:      json.RawMessage("5"),
			Method:  "tools/call",
			Params:  badParams,
		})
		if rpcErr != nil {
			t.Fatalf("unexpected rpcErr for %q: %+v", forbiddenPath, rpcErr)
		}
		badRes := badResAny.(mcpToolCallResult)
		if !badRes.IsError || len(badRes.Content) == 0 || !strings.Contains(badRes.Content[0].Text, "reserved VCS directory") {
			t.Fatalf("expected reserved VCS directory rejection for %q, got %+v", forbiddenPath, badRes)
		}
	}
}
