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

	"github.com/odvcencio/graft/pkg/object"
	"m31labs.dev/turboquant"
)

const (
	gtqvVersion    uint16 = 1
	gtqvHeaderSize        = 4 + 2 + 2 + 4 + 8 // magic(4) + version(2) + flags(2) + count(4) + seed(8)

	gtqvFlagDelta uint8 = 1 << 0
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
	mu      sync.RWMutex
	path    string
	codec   *Codec
	records map[object.Hash]*Record
	dirty   bool

	// Lazily rebuilt columnar search structures.
	corpusBuilt bool
	order       []object.Hash
	matCorpus   *turboquant.MatryoshkaCorpus
	fastCorpus  *turboquant.FastScanCorpus
	reconCache  map[object.Hash][]float32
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

// VerifyFile checks magic, structure, and trailing SHA-256 checksum of a GTQV
// file on disk. Returns (count, nil) when valid or (0, nil) if missing.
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

// Get returns a copy of the stored Record for chunkHash, if present.
func (idx *Index) Get(chunkHash object.Hash) (*Record, bool) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	rec, ok := idx.records[chunkHash]
	if !ok {
		return nil, false
	}
	cp := *rec
	return &cp, true
}

// HasAtTier returns true if chunkHash is already indexed at tier >= minTier.
func (idx *Index) HasAtTier(chunkHash object.Hash, minTier uint8) bool {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	rec, ok := idx.records[chunkHash]
	return ok && rec.Tier >= minTier
}

// UpsertChunk embeds and inserts in into the index if it is not already indexed
// at >= embedder.Tier(). When in.ParentChunkHash is already present in the index,
// it encodes a compact Delta-TQ lineage residual with exact SemanticDrift.
func (idx *Index) UpsertChunk(ctx context.Context, in ChunkInput, emb Embedder) (*Record, bool, error) {
	if in.ChunkHash == "" {
		return nil, false, fmt.Errorf("tqindex: empty chunk hash")
	}
	if emb == nil {
		emb = NewStructuralEmbedder()
	}

	idx.mu.RLock()
	if existing, ok := idx.records[in.ChunkHash]; ok && existing.Tier >= emb.Tier() {
		cp := *existing
		idx.mu.RUnlock()
		return &cp, false, nil
	}
	var parentVec []float32
	if in.ParentChunkHash != "" {
		parentVec, _ = idx.reconstructLocked(in.ParentChunkHash, 0)
	}
	codec := idx.codec
	idx.mu.RUnlock()

	vec, err := emb.EmbedChunk(ctx, in)
	if err != nil {
		return nil, false, err
	}

	var rec *Record
	if len(parentVec) == codec.Dim() {
		rec, err = codec.EncodeLineage(in, emb.Tier(), parentVec, vec)
	} else {
		rec, err = codec.EncodeKeyframe(in, emb.Tier(), vec)
	}
	if err != nil {
		return nil, false, err
	}

	idx.mu.Lock()
	idx.records[rec.ChunkHash] = rec
	idx.dirty = true
	idx.corpusBuilt = false
	idx.reconCache = nil
	cp := *rec
	idx.mu.Unlock()
	return &cp, true, nil
}

// UpsertRecord inserts a pre-encoded Record directly into the index.
func (idx *Index) UpsertRecord(rec *Record) {
	if rec == nil || rec.ChunkHash == "" {
		return
	}
	idx.mu.Lock()
	cp := *rec
	idx.records[cp.ChunkHash] = &cp
	idx.dirty = true
	idx.corpusBuilt = false
	idx.reconCache = nil
	idx.mu.Unlock()
}

// Save atomically persists the GTQV binary index to disk if dirty (or if force is true).
func (idx *Index) Save() error {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.path == "" || !idx.dirty {
		return nil
	}
	raw, err := idx.marshalLocked()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(idx.path), 0o755); err != nil {
		return fmt.Errorf("tqindex: mkdir: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(idx.path), ".tmp-vectors-*.gtqv")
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
	idx.dirty = false
	return nil
}

// MarshalBinary serializes the entire index into GTQV wire format.
func (idx *Index) MarshalBinary() ([]byte, error) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return idx.marshalLocked()
}

