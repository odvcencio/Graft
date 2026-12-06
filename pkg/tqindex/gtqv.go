package tqindex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/odvcencio/graft/pkg/object"
	"m31labs.dev/turboquant"
)

const (
	gtqvVersion    uint16 = 1
	gtqvHeaderSize        = 4 + 2 + 2 + 4 + 8 // magic(4) + version(2) + flags(2) + count(4) + seed(8)

	gtqvFlagDelta uint8 = 1 << 0

	gtqvMaxSpecHeaderBytes = 64 << 10
	gtqvMaxDim             = 4096
	gtqvMaxBands           = 16

	gtqvLockRetryInterval = 5 * time.Millisecond
	gtqvLockTimeout       = 5 * time.Second
	gtqvLockStaleAge      = 30 * time.Second
)

var gtqvMagic = [4]byte{'G', 'T', 'Q', 'V'}

// SearchOptions configures semantic search over a GTQV Index.
type SearchOptions struct {
	TopK        int
	Shortlist   int
	MinScore    float32
	UseFastScan bool
	PathPrefix  string
	DeclKind    string
	FilterTier  *uint8
	Allowed     map[object.Hash]struct{}
}

// SearchHit holds one ranked chunk result from semantic search.
type SearchHit struct {
	ChunkHash     object.Hash `json:"chunk_hash"`
	Path          string      `json:"path"`
	IdentityKey   string      `json:"identity_key"`
	DeclKind      string      `json:"decl_kind,omitempty"`
	Signature     string      `json:"signature,omitempty"`
	Score         float32     `json:"score"`
	Tier          uint8       `json:"tier"`
	SemanticDrift float32     `json:"semantic_drift,omitempty"`
}

// Index manages persisted TurboQuant chunk vectors in GTQV format alongside
// lazy-built Matryoshka and AVX2/NEON FastScan in-memory corpora.
type Index struct {
	mu          sync.RWMutex
	path        string
	codec       *Codec
	records     map[object.Hash]*Record
	pending     map[object.Hash]*Record
	sidecarOnly map[object.Hash]bool
	dirty       bool

	// Lazily rebuilt columnar search structures.
	corpusBuilt bool
	order       []object.Hash
	matCorpus   *turboquant.MatryoshkaCorpus
	fastCorpus  *turboquant.FastScanCorpus
	reconCache  map[object.Hash][]float32
}

func cloneRecord(r *Record) *Record {
	if r == nil {
		return nil
	}
	cp := *r
	if len(r.MatryoshkaCode) > 0 {
		cp.MatryoshkaCode = append([]byte(nil), r.MatryoshkaCode...)
	}
	if len(r.DeltaCode) > 0 {
		cp.DeltaCode = append([]byte(nil), r.DeltaCode...)
	}
	return &cp
}

// NewIndex creates an empty in-memory Index bound to diskPath (which may be empty
// for ephemeral indexes).
func NewIndex(diskPath string, codec *Codec) *Index {
	if codec == nil {
		codec = DefaultCodec()
	}
	return &Index{
		path:    diskPath,
		codec:   codec,
		records: make(map[object.Hash]*Record),
	}
}

// Open loads an existing GTQV index from diskPath, or returns an empty Index if
// the file does not yet exist.
func Open(diskPath string) (*Index, error) {
	idx := NewIndex(diskPath, DefaultCodec())
	if diskPath == "" {
		return idx, nil
	}
	raw, err := os.ReadFile(diskPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return idx, nil
		}
		return nil, fmt.Errorf("tqindex: read %s: %w", diskPath, err)
	}
	codec, recs, err := UnmarshalGTQV(raw)
	if err != nil {
		return nil, fmt.Errorf("tqindex: parse %s: %w", diskPath, err)
	}
	idx.codec = codec
	for _, r := range recs {
		idx.records[r.ChunkHash] = r
	}
	return idx, nil
}

// VerifyFile checks magic, structure, trailing SHA-256 checksum, quantizer
// bounds, and every record's payload/delta integrity on disk.
func VerifyFile(diskPath string) (int, error) {
	raw, err := os.ReadFile(diskPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	_, recs, err := UnmarshalGTQV(raw)
	if err != nil {
		return 0, err
	}
	return len(recs), nil
}

// Len returns the number of indexed chunk vectors.
func (idx *Index) Len() int {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return len(idx.records)
}

// Codec returns the TurboQuant codec bound to this index.
func (idx *Index) Codec() *Codec {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return idx.codec
}

// Get returns a deep copy of the stored Record for chunkHash, if present.
func (idx *Index) Get(chunkHash object.Hash) (*Record, bool) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	rec, ok := idx.records[chunkHash]
	if !ok {
		return nil, false
	}
	return cloneRecord(rec), true
}

