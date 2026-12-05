package codegraph

import (
	"bufio"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/odvcencio/gotreesitter/grammars"
	"github.com/odvcencio/graft/pkg/entity"
	"github.com/odvcencio/graft/pkg/repo"
)

// GoModDeps holds parsed dependency metadata from a go.mod file.
type GoModDeps struct {
	Module   string
	Requires []string
	Replaces map[string]string // module path -> local path
}

// ParseGoModDeps parses module, require, and local replace directives from go.mod.
func ParseGoModDeps(gomodPath string) (*GoModDeps, error) {
	f, err := os.Open(gomodPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	deps := &GoModDeps{Replaces: make(map[string]string)}
	scanner := bufio.NewScanner(f)
	inRequire := false
	inReplace := false

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		if line == ")" {
			inRequire = false
			inReplace = false
			continue
		}
		if strings.HasPrefix(line, "require (") || line == "require (" {
			inRequire = true
			continue
		}
		if strings.HasPrefix(line, "replace (") || line == "replace (" {
			inReplace = true
			continue
		}
		if strings.HasPrefix(line, "module ") {
			deps.Module = strings.TrimSpace(strings.TrimPrefix(line, "module "))
			continue
		}
		if strings.HasPrefix(line, "require ") && !inRequire {
			if parts := strings.Fields(line); len(parts) >= 3 {
				deps.Requires = append(deps.Requires, parts[1])
			}
			continue
		}
		if inRequire {
			if parts := strings.Fields(line); len(parts) >= 2 {
				deps.Requires = append(deps.Requires, parts[0])
			}
			continue
		}
		if strings.HasPrefix(line, "replace ") && !inReplace {
			parseReplaceLine(strings.TrimPrefix(line, "replace "), deps)
			continue
		}
		if inReplace {
			parseReplaceLine(line, deps)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return deps, nil
}

func parseReplaceLine(line string, deps *GoModDeps) {
	arrowIdx := strings.Index(line, "=>")
	if arrowIdx < 0 {
		return
	}
	leftFields := strings.Fields(strings.TrimSpace(line[:arrowIdx]))
	rightFields := strings.Fields(strings.TrimSpace(line[arrowIdx+2:]))
	if len(leftFields) == 0 || len(rightFields) == 0 {
		return
	}
	target := rightFields[0]
	if strings.HasPrefix(target, ".") || strings.HasPrefix(target, "/") || filepath.IsAbs(target) {
		deps.Replaces[leftFields[0]] = target
	}
}

// XrefIndex maps qualified symbol names ("module/pkg.Symbol") to call sites.
type XrefIndex struct {
	Refs map[string][]XrefCallSite `json:"refs"`
}

// XrefCallSite records where an imported symbol is referenced.
type XrefCallSite struct {
	File   string `json:"file"`
	Entity string `json:"entity"`
	Line   int    `json:"line"`
}

// CalleesOf returns distinct qualified symbols called from within entity.
func (idx *XrefIndex) CalleesOf(entityName string) []string {
	if idx == nil || entityName == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for symbol, sites := range idx.Refs {
		for _, s := range sites {
			if s.Entity == entityName {
				if !seen[symbol] {
					seen[symbol] = true
					out = append(out, symbol)
				}
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// CallersOf returns distinct caller entity names referencing qualifiedName.
func (idx *XrefIndex) CallersOf(qualifiedName string) []string {
	if idx == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, s := range idx.Refs[qualifiedName] {
		if s.Entity == "" || seen[s.Entity] {
			continue
		}
		seen[s.Entity] = true
		out = append(out, s.Entity)
	}
	sort.Strings(out)
	return out
}

// RefSite records an intra-repo call site keyed by enclosing entity identity.
type RefSite struct {
	FromEntity string `json:"from_entity"`
	File       string `json:"file"`
	Line       int    `json:"line"`
}

// RefIndex is a 206-language call-reference index derived from gotreesitter's
// single-pass ExtractWithFacts engine.
type RefIndex struct {
	ByCallee map[string][]RefSite `json:"by_callee"`
	ByEntity map[string][]string  `json:"by_entity"`
}

// DependentsByName returns sorted sites calling a symbol with the given bare name.
func (idx *RefIndex) DependentsByName(name string) []RefSite {
	if idx == nil {
		return nil
	}
	sites := append([]RefSite(nil), idx.ByCallee[name]...)
	sort.Slice(sites, func(i, j int) bool {
		if sites[i].File != sites[j].File {
			return sites[i].File < sites[j].File
		}
		return sites[i].FromEntity < sites[j].FromEntity
	})
	return sites
}

// CalleesByEntity returns sorted bare names called from entityKey.
func (idx *RefIndex) CalleesByEntity(entityKey string) []string {
	if idx == nil {
		return nil
	}
	names := append([]string(nil), idx.ByEntity[entityKey]...)
	sort.Strings(names)
	return names
}

// LoadOrBuildXrefIndex returns a cached Layer 1 XrefIndex for r (keyed by HEAD
// TreeHash when clean), building and caching it on first use.
func LoadOrBuildXrefIndex(r *repo.Repo) (*XrefIndex, error) {
	modulePath := ""
	if deps, err := ParseGoModDeps(filepath.Join(r.RootDir, "go.mod")); err == nil {
		modulePath = deps.Module
	}
	if isWorkingTreeCleanForCache(r) {
		if headHash, err := r.ResolveRef("HEAD"); err == nil && headHash != "" {
			if commit, cErr := r.Store.ReadCommit(headHash); cErr == nil && commit.TreeHash != "" {
				cachePath := filepath.Join(cacheDir(r), fmt.Sprintf("xrefs-%s.json", commit.TreeHash))
				if data, rErr := os.ReadFile(cachePath); rErr == nil {
					var idx XrefIndex
					if json.Unmarshal(data, &idx) == nil && idx.Refs != nil {
						return &idx, nil
					}
				}
				idx, bErr := BuildXrefIndex(r.RootDir, modulePath)
				if bErr != nil {
					return nil, bErr
				}
				_ = writeCacheJSON(cachePath, idx)
				return idx, nil
			}
		}
	}
	return BuildXrefIndex(r.RootDir, modulePath)
}

// LoadOrBuildRefIndex returns a cached Layer 1 RefIndex for r (keyed by HEAD
// TreeHash when the working tree is clean), building and caching it on first use.
func LoadOrBuildRefIndex(r *repo.Repo) (*RefIndex, error) {
	if isWorkingTreeCleanForCache(r) {
		if headHash, err := r.ResolveRef("HEAD"); err == nil && headHash != "" {
			if commit, cErr := r.Store.ReadCommit(headHash); cErr == nil && commit.TreeHash != "" {
				cachePath := filepath.Join(cacheDir(r), fmt.Sprintf("refindex-%s.json", commit.TreeHash))
				if data, rErr := os.ReadFile(cachePath); rErr == nil {
					var idx RefIndex
					if json.Unmarshal(data, &idx) == nil && idx.ByCallee != nil {
						return &idx, nil
					}
				}
				idx, bErr := BuildRefIndex(r.RootDir)
				if bErr != nil {
					return nil, bErr
				}
				_ = writeCacheJSON(cachePath, idx)
				return idx, nil
			}
		}
	}
	return BuildRefIndex(r.RootDir)
}

func isWorkingTreeCleanForCache(r *repo.Repo) bool {
	if r == nil {
		return false
	}
	st, err := r.Status()
	if err != nil {
		return false
	}
	for _, e := range st {
		if e.IndexStatus != repo.StatusClean || e.WorkStatus != repo.StatusClean {
			return false
		}
	}
	return true
}

// BuildXrefIndex scans source files under repoDir across Go and non-Go languages
// to map imported qualified symbols ("pkg.Symbol") to their call sites.
func BuildXrefIndex(repoDir string, modulePath string) (*XrefIndex, error) {
	idx := &XrefIndex{
		Refs: make(map[string][]XrefCallSite),
	}

	absDir, err := filepath.Abs(repoDir)
	if err != nil {
		return nil, fmt.Errorf("abs path: %w", err)
	}

	err = filepath.Walk(absDir, func(filePath string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		base := filepath.Base(filePath)
		if info.IsDir() {
			if strings.HasPrefix(base, ".") || base == "vendor" || base == "node_modules" || base == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if isTestFilePath(filePath) {
			return nil
		}
		langEntry := grammars.DetectLanguage(filePath)
		if langEntry == nil || entity.IsDataFormat(langEntry.Name) {
			return nil
		}

		relPath, err := filepath.Rel(absDir, filePath)
		if err != nil {
			return nil
		}
		relPath = filepath.ToSlash(relPath)

		source, err := os.ReadFile(filePath)
		if err != nil {
			return nil
		}

		if strings.HasSuffix(relPath, ".go") {
			refs, gErr := extractGoXrefs(relPath, source)
			if gErr == nil {
				for qualName, sites := range refs {
					idx.Refs[qualName] = append(idx.Refs[qualName], sites...)
				}
			}
			return nil
		}

		// Multi-language import-qualified xrefs via gotreesitter ExtractWithFacts!
		facts, fErr := entity.ExtractWithFacts(relPath, source, entity.ExtractOptions{})
		if fErr != nil || len(facts.Imports) == 0 || len(facts.References) == 0 {
			return nil
		}
		aliasToModule := make(map[string]string)
		directImportedSymbol := make(map[string]string)
		for _, imp := range facts.Imports {
			modPath := resolveImportModulePath(relPath, imp, modulePath)
			if modPath == "" {
				continue
			}
			if imp.Name != "" {
				localName := imp.Name
				if imp.Alias != "" {
					localName = imp.Alias
				}
				directImportedSymbol[localName] = modPath + "." + imp.Name
			} else {
				alias := imp.Alias
				if alias == "" {
					parts := strings.Split(strings.Trim(modPath, "/."), "/")
					alias = parts[len(parts)-1]
				}
				if alias != "" {
					aliasToModule[alias] = modPath
				}
			}
		}

		entityDisplay := make(map[string]string, len(facts.EntityList.Entities))
		for i := range facts.EntityList.Entities {
			e := &facts.EntityList.Entities[i]
			if e.Kind == entity.KindDeclaration {
				disp := e.Name
				if e.Receiver != "" {
					disp = e.Receiver + "." + e.Name
				}
				entityDisplay[e.IdentityKey()] = disp
			}
		}

		for _, ref := range facts.References {
			var qual string
			if ref.Receiver != "" {
				if mod, ok := aliasToModule[ref.Receiver]; ok {
					qual = mod + "." + ref.Callee
				}
			} else if targetQual, ok := directImportedSymbol[ref.Callee]; ok {
				qual = targetQual
			}
			if qual == "" {
				continue
			}
			encl := entityDisplay[ref.FromEntity]
			if encl == "" {
				encl = "<top-level>"
			}
			idx.Refs[qual] = append(idx.Refs[qual], XrefCallSite{
				File:   relPath,
				Entity: encl,
				Line:   ref.Line,
			})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk repo: %w", err)
	}
	return idx, nil
}

func resolveImportModulePath(relFile string, imp entity.ImportSpec, _ string) string {
	raw := imp.From
	if raw == "" {
		raw = imp.Path
	}
	raw = strings.Trim(raw, "\"'`")
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, ".") {
		return path.Clean(path.Join(path.Dir(relFile), raw))
	}
	return strings.ReplaceAll(raw, "::", "/")
}

func extractGoXrefs(filename string, source []byte) (map[string][]XrefCallSite, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, source, 0)
	if err != nil {
		return nil, err
	}

	imports := make(map[string]string)
	for _, imp := range f.Imports {
		importPath := strings.Trim(imp.Path.Value, `"`)
		var alias string
		if imp.Name != nil {
			alias = imp.Name.Name
			if alias == "_" || alias == "." {
				continue
			}
		} else {
			parts := strings.Split(importPath, "/")
			alias = parts[len(parts)-1]
		}
		imports[alias] = importPath
	}
	if len(imports) == 0 {
		return nil, nil
	}

	funcName := buildGoFuncPositionMap(f, fset)
	refs := make(map[string][]XrefCallSite)

	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		ident, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		importPath, ok := imports[ident.Name]
		if !ok {
			return true
		}
		pos := fset.Position(sel.Pos())
		qualName := importPath + "." + sel.Sel.Name
		refs[qualName] = append(refs[qualName], XrefCallSite{
			File:   filename,
			Entity: funcName(pos),
			Line:   pos.Line,
		})
		return true
	})

	return refs, nil
}

func buildGoFuncPositionMap(f *ast.File, fset *token.FileSet) func(token.Position) string {
	type funcRange struct {
		name  string
		start int
		end   int
	}
	var ranges []funcRange
	for _, decl := range f.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		name := fd.Name.Name
		if fd.Recv != nil && len(fd.Recv.List) > 0 {
			recv := strings.TrimPrefix(GoTypeString(fd.Recv.List[0].Type), "*")
			name = recv + "." + name
		}
		ranges = append(ranges, funcRange{
			name:  name,
			start: fset.Position(fd.Pos()).Line,
			end:   fset.Position(fd.End()).Line,
		})
	}
	return func(pos token.Position) string {
		for _, r := range ranges {
			if pos.Line >= r.start && pos.Line <= r.end {
				return r.name
			}
		}
		return "<top-level>"
	}
}

// BuildRefIndex walks repoRoot across all 206 gotreesitter-supported code
// languages and builds forward (entity->callees) and reverse (callee->sites) maps.
func BuildRefIndex(repoRoot string) (*RefIndex, error) {
	idx := &RefIndex{
		ByCallee: map[string][]RefSite{},
		ByEntity: map[string][]string{},
	}
	calleeSeen := map[string]map[string]bool{}
	entitySeen := map[string]map[string]bool{}

	err := filepath.Walk(repoRoot, func(filePath string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		base := filepath.Base(filePath)
		if info.IsDir() {
			if strings.HasPrefix(base, ".") || base == "vendor" || base == "node_modules" || base == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		langEntry := grammars.DetectLanguage(filePath)
		if langEntry == nil || entity.IsDataFormat(langEntry.Name) {
			return nil
		}
		rel, err := filepath.Rel(repoRoot, filePath)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		source, err := os.ReadFile(filePath)
		if err != nil {
			return nil
		}
		refs, err := entity.ExtractReferences(rel, source)
		if err != nil {
			return nil
		}
		for _, r := range refs {
			if calleeSeen[r.Callee] == nil {
				calleeSeen[r.Callee] = map[string]bool{}
			}
			siteKey := r.FromEntity + "\x00" + rel
			if !calleeSeen[r.Callee][siteKey] {
				calleeSeen[r.Callee][siteKey] = true
				idx.ByCallee[r.Callee] = append(idx.ByCallee[r.Callee], RefSite{
					FromEntity: r.FromEntity,
					File:       rel,
					Line:       r.Line,
				})
			}
			if entitySeen[r.FromEntity] == nil {
				entitySeen[r.FromEntity] = map[string]bool{}
			}
			if !entitySeen[r.FromEntity][r.Callee] {
				entitySeen[r.FromEntity][r.Callee] = true
				idx.ByEntity[r.FromEntity] = append(idx.ByEntity[r.FromEntity], r.Callee)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return idx, nil
}
