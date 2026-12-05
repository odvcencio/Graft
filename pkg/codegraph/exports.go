// Package codegraph provides Graft's Layer 1 (pure VCS) 206-language symbol,
// export, cross-reference, call-graph, and token-budgeted context engine.
// It has zero dependency on agent coordination (pkg/coord, pkg/coordd).
package codegraph

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/odvcencio/gotreesitter/grammars"
	"github.com/odvcencio/graft/pkg/entity"
	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/repo"
)

// ExportIndex maps package/directory paths to their exported entities across languages.
type ExportIndex struct {
	Packages map[string]map[string]ExportedEntity `json:"packages"`
}

// ExportedEntity describes a single exported/public symbol in a package or module.
type ExportedEntity struct {
	Key           string `json:"key"`
	Signature     string `json:"signature"`
	SignatureHash string `json:"signature_hash,omitempty"`
	Language      string `json:"language,omitempty"`
	File          string `json:"file"`
	Hash          string `json:"hash"`
}

func cacheDir(r *repo.Repo) string {
	return filepath.Join(r.GraftDir, "cache", "codegraph")
}

// LoadOrBuildExportIndex returns a cached ExportIndex for HEAD's TreeHash, or
// builds and caches it on a miss.
func LoadOrBuildExportIndex(r *repo.Repo) (*ExportIndex, error) {
	headHash, err := r.ResolveRef("HEAD")
	if err == nil && headHash != "" {
		if commit, cErr := r.Store.ReadCommit(headHash); cErr == nil && commit.TreeHash != "" {
			cachePath := filepath.Join(cacheDir(r), fmt.Sprintf("exports-%s.json", commit.TreeHash))
			if data, rErr := os.ReadFile(cachePath); rErr == nil {
				var idx ExportIndex
				if json.Unmarshal(data, &idx) == nil && idx.Packages != nil {
					return &idx, nil
				}
			}
			idx, bErr := BuildExportIndexAtTree(r, commit.TreeHash)
			if bErr != nil {
				return nil, bErr
			}
			_ = writeCacheJSON(cachePath, idx)
			return idx, nil
		}
	}
	return BuildExportIndex(r)
}

// BuildExportIndex scans the HEAD commit tree across all supported languages
// and builds an index of exported/public symbols.
func BuildExportIndex(r *repo.Repo) (*ExportIndex, error) {
	headHash, err := r.ResolveRef("HEAD")
	if err != nil {
		return nil, fmt.Errorf("resolve HEAD: %w", err)
	}
	commit, err := r.Store.ReadCommit(headHash)
	if err != nil {
		return nil, fmt.Errorf("read HEAD commit: %w", err)
	}
	return BuildExportIndexAtTree(r, commit.TreeHash)
}

// BuildExportIndexAtTree builds a multi-language ExportIndex directly from a
// committed TreeHash, reusing persisted v2 chunk metadata wherever available.
func BuildExportIndexAtTree(r *repo.Repo, treeHash object.Hash) (*ExportIndex, error) {
	entries, err := r.FlattenTree(treeHash)
	if err != nil {
		return nil, fmt.Errorf("flatten tree: %w", err)
	}

	idx := &ExportIndex{
		Packages: make(map[string]map[string]ExportedEntity),
	}

	for _, entry := range entries {
		if isTestFilePath(entry.Path) {
			continue
		}
		langEntry := grammars.DetectLanguage(entry.Path)
		if langEntry == nil || entity.IsDataFormat(langEntry.Name) {
			continue
		}

		pkgDir := path.Dir(entry.Path)
		if pkgDir == "." {
			pkgDir = ""
		}

		if strings.HasSuffix(entry.Path, ".go") {
			blob, err := r.Store.ReadBlob(entry.BlobHash)
			if err != nil {
				continue
			}
			exported, err := extractGoExportedSymbols(entry.Path, blob.Data, string(entry.BlobHash))
			if err != nil || len(exported) == 0 {
				continue
			}
			if idx.Packages[pkgDir] == nil {
				idx.Packages[pkgDir] = make(map[string]ExportedEntity)
			}
			for _, exp := range exported {
				exp.File = entry.Path
				idx.Packages[pkgDir][exp.Key] = exp
			}
			continue
		}

		// All non-Go tree-sitter languages: use persisted v2 EntityList directly!
		el, _, err := r.ReadOrExtractEntityList(entry)
		if err != nil || el == nil {
			continue
		}
		for i := range el.Entities {
			ent := &el.Entities[i]
			if ent.Kind != entity.KindDeclaration || ent.IsSubChunk() || ent.Name == "" {
				continue
			}
			if !IsSymbolExported(el.Language, ent.Name, ent.DeclKind, ent.Body) {
				continue
			}
			key := exportKeyForEntity(ent)
			if idx.Packages[pkgDir] == nil {
				idx.Packages[pkgDir] = make(map[string]ExportedEntity)
			}
			idx.Packages[pkgDir][key] = ExportedEntity{
				Key:           key,
				Signature:     ent.Signature,
				SignatureHash: ent.SignatureHash,
				Language:      el.Language,
				File:          entry.Path,
				Hash:          string(entry.BlobHash),
			}
		}
	}

	return idx, nil
}