// HasAtTier returns true if chunkHash is already indexed at tier >= minTier.
func (idx *Index) HasAtTier(chunkHash object.Hash, minTier uint8) bool {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	rec, ok := idx.records[chunkHash]
	return ok && rec.Tier >= minTier
}

// UpsertChunk embeds and inserts in into the index if it is not already indexed
// at >= actual embedding tier. When in.ParentChunkHash is already present at the
// SAME tier, it encodes a compact Delta-TQ lineage residual with exact SemanticDrift.
func (idx *Index) UpsertChunk(ctx context.Context, in ChunkInput, emb Embedder) (*Record, bool, error) {
	if in.ChunkHash == "" {
		return nil, false, fmt.Errorf("tqindex: empty chunk hash")
	}
	if emb == nil {
		emb = NewStructuralEmbedder()
	}

	// Acquire write lock because reconstructLocked populates reconCache.
	idx.mu.Lock()
	if existing, ok := idx.records[in.ChunkHash]; ok && existing.Tier >= emb.Tier() {
		cp := cloneRecord(existing)
		idx.mu.Unlock()
		return cp, false, nil
	}
	var parentVec []float32
	var parentTier uint8
	hasParent := false
	parentIsSidecar := false
	if in.ParentChunkHash != "" {
		if pRec, ok := idx.records[in.ParentChunkHash]; ok {
			if pv, err := idx.reconstructLocked(in.ParentChunkHash, 0); err == nil && len(pv) == idx.codec.Dim() {
				parentVec = make([]float32, len(pv))
				copy(parentVec, pv)
				parentTier = pRec.Tier
				hasParent = true
				parentIsSidecar = idx.sidecarOnly[in.ParentChunkHash]
			}
		}
	}
	codec := idx.codec
	idx.mu.Unlock()

	vec, actualTier, err := embedChunkActual(ctx, emb, in)
	if err != nil {
		return nil, false, err
	}
	if err := ValidateFiniteVector(vec); err != nil {
		return nil, false, err
	}

	var rec *Record
	// Only encode Delta-TQ residuals when parent and child share the same vector
	// space (tier) AND the parent lives in the mutable primary index so that
	// vectors.gtqv remains self-contained without duplicating sidecar records.
	if hasParent && parentTier == actualTier && !parentIsSidecar {
		rec, err = codec.EncodeLineage(in, actualTier, parentVec, vec)
	} else {
		rec, err = codec.EncodeKeyframe(in, actualTier, vec)
		if err == nil && hasParent && parentTier == actualTier && parentIsSidecar {
			rec.SemanticDrift, rec.CosineSim = ComputeDrift(parentVec, vec)
		}
	}
	if err != nil {
		return nil, false, err
	}

	idx.mu.Lock()
	if existing, ok := idx.records[in.ChunkHash]; ok && existing.Tier >= actualTier {
		cp := cloneRecord(existing)
		idx.mu.Unlock()
		return cp, false, nil
	}
	// If overwriting an existing record with a higher tier, promote any existing
	// IsDelta children that depended on the old tier to keyframes before replacing.
	if existing, ok := idx.records[in.ChunkHash]; ok && existing.Tier != actualTier {
		idx.promoteDependentDeltasLocked(in.ChunkHash)
	}
	stored := cloneRecord(rec)
	idx.records[stored.ChunkHash] = stored
	delete(idx.sidecarOnly, stored.ChunkHash)
	if idx.pending == nil {
		idx.pending = make(map[object.Hash]*Record)
	}
	idx.pending[stored.ChunkHash] = cloneRecord(stored)
	idx.dirty = true
	idx.corpusBuilt = false
	idx.reconCache = nil
	cp := cloneRecord(stored)
	idx.mu.Unlock()
	return cp, true, nil
}

func (idx *Index) promoteDependentDeltasLocked(parentHash object.Hash) {
	for h, child := range idx.records {
		if !child.IsDelta || child.ParentChunkHash != parentHash {
			continue
		}
		vec, err := idx.reconstructLocked(h, 0)
		if err != nil {
			continue
		}
		kf, err := idx.codec.EncodeKeyframe(ChunkInput{
			ChunkHash:       child.ChunkHash,
			ParentChunkHash: child.ParentChunkHash,
			Path:            child.Path,
			IdentityKey:     child.IdentityKey,
			DeclKind:        child.DeclKind,
			Signature:       child.Signature,
		}, child.Tier, vec)
		if err != nil {
			continue
		}
		kf.SemanticDrift = child.SemanticDrift
		kf.CosineSim = child.CosineSim
		idx.records[h] = kf
		if !idx.sidecarOnly[h] {
			if idx.pending == nil {
				idx.pending = make(map[object.Hash]*Record)
			}
			idx.pending[h] = cloneRecord(kf)
		}
	}
}

