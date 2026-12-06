package repo

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/odvcencio/graft/pkg/entity"
	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/tqindex"
)

type entityLocator struct {
	Path string
	Key  string
}

type trackedEntity struct {
	Locator       entityLocator
	Name          string
	Kind          entity.EntityKind
	DeclKind      string
	Receiver      string
	Signature     string
	SignatureHash string
	SkeletonHash  string
	BodyHash      string
	Body          string
	BodyLen       int
	BodyLines     int
	vec           []float32
}

type commitEntityCache struct {
	entries       map[string]TreeFileEntry
	loadedPaths   map[string]bool
	pathExists    map[string]bool
	entitiesByRel map[string][]trackedEntity
}

func newCommitEntityCache(entries map[string]TreeFileEntry) *commitEntityCache {
	return &commitEntityCache{
		entries:       entries,
		loadedPaths:   make(map[string]bool),
		pathExists:    make(map[string]bool),
		entitiesByRel: make(map[string][]trackedEntity),
	}
}

type entityExtractionError struct {
	commitHash object.Hash
	relPath    string
	cause      error
}

func (e *entityExtractionError) Error() string {
	return fmt.Sprintf("extract entities from %q at commit %s: %v", e.relPath, e.commitHash, e.cause)
}

func (e *entityExtractionError) Unwrap() error {
	return e.cause
}

func isEntityExtractionError(err error) bool {
	var extractionErr *entityExtractionError
	return errors.As(err, &extractionErr)
}

func (r *Repo) entitiesAtPath(cache *commitEntityCache, commitHash object.Hash, relPath string) ([]trackedEntity, bool, error) {
	if cache.loadedPaths[relPath] {
		return cache.entitiesByRel[relPath], cache.pathExists[relPath], nil
	}

	cache.loadedPaths[relPath] = true

	entry, ok := cache.entries[relPath]
	if !ok {
		cache.pathExists[relPath] = false
		return nil, false, nil
	}
	cache.pathExists[relPath] = true

	var el *entity.EntityList
	if persisted, ok, err := r.ReadPersistedEntityList(entry); err == nil && ok {
		el = persisted
	} else {
		blob, err := r.Store.ReadBlob(entry.BlobHash)
		if err != nil {
			return nil, true, fmt.Errorf("read blob %s (%s): %w", entry.BlobHash, relPath, err)
		}

		extracted, err := entity.Extract(relPath, blob.Data)
		if err != nil {
			return nil, true, &entityExtractionError{
				commitHash: commitHash,
				relPath:    relPath,
				cause:      err,
			}
		}
		el = extracted
	}

	el = entity.CollapseSubChunks(el, nil)
	entities := make([]trackedEntity, 0, len(el.Entities))
	for i := range el.Entities {
		ent := el.Entities[i]
		if ent.IsSubChunk() {
			continue
		}
		entities = append(entities, trackedEntity{
			Locator: entityLocator{
				Path: relPath,
				Key:  ent.IdentityKey(),
			},
			Name:          ent.Name,
			Kind:          ent.Kind,
			DeclKind:      ent.DeclKind,
			Receiver:      ent.Receiver,
			Signature:     ent.Signature,
			SignatureHash: ent.SignatureHash,
			SkeletonHash:  ent.SkeletonHash,
			BodyHash:      ent.BodyHash,
			Body:          string(ent.Body),
			BodyLen:       len(strings.TrimSpace(string(ent.Body))),
			BodyLines:     strings.Count(string(ent.Body), "\n") + 1,
		})
	}

	cache.entitiesByRel[relPath] = entities
	return entities, true, nil
}

func (r *Repo) findEntityByLocator(cache *commitEntityCache, commitHash object.Hash, locator entityLocator) (*trackedEntity, bool, error) {
	entities, pathExists, err := r.entitiesAtPath(cache, commitHash, locator.Path)
	if err != nil {
		return nil, false, err
	}
	if !pathExists {
		return nil, false, nil
	}

	for i := range entities {
		if entities[i].Locator.Key == locator.Key {
			match := entities[i]
			return &match, true, nil
		}
	}
	return nil, false, nil
}

