package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/odvcencio/graft/pkg/repo"
)

// mcpSemanticToolDefs returns pure Layer 1 TurboQuant semantic intelligence MCP tool definitions.
func mcpSemanticToolDefs() []mcpTool {
	return []mcpTool{
		{
			Name:        "graft_ci_semantic_search",
			Description: "Semantic search over code chunks using TurboQuant GTQV vector quantization. Searches HEAD declarations or commit history by natural-language or code concept query.",
			InputSchema: mcpSchema{
				Properties: map[string]mcpProperty{
					"query":       {Type: "string", Description: "natural-language or symbol query to search for (required)"},
					"top_k":       {Type: "integer", Description: "maximum number of results to return (default 10)"},
					"min_score":   {Type: "number", Description: "minimum cosine similarity score threshold (optional)"},
					"fastscan":    {Type: "boolean", Description: "use AVX2/NEON FastScan SIMD scoring instead of Matryoshka two-stage funnel (default false)"},
					"hybrid":      {Type: "boolean", Description: "combine semantic and lexical rankings and return fused scores (default false)"},
					"history":     {Type: "boolean", Description: "search across commit history in addition to HEAD (default false)"},
					"max_commits": {Type: "integer", Description: "maximum number of historical commits to scan when history=true (default 200)"},
					"path_prefix": {Type: "string", Description: "restrict results to file paths matching this prefix, e.g. 'pkg/repo/' (optional)"},
					"kind":        {Type: "string", Description: "filter by declaration kind, e.g. 'func', 'method', 'type', 'struct', 'class' (optional)"},
				},
				Required: []string{"query"},
			}.toMap(),
		},
		{
			Name:        "graft_ci_semantic_drift",
			Description: "Measure per-commit TurboQuant semantic drift across changed declaration chunks in commit history, optionally filtered by minimum drift or a specific entity (path::name).",
			InputSchema: mcpSchema{
				Properties: map[string]mcpProperty{
					"limit":     {Type: "integer", Description: "maximum number of commits to return (default 20)"},
					"min_drift": {Type: "number", Description: "minimum per-commit max semantic drift threshold, >= 0 (optional)"},
					"entity":    {Type: "string", Description: "filter commits to a specific entity selector, e.g. 'path/to/file.go::FuncName' or entity key (optional)"},
				},
			}.toMap(),
		},
	}
}

// mcpDispatchSemanticTool handles Layer 1 semantic MCP tools.
// Returns (result, true, err) when name matches a semantic tool, or (nil, false, nil) otherwise.
// When r is nil, the repository at "." is opened automatically.
func mcpDispatchSemanticTool(ctx context.Context, r *repo.Repo, name string, args map[string]any) (any, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	switch name {
	case "graft_ci_semantic_search":
		res, err := mcpToolCISemanticSearch(ctx, r, args)
		return res, true, err
	case "graft_ci_semantic_drift":
		res, err := mcpToolCISemanticDrift(ctx, r, args)
		return res, true, err
	default:
		return nil, false, nil
	}
}

func mcpToolCISemanticSearch(ctx context.Context, r *repo.Repo, args map[string]any) (any, error) {
	query := strings.TrimSpace(mcpArgString(args, "query"))
	if query == "" {
		return nil, fmt.Errorf("query is required")
	}

	topK := 10
	if n, ok, err := mcpArgOptionalInt(args, "top_k"); err != nil {
		return nil, err
	} else if ok {
		if n <= 0 {
			return nil, fmt.Errorf("top_k must be positive")
		}
		topK = n
	}

	var minScore float32
	if f, ok, err := mcpArgOptionalFloat32(args, "min_score"); err != nil {
		return nil, err
	} else if ok {
		minScore = f
	}

	fastscan := mcpArgBool(args, "fastscan")
	hybrid := mcpArgBool(args, "hybrid")
	history := mcpArgBool(args, "history")

	maxCommits := 0
	if n, ok, err := mcpArgOptionalInt(args, "max_commits"); err != nil {
		return nil, err
	} else if ok {
		if n < 0 {
			return nil, fmt.Errorf("max_commits must be non-negative")
		}
		maxCommits = n
	}

	pathPrefix := strings.TrimSpace(mcpArgString(args, "path_prefix"))
	if pathPrefix != "" {
		cleaned := filepath.ToSlash(filepath.Clean(pathPrefix))
		if cleaned == "." {
			pathPrefix = ""
		} else {
			pathPrefix = strings.TrimPrefix(cleaned, "./")
		}
	}

	declKind := strings.TrimSpace(mcpArgString(args, "kind"))

	if r == nil {
		var err error
		r, err = openRepo(".")
		if err != nil {
			return nil, fmt.Errorf("open repo: %w", err)
		}
	}

	results, err := searchSemanticChunks(ctx, r, query, repo.SemanticSearchOptions{
		TopK:        topK,
		MinScore:    minScore,
		UseFastScan: fastscan,
		History:     history,
		MaxCommits:  maxCommits,
		PathPrefix:  pathPrefix,
		DeclKind:    declKind,
	}, hybrid)
	if err != nil {
		return nil, err
	}
	if results == nil {
		results = []repo.SemanticSearchResult{}
	}

	return mcpVersionedMap(map[string]any{
		"query":    query,
		"history":  history,
		"fastscan": fastscan,
		"count":    len(results),
		"results":  results,
	}), nil
}

