package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/odvcencio/graft/pkg/codegraph"
	"github.com/odvcencio/graft/pkg/entity"
)

// mcpCodeintelToolDefs returns Layer 1 VCS code-intelligence MCP tools.
func mcpCodeintelToolDefs() []mcpTool {
	return []mcpTool{
		{
			Name:        "graft_ci_entities",
			Description: "Extract structural entities (functions, types, classes, methods, sub-chunks) from a source file using tree-sitter. Returns each entity's name, kind, signature, and line range.",
			InputSchema: mcpSchema{
				Properties: map[string]mcpProperty{
					"file": {Type: "string", Description: "file path relative to repo root (required)"},
				},
				Required: []string{"file"},
			}.toMap(),
		},
		{
			Name:        "graft_ci_symbols",
			Description: "Search for symbol definitions by name substring across the repository working tree across 206 languages. Returns matching declarations with file, line, kind, and signature.",
			InputSchema: mcpSchema{
				Properties: map[string]mcpProperty{
					"pattern": {Type: "string", Description: "name substring to search for, case-insensitive (required)"},
					"kind":    {Type: "string", Description: "filter by entity kind: function, type, method, var, const, class, struct, interface (optional)"},
					"limit":   {Type: "string", Description: "max results (default 50)"},
				},
				Required: []string{"pattern"},
			}.toMap(),
		},
		{
			Name:        "graft_ci_references",
			Description: "Find all call sites and references to a qualified symbol name. Returns file, line, and enclosing function for each reference.",
			InputSchema: mcpSchema{
				Properties: map[string]mcpProperty{
					"name": {Type: "string", Description: "qualified symbol name, e.g. 'module/pkg.Function' (required)"},
				},
				Required: []string{"name"},
			}.toMap(),
		},
		{
			Name:        "graft_ci_exports",
			Description: "List all exported (public) symbols from a package or module directory across Go, Rust, TypeScript, Python, Java, and more.",
			InputSchema: mcpSchema{
				Properties: map[string]mcpProperty{
					"package": {Type: "string", Description: "package directory relative to repo root, e.g. 'pkg/codegraph' (required)"},
				},
				Required: []string{"package"},
			}.toMap(),
		},
		{
			Name:        "graft_ci_callers",
			Description: "Find all functions/methods that call a given symbol. Groups references by calling entity to show the call graph.",
			InputSchema: mcpSchema{
				Properties: map[string]mcpProperty{
					"name": {Type: "string", Description: "qualified symbol name, e.g. 'module/pkg.Function' (required)"},
				},
				Required: []string{"name"},
			}.toMap(),
		},
		{
			Name:        "graft_ci_context",
			Description: "Assemble a token-budgeted context window for an entity: its body, the symbols it depends on, and the entities that depend on it.",
			InputSchema: mcpSchema{
				Properties: map[string]mcpProperty{
					"entity": {Type: "string", Description: "selector <path::entity>, where entity is a name or identity key (required)"},
					"budget": {Type: "string", Description: "approximate token budget (default 2000)"},
				},
				Required: []string{"entity"},
			}.toMap(),
		},
	}
}

func mcpDispatchCodeintelTool(name string, args map[string]any) (any, error) {
	switch name {
	case "graft_ci_entities":
		return mcpToolCIEntities(args)
	case "graft_ci_symbols":
		return mcpToolCISymbols(args)
	case "graft_ci_references":
		return mcpToolCIReferences(args)
	case "graft_ci_exports":
		return mcpToolCIExports(args)
	case "graft_ci_callers":
		return mcpToolCICallers(args)
	case "graft_ci_context":
		return mcpToolCIContext(args)
	default:
		return nil, fmt.Errorf("unknown codeintel tool %q", name)
	}
}

func mcpToolCIContext(args map[string]any) (any, error) {
	selector := mcpArgString(args, "entity")
	if selector == "" {
		return nil, fmt.Errorf("entity is required")
	}
	budget := 2000
	if b := mcpArgString(args, "budget"); b != "" {
		var n int
		if k, err := fmt.Sscanf(b, "%d", &n); k == 1 && err == nil && n > 0 {
			budget = n
		}
	}
	return buildContext(selector, budget)
}