// IsSymbolExported determines whether a top-level declaration is part of its
// module/package's public surface according to language visibility conventions.
func IsSymbolExported(lang, name, declKind string, body []byte) bool {
	if name == "" {
		return false
	}
	switch lang {
	case "go":
		return IsGoExported(name)
	case "rust":
		trimmed := strings.TrimSpace(string(body))
		return strings.HasPrefix(trimmed, "pub ") || strings.HasPrefix(trimmed, "pub(")
	case "typescript", "tsx", "javascript", "jsx":
		if declKind == "export_statement" {
			return true
		}
		trimmed := strings.TrimSpace(string(body))
		return strings.HasPrefix(trimmed, "export ")
	case "python":
		return !strings.HasPrefix(name, "_")
	case "java", "c_sharp":
		trimmed := strings.TrimSpace(string(body))
		return strings.Contains(trimmed, "public ") || declKind == "interface_declaration"
	default:
		return !strings.HasPrefix(name, "_")
	}
}

// IsGoExported reports whether a Go identifier starts with an uppercase letter.
func IsGoExported(name string) bool {
	r, _ := utf8.DecodeRuneInString(name)
	return unicode.IsUpper(r)
}

func isTestFilePath(p string) bool {
	base := path.Base(p)
	return strings.HasSuffix(base, "_test.go") ||
		strings.HasSuffix(base, ".test.ts") ||
		strings.HasSuffix(base, ".spec.ts") ||
		strings.HasSuffix(base, ".test.js") ||
		strings.HasSuffix(base, ".spec.js") ||
		strings.HasPrefix(base, "test_")
}

func exportKeyForEntity(ent *entity.Entity) string {
	switch {
	case ent.Receiver != "":
		recv := strings.TrimPrefix(strings.TrimSpace(ent.Receiver), "*")
		if fields := strings.Fields(recv); len(fields) > 0 {
			recv = strings.TrimPrefix(fields[len(fields)-1], "*")
		}
		return "method:" + recv + "." + ent.Name
	case strings.Contains(ent.DeclKind, "type") || strings.Contains(ent.DeclKind, "struct") ||
		strings.Contains(ent.DeclKind, "class") || strings.Contains(ent.DeclKind, "interface") ||
		strings.Contains(ent.DeclKind, "enum") || strings.Contains(ent.DeclKind, "trait"):
		return "type:" + ent.Name
	case strings.Contains(ent.DeclKind, "const"):
		return "const:" + ent.Name
	case strings.Contains(ent.DeclKind, "var") || strings.Contains(ent.DeclKind, "lexical"):
		return "var:" + ent.Name
	default:
		return "func:" + ent.Name
	}
}