func mcpToolCISemanticDrift(ctx context.Context, r *repo.Repo, args map[string]any) (any, error) {
	limit := 20
	if n, ok, err := mcpArgOptionalInt(args, "limit"); err != nil {
		return nil, err
	} else if ok {
		if n <= 0 {
			return nil, fmt.Errorf("limit must be positive")
		}
		limit = n
	}

	var minDrift float32
	if f, ok, err := mcpArgOptionalFloat32(args, "min_drift"); err != nil {
		return nil, err
	} else if ok {
		if f < 0 {
			return nil, fmt.Errorf("min_drift must be non-negative")
		}
		minDrift = f
	}

	opts := repo.SemanticDriftOptions{
		Limit:    limit,
		MinDrift: minDrift,
	}

	entitySelector := strings.TrimSpace(mcpArgString(args, "entity"))
	if entitySelector != "" {
		selector, err := parseLogEntitySelector(entitySelector)
		if err != nil {
			return nil, err
		}
		opts.EntityPath = selector.Path
		opts.EntityKey = selector.Key
	}

	if r == nil {
		var err error
		r, err = openRepo(".")
		if err != nil {
			return nil, fmt.Errorf("open repo: %w", err)
		}
	}

	headHash, err := r.ResolveRef("HEAD")
	if err != nil {
		return nil, fmt.Errorf("resolve HEAD: %w", err)
	}

	entries, err := r.LogSemanticDrift(ctx, headHash, opts)
	if err != nil {
		return nil, err
	}

	commits := make([]JSONLogSemanticDriftCommit, 0, len(entries))
	for _, e := range entries {
		chunks := e.TopChunks
		if chunks == nil {
			chunks = []repo.ChunkDriftDetail{}
		}
		commits = append(commits, JSONLogSemanticDriftCommit{
			Hash:         string(e.Hash),
			ShortHash:    shortHash(e.Hash),
			Author:       e.Commit.Author,
			Date:         time.Unix(e.Commit.Timestamp, 0).Format("2006-01-02 15:04:05"),
			Timestamp:    e.Commit.Timestamp,
			Message:      e.Commit.Message,
			MaxDrift:     e.MaxDrift,
			AvgDrift:     e.AvgDrift,
			MinCosine:    e.MinCosine,
			ChangedCount: e.ChangedCount,
			TopChunks:    chunks,
		})
	}

	resp := map[string]any{
		"head":    string(headHash),
		"count":   len(commits),
		"commits": commits,
	}
	if entitySelector != "" {
		resp["entity"] = entitySelector
	}
	return mcpVersionedMap(resp), nil
}

func mcpArgOptionalFloat32(args map[string]any, key string) (float32, bool, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return 0, false, nil
	}
	var f float64
	switch value := v.(type) {
	case float32:
		f = float64(value)
	case float64:
		f = value
	case int:
		f = float64(value)
	case int32:
		f = float64(value)
	case int64:
		f = float64(value)
	case json.Number:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(string(value)), 64)
		if err != nil {
			return 0, true, fmt.Errorf("%s must be a number", key)
		}
		f = parsed
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			return 0, true, fmt.Errorf("%s must be a number", key)
		}
		f = parsed
	default:
		return 0, true, fmt.Errorf("%s must be a number", key)
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, true, fmt.Errorf("%s must be a finite number", key)
	}
	return float32(f), true, nil
}
