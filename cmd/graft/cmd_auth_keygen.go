package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/odvcencio/graft/pkg/repo"
	"github.com/spf13/cobra"
)

func newAuthKeygenCmd() *cobra.Command {
	var pqcFlag bool
	var outPath string
	var force bool

	cmd := &cobra.Command{
		Use:   "keygen",
		Short: "Generate a signing keypair (defaults to FIPS 204 PQC Hybrid Ed25519+ML-DSA-65)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			target := outPath
			if target == "" {
				home, err := os.UserHomeDir()
				if err != nil {
					return fmt.Errorf("resolve home directory: %w", err)
				}
				if pqcFlag {
					target = filepath.Join(home, ".graft", "id_pqc")
				} else {
					target = filepath.Join(home, ".graft", "id_ed25519")
				}
			}
			if !force {
				if _, err := os.Stat(target); err == nil {
					return fmt.Errorf("key already exists at %s (pass --force to overwrite)", target)
				}
			}
			if pqcFlag {
				pub, err := repo.GeneratePQCSigningKey(target)
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "generated FIPS 204 PQC hybrid signing key (Ed25519 + ML-DSA-65)\n")
				fmt.Fprintf(cmd.OutOrStdout(), "  private:     %s\n", target)
				fmt.Fprintf(cmd.OutOrStdout(), "  public:      %s.pub\n", target)
				fmt.Fprintf(cmd.OutOrStdout(), "  fingerprint: %s\n", pub.Fingerprint())
				return nil
			}
			if err := repo.GenerateSigningKey(target); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "generated Ed25519 SSH signing key at %s (+ %s.pub)\n", target, target)
			return nil
		},
	}

	cmd.Flags().BoolVar(&pqcFlag, "pqc", true, "generate a post-quantum hybrid Ed25519 + ML-DSA-65 (FIPS 204) keypair")
	cmd.Flags().StringVarP(&outPath, "output", "o", "", "output private key path")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite existing key file")
	return cmd
}
