package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/odvcencio/graft/pkg/repo"
	"github.com/odvcencio/graft/pkg/tqindex"
)

func TestWorkspaceCommandsJSONAreVersioned(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	wsDir := t.TempDir()
	absWorkspace, err := filepath.Abs(wsDir)
	if err != nil {
		t.Fatalf("Abs: %v", err)
	}

	var addOut bytes.Buffer
	addCmd := newWorkspaceCmd()
	addCmd.SilenceUsage = true
	addCmd.SetOut(&addOut)
	addCmd.SetErr(io.Discard)
	addCmd.SetArgs([]string{"--json", "add", "graft", wsDir})
	if err := addCmd.Execute(); err != nil {
		t.Fatalf("workspace add --json: %v\nraw: %s", err, addOut.String())
	}
	var added JSONWorkspaceMutationOutput
	if err := json.Unmarshal(addOut.Bytes(), &added); err != nil {
		t.Fatalf("json.Unmarshal add: %v\nraw: %s", err, addOut.String())
	}
	if added.SchemaVersion != JSONSchemaVersion || added.Status != "added" || added.Name != "graft" || added.Path != absWorkspace {
		t.Fatalf("added workspace = %+v, want versioned added output for %s", added, absWorkspace)
	}

	var listOut bytes.Buffer
	listCmd := newWorkspaceCmd()
	listCmd.SilenceUsage = true
	listCmd.SetOut(&listOut)
	listCmd.SetErr(io.Discard)
	listCmd.SetArgs([]string{"--json", "list"})
	if err := listCmd.Execute(); err != nil {
		t.Fatalf("workspace list --json: %v\nraw: %s", err, listOut.String())
	}
	var listed JSONWorkspacesOutput
	if err := json.Unmarshal(listOut.Bytes(), &listed); err != nil {
		t.Fatalf("json.Unmarshal list: %v\nraw: %s", err, listOut.String())
	}
	if listed.SchemaVersion != JSONSchemaVersion || listed.Workspaces["graft"] != absWorkspace {
		t.Fatalf("listed workspaces = %+v, want graft=%s", listed, absWorkspace)
	}

	var removeOut bytes.Buffer
	removeCmd := newWorkspaceCmd()
	removeCmd.SilenceUsage = true
	removeCmd.SetOut(&removeOut)
	removeCmd.SetErr(io.Discard)
	removeCmd.SetArgs([]string{"--json", "remove", "graft"})
	if err := removeCmd.Execute(); err != nil {
		t.Fatalf("workspace remove --json: %v\nraw: %s", err, removeOut.String())
	}
	var removed JSONWorkspaceMutationOutput
	if err := json.Unmarshal(removeOut.Bytes(), &removed); err != nil {
		t.Fatalf("json.Unmarshal remove: %v\nraw: %s", err, removeOut.String())
	}
	if removed.SchemaVersion != JSONSchemaVersion || removed.Status != "removed" || removed.Name != "graft" {
		t.Fatalf("removed workspace = %+v, want versioned removed output", removed)
	}
}

func TestWorkspaceHumanOutputUsesCommandWriter(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	wsDir := t.TempDir()

	var addOut bytes.Buffer
	addCmd := newWorkspaceCmd()
	addCmd.SilenceUsage = true
	addCmd.SetOut(&addOut)
	addCmd.SetErr(io.Discard)
	addCmd.SetArgs([]string{"add", "graft", wsDir})
	if err := addCmd.Execute(); err != nil {
		t.Fatalf("workspace add: %v", err)
	}
	if !strings.Contains(addOut.String(), `Workspace "graft" added`) {
		t.Fatalf("add output = %q, want added message", addOut.String())
	}

	var listOut bytes.Buffer
	listCmd := newWorkspaceCmd()
	listCmd.SilenceUsage = true
	listCmd.SetOut(&listOut)
	listCmd.SetErr(io.Discard)
	listCmd.SetArgs([]string{"list"})
	if err := listCmd.Execute(); err != nil {
		t.Fatalf("workspace list: %v", err)
	}
	if !strings.Contains(listOut.String(), "graft") || !strings.Contains(listOut.String(), wsDir) {
		t.Fatalf("list output = %q, want registered workspace", listOut.String())
	}

	var removeOut bytes.Buffer
	removeCmd := newWorkspaceCmd()
	removeCmd.SilenceUsage = true
	removeCmd.SetOut(&removeOut)
	removeCmd.SetErr(io.Discard)
	removeCmd.SetArgs([]string{"remove", "graft"})
	if err := removeCmd.Execute(); err != nil {
		t.Fatalf("workspace remove: %v", err)
	}
	if !strings.Contains(removeOut.String(), `Workspace "graft" removed`) {
		t.Fatalf("remove output = %q, want removed message", removeOut.String())
	}
}

