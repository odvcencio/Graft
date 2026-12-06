package codegraph

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/odvcencio/gotreesitter/grammars"
	"github.com/odvcencio/graft/pkg/entity"
	"github.com/odvcencio/graft/pkg/repo"
)

// EstimateTokens returns a deterministic ~4-bytes-per-token ceiling estimate.
func EstimateTokens(s string) int {
	if len(s) == 0 {
		return 0
	}
	return (len(s) + 3) / 4
}

// QualifiedSymbolName builds "module/pkg/dir.Name" for xref lookups.
func QualifiedSymbolName(modulePath, pkgDir, name string) string {
	if pkgDir == "." {
		pkgDir = ""
	}
	switch {
	case modulePath != "" && pkgDir != "":
		return modulePath + "/" + pkgDir + "." + name
	case modulePath != "":
		return modulePath + "." + name
	case pkgDir != "":
		return pkgDir + "." + name
	default:
		return name
	}
}

// ContextSection represents one entity packed into an LLM context window.
type ContextSection struct {
	Name          string `json:"name"`
	Signature     string `json:"signature,omitempty"`
	Body          string `json:"body,omitempty"`
	SignatureOnly bool   `json:"signature_only"`
}

// EntityContextResult is a token-budgeted structural context window around Target.
type EntityContextResult struct {
	Target       ContextSection   `json:"target"`
	Dependencies []ContextSection `json:"dependencies"`
	Dependents   []ContextSection `json:"dependents"`
	BudgetTokens int              `json:"budget_tokens"`
	UsedTokens   int              `json:"used_tokens"`
	Truncated    bool             `json:"truncated"`
}

// AssembleEntityContext packs target + dependencies + dependents into budgetTokens.
func AssembleEntityContext(target ContextSection, deps, dependents []ContextSection, budgetTokens int) EntityContextResult {
	res := EntityContextResult{
		Target:       target,
		BudgetTokens: budgetTokens,
	}
	res.Target.SignatureOnly = false
	used := EstimateTokens(target.Body)

	pack := func(sections []ContextSection) []ContextSection {
		var out []ContextSection
		for _, sec := range sections {
			remaining := budgetTokens - used
			switch {
			case EstimateTokens(sec.Body) <= remaining:
				sec.SignatureOnly = false
				used += EstimateTokens(sec.Body)
				out = append(out, sec)
			case EstimateTokens(sec.Signature) <= remaining:
				sec.Body = ""
				sec.SignatureOnly = true
				used += EstimateTokens(sec.Signature)
				res.Truncated = true
				out = append(out, sec)
			default:
				res.Truncated = true
			}
		}
		return out
	}

	res.Dependencies = pack(deps)
	res.Dependents = pack(dependents)
	res.UsedTokens = used
	return res
}

// SymbolDef is a language-neutral declaration indexed in a repository.
type SymbolDef struct {
	File      string
	PkgDir    string
	Language  string
	Name      string
	Receiver  string
	DeclKind  string
	Signature string
	StartLine int
	EndLine   int
	Body      string
	Key       string
}

func (d SymbolDef) DisplayName() string {
	if recv := normalizeReceiverType(d.Receiver); recv != "" {
		return recv + "." + d.Name
	}
	return d.Name
}

func (d SymbolDef) Section() ContextSection {
	return ContextSection{
		Name:      d.File + "::" + d.DisplayName(),
		Signature: d.Signature,
		Body:      d.Body,
	}
}

// SearchSymbols searches declarations across all 206 supported tree-sitter code
// languages in r (preferring working tree files so unstaged edits are visible).
func SearchSymbols(r *repo.Repo, pattern, kindFilter string, limit int) ([]SymbolDef, error) {
	if limit <= 0 {
		limit = 50
	}
	patternLower := strings.ToLower(pattern)
	var matches []SymbolDef

	err := filepath.Walk(r.RootDir, func(filePath string, info os.FileInfo, walkErr error) error {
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
		if len(matches) >= limit {
			return filepath.SkipAll
		}

		relPath, err := filepath.Rel(r.RootDir, filePath)
		if err != nil {
			return nil
		}
		relPath = filepath.ToSlash(relPath)

		source, err := os.ReadFile(filePath)
		if err != nil {
			return nil
		}
		el, err := entity.Extract(relPath, source)
		if err != nil {
			return nil
		}
		for i := range el.Entities {
			e := &el.Entities[i]
			if e.Kind != entity.KindDeclaration || e.Name == "" {
				continue
			}
			if !strings.Contains(strings.ToLower(e.Name), patternLower) {
				continue
			}
			if kindFilter != "" && !MatchesDeclarationKindFilter(*e, kindFilter) {
				continue
			}
			matches = append(matches, SymbolDef{
				File:      relPath,
				PkgDir:    pkgDirOfPath(relPath),
				Language:  el.Language,
				Name:      e.Name,
				Receiver:  e.Receiver,
				DeclKind:  e.DeclKind,
				Signature: e.Signature,
				StartLine: e.StartLine,
				EndLine:   e.EndLine,
				Body:      string(e.Body),
				Key:       e.IdentityKey(),
			})
			if len(matches) >= limit {
				return filepath.SkipAll
			}
		}
		return nil
	})
	if err != nil && err != filepath.SkipAll {
		return nil, fmt.Errorf("walk repo: %w", err)
	}
	return matches, nil
}

