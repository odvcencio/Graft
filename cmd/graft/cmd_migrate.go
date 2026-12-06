package main

import (
	"fmt"

	"github.com/odvcencio/graft/pkg/repo"
	"github.com/spf13/cobra"
)

type JSONMigrateOutput struct {
	SchemaVersion      int    `json:"schemaVersion,omitempty"`
	OK                 bool   `json:"ok"`
	Path               string `json:"path"`
	DryRun             bool   `json:"dryRun"`
	Migrated           bool   `json:"migrated"`
	FromVersion        int    `json:"fromVersion"`
	ToVersion          int    `json:"toVersion"`
	ScannedCommits     int    `json:"scannedCommits"`
	ChunkBackedBlobs   int    `json:"chunkBackedBlobs"`
	DeduplicatedBlobs  int    `json:"deduplicatedBlobs"`
	ReclaimedBytes     int64  `json:"reclaimedBytes"`
	UpgradedIndexFiles int    `json:"upgradedIndexFiles"`
}

func newMigrateCmd() *cobra.Command {
	var (
		dryRun   bool
		jsonFlag bool
	)

	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Upgrade repository to format v2 (deduplicated chunk store and binary index)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := openRepoForCommand(cmd, ".")
			if err != nil {
				return err
			}
			report, err := r.Migrate(repo.MigrateOptions{DryRun: dryRun})
			if err != nil {
				return err
			}
			if jsonFlag {
				return writeJSON(cmd.OutOrStdout(), JSONMigrateOutput{
					OK:                 true,
					Path:               report.Path,
					DryRun:             report.DryRun,
					Migrated:           report.Migrated,
					FromVersion:        report.FromVersion,
					ToVersion:          report.ToVersion,
					ScannedCommits:     report.ScannedCommits,
					ChunkBackedBlobs:   report.ChunkBackedBlobs,
					DeduplicatedBlobs:  report.DeduplicatedBlobs,
					ReclaimedBytes:     report.ReclaimedBytes,
					UpgradedIndexFiles: report.UpgradedIndexFiles,
				})
			}

			out := cmd.OutOrStdout()
			prefix := "migrated"
			if report.DryRun {
				prefix = "dry-run migrate"
			}
			fmt.Fprintf(out, "%s repository format %d -> %d (%s)\n",
				prefix, report.FromVersion, report.ToVersion, report.Path)
			fmt.Fprintf(out, "  commits scanned:     %d\n", report.ScannedCommits)
			fmt.Fprintf(out, "  chunk-backed blobs:  %d\n", report.ChunkBackedBlobs)
			fmt.Fprintf(out, "  deduplicated blobs:  %d (%d bytes reclaimed)\n",
				report.DeduplicatedBlobs, report.ReclaimedBytes)
			fmt.Fprintf(out, "  upgraded index entries: %d\n", report.UpgradedIndexFiles)
			return nil
		},
	}

	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "preview migration actions without modifying the repository")
	cmd.Flags().BoolVar(&jsonFlag, "json", false, "output in JSON format")
	return cmd
}
