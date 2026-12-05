package codegraph

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/odvcencio/graft/pkg/repo"
)

func TestMultiLanguageExportsXrefsAndContext(t *testing.T) {
	dir := t.TempDir()
	r, err := repo.Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	files := map[string]string{
		"py/auth.py": "def verify_token(tok):\n    return tok != ''\n\ndef _internal_helper():\n    return 0\n",
		"py/api.py":  "from auth import verify_token\n\ndef handle_request(req):\n    return verify_token(req)\n",
		"rs/lib.rs":  "pub fn encode_packet(id: u32) -> u32 {\n    id + 1\n}\n\nfn private_fn() {}\n",
		"ts/mod.ts":  "export function formatLabel(name: string): string {\n  return name.trim();\n}\n\nfunction localOnly(): void {}\n",
	}

	var paths []string
	for rel, content := range files {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
		paths = append(paths, rel)
	}

	if err := r.Add(paths); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if _, err := r.Commit("multi-lang commit", "Tester <test@example.com>"); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	exports, err := LoadOrBuildExportIndex(r)
	if err != nil {
		t.Fatalf("LoadOrBuildExportIndex: %v", err)
	}
	if _, ok := exports.Packages["py"]["func:verify_token"]; !ok {
		t.Fatalf("expected Python verify_token exported, got %+v", exports.Packages["py"])
	}
	if _, ok := exports.Packages["py"]["func:_internal_helper"]; ok {
		t.Fatalf("expected Python _internal_helper NOT exported")
	}
	if _, ok := exports.Packages["rs"]["func:encode_packet"]; !ok {
		t.Fatalf("expected Rust pub fn encode_packet exported, got %+v", exports.Packages["rs"])
	}
	if _, ok := exports.Packages["rs"]["func:private_fn"]; ok {
		t.Fatalf("expected Rust private_fn NOT exported")
	}
	if _, ok := exports.Packages["ts"]["func:formatLabel"]; !ok {
		t.Fatalf("expected TypeScript export formatLabel exported, got %+v", exports.Packages["ts"])
	}
	if _, ok := exports.Packages["ts"]["func:localOnly"]; ok {
		t.Fatalf("expected TypeScript localOnly NOT exported")
	}

	ctxRes, err := BuildEntityContext(r, "py/api.py::handle_request", 2000)
	if err != nil {
		t.Fatalf("BuildEntityContext Python: %v", err)
	}
	foundVerifyDep := false
	for _, dep := range ctxRes.Dependencies {
		if dep.Name == "py/auth.py::verify_token" {
			foundVerifyDep = true
			break
		}
	}
	if !foundVerifyDep {
		t.Fatalf("expected py/auth.py::verify_token in Python context dependencies, got %+v", ctxRes.Dependencies)
	}

	// Ensure pure VCS context assembly did NOT create any refs/coord/* refs!
	coordRefs, _ := r.ListRefs("coord")
	if len(coordRefs) != 0 {
		t.Fatalf("Layer 1 codegraph created unexpected coord refs: %+v", coordRefs)
	}
}