type ciEntity struct {
	Name      string `json:"name,omitempty"`
	Kind      string `json:"kind"`
	DeclKind  string `json:"decl_kind,omitempty"`
	Receiver  string `json:"receiver,omitempty"`
	Signature string `json:"signature,omitempty"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Key       string `json:"key"`
}

func mcpToolCIEntities(args map[string]any) (any, error) {
	file := mcpArgString(args, "file")
	if file == "" {
		return nil, fmt.Errorf("file is required")
	}

	r, err := openRepo(".")
	if err != nil {
		return nil, fmt.Errorf("open repo: %w", err)
	}

	absPath := filepath.Join(r.RootDir, file)
	if !strings.HasPrefix(absPath, r.RootDir+string(filepath.Separator)) && absPath != r.RootDir {
		return nil, fmt.Errorf("file path escapes repository root")
	}
	source, err := os.ReadFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("read file: %w", err)
	}

	el, err := entity.Extract(file, source)
	if err != nil {
		return nil, fmt.Errorf("extract entities: %w", err)
	}

	var entities []ciEntity
	for _, e := range el.Entities {
		if e.Kind == entity.KindInterstitial {
			continue
		}
		entities = append(entities, ciEntity{
			Name:      e.Name,
			Kind:      e.Kind.String(),
			DeclKind:  e.DeclKind,
			Receiver:  e.Receiver,
			Signature: e.Signature,
			StartLine: e.StartLine,
			EndLine:   e.EndLine,
			Key:       e.IdentityKey(),
		})
	}

	return mcpVersionedMap(map[string]any{
		"file":     file,
		"language": el.Language,
		"count":    len(entities),
		"entities": entities,
	}), nil
}

type ciSymbolMatch struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	DeclKind  string `json:"decl_kind,omitempty"`
	Receiver  string `json:"receiver,omitempty"`
	Signature string `json:"signature,omitempty"`
	File      string `json:"file"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

func mcpToolCISymbols(args map[string]any) (any, error) {
	pattern := mcpArgString(args, "pattern")
	if pattern == "" {
		return nil, fmt.Errorf("pattern is required")
	}
	kindFilter := mcpArgString(args, "kind")
	limitStr := mcpArgString(args, "limit")
	limit := 50
	if limitStr != "" {
		if n, err := fmt.Sscanf(limitStr, "%d", &limit); n != 1 || err != nil {
			limit = 50
		}
	}

	r, err := openRepo(".")
	if err != nil {
		return nil, fmt.Errorf("open repo: %w", err)
	}

	defs, err := codegraph.SearchSymbols(r, pattern, kindFilter, limit)
	if err != nil {
		return nil, err
	}

	matches := make([]ciSymbolMatch, 0, len(defs))
	for _, d := range defs {
		matches = append(matches, ciSymbolMatch{
			Name:      d.Name,
			Kind:      "declaration",
			DeclKind:  d.DeclKind,
			Receiver:  d.Receiver,
			Signature: d.Signature,
			File:      d.File,
			StartLine: d.StartLine,
			EndLine:   d.EndLine,
		})
	}

	return mcpVersionedMap(map[string]any{
		"pattern": pattern,
		"count":   len(matches),
		"matches": matches,
	}), nil
}

func mcpToolCIReferences(args map[string]any) (any, error) {
	name := mcpArgString(args, "name")
	if name == "" {
		return nil, fmt.Errorf("name is required")
	}

	r, err := openRepo(".")
	if err != nil {
		return nil, err
	}

	idx, err := codegraph.LoadOrBuildXrefIndex(r)
	if err != nil {
		return nil, err
	}

	sites, ok := idx.Refs[name]
	if !ok {
		var partialMatches []string
		nameLower := strings.ToLower(name)
		for key := range idx.Refs {
			if strings.Contains(strings.ToLower(key), nameLower) {
				partialMatches = append(partialMatches, key)
			}
		}
		if len(partialMatches) == 0 {
			return mcpVersionedMap(map[string]any{
				"name":       name,
				"count":      0,
				"references": []codegraph.XrefCallSite{},
			}), nil
		}
		sort.Strings(partialMatches)
		return mcpVersionedMap(map[string]any{
			"name":        name,
			"count":       0,
			"references":  []codegraph.XrefCallSite{},
			"suggestions": partialMatches,
		}), nil
	}

	return mcpVersionedMap(map[string]any{
		"name":       name,
		"count":      len(sites),
		"references": sites,
	}), nil
}

func mcpToolCIExports(args map[string]any) (any, error) {
	pkg := mcpArgString(args, "package")
	if pkg == "" {
		return nil, fmt.Errorf("package is required")
	}
	pkg = filepath.ToSlash(strings.TrimSuffix(pkg, "/"))

	r, err := openRepo(".")
	if err != nil {
		return nil, err
	}

	idx, err := codegraph.LoadOrBuildExportIndex(r)
	if err != nil {
		return nil, fmt.Errorf("build export index: %w", err)
	}

	exports, ok := idx.Packages[pkg]
	if !ok {
		var candidates []string
		for p := range idx.Packages {
			if strings.HasSuffix(p, pkg) || strings.Contains(p, pkg) {
				candidates = append(candidates, p)
			}
		}
		if len(candidates) == 0 {
			return mcpVersionedMap(map[string]any{
				"package": pkg,
				"count":   0,
				"exports": map[string]codegraph.ExportedEntity{},
			}), nil
		}
		if len(candidates) == 1 {
			exports = idx.Packages[candidates[0]]
			pkg = candidates[0]
		} else {
			return mcpVersionedMap(map[string]any{
				"package":    pkg,
				"count":      0,
				"exports":    map[string]codegraph.ExportedEntity{},
				"candidates": candidates,
			}), nil
		}
	}

	return mcpVersionedMap(map[string]any{
		"package": pkg,
		"count":   len(exports),
		"exports": exports,
	}), nil
}

type ciCaller struct {
	Entity string `json:"entity"`
	File   string `json:"file"`
	Lines  []int  `json:"lines"`
}

func mcpToolCICallers(args map[string]any) (any, error) {
	name := mcpArgString(args, "name")
	if name == "" {
		return nil, fmt.Errorf("name is required")
	}

	r, err := openRepo(".")
	if err != nil {
		return nil, err
	}

	idx, err := codegraph.LoadOrBuildXrefIndex(r)
	if err != nil {
		return nil, err
	}

	sites, ok := idx.Refs[name]
	if !ok {
		return mcpVersionedMap(map[string]any{
			"name":    name,
			"count":   0,
			"callers": []ciCaller{},
		}), nil
	}

	grouped := make(map[string]*ciCaller)
	for _, site := range sites {
		key := site.File + ":" + site.Entity
		if c, ok := grouped[key]; ok {
			c.Lines = append(c.Lines, site.Line)
		} else {
			grouped[key] = &ciCaller{
				Entity: site.Entity,
				File:   site.File,
				Lines:  []int{site.Line},
			}
		}
	}

	var callers []ciCaller
	for _, c := range grouped {
		callers = append(callers, *c)
	}

	return mcpVersionedMap(map[string]any{
		"name":    name,
		"count":   len(callers),
		"callers": callers,
	}), nil
}
