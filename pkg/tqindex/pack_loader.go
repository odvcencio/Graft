package tqindex

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/odvcencio/graft/pkg/object"
)

// SidecarStatus summarizes verification status and size metadata for one pack
// .gtqv vector sidecar file on disk.
type SidecarStatus struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Bytes   int64  `json:"bytes"`
	Records int    `json:"records"`
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
}

// PrimaryLen returns the number of mutable records owned by the primary
// vectors.gtqv index (excluding read-only pack sidecar records).
func (idx *Index) PrimaryLen() int {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return len(idx.records) - len(idx.sidecarOnly)
}

// SidecarLen returns the number of read-only records currently loaded from
// packfile .gtqv sidecars (not present in the mutable primary index).
func (idx *Index) SidecarLen() int {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return len(idx.sidecarOnly)
}

const maxPackSidecarBytes = 512 << 20

// discoverPackSidecars returns sorted paths of non-hidden regular *.gtqv files.
// Missing packDir returns (nil, nil).
func discoverPackSidecars(packDir string) ([]string, error) {
	if strings.TrimSpace(packDir) == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(packDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("tqindex: read pack dir %s: %w", packDir, err)
	}
	paths := make([]string, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".gtqv") {
			continue
		}
		path := filepath.Join(packDir, name)
		info, err := os.Lstat(path)
		if err != nil {
			return nil, fmt.Errorf("tqindex: stat sidecar %s: %w", path, err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if info.Size() > maxPackSidecarBytes {
			return nil, fmt.Errorf("tqindex: sidecar %s exceeds %d bytes (%d bytes)", path, maxPackSidecarBytes, info.Size())
		}
		paths = append(paths, path)
	}
	// os.ReadDir returned entries in filename order.
	return paths, nil
}

func codecsCompatible(a, b *Codec) bool {
	if a == nil || b == nil {
		return false
	}
	if a.Seed != b.Seed || a.Dim() != b.Dim() {
		return false
	}
	if len(a.Spec.BandDims) != len(b.Spec.BandDims) || len(a.Spec.BandBits) != len(b.Spec.BandBits) {
		return false
	}
	for i := range a.Spec.BandDims {
		if a.Spec.BandDims[i] != b.Spec.BandDims[i] {
			return false
		}
	}
	for i := range a.Spec.BandBits {
		if a.Spec.BandBits[i] != b.Spec.BandBits[i] {
			return false
		}
	}
	return true
}

// reconstructFromMap resolves a vector using one source's delta lineage.
func reconstructFromMap(codec *Codec, byHash map[object.Hash]*Record, h object.Hash, depth int) ([]float32, error) {
	if depth > 64 {
		return nil, fmt.Errorf("tqindex: delta depth > 64 for %s", h)
	}
	rec, ok := byHash[h]
	if !ok {
		return nil, fmt.Errorf("tqindex: record %s missing", h)
	}
	if !rec.IsDelta {
		return codec.ReconstructFloat32(rec, nil)
	}
	return reconstructDeltaFromMap(codec, byHash, rec, depth)
}

func reconstructDeltaFromMap(codec *Codec, byHash map[object.Hash]*Record, rec *Record, depth int) ([]float32, error) {
	parent := byHash[rec.ParentChunkHash]
	if parent == nil || parent.Tier != rec.Tier {
		return nil, fmt.Errorf("tqindex: delta %s has no parent %s at tier %d", rec.ChunkHash, rec.ParentChunkHash, rec.Tier)
	}
	parentVec, err := reconstructFromMap(codec, byHash, rec.ParentChunkHash, depth+1)
	if err != nil {
		return nil, err
	}
	return codec.ReconstructFloat32(rec, parentVec)
}

func promoteDeltaFromMap(codec *Codec, byHash map[object.Hash]*Record, rec *Record) (*Record, error) {
	vec, err := reconstructDeltaFromMap(codec, byHash, rec, 0)
	if err != nil {
		return nil, err
	}
	kf, err := codec.EncodeKeyframe(ChunkInput{
		ChunkHash:       rec.ChunkHash,
		ParentChunkHash: rec.ParentChunkHash,
		Path:            rec.Path,
		IdentityKey:     rec.IdentityKey,
		DeclKind:        rec.DeclKind,
		Signature:       rec.Signature,
	}, rec.Tier, vec)
	if err != nil {
		return nil, err
	}
	kf.SemanticDrift = rec.SemanticDrift
	kf.CosineSim = rec.CosineSim
	return kf, nil
}

// mergeSidecarRecords prefers primary records, then higher tiers, then the
// first-loaded record on a tie. A nil sidecarOnly map means all records are sidecars.
func mergeSidecarRecords(codec *Codec, merged map[object.Hash]*Record, recs []*Record, sidecarOnly map[object.Hash]bool) error {
	source := make(map[object.Hash]*Record, len(recs))
	updates := make(map[object.Hash]*Record, len(recs))
	hasUpgrade := false
	for _, r := range recs {
		h := r.ChunkHash
		source[h] = r
		if existing := merged[h]; existing != nil {
			if existing.Tier >= r.Tier || sidecarOnly != nil && !sidecarOnly[h] {
				continue
			}
			hasUpgrade = true
		}
		if existing := updates[h]; existing == nil || existing.Tier < r.Tier {
			updates[h] = r
		}
	}
	if len(updates) == 0 {
		return nil
	}

	if hasUpgrade {
		// Reconstruct already-loaded children before changing their parents.
		for h, r := range merged {
			if !r.IsDelta || updates[h] != nil {
				continue
			}
			parent := updates[r.ParentChunkHash]
			if parent == nil || parent.Tier == r.Tier {
				continue
			}
			kf, err := promoteDeltaFromMap(codec, merged, r)
			if err != nil {
				return err
			}
			updates[h] = kf
		}
	}
	// Reconstruct incoming children from their own sidecar if they lose their parent.
	for h, r := range updates {
		if !r.IsDelta {
			continue
		}
		parent := updates[r.ParentChunkHash]
		if parent == nil {
			parent = merged[r.ParentChunkHash]
		}
		if parent != nil && parent.Tier == r.Tier {
			continue
		}
		kf, err := promoteDeltaFromMap(codec, source, r)
		if err != nil {
			return err
		}
		updates[h] = kf
	}
	for h, r := range updates {
		merged[h] = r
		if sidecarOnly != nil {
			sidecarOnly[h] = true
		}
	}
	return nil
}

// VerifySidecars validates every *.gtqv pack sidecar in packDir in deterministic
// filename order using full GTQV checksum, quantizer bounds, float finiteness,
// and delta-chain checks. Missing packDir returns (nil, nil).
func VerifySidecars(packDir string) ([]SidecarStatus, error) {
	paths, err := discoverPackSidecars(packDir)
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, nil
	}
	statuses := make([]SidecarStatus, 0, len(paths))
	for _, p := range paths {
		st := SidecarStatus{
			Name: filepath.Base(p),
			Path: p,
			OK:   true,
		}
		if info, statErr := os.Stat(p); statErr == nil {
			st.Bytes = info.Size()
		} else {
			st.OK = false
			st.Error = statErr.Error()
			statuses = append(statuses, st)
			continue
		}
		count, vErr := VerifyFile(p)
		if vErr != nil {
			st.OK = false
			st.Error = vErr.Error()
		} else {
			st.Records = count
		}
		statuses = append(statuses, st)
	}
	return statuses, nil
}

