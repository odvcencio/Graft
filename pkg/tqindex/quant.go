package tqindex

import (
	"fmt"
	"math"
	"sync"

	"github.com/odvcencio/graft/pkg/object"
	"m31labs.dev/turboquant"
)

// DefaultMatryoshkaSpec defines the 4-band 384d Matryoshka quantization profile:
// 64d@4b + 64d@4b + 128d@2b + 128d@2b (effective 2.67 bits/dim, ~148B wire keyframe).
var DefaultMatryoshkaSpec = turboquant.MatryoshkaSpec{
	BandDims: []int{64, 64, 128, 128},
	BandBits: []int{4, 4, 2, 2},
}

const (
	// DefaultFastScanBits is the bit width used for the AVX2/NEON FastScan corpus
	// (2-bit MSE + 1-bit QJL sign residual = 3 bits/dim).
	DefaultFastScanBits = 3
	// DefaultDeltaResidualBits is the MSE bit width used for Delta-TQ lineage residuals
	// (2 bits/dim = 96 bytes packed for 384d).
	DefaultDeltaResidualBits = 2
	// DefaultDeltaDriftThreshold caps when a child chunk is stored as a Delta-TQ
	// residual vs promoted to a fresh full keyframe.
	DefaultDeltaDriftThreshold float32 = 0.65
)

// Record represents one persisted chunk vector entry in a GTQV index.
// When IsDelta is true, DeltaCode stores the 2-bit MSE residual relative to
// ParentChunkHash alongside exact precomputed SemanticDrift and CosineSim.
type Record struct {
	ChunkHash       object.Hash
	ParentChunkHash object.Hash
	Tier            uint8
	IsDelta         bool
	SemanticDrift   float32 // L2 norm ||v_new - v_parent||
	CosineSim       float32 // dot(v_new, v_parent) for normalized vectors
	Path            string
	IdentityKey     string
	DeclKind        string
	Signature       string
	MatryoshkaCode  []byte  // encoded MatryoshkaIPQuantized keyframe
	DeltaCode       []byte  // packed 2-bit MSE residual when IsDelta=true
	DeltaNorm       float32 // L2 norm of residual when IsDelta=true
}

// Codec owns the deterministic TurboQuant quantizers shared across GTQV files.
// Safe for concurrent use after construction.
type Codec struct {
	Seed       int64
	Spec       turboquant.MatryoshkaSpec
	Matryoshka *turboquant.MatryoshkaIPQuantizer
	FastScan   *turboquant.IPQuantizer
	Residual   *turboquant.Quantizer
}

var (
	defaultCodecOnce sync.Once
	defaultCodec     *Codec
)

// DefaultCodec returns the process-wide deterministic TurboQuant codec.
func DefaultCodec() *Codec {
	defaultCodecOnce.Do(func() {
		defaultCodec = NewCodec(DefaultMatryoshkaSpec, DefaultSeed)
	})
	return defaultCodec
}

// NewCodec builds a deterministic Codec from a Matryoshka spec and seed.
func NewCodec(spec turboquant.MatryoshkaSpec, seed int64) *Codec {
	dim := 0
	for _, d := range spec.BandDims {
		dim += d
	}
	return &Codec{
		Seed:       seed,
		Spec:       spec,
		Matryoshka: turboquant.NewMatryoshkaIPWithSeed(spec, seed),
		FastScan:   turboquant.NewIPHadamardWithSeed(dim, DefaultFastScanBits, seed),
		Residual:   turboquant.NewWithSeed(dim, DefaultDeltaResidualBits, seed+1),
	}
}

// Dim returns the total vector dimension of this codec.
func (c *Codec) Dim() int {
	return c.Matryoshka.Dim()
}

// EncodeKeyframe quantizes vec into a full Matryoshka keyframe Record.
func (c *Codec) EncodeKeyframe(in ChunkInput, tier uint8, vec []float32) (*Record, error) {
	if len(vec) != c.Dim() {
		return nil, fmt.Errorf("tqindex: vector dim %d != codec dim %d", len(vec), c.Dim())
	}
	if err := ValidateFiniteVector(vec); err != nil {
		return nil, err
	}
	qx := c.Matryoshka.Quantize(vec)
	wire := c.Matryoshka.Encode(qx)
	return &Record{
		ChunkHash:       in.ChunkHash,
		ParentChunkHash: in.ParentChunkHash,
		Tier:            tier,
		IsDelta:         false,
		SemanticDrift:   0,
		CosineSim:       1.0,
		Path:            in.Path,
		IdentityKey:     in.IdentityKey,
		DeclKind:        in.DeclKind,
		Signature:       in.Signature,
		MatryoshkaCode:  wire,
	}, nil
}

