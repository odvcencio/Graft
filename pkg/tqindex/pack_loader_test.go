package tqindex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/odvcencio/graft/pkg/object"
	"m31labs.dev/turboquant"
)

func testHash(label string) object.Hash {
	sum := sha256.Sum256([]byte(label))
	return object.Hash(hex.EncodeToString(sum[:]))
}

func writeTestGTQV(t *testing.T, path string, codec *Codec, recs []*Record) {
	t.Helper()
	raw, err := MarshalGTQV(codec, recs)
	if err != nil {
		t.Fatalf("MarshalGTQV(%s): %v", path, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

func TestOpenWithSidecarsMergesAndPreservesPrimaryPrecedenceAndSaveIsolation(t *testing.T) {
	dir := t.TempDir()
	vecPath := filepath.Join(dir, "objects", "vectors.gtqv")
	packDir := filepath.Join(dir, "objects", "pack")

	ctx := context.Background()
	emb := NewStructuralEmbedder()
	codec := DefaultCodec()

	hPrimary := testHash("primary-jwt")
	hOverlap := testHash("overlap-billing")
	hSidecar1 := testHash("sidecar1-postgres")
	hSidecar2 := testHash("sidecar2-redis")
	hSidecar2Child := testHash("sidecar2-redis-child")

	inPrimary := ChunkInput{
		ChunkHash:   hPrimary,
		Path:        "auth/jwt.go",
		IdentityKey: "decl:function:VerifyJWT",
		DeclKind:    "function",
		Signature:   "func VerifyJWT(tok string) error",
		Body:        "func VerifyJWT(tok string) error { return checkJWTSignature(tok) }",
	}
	inOverlapPrimary := ChunkInput{
		ChunkHash:   hOverlap,
		Path:        "billing/primary_path.go",
		IdentityKey: "decl:function:ChargeCard",
		DeclKind:    "function",
		Signature:   "func ChargeCard(amount int) error",
		Body:        "func ChargeCard(amount int) error { return stripePrimaryCharge(amount) }",
	}
	inOverlapSidecar := ChunkInput{
		ChunkHash:   hOverlap,
		Path:        "billing/stale_sidecar_path.go",
		IdentityKey: "decl:function:ChargeCard",
		DeclKind:    "function",
		Signature:   "func ChargeCard(amount int) error",
		Body:        "func ChargeCard(amount int) error { return staleSidecarCharge(amount) }",
	}
	inSidecar1 := ChunkInput{
		ChunkHash:   hSidecar1,
		Path:        "db/postgres.go",
		IdentityKey: "decl:function:OpenPostgresPool",
		DeclKind:    "function",
		Signature:   "func OpenPostgresPool(dsn string) error",
		Body:        "func OpenPostgresPool(dsn string) error { return connectPostgresDatabase(dsn) }",
	}
	inSidecar2 := ChunkInput{
		ChunkHash:   hSidecar2,
		Path:        "cache/redis.go",
		IdentityKey: "decl:function:ConnectRedisCache",
		DeclKind:    "function",
		Signature:   "func ConnectRedisCache(addr string) error",
		Body:        "func ConnectRedisCache(addr string) error { return dialRedisCluster(addr) }",
	}
	inSidecar2Child := ChunkInput{
		ChunkHash:       hSidecar2Child,
		ParentChunkHash: hSidecar2,
		Path:            "cache/redis.go",
		IdentityKey:     "decl:function:ConnectRedisCache",
		DeclKind:        "function",
		Signature:       "func ConnectRedisCache(addr string) error",
		Body:            "func ConnectRedisCache(addr string) error { return dialRedisClusterWithTLS(addr) }",
	}

	// Build primary vectors.gtqv with hPrimary and hOverlap.
	primaryIdx := NewIndex(vecPath, codec)
	if _, _, err := primaryIdx.UpsertChunk(ctx, inPrimary, emb); err != nil {
		t.Fatalf("upsert primary: %v", err)
	}
	if _, _, err := primaryIdx.UpsertChunk(ctx, inOverlapPrimary, emb); err != nil {
		t.Fatalf("upsert overlap primary: %v", err)
	}
	if err := primaryIdx.Save(); err != nil {
		t.Fatalf("save primary: %v", err)
	}

	// Build pack-001.gtqv with hSidecar1 and hOverlap (stale sidecar version).
	sc1Idx := NewIndex("", codec)
	rSC1, _, _ := sc1Idx.UpsertChunk(ctx, inSidecar1, emb)
	rOverlapSC, _, _ := sc1Idx.UpsertChunk(ctx, inOverlapSidecar, emb)
	writeTestGTQV(t, filepath.Join(packDir, "pack-001.gtqv"), codec, []*Record{rSC1, rOverlapSC})

	// Build pack-002.gtqv with hSidecar2 and Delta-TQ child hSidecar2Child.
	sc2Idx := NewIndex("", codec)
	rSC2, _, _ := sc2Idx.UpsertChunk(ctx, inSidecar2, emb)
	rSC2Child, _, _ := sc2Idx.UpsertChunk(ctx, inSidecar2Child, emb)
	writeTestGTQV(t, filepath.Join(packDir, "pack-002.gtqv"), codec, []*Record{rSC2, rSC2Child})

	// Hidden temp files in packDir must be ignored.
	if err := os.WriteFile(filepath.Join(packDir, ".tmp-pack-ignore.gtqv"), []byte("garbage"), 0o644); err != nil {
		t.Fatalf("write hidden file: %v", err)
	}

	// OpenWithSidecars should merge all 5 unique chunks with primary precedence and dirty=false.
	merged, err := OpenWithSidecars(vecPath, packDir)
	if err != nil {
		t.Fatalf("OpenWithSidecars: %v", err)
	}
	if merged.Len() != 5 {
		t.Fatalf("Len() = %d, want 5", merged.Len())
	}
	if merged.PrimaryLen() != 2 || merged.SidecarLen() != 3 {
		t.Fatalf("PrimaryLen=%d SidecarLen=%d, want 2 and 3", merged.PrimaryLen(), merged.SidecarLen())
	}
	if got, ok := merged.Get(hOverlap); !ok || got.Path != "billing/primary_path.go" {
		t.Fatalf("overlap record = %+v, want primary path billing/primary_path.go", got)
	}

	// Search must find chunks from both primary and pack sidecars (Matryoshka & FastScan).
	for _, fast := range []bool{false, true} {
		hits, err := merged.Search(ctx, "connect postgres database pool", emb, SearchOptions{
			TopK:        3,
			UseFastScan: fast,
		})
		if err != nil {
			t.Fatalf("Search(fast=%v): %v", fast, err)
		}
		if len(hits) == 0 || hits[0].ChunkHash != hSidecar1 {
			t.Fatalf("Search(fast=%v) top hit = %+v, want hSidecar1 (%s)", fast, hits, hSidecar1)
		}
	}

	// Upsert a new chunk whose parent is a sidecar-only chunk and Save():
	// vectors.gtqv must contain ONLY primary records (3 total), must NOT copy
	// sidecar chunks into vectors.gtqv, must pass standalone VerifyFile, AND
	// in-memory merged index must STILL retain all sidecar records!
	hNew := testHash("new-derived-from-sidecar1")
	inNew := ChunkInput{
		ChunkHash:       hNew,
		ParentChunkHash: hSidecar1,
		Path:            "db/postgres.go",
		IdentityKey:     "decl:function:OpenPostgresPool",
		DeclKind:        "function",
		Signature:       "func OpenPostgresPool(dsn string) error",
		Body:            "func OpenPostgresPool(dsn string) error { return connectPostgresDatabaseWithPool(dsn) }",
	}
	if _, inserted, err := merged.UpsertChunk(ctx, inNew, emb); err != nil || !inserted {
		t.Fatalf("UpsertChunk(new): inserted=%v err=%v", inserted, err)
	}
	if err := merged.Save(); err != nil {
		t.Fatalf("merged.Save(): %v", err)
	}

	// Primary vectors.gtqv on disk must be standalone valid and contain ONLY 3 records.
	nOnDisk, err := VerifyFile(vecPath)
	if err != nil {
		t.Fatalf("VerifyFile(vectors.gtqv) after Save: %v", err)
	}
	if nOnDisk != 3 {
		t.Fatalf("vectors.gtqv on-disk record count = %d, want 3 (must not bloat with sidecar records)", nOnDisk)
	}

	// In-memory index after Save must still contain all 6 records (3 primary + 3 sidecar).
	if merged.Len() != 6 || merged.PrimaryLen() != 3 || merged.SidecarLen() != 3 {
		t.Fatalf("post-Save counts Len=%d Primary=%d Sidecar=%d, want 6/3/3",
			merged.Len(), merged.PrimaryLen(), merged.SidecarLen())
	}
	if _, ok := merged.Get(hSidecar2Child); !ok {
		t.Fatalf("post-Save index lost sidecar delta chunk %s", hSidecar2Child)
	}
}

func TestOpenWithSidecarsValidationAndVerifySidecars(t *testing.T) {
	dir := t.TempDir()
	vecPath := filepath.Join(dir, "objects", "vectors.gtqv")
	packDir := filepath.Join(dir, "objects", "pack")

	ctx := context.Background()
	emb := NewStructuralEmbedder()
	codec := DefaultCodec()

	idx := NewIndex("", codec)
	rec, _, err := idx.UpsertChunk(ctx, ChunkInput{
		ChunkHash:   testHash("valid-chunk"),
		Path:        "a.go",
		IdentityKey: "decl:function:Alpha",
		DeclKind:    "function",
		Body:        "func Alpha() int { return 1 }",
	}, emb)
	if err != nil {
		t.Fatalf("UpsertChunk: %v", err)
	}
	writeTestGTQV(t, filepath.Join(packDir, "pack-good.gtqv"), codec, []*Record{rec})

	// Corrupt sidecar (bad checksum / garbage).
	corruptPath := filepath.Join(packDir, "pack-corrupt.gtqv")
	if err := os.WriteFile(corruptPath, []byte("GTQVcorrupt-payload-not-valid"), 0o644); err != nil {
		t.Fatalf("write corrupt sidecar: %v", err)
	}

	// OpenWithSidecars must fail closed on corrupt sidecars.
	if _, err := OpenWithSidecars(vecPath, packDir); err == nil {
		t.Fatal("expected OpenWithSidecars to fail on corrupt sidecar")
	}

	// VerifySidecars must report both good and corrupt sidecars deterministically.
	statuses, err := VerifySidecars(packDir)
	if err != nil {
		t.Fatalf("VerifySidecars: %v", err)
	}
	if len(statuses) != 2 {
		t.Fatalf("VerifySidecars len = %d, want 2: %+v", len(statuses), statuses)
	}
	if statuses[0].Name != "pack-corrupt.gtqv" || statuses[0].OK || statuses[0].Error == "" {
		t.Fatalf("statuses[0] = %+v, want corrupt pack-corrupt.gtqv", statuses[0])
	}
	if statuses[1].Name != "pack-good.gtqv" || !statuses[1].OK || statuses[1].Records != 1 {
		t.Fatalf("statuses[1] = %+v, want valid pack-good.gtqv with 1 record", statuses[1])
	}

	// Remove corrupt sidecar, add a codec-mismatched (different seed) sidecar.
	_ = os.Remove(corruptPath)
	altCodec := NewCodec(DefaultMatryoshkaSpec, DefaultSeed+999)
	altIdx := NewIndex("", altCodec)
	altRec, _, err := altIdx.UpsertChunk(ctx, ChunkInput{
		ChunkHash:   testHash("alt-seed-chunk"),
		Path:        "b.go",
		IdentityKey: "decl:function:Beta",
		DeclKind:    "function",
		Body:        "func Beta() int { return 2 }",
	}, emb)
	if err != nil {
		t.Fatalf("alt UpsertChunk: %v", err)
	}
	writeTestGTQV(t, filepath.Join(packDir, "pack-seed-mismatch.gtqv"), altCodec, []*Record{altRec})

	if _, err := OpenWithSidecars(vecPath, packDir); err == nil {
		t.Fatal("expected OpenWithSidecars to reject sidecar with mismatched codec seed")
	}

	// Replace with NaN-crafted sidecar (must be rejected by UnmarshalGTQV bounds/NaN checks).
	_ = os.Remove(filepath.Join(packDir, "pack-seed-mismatch.gtqv"))
	nanRec := cloneRecord(rec)
	nanRec.ChunkHash = testHash("nan-chunk")
	nanRec.SemanticDrift = float32(math.NaN())
	writeTestGTQV(t, filepath.Join(packDir, "pack-nan.gtqv"), codec, []*Record{nanRec})
	if _, err := OpenWithSidecars(vecPath, packDir); err == nil {
		t.Fatal("expected OpenWithSidecars to reject NaN float record in sidecar")
	}

	// Remove NaN sidecar and check LoadPackSidecars clean path + dimension mismatch check.
	_ = os.Remove(filepath.Join(packDir, "pack-nan.gtqv"))
	loadedCodec, loadedRecs, loadedStatuses, err := LoadPackSidecars(packDir)
	if err != nil {
		t.Fatalf("LoadPackSidecars: %v", err)
	}
	if loadedCodec == nil || len(loadedRecs) != 1 || len(loadedStatuses) != 1 {
		t.Fatalf("LoadPackSidecars unexpected result: codec=%v recs=%d statuses=%d", loadedCodec, len(loadedRecs), len(loadedStatuses))
	}

	// Dimension mismatch check against primary vectors.gtqv.
	otherSpec := turboquant.MatryoshkaSpec{
		BandDims: []int{32, 32},
		BandBits: []int{4, 2},
	}
	dimCodec := NewCodec(otherSpec, DefaultSeed)
	dimVec := make([]float32, 64)
	dimVec[0] = 1.0
	dimRec, err := dimCodec.EncodeKeyframe(ChunkInput{
		ChunkHash:   testHash("dim64-chunk"),
		Path:        "c.go",
		IdentityKey: "decl:function:Gamma",
		DeclKind:    "function",
	}, TierStructural, dimVec)
	if err != nil {
		t.Fatalf("EncodeKeyframe(64d): %v", err)
	}
	writeTestGTQV(t, vecPath, dimCodec, []*Record{dimRec})
	if _, err := OpenWithSidecars(vecPath, packDir); err == nil {
		t.Fatal("expected OpenWithSidecars to reject sidecar with mismatched dimension")
	}
}

func testPackDeltaRecords(t *testing.T, codec *Codec) (parent, child, upgrade *Record) {
	t.Helper()
	parentInput := ChunkInput{ChunkHash: testHash("pack-delta-parent")}
	parentVec := make([]float32, codec.Dim())
	parentVec[0] = 1
	parent, err := codec.EncodeKeyframe(parentInput, TierStructural, parentVec)
	if err != nil {
		t.Fatal(err)
	}

	childInput := ChunkInput{
		ChunkHash:       testHash("pack-delta-child"),
		ParentChunkHash: parent.ChunkHash,
		Path:            "pkg/auth.go",
		IdentityKey:     "decl:function::CheckToken:0",
		DeclKind:        "function",
		Signature:       "func CheckToken() bool",
	}
	childVec := append([]float32(nil), parentVec...)
	childVec[1] = 0.01
	child, err = codec.EncodeLineage(childInput, TierStructural, parentVec, childVec)
	if err != nil || !child.IsDelta {
		t.Fatalf("EncodeLineage: expected delta, got %v (error: %v)", child, err)
	}

	upgradeVec := make([]float32, codec.Dim())
	upgradeVec[1] = 1
	upgrade, err = codec.EncodeKeyframe(parentInput, TierNeural, upgradeVec)
	if err != nil {
		t.Fatal(err)
	}
	return parent, child, upgrade
}

func checkPackDeltaPromotion(t *testing.T, codec *Codec, parent, delta, got *Record) {
	t.Helper()
	if got == nil || got.IsDelta || got.Tier != delta.Tier || got.ParentChunkHash != delta.ParentChunkHash ||
		got.Path != delta.Path || got.IdentityKey != delta.IdentityKey || got.DeclKind != delta.DeclKind ||
		got.Signature != delta.Signature || got.SemanticDrift != delta.SemanticDrift || got.CosineSim != delta.CosineSim {
		t.Fatalf("promoted record must retain delta metadata as a keyframe: %+v", got)
	}
	parentVec, err := codec.ReconstructFloat32(parent, nil)
	if err != nil {
		t.Fatal(err)
	}
	vec, err := codec.ReconstructFloat32(delta, parentVec)
	if err != nil {
		t.Fatal(err)
	}
	want, err := codec.EncodeKeyframe(ChunkInput{}, delta.Tier, vec)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.MatryoshkaCode, want.MatryoshkaCode) {
		t.Fatal("promoted keyframe does not match the vector reconstructed with the original parent")
	}
}

func TestGTQVRejectsCrossTierDelta(t *testing.T) {
	codec := DefaultCodec()
	_, child, upgrade := testPackDeltaRecords(t, codec)
	raw, err := MarshalGTQV(codec, []*Record{upgrade, child})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := UnmarshalGTQV(raw); err == nil || !strings.Contains(err.Error(), "tier") {
		t.Fatalf("UnmarshalGTQV error = %v, want delta parent tier mismatch", err)
	}
}

func TestPackSidecarsPromoteDeltaBeforeParentTierUpgrade(t *testing.T) {
	codec := DefaultCodec()
	parent, child, upgrade := testPackDeltaRecords(t, codec)
	for _, upgradeFirst := range []bool{false, true} {
		name := "upgrade-last"
		if upgradeFirst {
			name = "upgrade-first"
		}
		t.Run(name, func(t *testing.T) {
			packDir := t.TempDir()
			base, higher := "pack-a.gtqv", "pack-b.gtqv"
			if upgradeFirst {
				base, higher = higher, base
			}
			writeTestGTQV(t, filepath.Join(packDir, base), codec, []*Record{parent, child})
			writeTestGTQV(t, filepath.Join(packDir, higher), codec, []*Record{upgrade})

			idx, err := OpenWithSidecars("", packDir)
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := idx.Get(parent.ChunkHash); !ok || got.Tier != TierNeural {
				t.Fatalf("OpenWithSidecars parent = %+v, want TierNeural", got)
			}
			gotChild, _ := idx.Get(child.ChunkHash)
			checkPackDeltaPromotion(t, codec, parent, child, gotChild)

			_, records, _, err := LoadPackSidecars(packDir)
			if err != nil {
				t.Fatal(err)
			}
			loaded := make(map[object.Hash]*Record, len(records))
			for _, rec := range records {
				loaded[rec.ChunkHash] = rec
			}
			if got := loaded[parent.ChunkHash]; got == nil || got.Tier != TierNeural {
				t.Fatalf("LoadPackSidecars parent = %+v, want TierNeural", got)
			}
			checkPackDeltaPromotion(t, codec, parent, child, loaded[child.ChunkHash])
		})
	}
}

func TestGTQVSavePromotesDeltaAfterConcurrentParentTierUpgrade(t *testing.T) {
	codec := DefaultCodec()
	parent, child, upgrade := testPackDeltaRecords(t, codec)
	for _, childOnDisk := range []bool{false, true} {
		name := "child-from-memory"
		if childOnDisk {
			name = "child-from-disk"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "vectors.gtqv")
			writeTestGTQV(t, path, codec, []*Record{parent})
			idx, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			if childOnDisk {
				writeTestGTQV(t, path, codec, []*Record{parent, child})
				idx.UpsertRecord(upgrade)
			} else {
				idx.UpsertRecord(child)
				writeTestGTQV(t, path, codec, []*Record{upgrade})
			}
			if err := idx.Save(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := reopened.Get(parent.ChunkHash); !ok || got.Tier != TierNeural {
				t.Fatalf("persisted parent = %+v, want TierNeural", got)
			}
			gotChild, _ := reopened.Get(child.ChunkHash)
			checkPackDeltaPromotion(t, codec, parent, child, gotChild)
		})
	}
}

func TestPackSidecarsSkipSymlinks(t *testing.T) {
	dir := t.TempDir()
	packDir := filepath.Join(dir, "pack")
	codec := DefaultCodec()
	parent, _, upgrade := testPackDeltaRecords(t, codec)
	writeTestGTQV(t, filepath.Join(packDir, "pack-regular.gtqv"), codec, []*Record{parent})
	target := filepath.Join(dir, "outside.gtqv")
	writeTestGTQV(t, target, codec, []*Record{upgrade})
	if err := os.Symlink(target, filepath.Join(packDir, "pack-linked.gtqv")); err != nil {
		t.Fatal(err)
	}
	idx, err := OpenWithSidecars("", packDir)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := idx.Get(parent.ChunkHash); !ok || got.Tier != TierStructural {
		t.Fatalf("loaded parent = %+v, want TierStructural from regular file", got)
	}
	statuses, err := VerifySidecars(packDir)
	if err != nil || len(statuses) != 1 || statuses[0].Name != "pack-regular.gtqv" || !statuses[0].OK {
		t.Fatalf("VerifySidecars = %+v, %v, want one verified regular file", statuses, err)
	}
}