// UpsertRecord inserts a deep copy of a pre-encoded Record directly into the index.
func (idx *Index) UpsertRecord(rec *Record) {
	if rec == nil || rec.ChunkHash == "" {
		return
	}
	idx.mu.Lock()
	cp := cloneRecord(rec)
	idx.records[cp.ChunkHash] = cp
	delete(idx.sidecarOnly, cp.ChunkHash)
	if idx.pending == nil {
		idx.pending = make(map[object.Hash]*Record)
	}
	idx.pending[cp.ChunkHash] = cloneRecord(cp)
	idx.dirty = true
	idx.corpusBuilt = false
	idx.reconCache = nil
	idx.mu.Unlock()
}

func acquireGTQVFileLock(lockPath string) (*os.File, error) {
	deadline := time.Now().Add(gtqvLockTimeout)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("tqindex lock: %w", err)
		}
		if info, statErr := os.Stat(lockPath); statErr == nil && time.Since(info.ModTime()) > gtqvLockStaleAge {
			_ = os.Remove(lockPath)
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("tqindex lock timeout: %s", lockPath)
		}
		time.Sleep(gtqvLockRetryInterval)
	}
}

// Save atomically persists the GTQV binary index to disk using a lockfile and
// merging any records written concurrently by other processes/worktrees.
func (idx *Index) Save() error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.path == "" || !idx.dirty {
		return nil
	}
	dir := filepath.Dir(idx.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("tqindex: mkdir: %w", err)
	}

	lockPath := idx.path + ".lock"
	lockFile, err := acquireGTQVFileLock(lockPath)
	if err != nil {
		return err
	}
	defer func() {
		_ = lockFile.Close()
		_ = os.Remove(lockPath)
	}()

	// Merge any records written on disk by concurrent processes since Open.
	// Read-only sidecar records (tracked in idx.sidecarOnly) are intentionally
	// excluded so Save() never bloats vectors.gtqv with already-packed sidecars.
	merged := make(map[object.Hash]*Record, len(idx.records))
	diskByHash := make(map[object.Hash]*Record)
	if onDisk, readErr := os.ReadFile(idx.path); readErr == nil {
		if diskCodec, diskRecs, parseErr := UnmarshalGTQV(onDisk); parseErr == nil && codecsCompatible(idx.codec, diskCodec) {
			for _, r := range diskRecs {
				diskByHash[r.ChunkHash] = r
				merged[r.ChunkHash] = r
			}
		}
	}
	for h, r := range idx.records {
		if idx.sidecarOnly[h] {
			continue
		}
		if existing, ok := merged[h]; !ok || r.Tier >= existing.Tier {
			merged[h] = cloneRecord(r)
		}
	}
	for h, r := range idx.pending {
		if existing, ok := merged[h]; !ok || r.Tier >= existing.Tier {
			merged[h] = cloneRecord(r)
		}
	}

	// Reconstruct deltas that lost their same-tier parent using the original
	// lineage, before writing the merged primary file.
	for h, r := range merged {
		if !r.IsDelta {
			continue
		}
		if parent := merged[r.ParentChunkHash]; parent != nil && parent.Tier == r.Tier {
			continue
		}
		var kf *Record
		var err error
		if diskByHash[h] != r {
			kf, err = promoteDeltaFromMap(idx.codec, idx.records, r)
		}
		if kf == nil {
			kf, err = promoteDeltaFromMap(idx.codec, diskByHash, r)
		}
		if err != nil {
			return fmt.Errorf("tqindex: save delta %s: %w", h, err)
		}
		merged[h] = kf
	}

	// Keep read-only sidecar records searchable after installing merged primary
	// records. A newly merged primary parent can also change a sidecar's lineage.
	nextRecords := make(map[object.Hash]*Record, len(merged)+len(idx.sidecarOnly))
	for h, r := range merged {
		nextRecords[h] = r
	}
	for h := range idx.sidecarOnly {
		r := idx.records[h]
		if r == nil || merged[h] != nil {
			continue
		}
		if parent := merged[r.ParentChunkHash]; r.IsDelta && parent != nil && parent.Tier != r.Tier {
			kf, err := promoteDeltaFromMap(idx.codec, idx.records, r)
			if err != nil {
				return fmt.Errorf("tqindex: retain sidecar delta %s: %w", h, err)
			}
			r = kf
		}
		nextRecords[h] = r
	}

	recs := make([]*Record, 0, len(merged))
	for _, r := range merged {
		recs = append(recs, r)
	}
	raw, err := MarshalGTQV(idx.codec, recs)
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".tmp-vectors-*.gtqv")
	if err != nil {
		return fmt.Errorf("tqindex: create temp: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("tqindex: write temp: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("tqindex: sync temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("tqindex: close temp: %w", err)
	}
	if err := os.Rename(tmpPath, idx.path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("tqindex: rename: %w", err)
	}
	if dirF, dErr := os.Open(dir); dErr == nil {
		_ = dirF.Sync()
		_ = dirF.Close()
	}

	for h := range idx.sidecarOnly {
		if merged[h] != nil || nextRecords[h] == nil {
			delete(idx.sidecarOnly, h)
		}
	}
	idx.records = nextRecords
	idx.pending = nil
	idx.dirty = false
	idx.corpusBuilt = false
	idx.reconCache = nil
	return nil
}

// MarshalBinary serializes the entire index into GTQV wire format.
func (idx *Index) MarshalBinary() ([]byte, error) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	recs := make([]*Record, 0, len(idx.records))
	for _, r := range idx.records {
		recs = append(recs, r)
	}
	return MarshalGTQV(idx.codec, recs)
}

