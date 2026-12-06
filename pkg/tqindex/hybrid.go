package tqindex

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/odvcencio/graft/pkg/object"
)

// HybridSearchOptions sets semantic filters and relative weights for reciprocal
// rank fusion. Zero RRFK selects 60. If both weights are zero they default to
// equal weights. Otherwise a zero weight disables that ranking.
type HybridSearchOptions struct {
	SearchOptions
	RRFK           int
	SemanticWeight float64
	LexicalWeight  float64
}

type hybridRank struct {
	hit   SearchHit
	score float64
	exact bool
}

// HybridSearch combines TurboQuant similarity with BM25 over chunk metadata.
// Score is the fused rank score. A positive MinScore keeps only candidates
// that meet the similarity threshold in the semantic ranking.
func (idx *Index) HybridSearch(ctx context.Context, query string, embedder Embedder, opts HybridSearchOptions) ([]SearchHit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("tqindex: empty hybrid query")
	}
	if opts.RRFK < 0 {
		return nil, fmt.Errorf("tqindex: RRFK must be non-negative")
	}
	for _, w := range []float64{opts.SemanticWeight, opts.LexicalWeight} {
		if w < 0 || math.IsNaN(w) || math.IsInf(w, 0) {
			return nil, fmt.Errorf("tqindex: hybrid weights must be finite and non-negative")
		}
	}
	rrfK := float64(opts.RRFK)
	if rrfK == 0 {
		rrfK = 60
	}
	semanticWeight, lexicalWeight := opts.SemanticWeight, opts.LexicalWeight
	if weight := max(semanticWeight, lexicalWeight); weight > 0 {
		semanticWeight /= weight
		lexicalWeight /= weight
	} else {
		semanticWeight, lexicalWeight = 1, 1
	}
	topK := opts.TopK
	if topK <= 0 {
		topK = 10
	}
	candidateOpts := opts.SearchOptions
	candidateOpts.TopK = max(topK, 64)

	fused := make(map[object.Hash]hybridRank)
	if semanticWeight > 0 || opts.MinScore > 0 {
		semantic, err := idx.Search(ctx, query, embedder, candidateOpts)
		if err != nil {
			return nil, err
		}
		sort.Slice(semantic, func(i, j int) bool {
			if semantic[i].Score != semantic[j].Score {
				return semantic[i].Score > semantic[j].Score
			}
			return semantic[i].ChunkHash < semantic[j].ChunkHash
		})
		for i, hit := range semantic {
			fused[hit.ChunkHash] = hybridRank{hit: hit, score: semanticWeight / (rrfK + float64(i+1))}
		}
	}

	if lexicalWeight > 0 {
		lexical, err := idx.rankLexical(ctx, query, candidateOpts)
		if err != nil {
			return nil, err
		}
		for i, candidate := range lexical {
			rank, found := fused[candidate.hit.ChunkHash]
			if !found {
				if opts.MinScore > 0 {
					continue
				}
				rank.hit = candidate.hit
			}
			rank.score += lexicalWeight / (rrfK + float64(i+1))
			if candidate.exact {
				rank.score += lexicalWeight / (rrfK + 1)
			}
			fused[rank.hit.ChunkHash] = rank
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ranked := make([]hybridRank, 0, len(fused))
	for _, result := range fused {
		if result.score > 0 {
			ranked = append(ranked, result)
		}
	}
	sortHybridRanks(ranked)
	n := min(topK, len(ranked))
	hits := make([]SearchHit, 0, n)
	for _, result := range ranked[:n] {
		result.hit.Score = float32(result.score)
		hits = append(hits, result.hit)
	}
	return hits, nil
}

func sortHybridRanks(ranks []hybridRank) {
	sort.Slice(ranks, func(i, j int) bool {
		if ranks[i].exact != ranks[j].exact {
			return ranks[i].exact
		}
		if ranks[i].score != ranks[j].score {
			return ranks[i].score > ranks[j].score
		}
		return ranks[i].hit.ChunkHash < ranks[j].hit.ChunkHash
	})
}

func (idx *Index) rankLexical(ctx context.Context, query string, opts SearchOptions) ([]hybridRank, error) {
	terms := make(map[string]int)
	for _, tok := range tokenizeIdentifiers(query) {
		if _, exists := terms[tok]; !exists {
			terms[tok] = len(terms)
		}
	}
	exactIDs := make(map[string]bool)
	for _, identifier := range strings.FieldsFunc(query, func(r rune) bool {
		return r != '_' && r != '$' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		exactIDs[identifier] = true
	}

	// Snapshot metadata under the lock and tokenize outside it.
	idx.mu.RLock()
	docs := make([]SearchHit, 0, len(idx.records))
	for hash, rec := range idx.records {
		if opts.Allowed != nil {
			if _, ok := opts.Allowed[hash]; !ok {
				continue
			}
		}
		if (opts.FilterTier != nil && rec.Tier != *opts.FilterTier) ||
			!strings.HasPrefix(rec.Path, opts.PathPrefix) ||
			!matchesDeclKindFilter(rec.DeclKind, opts.DeclKind) {
			continue
		}
		docs = append(docs, SearchHit{
			ChunkHash:     hash,
			Path:          rec.Path,
			IdentityKey:   rec.IdentityKey,
			DeclKind:      rec.DeclKind,
			Signature:     rec.Signature,
			Tier:          rec.Tier,
			SemanticDrift: rec.SemanticDrift,
		})
	}
	idx.mu.RUnlock()

	type match struct {
		hit    SearchHit
		tf     map[int]int
		length float64
		exact  bool
	}
	df := make([]int, len(terms))
	var matches []match
	var totalLength float64
	for _, doc := range docs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		tokens := tokenizeIdentifiers(doc.IdentityKey + " " + doc.Path + " " + doc.Signature + " " + doc.DeclKind)
		length := float64(len(tokens))
		totalLength += length
		exact := exactIDs[hybridIdentifier(doc.IdentityKey)]
		var tf map[int]int
		for _, token := range tokens {
			if term, ok := terms[token]; ok {
				if tf == nil {
					tf = make(map[int]int)
				}
				if tf[term] == 0 {
					df[term]++
				}
				tf[term]++
			}
		}
		if tf != nil || exact {
			matches = append(matches, match{hit: doc, tf: tf, length: length, exact: exact})
		}
	}
	if len(matches) == 0 {
		return nil, nil
	}

	avgLength := max(1, totalLength/float64(len(docs)))
	idf := make([]float64, len(df))
	for term, count := range df {
		idf[term] = math.Log1p((float64(len(docs)-count) + 0.5) / (float64(count) + 0.5))
	}
	const k1, b = 1.2, 0.75
	ranked := make([]hybridRank, 0, len(matches))
	var matchedTerms []int
	for _, m := range matches {
		var score float64
		norm := k1 * (1 - b + b*m.length/avgLength)
		matchedTerms = matchedTerms[:0]
		for term := range m.tf {
			matchedTerms = append(matchedTerms, term)
		}
		slices.Sort(matchedTerms)
		for _, term := range matchedTerms {
			tf := float64(m.tf[term])
			score += idf[term] * tf * (k1 + 1) / (tf + norm)
		}
		ranked = append(ranked, hybridRank{hit: m.hit, score: score, exact: m.exact})
	}
	// Keep exact names in the lexical shortlist even when their tokens are
	// common or too short for BM25.
	sortHybridRanks(ranked)
	return ranked[:min(len(ranked), opts.TopK)], nil
}

// Entity identity keys end in the declaration name and ordinal.
func hybridIdentifier(key string) string {
	if strings.HasPrefix(key, "decl:") {
		if prefix, _, ok := strings.Cut(key, "#sub:"); ok {
			key = prefix
		}
		if i := strings.LastIndexByte(key, ':'); i > 0 {
			key = key[:i]
			return key[strings.LastIndexByte(key, ':')+1:]
		}
	}
	return key
}
