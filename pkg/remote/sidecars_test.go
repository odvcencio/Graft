package remote

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/odvcencio/graft/pkg/tqindex"
)

func newTestPackSidecar(t *testing.T) PackSidecar {
	t.Helper()
	data, err := tqindex.MarshalGTQV(tqindex.DefaultCodec(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return PackSidecar{Name: "pack-good.gtqv", Data: data}
}

func TestSidecarExportImport(t *testing.T) {
	source, dest := t.TempDir(), filepath.Join(t.TempDir(), "pack")
	valid := newTestPackSidecar(t)
	if err := VerifyPackSidecar(valid); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		valid.Name: valid.Data, "pack.idx": nil, ".tmp-pack.gtqv": nil,
	} {
		if err := os.WriteFile(filepath.Join(source, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	payloads, err := ExportPackSidecars(source)
	if err != nil || len(payloads) != 1 || payloads[0].Name != valid.Name || !bytes.Equal(payloads[0].Data, valid.Data) {
		t.Fatalf("exported %d sidecars with error %v, want only %s", len(payloads), err, valid.Name)
	}
	for range 2 {
		if err := ImportPackSidecars(dest, payloads); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(filepath.Join(dest, valid.Name))
	if err != nil || !bytes.Equal(got, valid.Data) {
		t.Fatalf("imported payload mismatch, error %v", err)
	}
	entries, err := os.ReadDir(dest)
	if err != nil || len(entries) != 1 || entries[0].Name() != valid.Name {
		t.Fatalf("import directory entries = %v, error %v", entries, err)
	}
	if err := SyncPackSidecars(filepath.Join(source, "missing"), dest, ""); err != nil {
		t.Fatalf("sync without a source pack directory: %v", err)
	}
}

func TestSidecarSyncRejectsIncompatibleCodec(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	valid := newTestPackSidecar(t)
	if err := ImportPackSidecars(src, []PackSidecar{valid}); err != nil {
		t.Fatal(err)
	}
	other := tqindex.NewCodec(tqindex.DefaultMatryoshkaSpec, tqindex.DefaultSeed+1)
	data, err := tqindex.MarshalGTQV(other, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, primary := range []bool{true, false} {
		var vectorsPath string
		if primary {
			vectorsPath = filepath.Join(t.TempDir(), "vectors.gtqv")
			if err := os.WriteFile(vectorsPath, data, 0o600); err != nil {
				t.Fatal(err)
			}
		} else if err := ImportPackSidecars(dst, []PackSidecar{{Name: "pack-other.gtqv", Data: data}}); err != nil {
			t.Fatal(err)
		}
		err := SyncPackSidecars(src, dst, vectorsPath)
		if err == nil || !strings.Contains(err.Error(), "incompatible") {
			t.Fatalf("sync against incompatible codec (primary=%v) returned %v", primary, err)
		}
		if _, err := os.Stat(filepath.Join(dst, valid.Name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("incompatible sidecar was installed: %v", err)
		}
	}
}

func TestSidecarImportRejectsInvalidBatch(t *testing.T) {
	valid := newTestPackSidecar(t)
	badChecksum := bytes.Clone(valid.Data)
	badChecksum[len(badChecksum)-1] ^= 1
	badBounds := bytes.Clone(valid.Data)
	binary.BigEndian.PutUint32(badBounds[8:12], ^uint32(0)) // Implausible record count.
	checksumOffset := len(badBounds) - sha256.Size
	checksum := sha256.Sum256(badBounds[:checksumOffset])
	copy(badBounds[checksumOffset:], checksum[:])
	for _, tt := range []struct {
		name    string
		sidecar PackSidecar
		wantErr string
	}{
		{"checksum", PackSidecar{"corrupt.gtqv", badChecksum}, "checksum mismatch"},
		{"bounds", PackSidecar{"bounds.gtqv", badBounds}, "record count"},
		{"truncated", PackSidecar{"truncated.gtqv", valid.Data[:12]}, "payload too short"},
		{"parent", PackSidecar{"../escape.gtqv", valid.Data}, "invalid GTQV sidecar name"},
		{"absolute", PackSidecar{filepath.Join(t.TempDir(), "escape.gtqv"), valid.Data}, "invalid GTQV sidecar name"},
		{"windows", PackSidecar{`..\escape.gtqv`, valid.Data}, "invalid GTQV sidecar name"},
		{"drive", PackSidecar{`C:escape.gtqv`, valid.Data}, "invalid GTQV sidecar name"},
		{"hidden", PackSidecar{".staging.gtqv", valid.Data}, "invalid GTQV sidecar name"},
		{"wrong extension", PackSidecar{"pack.idx", valid.Data}, "invalid GTQV sidecar name"},
		{"duplicate", valid, "duplicate GTQV sidecar name"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parent := t.TempDir()
			dest := filepath.Join(parent, "pack")
			err := ImportPackSidecars(dest, []PackSidecar{valid, tt.sidecar})
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("ImportPackSidecars error = %v, want %q", err, tt.wantErr)
			}
			if entries, err := os.ReadDir(parent); err != nil || len(entries) != 0 {
				t.Fatalf("invalid batch changed the destination: entries %v, error %v", entries, err)
			}
		})
	}
}

func TestSidecarSyncDoesNotFollowSymlinks(t *testing.T) {
	valid := newTestPackSidecar(t)
	outDir, packDir := t.TempDir(), t.TempDir()
	outside := filepath.Join(outDir, "outside.gtqv")
	if err := os.WriteFile(outside, valid.Data, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(packDir, valid.Name)
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if payloads, err := ExportPackSidecars(packDir); err == nil || len(payloads) != 0 {
		t.Fatalf("export followed symlink: got %d payloads, error %v", len(payloads), err)
	}
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ImportPackSidecars(packDir, []PackSidecar{valid}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(link); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("import did not replace symlink with a regular file: %v, %v", info, err)
	}
	if got, err := os.ReadFile(outside); err != nil || string(got) != "outside" {
		t.Fatalf("import changed the symlink target: %q, %v", got, err)
	}
	linkedPack := filepath.Join(t.TempDir(), "pack")
	if err := os.Symlink(outDir, linkedPack); err != nil {
		t.Fatal(err)
	}
	if err := ImportPackSidecars(linkedPack, []PackSidecar{valid}); err == nil {
		t.Fatal("import accepted a symlinked pack directory")
	}
	if _, err := os.Stat(filepath.Join(outDir, valid.Name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("import crossed the pack directory symlink: %v", err)
	}
}
