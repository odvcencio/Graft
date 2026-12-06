package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/odvcencio/graft/pkg/codegraph"
	"github.com/odvcencio/graft/pkg/repo"
	"github.com/odvcencio/graft/pkg/userconfig"
	"github.com/spf13/cobra"
)

// JSONWorkspaceSearchOutput is the top-level JSON output for
// "graft workspace search [--semantic] --json".
type JSONWorkspaceSearchOutput struct {
	SchemaVersion int                              `json:"schemaVersion,omitempty"`
	Query         string                           `json:"query"`
	Mode          string                           `json:"mode"`
	Top           int                              `json:"top"`
	Workspaces    []string                         `json:"workspaces"`
	Warnings      []string                         `json:"warnings,omitempty"`
	Symbols       []codegraph.FederatedSymbolHit   `json:"symbols,omitempty"`
	Semantic      []codegraph.FederatedSemanticHit `json:"semantic,omitempty"`
}

// JSONWorkspaceImpactOutput is the top-level JSON output for
// "graft workspace impact --json".
type JSONWorkspaceImpactOutput struct {
	SchemaVersion int                            `json:"schemaVersion,omitempty"`
	SourceRepo    string                         `json:"sourceRepo"`
	Symbol        string                         `json:"symbol"`
	Workspaces    []string                       `json:"workspaces"`
	AffectedRepos []string                       `json:"affectedRepos"`
	Impacts       []codegraph.FederatedImpactHit `json:"impacts"`
	Warnings      []string                       `json:"warnings,omitempty"`
}

func newWorkspaceCmd() *cobra.Command {
	var jsonFlag bool

	cmd := &cobra.Command{
		Use:   "workspace",
		Short: "Manage workspaces and run federated multi-repo search and impact",
		Long:  `Add, list, remove, search, and analyze cross-repo impact across workspaces registered in ~/.graftconfig.`,
	}

	cmd.PersistentFlags().BoolVar(&jsonFlag, "json", false, "JSON output")

	cmd.AddCommand(newWorkspaceAddCmd(&jsonFlag))
	cmd.AddCommand(newWorkspaceListCmd(&jsonFlag))
	cmd.AddCommand(newWorkspaceRemoveCmd(&jsonFlag))
	cmd.AddCommand(newWorkspaceSearchCmd(&jsonFlag))
	cmd.AddCommand(newWorkspaceImpactCmd(&jsonFlag))

	return cmd
}

func newWorkspaceAddCmd(jsonFlag *bool) *cobra.Command {
	return &cobra.Command{
		Use:   "add <name> <path>",
		Short: "Register a workspace",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			wsPath := args[1]

			// Resolve to absolute path
			absPath, err := filepath.Abs(wsPath)
			if err != nil {
				return fmt.Errorf("resolve path: %w", err)
			}

			// Verify the path exists
			info, err := os.Stat(absPath)
			if err != nil {
				return fmt.Errorf("path %q does not exist: %w", absPath, err)
			}
			if !info.IsDir() {
				return fmt.Errorf("path %q is not a directory", absPath)
			}

			cfg, err := userconfig.Load()
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}

			if cfg.Workspaces == nil {
				cfg.Workspaces = make(map[string]string)
			}
			cfg.Workspaces[name] = absPath

			if err := userconfig.Save(cfg); err != nil {
				return fmt.Errorf("save config: %w", err)
			}

			if *jsonFlag {
				return writeJSON(cmd.OutOrStdout(), JSONWorkspaceMutationOutput{
					Status: "added",
					Name:   name,
					Path:   absPath,
				})
			}

			fmt.Fprintf(cmd.OutOrStdout(), "Workspace %q added: %s\n", name, absPath)
			return nil
		},
	}
}