// LoadPackSidecars loads and validates all *.gtqv pack sidecars in packDir in
// deterministic filename order. Every sidecar is verified with UnmarshalGTQV
// (checksum, bounds, finite floats, delta acyclicity) and must share a
// compatible TurboQuant codec (seed, dimension, and Matryoshka bands).
func LoadPackSidecars(packDir string) (*Codec, []*Record, []SidecarStatus, error) {
	paths, err := discoverPackSidecars(packDir)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(paths) == 0 {
		return nil, nil, nil, nil
	}

	var canonicalCodec *Codec
	merged := make(map[object.Hash]*Record)
	statuses := make([]SidecarStatus, 0, len(paths))

	for _, p := range paths {
		raw, rErr := os.ReadFile(p)
		if rErr != nil {
			return nil, nil, statuses, fmt.Errorf("tqindex: read sidecar %s: %w", p, rErr)
		}
		scCodec, recs, uErr := UnmarshalGTQV(raw)
		if uErr != nil {
			return nil, nil, statuses, fmt.Errorf("tqindex: parse sidecar %s: %w", p, uErr)
		}
		if canonicalCodec == nil {
			canonicalCodec = scCodec
		} else if !codecsCompatible(canonicalCodec, scCodec) {
			return nil, nil, statuses, fmt.Errorf(
				"tqindex: sidecar %s codec mismatch (seed=%d dim=%d != seed=%d dim=%d)",
				filepath.Base(p), scCodec.Seed, scCodec.Dim(), canonicalCodec.Seed, canonicalCodec.Dim(),
			)
		}

		if err := mergeSidecarRecords(canonicalCodec, merged, recs, nil); err != nil {
			return nil, nil, statuses, fmt.Errorf("tqindex: merge sidecar %s: %w", p, err)
		}

		statuses = append(statuses, SidecarStatus{
			Name:    filepath.Base(p),
			Path:    p,
			Bytes:   int64(len(raw)),
			Records: len(recs),
			OK:      true,
		})
	}

	out := make([]*Record, 0, len(merged))
	for _, r := range merged {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ChunkHash < out[j].ChunkHash
	})
	return canonicalCodec, out, statuses, nil
}