func initWorkspaceTestRepo(t *testing.T, dir string, files map[string]string, indexVectors bool) *repo.Repo {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	r, err := repo.Init(dir)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}
	var paths []string
	for rel, content := range files {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		paths = append(paths, rel)
	}
	if err := r.Add(paths); err != nil {
		t.Fatalf("Add: %v", err)
	}
	headHash, err := r.Commit("init", "Tester <test@example.com>")
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if indexVectors {
		c, err := r.Store.ReadCommit(headHash)
		if err != nil {
			t.Fatalf("ReadCommit: %v", err)
		}
		if _, err := r.IndexTreeVectors(context.Background(), c.TreeHash, "", tqindex.NewStructuralEmbedder()); err != nil {
			t.Fatalf("IndexTreeVectors: %v", err)
		}
	}
	return r
}

func runWorkspaceArgs(t *testing.T, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	cmd := newWorkspaceCmd()
	cmd.SilenceUsage = true
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(args)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("workspace %v failed: %v\noutput: %s", args, err, out.String())
	}
	return out.String()
}

func TestWorkspaceSearchAndImpactCLI(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()

	// Repo 1: TypeScript provider with indexed vectors
	tsProviderDir := filepath.Join(root, "ts-provider")
	initWorkspaceTestRepo(t, tsProviderDir, map[string]string{
		"src/format.ts": `export function formatCustomerBadge(name: string): string {
  return "[" + name.trim() + "]";
}
`,
	}, true)

	// Repo 2: TypeScript consumer with indexed vectors calling formatCustomerBadge
	tsConsumerDir := filepath.Join(root, "ts-consumer")
	initWorkspaceTestRepo(t, tsConsumerDir, map[string]string{
		"src/profile.ts": `import { formatCustomerBadge } from "@acme/ts-provider/format";

export function renderCustomerProfile(name: string): string {
  return formatCustomerBadge(name);
}
`,
	}, true)

	// Register both workspaces via `graft workspace add`
	runWorkspaceArgs(t, "add", "ts-provider", tsProviderDir)
	runWorkspaceArgs(t, "add", "ts-consumer", tsConsumerDir)

	// 1. Symbol search (human output)
	symHuman := runWorkspaceArgs(t, "search", "Customer", "--top", "10")
	if !strings.Contains(symHuman, "ts-provider") || !strings.Contains(symHuman, "formatCustomerBadge") {
		t.Fatalf("symbol search human output missing provider hit:\n%s", symHuman)
	}
	if !strings.Contains(symHuman, "ts-consumer") || !strings.Contains(symHuman, "renderCustomerProfile") {
		t.Fatalf("symbol search human output missing consumer hit:\n%s", symHuman)
	}

	// 2. Symbol search (--json output)
	symJSONRaw := runWorkspaceArgs(t, "search", "Customer", "--top", "10", "--json")
	var symOut JSONWorkspaceSearchOutput
	if err := json.Unmarshal([]byte(symJSONRaw), &symOut); err != nil {
		t.Fatalf("json.Unmarshal symbol search: %v\nraw: %s", err, symJSONRaw)
	}
	if symOut.SchemaVersion != JSONSchemaVersion || symOut.Mode != "symbol" || len(symOut.Symbols) != 2 {
		t.Fatalf("unexpected symbol search JSON: %+v", symOut)
	}

	// 3. Semantic search (human output)
	semHuman := runWorkspaceArgs(t, "search", "format customer badge profile", "--semantic", "--top", "5")
	if !strings.Contains(semHuman, "ts-provider") || !strings.Contains(semHuman, "ts-consumer") {
		t.Fatalf("semantic search human output missing cross-repo hits:\n%s", semHuman)
	}

	// 4. Semantic search (--json output)
	semJSONRaw := runWorkspaceArgs(t, "search", "format customer badge profile", "--semantic", "--top", "5", "--json")
	var semOut JSONWorkspaceSearchOutput
	if err := json.Unmarshal([]byte(semJSONRaw), &semOut); err != nil {
		t.Fatalf("json.Unmarshal semantic search: %v\nraw: %s", err, semJSONRaw)
	}
	if semOut.SchemaVersion != JSONSchemaVersion || semOut.Mode != "semantic" || len(semOut.Semantic) < 2 {
		t.Fatalf("unexpected semantic search JSON: %+v", semOut)
	}

	// 5. Workspace impact with explicit repo::symbol (human output)
	impHuman := runWorkspaceArgs(t, "impact", "ts-provider::formatCustomerBadge")
	if !strings.Contains(impHuman, "ts-consumer") || !strings.Contains(impHuman, "src/profile.ts") || !strings.Contains(impHuman, "renderCustomerProfile") {
		t.Fatalf("impact human output missing expected caller:\n%s", impHuman)
	}

	// 6. Workspace impact with explicit repo::symbol (--json output)
	impJSONRaw := runWorkspaceArgs(t, "impact", "ts-provider::formatCustomerBadge", "--json")
	var impOut JSONWorkspaceImpactOutput
	if err := json.Unmarshal([]byte(impJSONRaw), &impOut); err != nil {
		t.Fatalf("json.Unmarshal impact: %v\nraw: %s", err, impJSONRaw)
	}
	if impOut.SchemaVersion != JSONSchemaVersion || impOut.SourceRepo != "ts-provider" || impOut.Symbol != "formatCustomerBadge" {
		t.Fatalf("unexpected impact JSON header: %+v", impOut)
	}
	if len(impOut.AffectedRepos) != 1 || impOut.AffectedRepos[0] != "ts-consumer" {
		t.Fatalf("unexpected affectedRepos: %+v", impOut.AffectedRepos)
	}
	if len(impOut.Impacts) != 1 || impOut.Impacts[0].Entity != "renderCustomerProfile" || impOut.Impacts[0].Line != 4 {
		t.Fatalf("unexpected impacts: %+v", impOut.Impacts)
	}

	// 7. Workspace impact with bare <symbol> inferred from current working directory
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if err := os.Chdir(tsProviderDir); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	inferredRaw := runWorkspaceArgs(t, "impact", "formatCustomerBadge", "--json")
	var inferredOut JSONWorkspaceImpactOutput
	if err := json.Unmarshal([]byte(inferredRaw), &inferredOut); err != nil {
		t.Fatalf("json.Unmarshal inferred impact: %v\nraw: %s", err, inferredRaw)
	}
	if inferredOut.SourceRepo != "ts-provider" || len(inferredOut.Impacts) != 1 || inferredOut.Impacts[0].TargetRepo != "ts-consumer" {
		t.Fatalf("unexpected inferred impact output: %+v", inferredOut)
	}

	// 8. --workspace override flag without relying on ~/.graftconfig
	overrideRaw := runWorkspaceArgs(t, "search", "formatCustomerBadge",
		"--workspace", "p="+tsProviderDir,
		"--workspace", "c="+tsConsumerDir,
		"--json",
	)
	var overrideOut JSONWorkspaceSearchOutput
	if err := json.Unmarshal([]byte(overrideRaw), &overrideOut); err != nil {
		t.Fatalf("json.Unmarshal override search: %v\nraw: %s", err, overrideRaw)
	}
	if len(overrideOut.Symbols) != 1 || overrideOut.Symbols[0].Repo != "p" {
		t.Fatalf("unexpected override search output: %+v", overrideOut)
	}
}