// MarshalSubset serializes only records whose ChunkHash is in allowedHashes
// (automatically including parent keyframes needed for any included delta).
func (idx *Index) MarshalSubset(allowedHashes map[object.Hash]struct{}) ([]byte, error) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	selected := make(map[object.Hash]*Record)
	var addWithParents func(h object.Hash, depth int)
	addWithParents = func(h object.Hash, depth int) {
		if depth > 64 {
			return
		}
		if _, ok := selected[h]; ok {
			return
		}
		rec, ok := idx.records[h]
		if !ok {
			return
		}
		selected[h] = rec
		if rec.IsDelta && rec.ParentChunkHash != "" {
			addWithParents(rec.ParentChunkHash, depth+1)
		}
	}
	for h := range allowedHashes {
		addWithParents(h, 0)
	}
	if len(selected) == 0 {
		return nil, nil
	}
	recs := make([]*Record, 0, len(selected))
	for _, r := range selected {
		recs = append(recs, r)
	}
	return MarshalGTQV(idx.codec, recs)
}

// Search embeds query and returns the top-K matching chunks using TurboQuant
// Matryoshka two-stage funnel or AVX2/NEON FastScan SIMD scoring.
func (idx *Index) Search(ctx context.Context, query string, emb Embedder, opts SearchOptions) ([]SearchHit, error) {
	if emb == nil {
		emb = NewStructuralEmbedder()
	}
	qVec, qTier, err := embedQueryActual(ctx, emb, query)
	if err != nil {
		return nil, err
	}
	if opts.FilterTier == nil {
		t := qTier
		opts.FilterTier = &t
	}
	return idx.SearchByVector(qVec, opts), nil
}

func matchesDeclKindFilter(declKind, filter string) bool {
	f := strings.ToLower(strings.TrimSpace(filter))
	if f == "" || f == "declaration" || f == "decl" {
		return true
	}
	dk := strings.ToLower(strings.TrimSpace(declKind))
	if dk == f {
		return true
	}
	switch f {
	case "func", "function":
		return strings.Contains(dk, "function")
	case "method":
		return strings.Contains(dk, "method")
	case "type", "struct", "interface", "class":
		return strings.Contains(dk, f)
	}
	return false
}

// SearchByVector runs top-K similarity search against all indexed chunks.
func (idx *Index) SearchByVector(qVec []float32, opts SearchOptions) []SearchHit {
	if ValidateFiniteVector(qVec) != nil {
		return nil
	}

	idx.mu.Lock()
	if !idx.corpusBuilt {
		idx.rebuildCorporaLocked()
	}
	if len(idx.order) == 0 || len(qVec) != idx.codec.Dim() {
		idx.mu.Unlock()
		return nil
	}

	k := opts.TopK
	if k <= 0 {
		k = 10
	}
	if k > len(idx.order) {
		k = len(idx.order)
	}
	shortlist := opts.Shortlist
	if shortlist <= 0 {
		shortlist = k * 8
		if shortlist < 64 {
			shortlist = 64
		}
	}
	if shortlist > len(idx.order) {
		shortlist = len(idx.order)
	}

	var accept func(int) bool
	if opts.Allowed != nil || opts.PathPrefix != "" || opts.DeclKind != "" || opts.FilterTier != nil {
		accept = func(i int) bool {
			h := idx.order[i]
			if opts.Allowed != nil {
				if _, ok := opts.Allowed[h]; !ok {
					return false
				}
			}
			rec := idx.records[h]
			if opts.FilterTier != nil && rec.Tier != *opts.FilterTier {
				return false
			}
			if opts.PathPrefix != "" && !strings.HasPrefix(rec.Path, opts.PathPrefix) {
				return false
			}
			if opts.DeclKind != "" && !matchesDeclKindFilter(rec.DeclKind, opts.DeclKind) {
				return false
			}
			return true
		}
	}

	var rawHits []turboquant.FastScanHit
	if opts.UseFastScan {
		fq := idx.codec.FastScan.PrepareFastScanQuery(qVec)
		rawHits = idx.fastCorpus.TopKFiltered(fq, k, accept)
	} else {
		mpq := idx.codec.Matryoshka.PrepareQuery(qVec)
		rawHits = idx.matCorpus.TopKFiltered(mpq, k, shortlist, accept)
	}

	out := make([]SearchHit, 0, len(rawHits))
	for _, h := range rawHits {
		if h.Index < 0 || h.Index >= len(idx.order) {
			continue
		}
		if opts.MinScore > 0 && h.Score < opts.MinScore {
			continue
		}
		ch := idx.order[h.Index]
		rec := idx.records[ch]
		out = append(out, SearchHit{
			ChunkHash:     rec.ChunkHash,
			Path:          rec.Path,
			IdentityKey:   rec.IdentityKey,
			DeclKind:      rec.DeclKind,
			Signature:     rec.Signature,
			Score:         h.Score,
			Tier:          rec.Tier,
			SemanticDrift: rec.SemanticDrift,
		})
	}
	idx.mu.Unlock()
	return out
}

