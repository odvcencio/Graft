package codegraph

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/repo"
	"github.com/odvcencio/graft/pkg/tqindex"
)

func initTestGraftRepo(t *testing.T, dir string, files map[string]string) *repo.Repo {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", dir, err)
	}
	r, err := repo.Init(dir)
	if err != nil {
		t.Fatalf("repo.Init %s: %v", dir, err)
	}
	var paths []string
	for rel, content := range files {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("MkdirAll %s: %v", rel, err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile %s: %v", rel, err)
		}
		paths = append(paths, rel)
	}
	if len(paths) > 0 {
		if err := r.Add(paths); err != nil {
			t.Fatalf("Add: %v", err)
		}
		if _, err := r.Commit("initial commit", "Tester <test@example.com>"); err != nil {
			t.Fatalf("Commit: %v", err)
		}
	}
	return r
}

func writePlainWorkspace(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", dir, err)
	}
	for rel, content := range files {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("MkdirAll %s: %v", rel, err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile %s: %v", rel, err)
		}
	}
}

func TestFederatedGraph_BuildAndSkipInvalidWorkspaces(t *testing.T) {
	root := t.TempDir()
	repoA := filepath.Join(root, "alpha")
	repoB := filepath.Join(root, "beta")
	notADir := filepath.Join(root, "file.txt")
	if err := os.WriteFile(notADir, []byte("hello"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	writePlainWorkspace(t, repoA, map[string]string{
		"pkg/util.go": "package pkg\n\nfunc AlphaHelper() int { return 1 }\n",
	})
	writePlainWorkspace(t, repoB, map[string]string{
		"src/lib.ts": "export function betaFormat(s: string): string { return s.trim(); }\n",
	})

	fg, err := BuildFederatedGraph(map[string]string{
		"beta":    repoB,
		"alpha":   repoA,
		"missing": filepath.Join(root, "does-not-exist"),
		"notdir":  notADir,
		"empty":   "",
	})
	if err != nil {
		t.Fatalf("BuildFederatedGraph: %v", err)
	}

	wantOrder := []string{"alpha", "beta"}
	if !reflect.DeepEqual(fg.RepoNames, wantOrder) {
		t.Fatalf("RepoNames = %v, want %v", fg.RepoNames, wantOrder)
	}
	if len(fg.Warnings) != 3 {
		t.Fatalf("expected 3 warnings for skipped workspaces, got %d: %v", len(fg.Warnings), fg.Warnings)
	}
}

func TestFederatedGraph_SearchSymbolMultiLanguage(t *testing.T) {
	root := t.TempDir()

	initTestGraftRepo(t, filepath.Join(root, "go-svc"), map[string]string{
		"go.mod":             "module github.com/acme/go-svc\ngo 1.25\n",
		"pkg/auth/verify.go": "package auth\n\nfunc VerifyToken(tok string) bool { return tok != \"\" }\nfunc verifyInternal(tok string) bool { return tok != \"\" }\n",
	})
	initTestGraftRepo(t, filepath.Join(root, "ts-sdk"), map[string]string{
		"src/auth.ts": "export function verifyTokenHeader(hdr: string): boolean {\n  return hdr.length > 0;\n}\nfunction localVerify(): boolean { return true; }\n",
	})
	writePlainWorkspace(t, filepath.Join(root, "py-worker"), map[string]string{
		"worker/auth.py": "def verify_token_payload(tok):\n    return bool(tok)\n",
	})

	fg, err := BuildFederatedGraph(map[string]string{
		"go-svc":    filepath.Join(root, "go-svc"),
		"ts-sdk":    filepath.Join(root, "ts-sdk"),
		"py-worker": filepath.Join(root, "py-worker"),
	})
	if err != nil {
		t.Fatalf("BuildFederatedGraph: %v", err)
	}

	hits := fg.SearchSymbol("verify", 20)
	if len(hits) < 4 {
		t.Fatalf("expected at least 4 verify hits across Go/TS/Python, got %d: %+v", len(hits), hits)
	}

	reposSeen := map[string]bool{}
	for _, h := range hits {
		reposSeen[h.Repo] = true
	}
	for _, rName := range []string{"go-svc", "ts-sdk", "py-worker"} {
		if !reposSeen[rName] {
			t.Errorf("expected SearchSymbol hits from repo %q, got hits=%+v", rName, hits)
		}
	}

	// Exact match must rank first and respect limit=1.
	exact := fg.SearchSymbol("VerifyToken", 1)
	if len(exact) != 1 || exact[0].Repo != "go-svc" || exact[0].Name != "VerifyToken" || !exact[0].Exported {
		t.Fatalf("exact SearchSymbol = %+v, want go-svc VerifyToken exported", exact)
	}
}

func TestFederatedGraph_FindCrossRepoCallers_GoAndTypeScriptAndPythonAndRust(t *testing.T) {
	root := t.TempDir()

	// Go provider + Go consumer
	initTestGraftRepo(t, filepath.Join(root, "go-provider"), map[string]string{
		"go.mod": "module github.com/acme/go-provider\ngo 1.25\n",
		"pkg/handler/handler.go": `package handler

func HandleRequest(name string) string {
	return "ok:" + name
}

func InternalCall() string {
	return HandleRequest("self")
}
`,
	})
	writePlainWorkspace(t, filepath.Join(root, "go-consumer"), map[string]string{
		"go.mod": "module github.com/acme/go-consumer\ngo 1.25\nrequire github.com/acme/go-provider v1.0.0\n",
		"main.go": `package main

import (
	"fmt"
	"github.com/acme/go-provider/pkg/handler"
)

func ProcessOrder() {
	fmt.Println(handler.HandleRequest("order-1"))
}
`,
	})

	// TypeScript provider + TypeScript consumer (no go.mod)
	initTestGraftRepo(t, filepath.Join(root, "ts-shared"), map[string]string{
		"src/format.ts": `export function formatInvoiceLabel(id: string): string {
  return "INV-" + id;
}
`,
	})
	writePlainWorkspace(t, filepath.Join(root, "ts-web"), map[string]string{
		"src/dashboard.ts": `import { formatInvoiceLabel } from "@acme/ts-shared/format";

export function renderInvoiceRow(id: string): string {
  return formatInvoiceLabel(id);
}
`,
	})

	// Python provider + Python consumer (no go.mod)
	initTestGraftRepo(t, filepath.Join(root, "py-auth"), map[string]string{
		"auth/tokens.py": `def verify_session_token(raw):
    return len(raw) > 8
`,
	})
	writePlainWorkspace(t, filepath.Join(root, "py-api"), map[string]string{
		"api/endpoint.py": `from auth.tokens import verify_session_token

def handle_login(tok):
    return verify_session_token(tok)
`,
	})

	// Rust provider + Rust consumer (no go.mod)
	initTestGraftRepo(t, filepath.Join(root, "rs-proto"), map[string]string{
		"src/lib.rs": `pub fn encode_wire_frame(id: u32) -> u32 {
    id + 1
}
`,
	})
	writePlainWorkspace(t, filepath.Join(root, "rs-node"), map[string]string{
		"src/main.rs": `use rs_proto::encode_wire_frame;

fn send_frame(id: u32) -> u32 {
    encode_wire_frame(id)
}
`,
	})

	fg, err := BuildFederatedGraph(map[string]string{
		"go-provider": filepath.Join(root, "go-provider"),
		"go-consumer": filepath.Join(root, "go-consumer"),
		"ts-shared":   filepath.Join(root, "ts-shared"),
		"ts-web":      filepath.Join(root, "ts-web"),
		"py-auth":     filepath.Join(root, "py-auth"),
		"py-api":      filepath.Join(root, "py-api"),
		"rs-proto":    filepath.Join(root, "rs-proto"),
		"rs-node":     filepath.Join(root, "rs-node"),
	})
	if err != nil {
		t.Fatalf("BuildFederatedGraph: %v", err)
	}

	// 1. Go cross-repo callers (bare name and qualified name)
	goHits := fg.FindCrossRepoCallers("go-provider", "HandleRequest")
	if len(goHits) != 1 {
		t.Fatalf("Go HandleRequest hits = %+v, want 1 hit in go-consumer", goHits)
	}
	if goHits[0].TargetRepo != "go-consumer" || goHits[0].File != "main.go" || goHits[0].Entity != "ProcessOrder" {
		t.Fatalf("unexpected Go hit: %+v", goHits[0])
	}
	goQualHits := fg.FindCrossRepoCallers("go-provider", "github.com/acme/go-provider/pkg/handler.HandleRequest")
	if len(goQualHits) != 1 || goQualHits[0].TargetRepo != "go-consumer" {
		t.Fatalf("Go qualified HandleRequest hits = %+v, want 1 hit in go-consumer", goQualHits)
	}

	// 2. TypeScript cross-repo callers (no go.mod)
	tsHits := fg.FindCrossRepoCallers("ts-shared", "formatInvoiceLabel")
	if len(tsHits) != 1 {
		t.Fatalf("TypeScript formatInvoiceLabel hits = %+v, want 1 hit in ts-web", tsHits)
	}
	if tsHits[0].TargetRepo != "ts-web" || tsHits[0].File != "src/dashboard.ts" || tsHits[0].Entity != "renderInvoiceRow" {
		t.Fatalf("unexpected TypeScript hit: %+v", tsHits[0])
	}

	// 3. Python cross-repo callers (no go.mod)
	pyHits := fg.FindCrossRepoCallers("py-auth", "verify_session_token")
	if len(pyHits) != 1 {
		t.Fatalf("Python verify_session_token hits = %+v, want 1 hit in py-api", pyHits)
	}
	if pyHits[0].TargetRepo != "py-api" || pyHits[0].File != "api/endpoint.py" || pyHits[0].Entity != "handle_login" {
		t.Fatalf("unexpected Python hit: %+v", pyHits[0])
	}

	// 4. Rust cross-repo callers (no go.mod)
	rsHits := fg.FindCrossRepoCallers("rs-proto", "encode_wire_frame")
	if len(rsHits) != 1 {
		t.Fatalf("Rust encode_wire_frame hits = %+v, want 1 hit in rs-node", rsHits)
	}
	if rsHits[0].TargetRepo != "rs-node" || rsHits[0].File != "src/main.rs" || rsHits[0].Entity != "send_frame" {
		t.Fatalf("unexpected Rust hit: %+v", rsHits[0])
	}
}

func TestFederatedSemanticSearch_MultiRepoAndTieBreaking(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	// Repo 1: real Graft repo with indexed Go auth vectors (.graft/objects/vectors.gtqv)
	r1 := initTestGraftRepo(t, filepath.Join(root, "auth-svc"), map[string]string{
		"auth/jwt.go": `package auth

// ValidateJWTSignature checks HMAC tokens and expiration timestamps.
func ValidateJWTSignature(token string, secret []byte) bool {
	return len(token) > 0 && len(secret) > 0
}
`,
	})
	head1, err := r1.ResolveRef("HEAD")
	if err != nil {
		t.Fatalf("ResolveRef r1: %v", err)
	}
	c1, err := r1.Store.ReadCommit(head1)
	if err != nil {
		t.Fatalf("ReadCommit r1: %v", err)
	}
	if _, err := r1.IndexTreeVectors(ctx, c1.TreeHash, "", tqindex.NewStructuralEmbedder()); err != nil {
		t.Fatalf("IndexTreeVectors r1: %v", err)
	}

	// Repo 2: real Graft repo with indexed TypeScript billing vectors (.graft/objects/vectors.gtqv)
	r2 := initTestGraftRepo(t, filepath.Join(root, "billing-svc"), map[string]string{
		"src/invoice.ts": `export function calculateInvoiceTotal(subtotal: number, taxRate: number): number {
  return subtotal + subtotal * taxRate;
}
`,
		"src/jwt_guard.ts": `export function validateJwtBearerToken(header: string): boolean {
  return header.startsWith("Bearer ");
}
`,
	})
	head2, err := r2.ResolveRef("HEAD")
	if err != nil {
		t.Fatalf("ResolveRef r2: %v", err)
	}
	c2, err := r2.Store.ReadCommit(head2)
	if err != nil {
		t.Fatalf("ReadCommit r2: %v", err)
	}
	if _, err := r2.IndexTreeVectors(ctx, c2.TreeHash, "", tqindex.NewStructuralEmbedder()); err != nil {
		t.Fatalf("IndexTreeVectors r2: %v", err)
	}

	// Repo 3: direct .graft/vectors.gtqv layout
	r3Dir := filepath.Join(root, "legacy-svc")
	if err := os.MkdirAll(filepath.Join(r3Dir, ".graft"), 0o755); err != nil {
		t.Fatalf("mkdir legacy .graft: %v", err)
	}
	directIdx := tqindex.NewIndex(filepath.Join(r3Dir, ".graft", "vectors.gtqv"), tqindex.DefaultCodec())
	if _, _, err := directIdx.UpsertChunk(ctx, tqindex.ChunkInput{
		ChunkHash:   object.Hash(strings.Repeat("1", 64)),
		Path:        "legacy/jwt.py",
		IdentityKey: "decl:function::verify_jwt_claims:0",
		Name:        "verify_jwt_claims",
		DeclKind:    "function_definition",
		Signature:   "def verify_jwt_claims(token)",
		Body:        "def verify_jwt_claims(token): return bool(token)",
	}, tqindex.NewStructuralEmbedder()); err != nil {
		t.Fatalf("UpsertChunk legacy: %v", err)
	}
	if err := directIdx.Save(); err != nil {
		t.Fatalf("Save legacy index: %v", err)
	}

	// Repo 4: workspace with NO vector index (must be skipped gracefully)
	noVecDir := filepath.Join(root, "no-vectors")
	writePlainWorkspace(t, noVecDir, map[string]string{"README.md": "# no vectors\n"})

	workspaces := map[string]string{
		"auth-svc":    r1.RootDir,
		"billing-svc": r2.RootDir,
		"legacy-svc":  r3Dir,
		"no-vectors":  noVecDir,
		"missing":     filepath.Join(root, "nonexistent"),
	}

	hits, err := SearchFederatedSemantic(ctx, workspaces, "validate jwt token signature", 5)
	if err != nil {
		t.Fatalf("SearchFederatedSemantic: %v", err)
	}
	if len(hits) < 2 {
		t.Fatalf("expected hits from multiple repos, got %d: %+v", len(hits), hits)
	}

	// Verify descending score order and cross-repo coverage.
	reposSeen := map[string]bool{}
	for i, h := range hits {
		reposSeen[h.Repo] = true
		if i > 0 && hits[i-1].Score < h.Score {
			t.Fatalf("hits not sorted by descending score: [%d]=%f < [%d]=%f", i-1, hits[i-1].Score, i, h.Score)
		}
	}
	if !reposSeen["auth-svc"] || !reposSeen["billing-svc"] || !reposSeen["legacy-svc"] {
		t.Fatalf("expected hits from auth-svc, billing-svc, and legacy-svc, got %+v", hits)
	}

	// Test deterministic tie-breaking (Repo, Path, IdentityKey) on identical content across two repos.
	identicalContent := map[string]string{
		"pkg/same.go": "package pkg\n\nfunc ComputeDigestHash(data []byte) int { return len(data) }\n",
	}
	tieZ := initTestGraftRepo(t, filepath.Join(root, "tie-z"), identicalContent)
	tieA := initTestGraftRepo(t, filepath.Join(root, "tie-a"), identicalContent)
	for _, tr := range []*repo.Repo{tieZ, tieA} {
		h, _ := tr.ResolveRef("HEAD")
		c, _ := tr.Store.ReadCommit(h)
		if _, err := tr.IndexTreeVectors(ctx, c.TreeHash, "", tqindex.NewStructuralEmbedder()); err != nil {
			t.Fatalf("IndexTreeVectors tie: %v", err)
		}
	}
	tieHits, err := SearchFederatedSemantic(ctx, map[string]string{
		"z-repo": tieZ.RootDir,
		"a-repo": tieA.RootDir,
	}, "ComputeDigestHash", 2)
	if err != nil {
		t.Fatalf("SearchFederatedSemantic tie: %v", err)
	}
	if len(tieHits) != 2 {
		t.Fatalf("expected 2 tie hits, got %+v", tieHits)
	}
	if tieHits[0].Score != tieHits[1].Score {
		t.Fatalf("expected identical scores for identical chunks, got %f vs %f", tieHits[0].Score, tieHits[1].Score)
	}
	if tieHits[0].Repo != "a-repo" || tieHits[1].Repo != "z-repo" {
		t.Fatalf("tie-breaking failed: got [%s, %s], want [a-repo, z-repo]", tieHits[0].Repo, tieHits[1].Repo)
	}

	// Empty query must fail cleanly.
	if _, err := SearchFederatedSemantic(ctx, workspaces, "   ", 5); err == nil || !strings.Contains(err.Error(), "empty query") {
		t.Fatalf("expected empty query error, got %v", err)
	}
}

func TestFederatedSemanticSearch_PackSidecarOnly(t *testing.T) {
	ctx := context.Background()
	r, err := repo.Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	packIndex := tqindex.NewIndex(filepath.Join(r.VectorPackDir(), "pack-auth.gtqv"), tqindex.DefaultCodec())
	chunk := tqindex.ChunkInput{
		ChunkHash:   object.Hash(strings.Repeat("a", 64)),
		Path:        "auth/token.go",
		IdentityKey: "decl:function::VerifyAccessToken:0",
		DeclKind:    "function",
		Signature:   "func VerifyAccessToken(token string) bool",
		Body:        "func VerifyAccessToken(token string) bool { return validateJWTSignature(token) }",
	}
	if _, _, err := packIndex.UpsertChunk(ctx, chunk, tqindex.NewStructuralEmbedder()); err != nil {
		t.Fatal(err)
	}
	if err := packIndex.Save(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.VectorsIndexPath()); !os.IsNotExist(err) {
		t.Fatalf("primary index must be absent, stat error: %v", err)
	}

	hits, err := SearchFederatedSemantic(ctx, map[string]string{"auth": r.RootDir}, "verify access token", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Repo != "auth" || hits[0].ChunkHash != chunk.ChunkHash || hits[0].Path != chunk.Path {
		t.Fatalf("sidecar-only search hits = %+v, want auth/%s (%s)", hits, chunk.Path, chunk.ChunkHash)
	}
}
