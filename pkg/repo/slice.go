package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/odvcencio/gotreesitter/grammars"
	"github.com/odvcencio/graft/pkg/entity"
	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/tqindex"
)

const (
	// DefaultSliceBudgetTokens is the default approximate token budget used by
	// Repo.ReadSlice when SliceOptions.BudgetTokens is zero or negative.
	DefaultSliceBudgetTokens = 4000

	// DefaultSliceExemplarTopK is the default maximum number of semantically
	// related exemplar chunks included when IncludeExemplars is enabled.
	DefaultSliceExemplarTopK = 5

	// ChunkPatchReplace replaces an existing chunk body with NewBody.
	ChunkPatchReplace = "replace"
	// ChunkPatchDelete deletes an existing chunk from its file.
	ChunkPatchDelete = "delete"
	// ChunkPatchInsert inserts NewBody into a file (after IdentityKey when found,
	// or appended to the file / creating a new file when IdentityKey is empty or absent).
	ChunkPatchInsert = "insert"
)

var (
	// ErrPatchConflict indicates an optimistic CAS hash mismatch during ApplyChunkPatchset.
	ErrPatchConflict = errors.New("chunk patch CAS conflict")

	// ErrPatchSyntaxError indicates a patched file failed the post-patch tree-sitter syntax gate.
	ErrPatchSyntaxError = errors.New("chunk patch syntax error")
)

// SliceOptions controls virtual chunk slice assembly in Repo.ReadSlice.
type SliceOptions struct {
	BudgetTokens     int
	IncludeExemplars bool
	ExemplarTopK     int
	Embedder         tqindex.Embedder
}

// SliceTargetChunk represents a selected writable chunk in a virtual slice.
type SliceTargetChunk struct {
	Path          string `json:"path"`
	IdentityKey   string `json:"identity_key"`
	Name          string `json:"name"`
	DeclKind      string `json:"decl_kind,omitempty"`
	Receiver      string `json:"receiver,omitempty"`
	Signature     string `json:"signature,omitempty"`
	Body          string `json:"body"`
	BodyHash      string `json:"body_hash"`
	SignatureHash string `json:"signature_hash,omitempty"`
	StartLine     int    `json:"start_line"`
	EndLine       int    `json:"end_line"`
}

// SliceContractChunk represents a read-only 1-hop dependency or caller signature
// surrounding the target chunks of a virtual slice.
type SliceContractChunk struct {
	Path          string `json:"path"`
	IdentityKey   string `json:"identity_key"`
	Name          string `json:"name"`
	DeclKind      string `json:"decl_kind,omitempty"`
	Receiver      string `json:"receiver,omitempty"`
	Signature     string `json:"signature,omitempty"`
	Relation      string `json:"relation"` // "callee" or "caller"
	SignatureHash string `json:"signature_hash,omitempty"`
	StartLine     int    `json:"start_line"`
	EndLine       int    `json:"end_line"`
}

// SliceExemplarChunk represents a semantically related chunk retrieved from the
// repository's TurboQuant GTQV vector index.
type SliceExemplarChunk struct {
	ChunkHash   object.Hash `json:"chunk_hash"`
	Path        string      `json:"path"`
	IdentityKey string      `json:"identity_key"`
	DeclKind    string      `json:"decl_kind,omitempty"`
	Signature   string      `json:"signature,omitempty"`
	Score       float32     `json:"score"`
}

// ChunkSlice is a self-contained, token-budgeted virtual slice assembled purely
// from a repository tree object without touching the working directory.
type ChunkSlice struct {
	BaseTree     object.Hash          `json:"base_tree"`
	Selectors    []string             `json:"selectors"`
	Targets      []SliceTargetChunk   `json:"targets"`
	Contracts    []SliceContractChunk `json:"contracts"`
	Exemplars    []SliceExemplarChunk `json:"exemplars,omitempty"`
	BudgetTokens int                  `json:"budget_tokens"`
	UsedTokens   int                  `json:"used_tokens"`
	Truncated    bool                 `json:"truncated,omitempty"`
}

// ChunkPatch describes one atomic chunk-level mutation in ApplyChunkPatchset.
type ChunkPatch struct {
	Path                  string `json:"path"`
	IdentityKey           string `json:"identity_key"`
	ExpectedBodyHash      string `json:"expected_body_hash,omitempty"`
	ExpectedSignatureHash string `json:"expected_signature_hash,omitempty"`
	Action                string `json:"action"` // "replace", "delete", "insert"
	NewBody               string `json:"new_body,omitempty"`
	AllowSyntaxErrors     bool   `json:"allow_syntax_errors,omitempty"`
}

// ChunkPatchConflictError reports a structured optimistic CAS mismatch.
type ChunkPatchConflictError struct {
	Path                  string `json:"path"`
	IdentityKey           string `json:"identity_key"`
	Field                 string `json:"field"` // "body_hash" or "signature_hash"
	ExpectedHash          string `json:"expected_hash"`
	ActualHash            string `json:"actual_hash"`
	ExpectedBodyHash      string `json:"expected_body_hash,omitempty"`
	ActualBodyHash        string `json:"actual_body_hash,omitempty"`
	ExpectedSignatureHash string `json:"expected_signature_hash,omitempty"`
	ActualSignatureHash   string `json:"actual_signature_hash,omitempty"`
}

func (e *ChunkPatchConflictError) Error() string {
	return fmt.Sprintf("chunk patch CAS conflict on %s::%s (%s): expected %q, actual %q",
		e.Path, e.IdentityKey, e.Field, e.ExpectedHash, e.ActualHash)
}

func (e *ChunkPatchConflictError) Unwrap() error {
	return ErrPatchConflict
}

// ChunkPatchSyntaxError reports a post-patch syntax gate rejection.
type ChunkPatchSyntaxError struct {
	Path        string   `json:"path"`
	Diagnostics []string `json:"diagnostics,omitempty"`
}

func (e *ChunkPatchSyntaxError) Error() string {
	if len(e.Diagnostics) > 0 {
		return fmt.Sprintf("chunk patch syntax error in %s: %s", e.Path, strings.Join(e.Diagnostics, "; "))
	}
	return fmt.Sprintf("chunk patch syntax error in %s: tree-sitter reported parse errors", e.Path)
}

func (e *ChunkPatchSyntaxError) Unwrap() error {
	return ErrPatchSyntaxError
}

// SignatureChangeDetail describes a declaration signature change introduced by
// a chunk patchset.
type SignatureChangeDetail struct {
	Path             string `json:"path"`
	IdentityKey      string `json:"identity_key"`
	Name             string `json:"name"`
	ChangeType       string `json:"change_type"` // "modified", "added", "removed"
	OldSignature     string `json:"old_signature,omitempty"`
	NewSignature     string `json:"new_signature,omitempty"`
	OldSignatureHash string `json:"old_signature_hash,omitempty"`
	NewSignatureHash string `json:"new_signature_hash,omitempty"`
}

