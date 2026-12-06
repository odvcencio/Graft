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
	if len(newIntentTQ) == 0 {
		return nil, nil
	}
	if threshold <= 0 {
		threshold = DefaultIntentCollisionThreshold
	}

	codec := tqindex.DefaultCodec()
	newQX, err := codec.Matryoshka.Decode(newIntentTQ)
	if err != nil {
		return nil, fmt.Errorf("intent radar: decode new intent_tq: %w", err)
	}

	queryVec := codec.Matryoshka.Dequantize(newQX)
	normalizeFloat32L2(queryVec)
	mpq := codec.Matryoshka.PrepareQuery(queryVec)

	var collisions []IntentCollision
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

	return collisions, nil
}

// maxIntentSimilarity returns the highest non-negative cosine similarity
// between newIntentTQ and any active claim held by another agent.
func maxIntentSimilarity(newIntentTQ []byte, selfAgentID string, activeClaims []ClaimInfo) float32 {
	if len(newIntentTQ) == 0 || len(activeClaims) == 0 {
		return 0
	}
	codec := tqindex.DefaultCodec()
	newQX, err := codec.Matryoshka.Decode(newIntentTQ)
	if err != nil {
		return 0
	}
	queryVec := codec.Matryoshka.Dequantize(newQX)
	normalizeFloat32L2(queryVec)
	mpq := codec.Matryoshka.PrepareQuery(queryVec)

	var maxSim float32
	for _, cl := range activeClaims {
		if cl.Agent == "" || (selfAgentID != "" && cl.Agent == selfAgentID) {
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
	}
	return maxSim
}

func maxIntentCollisionScore(collisions []IntentCollision) float32 {
	var best float32
	for _, c := range collisions {
		if c.CosineSim > best {
			best = c.CosineSim
		}
	}
	return best
}

func hasNonZeroNorm(vec []float32) bool {
	var sum float64
	for _, v := range vec {
		sum += float64(v) * float64(v)
	}
	return sum > 1e-12
}

func normalizeFloat32L2(vec []float32) {
	var sum float64
	for _, v := range vec {
		sum += float64(v) * float64(v)
	}
	if sum <= 1e-18 {
		return
	}
	inv := float32(1.0 / math.Sqrt(sum))
	for i := range vec {
		vec[i] *= inv
	}
}

func clampCosineSim(sim float32) float32 {
	if sim > 1.0 {
		return 1.0
	}
	if sim < -1.0 {
		return -1.0
	}
	return sim
}