// ReconstructVector returns the approximate float32 vector for chunkHash.
func (idx *Index) ReconstructVector(chunkHash object.Hash) ([]float32, bool) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	vec, err := idx.reconstructLocked(chunkHash, 0)
	if err != nil || len(vec) == 0 {
		return nil, false
	}
	cp := make([]float32, len(vec))
	copy(cp, vec)
	return cp, true
}

// PairwiseSimilarity returns the estimated cosine similarity between two indexed chunks.
func (idx *Index) PairwiseSimilarity(hashA, hashB object.Hash) (float32, bool) {
	if hashA == hashB {
		return 1.0, true
	}
	vecA, okA := idx.ReconstructVector(hashA)
	vecB, okB := idx.ReconstructVector(hashB)
	if !okA || !okB {
		return 0, false
	}
	_, cos := ComputeDrift(vecA, vecB)
	return cos, true
}

func (idx *Index) reconstructLocked(h object.Hash, depth int) ([]float32, error) {
	if depth > 64 {
		return nil, fmt.Errorf("tqindex: delta lineage cycle or depth > 64 for %s", h)
	}
	if idx.reconCache != nil {
		if v, ok := idx.reconCache[h]; ok {
			return v, nil
		}
	}
	rec, ok := idx.records[h]
	if !ok {
		return nil, fmt.Errorf("tqindex: record %s not found", h)
	}
	var parentVec []float32
	if rec.IsDelta {
		var err error
		parentVec, err = idx.reconstructLocked(rec.ParentChunkHash, depth+1)
		if err != nil {
			return nil, err
		}
	}
	vec, err := idx.codec.ReconstructFloat32(rec, parentVec)
	if err != nil {
		return nil, err
	}
	if idx.reconCache == nil {
		idx.reconCache = make(map[object.Hash][]float32, len(idx.records))
	}
	idx.reconCache[h] = vec
	return vec, nil
}

func (idx *Index) rebuildCorporaLocked() {
	n := len(idx.records)
	idx.order = make([]object.Hash, 0, n)
	for h := range idx.records {
		idx.order = append(idx.order, h)
	}
	sort.Slice(idx.order, func(i, j int) bool { return idx.order[i] < idx.order[j] })

	idx.matCorpus = turboquant.NewMatryoshkaCorpusCap(idx.codec.Matryoshka, n)
	idx.fastCorpus = turboquant.NewFastScanCorpusCap(idx.codec.FastScan, n)

	validOrder := idx.order[:0]
	for _, h := range idx.order {
		rec := idx.records[h]
		var parentVec []float32
		if rec.IsDelta {
			var err error
			parentVec, err = idx.reconstructLocked(rec.ParentChunkHash, 0)
			if err != nil {
				continue
			}
		}
		mq, err := idx.codec.DecodeMatryoshka(rec, parentVec)
		if err != nil {
			continue
		}
		vec, err := idx.reconstructLocked(h, 0)
		if err != nil {
			continue
		}
		idx.matCorpus.Append(mq)
		idx.fastCorpus.Append(idx.codec.FastScan.Quantize(vec))
		validOrder = append(validOrder, h)
	}
	idx.order = validOrder
	idx.corpusBuilt = true
}