// PatchsetResult is returned by Repo.ApplyChunkPatchset after writing a new
// immutable TreeObj directly into the repository object store.
type PatchsetResult struct {
	BaseTree         object.Hash             `json:"base_tree"`
	NewTreeHash      object.Hash             `json:"new_tree_hash"`
	ModifiedPaths    []string                `json:"modified_paths"`
	SignatureChanges []SignatureChangeDetail `json:"signature_changes,omitempty"`
	Diagnostics      []string                `json:"diagnostics,omitempty"`
}

// ResolveTreeHash resolves a ref name (e.g. "HEAD", "main", "HEAD~1"), a commit
// hash, or a raw tree object hash into its canonical TreeObj hash.
func (r *Repo) ResolveTreeHash(refOrTree string) (object.Hash, error) {
	spec := strings.TrimSpace(refOrTree)
	if spec == "" {
		spec = "HEAD"
	}

	if object.ValidateHash(spec) == nil {
		h := object.Hash(spec)
		if _, err := r.Store.ReadTree(h); err == nil {
			return h, nil
		}
		if c, err := r.Store.ReadCommit(h); err == nil {
			return c.TreeHash, nil
		}
	}

	commitHash, err := r.ResolveTreeish(spec)
	if err != nil {
		return "", fmt.Errorf("resolve tree %q: %w", spec, err)
	}
	commitObj, err := r.Store.ReadCommit(commitHash)
	if err != nil {
		return "", fmt.Errorf("read commit %s for %q: %w", commitHash, spec, err)
	}
	return commitObj.TreeHash, nil
}

