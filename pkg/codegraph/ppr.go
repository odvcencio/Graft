package codegraph

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/odvcencio/graft/pkg/repo"
	"github.com/odvcencio/graft/pkg/tqindex"
)

const (
	pprDamping    = 0.85
	pprIterations = 30
	pprTolerance  = 1e-6

	contextSeedWeight     = 1
	contextNeighborWeight = 0.4
)

// BudgetedContextOptions selects focus or changed entities using <path::entity>
// selectors. An optional Tier-0 index scores the task query, or the seed symbol
// names when Query is empty.
type BudgetedContextOptions struct {
	Repo         *repo.Repo
	Seeds        []string
	BudgetTokens int
	Query        string
	VectorIndex  *tqindex.Index
}

// ContextScoreBreakdown records the weighted contributions to an item's score.
type ContextScoreBreakdown struct {
	Direct   float64 `json:"direct"`
	PPR      float64 `json:"ppr"`
	Semantic float64 `json:"semantic"`
	Lexical  float64 `json:"lexical"`
}

// BudgetedContextItem is a packed declaration and its ranking evidence.
type BudgetedContextItem struct {
	ContextSection
	IdentityKey string                `json:"identity_key"`
	Seed        bool                  `json:"seed"`
	Tokens      int                   `json:"tokens"`
	Score       float64               `json:"score"`
	Reasons     ContextScoreBreakdown `json:"reasons"`
}

// BudgetedContextResult reports token estimates for packed source text.
type BudgetedContextResult struct {
	Items        []BudgetedContextItem `json:"items"`
	BudgetTokens int                   `json:"budget_tokens"`
	UsedTokens   int                   `json:"used_tokens"`
	Omitted      int                   `json:"omitted"`
	Truncated    bool                  `json:"truncated"`
}

type contextSymbolID struct {
	file string
	key  string
}

func symbolID(d SymbolDef) contextSymbolID { return contextSymbolID{d.File, d.Key} }

// PackBudgetedContext ranks named repository declarations and packs their code
// in score order. It keeps full bodies until the next body exceeds the remaining
// budget, then uses signatures. The budget covers source text, excluding metadata.
func PackBudgetedContext(opts BudgetedContextOptions) (*BudgetedContextResult, error) {
	switch {
	case opts.Repo == nil:
		return nil, fmt.Errorf("budgeted context requires a repository")
	case len(opts.Seeds) == 0:
		return nil, fmt.Errorf("budgeted context requires at least one seed entity")
	case opts.BudgetTokens <= 0:
		return nil, fmt.Errorf("token budget must be positive")
	}

	defs, seeds, err := budgetedContextSymbols(opts.Repo, opts.Seeds)
	if err != nil {
		return nil, err
	}
	refs, err := LoadOrBuildRefIndex(opts.Repo)
	if err != nil {
		return nil, err
	}
	xrefs, err := LoadOrBuildXrefIndex(opts.Repo)
	if err != nil {
		return nil, err
	}
	var module string
	if deps, err := ParseGoModDeps(filepath.Join(opts.Repo.RootDir, "go.mod")); err == nil {
		module = deps.Module
	}

	neighbors := contextNeighbors(defs, refs, xrefs, module)
	ranks := personalizedPageRank(neighbors, seeds)
	maxRank := slices.Max(ranks)
	direct := make([]float64, len(defs))
	for _, seed := range seeds {
		for _, neighbor := range neighbors[seed] {
			direct[neighbor] = max(direct[neighbor], contextNeighborWeight)
		}
		direct[seed] = contextSeedWeight
	}

	semantic, err := contextSemanticScores(opts.VectorIndex, opts.Query, defs, seeds)
	if err != nil {
		return nil, err
	}
	terms := make(map[string]struct{})
	visitContextTerms(opts.Query, func(term string) { terms[term] = struct{}{} })

	var ranked []BudgetedContextItem
	for i, def := range defs {
		reasons := ContextScoreBreakdown{
			Direct:   direct[i],
			PPR:      0.30 * (ranks[i] / maxRank),
			Semantic: 0.15 * semantic[symbolID(def)],
			Lexical:  0.10 * contextLexicalOverlap(terms, def),
		}
		score := reasons.Direct + reasons.PPR + reasons.Semantic + reasons.Lexical
		if score > 0 {
			ranked = append(ranked, BudgetedContextItem{
				ContextSection: def.Section(),
				IdentityKey:    def.Key,
				Seed:           direct[i] == contextSeedWeight,
				Score:          score,
				Reasons:        reasons,
			})
		}
	}
	// defs are already in file and identity order, which breaks score ties.
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].Score > ranked[j].Score })
	return packRankedContext(ranked, opts.BudgetTokens), nil
}