// MarshalGTQV encodes a Codec header and sorted slice of Records into a
// SHA-256-checksummed GTQV v1 binary blob (used both for .graft/objects/vectors.gtqv
// and packfile .gtqv sidecar trailers).
func MarshalGTQV(codec *Codec, records []*Record) ([]byte, error) {
	if codec == nil {
		codec = DefaultCodec()
	}
	if uint64(len(records)) > math.MaxUint32 {
		return nil, fmt.Errorf("gtqv: record count %d exceeds uint32", len(records))
	}
	sorted := make([]*Record, len(records))
	copy(sorted, records)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].ChunkHash < sorted[j].ChunkHash
	})

	specHdr, err := turboquant.MarshalMatryoshkaIPQuantizer(codec.Matryoshka)
	if err != nil {
		return nil, fmt.Errorf("gtqv: marshal quantizer spec: %w", err)
	}

	var buf bytes.Buffer
	buf.Write(gtqvMagic[:])
	_ = binary.Write(&buf, binary.BigEndian, gtqvVersion)
	_ = binary.Write(&buf, binary.BigEndian, uint16(0)) // reserved flags
	_ = binary.Write(&buf, binary.BigEndian, uint32(len(sorted)))
	_ = binary.Write(&buf, binary.BigEndian, codec.Seed)

	_ = binary.Write(&buf, binary.BigEndian, uint32(len(specHdr)))
	buf.Write(specHdr)

	for _, r := range sorted {
		chunkRaw, err := decodeHexHash32(r.ChunkHash)
		if err != nil {
			return nil, fmt.Errorf("gtqv: chunk hash %q: %w", r.ChunkHash, err)
		}
		var parentRaw [32]byte
		if r.ParentChunkHash != "" {
			p, err := decodeHexHash32(r.ParentChunkHash)
			if err != nil {
				return nil, fmt.Errorf("gtqv: parent hash %q: %w", r.ParentChunkHash, err)
			}
			parentRaw = p
		}
		var flags uint8
		if r.IsDelta {
			flags |= gtqvFlagDelta
		}

		payload := r.MatryoshkaCode
		if r.IsDelta {
			payload = r.DeltaCode
		}
		if len(payload) > math.MaxUint16 {
			return nil, fmt.Errorf("gtqv: record %s payload size %d exceeds uint16", r.ChunkHash, len(payload))
		}

		buf.Write(chunkRaw[:])
		buf.Write(parentRaw[:])
		buf.WriteByte(r.Tier)
		buf.WriteByte(flags)
		_ = binary.Write(&buf, binary.BigEndian, math.Float32bits(r.SemanticDrift))
		_ = binary.Write(&buf, binary.BigEndian, math.Float32bits(r.CosineSim))
		_ = binary.Write(&buf, binary.BigEndian, math.Float32bits(r.DeltaNorm))

		writeLenString(&buf, r.Path)
		writeLenString(&buf, r.IdentityKey)
		writeLenString(&buf, r.DeclKind)
		writeLenString(&buf, r.Signature)

		_ = binary.Write(&buf, binary.BigEndian, uint16(len(payload)))
		buf.Write(payload)
	}

	sum := sha256.Sum256(buf.Bytes())
	buf.Write(sum[:])
	return buf.Bytes(), nil
}

// validateMatryoshkaHeaderBounds inspects the portable turboquant Matryoshka
// header before UnmarshalMatryoshkaIPQuantizer allocates rotation buffers,
// preventing multi-GiB OOM on crafted GTQV headers.
func validateMatryoshkaHeaderBounds(specHdr []byte) error {
	if len(specHdr) == 0 || len(specHdr) > gtqvMaxSpecHeaderBytes {
		return fmt.Errorf("gtqv: spec header size %d out of bounds", len(specHdr))
	}
	// TurboQuant Matryoshka wire header: magic(4) + version(1) + numBands(1) + seed(8) + bands(numBands * 5B: uint32 dim + uint8 bits)
	// Validate if header matches TQMH prefix; otherwise fall back to safe dim check post-unmarshal.
	if len(specHdr) >= 14 && string(specHdr[:4]) == "TQMH" {
		numBands := int(specHdr[5])
		if numBands <= 0 || numBands > gtqvMaxBands {
			return fmt.Errorf("gtqv: invalid band count %d (max %d)", numBands, gtqvMaxBands)
		}
		if 14+numBands*5 > len(specHdr) {
			return fmt.Errorf("gtqv: truncated band descriptors")
		}
		var totalDim uint64
		for i := 0; i < numBands; i++ {
			off := 14 + i*5
			d := uint64(binary.LittleEndian.Uint32(specHdr[off : off+4]))
			if d == 0 || d > gtqvMaxDim {
				return fmt.Errorf("gtqv: band %d dim %d exceeds max %d", i, d, gtqvMaxDim)
			}
			totalDim += d
			if totalDim > gtqvMaxDim {
				return fmt.Errorf("gtqv: total dim %d exceeds max %d", totalDim, gtqvMaxDim)
			}
		}
	}
	return nil
}