// MatchesDeclarationKindFilter matches common kind shorthands against DeclKind.
func MatchesDeclarationKindFilter(e entity.Entity, filter string) bool {
	switch strings.ToLower(filter) {
	case "function", "func":
		return e.DeclKind == "function_declaration" || e.DeclKind == "function_definition" || e.DeclKind == "function_item"
	case "type":
		return e.DeclKind == "type_declaration" || e.DeclKind == "type_spec"
	case "method":
		return e.DeclKind == "method_declaration" || e.DeclKind == "method_definition"
	case "var":
		return e.DeclKind == "var_declaration"
	case "const":
		return e.DeclKind == "const_declaration"
	case "class":
		return e.DeclKind == "class_declaration" || e.DeclKind == "class_definition"
	case "struct":
		return e.DeclKind == "struct_item" || e.DeclKind == "struct_declaration"
	case "interface":
		return e.DeclKind == "interface_declaration"
	}
	return strings.Contains(strings.ToLower(e.DeclKind), strings.ToLower(filter))
}

// BuildEntityContext resolves <path::entity> and assembles a token-budgeted
// structural context window using pure Layer 1 VCS & codegraph indices.
func BuildEntityContext(r *repo.Repo, selector string, budget int) (*EntityContextResult, error) {
	file, sel, err := splitContextSelector(selector)
	if err != nil {
		return nil, err
	}
	root := r.RootDir

	modulePath := ""
	if deps, err := ParseGoModDeps(filepath.Join(root, "go.mod")); err == nil {
		modulePath = deps.Module
	}

	target, targetRefs, ok := resolveContextTargetAndRefs(root, file, sel)
	if !ok {
		return nil, fmt.Errorf("entity %q not found in %s", sel, file)
	}

	defs, err := buildRepoDeclIndex(r)
	if err != nil {
		return nil, fmt.Errorf("index declarations: %w", err)
	}

	xrefIdx, err := LoadOrBuildXrefIndex(r)
	if err != nil {
		return nil, err
	}

	enclosing := target.DisplayName()
	var depSections []ContextSection
	seenDep := map[string]bool{}
	addDep := func(s ContextSection) {
		if seenDep[s.Name] {
			return
		}
		seenDep[s.Name] = true
		depSections = append(depSections, s)
	}
	for _, qual := range xrefIdx.CalleesOf(enclosing) {
		if d, found := lookupQualifiedDef(defs, qual, modulePath); found {
			addDep(d.Section())
		} else {
			addDep(ContextSection{Name: qual, Signature: qual, SignatureOnly: true})
		}
	}

	for _, rf := range targetRefs {
		if (rf.FromEntity != target.Key && !strings.HasPrefix(rf.FromEntity, target.Key+"#sub:")) || rf.Callee == target.Name {
			continue
		}
		if d, found := lookupEnclosingDef(defs, rf.Callee); found {
			addDep(d.Section())
		}
	}

	qualTarget := QualifiedSymbolName(modulePath, pkgDirOfPath(file), target.Name)
	var depnSections []ContextSection
	seenDepn := map[string]bool{}
	addDependent := func(s ContextSection) {
		if seenDepn[s.Name] {
			return
		}
		seenDepn[s.Name] = true
		depnSections = append(depnSections, s)
	}
	for _, encl := range xrefIdx.CallersOf(qualTarget) {
		if d, found := lookupEnclosingDef(defs, encl); found {
			addDependent(d.Section())
		} else {
			addDependent(ContextSection{Name: encl, Signature: encl, SignatureOnly: true})
		}
	}

	if refIdx, rErr := LoadOrBuildRefIndex(r); rErr == nil {
		for _, site := range refIdx.DependentsByName(target.Name) {
			callerName := DeclNameFromIdentityKey(site.FromEntity)
			if callerName == "" || callerName == target.Name {
				continue
			}
			if d, found := lookupDefByNameAndFile(defs, callerName, site.File); found {
				addDependent(d.Section())
			}
		}
	}

	res := AssembleEntityContext(target.Section(), depSections, depnSections, budget)
	return &res, nil
}

func splitContextSelector(selector string) (file, entity string, err error) {
	file, entity, ok := strings.Cut(selector, "::")
	if !ok || file == "" || entity == "" {
		return "", "", fmt.Errorf("selector must be <path::entity>, got %q", selector)
	}
	return filepath.ToSlash(file), entity, nil
}

