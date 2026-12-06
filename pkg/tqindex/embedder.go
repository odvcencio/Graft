package tqindex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/odvcencio/graft/pkg/entity"
	"github.com/odvcencio/graft/pkg/object"
)

const (
	// DefaultDim is the canonical vector dimensionality stored in GTQV indexes.
	DefaultDim = 384
	// DefaultSeed deterministically seeds all TurboQuant rotations and projections.
	DefaultSeed int64 = 0x6772616674545131 // "graftTQ1"

	// TierStructural identifies synchronous offline Tier-0 AST/identifier SRHT vectors.
	TierStructural uint8 = 0
	// TierNeural identifies Tier-1 neural embeddings (e.g. tqserve / Eos .mll / OpenAI-compatible).
	TierNeural uint8 = 1
)

// ChunkInput carries the structural metadata and source text of a code chunk
// to be embedded into a 384-dimensional Matryoshka-ordered float32 vector.
type ChunkInput struct {
	ChunkHash       object.Hash
	ParentChunkHash object.Hash
	Path            string
	IdentityKey     string
	Name            string
	DeclKind        string
	Signature       string
	Body            string
	Language        string
}

// ChunkInputFromEntity constructs a ChunkInput from a persisted/extracted entity.
func ChunkInputFromEntity(path string, chunkHash object.Hash, ent *entity.Entity) ChunkInput {
	if ent == nil {
		return ChunkInput{ChunkHash: chunkHash, Path: path}
	}
	return ChunkInput{
		ChunkHash:   chunkHash,
		Path:        path,
		IdentityKey: ent.IdentityKey(),
		Name:        ent.Name,
		DeclKind:    ent.DeclKind,
		Signature:   ent.Signature,
		Body:        string(ent.Body),
	}
}

// Embedder projects code chunks and search queries into L2-normalized float32
// vectors of dimension Dim().
type Embedder interface {
	Tier() uint8
	Name() string
	Dim() int
	EmbedChunk(ctx context.Context, in ChunkInput) ([]float32, error)
	EmbedQuery(ctx context.Context, query string) ([]float32, error)
}

// StructuralEmbedder is the deterministic, offline, zero-dependency Tier-0
// embedder. It projects AST/identifier subtokens, signatures, body bigrams,
// and structural trigrams into Matryoshka-ordered bands:
//
//   - Band 0 [0:64):   coarse semantic identity (split name/query/comment/path tokens)
//   - Band 1 [64:128): signature, parameter/type tokens, declaration kind
//   - Band 2 [128:256): body identifiers & identifier bigrams
//   - Band 3 [256:384): character/structural 3-grams for fuzzy rename/move matching
//
// Energy is front-loaded across bands so TurboQuant Matryoshka B0 shortlist
// funnels cleanly while full-384d reranking captures fine-grained body detail.
type StructuralEmbedder struct {
	dim int
}

// NewStructuralEmbedder creates the default 384d Tier-0 structural embedder.
func NewStructuralEmbedder() *StructuralEmbedder {
	return &StructuralEmbedder{dim: DefaultDim}
}

func (e *StructuralEmbedder) Tier() uint8  { return TierStructural }
func (e *StructuralEmbedder) Name() string { return "tier0-structural-matryoshka-384" }
func (e *StructuralEmbedder) Dim() int     { return e.dim }