// OpenWithSidecars loads the mutable primary GTQV index at vectorsPath and
// merges all *.gtqv pack sidecars discovered in packDir (sorted deterministically)
// as read-only records.
//
// Precedence & persistence guarantees:
//   - Primary vectorsPath records always take precedence over sidecar records
//     on duplicate ChunkHash.
//   - Sidecar records are tracked as read-only (sidecarOnly) and idx.dirty
//     remains false after OpenWithSidecars.
//   - Subsequent Save() calls write only primary vectorsPath records and never
//     duplicate read-only sidecar vectors into vectors.gtqv, while keeping all
//     sidecar vectors searchable in memory.
//   - Every sidecar is validated through UnmarshalGTQV and verified for codec
//     compatibility (seed, dimension, and Matryoshka band layout).
func OpenWithSidecars(vectorsPath, packDir string) (*Index, error) {
	idx := NewIndex(vectorsPath, DefaultCodec())
	hasPrimaryFile := false

	if vectorsPath != "" {
		raw, err := os.ReadFile(vectorsPath)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("tqindex: read %s: %w", vectorsPath, err)
			}
		} else {
			codec, recs, err := UnmarshalGTQV(raw)
			if err != nil {
				return nil, fmt.Errorf("tqindex: parse %s: %w", vectorsPath, err)
			}
			idx.codec = codec
			hasPrimaryFile = true
			for _, r := range recs {
				idx.records[r.ChunkHash] = r
			}
		}
	}

	sidecarPaths, err := discoverPackSidecars(packDir)
	if err != nil {
		return nil, err
	}
	if len(sidecarPaths) == 0 {
		return idx, nil
	}

	idx.sidecarOnly = make(map[object.Hash]bool)

	for _, sp := range sidecarPaths {
		raw, rErr := os.ReadFile(sp)
		if rErr != nil {
			return nil, fmt.Errorf("tqindex: read sidecar %s: %w", sp, rErr)
		}
		scCodec, recs, uErr := UnmarshalGTQV(raw)
		if uErr != nil {
			return nil, fmt.Errorf("tqindex: parse sidecar %s: %w", sp, uErr)
		}

		if !hasPrimaryFile && len(idx.sidecarOnly) == 0 {
			idx.codec = scCodec
		} else if !codecsCompatible(idx.codec, scCodec) {
			return nil, fmt.Errorf(
				"tqindex: sidecar %s codec mismatch (seed=%d dim=%d != seed=%d dim=%d)",
				filepath.Base(sp), scCodec.Seed, scCodec.Dim(), idx.codec.Seed, idx.codec.Dim(),
			)
		}

		if err := mergeSidecarRecords(idx.codec, idx.records, recs, idx.sidecarOnly); err != nil {
			return nil, fmt.Errorf("tqindex: merge sidecar %s: %w", sp, err)
		}
	}

	idx.dirty = false
	idx.corpusBuilt = false
	return idx, nil
}