func resolveContextTargetAndRefs(root, file, sel string) (SymbolDef, []entity.Reference, bool) {
	cleanRoot, err := filepath.Abs(root)
	if err != nil {
		return SymbolDef{}, nil, false
	}
	abs, err := filepath.Abs(filepath.Join(cleanRoot, filepath.FromSlash(file)))
	if err != nil {
		return SymbolDef{}, nil, false
	}
	rel, err := filepath.Rel(cleanRoot, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return SymbolDef{}, nil, false
	}
	source, err := os.ReadFile(abs)
	if err != nil {
		return SymbolDef{}, nil, false
	}
	facts, err := entity.ExtractWithFacts(file, source, entity.ExtractOptions{})
	if err != nil || facts.EntityList == nil {
		return SymbolDef{}, nil, false
	}
	el := facts.EntityList
	for i := range el.Entities {
		e := &el.Entities[i]
		if e.Kind != entity.KindDeclaration {
			continue
		}
		if e.IdentityKey() == sel || e.Name == sel {
			return SymbolDef{
				File:      file,
				PkgDir:    pkgDirOfPath(file),
				Language:  el.Language,
				Name:      e.Name,
				Receiver:  e.Receiver,
				DeclKind:  e.DeclKind,
				Signature: e.Signature,
				StartLine: e.StartLine,
				EndLine:   e.EndLine,
				Body:      string(e.Body),
				Key:       e.IdentityKey(),
			}, facts.References, true
		}
	}
	return SymbolDef{}, nil, false
}

func buildRepoDeclIndex(r *repo.Repo) (map[string][]SymbolDef, error) {
	defs := make(map[string][]SymbolDef)
	err := filepath.Walk(r.RootDir, func(filePath string, info os.FileInfo, walkErr error) error {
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
		rel, err := filepath.Rel(r.RootDir, filePath)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		source, err := os.ReadFile(filePath)
		if err != nil {
			return nil
		}
		el, err := entity.Extract(rel, source)
		if err != nil {
			return nil
		}
		for i := range el.Entities {
			e := &el.Entities[i]
			if e.Kind != entity.KindDeclaration || e.Name == "" {
				continue
			}
			defs[e.Name] = append(defs[e.Name], SymbolDef{
				File:      rel,
				PkgDir:    pkgDirOfPath(rel),
				Language:  el.Language,
				Name:      e.Name,
				Receiver:  e.Receiver,
				DeclKind:  e.DeclKind,
				Signature: e.Signature,
				StartLine: e.StartLine,
				EndLine:   e.EndLine,
				Body:      string(e.Body),
				Key:       e.IdentityKey(),
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return defs, nil
}

// DeclNameFromIdentityKey extracts the parent/declaration name from a Graft
// declaration or sub-chunk identity key.
func DeclNameFromIdentityKey(key string) string {
	if !strings.HasPrefix(key, "decl:") {
		return ""
	}
	if subIdx := strings.Index(key, "#sub:"); subIdx >= 0 {
		key = key[:subIdx]
	}
	parts := strings.SplitN(key, ":", 5)
	if len(parts) >= 4 {
		return parts[3]
	}
	return ""
}

func lookupQualifiedDef(defs map[string][]SymbolDef, qual, modulePath string) (SymbolDef, bool) {
	dot := strings.LastIndex(qual, ".")
	if dot < 0 {
		return SymbolDef{}, false
	}
	name := qual[dot+1:]
	cands := defs[name]
	for _, d := range cands {
		if QualifiedSymbolName(modulePath, d.PkgDir, d.Name) == qual {
			return d, true
		}
	}
	if len(cands) > 0 {
		return cands[0], true
	}
	return SymbolDef{}, false
}

func lookupEnclosingDef(defs map[string][]SymbolDef, encl string) (SymbolDef, bool) {
	name, recv := encl, ""
	if i := strings.LastIndex(encl, "."); i >= 0 {
		recv, name = normalizeReceiverType(encl[:i]), encl[i+1:]
	}
	cands := defs[name]
	for _, d := range cands {
		if recv == "" || normalizeReceiverType(d.Receiver) == recv {
			return d, true
		}
	}
	if len(cands) > 0 {
		return cands[0], true
	}
	return SymbolDef{}, false
}

func normalizeReceiverType(recv string) string {
	s := strings.TrimSpace(recv)
	s = strings.TrimPrefix(s, "(")
	s = strings.TrimSuffix(s, ")")
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	typePart := fields[len(fields)-1]
	typePart = strings.TrimLeft(typePart, "*")
	if idx := strings.IndexByte(typePart, '['); idx > 0 {
		typePart = typePart[:idx]
	}
	return typePart
}

func lookupDefByNameAndFile(defs map[string][]SymbolDef, name, file string) (SymbolDef, bool) {
	cands := defs[name]
	for _, d := range cands {
		if d.File == file {
			return d, true
		}
	}
	if len(cands) > 0 {
		return cands[0], true
	}
	return SymbolDef{}, false
}

func pkgDirOfPath(relFile string) string {
	dir := filepath.ToSlash(filepath.Dir(relFile))
	if dir == "." {
		return ""
	}
	return dir
}