// EncodeLineage encodes a chunk that evolved from parentVec. When L2 drift is
// within DefaultDeltaDriftThreshold, it stores a compact 2-bit Delta-TQ residual
// (~96 bytes) instead of a full keyframe; large rewrites promote to a keyframe
// while still recording exact SemanticDrift and CosineSim.
func (c *Codec) EncodeLineage(in ChunkInput, tier uint8, parentVec, newVec []float32) (*Record, error) {
	if len(parentVec) != c.Dim() || len(newVec) != c.Dim() {
		return nil, fmt.Errorf("tqindex: vector dim mismatch (parent=%d new=%d codec=%d)", len(parentVec), len(newVec), c.Dim())
	}
	if err := ValidateFiniteVector(parentVec); err != nil {
		return nil, fmt.Errorf("parent vector: %w", err)
	}
	if err := ValidateFiniteVector(newVec); err != nil {
		return nil, fmt.Errorf("new vector: %w", err)
	}
	drift, cos := ComputeDrift(parentVec, newVec)
	if in.ParentChunkHash == "" || drift > DefaultDeltaDriftThreshold {
		rec, err := c.EncodeKeyframe(in, tier, newVec)
		if err != nil {
			return nil, err
		}
		rec.SemanticDrift = drift
		rec.CosineSim = cos
		return rec, nil
	}

	residual := make([]float32, c.Dim())
	for i := range residual {
		residual[i] = newVec[i] - parentVec[i]
	}
	packed, norm := c.Residual.Quantize(residual)
	return &Record{
		ChunkHash:       in.ChunkHash,
		ParentChunkHash: in.ParentChunkHash,
		Tier:            tier,
		IsDelta:         true,
		SemanticDrift:   drift,
		CosineSim:       cos,
		Path:            in.Path,
		IdentityKey:     in.IdentityKey,
		DeclKind:        in.DeclKind,
		Signature:       in.Signature,
		DeltaCode:       packed,
		DeltaNorm:       norm,
	}, nil
}

// ReconstructFloat32 decodes a Record back into an approximate float32 vector.
// For delta records, parentVec must be the reconstructed parent vector.
func (c *Codec) ReconstructFloat32(rec *Record, parentVec []float32) ([]float32, error) {
	if rec == nil {
		return nil, fmt.Errorf("tqindex: nil record")
	}
	if !rec.IsDelta {
		qx, err := c.Matryoshka.Decode(rec.MatryoshkaCode)
		if err != nil {
			return nil, fmt.Errorf("tqindex: decode matryoshka keyframe %s: %w", rec.ChunkHash, err)
		}
		out := c.Matryoshka.Dequantize(qx)
		if err := ValidateFiniteVector(out); err != nil {
			return nil, fmt.Errorf("tqindex: non-finite keyframe reconstruction %s: %w", rec.ChunkHash, err)
		}
		return out, nil
	}
	if len(parentVec) != c.Dim() {
		return nil, fmt.Errorf("tqindex: missing parent vector for delta %s", rec.ChunkHash)
	}
	if math.IsNaN(float64(rec.DeltaNorm)) || math.IsInf(float64(rec.DeltaNorm), 0) || rec.DeltaNorm < 0 {
		return nil, fmt.Errorf("tqindex: invalid delta norm %v for %s", rec.DeltaNorm, rec.ChunkHash)
	}
	wantPacked := turboquant.PackedSize(c.Dim(), DefaultDeltaResidualBits)
	if len(rec.DeltaCode) != wantPacked {
		return nil, fmt.Errorf("tqindex: delta payload size %d != %d for %s", len(rec.DeltaCode), wantPacked, rec.ChunkHash)
	}
	delta := c.Residual.Dequantize(rec.DeltaCode)
	out := make([]float32, c.Dim())
	for i := range out {
		out[i] = parentVec[i] + delta[i]*rec.DeltaNorm
	}
	normalizeL2(out)
	if err := ValidateFiniteVector(out); err != nil {
		return nil, fmt.Errorf("tqindex: non-finite delta reconstruction %s: %w", rec.ChunkHash, err)
	}
	return out, nil
}

// DecodeMatryoshka returns the MatryoshkaIPQuantized representation of rec,
// reconstructing from parentVec if rec is stored as a delta residual.
func (c *Codec) DecodeMatryoshka(rec *Record, parentVec []float32) (turboquant.MatryoshkaIPQuantized, error) {
	if rec == nil {
		return turboquant.MatryoshkaIPQuantized{}, fmt.Errorf("tqindex: nil record")
	}
	if !rec.IsDelta && len(rec.MatryoshkaCode) > 0 {
		return c.Matryoshka.Decode(rec.MatryoshkaCode)
	}
	vec, err := c.ReconstructFloat32(rec, parentVec)
	if err != nil {
		return turboquant.MatryoshkaIPQuantized{}, err
	}
	return c.Matryoshka.Quantize(vec), nil
}

// ComputeDrift returns the Euclidean L2 drift ||b - a|| and cosine similarity
// between two float32 vectors.
func ComputeDrift(a, b []float32) (l2Drift float32, cosineSim float32) {
	if len(a) == 0 || len(a) != len(b) {
		return 0, 0
	}
	var diffSq, dot, normA, normB float64
	for i := range a {
		ai := float64(a[i])
		bi := float64(b[i])
		d := bi - ai
		diffSq += d * d
		dot += ai * bi
		normA += ai * ai
		normB += bi * bi
	}
	l2Drift = float32(math.Sqrt(diffSq))
	if normA > 1e-18 && normB > 1e-18 {
		cosineSim = float32(dot / (math.Sqrt(normA) * math.Sqrt(normB)))
	}
	return l2Drift, cosineSim
}