func newWorkspaceListCmd(jsonFlag *bool) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List registered workspaces",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := userconfig.Load()
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}

			workspaces := cfg.Workspaces
			if workspaces == nil {
				workspaces = make(map[string]string)
			}

			if *jsonFlag {
				return writeJSON(cmd.OutOrStdout(), JSONWorkspacesOutput{Workspaces: workspaces})
			}

			if len(workspaces) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No workspaces registered.")
				fmt.Fprintln(cmd.OutOrStdout(), "Use 'graft workspace add <name> <path>' to register one.")
				return nil
			}

			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "NAME\tPATH")
			for name, path := range workspaces {
				fmt.Fprintf(w, "%s\t%s\n", name, path)
			}
			return w.Flush()
		},
	}
}

func newWorkspaceRemoveCmd(jsonFlag *bool) *cobra.Command {
	return &cobra.Command{
		Use:   "remove <name>",
		Short: "Unregister a workspace",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]

			cfg, err := userconfig.Load()
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}

			if cfg.Workspaces == nil {
				return fmt.Errorf("workspace %q not found", name)
			}

			if _, ok := cfg.Workspaces[name]; !ok {
				return fmt.Errorf("workspace %q not found", name)
			}

			delete(cfg.Workspaces, name)
			if len(cfg.Workspaces) == 0 {
				cfg.Workspaces = nil
			}

			if err := userconfig.Save(cfg); err != nil {
				return fmt.Errorf("save config: %w", err)
			}

			if *jsonFlag {
				return writeJSON(cmd.OutOrStdout(), JSONWorkspaceMutationOutput{
					Status: "removed",
					Name:   name,
				})
			}

			fmt.Fprintf(cmd.OutOrStdout(), "Workspace %q removed\n", name)
			return nil
		},
	}
}

func newWorkspaceSearchCmd(jsonFlag *bool) *cobra.Command {
	var (
		semanticFlag   bool
		topN           int
		workspaceFlags []string
	)

	cmd := &cobra.Command{
		Use:   "search <query>",
		Short: "Search symbols or TurboQuant semantic vectors across registered workspaces",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			query := strings.TrimSpace(args[0])
			if query == "" {
				return usageError(cmd, fmt.Errorf("search query must not be empty"))
			}
			if topN <= 0 {
				return usageError(cmd, fmt.Errorf("--top must be positive, got %d", topN))
			}

			workspaces, err := resolveCommandWorkspaces(workspaceFlags)
			if err != nil {
				return err
			}
			wsNames := sortedWorkspaceNames(workspaces)

			if semanticFlag {
				if len(workspaces) == 0 {
					if *jsonFlag {
						return writeJSON(cmd.OutOrStdout(), JSONWorkspaceSearchOutput{
							Query:      query,
							Mode:       "semantic",
							Top:        topN,
							Workspaces: wsNames,
							Semantic:   []codegraph.FederatedSemanticHit{},
						})
					}
					fmt.Fprintln(cmd.OutOrStdout(), "No workspaces registered.")
					fmt.Fprintln(cmd.OutOrStdout(), "Use 'graft workspace add <name> <path>' to register one.")
					return nil
				}

				hits, err := codegraph.SearchFederatedSemantic(cmd.Context(), workspaces, query, topN)
				if err != nil {
					return err
				}
				if hits == nil {
					hits = []codegraph.FederatedSemanticHit{}
				}

				if *jsonFlag {
					return writeJSON(cmd.OutOrStdout(), JSONWorkspaceSearchOutput{
						Query:      query,
						Mode:       "semantic",
						Top:        topN,
						Workspaces: wsNames,
						Semantic:   hits,
					})
				}

				if len(hits) == 0 {
					fmt.Fprintf(cmd.OutOrStdout(), "No semantic matches for %q across %d workspace(s).\n", query, len(wsNames))
					return nil
				}

				w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
				fmt.Fprintln(w, "SCORE\tREPO\tPATH\tIDENTITY\tSIGNATURE")
				for _, h := range hits {
					fmt.Fprintf(w, "%.4f\t%s\t%s\t%s\t%s\n", h.Score, h.Repo, h.Path, h.IdentityKey, h.Signature)
				}
				return w.Flush()
			}

			// Symbol search across all 206 languages via Layer 1 FederatedGraph.
			if len(workspaces) == 0 {
				if *jsonFlag {
					return writeJSON(cmd.OutOrStdout(), JSONWorkspaceSearchOutput{
						Query:      query,
						Mode:       "symbol",
						Top:        topN,
						Workspaces: wsNames,
						Symbols:    []codegraph.FederatedSymbolHit{},
					})
				}
				fmt.Fprintln(cmd.OutOrStdout(), "No workspaces registered.")
				fmt.Fprintln(cmd.OutOrStdout(), "Use 'graft workspace add <name> <path>' to register one.")
				return nil
			}

			fg, err := codegraph.BuildFederatedGraph(workspaces)
			if err != nil {
				return err
			}
			hits := fg.SearchSymbol(query, topN)
			if hits == nil {
				hits = []codegraph.FederatedSymbolHit{}
			}

			if *jsonFlag {
				return writeJSON(cmd.OutOrStdout(), JSONWorkspaceSearchOutput{
					Query:      query,
					Mode:       "symbol",
					Top:        topN,
					Workspaces: fg.RepoNames,
					Warnings:   fg.Warnings,
					Symbols:    hits,
				})
			}

			if len(hits) == 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "No symbol matches for %q across %d workspace(s).\n", query, len(fg.RepoNames))
				return nil
			}

			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "REPO\tFILE\tLINE\tLANGUAGE\tSYMBOL\tKIND")
			for _, h := range hits {
				symDisplay := h.Name
				if h.Receiver != "" {
					symDisplay = h.Receiver + "." + h.Name
				}
				fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s\n", h.Repo, h.File, h.StartLine, h.Language, symDisplay, h.DeclKind)
			}
			return w.Flush()
		},
	}

	cmd.Flags().BoolVar(&semanticFlag, "semantic", false, "search TurboQuant semantic vector indexes across workspaces")
	cmd.Flags().IntVar(&topN, "top", 20, "maximum number of results to return")
	cmd.Flags().StringArrayVar(&workspaceFlags, "workspace", nil, "workspace override as name=path (repeatable; defaults to ~/.graftconfig)")
	return cmd
}