// ReadSlice assembles a virtual chunk slice purely from baseTree in the object
// store (zero working-tree disk checkout). Selectors may be:
//   - "<path>::<identityKey>" (exact entity or sub-chunk key)
//   - "<path>::<entityName>" (declaration name or Receiver.Name)
//   - "<path>" (all declarations in the file)
func (r *Repo) ReadSlice(ctx context.Context, baseTree object.Hash, selectors []string, opts SliceOptions) (*ChunkSlice, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	baseTree = object.Hash(strings.TrimSpace(string(baseTree)))
	if baseTree == "" {
		return nil, fmt.Errorf("read slice: baseTree is required")
	}
	if len(selectors) == 0 {
		return nil, fmt.Errorf("read slice: at least one selector is required")
	}

	budgetTokens := opts.BudgetTokens
	if budgetTokens <= 0 {
		budgetTokens = DefaultSliceBudgetTokens
	}
	exemplarTopK := opts.ExemplarTopK
	if exemplarTopK <= 0 {
		exemplarTopK = DefaultSliceExemplarTopK
	}

	entries, err := r.FlattenTree(baseTree)
	if err != nil {
		return nil, fmt.Errorf("read slice: flatten tree %s: %w", baseTree, err)
	}
	entryByPath := indexByPath(entries)

	type loadedFile struct {
		el        *entity.EntityList
		collapsed *entity.EntityList
		src       []byte
	}
	fileCache := make(map[string]*loadedFile)
	loadFile := func(relPath string) (*loadedFile, error) {
		if lf, ok := fileCache[relPath]; ok {
			return lf, nil
		}
		entry, ok := entryByPath[relPath]
		if !ok {
			return nil, fmt.Errorf("read slice: path %q not found in tree %s", relPath, baseTree)
		}
		el, src, err := r.ReadOrExtractEntityList(entry)
		if err != nil {
			return nil, fmt.Errorf("read slice: load %q: %w", relPath, err)
		}
		lf := &loadedFile{
			el:        el,
			collapsed: entity.CollapseSubChunks(el, nil),
			src:       src,
		}
		fileCache[relPath] = lf
		return lf, nil
	}

	slice := &ChunkSlice{
		BaseTree:     baseTree,
		Selectors:    make([]string, 0, len(selectors)),
		Targets:      make([]SliceTargetChunk, 0, len(selectors)),
		Contracts:    make([]SliceContractChunk, 0),
		BudgetTokens: budgetTokens,
	}

	seenTargets := make(map[string]struct{})
	targetPaths := make(map[string]struct{})
	targetNames := make(map[string]struct{})
	targetKeysByPath := make(map[string]map[string]struct{})

	addTarget := func(relPath string, ent *entity.Entity) {
		ensureEntityHashes(ent)
		key := ent.IdentityKey()
		id := relPath + "\x00" + key
		if _, dup := seenTargets[id]; dup {
			return
		}
		seenTargets[id] = struct{}{}
		targetPaths[relPath] = struct{}{}
		if ent.Name != "" {
			targetNames[ent.Name] = struct{}{}
		}
		if targetKeysByPath[relPath] == nil {
			targetKeysByPath[relPath] = make(map[string]struct{})
		}
		targetKeysByPath[relPath][key] = struct{}{}

		chunk := SliceTargetChunk{
			Path:          relPath,
			IdentityKey:   key,
			Name:          ent.Name,
			DeclKind:      ent.DeclKind,
			Receiver:      ent.Receiver,
			Signature:     ent.Signature,
			Body:          string(ent.Body),
			BodyHash:      ent.BodyHash,
			SignatureHash: ent.SignatureHash,
			StartLine:     ent.StartLine,
			EndLine:       ent.EndLine,
		}
		slice.Targets = append(slice.Targets, chunk)
		slice.UsedTokens += estimateSliceTokens(chunk.Body)
	}

	for _, rawSel := range selectors {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sel := strings.TrimSpace(rawSel)
		if sel == "" {
			return nil, fmt.Errorf("read slice: empty selector")
		}
		slice.Selectors = append(slice.Selectors, sel)

		if rawPath, entitySpec, hasSep := strings.Cut(sel, "::"); hasSep {
			cleanPath, err := validateSlicePath(strings.TrimSpace(rawPath))
			if err != nil {
				return nil, fmt.Errorf("read slice: invalid path in selector %q: %w", sel, err)
			}
			entitySpec = strings.TrimSpace(entitySpec)
			if entitySpec == "" {
				return nil, fmt.Errorf("read slice: empty entity selector in %q", sel)
			}
			lf, err := loadFile(cleanPath)
			if err != nil {
				return nil, err
			}
			matched := resolveSliceSelectorEntities(lf.el, lf.collapsed, entitySpec)
			if len(matched) == 0 {
				return nil, fmt.Errorf("%w: %s", ErrEntityNotFound, sel)
			}
			for i := range matched {
				addTarget(cleanPath, &matched[i])
			}
			continue
		}

		// File-level selector: include all top-level declarations in the file.
		cleanPath, err := validateSlicePath(sel)
		if err != nil {
			return nil, fmt.Errorf("read slice: invalid path selector %q: %w", sel, err)
		}
		lf, err := loadFile(cleanPath)
		if err != nil {
			return nil, err
		}
		for i := range lf.collapsed.Entities {
			ent := &lf.collapsed.Entities[i]
			if ent.Kind == entity.KindDeclaration && ent.ParentKey == "" {
				addTarget(cleanPath, ent)
			}
		}
	}

	// Build 1-hop read-only contract signatures (callees + callers) purely from baseTree.
	if len(slice.Targets) > 0 {
		// Step 1: Extract outgoing call references from target files.
		type calleeQuery struct {
			name     string
			receiver string
		}
		calleeQueries := make(map[string][]calleeQuery) // calleeName -> queries
		for relPath := range targetPaths {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			lf := fileCache[relPath]
			if lf == nil || len(lf.src) == 0 {
				continue
			}
			facts, fErr := entity.ExtractWithFacts(relPath, lf.src, entity.ExtractOptions{})
			if fErr != nil || facts == nil {
				continue
			}
			targetKeys := targetKeysByPath[relPath]
			for _, ref := range facts.References {
				if ref.Callee == "" {
					continue
				}
				if !refBelongsToTargets(ref.FromEntity, targetKeys) {
					continue
				}
				calleeQueries[ref.Callee] = append(calleeQueries[ref.Callee], calleeQuery{
					name:     ref.Callee,
					receiver: ref.Receiver,
				})
			}
		}

		// Step 2: Scan tree code files in object store for matching callee definitions
		// and 1-hop callers of any target symbol.
		type contractCandidate struct {
			chunk    SliceContractChunk
			priority int // 0 = callee (higher priority), 1 = caller
		}
		candidateByID := make(map[string]contractCandidate)
		addCandidate := func(relPath string, ent *entity.Entity, relation string, priority int) {
			ensureEntityHashes(ent)
			key := ent.IdentityKey()
			id := relPath + "\x00" + key
			if _, isTarget := seenTargets[id]; isTarget {
				return
			}
			if existing, ok := candidateByID[id]; ok && existing.priority <= priority {
				return
			}
			sig := strings.TrimSpace(ent.Signature)
			if sig == "" {
				sig = firstLine(string(ent.Body))
			}
			candidateByID[id] = contractCandidate{
				priority: priority,
				chunk: SliceContractChunk{
					Path:          relPath,
					IdentityKey:   key,
					Name:          ent.Name,
					DeclKind:      ent.DeclKind,
					Receiver:      ent.Receiver,
					Signature:     sig,
					Relation:      relation,
					SignatureHash: ent.SignatureHash,
					StartLine:     ent.StartLine,
					EndLine:       ent.EndLine,
				},
			}
		}

		// Prepare byte needles for fast caller pre-filtering before invoking ExtractWithFacts.
		targetNeedles := make([][]byte, 0, len(targetNames))
		for name := range targetNames {
			if name != "" {
				targetNeedles = append(targetNeedles, []byte(name))
			}
		}

		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if entry.BlobHash == "" || entry.Mode == object.TreeModeModule || isSidecarPath(entry.Path) {
				continue
			}
			langEntry := grammars.DetectLanguage(entry.Path)
			if langEntry == nil || entity.IsDataFormat(langEntry.Name) {
				continue
			}

			lf, lErr := loadFile(entry.Path)
			if lErr != nil || lf == nil || lf.collapsed == nil {
				continue
			}

			// Match callee definitions in this file.
			if len(calleeQueries) > 0 {
				for i := range lf.collapsed.Entities {
					ent := &lf.collapsed.Entities[i]
					if ent.Kind != entity.KindDeclaration || ent.ParentKey != "" || ent.Name == "" {
						continue
					}
					queries, ok := calleeQueries[ent.Name]
					if !ok {
						continue
					}
					matched := false
					for _, q := range queries {
						if q.receiver == "" || receiverMatchesCalleeQuery(ent.Receiver, entry.Path, q.receiver) {
							matched = true
							break
						}
					}
					if matched {
						addCandidate(entry.Path, ent, "callee", 0)
					}
				}
			}

			// Fast byte pre-filter for callers referencing any target symbol name.
			if len(targetNeedles) > 0 && len(lf.src) > 0 && containsAnyNeedle(lf.src, targetNeedles) {
				facts, fErr := entity.ExtractWithFacts(entry.Path, lf.src, entity.ExtractOptions{})
				if fErr != nil || facts == nil || len(facts.References) == 0 {
					continue
				}
				declByKey := make(map[string]*entity.Entity, len(lf.collapsed.Entities))
				for i := range lf.collapsed.Entities {
					ent := &lf.collapsed.Entities[i]
					if ent.Kind == entity.KindDeclaration && ent.ParentKey == "" {
						declByKey[ent.IdentityKey()] = ent
					}
				}
				for _, ref := range facts.References {
					if _, isTargetName := targetNames[ref.Callee]; !isTargetName {
						continue
					}
					parentKey := stripSubChunkKey(ref.FromEntity)
					if callerEnt, ok := declByKey[parentKey]; ok {
						addCandidate(entry.Path, callerEnt, "caller", 1)
					}
				}
			}
		}

		candidates := make([]contractCandidate, 0, len(candidateByID))
		for _, c := range candidateByID {
			candidates = append(candidates, c)
		}
		sort.Slice(candidates, func(i, j int) bool {
			if candidates[i].priority != candidates[j].priority {
				return candidates[i].priority < candidates[j].priority
			}
			if candidates[i].chunk.Path != candidates[j].chunk.Path {
				return candidates[i].chunk.Path < candidates[j].chunk.Path
			}
			if candidates[i].chunk.StartLine != candidates[j].chunk.StartLine {
				return candidates[i].chunk.StartLine < candidates[j].chunk.StartLine
			}
			return candidates[i].chunk.IdentityKey < candidates[j].chunk.IdentityKey
		})

		for _, c := range candidates {
			cost := estimateSliceTokens(c.chunk.Signature)
			if slice.UsedTokens+cost <= budgetTokens {
				slice.Contracts = append(slice.Contracts, c.chunk)
				slice.UsedTokens += cost
			} else {
				slice.Truncated = true
			}
		}
	}

	// Optional semantic exemplars via GTQV vector index if vectors exist.
	if opts.IncludeExemplars && len(slice.Targets) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if idx, err := r.OpenVectorIndex(); err == nil && idx != nil && idx.Len() > 0 {
			emb := opts.Embedder
			if emb == nil {
				emb = tqindex.NewStructuralEmbedder()
			}
			query := buildSliceExemplarQuery(slice.Targets)
			if query != "" {
				// Restrict exemplar candidates to chunks present in baseTree when available.
				allowed := make(map[object.Hash]struct{})
				for _, entry := range entries {
					if entry.BlobHash == "" || entry.Mode == object.TreeModeModule || isSidecarPath(entry.Path) {
						continue
					}
					el, hashes, lErr := r.loadEntitiesAndChunkHashes(entry)
					if lErr != nil || el == nil {
						continue
					}
					for i := range el.Entities {
						if el.Entities[i].Kind == entity.KindDeclaration && i < len(hashes) && hashes[i] != "" {
							allowed[hashes[i]] = struct{}{}
						}
					}
				}
				searchOpts := tqindex.SearchOptions{
					TopK: exemplarTopK + len(slice.Targets),
				}
				if len(allowed) > 0 {
					searchOpts.Allowed = allowed
				}
				if hits, sErr := idx.Search(ctx, query, emb, searchOpts); sErr == nil {
					for _, hit := range hits {
						if len(slice.Exemplars) >= exemplarTopK {
							break
						}
						id := hit.Path + "\x00" + hit.IdentityKey
						if _, isTarget := seenTargets[id]; isTarget {
							continue
						}
						cost := estimateSliceTokens(hit.Signature + " " + hit.Path)
						if slice.UsedTokens+cost > budgetTokens {
							slice.Truncated = true
							continue
						}
						slice.Exemplars = append(slice.Exemplars, SliceExemplarChunk{
							ChunkHash:   hit.ChunkHash,
							Path:        hit.Path,
							IdentityKey: hit.IdentityKey,
							DeclKind:    hit.DeclKind,
							Signature:   hit.Signature,
							Score:       hit.Score,
						})
						slice.UsedTokens += cost
					}
				}
			}
		}
	}

	return slice, nil
}