func (e *StructuralEmbedder) EmbedChunk(_ context.Context, in ChunkInput) ([]float32, error) {
	vec := make([]float32, e.dim)

	nameTokens := tokenizeIdentifiers(in.Name)
	pathTokens := tokenizeIdentifiers(in.Path)
	sigTokens := tokenizeIdentifiers(in.Signature)
	bodyTokens := tokenizeIdentifiers(in.Body)
	declTok := strings.ToLower(strings.TrimSpace(in.DeclKind))

	// Band 0 [0:64): high-signal topic tokens (symbol name, path, signature, top body stems).
	b0 := vec[0:64]
	addWeightedTokens(b0, 101, nameTokens, 3.0)
	addWeightedTokens(b0, 101, pathTokens, 1.2)
	addWeightedTokens(b0, 101, sigTokens, 1.5)
	addWeightedTokens(b0, 101, bodyTokens, 0.7)
	if declTok != "" {
		addSignedHash(b0, 101, "kind:"+declTok, 0.9)
	}

	// Band 1 [64:128): signature, symbol name, path & declaration shape.
	b1 := vec[64:128]
	addWeightedTokens(b1, 202, sigTokens, 2.2)
	addWeightedTokens(b1, 202, nameTokens, 2.0)
	addWeightedTokens(b1, 202, pathTokens, 1.0)
	if declTok != "" {
		addSignedHash(b1, 202, "kind:"+declTok, 1.2)
	}
	addTokenBigrams(b1, 203, sigTokens, 1.2)

	// Band 2 [128:256): body identifiers and identifier bigrams.
	b2 := vec[128:256]
	addWeightedTokens(b2, 303, bodyTokens, 1.2)
	addWeightedTokens(b2, 303, nameTokens, 1.5)
	addTokenBigrams(b2, 304, bodyTokens, 1.0)

	// Band 3 [256:384): character 3-grams of identifier stems for fuzzy rename/typo recall.
	b3 := vec[256:384]
	addCharTrigrams(b3, 404, nameTokens, 1.6)
	addCharTrigrams(b3, 404, sigTokens, 1.0)
	addCharTrigrams(b3, 404, bodyTokens, 0.5)

	normalizeMatryoshkaBands(vec)
	return vec, nil
}

func (e *StructuralEmbedder) EmbedQuery(_ context.Context, query string) ([]float32, error) {
	vec := make([]float32, e.dim)
	tokens := tokenizeIdentifiers(query)
	if len(tokens) == 0 {
		return vec, nil
	}

	// Project query tokens into the exact same hash buckets across all four bands
	// so natural-language and symbol queries align with Matryoshka chunk vectors.
	addWeightedTokens(vec[0:64], 101, tokens, 2.4)
	addWeightedTokens(vec[64:128], 202, tokens, 1.8)
	addTokenBigrams(vec[64:128], 203, tokens, 1.0)
	addWeightedTokens(vec[128:256], 303, tokens, 1.4)
	addTokenBigrams(vec[128:256], 304, tokens, 1.1)
	addCharTrigrams(vec[256:384], 404, tokens, 1.0)

	normalizeMatryoshkaBands(vec)
	return vec, nil
}

// normalizeMatryoshkaBands L2-normalizes each band individually, applies
// front-loaded Matryoshka band weights ([2.0, 1.4, 1.0, 0.8]), and then
// L2-normalizes the full 384d vector so inner products equal cosine similarity.
func normalizeMatryoshkaBands(vec []float32) {
	if len(vec) < DefaultDim {
		normalizeL2(vec)
		return
	}
	type bandSpec struct {
		start, end int
		weight     float32
	}
	bands := [4]bandSpec{
		{0, 64, 2.0},
		{64, 128, 1.4},
		{128, 256, 1.0},
		{256, 384, 0.8},
	}
	for _, b := range bands {
		sub := vec[b.start:b.end]
		normalizeL2(sub)
		for i := range sub {
			sub[i] *= b.weight
		}
	}
	normalizeL2(vec)
}

// ValidateFiniteVector verifies that vec is non-empty and contains only finite float32 values.
func ValidateFiniteVector(vec []float32) error {
	if len(vec) == 0 {
		return fmt.Errorf("tqindex: empty vector")
	}
	for i, v := range vec {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return fmt.Errorf("tqindex: non-finite vector component at index %d", i)
		}
	}
	return nil
}

