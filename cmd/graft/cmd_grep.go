package main

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"

	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/repo"
	"github.com/odvcencio/graft/pkg/tqindex"
	"github.com/spf13/cobra"
)

func newGrepCmd() *cobra.Command {
	var caseInsensitive bool
	var fixedString bool
	var entityMode bool
	var kindFilter string
	var jsonOutput bool
	var lineMode bool
	var structural bool
	var rewrite string
	var sexp bool
	var history bool
	var semantic bool
	var hybrid bool
	var fastScan bool
	var topK int
	var minScore float32
	var since string
	var until string
	var maxCommits int

	cmd := &cobra.Command{
		Use:   "grep [-L] [-S] [-i] [-F] [--entity] [--kind <kind>] [--json] [--rewrite <template>] [--sexp] [--history] [--since <ref>] [--until <ref>] [--max-commits <n>] <pattern> [<pathspec>...]",
		Short: "Search tracked files using structural (AST-aware) pattern matching",
		Long: `Search tracked files for a pattern using structural (AST-aware) matching.

By default, patterns are matched structurally using tree-sitter. Use
metavariables ($NAME, $$$ARGS, $_) to match AST nodes:

  graft grep 'func $NAME($$$) error'
  graft grep '$X != nil'

Use -L/--line to fall back to traditional line-level grep:

  graft grep -L "TODO"
  graft grep -Li "fixme"

Use --entity to search entity names:

  graft grep --entity "Process" --kind declaration

Use --history to search across commit history instead of the working tree:

  graft grep --history 'func $NAME($$$) error'
  graft grep --history --since v1.0 --until HEAD 'func $NAME($$$)'
  graft grep --history --max-commits 50 '$X != nil'

The -i and -F flags only apply to line mode (--line) and are silently
ignored in structural mode.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if hybrid && !semantic {
				return fmt.Errorf("--hybrid requires --semantic")
			}
			if semantic {
				if lineMode {
					return fmt.Errorf("--semantic cannot be used with --line")
				}
				if structural {
					return fmt.Errorf("--semantic cannot be used with --structural")
				}
				if entityMode {
					return fmt.Errorf("--semantic cannot be used with --entity")
				}
				if rewrite != "" {
					return fmt.Errorf("--semantic cannot be used with --rewrite")
				}
				if sexp {
					return fmt.Errorf("--semantic cannot be used with --sexp")
				}
				if since != "" || until != "" {
					return fmt.Errorf("--semantic cannot be used with --since or --until")
				}
				if len(args) > 2 {
					return fmt.Errorf("--semantic accepts at most one path prefix argument")
				}
				if topK <= 0 {
					return fmt.Errorf("--top must be positive, got %d", topK)
				}
				if math.IsNaN(float64(minScore)) || math.IsInf(float64(minScore), 0) || minScore < -1 || minScore > 1 {
					return fmt.Errorf("--min-score must be a finite number in [-1, 1], got %v", minScore)
				}
			}

			// --kind without --entity or --semantic is an error.
			if kindFilter != "" && !entityMode && !semantic {
				return fmt.Errorf("--kind requires --entity or --semantic")
			}

			// --history is incompatible with --entity, --line, and --rewrite (but compatible with --semantic).
			if history && !semantic {
				if entityMode {
					return fmt.Errorf("--history cannot be used with --entity")
				}
				if lineMode {
					return fmt.Errorf("--history cannot be used with --line")
				}
				if rewrite != "" {
					return fmt.Errorf("--history cannot be used with --rewrite")
				}
			}

			r, err := openRepoForCommand(cmd, ".")
			if err != nil {
				return err
			}

			// Execution flow:
			// 0. --semantic -> TurboQuant semantic chunk search (HEAD or --history)
			// 1. --history  -> history grep (structural across commits)
			// 2. --entity   -> entity search (unchanged)
			// 3. --line     -> line-level grep (unchanged)
			// 4. default    -> structural grep (new default)
			if semantic {
				return runSemanticGrep(cmd, r, args, topK, minScore, fastScan, hybrid, history, maxCommits, kindFilter, jsonOutput)
			}

			if history {
				return runHistoryGrep(cmd, r, args, sexp, jsonOutput, since, until, maxCommits)
			}

			if entityMode {
				return runEntitySearch(cmd, r, args, caseInsensitive, kindFilter, jsonOutput)
			}

			if lineMode {
				return runLineGrep(cmd, r, args, caseInsensitive, fixedString, jsonOutput)
			}

			return runStructuralGrep(cmd, r, args, structural, sexp, rewrite, jsonOutput)
		},
	}

	cmd.Flags().BoolVarP(&caseInsensitive, "ignore-case", "i", false, "case insensitive matching (line mode only)")
	cmd.Flags().BoolVarP(&fixedString, "fixed-strings", "F", false, "interpret pattern as a fixed string (line mode only)")
	cmd.Flags().BoolVar(&entityMode, "entity", false, "search entity names instead of file content")
	cmd.Flags().StringVar(&kindFilter, "kind", "", "filter by entity kind (e.g. declaration, preamble)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "output results as JSON")
	cmd.Flags().BoolVarP(&lineMode, "line", "L", false, "force line-level grep instead of structural matching")
	cmd.Flags().BoolVarP(&structural, "structural", "S", false, "force structural mode (error instead of falling back to line grep)")
	cmd.Flags().StringVar(&rewrite, "rewrite", "", "replacement template for structural rewrite mode")
	cmd.Flags().BoolVar(&sexp, "sexp", false, "treat pattern as a raw tree-sitter S-expression")
	cmd.Flags().BoolVar(&history, "history", false, "search across commit history instead of the working tree")
	cmd.Flags().BoolVar(&semantic, "semantic", false, "semantic search over TurboQuant GTQV chunk vectors")
	cmd.Flags().BoolVar(&hybrid, "hybrid", false, "combine semantic and lexical rankings with --semantic")
	cmd.Flags().BoolVar(&fastScan, "fastscan", false, "use AVX2/NEON FastScan SIMD scoring for --semantic queries")
	cmd.Flags().IntVar(&topK, "top", 10, "maximum semantic matches to return with --semantic")
	cmd.Flags().Float32Var(&minScore, "min-score", 0, "minimum similarity score threshold for --semantic")
	cmd.Flags().StringVar(&since, "since", "", "oldest ref boundary for --history (tag, branch, or commit)")
	cmd.Flags().StringVar(&until, "until", "", "newest ref for --history (default: HEAD)")
	cmd.Flags().IntVar(&maxCommits, "max-commits", 1000, "maximum number of commits to search with --history")

	return cmd
}

func runSemanticGrep(cmd *cobra.Command, r *repo.Repo, args []string, topK int, minScore float32, fastScan, hybrid, history bool, maxCommits int, kindFilter string, jsonOutput bool) error {
	opts := repo.SemanticSearchOptions{
		TopK:        topK,
		MinScore:    minScore,
		UseFastScan: fastScan,
		History:     history,
		MaxCommits:  maxCommits,
		DeclKind:    kindFilter,
	}
	if len(args) > 1 {
		prefix := filepath.ToSlash(filepath.Clean(args[1]))
		if prefix == "." {
			prefix = ""
		}
		opts.PathPrefix = strings.TrimPrefix(prefix, "./")
	}

	results, err := searchSemanticChunks(cmd.Context(), r, args[0], opts, hybrid)
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	if jsonOutput {
		if results == nil {
			results = []repo.SemanticSearchResult{}
		}
		return writeJSON(out, JSONSemanticSearchOutput{
			Query:   args[0],
			History: history,
			Results: results,
		})
	}
	for _, res := range results {
		if res.CommitHash != "" {
			fmt.Fprintf(out, "%.3f\t%s\t%s\t%s\t%s\n", res.Score, shortHash(res.CommitHash), res.Path, res.IdentityKey, res.Signature)
		} else {
			fmt.Fprintf(out, "%.3f\t%s\t%s\t%s\n", res.Score, res.Path, res.IdentityKey, res.Signature)
		}
	}
	return nil
}

func searchSemanticChunks(ctx context.Context, r *repo.Repo, query string, opts repo.SemanticSearchOptions, hybrid bool) ([]repo.SemanticSearchResult, error) {
	if !hybrid {
		return r.SemanticSearch(ctx, query, opts)
	}
	if strings.TrimSpace(query) == "" {
		return nil, fmt.Errorf("semantic search: empty query")
	}
	head, err := r.ResolveRef("HEAD")
	if err != nil {
		return nil, fmt.Errorf("semantic search: resolve HEAD: %w", err)
	}
	commits, err := vectorCommits(r, head, opts.History, opts.MaxCommits)
	if err != nil {
		return nil, fmt.Errorf("semantic search: %w", err)
	}
	idx, err := r.OpenVectorIndex()
	if err != nil {
		return nil, err
	}
	emb := opts.Embedder
	if emb == nil {
		emb = tqindex.DefaultEmbedder()
	}
	allowed := make(map[object.Hash]struct{})
	firstSeen := make(map[object.Hash]vectorCommit)
	for i, commit := range commits {
		err := walkVectorTree(ctx, r, commit.TreeHash, commit.parentTree(r), i > 0, func(in tqindex.ChunkInput) error {
			if _, seen := allowed[in.ChunkHash]; seen {
				return nil
			}
			allowed[in.ChunkHash] = struct{}{}
			if opts.History {
				firstSeen[in.ChunkHash] = commit
			}
			if idx.HasAtTier(in.ChunkHash, emb.Tier()) {
				return nil
			}
			_, _, err := idx.UpsertChunk(ctx, in, emb)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	_ = idx.Save()

	hits, err := idx.HybridSearch(ctx, query, emb, tqindex.HybridSearchOptions{
		SearchOptions: tqindex.SearchOptions{
			TopK:        opts.TopK,
			MinScore:    opts.MinScore,
			UseFastScan: opts.UseFastScan,
			PathPrefix:  opts.PathPrefix,
			DeclKind:    opts.DeclKind,
			Allowed:     allowed,
		},
	})
	if err != nil {
		return nil, err
	}
	results := make([]repo.SemanticSearchResult, 0, len(hits))
	for _, hit := range hits {
		result := repo.SemanticSearchResult{
			ChunkHash:     hit.ChunkHash,
			Path:          hit.Path,
			IdentityKey:   hit.IdentityKey,
			DeclKind:      hit.DeclKind,
			Signature:     hit.Signature,
			Score:         hit.Score,
			Tier:          hit.Tier,
			SemanticDrift: hit.SemanticDrift,
		}
		if commit, ok := firstSeen[hit.ChunkHash]; ok {
			result.CommitHash = commit.hash
			line, _, _ := strings.Cut(strings.TrimSpace(commit.Message), "\n")
			result.CommitMessage = strings.TrimSpace(line)
		}
		results = append(results, result)
	}
	return results, nil
}

func runEntitySearch(cmd *cobra.Command, r *repo.Repo, args []string, caseInsensitive bool, kindFilter string, jsonOutput bool) error {
	opts := repo.EntitySearchOptions{
		CaseInsensitive: caseInsensitive,
		KindFilter:      kindFilter,
	}

	if len(args) > 1 {
		opts.PathPattern = args[1]
	}

	results, err := r.SearchEntities(args[0], opts)
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()

	if jsonOutput {
		jsonResults := make([]JSONEntitySearchResult, len(results))
		for i, res := range results {
			jsonResults[i] = JSONEntitySearchResult{
				Path:     res.Path,
				Name:     res.Name,
				Kind:     res.Kind,
				DeclKind: res.DeclKind,
				Key:      res.Key,
			}
		}
		return writeJSON(out, JSONEntitySearchOutput{Results: jsonResults})
	}

	for _, res := range results {
		fmt.Fprintf(out, "%s:%s:%s\n", res.Path, res.Kind, res.Name)
	}
	return nil
}

func runLineGrep(cmd *cobra.Command, r *repo.Repo, args []string, caseInsensitive, fixedString, jsonOutput bool) error {
	opts := repo.GrepOptions{
		Pattern:         args[0],
		CaseInsensitive: caseInsensitive,
		FixedString:     fixedString,
	}

	// If additional args provided, use first as path pattern.
	if len(args) > 1 {
		opts.PathPattern = args[1]
	}

	results, err := r.Grep(opts)
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()

	if jsonOutput {
		jsonResults := make([]JSONLineGrepResult, len(results))
		for i, res := range results {
			jsonResults[i] = JSONLineGrepResult{
				Path:    res.Path,
				Line:    res.Line,
				Content: res.Content,
			}
		}
		return writeJSON(out, JSONLineGrepOutput{Results: jsonResults})
	}

	for _, res := range results {
		fmt.Fprintf(out, "%s:%d:%s\n", res.Path, res.Line, res.Content)
	}
	return nil
}

// hasMetavariables returns true if the pattern contains $ metavariable syntax,
// which indicates the user intended a structural pattern.
func hasMetavariables(pattern string) bool {
	return strings.Contains(pattern, "$")
}

func runStructuralGrep(cmd *cobra.Command, r *repo.Repo, args []string, forceStructural, sexp bool, rewrite string, jsonOutput bool) error {
	pattern := args[0]

	opts := repo.StructuralGrepOptions{
		Context: cmd.Context(),
		Pattern: pattern,
		SExp:    sexp,
		Rewrite: rewrite,
	}
	if len(args) > 1 {
		opts.PathPattern = args[1]
	}

	results, err := r.StructuralGrep(opts)
	if err != nil {
		// If --structural / -S was explicitly set, always error.
		if forceStructural {
			return fmt.Errorf("structural grep failed: %w", err)
		}

		// If the pattern has no metavariables, fall back to line grep
		// with a warning.
		if !hasMetavariables(pattern) {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: structural match failed, falling back to line grep: %v\n", err)
			return runLineGrep(cmd, r, args, false, false, jsonOutput)
		}

		return fmt.Errorf("structural grep: %w", err)
	}

	// If no results and no metavariables and not forced, fall back to line grep.
	if len(results) == 0 && !forceStructural && !hasMetavariables(pattern) && !sexp {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: no structural matches, falling back to line grep\n")
		return runLineGrep(cmd, r, args, false, false, jsonOutput)
	}

	out := cmd.OutOrStdout()

	if jsonOutput {
		return writeJSON(out, formatStructuralJSON(results, rewrite != ""))
	}

	// Text output.
	if rewrite != "" {
		// In rewrite mode, show which files were modified.
		modified := rewrittenFiles(results)
		for _, path := range modified {
			fmt.Fprintf(out, "rewritten: %s\n", path)
		}
		fmt.Fprintf(out, "%d match(es) rewritten across %d file(s)\n", len(results), len(modified))
		return nil
	}

	for _, res := range results {
		// Header line: path:line :: entity context
		entityCtx := ""
		if res.EntityName != "" {
			entityCtx = fmt.Sprintf(" :: %s %s (%s)", res.EntityKind, res.EntityName, res.EntityKey)
		}
		fmt.Fprintf(out, "%s:%d%s\n", res.Path, res.StartLine, entityCtx)

		// Print captures indented.
		if len(res.Captures) > 0 {
			// Sort capture names for deterministic output.
			capNames := make([]string, 0, len(res.Captures))
			for name := range res.Captures {
				capNames = append(capNames, name)
			}
			sort.Strings(capNames)
			for _, name := range capNames {
				fmt.Fprintf(out, "  $%s = %s\n", name, res.Captures[name])
			}
		}
	}

	return nil
}

// rewrittenFiles returns a deduplicated, sorted list of file paths from results.
func rewrittenFiles(results []repo.StructuralGrepResult) []string {
	seen := make(map[string]bool)
	var paths []string
	for _, r := range results {
		if !seen[r.Path] {
			seen[r.Path] = true
			paths = append(paths, r.Path)
		}
	}
	sort.Strings(paths)
	return paths
}

// --- JSON types for structural grep output ---

// JSONStructuralGrepOutput is the top-level JSON output for structural grep.
type JSONStructuralGrepOutput struct {
	SchemaVersion int                        `json:"schemaVersion,omitempty"`
	Results       []JSONStructuralGrepResult `json:"results"`
	IsRewrite     bool                       `json:"isRewrite,omitempty"`
	Rewritten     []string                   `json:"rewritten,omitempty"`
}

// JSONStructuralGrepResult represents a single structural match in JSON.
type JSONStructuralGrepResult struct {
	Path        string            `json:"path"`
	StartLine   int               `json:"startLine"`
	EndLine     int               `json:"endLine"`
	MatchedText string            `json:"matchedText"`
	Captures    map[string]string `json:"captures,omitempty"`
	EntityName  string            `json:"entityName,omitempty"`
	EntityKind  string            `json:"entityKind,omitempty"`
	EntityKey   string            `json:"entityKey,omitempty"`
}

func formatStructuralJSON(results []repo.StructuralGrepResult, isRewrite bool) JSONStructuralGrepOutput {
	jsonResults := make([]JSONStructuralGrepResult, len(results))
	for i, res := range results {
		jsonResults[i] = JSONStructuralGrepResult{
			Path:        res.Path,
			StartLine:   res.StartLine,
			EndLine:     res.EndLine,
			MatchedText: res.MatchedText,
			Captures:    res.Captures,
			EntityName:  res.EntityName,
			EntityKind:  res.EntityKind,
			EntityKey:   res.EntityKey,
		}
	}

	out := JSONStructuralGrepOutput{
		Results:   jsonResults,
		IsRewrite: isRewrite,
	}
	if isRewrite {
		out.Rewritten = rewrittenFiles(results)
	}
	return out
}

// --- History grep ---

func runHistoryGrep(cmd *cobra.Command, r *repo.Repo, args []string, sexp, jsonOutput bool, since, until string, maxCommits int) error {
	pattern := args[0]

	opts := repo.HistoryGrepOptions{
		Context:    cmd.Context(),
		Pattern:    pattern,
		SExp:       sexp,
		Since:      since,
		Until:      until,
		MaxCommits: maxCommits,
	}
	if len(args) > 1 {
		opts.PathPattern = args[1]
	}

	results, err := r.HistoryGrep(opts)
	if err != nil {
		return fmt.Errorf("history grep: %w", err)
	}

	out := cmd.OutOrStdout()

	if jsonOutput {
		return writeJSON(out, formatHistoryGrepJSON(results))
	}

	for _, res := range results {
		// Format: commit_hash_short message
		//         path:line :: entity context
		shortHash := res.CommitHash
		if len(shortHash) > 10 {
			shortHash = shortHash[:10]
		}

		entityCtx := ""
		if res.EntityName != "" {
			entityCtx = fmt.Sprintf(" :: %s %s (%s)", res.EntityKind, res.EntityName, res.EntityKey)
		}
		fmt.Fprintf(out, "%s %s\n", shortHash, res.CommitMsg)
		fmt.Fprintf(out, "  %s:%d%s\n", res.Path, res.StartLine, entityCtx)

		// Print captures indented.
		if len(res.Captures) > 0 {
			capNames := make([]string, 0, len(res.Captures))
			for name := range res.Captures {
				capNames = append(capNames, name)
			}
			sort.Strings(capNames)
			for _, name := range capNames {
				fmt.Fprintf(out, "    $%s = %s\n", name, res.Captures[name])
			}
		}
	}

	return nil
}

// --- JSON types for history grep output ---

// JSONHistoryGrepOutput is the top-level JSON output for history grep.
type JSONHistoryGrepOutput struct {
	SchemaVersion int                     `json:"schemaVersion,omitempty"`
	Results       []JSONHistoryGrepResult `json:"results"`
}

// JSONHistoryGrepResult represents a single structural match in a historical commit.
type JSONHistoryGrepResult struct {
	CommitHash  string            `json:"commitHash"`
	CommitMsg   string            `json:"commitMsg"`
	Path        string            `json:"path"`
	StartLine   int               `json:"startLine"`
	EndLine     int               `json:"endLine"`
	MatchedText string            `json:"matchedText"`
	Captures    map[string]string `json:"captures,omitempty"`
	EntityName  string            `json:"entityName,omitempty"`
	EntityKind  string            `json:"entityKind,omitempty"`
	EntityKey   string            `json:"entityKey,omitempty"`
}

func formatHistoryGrepJSON(results []repo.HistoryGrepResult) JSONHistoryGrepOutput {
	jsonResults := make([]JSONHistoryGrepResult, len(results))
	for i, res := range results {
		jsonResults[i] = JSONHistoryGrepResult{
			CommitHash:  res.CommitHash,
			CommitMsg:   res.CommitMsg,
			Path:        res.Path,
			StartLine:   res.StartLine,
			EndLine:     res.EndLine,
			MatchedText: res.MatchedText,
			Captures:    res.Captures,
			EntityName:  res.EntityName,
			EntityKind:  res.EntityKind,
			EntityKey:   res.EntityKey,
		}
	}
	return JSONHistoryGrepOutput{Results: jsonResults}
}