// ApplyChunkPatchset applies a batch of chunk-level patches purely against
// baseTree in the object store, returning a brand-new immutable TreeObj hash.
// Working directory files and .graft/index are never modified.
func (r *Repo) ApplyChunkPatchset(baseTree object.Hash, patches []ChunkPatch) (*PatchsetResult, error) {
	baseTree = object.Hash(strings.TrimSpace(string(baseTree)))
	if baseTree == "" {
		return nil, fmt.Errorf("apply chunk patchset: baseTree is required")
	}
	if _, err := r.Store.ReadTree(baseTree); err != nil {
		return nil, fmt.Errorf("apply chunk patchset: read base tree %s: %w", baseTree, err)
	}
	if len(patches) == 0 {
		return &PatchsetResult{
			BaseTree:      baseTree,
			NewTreeHash:   baseTree,
			ModifiedPaths: []string{},
		}, nil
	}

	// Validate and group patches by normalized path while preserving per-file order.
	patchesByPath := make(map[string][]ChunkPatch)
	modifiedPaths := make([]string, 0)
	for i, p := range patches {
		cleanPath, err := validateSlicePath(strings.TrimSpace(p.Path))
		if err != nil {
			return nil, fmt.Errorf("apply chunk patchset: patch[%d] invalid path %q: %w", i, p.Path, err)
		}
		action := strings.ToLower(strings.TrimSpace(p.Action))
		switch action {
		case ChunkPatchReplace:
			if strings.TrimSpace(p.IdentityKey) == "" {
				return nil, fmt.Errorf("apply chunk patchset: patch[%d] replace requires identity_key", i)
			}
			if p.NewBody == "" {
				return nil, fmt.Errorf("apply chunk patchset: patch[%d] replace requires new_body", i)
			}
		case ChunkPatchDelete:
			if strings.TrimSpace(p.IdentityKey) == "" {
				return nil, fmt.Errorf("apply chunk patchset: patch[%d] delete requires identity_key", i)
			}
		case ChunkPatchInsert:
			if p.NewBody == "" {
				return nil, fmt.Errorf("apply chunk patchset: patch[%d] insert requires new_body", i)
			}
		default:
			return nil, fmt.Errorf("apply chunk patchset: patch[%d] unsupported action %q (want replace, delete, or insert)", i, p.Action)
		}
		p.Path = cleanPath
		p.Action = action
		p.IdentityKey = strings.TrimSpace(p.IdentityKey)
		if _, exists := patchesByPath[cleanPath]; !exists {
			modifiedPaths = append(modifiedPaths, cleanPath)
		}
		patchesByPath[cleanPath] = append(patchesByPath[cleanPath], p)
	}
	sort.Strings(modifiedPaths)
	if err := validateRepoPathSet(modifiedPaths); err != nil {
		return nil, fmt.Errorf("apply chunk patchset: %w", err)
	}
	for i := 0; i+1 < len(modifiedPaths); i++ {
		if strings.HasPrefix(modifiedPaths[i+1], modifiedPaths[i]+"/") {
			return nil, fmt.Errorf("apply chunk patchset: path %q conflicts with nested path %q", modifiedPaths[i], modifiedPaths[i+1])
		}
	}

	// Phase 1: In-memory patching, CAS verification, and post-patch syntax gating.
	// Nothing is written to r.Store until every modified file succeeds.
	type preparedFile struct {
		relPath   string
		mode      string
		baseEL    *entity.EntityList
		newEL     *entity.EntityList
		newSource []byte
	}
	prepared := make([]preparedFile, 0, len(modifiedPaths))
	var diagnostics []string
	var sigChanges []SignatureChangeDetail

	for _, relPath := range modifiedPaths {
		filePatches := patchesByPath[relPath]
		allowSyntaxErrors := false
		for _, p := range filePatches {
			if p.AllowSyntaxErrors {
				allowSyntaxErrors = true
				break
			}
		}

		if err := r.validateTreePathForFile(baseTree, relPath); err != nil {
			return nil, fmt.Errorf("apply chunk patchset: %w", err)
		}

		treeEntry, exists, err := r.treeEntryAtPath(baseTree, relPath)
		if err != nil {
			return nil, fmt.Errorf("apply chunk patchset: lookup %q in tree %s: %w", relPath, baseTree, err)
		}

		var (
			baseEL    *entity.EntityList
			newSource []byte
			fileMode  = object.TreeModeFile
		)

		if !exists {
			// New file creation via insert patches only.
			var buf bytes.Buffer
			for _, p := range filePatches {
				if p.ExpectedBodyHash != "" {
					return nil, &ChunkPatchConflictError{
						Path:             relPath,
						IdentityKey:      p.IdentityKey,
						Field:            "body_hash",
						ExpectedHash:     p.ExpectedBodyHash,
						ActualHash:       "",
						ExpectedBodyHash: p.ExpectedBodyHash,
						ActualBodyHash:   "",
					}
				}
				if p.ExpectedSignatureHash != "" {
					return nil, &ChunkPatchConflictError{
						Path:                  relPath,
						IdentityKey:           p.IdentityKey,
						Field:                 "signature_hash",
						ExpectedHash:          p.ExpectedSignatureHash,
						ActualHash:            "",
						ExpectedSignatureHash: p.ExpectedSignatureHash,
						ActualSignatureHash:   "",
					}
				}
				if p.Action != ChunkPatchInsert {
					return nil, fmt.Errorf("%w: %s::%s (file not found in base tree %s)", ErrEntityNotFound, relPath, p.IdentityKey, baseTree)
				}
				if buf.Len() > 0 && !bytes.HasSuffix(buf.Bytes(), []byte("\n")) {
					buf.WriteByte('\n')
				}
				buf.WriteString(p.NewBody)
			}
			if buf.Len() > 0 && !bytes.HasSuffix(buf.Bytes(), []byte("\n")) {
				buf.WriteByte('\n')
			}
			newSource = buf.Bytes()
			baseEL = &entity.EntityList{Path: relPath}
		} else {
			fileMode = normalizeFileMode(treeEntry.Mode)
			loadedEL, _, err := r.ReadOrExtractEntityList(TreeFileEntry{
				Path:           relPath,
				BlobHash:       treeEntry.BlobHash,
				EntityListHash: treeEntry.EntityListHash,
				Mode:           fileMode,
			})
			if err != nil {
				return nil, fmt.Errorf("apply chunk patchset: load %q: %w", relPath, err)
			}
			baseEL = loadedEL

			// Normalize sub-chunks via entity.CollapseSubChunks whenever a patch
			// targets a parent declaration rather than an individual #sub: chunk.
			collapseKeys := collectCollapseKeysForPatches(loadedEL, filePatches)
			workEL := cloneEntityList(entity.CollapseSubChunks(loadedEL, collapseKeys))

			for _, p := range filePatches {
				if err := applySingleChunkPatch(relPath, workEL, p); err != nil {
					return nil, err
				}
			}
			newSource = entity.Reconstruct(workEL)
		}

		// Post-patch syntax gate.
		var newEL *entity.EntityList
		langEntry := grammars.DetectLanguage(relPath)
		if langEntry != nil && len(newSource) > 0 && !isBinaryContent(newSource) && int64(len(newSource)) <= maxEntityExtractionSize && !entity.ShouldSkipExtraction(langEntry.Name, int64(len(newSource)), false) {
			extracted, extractErr := entity.Extract(relPath, newSource)
			if extractErr != nil {
				if !allowSyntaxErrors {
					return nil, &ChunkPatchSyntaxError{
						Path:        relPath,
						Diagnostics: []string{extractErr.Error()},
					}
				}
				diagnostics = append(diagnostics, fmt.Sprintf("%s: %v", relPath, extractErr))
			} else {
				newEL = extracted
				if extracted.HasSyntaxErrors {
					var fileDiags []string
					for _, d := range extracted.Diagnostics {
						fileDiags = append(fileDiags, d.Message)
					}
					if len(fileDiags) == 0 {
						fileDiags = []string{fmt.Sprintf("tree-sitter reported syntax errors in %s", relPath)}
					}
					if !allowSyntaxErrors {
						return nil, &ChunkPatchSyntaxError{
							Path:        relPath,
							Diagnostics: fileDiags,
						}
					}
					diagnostics = append(diagnostics, fileDiags...)
				}
			}
		} else {
			newEL = &entity.EntityList{Path: relPath, Source: newSource}
		}

		sigChanges = append(sigChanges, computeSignatureChanges(relPath, baseEL, newEL)...)
		prepared = append(prepared, preparedFile{
			relPath:   relPath,
			mode:      fileMode,
			baseEL:    baseEL,
			newEL:     newEL,
			newSource: newSource,
		})
	}

	// Phase 2: Write deduplicated v2 EntityObj + EntityListObj (or raw blobs)
	// and construct a brand-new immutable TreeObj directly in r.Store.
	chunkStore := r.IsChunkStoreEnabled()
	if chunkStore {
		r.Store.BeginChunkBlobBatch()
	}

	treeUpdates := make(map[string]object.TreeEntry, len(prepared))
	var writeErr error
	for _, pf := range prepared {
		blobHash := object.HashObject(object.TypeBlob, pf.newSource)
		var entityListHash object.Hash

		if pf.newEL != nil && len(pf.newEL.Entities) > 0 {
			covered := chunkStore && bytes.Equal(entity.Reconstruct(pf.newEL), pf.newSource)
			if covered {
				entityListHash, writeErr = r.writeEntityListWithBlob(pf.relPath, blobHash, pf.newEL, true)
				if writeErr != nil {
					break
				}
			} else {
				blobHash, writeErr = r.Store.WriteBlob(&object.Blob{Data: pf.newSource})
				if writeErr != nil {
					break
				}
				entityListHash, writeErr = r.writeEntityListWithBlob(pf.relPath, "", pf.newEL, chunkStore)
				if writeErr != nil {
					break
				}
			}
		} else {
			blobHash, writeErr = r.Store.WriteBlob(&object.Blob{Data: pf.newSource})
			if writeErr != nil {
				break
			}
		}

		treeUpdates[pf.relPath] = object.TreeEntry{
			Name:           path.Base(pf.relPath),
			IsDir:          false,
			Mode:           normalizeFileMode(pf.mode),
			BlobHash:       blobHash,
			EntityListHash: entityListHash,
		}
	}

	if chunkStore {
		if batchErr := r.Store.EndChunkBlobBatch(); batchErr != nil && writeErr == nil {
			writeErr = batchErr
		}
	}
	if writeErr != nil {
		return nil, fmt.Errorf("apply chunk patchset: write objects: %w", writeErr)
	}

	newTreeHash, err := r.updateTreeWithFiles(baseTree, treeUpdates)
	if err != nil {
		return nil, fmt.Errorf("apply chunk patchset: build tree: %w", err)
	}

	sort.Slice(sigChanges, func(i, j int) bool {
		if sigChanges[i].Path != sigChanges[j].Path {
			return sigChanges[i].Path < sigChanges[j].Path
		}
		if sigChanges[i].IdentityKey != sigChanges[j].IdentityKey {
			return sigChanges[i].IdentityKey < sigChanges[j].IdentityKey
		}
		return sigChanges[i].ChangeType < sigChanges[j].ChangeType
	})

	return &PatchsetResult{
		BaseTree:         baseTree,
		NewTreeHash:      newTreeHash,
		ModifiedPaths:    modifiedPaths,
		SignatureChanges: sigChanges,
		Diagnostics:      diagnostics,
	}, nil
}

