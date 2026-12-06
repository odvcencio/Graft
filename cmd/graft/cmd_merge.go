package main

import (
	"fmt"
	"io"

	"github.com/odvcencio/graft/pkg/repo"
	"github.com/spf13/cobra"
)

func newMergeCmd() *cobra.Command {
	var abortFlag bool
	var dryRunFlag bool
	var jsonFlag bool
	var explainFlag bool
	var gitDriver bool
	cmd := &cobra.Command{
		Use:   "merge <branch>",
		Short: "Merge a branch into the current branch",
		Args: func(cmd *cobra.Command, args []string) error {
			if gitDriver {
				if len(args) < 3 || len(args) > 4 {
					return fmt.Errorf("--git requires <base> <ours> <theirs> [pathname]")
				}
				return nil
			}
			return cobra.MaximumNArgs(1)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if explainFlag && (abortFlag || gitDriver) {
				return fmt.Errorf("--explain requires a branch merge or preview")
			}
			// Git custom merge-driver mode operates on the temp files git
			// provides (not a graft repo), so it runs before openRepo. git
			// reads the result from the ours (%A) file and a non-zero exit
			// signals that conflicts remain.
			if gitDriver {
				cmd.SilenceUsage = true
				cmd.SilenceErrors = true
				pathname := "merged"
				if len(args) >= 4 {
					pathname = args[3]
				}
				conflict, err := gitMergeDriver(args[0], args[1], args[2], pathname)
				if err != nil {
					return err
				}
				if conflict {
					return errMergeConflict
				}
				return nil
			}

			r, err := openRepoForCommand(cmd, ".")
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()

			if abortFlag {
				if len(args) > 0 {
					return fmt.Errorf("--abort takes no positional arguments")
				}
				if dryRunFlag {
					return fmt.Errorf("--abort and --dry-run are mutually exclusive")
				}
				if err := r.MergeAbort(); err != nil {
					return err
				}
				if jsonFlag {
					return writeJSON(out, JSONMergeOutput{
						Action:  "abort",
						Message: "merge aborted, working tree restored",
					})
				}
				fmt.Fprintln(out, "merge aborted, working tree restored")
				return nil
			}

			if len(args) < 1 {
				return fmt.Errorf("required argument <branch> not provided")
			}
			branchName := args[0]

			current, err := r.CurrentBranch()
			if err != nil {
				return err
			}

			if dryRunFlag {
				if jsonFlag {
					return runMergePreviewJSON(r, cmd, branchName, current, explainFlag)
				}
				return runMergePreview(r, out, branchName, current, explainFlag)
			}

			if !jsonFlag {
				fmt.Fprintf(out, "merging %s into %s...\n", branchName, current)
			}

			report, err := r.Merge(branchName)
			if err != nil {
				return err
			}

			if jsonFlag {
				if err := mergeReportToJSON(cmd, report, "merge", branchName, current, explainFlag); err != nil {
					return err
				}
				if report.HasConflicts {
					return conflictError(
						fmt.Errorf("merge completed with %d conflict(s); resolve conflicts and commit", report.TotalConflicts),
						"resolve conflicts and run `graft commit`",
					)
				}
				return nil
			}

			if report.IsFastForward {
				short := string(report.MergeCommit)
				if len(short) > 8 {
					short = short[:8]
				}
				fmt.Fprintf(out, "fast-forward %s to %s\n", current, short)
				if explainFlag {
					printMergeExplanation(out, explainMerge(report))
				}
				return nil
			}

			for _, f := range report.Files {
				printFileReport(out, f)
			}
			printMergeDetails(out, report, explainFlag)

			if report.HasConflicts {
				fmt.Fprintf(out, "merge completed with %d conflict", report.TotalConflicts)
				if report.TotalConflicts != 1 {
					fmt.Fprint(out, "s")
				}
				fmt.Fprintln(out)
				fmt.Fprintln(out, "fix conflicts and run graft commit")
				return conflictError(
					fmt.Errorf("merge completed with %d conflict(s); resolve conflicts and commit", report.TotalConflicts),
					"resolve conflicts and run `graft commit`",
				)
			} else {
				fmt.Fprintln(out, "merge completed cleanly")
				short := string(report.MergeCommit)
				if len(short) > 8 {
					short = short[:8]
				}
				fmt.Fprintf(out, "[%s %s] Merge branch '%s'\n", current, short, branchName)
			}

			return nil
		},
	}

	cmd.Flags().BoolVar(&abortFlag, "abort", false, "abort the current merge and restore original state")
	cmd.Flags().BoolVar(&dryRunFlag, "dry-run", false, "preview what a merge would do without modifying anything")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "output in JSON format")
	cmd.Flags().BoolVar(&explainFlag, "explain", false, "explain chunk resolutions, advisories, and conflicts")
	cmd.Flags().BoolVar(&gitDriver, "git", false, "act as a git merge driver: graft merge --git <base> <ours> <theirs> [pathname]")
	return cmd
}

