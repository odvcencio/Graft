package coord

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/odvcencio/graft/pkg/tqindex"
)

// DefaultIntentCollisionThreshold is the default cosine similarity threshold
// at which two active agent intents are flagged as a semantic collision.
const DefaultIntentCollisionThreshold float32 = 0.80

// IntentCollision describes an active claim held by another agent whose
// semantic intent overlaps with a newly proposed claim (even across different
// files or brand-new helper symbols with no shared EntityKey yet).
type IntentCollision struct {
	OtherAgentID   string  `json:"other_agent_id"`
	OtherAgentName string  `json:"other_agent_name"`
	OtherEntityKey string  `json:"other_entity_key"`
	OtherFile      string  `json:"other_file"`
	OtherIntent    string  `json:"other_intent"`
	CosineSim      float32 `json:"cosine_sim"`
}

// ValidateIntentTQ verifies that raw is a valid TurboQuant MatryoshkaIPQuantized
// payload that decodes cleanly without NaN/Inf values.
func ValidateIntentTQ(raw []byte) error {
	if len(raw) == 0 {
		return nil
	}
	codec := tqindex.DefaultCodec()
	qx, err := codec.Matryoshka.Decode(raw)
	if err != nil {
		return fmt.Errorf("intent radar: invalid intent_tq payload: %w", err)
	}
	vec := codec.Matryoshka.Dequantize(qx)
	for _, v := range vec {
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return fmt.Errorf("intent radar: intent_tq payload decodes to non-finite vector")
		}
	}
	return nil
}

// EncodeIntentTQ encodes an agent's task intent / draft signature into a
// compact (~148-byte) TurboQuant MatryoshkaIPQuantized byte slice using
// tqindex.DefaultCodec() and tqindex.NewStructuralEmbedder().
//
// When intent is non-empty, it is embedded independently of file path and
// entity key so semantically equivalent intents for new helpers in different
// files produce high cosine similarity. When intent is empty, file and
// entityKey are used as a structural fallback.
func EncodeIntentTQ(intent string, file string, entityKey string) ([]byte, error) {
	ctx := context.Background()
	emb := tqindex.NewStructuralEmbedder()
	codec := tqindex.DefaultCodec()

	trimmedIntent := strings.TrimSpace(intent)
	var vec []float32
	var err error

	if trimmedIntent != "" {
		vec, err = emb.EmbedQuery(ctx, trimmedIntent)
		if err != nil {
			return nil, fmt.Errorf("intent radar: embed intent: %w", err)
		}
	}

	if !hasNonZeroNorm(vec) {
		symName := extractEntitySymbolName(entityKey)
		if symName == "" && strings.TrimSpace(file) == "" && strings.TrimSpace(entityKey) == "" {
			return nil, fmt.Errorf("intent radar: empty intent, file, and entity key")
		}
		vec, err = emb.EmbedChunk(ctx, tqindex.ChunkInput{
			Path:        strings.TrimSpace(file),
			IdentityKey: strings.TrimSpace(entityKey),
			Name:        symName,
		})
		if err != nil {
			return nil, fmt.Errorf("intent radar: embed fallback chunk: %w", err)
		}
		if !hasNonZeroNorm(vec) {
			return nil, fmt.Errorf("intent radar: input produced zero-norm vector")
		}
	}

	qx := codec.Matryoshka.Quantize(vec)
	wire := codec.Matryoshka.Encode(qx)
	return wire, nil
}

// ScanIntentCollisions compares newIntentTQ against every active claim held by
// OTHER agents using tqindex.DefaultCodec().Matryoshka and returns all
// collisions meeting or exceeding threshold (defaulting to 0.80 when <= 0),
// ranked highest cosine similarity first.
func ScanIntentCollisions(newIntentTQ []byte, selfAgentID string, activeClaims []ClaimInfo, threshold float32) ([]IntentCollision, error) {
	collisions, _, err := scanIntentCollisionsWithMax(newIntentTQ, selfAgentID, activeClaims, threshold)
	return collisions, err
}