func normalizeL2(vec []float32) {
	var maxAbs float64
	for _, v := range vec {
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			for i := range vec {
				vec[i] = 0
			}
			return
		}
		if a := math.Abs(f); a > maxAbs {
			maxAbs = a
		}
	}
	if maxAbs <= 1e-18 {
		return
	}
	var sum float64
	for _, v := range vec {
		s := float64(v) / maxAbs
		sum += s * s
	}
	if sum <= 1e-18 || math.IsNaN(sum) || math.IsInf(sum, 0) {
		return
	}
	inv := float32(1.0 / (maxAbs * math.Sqrt(sum)))
	for i := range vec {
		vec[i] *= inv
	}
}

func addWeightedTokens(band []float32, salt uint64, tokens []string, weight float32) {
	if len(tokens) == 0 || len(band) == 0 {
		return
	}
	counts := make(map[string]int, len(tokens))
	for _, tok := range tokens {
		counts[tok]++
	}
	for tok, c := range counts {
		// Sublinear TF dampening prevents a single repeated keyword from dominating.
		tf := float32(1.0 + math.Log1p(float64(c-1)))
		addSignedHash(band, salt, tok, weight*tf)
	}
}

func addTokenBigrams(band []float32, salt uint64, tokens []string, weight float32) {
	if len(tokens) < 2 || len(band) == 0 {
		return
	}
	limit := len(tokens) - 1
	if limit > 256 {
		limit = 256
	}
	for i := 0; i < limit; i++ {
		if tokens[i] == tokens[i+1] {
			continue
		}
		addSignedHash(band, salt, tokens[i]+"_"+tokens[i+1], weight)
	}
}

func addCharTrigrams(band []float32, salt uint64, tokens []string, weight float32) {
	if len(tokens) == 0 || len(band) == 0 {
		return
	}
	seen := make(map[string]struct{}, 64)
	for _, tok := range tokens {
		if len(tok) < 3 {
			continue
		}
		if len(tok) > 24 {
			tok = tok[:24]
		}
		for i := 0; i+3 <= len(tok); i++ {
			tri := tok[i : i+3]
			if _, ok := seen[tri]; ok {
				continue
			}
			seen[tri] = struct{}{}
			addSignedHash(band, salt, tri, weight)
			if len(seen) >= 192 {
				return
			}
		}
	}
}

func addSignedHash(band []float32, salt uint64, key string, weight float32) {
	h := hashToken64(salt, key)
	idx := int(h % uint64(len(band)))
	sign := float32(1.0)
	if (h>>63)&1 == 1 {
		sign = -1.0
	}
	band[idx] += sign * weight
}