func (idx *Index) marshalLocked() ([]byte, error) {
	recs := make([]*Record, 0, len(idx.records))
	for _, r := range idx.records {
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
	qVec, err := emb.EmbedQuery(ctx, query)
	if err != nil {
		return nil, err
	}
	return idx.SearchByVector(qVec, opts), nil
}

// SearchByVector runs top-K similarity search against all indexed chunks.
func (idx *Index) SearchByVector(qVec []float32, opts SearchOptions) []SearchHit {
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
	if opts.Allowed != nil || opts.PathPrefix != "" || opts.DeclKind != "" {
		accept = func(i int) bool {
			h := idx.order[i]
			if opts.Allowed != nil {
				if _, ok := opts.Allowed[h]; !ok {
					return false
				}
			}
			rec := idx.records[h]
			if opts.PathPrefix != "" && !strings.HasPrefix(rec.Path, opts.PathPrefix) {
				return false
			}
			if opts.DeclKind != "" && !strings.EqualFold(rec.DeclKind, opts.DeclKind) {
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

		payload := r.MatryoshkaCode
		if r.IsDelta {
			payload = r.DeltaCode
		}
		_ = binary.Write(&buf, binary.BigEndian, uint16(len(payload)))
		buf.Write(payload)
	}

	sum := sha256.Sum256(buf.Bytes())
	buf.Write(sum[:])
	return buf.Bytes(), nil
}

// UnmarshalGTQV validates the checksum and decodes a GTQV v1 binary payload.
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
	specLen := int(binary.BigEndian.Uint32(body[off : off+4]))
	off += 4
	if specLen < 0 || off+specLen > len(body) {
		return nil, nil, fmt.Errorf("gtqv: truncated quantizer header")
	}
	mq, err := turboquant.UnmarshalMatryoshkaIPQuantizer(body[off : off+specLen])
	if err != nil {
		return nil, nil, fmt.Errorf("gtqv: unmarshal matryoshka quantizer: %w", err)
	}
	off += specLen

	codec := &Codec{
		Seed:       seed,
		Spec:       mq.Spec(),
		Matryoshka: mq,
		FastScan:   turboquant.NewIPHadamardWithSeed(mq.Dim(), DefaultFastScanBits, seed),
		Residual:   turboquant.NewWithSeed(mq.Dim(), DefaultDeltaResidualBits, seed+1),
	}

	if uint64(count) > uint64(len(body)-off)/64 {
		return nil, nil, fmt.Errorf("gtqv: implausible record count %d for %d remaining bytes", count, len(body)-off)
	}
	recs := make([]*Record, 0, count)
	for i := uint32(0); i < count; i++ {
		if off+32+32+1+1+4+4+4 > len(body) {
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

		if off+2 > len(body) {
			return nil, nil, fmt.Errorf("gtqv: record %d truncated payload len", i)
		}
		payLen := int(binary.BigEndian.Uint16(body[off : off+2]))
		off += 2
		if off+payLen > len(body) {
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
			rec.DeltaCode = payload
		} else {
			rec.MatryoshkaCode = payload
		}
		recs = append(recs, rec)
	}
	if off != len(body) {
		return nil, nil, fmt.Errorf("gtqv: %d unexpected trailing bytes", len(body)-off)
	}
	return codec, recs, nil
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
		s = s[:math.MaxUint16]
	}
	_ = binary.Write(buf, binary.BigEndian, uint16(len(s)))
	buf.WriteString(s)
}

func readLenString(data []byte, off int) (string, int, error) {
	if off+2 > len(data) {
		return "", off, fmt.Errorf("truncated string length")
	}
	n := int(binary.BigEndian.Uint16(data[off : off+2]))
	off += 2
	if off+n > len(data) {
		return "", off, fmt.Errorf("truncated string body")
	}
	return string(data[off : off+n]), off + n, nil
}