func newWorkspaceImpactCmd(jsonFlag *bool) *cobra.Command {
	var workspaceFlags []string

	cmd := &cobra.Command{
		Use:   "impact <repo::symbol|symbol>",
		Short: "Find cross-repo callers of a symbol across registered workspaces",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			workspaces, err := resolveCommandWorkspaces(workspaceFlags)
			if err != nil {
				return err
			}
			sourceRepo, symbolName, err := parseWorkspaceImpactTarget(args[0], workspaces)
			if err != nil {
				return usageError(cmd, err)
			}
			wsNames := sortedWorkspaceNames(workspaces)

			if len(workspaces) == 0 {
				if *jsonFlag {
					return writeJSON(cmd.OutOrStdout(), JSONWorkspaceImpactOutput{
						SourceRepo:    sourceRepo,
						Symbol:        symbolName,
						Workspaces:    wsNames,
						AffectedRepos: []string{},
						Impacts:       []codegraph.FederatedImpactHit{},
					})
				}
				fmt.Fprintln(cmd.OutOrStdout(), "No workspaces registered.")
				fmt.Fprintln(cmd.OutOrStdout(), "Use 'graft workspace add <name> <path>' to register one.")
				return nil
			}

			fg, err := codegraph.BuildFederatedGraph(workspaces)
			if err != nil {
				return err
			}
			hits := fg.FindCrossRepoCallers(sourceRepo, symbolName)
			if hits == nil {
				hits = []codegraph.FederatedImpactHit{}
			}

			affectedSet := make(map[string]struct{})
			for _, h := range hits {
				affectedSet[h.TargetRepo] = struct{}{}
			}
			affectedRepos := make([]string, 0, len(affectedSet))
			for repoName := range affectedSet {
				affectedRepos = append(affectedRepos, repoName)
			}
			sort.Strings(affectedRepos)

			if *jsonFlag {
				return writeJSON(cmd.OutOrStdout(), JSONWorkspaceImpactOutput{
					SourceRepo:    sourceRepo,
					Symbol:        symbolName,
					Workspaces:    fg.RepoNames,
					AffectedRepos: affectedRepos,
					Impacts:       hits,
					Warnings:      fg.Warnings,
				})
			}

			if len(hits) == 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "No cross-repo callers found for %s::%s across %d workspace(s).\n", sourceRepo, symbolName, len(fg.RepoNames))
				return nil
			}

			fmt.Fprintf(cmd.OutOrStdout(), "Impact for %s::%s: %d caller(s) across %d downstream repo(s)\n", sourceRepo, symbolName, len(hits), len(affectedRepos))
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "REPO\tFILE\tLINE\tCALLER\tREFERENCE")
			for _, h := range hits {
				fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\n", h.TargetRepo, h.File, h.Line, h.Entity, h.QualifiedRef)
			}
			return w.Flush()
		},
	}

	cmd.Flags().StringArrayVar(&workspaceFlags, "workspace", nil, "workspace override as name=path (repeatable; defaults to ~/.graftconfig)")
	return cmd
}