// scanIntentCollisionsWithMax decodes newIntentTQ and each peer claim once,
// returning both ranked collisions meeting threshold and the maximum non-negative
// cosine similarity observed across all other agents' active claims.
func scanIntentCollisionsWithMax(newIntentTQ []byte, selfAgentID string, activeClaims []ClaimInfo, threshold float32) ([]IntentCollision, float32, error) {
	if len(newIntentTQ) == 0 {
		return nil, 0, nil
	}
	if threshold <= 0 {
		threshold = DefaultIntentCollisionThreshold
	}

	codec := tqindex.DefaultCodec()
	newQX, err := codec.Matryoshka.Decode(newIntentTQ)
	if err != nil {
		return nil, 0, fmt.Errorf("intent radar: decode new intent_tq: %w", err)
	}

	queryVec := codec.Matryoshka.Dequantize(newQX)
	if !normalizeFloat32L2(queryVec) {
		return nil, 0, fmt.Errorf("intent radar: new intent_tq decodes to non-finite or zero vector")
	}
	mpq := codec.Matryoshka.PrepareQuery(queryVec)

	var (
		collisions []IntentCollision
		maxSim     float32
	)
	for _, cl := range activeClaims {
		if cl.Agent == "" {
			continue
		}
		if selfAgentID != "" && cl.Agent == selfAgentID {
			continue
		}

		otherTQ := cl.IntentTQ
		if len(otherTQ) == 0 {
			if strings.TrimSpace(cl.Intent) == "" {
				continue
			}
			encoded, encErr := EncodeIntentTQ(cl.Intent, cl.File, cl.EntityKey)
			if encErr != nil || len(encoded) == 0 {
				continue
			}
			otherTQ = encoded
		}

		otherQX, decErr := codec.Matryoshka.Decode(otherTQ)
		if decErr != nil {
			continue
		}

		sim := clampCosineSim(codec.Matryoshka.InnerProductPrepared(otherQX, mpq))
		if sim > maxSim {
			maxSim = sim
		}
		if sim >= threshold {
			collisions = append(collisions, IntentCollision{
				OtherAgentID:   cl.Agent,
				OtherAgentName: cl.AgentName,
				OtherEntityKey: cl.EntityKey,
				OtherFile:      cl.File,
				OtherIntent:    cl.Intent,
				CosineSim:      sim,
			})
		}
	}

	sort.SliceStable(collisions, func(i, j int) bool {
		if collisions[i].CosineSim != collisions[j].CosineSim {
			return collisions[i].CosineSim > collisions[j].CosineSim
		}
		if collisions[i].OtherAgentID != collisions[j].OtherAgentID {
			return collisions[i].OtherAgentID < collisions[j].OtherAgentID
		}
		if collisions[i].OtherFile != collisions[j].OtherFile {
			return collisions[i].OtherFile < collisions[j].OtherFile
		}
		return collisions[i].OtherEntityKey < collisions[j].OtherEntityKey
	})

	return collisions, maxSim, nil
}

// maxIntentSimilarity returns the highest non-negative cosine similarity
// between newIntentTQ and any active claim held by another agent.
func maxIntentSimilarity(newIntentTQ []byte, selfAgentID string, activeClaims []ClaimInfo) float32 {
	if len(newIntentTQ) == 0 || len(activeClaims) == 0 {
		return 0
	}
	_, maxSim, err := scanIntentCollisionsWithMax(newIntentTQ, selfAgentID, activeClaims, 2.0)
	if err != nil {
		return 0
	}
	return maxSim
}

func hasNonZeroNorm(vec []float32) bool {
	var sum float64
	for _, v := range vec {
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return false
		}
		sum += f * f
	}
	return !math.IsNaN(sum) && !math.IsInf(sum, 0) && sum > 1e-12
}

// normalizeFloat32L2 normalizes vec in place to unit L2 norm.
// Returns false if vec contains any NaN/Inf element or has near-zero norm.
func normalizeFloat32L2(vec []float32) bool {
	var sum float64
	for _, v := range vec {
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return false
		}
		sum += f * f
	}
	if math.IsNaN(sum) || math.IsInf(sum, 0) || sum <= 1e-18 {
		return false
	}
	inv := float32(1.0 / math.Sqrt(sum))
	for i := range vec {
		vec[i] *= inv
	}
	return true
}

func clampCosineSim(sim float32) float32 {
	f := float64(sim)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	if sim > 1.0 {
		return 1.0
	}
	if sim < -1.0 {
		return -1.0
	}
	return sim
}