// --- Internal helpers ---

func validateSlicePath(raw string) (string, error) {
	clean, err := validateRepoPath(raw)
	if err != nil {
		return "", err
	}
	for _, seg := range strings.Split(clean, "/") {
		switch strings.ToLower(seg) {
		case ".graft", ".git", ".got", ".gts":
			return "", fmt.Errorf("path %q targets reserved VCS directory %q", raw, seg)
		}
	}
	return clean, nil
}

// validateTreePathForFile checks that relPath does not clobber an existing
// directory, traverse through an existing file/gitlink, or case-collide with
// an existing entry in baseTree.
func (r *Repo) validateTreePathForFile(treeHash object.Hash, relPath string) error {
	parts := strings.Split(relPath, "/")
	current := treeHash
	for i, part := range parts {
		treeObj, err := r.Store.ReadTree(current)
		if err != nil {
			return fmt.Errorf("read tree %s: %w", current, err)
		}
		var (
			matched object.TreeEntry
			found   bool
		)
		for _, te := range treeObj.Entries {
			if te.Name == part {
				matched = te
				found = true
				break
			}
			if strings.EqualFold(te.Name, part) {
				return fmt.Errorf("path %q conflicts with %q on case-insensitive filesystems", relPath, te.Name)
			}
		}
		if !found {
			return nil
		}
		last := i == len(parts)-1
		if last {
			if matched.IsDir {
				return fmt.Errorf("path %q conflicts with existing directory", relPath)
			}
			if matched.Mode == object.TreeModeModule {
				return fmt.Errorf("path %q conflicts with existing module entry", relPath)
			}
			return nil
		}
		if !matched.IsDir || matched.SubtreeHash == "" {
			return fmt.Errorf("path %q conflicts with existing non-directory %q", relPath, strings.Join(parts[:i+1], "/"))
		}
		current = matched.SubtreeHash
	}
	return nil
}