func resolveCommandWorkspaces(explicit []string) (map[string]string, error) {
	if len(explicit) > 0 {
		out := make(map[string]string, len(explicit))
		for _, spec := range explicit {
			spec = strings.TrimSpace(spec)
			if spec == "" {
				continue
			}
			var name, wsPath string
			if left, right, ok := strings.Cut(spec, "="); ok {
				name = strings.TrimSpace(left)
				wsPath = strings.TrimSpace(right)
			} else {
				wsPath = spec
				absPath, err := filepath.Abs(wsPath)
				if err != nil {
					return nil, fmt.Errorf("resolve workspace path %q: %w", wsPath, err)
				}
				name = filepath.Base(absPath)
			}
			if name == "" || wsPath == "" {
				return nil, fmt.Errorf("invalid --workspace %q (expected name=path or path)", spec)
			}
			out[name] = wsPath
		}
		return out, nil
	}

	cfg, err := userconfig.Load()
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	if cfg.Workspaces == nil {
		return map[string]string{}, nil
	}
	return cfg.Workspaces, nil
}

func sortedWorkspaceNames(workspaces map[string]string) []string {
	names := make([]string, 0, len(workspaces))
	for name := range workspaces {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func parseWorkspaceImpactTarget(arg string, workspaces map[string]string) (sourceRepo, symbolName string, err error) {
	raw := strings.TrimSpace(arg)
	if raw == "" {
		return "", "", fmt.Errorf("impact target must not be empty")
	}

	if !strings.HasPrefix(raw, "decl:") {
		if left, right, ok := strings.Cut(raw, "::"); ok {
			sourceRepo = strings.TrimSpace(left)
			symbolName = strings.TrimSpace(right)
			if sourceRepo == "" || symbolName == "" {
				return "", "", fmt.Errorf("impact target %q must be <repo::symbol> or <symbol>", arg)
			}
			return sourceRepo, symbolName, nil
		}
	}

	symbolName = raw
	sourceRepo = inferCurrentWorkspaceName(workspaces)
	return sourceRepo, symbolName, nil
}

func inferCurrentWorkspaceName(workspaces map[string]string) string {
	dir := ""
	if r, err := repo.Open("."); err == nil && r != nil {
		dir = r.RootDir
	} else if cwd, err := os.Getwd(); err == nil {
		dir = cwd
	}
	if dir == "" {
		return ""
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return filepath.Base(dir)
	}
	absDir = filepath.Clean(absDir)
	for _, name := range sortedWorkspaceNames(workspaces) {
		wsAbs, err := filepath.Abs(workspaces[name])
		if err != nil {
			continue
		}
		if filepath.Clean(wsAbs) == absDir {
			return name
		}
	}
	return filepath.Base(absDir)
}
