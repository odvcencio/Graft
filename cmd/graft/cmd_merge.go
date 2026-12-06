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
					return runMergePreviewJSON(r, cmd, branchName, current)
				}
				return runMergePreview(r, out, branchName, current)
			}

			if !jsonFlag {
				fmt.Fprintf(out, "merging %s into %s...\n", branchName, current)
			}

			report, err := r.Merge(branchName)
			if err != nil {
				return err
			}

			if jsonFlag {
				if err := mergeReportToJSON(cmd, report, "merge", branchName, current); err != nil {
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
				return nil
			}

			for _, f := range report.Files {
				printFileReport(out, f)
			}
			printWholeTreeMergeSummary(out, report)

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
	cmd.Flags().BoolVar(&gitDriver, "git", false, "act as a git merge driver: graft merge --git <base> <ours> <theirs> [pathname]")
	return cmd
}

// runMergePreview handles the --dry-run flag: it calls MergePreview and
// prints the report without modifying the working tree, staging, or refs.
func runMergePreview(r *repo.Repo, out io.Writer, branchName, current string) error {
	fmt.Fprintf(out, "previewing merge of %s into %s...\n", branchName, current)

	report, err := r.MergePreview(branchName)
	if err != nil {
		return err
	}

	if report.IsFastForward {
		fmt.Fprintf(out, "merge would fast-forward %s\n", current)
		return nil
	}

	for _, f := range report.Files {
		printFileReport(out, f)
	}
	printWholeTreeMergeSummary(out, report)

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
func mergeReportToJSON(cmd *cobra.Command, report *repo.MergeReport, action, source, target string) error {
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

	return writeJSON(cmd.OutOrStdout(), result)
}

// runMergePreviewJSON handles --dry-run --json: runs MergePreview and writes JSON.
func runMergePreviewJSON(r *repo.Repo, cmd *cobra.Command, branchName, current string) error {
	report, err := r.MergePreview(branchName)
	if err != nil {
		return err
	}
	if err := mergeReportToJSON(cmd, report, "preview", branchName, current); err != nil {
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
