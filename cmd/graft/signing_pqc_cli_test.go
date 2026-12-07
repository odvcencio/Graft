package main

import (
	"path/filepath"
	"testing"

	"github.com/odvcencio/graft/pkg/pqc"
)

func TestResolveSigningKeyPath_HonorsEnvVar(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "id_pqc")
	priv, _, err := pqc.GenerateHybridKeypair()
	if err != nil {
		t.Fatal(err)
	}
	if err := pqc.WriteKeypairFiles(keyPath, priv); err != nil {
		t.Fatal(err)
	}

	t.Setenv("GRAFT_SIGNING_KEY", keyPath)
	resolved, err := resolveSigningKeyPath("")
	if err != nil {
		t.Fatalf("resolveSigningKeyPath: %v", err)
	}
	if resolved != keyPath {
		t.Fatalf("resolved=%q want=%q", resolved, keyPath)
	}

	// Verify -S flag shorthand is registered on commit and tag commands.
	if f := newCommitCmd().Flags().ShorthandLookup("S"); f == nil || f.Name != "sign" {
		t.Fatalf("expected -S shorthand for --sign on commit command")
	}
	if f := newTagCmd().Flags().ShorthandLookup("S"); f == nil || f.Name != "sign" {
		t.Fatalf("expected -S shorthand for --sign on tag command")
	}
}
