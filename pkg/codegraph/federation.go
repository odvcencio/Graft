package codegraph

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/odvcencio/gotreesitter/grammars"
	"github.com/odvcencio/graft/pkg/entity"
	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/repo"
	"github.com/odvcencio/graft/pkg/tqindex"
)

// FederatedRepo holds the Layer 1 multi-language symbol, export, and
// cross-reference indices for a single repository inside a FederatedGraph.
type FederatedRepo struct {
	Name       string
	RootPath   string
	ModulePath string
	Exports    *ExportIndex
	Symbols    []SymbolDef
	Xrefs      *XrefIndex
	Refs       *RefIndex

	// Precomputed lookup sets for fast cross-repo impact analysis.
	localSymbolNames map[string]bool
	localSymbolFiles map[string][]string // symbolName -> relative file paths in this repo
	exportedKeys     map[string]bool     // normalized export keys ("func:Foo", etc.) and bare names
	exportPkgDirs    map[string]bool
	exportFileStems  map[string]bool
}

// FederatedGraph indexes exported symbols, all defined declarations, and
// multi-language cross-references across a deterministic sorted set of
// repositories (repoName -> repoRootPath).
type FederatedGraph struct {
	RepoNames  []string                  // deterministic sorted workspace names
	Workspaces map[string]string         // repoName -> cleaned absolute root path
	Repos      map[string]*FederatedRepo // repoName -> per-repo indices
	Warnings   []string                  // non-fatal warnings for skipped/inaccessible workspaces
}