func estimateSliceTokens(s string) int {
	if len(s) == 0 {
		return 0
	}
	return (len(s) + 3) / 4
}

func ensureEntityHashes(ent *entity.Entity) {
	if ent == nil {
		return
	}
	if ent.BodyHash == "" || (ent.Signature != "" && ent.SignatureHash == "") {
		ent.ComputeHash()
	}
}

func displayDeclName(ent *entity.Entity) string {
	if ent == nil {
		return ""
	}
	recv := normalizeSliceReceiverType(ent.Receiver)
	if recv != "" && ent.Name != "" {
		return recv + "." + ent.Name
	}
	return ent.Name
}

func normalizeSliceReceiverType(recv string) string {
	s := strings.TrimSpace(recv)
	s = strings.TrimPrefix(s, "(")
	s = strings.TrimSuffix(s, ")")
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	typePart := fields[len(fields)-1]
	typePart = strings.TrimLeft(typePart, "*")
	if idx := strings.IndexByte(typePart, '['); idx > 0 {
		typePart = typePart[:idx]
	}
	return typePart
}

func resolveSliceSelectorEntities(rawEL, collapsedEL *entity.EntityList, entitySpec string) []entity.Entity {
	if rawEL == nil || collapsedEL == nil {
		return nil
	}

	// Explicit sub-chunk selector: match directly against raw uncollapsed entities.
	if strings.Contains(entitySpec, "#sub:") {
		for i := range rawEL.Entities {
			if rawEL.Entities[i].IdentityKey() == entitySpec {
				return []entity.Entity{rawEL.Entities[i]}
			}
		}
		return nil
	}

	// 1. Exact IdentityKey match on collapsed entities (returns full parent body).
	for i := range collapsedEL.Entities {
		if collapsedEL.Entities[i].IdentityKey() == entitySpec {
			return []entity.Entity{collapsedEL.Entities[i]}
		}
	}

	// 2. Declaration display name (Receiver.Name) or bare Name match.
	var matches []entity.Entity
	for i := range collapsedEL.Entities {
		ent := collapsedEL.Entities[i]
		if ent.Kind != entity.KindDeclaration || ent.ParentKey != "" {
			continue
		}
		if ent.Name == entitySpec || displayDeclName(&ent) == entitySpec {
			matches = append(matches, ent)
		}
	}
	return matches
}

func refBelongsToTargets(fromEntity string, targetKeys map[string]struct{}) bool {
	if fromEntity == "" || len(targetKeys) == 0 {
		return false
	}
	if _, ok := targetKeys[fromEntity]; ok {
		return true
	}
	if parent := stripSubChunkKey(fromEntity); parent != fromEntity {
		if _, ok := targetKeys[parent]; ok {
			return true
		}
	}
	return false
}

func stripSubChunkKey(key string) string {
	if idx := strings.Index(key, "#sub:"); idx >= 0 {
		return key[:idx]
	}
	return key
}

func receiverMatchesCalleeQuery(declReceiver, declPath, queryReceiver string) bool {
	if queryReceiver == "" {
		return true
	}
	if declReceiver != "" {
		norm := normalizeSliceReceiverType(declReceiver)
		if strings.EqualFold(norm, queryReceiver) {
			return true
		}
	}
	// Check package directory basename (e.g. pkg.Fn() matching pkg/...).
	dir := path.Dir(declPath)
	if dir != "." && strings.EqualFold(path.Base(dir), queryReceiver) {
		return true
	}
	// Methods on an instance variable (e.g. r.Foo()) cannot resolve variable type
	// syntactically without typechecking; if decl has a receiver, allow it as a
	// conservative 1-hop contract candidate.
	return declReceiver != ""
}

func containsAnyNeedle(src []byte, needles [][]byte) bool {
	for _, needle := range needles {
		if len(needle) > 0 && bytes.Contains(src, needle) {
			return true
		}
	}
	return false
}

func buildSliceExemplarQuery(targets []SliceTargetChunk) string {
	var b strings.Builder
	const maxQueryBytes = 2048
	for _, t := range targets {
		if b.Len() >= maxQueryBytes {
			break
		}
		if t.Name != "" {
			b.WriteString(t.Name)
			b.WriteByte(' ')
		}
		if t.Signature != "" {
			b.WriteString(t.Signature)
			b.WriteByte('\n')
		}
		rem := maxQueryBytes - b.Len()
		if rem > 0 && t.Body != "" {
			body := t.Body
			if len(body) > rem {
				for rem > 0 && !utf8.RuneStart(body[rem]) {
					rem--
				}
				body = body[:rem]
			}
			b.WriteString(body)
			b.WriteByte('\n')
		}
	}
	return strings.TrimSpace(b.String())
}

func collectCollapseKeysForPatches(el *entity.EntityList, patches []ChunkPatch) map[string]bool {
	if el == nil || len(patches) == 0 {
		return nil
	}
	collapse := make(map[string]bool)
	for _, p := range patches {
		if p.IdentityKey == "" || strings.Contains(p.IdentityKey, "#sub:") {
			continue
		}
		collapse[p.IdentityKey] = true
		// Also resolve bare names or Receiver.Name to their parent IdentityKey
		// so collapsing works even if a caller identifies a parent by name.
		for i := range el.Entities {
			ent := &el.Entities[i]
			if ent.Kind == entity.KindDeclaration && ent.ParentKey == "" {
				if ent.Name == p.IdentityKey || displayDeclName(ent) == p.IdentityKey {
					collapse[ent.IdentityKey()] = true
				}
			}
		}
	}
	if len(collapse) == 0 {
		return nil
	}
	return collapse
}