func extractGoExportedSymbols(filename string, source []byte, blobHash string) ([]ExportedEntity, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, source, parser.ParseComments)
	if err != nil {
		return nil, err
	}

	var result []ExportedEntity
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			name := d.Name.Name
			if !IsGoExported(name) {
				continue
			}
			sig := goFuncSignature(d)
			key := goFuncKey(d)
			result = append(result, ExportedEntity{
				Key:           key,
				Signature:     sig,
				SignatureHash: entity.ComputeSignatureHash(sig),
				Language:      "go",
				Hash:          blobHash,
			})

		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					if !IsGoExported(s.Name.Name) {
						continue
					}
					sig := "type " + s.Name.Name
					result = append(result, ExportedEntity{
						Key:           "type:" + s.Name.Name,
						Signature:     sig,
						SignatureHash: entity.ComputeSignatureHash(sig),
						Language:      "go",
						Hash:          blobHash,
					})
				case *ast.ValueSpec:
					for _, ident := range s.Names {
						if !IsGoExported(ident.Name) {
							continue
						}
						kind := "var"
						if d.Tok == token.CONST {
							kind = "const"
						}
						sig := kind + " " + ident.Name
						result = append(result, ExportedEntity{
							Key:           kind + ":" + ident.Name,
							Signature:     sig,
							SignatureHash: entity.ComputeSignatureHash(sig),
							Language:      "go",
							Hash:          blobHash,
						})
					}
				}
			}
		}
	}
	return result, nil
}

func goFuncSignature(d *ast.FuncDecl) string {
	var b strings.Builder
	b.WriteString("func ")
	if d.Recv != nil && len(d.Recv.List) > 0 {
		b.WriteString("(")
		for i, field := range d.Recv.List {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(GoTypeString(field.Type))
		}
		b.WriteString(") ")
	}
	b.WriteString(d.Name.Name)
	b.WriteString("(")
	if d.Type.Params != nil {
		writeGoFieldList(&b, d.Type.Params.List)
	}
	b.WriteString(")")
	if d.Type.Results != nil && len(d.Type.Results.List) > 0 {
		b.WriteString(" ")
		if len(d.Type.Results.List) == 1 && len(d.Type.Results.List[0].Names) == 0 {
			b.WriteString(GoTypeString(d.Type.Results.List[0].Type))
		} else {
			b.WriteString("(")
			writeGoFieldList(&b, d.Type.Results.List)
			b.WriteString(")")
		}
	}
	return b.String()
}

func goFuncKey(d *ast.FuncDecl) string {
	if d.Recv != nil && len(d.Recv.List) > 0 {
		recv := strings.TrimPrefix(GoTypeString(d.Recv.List[0].Type), "*")
		return "method:" + recv + "." + d.Name.Name
	}
	return "func:" + d.Name.Name
}

// GoTypeString renders a Go AST type expression into canonical compact form.
func GoTypeString(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return "*" + GoTypeString(t.X)
	case *ast.SelectorExpr:
		return GoTypeString(t.X) + "." + t.Sel.Name
	case *ast.ArrayType:
		if t.Len == nil {
			return "[]" + GoTypeString(t.Elt)
		}
		return "[...]" + GoTypeString(t.Elt)
	case *ast.MapType:
		return "map[" + GoTypeString(t.Key) + "]" + GoTypeString(t.Value)
	case *ast.InterfaceType:
		return "interface{}"
	case *ast.Ellipsis:
		return "..." + GoTypeString(t.Elt)
	case *ast.FuncType:
		return "func(...)"
	case *ast.ChanType:
		return "chan " + GoTypeString(t.Value)
	default:
		return "?"
	}
}

func writeGoFieldList(b *strings.Builder, fields []*ast.Field) {
	first := true
	for _, field := range fields {
		ts := GoTypeString(field.Type)
		if len(field.Names) == 0 {
			if !first {
				b.WriteString(", ")
			}
			b.WriteString(ts)
			first = false
		} else {
			for _, name := range field.Names {
				if !first {
					b.WriteString(", ")
				}
				b.WriteString(name.Name + " " + ts)
				first = false
			}
		}
	}
}

func writeCacheJSON(cachePath string, v any) error {
	dir := filepath.Dir(cachePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-cache-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, cachePath); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
