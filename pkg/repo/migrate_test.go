package repo

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestFormatV2DeduplicatesParsedFileBlobs(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	goSrc := []byte("package demo\n\nimport \"fmt\"\n\nfunc Greet(name string) string {\n\treturn fmt.Sprintf(\"hi %s\", name)\n}\n")
	txtSrc := []byte("plain readme content without tree-sitter entities\n")

	if err := os.WriteFile(filepath.Join(dir, "greet.go"), goSrc, 0o644); err != nil {
		t.Fatalf("write greet.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), txtSrc, 0o644); err != nil {
		t.Fatalf("write notes.txt: %v", err)
	}

	if err := r.Add([]string{"greet.go", "notes.txt"}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	stg, err := r.ReadStaging()
	if err != nil {
		t.Fatalf("ReadStaging: %v", err)
	}

	goEntry := stg.Entries["greet.go"]
	if goEntry == nil || goEntry.BlobHash == "" || goEntry.EntityListHash == "" {
		t.Fatalf("expected greet.go to have BlobHash and EntityListHash, got %+v", goEntry)
	}

	// Raw loose TypeBlob file must NOT exist on disk for parsed Go source in v2.
	looseGoBlob := filepath.Join(r.GraftDir, "objects", string(goEntry.BlobHash[:2]), string(goEntry.BlobHash[2:]))
	if _, statErr := os.Stat(looseGoBlob); !os.IsNotExist(statErr) {
		t.Fatalf("expected no duplicate loose TypeBlob for greet.go at %s, got err=%v", looseGoBlob, statErr)
	}

	// Store.Has and Store.ReadBlob must still reconstruct and SHA-256 verify greet.go seamlessly.
	if !r.Store.Has(goEntry.BlobHash) {
		t.Fatalf("expected Store.Has(%s) == true for chunk-backed blob", goEntry.BlobHash)
	}
	reconstructed, err := r.Store.ReadBlob(goEntry.BlobHash)
	if err != nil {
		t.Fatalf("ReadBlob chunk-backed: %v", err)
	}
	if !bytes.Equal(reconstructed.Data, goSrc) {
		t.Fatalf("reconstructed bytes mismatch:\ngot:  %q\nwant: %q", reconstructed.Data, goSrc)
	}

	commitHash, err := r.Commit("initial v2 commit", "Tester <test@example.com>")
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if commitHash == "" {
		t.Fatal("empty commit hash")
	}

	if _, err := r.GC(); err != nil {
		t.Fatalf("GC on v2 repo: %v", err)
	}
	reconstructedAfterGC, err := r.Store.ReadBlob(goEntry.BlobHash)
	if err != nil {
		t.Fatalf("ReadBlob after GC: %v", err)
	}
	if !bytes.Equal(reconstructedAfterGC.Data, goSrc) {
		t.Fatalf("reconstructed bytes mismatch after GC")
	}

	integrity := r.VerifyIntegrity()
	if !integrity.OK {
		t.Fatalf("VerifyIntegrity failed: %+v", integrity.Diagnostics)
	}
}

func TestMigrateV1ToV2PreservesCommitHashAndReclaimsBlobs(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	// Downgrade config to simulate a v1 repository before staging & committing.
	cfg, err := r.ReadRepositoryConfig()
	if err != nil {
		t.Fatalf("ReadRepositoryConfig: %v", err)
	}
	cfg.RepositoryFormatVersion = LegacyRepositoryFormatV1
	cfg.Features["chunk_store"] = false
	cfg.Features["binary_index"] = false
	if err := r.WriteRepositoryConfig(cfg); err != nil {
		t.Fatalf("WriteRepositoryConfig v1: %v", err)
	}

	src := []byte("package v1pkg\n\nfunc Compute(a, b int) int {\n\treturn a + b\n}\n")
	if err := os.WriteFile(filepath.Join(dir, "compute.go"), src, 0o644); err != nil {
		t.Fatalf("write compute.go: %v", err)
	}
	if err := r.Add([]string{"compute.go"}); err != nil {
		t.Fatalf("Add v1: %v", err)
	}
	v1Commit, err := r.Commit("v1 commit", "Tester <test@example.com>")
	if err != nil {
		t.Fatalf("Commit v1: %v", err)
	}

	stgBefore, err := r.ReadStaging()
	if err != nil {
		t.Fatalf("ReadStaging: %v", err)
	}
	bh := stgBefore.Entries["compute.go"].BlobHash
	looseBlobPath := filepath.Join(r.GraftDir, "objects", string(bh[:2]), string(bh[2:]))
	if _, err := os.Stat(looseBlobPath); err != nil {
		t.Fatalf("expected v1 repo to have loose duplicate blob at %s: %v", looseBlobPath, err)
	}

	dryReport, err := r.Migrate(MigrateOptions{DryRun: true})
	if err != nil {
		t.Fatalf("Migrate dry-run: %v", err)
	}
	if !dryReport.Migrated || dryReport.DeduplicatedBlobs == 0 || dryReport.ReclaimedBytes <= 0 {
		t.Fatalf("expected dry-run to report deduplicated blobs, got %+v", dryReport)
	}
	if _, err := os.Stat(looseBlobPath); err != nil {
		t.Fatalf("dry-run must not delete loose blob: %v", err)
	}

	migReport, err := r.Migrate(MigrateOptions{})
	if err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if migReport.FromVersion != 1 || migReport.ToVersion != RepositoryFormatVersion {
		t.Fatalf("unexpected versions: %+v", migReport)
	}
	if migReport.DeduplicatedBlobs == 0 || migReport.ReclaimedBytes <= 0 {
		t.Fatalf("expected reclaimed bytes > 0, got %+v", migReport)
	}
	if _, err := os.Stat(looseBlobPath); !os.IsNotExist(err) {
		t.Fatalf("expected duplicate loose blob removed after Migrate, stat err=%v", err)
	}

	headAfter, err := r.ResolveRef("HEAD")
	if err != nil {
		t.Fatalf("ResolveRef HEAD: %v", err)
	}
	if headAfter != v1Commit {
		t.Fatalf("Migrate altered HEAD commit hash: got %s want %s", headAfter, v1Commit)
	}

	blobAfter, err := r.Store.ReadBlob(bh)
	if err != nil {
		t.Fatalf("ReadBlob after Migrate: %v", err)
	}
	if !bytes.Equal(blobAfter.Data, src) {
		t.Fatalf("ReadBlob content mismatch after Migrate")
	}
}