func budgetedContextSymbols(r *repo.Repo, selectors []string) ([]SymbolDef, []int, error) {
	seedDefs := make(map[contextSymbolID]SymbolDef)
	for _, selector := range selectors {
		file, name, err := splitContextSelector(selector)
		if err != nil {
			return nil, nil, err
		}
		file = filepath.ToSlash(filepath.Clean(file))
		def, _, found := resolveContextTargetAndRefs(r.RootDir, file, name)
		if !found {
			return nil, nil, fmt.Errorf("entity %q not found in %s", name, file)
		}
		seedDefs[symbolID(def)] = def
	}

	byName, err := buildRepoDeclIndex(r)
	if err != nil {
		return nil, nil, fmt.Errorf("index declarations: %w", err)
	}
	var defs []SymbolDef
	for _, group := range byName {
		defs = append(defs, group...)
	}
	indexed := make(map[contextSymbolID]bool, len(defs))
	for _, def := range defs {
		indexed[symbolID(def)] = true
	}
	for id, def := range seedDefs {
		if !indexed[id] {
			defs = append(defs, def)
		}
	}
	sort.Slice(defs, func(i, j int) bool {
		if defs[i].File != defs[j].File {
			return defs[i].File < defs[j].File
		}
		return defs[i].Key < defs[j].Key
	})
	var seeds []int
	for i, def := range defs {
		if _, ok := seedDefs[symbolID(def)]; ok {
			seeds = append(seeds, i)
		}
	}
	return defs, seeds, nil
}

// contextNeighbors builds a bidirectional walk so both callers and callees
// contribute context. Qualified xrefs resolve imports ahead of name-based refs.
func contextNeighbors(defs []SymbolDef, refs *RefIndex, xrefs *XrefIndex, module string) [][]int {
	byID := make(map[contextSymbolID]int, len(defs))
	byName := make(map[string][]int)
	byDisplay := make(map[contextSymbolID][]int)
	byQualified := make(map[string][]int)
	for i, def := range defs {
		byID[symbolID(def)] = i
		byName[def.Name] = append(byName[def.Name], i)
		display := contextSymbolID{def.File, def.DisplayName()}
		byDisplay[display] = append(byDisplay[display], i)
		if def.Receiver == "" {
			qual := QualifiedSymbolName(module, def.PkgDir, def.Name)
			byQualified[qual] = append(byQualified[qual], i)
			if def.Language != "go" {
				fileQual := strings.TrimSuffix(def.File, filepath.Ext(def.File)) + "." + def.Name
				if fileQual != qual {
					byQualified[fileQual] = append(byQualified[fileQual], i)
				}
			}
		}
	}

	neighbors := make([][]int, len(defs))
	connect := func(from, to int) {
		if from != to {
			neighbors[from] = append(neighbors[from], to)
			neighbors[to] = append(neighbors[to], from)
		}
	}
	type callKey struct {
		from int
		name string
	}
	qualified := make(map[callKey]bool)
	for name, sites := range xrefs.Refs {
		bare := name[strings.LastIndex(name, ".")+1:]
		targets := byQualified[name]
		for _, site := range sites {
			recv, method, hasRecv := strings.Cut(site.Entity, ".")
			display := site.Entity
			if hasRecv {
				display = normalizeReceiverType(recv) + "." + method
			}
			for _, from := range byDisplay[contextSymbolID{site.File, display}] {
				if site.Line < defs[from].StartLine || site.Line > defs[from].EndLine {
					continue
				}
				qualified[callKey{from, bare}] = true
				if len(targets) == 1 {
					connect(from, targets[0])
				}
			}
		}
	}

	for name, sites := range refs.ByCallee {
		for _, site := range sites {
			from, ok := byID[contextSymbolID{site.File, site.FromEntity}]
			if !ok {
				parent, _, _ := strings.Cut(site.FromEntity, "#sub:")
				from, ok = byID[contextSymbolID{site.File, parent}]
			}
			if ok && !qualified[callKey{from, name}] {
				if to := resolveContextCallee(defs, defs[from], byName[name]); to >= 0 {
					connect(from, to)
				}
			}
		}
	}
	for i, adjacent := range neighbors {
		slices.Sort(adjacent)
		neighbors[i] = slices.Compact(adjacent)
	}
	return neighbors
}