// FederatedSymbolHit represents a matching symbol definition or export found
// across repositories in a FederatedGraph.
type FederatedSymbolHit struct {
	Repo      string `json:"repo"`
	File      string `json:"file"`
	PkgDir    string `json:"pkg_dir,omitempty"`
	Language  string `json:"language,omitempty"`
	Name      string `json:"name"`
	Receiver  string `json:"receiver,omitempty"`
	DeclKind  string `json:"decl_kind,omitempty"`
	Signature string `json:"signature,omitempty"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
	Key       string `json:"key"`
	Exported  bool   `json:"exported"`
}

// FederatedImpactHit represents a cross-repository caller referencing a symbol
// exported or defined in another repository.
type FederatedImpactHit struct {
	SourceRepo   string `json:"source_repo"`
	SourceSymbol string `json:"source_symbol"`
	TargetRepo   string `json:"target_repo"`
	File         string `json:"file"`
	Entity       string `json:"entity"`
	Line         int    `json:"line"`
	QualifiedRef string `json:"qualified_ref,omitempty"`
	Language     string `json:"language,omitempty"`
}

// FederatedSemanticHit holds a ranked semantic vector match from a workspace's
// TurboQuant GTQV index merged across multiple repositories.
type FederatedSemanticHit struct {
	Repo          string      `json:"repo"`
	ChunkHash     object.Hash `json:"chunk_hash"`
	Path          string      `json:"path"`
	IdentityKey   string      `json:"identity_key"`
	DeclKind      string      `json:"decl_kind,omitempty"`
	Signature     string      `json:"signature,omitempty"`
	Score         float32     `json:"score"`
	Tier          uint8       `json:"tier"`
	SemanticDrift float32     `json:"semantic_drift,omitempty"`
}

// BuildFederatedGraph builds per-repo Layer 1 export, symbol, and cross-reference
// indices across all 206 gotreesitter languages for the provided workspaces map
// (repoName -> repoRootPath). Inaccessible or non-directory workspaces are skipped
// gracefully with warnings recorded on the returned FederatedGraph.
func BuildFederatedGraph(workspaces map[string]string) (*FederatedGraph, error) {
	fg := &FederatedGraph{
		Workspaces: make(map[string]string),
		Repos:      make(map[string]*FederatedRepo),
	}
	if len(workspaces) == 0 {
		return fg, nil
	}

	names := make([]string, 0, len(workspaces))
	for name := range workspaces {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, rawName := range names {
		repoName := strings.TrimSpace(rawName)
		rawPath := strings.TrimSpace(workspaces[rawName])
		if repoName == "" {
			fg.Warnings = append(fg.Warnings, "skipped workspace with empty name")
			continue
		}
		if rawPath == "" {
			fg.Warnings = append(fg.Warnings, fmt.Sprintf("workspace %q: empty path", repoName))
			continue
		}
		absPath, err := filepath.Abs(rawPath)
		if err != nil {
			fg.Warnings = append(fg.Warnings, fmt.Sprintf("workspace %q: resolve path %q: %v", repoName, rawPath, err))
			continue
		}
		absPath = filepath.Clean(absPath)

		info, err := os.Stat(absPath)
		if err != nil {
			fg.Warnings = append(fg.Warnings, fmt.Sprintf("workspace %q: path %q inaccessible: %v", repoName, absPath, err))
			continue
		}
		if !info.IsDir() {
			fg.Warnings = append(fg.Warnings, fmt.Sprintf("workspace %q: path %q is not a directory", repoName, absPath))
			continue
		}
		if _, err := os.ReadDir(absPath); err != nil {
			fg.Warnings = append(fg.Warnings, fmt.Sprintf("workspace %q: cannot read directory %q: %v", repoName, absPath, err))
			continue
		}

		fr := indexFederatedRepo(repoName, absPath, &fg.Warnings)
		fg.RepoNames = append(fg.RepoNames, repoName)
		fg.Workspaces[repoName] = absPath
		fg.Repos[repoName] = fr
	}

	return fg, nil
}

func indexFederatedRepo(repoName, absPath string, warnings *[]string) *FederatedRepo {
	fr := &FederatedRepo{
		Name:             repoName,
		RootPath:         absPath,
		Exports:          &ExportIndex{Packages: make(map[string]map[string]ExportedEntity)},
		Xrefs:            &XrefIndex{Refs: make(map[string][]XrefCallSite)},
		Refs:             &RefIndex{ByCallee: make(map[string][]RefSite), ByEntity: make(map[string][]string)},
		localSymbolNames: make(map[string]bool),
		localSymbolFiles: make(map[string][]string),
		exportedKeys:     make(map[string]bool),
		exportPkgDirs:    make(map[string]bool),
		exportFileStems:  make(map[string]bool),
	}

	if deps, err := ParseGoModDeps(filepath.Join(absPath, "go.mod")); err == nil && deps != nil {
		fr.ModulePath = deps.Module
	}

	r := openExactGraftRepo(absPath)
	useCachedExports := false
	if r != nil && isWorkingTreeCleanForCache(r) {
		if expIdx, err := LoadOrBuildExportIndex(r); err == nil && expIdx != nil {
			fr.Exports = expIdx
			useCachedExports = true
		}
	}

	symbols, dirExports, err := extractWorkingTreeSymbolsAndExports(absPath, !useCachedExports)
	if err != nil {
		*warnings = append(*warnings, fmt.Sprintf("workspace %q: scan symbols: %v", repoName, err))
	}
	fr.Symbols = symbols
	if !useCachedExports && dirExports != nil {
		fr.Exports = dirExports
	}
	if fr.Exports == nil {
		fr.Exports = &ExportIndex{Packages: make(map[string]map[string]ExportedEntity)}
	}

	// Build xref index (import-qualified multi-language call sites).
	var xrefIdx *XrefIndex
	if r != nil {
		xrefIdx, err = LoadOrBuildXrefIndex(r)
	} else {
		xrefIdx, err = BuildXrefIndex(absPath, fr.ModulePath)
	}
	if err != nil {
		*warnings = append(*warnings, fmt.Sprintf("workspace %q: build xrefs: %v", repoName, err))
	} else if xrefIdx != nil {
		fr.Xrefs = xrefIdx
	}

	// Build bare-name multi-language ref index.
	var refIdx *RefIndex
	if r != nil {
		refIdx, err = LoadOrBuildRefIndex(r)
	} else {
		refIdx, err = BuildRefIndex(absPath)
	}
	if err != nil {
		*warnings = append(*warnings, fmt.Sprintf("workspace %q: build refs: %v", repoName, err))
	} else if refIdx != nil {
		fr.Refs = refIdx
	}

	// Populate precomputed lookup maps for O(1) checks.
	for _, sym := range fr.Symbols {
		fr.localSymbolNames[sym.Name] = true
		fr.localSymbolFiles[sym.Name] = append(fr.localSymbolFiles[sym.Name], sym.File)
	}
	for pkgDir, entities := range fr.Exports.Packages {
		if pkgDir != "" {
			fr.exportPkgDirs[pkgDir] = true
			fr.exportPkgDirs[path.Base(pkgDir)] = true
		}
		for key, ent := range entities {
			fr.exportedKeys[key] = true
			if bare := bareSymbolName(key); bare != "" {
				fr.exportedKeys[bare] = true
			}
			if ent.File != "" {
				stem := strings.TrimSuffix(path.Base(ent.File), path.Ext(ent.File))
				if stem != "" {
					fr.exportFileStems[stem] = true
				}
			}
		}
	}

	return fr
}

// openExactGraftRepo opens a Graft repo only if absPath itself contains a .graft
// entry and resolves to absPath (preventing accidental upward traversal into an
// unrelated parent repository).
func openExactGraftRepo(absPath string) *repo.Repo {
	if _, err := os.Lstat(filepath.Join(absPath, ".graft")); err != nil {
		return nil
	}
	r, err := repo.Open(absPath)
	if err != nil || r == nil {
		return nil
	}
	rAbs, err := filepath.Abs(r.RootDir)
	if err != nil {
		return nil
	}
	if filepath.Clean(rAbs) != absPath {
		return nil
	}
	return r
}

func extractWorkingTreeSymbolsAndExports(absDir string, buildExports bool) ([]SymbolDef, *ExportIndex, error) {
	var symbols []SymbolDef
	var exports *ExportIndex
	if buildExports {
		exports = &ExportIndex{Packages: make(map[string]map[string]ExportedEntity)}
	}

	err := filepath.Walk(absDir, func(filePath string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		base := filepath.Base(filePath)
		if info.IsDir() {
			if filePath != absDir && (strings.HasPrefix(base, ".") || base == "vendor" || base == "node_modules" || base == "testdata") {
				return filepath.SkipDir
			}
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
		pkgDir := pkgDirOfPath(relPath)

		source, err := os.ReadFile(filePath)
		if err != nil {
			return nil
		}

		if buildExports && !isTestFilePath(relPath) && strings.HasSuffix(relPath, ".go") {
			if exported, gErr := extractGoExportedSymbols(relPath, source, ""); gErr == nil && len(exported) > 0 {
				if exports.Packages[pkgDir] == nil {
					exports.Packages[pkgDir] = make(map[string]ExportedEntity)
				}
				for _, exp := range exported {
					exp.File = relPath
					exports.Packages[pkgDir][exp.Key] = exp
				}
			}
		}

		el, err := entity.Extract(relPath, source)
		if err != nil || el == nil {
			return nil
		}
		for i := range el.Entities {
			e := &el.Entities[i]
			if e.Kind != entity.KindDeclaration || e.IsSubChunk() || e.Name == "" {
				continue
			}
			symbols = append(symbols, SymbolDef{
				File:      relPath,
				PkgDir:    pkgDir,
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

			if buildExports && !isTestFilePath(relPath) && !strings.HasSuffix(relPath, ".go") {
				if IsSymbolExported(el.Language, e.Name, e.DeclKind, e.Body) {
					key := exportKeyForEntity(e)
					if exports.Packages[pkgDir] == nil {
						exports.Packages[pkgDir] = make(map[string]ExportedEntity)
					}
					exports.Packages[pkgDir][key] = ExportedEntity{
						Key:           key,
						Signature:     e.Signature,
						SignatureHash: e.SignatureHash,
						Language:      el.Language,
						File:          relPath,
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, exports, err
	}

	sort.Slice(symbols, func(i, j int) bool {
		if symbols[i].File != symbols[j].File {
			return symbols[i].File < symbols[j].File
		}
		if symbols[i].StartLine != symbols[j].StartLine {
			return symbols[i].StartLine < symbols[j].StartLine
		}
		if symbols[i].Name != symbols[j].Name {
			return symbols[i].Name < symbols[j].Name
		}
		return symbols[i].Key < symbols[j].Key
	})

	return symbols, exports, nil
}

// SearchSymbol searches exported and defined symbols across all workspaces in
// the FederatedGraph, returning deterministically ranked hits capped at limit.
func (fg *FederatedGraph) SearchSymbol(query string, limit int) []FederatedSymbolHit {
	if fg == nil || len(fg.RepoNames) == 0 {
		return nil
	}
	if limit <= 0 {
		limit = 50
	}
	q := strings.ToLower(strings.TrimSpace(query))

	type scoredHit struct {
		hit  FederatedSymbolHit
		rank int // 0 = exact name match, 1 = prefix match, 2 = substring match
	}

	var matched []scoredHit
	for _, repoName := range fg.RepoNames {
		fr := fg.Repos[repoName]
		if fr == nil {
			continue
		}

		seen := make(map[string]bool)
		for _, sym := range fr.Symbols {
			rank, ok := matchSymbolQuery(repoName, sym.File, sym.Name, sym.DisplayName(), q)
			if !ok {
				continue
			}
			dedupKey := fmt.Sprintf("%s\x00%s\x00%d", sym.File, sym.Key, sym.StartLine)
			if seen[dedupKey] {
				continue
			}
			seen[dedupKey] = true

			exported := !isTestFilePath(sym.File) && IsSymbolExported(sym.Language, sym.Name, sym.DeclKind, []byte(sym.Body))
			if !exported && fr.exportedKeys[sym.Name] {
				if pkgMap := fr.Exports.Packages[sym.PkgDir]; pkgMap != nil {
					for _, exp := range pkgMap {
						if exp.File == sym.File && bareSymbolName(exp.Key) == sym.Name {
							exported = true
							break
						}
					}
				}
			}

			matched = append(matched, scoredHit{
				hit: FederatedSymbolHit{
					Repo:      repoName,
					File:      sym.File,
					PkgDir:    sym.PkgDir,
					Language:  sym.Language,
					Name:      sym.Name,
					Receiver:  sym.Receiver,
					DeclKind:  sym.DeclKind,
					Signature: sym.Signature,
					StartLine: sym.StartLine,
					EndLine:   sym.EndLine,
					Key:       sym.Key,
					Exported:  exported,
				},
				rank: rank,
			})
		}

		// Also include any exported symbol present in ExportIndex that was not
		// already seen from working-tree symbols (e.g., committed-only entries).
		if fr.Exports != nil {
			pkgDirs := make([]string, 0, len(fr.Exports.Packages))
			for pkgDir := range fr.Exports.Packages {
				pkgDirs = append(pkgDirs, pkgDir)
			}
			sort.Strings(pkgDirs)

			for _, pkgDir := range pkgDirs {
				ents := fr.Exports.Packages[pkgDir]
				keys := make([]string, 0, len(ents))
				for k := range ents {
					keys = append(keys, k)
				}
				sort.Strings(keys)

				for _, k := range keys {
					exp := ents[k]
					name := bareSymbolName(k)
					if name == "" {
						continue
					}
					alreadyFound := false
					for _, sym := range fr.Symbols {
						if sym.File == exp.File && sym.Name == name {
							alreadyFound = true
							break
						}
					}
					if alreadyFound {
						continue
					}
					rank, ok := matchSymbolQuery(repoName, exp.File, name, name, q)
					if !ok {
						continue
					}
					matched = append(matched, scoredHit{
						hit: FederatedSymbolHit{
							Repo:      repoName,
							File:      exp.File,
							PkgDir:    pkgDir,
							Language:  exp.Language,
							Name:      name,
							Signature: exp.Signature,
							Key:       exp.Key,
							Exported:  true,
						},
						rank: rank,
					})
				}
			}
		}
	}

	sort.Slice(matched, func(i, j int) bool {
		a, b := matched[i], matched[j]
		if a.rank != b.rank {
			return a.rank < b.rank
		}
		if a.hit.Exported != b.hit.Exported {
			return a.hit.Exported
		}
		if a.hit.Repo != b.hit.Repo {
			return a.hit.Repo < b.hit.Repo
		}
		if a.hit.File != b.hit.File {
			return a.hit.File < b.hit.File
		}
		if a.hit.StartLine != b.hit.StartLine {
			return a.hit.StartLine < b.hit.StartLine
		}
		if a.hit.Name != b.hit.Name {
			return a.hit.Name < b.hit.Name
		}
		return a.hit.Key < b.hit.Key
	})

	if len(matched) > limit {
		matched = matched[:limit]
	}
	out := make([]FederatedSymbolHit, len(matched))
	for i := range matched {
		out[i] = matched[i].hit
	}
	return out
}

func matchSymbolQuery(repoName, file, name, displayName, q string) (int, bool) {
	if q == "" {
		return 0, true
	}
	nameLower := strings.ToLower(name)
	dispLower := strings.ToLower(displayName)
	if nameLower == q || dispLower == q {
		return 0, true
	}
	if strings.HasPrefix(nameLower, q) || strings.HasPrefix(dispLower, q) {
		return 1, true
	}
	if strings.Contains(nameLower, q) ||
		strings.Contains(dispLower, q) ||
		strings.Contains(strings.ToLower(repoName+"::"+name), q) ||
		strings.Contains(strings.ToLower(file+"::"+name), q) {
		return 2, true
	}
	return 0, false
}

// FindCrossRepoCallers finds callers in OTHER repositories (targetRepo != sourceRepo)
// referencing symbolName (matching direct symbol names or qualified package/module
// forms) using the multi-language pkg/codegraph xref and ref indices.
func (fg *FederatedGraph) FindCrossRepoCallers(sourceRepo, symbolName string) []FederatedImpactHit {
	if fg == nil || len(fg.RepoNames) == 0 {
		return nil
	}
	symbolName = strings.TrimSpace(symbolName)
	if symbolName == "" {
		return nil
	}
	sourceRepo = strings.TrimSpace(sourceRepo)

	bareName, targetQual := parseTargetSymbol(symbolName)
	if bareName == "" {
		return nil
	}

	srcRepo := fg.Repos[sourceRepo]
	var hits []FederatedImpactHit
	seen := make(map[string]bool)

	addHit := func(hit FederatedImpactHit) {
		dedupKey := fmt.Sprintf("%s\x00%s\x00%s\x00%d", hit.TargetRepo, hit.File, hit.Entity, hit.Line)
		if seen[dedupKey] {
			return
		}
		seen[dedupKey] = true
		hits = append(hits, hit)
	}

	for _, targetRepoName := range fg.RepoNames {
		if targetRepoName == sourceRepo {
			continue
		}
		target := fg.Repos[targetRepoName]
		if target == nil {
			continue
		}

		// 1. Scan import-qualified multi-language xrefs.
		if target.Xrefs != nil && len(target.Xrefs.Refs) > 0 {
			qualNames := make([]string, 0, len(target.Xrefs.Refs))
			for qn := range target.Xrefs.Refs {
				qualNames = append(qualNames, qn)
			}
			sort.Strings(qualNames)

			for _, qn := range qualNames {
				qualPkg, qualSym := splitQualifiedSymbol(qn)
				if qualSym != bareName {
					continue
				}
				if targetQual != "" && !matchesQualifiedTarget(qn, targetQual) {
					continue
				}
				// Skip intra-repo Go imports referencing target's own module.
				if target.ModulePath != "" && (qualPkg == target.ModulePath || strings.HasPrefix(qualPkg, target.ModulePath+"/")) {
					continue
				}
				// Skip intra-repo non-Go imports referencing a file inside target that defines bareName.
				if isIntraRepoImportTarget(target, qualPkg, bareName) {
					continue
				}

				for _, site := range target.Xrefs.Refs[qn] {
					if strings.HasSuffix(site.File, ".go") {
						if !matchesGoCrossRepoPkg(qualPkg, sourceRepo, srcRepo, targetQual) {
							continue
						}
					}
					lang := detectLanguageName(site.File)
					entityName := site.Entity
					if entityName == "" {
						entityName = "<top-level>"
					}
					addHit(FederatedImpactHit{
						SourceRepo:   sourceRepo,
						SourceSymbol: bareName,
						TargetRepo:   targetRepoName,
						File:         site.File,
						Entity:       entityName,
						Line:         site.Line,
						QualifiedRef: qn,
						Language:     lang,
					})
				}
			}
		}

		// 2. Fallback to multi-language RefIndex for non-Go languages/constructs
		// where FactImports didn't capture an import edge (e.g. wildcard imports,
		// Rust `use` paths, Java static imports, Ruby/PHP/C#).
		if target.Refs != nil && !target.localSymbolNames[bareName] {
			sites := target.Refs.DependentsByName(bareName)
			importHintCache := make(map[string]bool)
			for _, site := range sites {
				if strings.HasSuffix(site.File, ".go") {
					continue
				}
				hasHint, cached := importHintCache[site.File]
				if !cached {
					absFile := filepath.Join(target.RootPath, filepath.FromSlash(site.File))
					hasHint = fileHasCrossRepoImportHint(absFile, sourceRepo, bareName, srcRepo)
					importHintCache[site.File] = hasHint
				}
				if !hasHint {
					continue
				}
				callerEntity := DeclNameFromIdentityKey(site.FromEntity)
				if callerEntity == "" {
					callerEntity = site.FromEntity
				}
				if callerEntity == "" {
					callerEntity = "<top-level>"
				}
				qualRef := bareName
				if sourceRepo != "" {
					qualRef = sourceRepo + "." + bareName
				}
				addHit(FederatedImpactHit{
					SourceRepo:   sourceRepo,
					SourceSymbol: bareName,
					TargetRepo:   targetRepoName,
					File:         site.File,
					Entity:       callerEntity,
					Line:         site.Line,
					QualifiedRef: qualRef,
					Language:     detectLanguageName(site.File),
				})
			}
		}
	}

	sort.Slice(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		if a.TargetRepo != b.TargetRepo {
			return a.TargetRepo < b.TargetRepo
		}
		if a.File != b.File {
			return a.File < b.File
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		if a.Entity != b.Entity {
			return a.Entity < b.Entity
		}
		return a.QualifiedRef < b.QualifiedRef
	})

	return hits
}

// SearchFederatedSemantic opens each workspace's TurboQuant GTQV vector index
// (primary GTQV file and any pack sidecars) when present, skips
// repositories without an index gracefully, queries via tqindex's configured or
// Tier-0 structural embedder, and merges top-K results across all workspaces by
// descending score with deterministic tie-breaking (Repo, Path, IdentityKey).
func SearchFederatedSemantic(ctx context.Context, workspaces map[string]string, query string, topK int) ([]FederatedSemanticHit, error) {
	return SearchFederatedSemanticWithEmbedder(ctx, workspaces, query, topK, nil)
}

// SearchFederatedSemanticWithEmbedder runs federated semantic search using the
// provided embedder (defaulting to tqindex.DefaultEmbedder() when nil).
func SearchFederatedSemanticWithEmbedder(ctx context.Context, workspaces map[string]string, query string, topK int, emb tqindex.Embedder) ([]FederatedSemanticHit, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("federated semantic search: empty query")
	}
	if len(workspaces) == 0 {
		return nil, nil
	}
	if topK <= 0 {
		topK = 10
	}
	if emb == nil {
		emb = tqindex.DefaultEmbedder()
	}

	names := make([]string, 0, len(workspaces))
	for name := range workspaces {
		names = append(names, name)
	}
	sort.Strings(names)

	tier0Fallback := tqindex.NewStructuralEmbedder()
	var merged []FederatedSemanticHit

	for _, rawName := range names {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		repoName := strings.TrimSpace(rawName)
		rawPath := strings.TrimSpace(workspaces[rawName])
		if repoName == "" || rawPath == "" {
			continue
		}
		absPath, err := filepath.Abs(rawPath)
		if err != nil {
			continue
		}
		absPath = filepath.Clean(absPath)
		info, err := os.Stat(absPath)
		if err != nil || !info.IsDir() {
			continue
		}

		idx, err := openWorkspaceVectorIndex(absPath)
		if err != nil || idx == nil || idx.Len() == 0 {
			continue
		}

		hits, err := idx.Search(ctx, query, emb, tqindex.SearchOptions{TopK: topK})
		if err != nil {
			continue
		}
		// If a Tier-1 embedder returned no hits against a Tier-0-only workspace
		// index, fall back cleanly to Tier-0 structural search so that workspace
		// still participates in federated search.
		if len(hits) == 0 && emb.Tier() != tqindex.TierStructural {
			if fbHits, fbErr := idx.Search(ctx, query, tier0Fallback, tqindex.SearchOptions{TopK: topK}); fbErr == nil {
				hits = fbHits
			}
		}

		for _, h := range hits {
			merged = append(merged, FederatedSemanticHit{
				Repo:          repoName,
				ChunkHash:     h.ChunkHash,
				Path:          h.Path,
				IdentityKey:   h.IdentityKey,
				DeclKind:      h.DeclKind,
				Signature:     h.Signature,
				Score:         h.Score,
				Tier:          h.Tier,
				SemanticDrift: h.SemanticDrift,
			})
		}
	}

	sort.Slice(merged, func(i, j int) bool {
		a, b := merged[i], merged[j]
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if a.Repo != b.Repo {
			return a.Repo < b.Repo
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.IdentityKey != b.IdentityKey {
			return a.IdentityKey < b.IdentityKey
		}
		return a.ChunkHash < b.ChunkHash
	})

	if len(merged) > topK {
		merged = merged[:topK]
	}
	return merged, nil
}

func openWorkspaceVectorIndex(absPath string) (*tqindex.Index, error) {
	objectsDir := filepath.Join(absPath, ".graft", "objects")
	packDir := filepath.Join(objectsDir, "pack")
	legacyPath := filepath.Join(absPath, ".graft", "vectors.gtqv")
	if r := openExactGraftRepo(absPath); r != nil {
		idx, err := r.OpenVectorIndex()
		if err != nil || idx == nil || idx.Len() > 0 {
			return idx, err
		}
		// A legacy .graft directory can open as a repo with an empty index.
		if info, err := os.Stat(legacyPath); err == nil && !info.IsDir() {
			return tqindex.OpenWithSidecars(legacyPath, r.VectorPackDir())
		}
		return idx, nil
	}
	candidates := []string{
		filepath.Join(objectsDir, "vectors.gtqv"),
		legacyPath,
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return tqindex.OpenWithSidecars(p, packDir)
		}
	}
	if info, err := os.Stat(packDir); err == nil && info.IsDir() {
		return tqindex.OpenWithSidecars("", packDir)
	}
	return nil, nil
}

func bareSymbolName(key string) string {
	key = strings.TrimSpace(key)
	switch {
	case strings.HasPrefix(key, "func:"):
		return strings.TrimPrefix(key, "func:")
	case strings.HasPrefix(key, "type:"):
		return strings.TrimPrefix(key, "type:")
	case strings.HasPrefix(key, "var:"):
		return strings.TrimPrefix(key, "var:")
	case strings.HasPrefix(key, "const:"):
		return strings.TrimPrefix(key, "const:")
	case strings.HasPrefix(key, "method:"):
		rest := strings.TrimPrefix(key, "method:")
		if idx := strings.LastIndex(rest, "."); idx >= 0 {
			return rest[idx+1:]
		}
		return rest
	case strings.HasPrefix(key, "decl:"):
		return DeclNameFromIdentityKey(key)
	}
	return key
}

func parseTargetSymbol(symbolName string) (bareName, targetQual string) {
	s := strings.TrimSpace(symbolName)
	if s == "" {
		return "", ""
	}
	// Structured entity/export key forms (e.g. "func:Foo", "method:T.Foo", "decl:function::Foo:0")
	if strings.HasPrefix(s, "func:") || strings.HasPrefix(s, "type:") ||
		strings.HasPrefix(s, "var:") || strings.HasPrefix(s, "const:") ||
		strings.HasPrefix(s, "method:") || strings.HasPrefix(s, "decl:") {
		return bareSymbolName(s), ""
	}
	if strings.Contains(s, "::") {
		parts := strings.Split(s, "::")
		bare := strings.TrimSpace(parts[len(parts)-1])
		prefix := strings.Join(parts[:len(parts)-1], "/")
		if prefix != "" && bare != "" {
			return bare, prefix + "." + bare
		}
		return bare, ""
	}
	if dot := strings.LastIndex(s, "."); dot >= 0 && dot+1 < len(s) {
		return s[dot+1:], s
	}
	return s, ""
}

func splitQualifiedSymbol(qualName string) (pkg, sym string) {
	if dot := strings.LastIndex(qualName, "."); dot >= 0 {
		return qualName[:dot], qualName[dot+1:]
	}
	return "", qualName
}

func matchesQualifiedTarget(qualName, targetQual string) bool {
	if qualName == targetQual {
		return true
	}
	return strings.HasSuffix(qualName, "/"+targetQual) || strings.HasSuffix(qualName, "."+targetQual)
}

func matchesGoCrossRepoPkg(qualPkg, sourceRepo string, srcRepo *FederatedRepo, targetQual string) bool {
	if targetQual != "" {
		return true
	}
	if srcRepo != nil && srcRepo.ModulePath != "" {
		return qualPkg == srcRepo.ModulePath || strings.HasPrefix(qualPkg, srcRepo.ModulePath+"/")
	}
	if sourceRepo != "" {
		for _, seg := range strings.Split(qualPkg, "/") {
			if seg == sourceRepo {
				return true
			}
		}
	}
	return false
}

func isIntraRepoImportTarget(target *FederatedRepo, qualPkg, bareName string) bool {
	files, ok := target.localSymbolFiles[bareName]
	if !ok || len(files) == 0 {
		return false
	}
	cleanPkg := strings.TrimPrefix(path.Clean(qualPkg), "./")
	for _, f := range files {
		noExt := strings.TrimSuffix(f, path.Ext(f))
		dir := pkgDirOfPath(f)
		if noExt == cleanPkg || dir == cleanPkg || path.Base(noExt) == cleanPkg {
			return true
		}
	}
	return false
}

func fileHasCrossRepoImportHint(absFile, sourceRepo, bareName string, srcRepo *FederatedRepo) bool {
	f, err := os.Open(absFile)
	if err != nil {
		return false
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		isImportLine := strings.HasPrefix(lower, "import ") ||
			strings.HasPrefix(lower, "from ") ||
			strings.HasPrefix(lower, "use ") ||
			strings.HasPrefix(lower, "pub use ") ||
			strings.HasPrefix(lower, "require") ||
			strings.HasPrefix(lower, "#include") ||
			strings.HasPrefix(lower, "using ") ||
			strings.Contains(lower, "require(")
		if !isImportLine {
			continue
		}
		if strings.Contains(line, bareName) {
			return true
		}
		if sourceRepo != "" && strings.Contains(line, sourceRepo) {
			return true
		}
		if srcRepo != nil {
			for stem := range srcRepo.exportFileStems {
				if stem != "" && strings.Contains(line, stem) {
					return true
				}
			}
			for pkgDir := range srcRepo.exportPkgDirs {
				if pkgDir != "" && strings.Contains(line, pkgDir) {
					return true
				}
			}
		}
	}
	return false
}

func detectLanguageName(relPath string) string {
	if entry := grammars.DetectLanguage(relPath); entry != nil {
		return entry.Name
	}
	return ""
}