func hashToken64(salt uint64, s string) uint64 {
	h := fnv.New64a()
	var buf [8]byte
	buf[0] = byte(salt)
	buf[1] = byte(salt >> 8)
	buf[2] = byte(salt >> 16)
	buf[3] = byte(salt >> 24)
	buf[4] = byte(salt >> 32)
	buf[5] = byte(salt >> 40)
	buf[6] = byte(salt >> 48)
	buf[7] = byte(salt >> 56)
	_, _ = h.Write(buf[:])
	_, _ = h.Write([]byte(s))
	x := h.Sum64()
	// SplitMix64 finalizer for crisp bit dispersion.
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

var commonCodeStopWords = map[string]struct{}{
	"the": {}, "and": {}, "for": {}, "with": {}, "from": {}, "that": {}, "this": {},
	"var": {}, "let": {}, "const": {}, "func": {}, "def": {}, "return": {}, "nil": {},
	"null": {}, "none": {}, "true": {}, "false": {}, "int": {}, "string": {}, "bool": {},
	"byte": {}, "err": {}, "if": {}, "else": {}, "for_": {}, "in": {}, "of": {}, "to": {},
	"is": {}, "it": {}, "as": {}, "by": {}, "or": {}, "an": {}, "be": {}, "on": {},
	"pub": {}, "fn": {}, "self": {}, "cls": {}, "pkg": {}, "package": {}, "import": {},
}

// tokenizeIdentifiers splits code or prose into lowercase subtokens across
// camelCase, PascalCase, snake_case, kebab-case, and path delimiters, dropping
// short boilerplate and applying lightweight morphological normalization.
func tokenizeIdentifiers(text string) []string {
	if len(text) == 0 {
		return nil
	}
	if len(text) > 16384 {
		text = text[:16384]
	}

	var out []string
	var cur []rune
	flush := func() {
		if len(cur) == 0 {
			return
		}
		tok := lightStem(strings.ToLower(string(cur)))
		cur = cur[:0]
		if len(tok) < 2 {
			return
		}
		if _, stop := commonCodeStopWords[tok]; stop {
			return
		}
		out = append(out, tok)
	}

	runes := []rune(text)
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if len(cur) > 0 {
			prev := cur[len(cur)-1]
			isUpper := unicode.IsUpper(r)
			prevLower := unicode.IsLower(prev)
			prevUpper := unicode.IsUpper(prev)
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			// Split fooBar -> foo, Bar and HTTPServer -> HTTP, Server.
			if (prevLower && isUpper) || (prevUpper && isUpper && nextLower) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return out
}

func lightStem(tok string) string {
	switch {
	case len(tok) > 5 && strings.HasSuffix(tok, "ing"):
		return tok[:len(tok)-3]
	case len(tok) > 4 && strings.HasSuffix(tok, "ed"):
		return tok[:len(tok)-2]
	case len(tok) > 4 && strings.HasSuffix(tok, "es") && !strings.HasSuffix(tok, "ses"):
		return tok[:len(tok)-2]
	case len(tok) > 3 && strings.HasSuffix(tok, "s") && !strings.HasSuffix(tok, "ss"):
		return tok[:len(tok)-1]
	default:
		return tok
	}
}

// HTTPConfig configures an optional Tier-1 neural embedding provider speaking
// the OpenAI-compatible /v1/embeddings API (e.g. tqserve, Eos, Ollama, OpenRouter).
type HTTPConfig struct {
	BaseURL string
	Model   string
	APIKey  string
	Timeout time.Duration
	Client  *http.Client
}

// HTTPEmbedder calls an OpenAI-compatible /v1/embeddings endpoint and projects
// returned vectors deterministically into DefaultDim (384d) L2-normalized form.
type HTTPEmbedder struct {
	cfg HTTPConfig
	dim int
}

// NewHTTPEmbedder creates a Tier-1 HTTP embedder.
func NewHTTPEmbedder(cfg HTTPConfig) (*HTTPEmbedder, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return nil, fmt.Errorf("tqindex: empty embedding base URL")
	}
	parsedURL, err := url.Parse(base)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return nil, fmt.Errorf("tqindex: invalid embedding base URL %q (must be http/https)", base)
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: cfg.Timeout}
	}
	cfg.BaseURL = base
	if strings.TrimSpace(cfg.Model) == "" {
		cfg.Model = "default"
	}
	return &HTTPEmbedder{cfg: cfg, dim: DefaultDim}, nil
}

// NewHTTPEmbedderFromEnv constructs a Tier-1 HTTP embedder if GRAFT_EMBEDDING_URL
// is configured in the environment. Returns (nil, nil) when unconfigured.
func NewHTTPEmbedderFromEnv() (*HTTPEmbedder, error) {
	baseURL := strings.TrimSpace(os.Getenv("GRAFT_EMBEDDING_URL"))
	if baseURL == "" {
		return nil, nil
	}
	return NewHTTPEmbedder(HTTPConfig{
		BaseURL: baseURL,
		Model:   strings.TrimSpace(os.Getenv("GRAFT_EMBEDDING_MODEL")),
		APIKey:  strings.TrimSpace(os.Getenv("GRAFT_EMBEDDING_API_KEY")),
	})
}

func (e *HTTPEmbedder) Tier() uint8  { return TierNeural }
func (e *HTTPEmbedder) Name() string { return "tier1-http:" + e.cfg.Model }
func (e *HTTPEmbedder) Dim() int     { return e.dim }

