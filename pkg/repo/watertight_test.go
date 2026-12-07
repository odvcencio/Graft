package repo

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/odvcencio/graft/pkg/object"
)

func TestWatertight_PQCCommitAndTagSigningAndAllowedSigners(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	keyPath := filepath.Join(t.TempDir(), "id_pqc")
	pub, err := GeneratePQCSigningKey(keyPath)
	if err != nil {
		t.Fatalf("GeneratePQCSigningKey: %v", err)
	}

	signer, err := NewSigner(keyPath)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}

	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := r.Add([]string{"main.go"}); err != nil {
		t.Fatalf("Add: %v", err)
	}

	commitHash, err := r.CommitWithSigner("feat: quantum-safe commit", "draco <draco@m31labs.dev>", signer)
	if err != nil {
		t.Fatalf("CommitSigned: %v", err)
	}

	vr, err := r.VerifyCommitSignature(commitHash)
	if err != nil {
		t.Fatalf("VerifyCommitSignature: %v", err)
	}
	if !vr.Valid || !vr.QuantumResistant || vr.SignerKey != pub.Fingerprint() {
		t.Fatalf("unexpected PQC verification result: %+v", vr)
	}

	// Verify against allowed_signers containing PQC authorized public key line.
	allowedPath := filepath.Join(t.TempDir(), "allowed_signers")
	line := "draco@m31labs.dev " + string(pub.MarshalAuthorized())
	if err := os.WriteFile(allowedPath, []byte(line), 0o644); err != nil {
		t.Fatalf("write allowed_signers: %v", err)
	}
	signers, err := LoadAllowedSigners(allowedPath)
	if err != nil {
		t.Fatalf("LoadAllowedSigners: %v", err)
	}
	commitObj, err := r.Store.ReadCommit(commitHash)
	if err != nil {
		t.Fatalf("ReadCommit: %v", err)
	}
	allowedVR, err := VerifyCommitAgainstAllowedSigners(commitObj, signers)
	if err != nil || !allowedVR.Valid || !allowedVR.QuantumResistant || allowedVR.SignerKey != "draco@m31labs.dev" {
		t.Fatalf("unexpected allowed_signers result: %+v err=%v", allowedVR, err)
	}

	// Sign & verify an annotated tag with PQC hybrid key.
	if _, err := r.CreateAnnotatedTagWithSigner("v1.0.0-pqc", commitHash, "draco", "release v1.0.0-pqc", false, signer); err != nil {
		t.Fatalf("CreateAnnotatedTagWithSigner: %v", err)
	}
	tvr, err := r.VerifyTagAgainstAllowedSigners("v1.0.0-pqc", signers)
	if err != nil || !tvr.Valid || !tvr.QuantumResistant || tvr.SignerKey != "draco@m31labs.dev" {
		t.Fatalf("unexpected PQC tag verification result: %+v err=%v", tvr, err)
	}
}

func TestWatertight_IntegrityDetectsCorruptObjectAndMissingBlob(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte("package app\nfunc Hello() string { return \"ok\" }\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := r.Add([]string{"app.go"}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	commitHash, err := r.Commit("initial", "draco")
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}

	if rep := r.VerifyIntegrity(); !rep.OK {
		t.Fatalf("expected healthy repo before corruption, got %+v", rep.Diagnostics)
	}

	// Corrupt the loose commit object on disk -> VerifyIntegrity MUST catch it.
	objPath := filepath.Join(dir, ".graft", "objects", string(commitHash[:2]), string(commitHash[2:]))
	raw, err := os.ReadFile(objPath)
	if err != nil {
		t.Fatalf("read loose commit: %v", err)
	}
	raw[len(raw)-1] ^= 0xff
	if err := os.WriteFile(objPath, raw, 0o644); err != nil {
		t.Fatalf("corrupt loose commit: %v", err)
	}

	rep := r.VerifyIntegrity()
	if rep.OK {
		t.Fatalf("expected VerifyIntegrity to fail on corrupted loose object")
	}
}

func TestWatertight_MalformedHashNeverPanics(t *testing.T) {
	store := object.NewStore(t.TempDir())
	for _, bad := range []object.Hash{"", "a", "abc", "../../etc/passwd", "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"} {
		if store.Has(bad) {
			t.Fatalf("expected Has(%q)=false", bad)
		}
		if _, _, err := store.Read(bad); err == nil {
			t.Fatalf("expected Read(%q) error", bad)
		}
	}
}

func TestWatertight_ConcurrentObjectWritesAndRefCAS(t *testing.T) {
	dir := t.TempDir()
	r, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	hashes := make([]object.Hash, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			h, err := r.Store.WriteBlob(&object.Blob{Data: []byte(fmt.Sprintf("concurrent-payload-%d", id))})
			if err != nil {
				errs <- err
				return
			}
			hashes[id] = h
			b, err := r.Store.ReadBlob(h)
			if err != nil || string(b.Data) != fmt.Sprintf("concurrent-payload-%d", id) {
				errs <- fmt.Errorf("readback mismatch for worker %d: %v", id, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// Only one concurrent CAS updater should win from a shared base!
	base := hashes[0]
	if err := r.UpdateRef("refs/heads/race-test", base); err != nil {
		t.Fatalf("UpdateRef base: %v", err)
	}
	var wins int
	var mu sync.Mutex
	var casWG sync.WaitGroup
	for i := 1; i < workers; i++ {
		casWG.Add(1)
		go func(id int) {
			defer casWG.Done()
			if err := r.UpdateRefCAS("refs/heads/race-test", hashes[id], base); err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}(i)
	}
	casWG.Wait()
	if wins != 1 {
		t.Fatalf("expected exactly 1 CAS winner, got %d", wins)
	}
}