func cloneEntityList(el *entity.EntityList) *entity.EntityList {
	if el == nil {
		return &entity.EntityList{}
	}
	cp := *el
	cp.Entities = make([]entity.Entity, len(el.Entities))
	for i := range el.Entities {
		e := el.Entities[i]
		e.Body = append([]byte(nil), e.Body...)
		cp.Entities[i] = e
	}
	return &cp
}

func findPatchTargetIndex(el *entity.EntityList, identityKey string) int {
	if el == nil || identityKey == "" {
		return -1
	}
	// 1. Exact IdentityKey match.
	for i := range el.Entities {
		if el.Entities[i].IdentityKey() == identityKey {
			return i
		}
	}
	// 2. If not prefixed like an explicit IdentityKey, allow unique Name or Receiver.Name match.
	if strings.HasPrefix(identityKey, "decl:") ||
		strings.HasPrefix(identityKey, "preamble:") ||
		strings.HasPrefix(identityKey, "import_block:") ||
		strings.HasPrefix(identityKey, "between:") {
		return -1
	}
	foundIdx := -1
	for i := range el.Entities {
		ent := &el.Entities[i]
		if ent.Kind != entity.KindDeclaration || ent.ParentKey != "" {
			continue
		}
		if ent.Name == identityKey || displayDeclName(ent) == identityKey {
			if foundIdx >= 0 {
				return -1 // ambiguous
			}
			foundIdx = i
		}
	}
	return foundIdx
}

func verifyPatchCAS(relPath string, ent *entity.Entity, p ChunkPatch) error {
	if p.ExpectedBodyHash == "" && p.ExpectedSignatureHash == "" {
		return nil
	}
	if ent == nil {
		if p.ExpectedBodyHash != "" {
			return &ChunkPatchConflictError{
				Path:             relPath,
				IdentityKey:      p.IdentityKey,
				Field:            "body_hash",
				ExpectedHash:     p.ExpectedBodyHash,
				ActualHash:       "",
				ExpectedBodyHash: p.ExpectedBodyHash,
				ActualBodyHash:   "",
			}
		}
		return &ChunkPatchConflictError{
			Path:                  relPath,
			IdentityKey:           p.IdentityKey,
			Field:                 "signature_hash",
			ExpectedHash:          p.ExpectedSignatureHash,
			ActualHash:            "",
			ExpectedSignatureHash: p.ExpectedSignatureHash,
			ActualSignatureHash:   "",
		}
	}

	ensureEntityHashes(ent)
	key := ent.IdentityKey()
	if p.ExpectedBodyHash != "" && ent.BodyHash != p.ExpectedBodyHash {
		return &ChunkPatchConflictError{
			Path:                  relPath,
			IdentityKey:           key,
			Field:                 "body_hash",
			ExpectedHash:          p.ExpectedBodyHash,
			ActualHash:            ent.BodyHash,
			ExpectedBodyHash:      p.ExpectedBodyHash,
			ActualBodyHash:        ent.BodyHash,
			ExpectedSignatureHash: p.ExpectedSignatureHash,
			ActualSignatureHash:   ent.SignatureHash,
		}
	}
	if p.ExpectedSignatureHash != "" && ent.SignatureHash != p.ExpectedSignatureHash {
		return &ChunkPatchConflictError{
			Path:                  relPath,
			IdentityKey:           key,
			Field:                 "signature_hash",
			ExpectedHash:          p.ExpectedSignatureHash,
			ActualHash:            ent.SignatureHash,
			ExpectedBodyHash:      p.ExpectedBodyHash,
			ActualBodyHash:        ent.BodyHash,
			ExpectedSignatureHash: p.ExpectedSignatureHash,
			ActualSignatureHash:   ent.SignatureHash,
		}
	}
	return nil
}

func applySingleChunkPatch(relPath string, el *entity.EntityList, p ChunkPatch) error {
	idx := findPatchTargetIndex(el, p.IdentityKey)

	switch p.Action {
	case ChunkPatchReplace:
		if idx < 0 {
			if err := verifyPatchCAS(relPath, nil, p); err != nil {
				return err
			}
			return fmt.Errorf("%w: %s::%s", ErrEntityNotFound, relPath, p.IdentityKey)
		}
		if err := verifyPatchCAS(relPath, &el.Entities[idx], p); err != nil {
			return err
		}
		newBody := []byte(p.NewBody)
		if idx+1 < len(el.Entities) && el.Entities[idx+1].Kind != entity.KindInterstitial {
			if len(newBody) > 0 && newBody[len(newBody)-1] != '\n' {
				newBody = append(newBody, '\n')
			}
		}
		el.Entities[idx].Body = newBody
		el.Entities[idx].ComputeHash()
		return nil

	case ChunkPatchDelete:
		if idx < 0 {
			if err := verifyPatchCAS(relPath, nil, p); err != nil {
				return err
			}
			return fmt.Errorf("%w: %s::%s", ErrEntityNotFound, relPath, p.IdentityKey)
		}
		if err := verifyPatchCAS(relPath, &el.Entities[idx], p); err != nil {
			return err
		}
		el.Entities = append(el.Entities[:idx], el.Entities[idx+1:]...)
		return nil

	case ChunkPatchInsert:
		if idx >= 0 {
			if err := verifyPatchCAS(relPath, &el.Entities[idx], p); err != nil {
				return err
			}
			// Insert immediately after anchor entity with clean newline separation.
			var inserted []entity.Entity
			anchorBody := el.Entities[idx].Body
			if len(anchorBody) > 0 && anchorBody[len(anchorBody)-1] != '\n' {
				inserted = append(inserted, entity.Entity{
					Kind: entity.KindInterstitial,
					Body: []byte("\n\n"),
				})
			} else if len(anchorBody) > 0 && !bytes.HasSuffix(anchorBody, []byte("\n\n")) {
				inserted = append(inserted, entity.Entity{
					Kind: entity.KindInterstitial,
					Body: []byte("\n"),
				})
			}
			body := []byte(p.NewBody)
			if len(body) > 0 && body[len(body)-1] != '\n' {
				if idx+1 >= len(el.Entities) || len(el.Entities[idx+1].Body) == 0 || el.Entities[idx+1].Body[0] != '\n' {
					body = append(body, '\n')
				}
			}
			inserted = append(inserted, entity.Entity{
				Kind: entity.KindDeclaration,
				Body: body,
			})
			out := make([]entity.Entity, 0, len(el.Entities)+len(inserted))
			out = append(out, el.Entities[:idx+1]...)
			out = append(out, inserted...)
			out = append(out, el.Entities[idx+1:]...)
			el.Entities = out
			return nil
		}

		// Anchor absent: if CAS hashes were asserted, fail conflict; otherwise append to EOF.
		if err := verifyPatchCAS(relPath, nil, p); err != nil {
			return err
		}
		if len(el.Entities) > 0 {
			lastBody := el.Entities[len(el.Entities)-1].Body
			if len(lastBody) > 0 && lastBody[len(lastBody)-1] != '\n' {
				el.Entities = append(el.Entities, entity.Entity{
					Kind: entity.KindInterstitial,
					Body: []byte("\n\n"),
				})
			} else if len(lastBody) > 0 && !bytes.HasSuffix(lastBody, []byte("\n\n")) {
				el.Entities = append(el.Entities, entity.Entity{
					Kind: entity.KindInterstitial,
					Body: []byte("\n"),
				})
			}
		}
		body := []byte(p.NewBody)
		if len(body) > 0 && body[len(body)-1] != '\n' {
			body = append(body, '\n')
		}
		el.Entities = append(el.Entities, entity.Entity{
			Kind: entity.KindDeclaration,
			Body: body,
		})
		return nil

	default:
		return fmt.Errorf("unsupported patch action %q", p.Action)
	}
}