func (e *HTTPEmbedder) EmbedChunk(ctx context.Context, in ChunkInput) ([]float32, error) {
	var sb strings.Builder
	if in.Path != "" {
		sb.WriteString(in.Path)
		sb.WriteByte('\n')
	}
	if in.Signature != "" {
		sb.WriteString(in.Signature)
		sb.WriteByte('\n')
	}
	body := in.Body
	if len(body) > 8192 {
		body = body[:8192]
	}
	sb.WriteString(body)
	return e.embedText(ctx, sb.String())
}

func (e *HTTPEmbedder) EmbedQuery(ctx context.Context, query string) ([]float32, error) {
	return e.embedText(ctx, query)
}

func (e *HTTPEmbedder) embedText(ctx context.Context, text string) ([]float32, error) {
	endpoint := e.cfg.BaseURL
	if !strings.HasSuffix(endpoint, "/embeddings") {
		if strings.HasSuffix(endpoint, "/v1") {
			endpoint += "/embeddings"
		} else {
			endpoint += "/v1/embeddings"
		}
	}

	reqBody, err := json.Marshal(map[string]any{
		"model": e.cfg.Model,
		"input": text,
	})
	if err != nil {
		return nil, fmt.Errorf("tqindex http marshal: %w", err)
	}
	reqCtx := ctx
	var cancel context.CancelFunc
	if e.cfg.Timeout > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, e.cfg.Timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("tqindex http request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if e.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.cfg.APIKey)
	}

	resp, err := e.cfg.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("tqindex http do: %w", err)
	}
	defer resp.Body.Close()
	const maxEmbeddingBodyBytes = 4 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxEmbeddingBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("tqindex http read: %w", err)
	}
	if len(raw) > maxEmbeddingBodyBytes {
		return nil, fmt.Errorf("tqindex http: response exceeds %d bytes", maxEmbeddingBodyBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(raw))
		if len(snippet) > 256 {
			snippet = snippet[:256] + "..."
		}
		return nil, fmt.Errorf("tqindex http status %d: %s", resp.StatusCode, snippet)
	}

	var parsed struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("tqindex http decode: %w", err)
	}
	if len(parsed.Data) == 0 || len(parsed.Data[0].Embedding) == 0 {
		return nil, fmt.Errorf("tqindex http: empty embedding response")
	}
	if err := ValidateFiniteVector(parsed.Data[0].Embedding); err != nil {
		return nil, err
	}
	out := projectToDim(parsed.Data[0].Embedding, e.dim)
	if err := ValidateFiniteVector(out); err != nil {
		return nil, err
	}
	return out, nil
}

// projectToDim adapts an arbitrary-dimension neural embedding to targetDim
// deterministically (truncating Matryoshka-capable models when len >= targetDim
// or zero-padding/folding when shorter), then L2-normalizes.
func projectToDim(src []float32, targetDim int) []float32 {
	out := make([]float32, targetDim)
	if len(src) == targetDim {
		copy(out, src)
		normalizeL2(out)
		return out
	}
	if len(src) > targetDim {
		// Preserve prefix directly (Matryoshka convention) and fold tail energy
		// deterministically with sign hashing so non-Matryoshka models keep tail info.
		copy(out, src[:targetDim])
		for i := targetDim; i < len(src); i++ {
			h := hashToken64(uint64(DefaultSeed), fmt.Sprintf("fold:%d", i))
			idx := int(h % uint64(targetDim))
			sign := float32(1.0)
			if (h>>63)&1 == 1 {
				sign = -1.0
			}
			out[idx] += sign * 0.5 * src[i]
		}
		normalizeL2(out)
		return out
	}
	copy(out, src)
	normalizeL2(out)
	return out
}