func (r *Repo) resolveParentEntity(current *trackedEntity, parentHash object.Hash, parentCache *commitEntityCache, changedPaths []string, currentCache ...*commitEntityCache) (*trackedEntity, bool, error) {
	if current == nil {
		return nil, false, nil
	}

	exact, inParent, err := r.findEntityByLocator(parentCache, parentHash, current.Locator)
	if err != nil {
		return nil, false, err
	}
	if inParent {
		return exact, true, nil
	}

	if current.Kind != entity.KindDeclaration {
		return nil, false, nil
	}

	var curCache *commitEntityCache
	if len(currentCache) > 0 {
		curCache = currentCache[0]
	}
	collectChildLocators := func(paths []string) map[entityLocator]bool {
		if curCache == nil {
			return nil
		}
		out := make(map[entityLocator]bool)
		for _, p := range paths {
			ents, exists, lErr := r.entitiesAtPath(curCache, "", p)
			if lErr != nil || !exists {
				continue
			}
			for i := range ents {
				out[ents[i].Locator] = true
			}
		}
		return out
	}

	samePathEntities, samePathExists, err := r.entitiesAtPath(parentCache, parentHash, current.Locator.Path)
	if err != nil {
		return nil, false, err
	}
	if samePathExists {
		if match, ok := uniqueBodyContinuityMatch(samePathEntities, current); ok {
			return match, true, nil
		}
		if match, ok := uniqueSkeletonContinuityMatch(samePathEntities, current); ok {
			return match, true, nil
		}
		if match, ok := uniqueSignatureContinuityMatch(samePathEntities, current); ok {
			return match, true, nil
		}
		exclude := collectChildLocators([]string{current.Locator.Path})
		if match, ok := uniqueSemanticContinuityMatch(samePathEntities, current, exclude); ok {
			return match, true, nil
		}
	}

	if len(changedPaths) == 0 {
		return nil, false, nil
	}

	currentExt := strings.ToLower(filepath.Ext(current.Locator.Path))
	candidatePaths := make([]string, 0, len(changedPaths))
	for _, changedPath := range changedPaths {
		if changedPath == current.Locator.Path {
			continue
		}
		entry, exists := parentCache.entries[changedPath]
		if !exists {
			continue
		}
		if entry.EntityListHash == "" {
			continue
		}
		if currentExt != "" && !strings.EqualFold(filepath.Ext(changedPath), currentExt) {
			continue
		}
		candidatePaths = append(candidatePaths, changedPath)
	}
	sort.Strings(candidatePaths)

	candidates := make([]trackedEntity, 0)
	for _, p := range candidatePaths {
		pathEntities, _, err := r.entitiesAtPath(parentCache, parentHash, p)
		if err != nil {
			return nil, false, err
		}
		candidates = append(candidates, pathEntities...)
	}

	if match, ok := uniqueBodyContinuityMatch(candidates, current); ok {
		return match, true, nil
	}
	if match, ok := uniqueSkeletonContinuityMatch(candidates, current); ok {
		return match, true, nil
	}
	if match, ok := uniqueSignatureContinuityMatch(candidates, current); ok {
		return match, true, nil
	}
	excludeCross := collectChildLocators(candidatePaths)
	if match, ok := uniqueSemanticContinuityMatch(candidates, current, excludeCross); ok {
		return match, true, nil
	}

	return nil, false, nil
}

const (
	semanticContinuityMinCosine float32 = 0.82
	semanticContinuityMinMargin float32 = 0.05
)

func (t *trackedEntity) semanticVec(ctx context.Context, emb tqindex.Embedder) ([]float32, error) {
	if len(t.vec) > 0 {
		return t.vec, nil
	}
	// Embed with Path="" so shared directory/file names never inflate cosine similarity.
	v, err := emb.EmbedChunk(ctx, tqindex.ChunkInput{
		IdentityKey: t.Locator.Key,
		Name:        t.Name,
		DeclKind:    t.DeclKind,
		Signature:   t.Signature,
		Body:        t.Body,
	})
	if err != nil {
		return nil, err
	}
	t.vec = v
	return v, nil
}