func computeSignatureChanges(relPath string, baseEL, newEL *entity.EntityList) []SignatureChangeDetail {
	oldCollapsed := entity.CollapseSubChunks(baseEL, nil)
	newCollapsed := entity.CollapseSubChunks(newEL, nil)

	oldDecls := make(map[string]*entity.Entity)
	if oldCollapsed != nil {
		for i := range oldCollapsed.Entities {
			e := &oldCollapsed.Entities[i]
			if e.Kind == entity.KindDeclaration && e.ParentKey == "" {
				ensureEntityHashes(e)
				oldDecls[e.IdentityKey()] = e
			}
		}
	}

	newDecls := make(map[string]*entity.Entity)
	if newCollapsed != nil {
		for i := range newCollapsed.Entities {
			e := &newCollapsed.Entities[i]
			if e.Kind == entity.KindDeclaration && e.ParentKey == "" {
				ensureEntityHashes(e)
				newDecls[e.IdentityKey()] = e
			}
		}
	}

	var changes []SignatureChangeDetail
	for key, oldEnt := range oldDecls {
		if newEnt, ok := newDecls[key]; ok {
			if oldEnt.SignatureHash != newEnt.SignatureHash || oldEnt.Signature != newEnt.Signature {
				changes = append(changes, SignatureChangeDetail{
					Path:             relPath,
					IdentityKey:      key,
					Name:             newEnt.Name,
					ChangeType:       "modified",
					OldSignature:     oldEnt.Signature,
					NewSignature:     newEnt.Signature,
					OldSignatureHash: oldEnt.SignatureHash,
					NewSignatureHash: newEnt.SignatureHash,
				})
			}
		} else {
			changes = append(changes, SignatureChangeDetail{
				Path:             relPath,
				IdentityKey:      key,
				Name:             oldEnt.Name,
				ChangeType:       "removed",
				OldSignature:     oldEnt.Signature,
				OldSignatureHash: oldEnt.SignatureHash,
			})
		}
	}
	for key, newEnt := range newDecls {
		if _, existed := oldDecls[key]; !existed {
			changes = append(changes, SignatureChangeDetail{
				Path:             relPath,
				IdentityKey:      key,
				Name:             newEnt.Name,
				ChangeType:       "added",
				NewSignature:     newEnt.Signature,
				NewSignatureHash: newEnt.SignatureHash,
			})
		}
	}
	return changes
}

// updateTreeWithFiles functionally replaces or inserts file entries at the given
// forward-slash relative paths inside baseTree, writing only the affected
// Merkle tree nodes into r.Store while preserving all untouched subtrees,
// sidecars, and module gitlinks.
func (r *Repo) updateTreeWithFiles(baseTree object.Hash, updates map[string]object.TreeEntry) (object.Hash, error) {
	if len(updates) == 0 {
		return baseTree, nil
	}

	byName := make(map[string]object.TreeEntry)
	if baseTree != "" {
		existing, err := r.Store.ReadTree(baseTree)
		if err != nil {
			return "", fmt.Errorf("read tree %s: %w", baseTree, err)
		}
		for _, e := range existing.Entries {
			byName[e.Name] = e
		}
	}

	subUpdates := make(map[string]map[string]object.TreeEntry)
	directFiles := make(map[string]struct{})
	for relPath, entry := range updates {
		slash := strings.IndexByte(relPath, '/')
		if slash < 0 {
			if existing, ok := byName[relPath]; ok {
				if existing.IsDir {
					return "", fmt.Errorf("path %q conflicts with existing directory", relPath)
				}
				if existing.Mode == object.TreeModeModule {
					return "", fmt.Errorf("path %q conflicts with existing module entry", relPath)
				}
			}
			for existingName := range byName {
				if existingName != relPath && strings.EqualFold(existingName, relPath) {
					return "", fmt.Errorf("path %q conflicts with %q on case-insensitive filesystems", relPath, existingName)
				}
			}
			entry.Name = relPath
			entry.IsDir = false
			entry.Mode = normalizeFileMode(entry.Mode)
			byName[relPath] = entry
			directFiles[relPath] = struct{}{}
		} else {
			dir := relPath[:slash]
			rest := relPath[slash+1:]
			if subUpdates[dir] == nil {
				subUpdates[dir] = make(map[string]object.TreeEntry)
			}
			subUpdates[dir][rest] = entry
		}
	}

	dirNames := make([]string, 0, len(subUpdates))
	for d := range subUpdates {
		dirNames = append(dirNames, d)
	}
	sort.Strings(dirNames)

	for _, dir := range dirNames {
		if _, isDirectFile := directFiles[dir]; isDirectFile {
			return "", fmt.Errorf("directory %q conflicts with file in same patchset", dir)
		}
		var childBase object.Hash
		if existing, ok := byName[dir]; ok {
			if !existing.IsDir {
				return "", fmt.Errorf("directory %q conflicts with existing file", dir)
			}
			childBase = existing.SubtreeHash
		}
		for existingName := range byName {
			if existingName != dir && strings.EqualFold(existingName, dir) {
				return "", fmt.Errorf("directory %q conflicts with %q on case-insensitive filesystems", dir, existingName)
			}
		}
		newSubHash, err := r.updateTreeWithFiles(childBase, subUpdates[dir])
		if err != nil {
			return "", err
		}
		byName[dir] = object.TreeEntry{
			Name:        dir,
			IsDir:       true,
			Mode:        object.TreeModeDir,
			SubtreeHash: newSubHash,
		}
	}

	entries := make([]object.TreeEntry, 0, len(byName))
	for _, e := range byName {
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name < entries[j].Name
	})

	return r.Store.WriteTree(&object.TreeObj{Entries: entries})
}