func resolveContextCallee(defs []SymbolDef, from SymbolDef, candidates []int) int {
	// Prefer the closest unambiguous declaration in the caller's language.
	best, bestScope := -1, 0
	for _, i := range candidates {
		to := defs[i]
		if to.Language != from.Language {
			continue
		}
		scope := 1
		switch {
		case to.File == from.File:
			scope = 3
		case to.PkgDir == from.PkgDir:
			scope = 2
		}
		if scope > bestScope {
			best, bestScope = i, scope
		} else if scope == bestScope {
			best = -1
		}
	}
	return best
}

// personalizedPageRank expects sorted, unique seeds and adjacency lists.
func personalizedPageRank(neighbors [][]int, seeds []int) []float64 {
	rank := make([]float64, len(neighbors))
	next := make([]float64, len(neighbors))
	for _, seed := range seeds {
		rank[seed] = 1 / float64(len(seeds))
	}
	for range pprIterations {
		clear(next)
		var dangling float64
		for node, adjacent := range neighbors {
			if len(adjacent) == 0 {
				dangling += rank[node]
				continue
			}
			if rank[node] == 0 {
				continue
			}
			share := pprDamping * rank[node] / float64(len(adjacent))
			for _, target := range adjacent {
				next[target] += share
			}
		}
		restart := (1 - pprDamping + pprDamping*dangling) / float64(len(seeds))
		for _, seed := range seeds {
			next[seed] += restart
		}
		var delta float64
		for i, value := range next {
			delta += math.Abs(value - rank[i])
		}
		rank, next = next, rank
		if delta <= pprTolerance {
			break
		}
	}
	return rank
}

func contextSemanticScores(idx *tqindex.Index, query string, defs []SymbolDef, seeds []int) (map[contextSymbolID]float64, error) {
	if idx == nil || idx.Len() == 0 {
		return nil, nil
	}
	query = strings.TrimSpace(query)
	if query == "" {
		names := make([]string, 0, len(seeds))
		for _, seed := range seeds {
			names = append(names, defs[seed].DisplayName())
		}
		query = strings.Join(names, " ")
	}
	// Search the whole index so historical hits cannot displace current
	// declarations in a fixed-size shortlist.
	hits, err := idx.Search(context.Background(), query, tqindex.NewStructuralEmbedder(), tqindex.SearchOptions{TopK: idx.Len()})
	if err != nil {
		return nil, fmt.Errorf("score context query: %w", err)
	}
	scores := make(map[contextSymbolID]float64)
	for _, hit := range hits {
		if score := float64(hit.Score); score > 0 {
			id := contextSymbolID{filepath.ToSlash(filepath.Clean(hit.Path)), hit.IdentityKey}
			scores[id] = max(scores[id], min(score, 1))
		}
	}
	return scores, nil
}

func contextLexicalOverlap(terms map[string]struct{}, def SymbolDef) float64 {
	if len(terms) == 0 {
		return 0
	}
	matched := make(map[string]struct{})
	match := func(term string) {
		if _, ok := terms[term]; ok {
			matched[term] = struct{}{}
		}
	}
	for _, text := range []string{def.File, def.DisplayName(), def.Signature, def.Body} {
		visitContextTerms(text, match)
		if len(matched) == len(terms) {
			return 1
		}
	}
	return float64(len(matched)) / float64(len(terms))
}

func visitContextTerms(s string, visit func(string)) {
	for _, word := range strings.FieldsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		start := 0
		var previous rune
		for i, r := range word {
			if unicode.IsLower(previous) && unicode.IsUpper(r) {
				visit(strings.ToLower(word[start:i]))
				start = i
			}
			previous = r
		}
		visit(strings.ToLower(word[start:]))
	}
}

func packRankedContext(ranked []BudgetedContextItem, budget int) *BudgetedContextResult {
	result := &BudgetedContextResult{
		Items:        make([]BudgetedContextItem, 0),
		BudgetTokens: budget,
	}
	signaturesOnly := false
	for _, item := range ranked {
		remaining := budget - result.UsedTokens
		bodyTokens := EstimateTokens(item.Body)
		signaturesOnly = signaturesOnly || bodyTokens > remaining
		if bodyTokens > 0 && !signaturesOnly {
			item.Tokens = bodyTokens
			item.Signature = ""
		} else {
			item.Body = ""
			item.SignatureOnly = true
			item.Tokens = EstimateTokens(item.Signature)
			if item.Tokens == 0 || item.Tokens > remaining {
				result.Omitted++
				continue
			}
			result.Truncated = result.Truncated || bodyTokens > 0
		}
		result.Items = append(result.Items, item)
		result.UsedTokens += item.Tokens
	}
	result.Truncated = result.Truncated || result.Omitted > 0
	return result
}