// TierReportingEmbedder is an optional interface implemented by fallback
// embedders that can report the actual tier that produced a vector.
type TierReportingEmbedder interface {
	EmbedChunkWithTier(ctx context.Context, in ChunkInput) ([]float32, uint8, error)
	EmbedQueryWithTier(ctx context.Context, query string) ([]float32, uint8, error)
}

// FallbackEmbedder tries Primary first and transparently falls back to Secondary
// (typically StructuralEmbedder) if Primary is unavailable or errors. After the
// first primary failure, a circuit breaker trips so subsequent calls degrade to
// Secondary immediately without stalling N * timeout.
type FallbackEmbedder struct {
	Primary   Embedder
	Secondary Embedder

	primaryTripped atomic.Bool
}

func (f *FallbackEmbedder) Tier() uint8 {
	if f.Primary != nil && !f.primaryTripped.Load() {
		return f.Primary.Tier()
	}
	return f.Secondary.Tier()
}

func (f *FallbackEmbedder) Name() string {
	if f.Primary != nil {
		return f.Primary.Name() + "|fallback:" + f.Secondary.Name()
	}
	return f.Secondary.Name()
}

func (f *FallbackEmbedder) Dim() int { return f.Secondary.Dim() }

func (f *FallbackEmbedder) EmbedChunkWithTier(ctx context.Context, in ChunkInput) ([]float32, uint8, error) {
	if f.Primary != nil && !f.primaryTripped.Load() {
		if vec, err := f.Primary.EmbedChunk(ctx, in); err == nil && len(vec) == f.Dim() && ValidateFiniteVector(vec) == nil {
			return vec, f.Primary.Tier(), nil
		}
		f.primaryTripped.Store(true)
	}
	vec, err := f.Secondary.EmbedChunk(ctx, in)
	return vec, f.Secondary.Tier(), err
}

func (f *FallbackEmbedder) EmbedQueryWithTier(ctx context.Context, query string) ([]float32, uint8, error) {
	if f.Primary != nil && !f.primaryTripped.Load() {
		if vec, err := f.Primary.EmbedQuery(ctx, query); err == nil && len(vec) == f.Dim() && ValidateFiniteVector(vec) == nil {
			return vec, f.Primary.Tier(), nil
		}
		f.primaryTripped.Store(true)
	}
	vec, err := f.Secondary.EmbedQuery(ctx, query)
	return vec, f.Secondary.Tier(), err
}

func (f *FallbackEmbedder) EmbedChunk(ctx context.Context, in ChunkInput) ([]float32, error) {
	vec, _, err := f.EmbedChunkWithTier(ctx, in)
	return vec, err
}

func (f *FallbackEmbedder) EmbedQuery(ctx context.Context, query string) ([]float32, error) {
	vec, _, err := f.EmbedQueryWithTier(ctx, query)
	return vec, err
}

func embedChunkActual(ctx context.Context, emb Embedder, in ChunkInput) ([]float32, uint8, error) {
	if tr, ok := emb.(TierReportingEmbedder); ok {
		return tr.EmbedChunkWithTier(ctx, in)
	}
	vec, err := emb.EmbedChunk(ctx, in)
	return vec, emb.Tier(), err
}

func embedQueryActual(ctx context.Context, emb Embedder, query string) ([]float32, uint8, error) {
	if tr, ok := emb.(TierReportingEmbedder); ok {
		return tr.EmbedQueryWithTier(ctx, query)
	}
	vec, err := emb.EmbedQuery(ctx, query)
	return vec, emb.Tier(), err
}

// DefaultEmbedder returns a Tier-1 HTTP embedder wrapped with Tier-0 fallback
// when GRAFT_EMBEDDING_URL is set, or the synchronous Tier-0 embedder otherwise.
func DefaultEmbedder() Embedder {
	tier0 := NewStructuralEmbedder()
	tier1, err := NewHTTPEmbedderFromEnv()
	if err != nil || tier1 == nil {
		return tier0
	}
	return &FallbackEmbedder{Primary: tier1, Secondary: tier0}
}