// UnmarshalGTQV validates the checksum, quantizer bounds, record payloads,
// float finiteness, and delta-chain integrity of a GTQV v1 binary payload.
func UnmarshalGTQV(raw []byte) (*Codec, []*Record, error) {
	if len(raw) < gtqvHeaderSize+4+sha256.Size {
		return nil, nil, fmt.Errorf("gtqv: payload too short (%d bytes)", len(raw))
	}
	if !bytes.Equal(raw[:4], gtqvMagic[:]) {
		return nil, nil, fmt.Errorf("gtqv: invalid magic %q", raw[:4])
	}
	body := raw[:len(raw)-sha256.Size]
	wantSum := raw[len(raw)-sha256.Size:]
	gotSum := sha256.Sum256(body)
	if !bytes.Equal(gotSum[:], wantSum) {
		return nil, nil, fmt.Errorf("gtqv: checksum mismatch")
	}

	version := binary.BigEndian.Uint16(body[4:6])
	if version != gtqvVersion {
		return nil, nil, fmt.Errorf("gtqv: unsupported version %d", version)
	}
	count := binary.BigEndian.Uint32(body[8:12])
	seed := int64(binary.BigEndian.Uint64(body[12:20]))

	off := gtqvHeaderSize
	if off+4 > len(body) {
		return nil, nil, fmt.Errorf("gtqv: truncated quantizer header length")
	}
	specLenU := binary.BigEndian.Uint32(body[off : off+4])
	off += 4
	if specLenU > gtqvMaxSpecHeaderBytes || uint64(specLenU) > uint64(len(body)-off) {
		return nil, nil, fmt.Errorf("gtqv: invalid quantizer header length %d", specLenU)
	}
	specHdr := body[off : off+int(specLenU)]
	if err := validateMatryoshkaHeaderBounds(specHdr); err != nil {
		return nil, nil, err
	}
	mq, err := turboquant.UnmarshalMatryoshkaIPQuantizer(specHdr)
	if err != nil {
		return nil, nil, fmt.Errorf("gtqv: unmarshal matryoshka quantizer: %w", err)
	}
	if mq.Dim() <= 0 || mq.Dim() > gtqvMaxDim || mq.NumBands() <= 0 || mq.NumBands() > gtqvMaxBands {
		return nil, nil, fmt.Errorf("gtqv: quantizer shape dim=%d bands=%d out of bounds", mq.Dim(), mq.NumBands())
	}
	off += int(specLenU)

	codec := &Codec{
		Seed:       seed,
		Spec:       mq.Spec(),
		Matryoshka: mq,
		FastScan:   turboquant.NewIPHadamardWithSeed(mq.Dim(), DefaultFastScanBits, seed),
		Residual:   turboquant.NewWithSeed(mq.Dim(), DefaultDeltaResidualBits, seed+1),
	}

	if uint64(count) > uint64(len(body)-off)/88 {
		return nil, nil, fmt.Errorf("gtqv: implausible record count %d for %d remaining bytes", count, len(body)-off)
	}
	wantDeltaBytes := turboquant.PackedSize(codec.Dim(), DefaultDeltaResidualBits)
	recs := make([]*Record, 0, count)
	byHash := make(map[object.Hash]*Record, count)
	for i := uint32(0); i < count; i++ {
		if len(body)-off < 32+32+1+1+4+4+4 {
			return nil, nil, fmt.Errorf("gtqv: truncated record %d header", i)
		}
		chunkHash := object.Hash(hex.EncodeToString(body[off : off+32]))
		off += 32
		parentSlice := body[off : off+32]
		off += 32
		var parentHash object.Hash
		if !isAllZero32(parentSlice) {
			parentHash = object.Hash(hex.EncodeToString(parentSlice))
		}
		tier := body[off]
		flags := body[off+1]
		off += 2
		drift := math.Float32frombits(binary.BigEndian.Uint32(body[off : off+4]))
		cos := math.Float32frombits(binary.BigEndian.Uint32(body[off+4 : off+8]))
		deltaNorm := math.Float32frombits(binary.BigEndian.Uint32(body[off+8 : off+12]))
		off += 12

		if !isFiniteFloat32(drift) || !isFiniteFloat32(cos) || !isFiniteFloat32(deltaNorm) || deltaNorm < 0 {
			return nil, nil, fmt.Errorf("gtqv: record %d (%s) has non-finite or negative float field", i, chunkHash)
		}

		pathStr, nextOff, err := readLenString(body, off)
		if err != nil {
			return nil, nil, fmt.Errorf("gtqv: record %d path: %w", i, err)
		}
		off = nextOff
		keyStr, nextOff, err := readLenString(body, off)
		if err != nil {
			return nil, nil, fmt.Errorf("gtqv: record %d key: %w", i, err)
		}
		off = nextOff
		declStr, nextOff, err := readLenString(body, off)
		if err != nil {
			return nil, nil, fmt.Errorf("gtqv: record %d decl: %w", i, err)
		}
		off = nextOff
		sigStr, nextOff, err := readLenString(body, off)
		if err != nil {
			return nil, nil, fmt.Errorf("gtqv: record %d signature: %w", i, err)
		}
		off = nextOff

		if len(body)-off < 2 {
			return nil, nil, fmt.Errorf("gtqv: record %d truncated payload len", i)
		}
		payLen := int(binary.BigEndian.Uint16(body[off : off+2]))
		off += 2
		if payLen > len(body)-off {
			return nil, nil, fmt.Errorf("gtqv: record %d truncated payload", i)
		}
		payload := make([]byte, payLen)
		copy(payload, body[off:off+payLen])
		off += payLen

		rec := &Record{
			ChunkHash:       chunkHash,
			ParentChunkHash: parentHash,
			Tier:            tier,
			IsDelta:         flags&gtqvFlagDelta != 0,
			SemanticDrift:   drift,
			CosineSim:       cos,
			DeltaNorm:       deltaNorm,
			Path:            pathStr,
			IdentityKey:     keyStr,
			DeclKind:        declStr,
			Signature:       sigStr,
		}
		if rec.IsDelta {
			if len(payload) != wantDeltaBytes {
				return nil, nil, fmt.Errorf("gtqv: record %d delta payload %d != %d bytes", i, len(payload), wantDeltaBytes)
			}
			if rec.ParentChunkHash == "" || rec.ParentChunkHash == rec.ChunkHash {
				return nil, nil, fmt.Errorf("gtqv: record %d delta missing valid parent hash", i)
			}
			rec.DeltaCode = payload
		} else {
			if _, err := codec.Matryoshka.Decode(payload); err != nil {
				return nil, nil, fmt.Errorf("gtqv: record %d invalid matryoshka payload: %w", i, err)
			}
			rec.MatryoshkaCode = payload
		}
		recs = append(recs, rec)
		byHash[rec.ChunkHash] = rec
	}
	if off != len(body) {
		return nil, nil, fmt.Errorf("gtqv: %d unexpected trailing bytes", len(body)-off)
	}

	// Validate delta parent existence, matching tiers, and acyclicity (depth <= 64).
	for _, r := range recs {
		if !r.IsDelta {
			continue
		}
		cur := r
		for depth := 0; cur.IsDelta; depth++ {
			if depth > 64 {
				return nil, nil, fmt.Errorf("gtqv: delta chain cycle or depth > 64 at %s", r.ChunkHash)
			}
			parent, ok := byHash[cur.ParentChunkHash]
			if !ok {
				return nil, nil, fmt.Errorf("gtqv: delta record %s references missing parent %s", cur.ChunkHash, cur.ParentChunkHash)
			}
			if parent.Tier != cur.Tier {
				return nil, nil, fmt.Errorf("gtqv: delta record %s tier %d differs from parent %s tier %d", cur.ChunkHash, cur.Tier, parent.ChunkHash, parent.Tier)
			}
			cur = parent
		}
	}

	return codec, recs, nil
}

func isFiniteFloat32(v float32) bool {
	f := float64(v)
	return !math.IsNaN(f) && !math.IsInf(f, 0)
}

func decodeHexHash32(h object.Hash) ([32]byte, error) {
	var out [32]byte
	raw, err := hex.DecodeString(string(h))
	if err != nil || len(raw) != 32 {
		return out, fmt.Errorf("expected 64-char sha256 hex")
	}
	copy(out[:], raw)
	return out, nil
}

func isAllZero32(b []byte) bool {
	for _, x := range b {
		if x != 0 {
			return false
		}
	}
	return true
}

func writeLenString(buf *bytes.Buffer, s string) {
	if len(s) > math.MaxUint16 {
		cut := math.MaxUint16
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
	}
	_ = binary.Write(buf, binary.BigEndian, uint16(len(s)))
	buf.WriteString(s)
}

func readLenString(data []byte, off int) (string, int, error) {
	if len(data)-off < 2 {
		return "", off, fmt.Errorf("truncated string length")
	}
	n := int(binary.BigEndian.Uint16(data[off : off+2]))
	off += 2
	if n > len(data)-off {
		return "", off, fmt.Errorf("truncated string body")
	}
	return string(data[off : off+n]), off + n, nil
}
