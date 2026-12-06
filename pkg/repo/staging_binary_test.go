package repo

import (
	"strings"
	"testing"

	"github.com/odvcencio/graft/pkg/object"
)

func TestStagingBinaryRoundTripAndTamperDetection(t *testing.T) {
	h1 := object.Hash(strings.Repeat("a1", 32))
	h2 := object.Hash(strings.Repeat("b2", 32))
	h3 := object.Hash(strings.Repeat("c3", 32))

	orig := &Staging{
		Entries: map[string]*StagingEntry{
			"pkg/main.go": {
				Path:           "pkg/main.go",
				BlobHash:       h1,
				EntityListHash: h2,
				Mode:           object.TreeModeFile,
				ModTime:        1700000123,
				Size:           4096,
				HasChangeTime:  true,
				ChangeTimeNano: 1700000123000000999,
				HasFileID:      true,
				Device:         2049,
				Inode:          998877,
				ExtractionDiagnostics: []object.EntityExtractionDiagnostic{
					{Severity: "warning", Code: "entity_extraction_parse_errors", Message: "syntax error"},
				},
			},
			"scripts/run.sh": {
				Path:           "scripts/run.sh",
				BlobHash:       h3,
				Mode:           object.TreeModeExecutable,
				Conflict:       true,
				BaseBlobHash:   h1,
				OursBlobHash:   h2,
				TheirsBlobHash: h3,
				ModTime:        1700000456,
				Size:           512,
			},
		},
	}

	raw, err := MarshalStagingBinary(orig)
	if err != nil {
		t.Fatalf("MarshalStagingBinary: %v", err)
	}
	if !isStagingBinary(raw) {
		t.Fatalf("expected GIDX magic header")
	}

	parsed, err := UnmarshalStagingBinary(raw)
	if err != nil {
		t.Fatalf("UnmarshalStagingBinary: %v", err)
	}
	if len(parsed.Entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(parsed.Entries))
	}

	gotMain := parsed.Entries["pkg/main.go"]
	if gotMain.BlobHash != h1 || gotMain.EntityListHash != h2 || gotMain.Inode != 998877 || len(gotMain.ExtractionDiagnostics) != 1 {
		t.Fatalf("pkg/main.go mismatch: %+v", gotMain)
	}
	gotScript := parsed.Entries["scripts/run.sh"]
	if !gotScript.Conflict || gotScript.OursBlobHash != h2 || gotScript.Mode != object.TreeModeExecutable {
		t.Fatalf("scripts/run.sh mismatch: %+v", gotScript)
	}

	// Flipping one byte must fail SHA-256 checksum validation.
	tampered := append([]byte(nil), raw...)
	tampered[len(tampered)/2] ^= 0xff
	if _, err := UnmarshalStagingBinary(tampered); err == nil {
		t.Fatalf("expected checksum mismatch error on tampered GIDX")
	}
}