func uniqueSemanticContinuityMatch(candidates []trackedEntity, current *trackedEntity, excludeLocators map[entityLocator]bool) (*trackedEntity, bool) {
	if current == nil || len(candidates) == 0 || current.Body == "" {
		return nil, false
	}
	// Guard against false-positive semantic matches on trivial boilerplate functions.
	if current.BodyLen < 64 && current.BodyLines < 3 {
		return nil, false
	}
	emb := tqindex.NewStructuralEmbedder()
	ctx := context.Background()
	curVec, err := current.semanticVec(ctx, emb)
	if err != nil {
		return nil, false
	}

	bestIdx := -1
	bestCos := float32(-1)
	secondCos := float32(-1)
	for i := range candidates {
		cand := &candidates[i]
		if !declarationContinuityComparable(*cand, current) || cand.Body == "" {
			continue
		}
		if cand.BodyLen < 64 && cand.BodyLines < 3 {
			continue
		}
		if excludeLocators != nil && excludeLocators[cand.Locator] {
			continue
		}
		candVec, err := cand.semanticVec(ctx, emb)
		if err != nil {
			continue
		}
		_, cos := tqindex.ComputeDrift(curVec, candVec)
		if cos > bestCos {
			secondCos = bestCos
			bestCos = cos
			bestIdx = i
		} else if cos > secondCos {
			secondCos = cos
		}
	}
	if bestIdx < 0 || bestCos < semanticContinuityMinCosine {
		return nil, false
	}
	if secondCos >= semanticContinuityMinCosine && bestCos-secondCos < semanticContinuityMinMargin {
		return nil, false
	}
	match := candidates[bestIdx]
	return &match, true
}

func uniqueBodyContinuityMatch(candidates []trackedEntity, current *trackedEntity) (*trackedEntity, bool) {
	if current == nil || current.BodyHash == "" {
		return nil, false
	}

	var match *trackedEntity
	for i := range candidates {
		candidate := candidates[i]
		if !declarationContinuityComparable(candidate, current) {
			continue
		}
		if candidate.BodyHash != current.BodyHash {
			continue
		}
		if match != nil {
			return nil, false
		}
		candidateCopy := candidate
		match = &candidateCopy
	}
	if match == nil {
		return nil, false
	}
	return match, true
}

func uniqueSkeletonContinuityMatch(candidates []trackedEntity, current *trackedEntity) (*trackedEntity, bool) {
	if current == nil || current.SkeletonHash == "" {
		return nil, false
	}
	// Guard against false-positive skeleton collisions on tiny boilerplate
	// getters or single-field structs.
	if current.BodyLen < 64 && current.BodyLines < 3 {
		return nil, false
	}

	var match *trackedEntity
	for i := range candidates {
		candidate := candidates[i]
		if !declarationContinuityComparable(candidate, current) {
			continue
		}
		if candidate.BodyLen < 64 && candidate.BodyLines < 3 {
			continue
		}
		if candidate.SkeletonHash == "" || candidate.SkeletonHash != current.SkeletonHash {
			continue
		}
		if match != nil {
			return nil, false
		}
		candidateCopy := candidate
		match = &candidateCopy
	}
	if match == nil {
		return nil, false
	}
	return match, true
}

func uniqueSignatureContinuityMatch(candidates []trackedEntity, current *trackedEntity) (*trackedEntity, bool) {
	if current == nil {
		return nil, false
	}

	targetSig := normalizeContinuityText(current.Signature)
	if targetSig == "" {
		return nil, false
	}

	var match *trackedEntity
	for i := range candidates {
		candidate := candidates[i]
		if !declarationContinuityComparable(candidate, current) {
			continue
		}
		if normalizeContinuityText(candidate.Signature) != targetSig {
			continue
		}
		if match != nil {
			return nil, false
		}
		candidateCopy := candidate
		match = &candidateCopy
	}
	if match == nil {
		return nil, false
	}
	return match, true
}

func declarationContinuityComparable(candidate trackedEntity, current *trackedEntity) bool {
	if current == nil {
		return false
	}
	if candidate.Kind != entity.KindDeclaration || current.Kind != entity.KindDeclaration {
		return false
	}
	if candidate.DeclKind != current.DeclKind {
		return false
	}
	return candidate.Receiver == current.Receiver
}

func normalizeContinuityText(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	return strings.Join(strings.Fields(trimmed), " ")
}