// runMergePreview handles the --dry-run flag: it calls MergePreview and
// prints the report without modifying the working tree, staging, or refs.
func runMergePreview(r *repo.Repo, out io.Writer, branchName, current string, explain bool) error {
	fmt.Fprintf(out, "previewing merge of %s into %s...\n", branchName, current)

	report, err := r.MergePreview(branchName)
	if err != nil {
		return err
	}

	if report.IsFastForward {
		fmt.Fprintf(out, "merge would fast-forward %s\n", current)
		if explain {
			printMergeExplanation(out, explainMerge(report))
		}
		return nil
	}

	for _, f := range report.Files {
		printFileReport(out, f)
	}
	printMergeDetails(out, report, explain)

	if report.HasConflicts {
		fmt.Fprintf(out, "merge would produce %d conflict", report.TotalConflicts)
		if report.TotalConflicts != 1 {
			fmt.Fprint(out, "s")
		}
		fmt.Fprintln(out)
		return conflictError(
			fmt.Errorf("merge would produce %d conflict(s)", report.TotalConflicts),
			"inspect conflicts with `graft merge --dry-run --json` before merging",
		)
	} else {
		fmt.Fprintln(out, "merge would complete cleanly")
	}

	return nil
}

func printFileReport(out io.Writer, f repo.FileMergeReport) {
	switch f.Status {
	case "conflict":
		fmt.Fprintf(out, "  %s: CONFLICT — %d conflict", f.Path, f.ConflictCount)
		if f.ConflictCount != 1 {
			fmt.Fprint(out, "s")
		}
		fmt.Fprintln(out)
		for _, ec := range f.EntityConflicts {
			fmt.Fprintf(out, "    %s: %s\n", ec.Name, humanConflictType(ec.Type))
		}
	case "added":
		fmt.Fprintf(out, "  %s: %d entities (added)\n", f.Path, f.EntityCount)
	case "deleted":
		fmt.Fprintf(out, "  %s: deleted\n", f.Path)
	default: // "clean"
		fmt.Fprintf(out, "  %s: clean\n", f.Path)
	}
	for _, d := range f.Diagnostics {
		fmt.Fprintf(out, "  %s: [%s] %s\n", d.Severity, d.Rule, d.Message)
	}
}

func printWholeTreeMergeSummary(out io.Writer, report *repo.MergeReport) {
	if report == nil {
		return
	}
	for _, mv := range report.CrossFileMoves {
		status := "resolved"
		if mv.HasConflict {
			status = "conflict"
		}
		fmt.Fprintf(out, "  move: %s (%s -> %s, moved by %s, %s, %s)\n",
			mv.Name, mv.FromPath, mv.ToPath, mv.MovedBy, mv.MatchTier, status)
	}
	for _, dup := range report.SemanticDuplicates {
		msg := dup.AdvisoryMessage
		if msg == "" {
			msg = fmt.Sprintf("possible duplicate addition: %s::%s and %s::%s (TQ cosine %.2f)",
				dup.OursPath, dup.OursName, dup.TheirsPath, dup.TheirsName, dup.CosineSim)
		}
		code := dup.Code
		if code == "" {
			code = "semantic-duplicate-candidate"
		}
		fmt.Fprintf(out, "  advisory: [%s] %s\n", code, msg)
	}
}

type mergeExplanation struct {
	Resolutions []mergeResolutionExplanation `json:"resolutions,omitempty"`
	Advisories  []mergeAdvisoryExplanation   `json:"advisories,omitempty"`
	Conflicts   []mergeConflictExplanation   `json:"conflicts,omitempty"`
}

type mergeResolutionExplanation struct {
	repo.CrossFileMoveResolution
	Kind string `json:"kind"`
}

type mergeAdvisoryExplanation struct {
	repo.SemanticDuplicateAdvisory
	Reason   string `json:"reason"`
	Blocking bool   `json:"blocking"`
}

type mergeConflictExplanation struct {
	Path        string `json:"path"`
	Entity      string `json:"entity,omitempty"`
	IdentityKey string `json:"identity_key,omitempty"`
	Reason      string `json:"reason"`
}

func explainMerge(report *repo.MergeReport) mergeExplanation {
	var explanation mergeExplanation
	moveConflicts := make(map[string]bool)
	for _, move := range report.CrossFileMoves {
		if move.HasConflict {
			explanation.Conflicts = append(explanation.Conflicts, mergeConflictExplanation{
				Path: move.ToPath, Entity: move.Name, IdentityKey: move.IdentityKey,
				Reason: fmt.Sprintf("overlapping edits during the move from %s", move.FromPath),
			})
			moveConflicts[move.ToPath] = true
			continue
		}
		explanation.Resolutions = append(explanation.Resolutions, mergeResolutionExplanation{
			CrossFileMoveResolution: move,
			Kind:                    "cross-file-move-edit",
		})
	}
	for _, advisory := range report.SemanticDuplicates {
		explanation.Advisories = append(explanation.Advisories, mergeAdvisoryExplanation{
			SemanticDuplicateAdvisory: advisory,
			Reason: fmt.Sprintf("both branches added distinct declarations with TurboQuant cosine similarity at or above %.2f",
				repo.SemanticDuplicateMinCosine),
		})
	}
	for _, file := range report.Files {
		if file.Status != "conflict" {
			continue
		}
		for _, conflict := range file.EntityConflicts {
			explanation.Conflicts = append(explanation.Conflicts, mergeConflictExplanation{
				Path: file.Path, Entity: conflict.Name, IdentityKey: conflict.Key,
				Reason: humanConflictType(conflict.Type),
			})
		}
		if len(file.EntityConflicts) == 0 && !moveConflicts[file.Path] {
			explanation.Conflicts = append(explanation.Conflicts, mergeConflictExplanation{
				Path: file.Path, Reason: "file-level merge conflict",
			})
		}
	}
	return explanation
}

