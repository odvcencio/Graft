package codegraph

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLayer1NeverImportsLayer2Coord enforces the strict architectural boundary
// separating Layer 1 (Next-Gen Chunk VCS & 206-Language CodeGraph) from
// Layer 2 (Agent Coordination & Governed Runtime in pkg/coord and pkg/coordd).
func TestLayer1NeverImportsLayer2Coord(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}

	layer1Dirs := []string{
		"pkg/object",
		"pkg/entity",
		"pkg/diff3",
		"pkg/diff",
		"pkg/merge",
		"pkg/codegraph",
		"pkg/tqindex",
		"pkg/gitbridge",
		"pkg/remote",
		"pkg/repo",
		"pkg/redact",
		"pkg/userconfig",
	}

	forbiddenPrefixes := []string{
		"github.com/odvcencio/graft/pkg/coord",
		"github.com/odvcencio/graft/pkg/coordd",
	}

	fset := token.NewFileSet()
	for _, relDir := range layer1Dirs {
		absDir := filepath.Join(repoRoot, filepath.FromSlash(relDir))
		entries, err := os.ReadDir(absDir)
		if err != nil {
			t.Fatalf("read %s: %v", relDir, err)
		}
		for _, de := range entries {
			if de.IsDir() || !strings.HasSuffix(de.Name(), ".go") || strings.HasSuffix(de.Name(), "_test.go") {
				continue
			}
			filePath := filepath.Join(absDir, de.Name())
			f, err := parser.ParseFile(fset, filePath, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatalf("parse imports in %s/%s: %v", relDir, de.Name(), err)
			}
			for _, imp := range f.Imports {
				impPath := strings.Trim(imp.Path.Value, `"`)
				for _, forbidden := range forbiddenPrefixes {
					if impPath == forbidden || strings.HasPrefix(impPath, forbidden+"/") {
						t.Errorf("Layer 1 violation: %s/%s imports Layer 2 package %q", relDir, de.Name(), impPath)
					}
				}
			}
		}
	}

	// Also verify pure VCS CLI code-intel, semantic & context entrypoints do not import pkg/coord.
	pureVCSCLIFiles := []string{
		"cmd/graft/cmd_context.go",
		"cmd/graft/cmd_mcp_codeintel.go",
		"cmd/graft/cmd_mcp_semantic.go",
		"cmd/graft/cmd_migrate.go",
		"cmd/graft/cmd_vectors.go",
	}
	for _, relFile := range pureVCSCLIFiles {
		absFile := filepath.Join(repoRoot, filepath.FromSlash(relFile))
		f, err := parser.ParseFile(fset, absFile, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse imports in %s: %v", relFile, err)
		}
		for _, imp := range f.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			for _, forbidden := range forbiddenPrefixes {
				if impPath == forbidden || strings.HasPrefix(impPath, forbidden+"/") {
					t.Errorf("CLI Layer 1 boundary violation: %s imports Layer 2 package %q", relFile, impPath)
				}
			}
		}
	}
}