func printMergeDetails(out io.Writer, report *repo.MergeReport, explain bool) {
	if explain {
		printMergeExplanation(out, explainMerge(report))
		return
	}
	printWholeTreeMergeSummary(out, report)
}

func printMergeExplanation(out io.Writer, explanation mergeExplanation) {
	if len(explanation.Resolutions)+len(explanation.Advisories)+len(explanation.Conflicts) == 0 {
		fmt.Fprintln(out, "  No chunk lineage decisions to explain.")
		return
	}
	for _, move := range explanation.Resolutions {
		fmt.Fprintf(out, "  Resolved [%s] %s -> %s, %s (%s). Applied the concurrent edit at the destination using %s.\n",
			move.Kind, move.FromPath, move.ToPath, move.Name, move.IdentityKey, move.MatchTier)
	}
	for _, advisory := range explanation.Advisories {
		fmt.Fprintf(out, "  Non-blocking advisory [%s] %s::%s and %s::%s (similarity %.3f), %s.\n",
			advisory.Code, advisory.OursPath, advisory.OursName, advisory.TheirsPath, advisory.TheirsName,
			advisory.CosineSim, advisory.Reason)
	}
	for _, conflict := range explanation.Conflicts {
		location := conflict.Path
		if conflict.Entity != "" {
			location += "::" + conflict.Entity
		}
		fmt.Fprintf(out, "  Conflict in %s (%s)\n", location, conflict.Reason)
	}
}

// humanConflictType returns a human-readable label for a conflict type string.
// Conflict type values are defined as merge.ConflictTypeBothModified and
// merge.ConflictTypeDeleteVsModify in pkg/merge/match.go.
func humanConflictType(ct string) string {
	switch ct {
	case "both_modified":
		return "both modified"
	case "delete_vs_modify":
		return "delete vs modify"
	case "rename_conflict":
		return "rename conflict"
	default:
		return ct
	}
}

// mergeReportToJSON converts a MergeReport to JSON output.
func mergeReportToJSON(cmd *cobra.Command, report *repo.MergeReport, action, source, target string, explain bool) error {
	result := JSONMergeOutput{
		Action:             action,
		Source:             source,
		Target:             target,
		IsFastForward:      report.IsFastForward,
		HasConflicts:       report.HasConflicts,
		TotalConflicts:     report.TotalConflicts,
		MergeCommit:        string(report.MergeCommit),
		Files:              make([]JSONMergeFile, 0),
		CrossFileMoves:     report.CrossFileMoves,
		SemanticDuplicates: report.SemanticDuplicates,
	}

	for _, f := range report.Files {
		jf := JSONMergeFile{
			Path:          f.Path,
			Status:        f.Status,
			Confidence:    f.Confidence,
			EntityCount:   f.EntityCount,
			ConflictCount: f.ConflictCount,
		}
		for _, ec := range f.EntityConflicts {
			jf.EntityConflicts = append(jf.EntityConflicts, JSONEntityConflict{
				Name: ec.Name,
				Type: ec.Type,
			})
		}
		for _, d := range f.Diagnostics {
			jf.Diagnostics = append(jf.Diagnostics, JSONDiagnostic{
				Severity: d.Severity.String(),
				Entity:   d.Entity,
				Message:  d.Message,
				Rule:     d.Rule,
			})
		}
		result.Files = append(result.Files, jf)
	}

	if explain {
		return writeJSON(cmd.OutOrStdout(), struct {
			JSONMergeOutput
			Explanation mergeExplanation `json:"explanation"`
		}{result, explainMerge(report)})
	}
	return writeJSON(cmd.OutOrStdout(), result)
}

// runMergePreviewJSON handles --dry-run --json: runs MergePreview and writes JSON.
func runMergePreviewJSON(r *repo.Repo, cmd *cobra.Command, branchName, current string, explain bool) error {
	report, err := r.MergePreview(branchName)
	if err != nil {
		return err
	}
	if err := mergeReportToJSON(cmd, report, "preview", branchName, current, explain); err != nil {
		return err
	}
	if report.HasConflicts {
		return conflictError(
			fmt.Errorf("merge would produce %d conflict(s)", report.TotalConflicts),
			"inspect conflicts with `graft merge --dry-run --json` before merging",
		)
	}
	return nil
}
