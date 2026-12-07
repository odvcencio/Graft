package coord

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/odvcencio/graft/pkg/codegraph"
	"github.com/odvcencio/graft/pkg/entity"
	"github.com/odvcencio/graft/pkg/object"
	graftrepo "github.com/odvcencio/graft/pkg/repo"
)

// ClaimMode identifies the exclusivity semantics of an entity claim lease.
// Aliased to string so existing callers remain 100% source-compatible.
type ClaimMode = string

const (
	ClaimEditing       ClaimMode = "editing"
	ClaimWatching      ClaimMode = "watching"
	ClaimBodyEdit      ClaimMode = "body_edit"
	ClaimSignatureEdit ClaimMode = "signature_edit"
)

// ErrSignatureInvarianceViolation is returned when a body_edit lease holder
// mutates the target entity's contract signature.
var ErrSignatureInvarianceViolation = errors.New("body_edit signature invariance violation")

// ClaimInfo is the persisted claim data.
type ClaimInfo struct {
	EntityKey             string    `json:"entity_key"`
	EntityKeyHash         string    `json:"entity_key_hash"`
	File                  string    `json:"file"`
	Agent                 string    `json:"agent"`
	AgentName             string    `json:"agent_name"`
	Mode                  ClaimMode `json:"mode"`
	ClaimedAt             time.Time `json:"claimed_at"`
	Intent                string    `json:"intent,omitempty"`
	IntentTQ              []byte    `json:"intent_tq,omitempty"`
	ExpectedSignatureHash string    `json:"expected_signature_hash,omitempty"`
	SignatureInvariant    bool      `json:"signature_invariant,omitempty"`
}

// ClaimRequest is the input for acquiring a claim.
type ClaimRequest struct {
	EntityKey             string    `json:"entity_key"`
	File                  string    `json:"file"`
	Mode                  ClaimMode `json:"mode"`
	Intent                string    `json:"intent,omitempty"`
	IntentTQ              []byte    `json:"intent_tq,omitempty"`
	ExpectedSignatureHash string    `json:"expected_signature_hash,omitempty"`
	SignatureInvariant    bool      `json:"signature_invariant,omitempty"`
}

// CallerLeaseImpact describes an active edit/body_edit claim held by another
// agent on a 1-hop caller/dependent of an entity targeted by a signature_edit lease.
type CallerLeaseImpact struct {
	CallerEntityKey string    `json:"caller_entity_key"`
	CallerFile      string    `json:"caller_file"`
	CallerLine      int       `json:"caller_line,omitempty"`
	AgentID         string    `json:"agent_id"`
	AgentName       string    `json:"agent_name"`
	ClaimMode       ClaimMode `json:"claim_mode"`
}

// ClaimAcquireReport is returned by AcquireClaimWithReport with the persisted
// claim, any TurboQuant semantic intent collisions with other agents, and any
// 1-hop caller leases affected by a signature_edit lease.
type ClaimAcquireReport struct {
	Claim                *ClaimInfo          `json:"claim,omitempty"`
	IntentCollisions     []IntentCollision   `json:"intent_collisions,omitempty"`
	AffectedCallerClaims []CallerLeaseImpact `json:"affected_caller_claims,omitempty"`
}

// IsWriteClaimMode reports whether mode acquires an exclusive write lease
// (editing, body_edit, or signature_edit).
func IsWriteClaimMode(mode ClaimMode) bool {
	switch mode {
	case ClaimEditing, ClaimBodyEdit, ClaimSignatureEdit:
		return true
	default:
		return false
	}
}

func isValidClaimMode(mode ClaimMode) bool {
	return mode == ClaimWatching || IsWriteClaimMode(mode)
}

func normalizeClaimRequest(req ClaimRequest) (ClaimRequest, error) {
	if req.Mode == "" {
		req.Mode = ClaimEditing
	}
	if !isValidClaimMode(req.Mode) {
		return ClaimRequest{}, fmt.Errorf("invalid claim mode %q", req.Mode)
	}
	if req.Mode == ClaimBodyEdit {
		req.SignatureInvariant = true
	}
	if len(req.IntentTQ) > 0 {
		if err := ValidateIntentTQ(req.IntentTQ); err != nil {
			return ClaimRequest{}, err
		}
	} else if strings.TrimSpace(req.Intent) != "" {
		encoded, err := EncodeIntentTQ(req.Intent, req.File, req.EntityKey)
		if err != nil {
			return ClaimRequest{}, err
		}
		req.IntentTQ = encoded
	}
	return req, nil
}

func sanitizeClaimRefSegment(segment string) string {
	if isSafeClaimRefSegment(segment) {
		return segment
	}
	sum := sha256.Sum256([]byte(segment))
	return fmt.Sprintf("agent_%x", sum[:16])
}

func isSafeClaimRefSegment(s string) bool {
	if s == "" || s == "." || s == ".." || strings.HasSuffix(s, ".lock") {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// ValidateBodyEditInvariance verifies that a body_edit (or signature-invariant)
// lease holder has not illegally mutated the entity's contract signature.
func ValidateBodyEditInvariance(claim *ClaimInfo, currentSignatureHash string) error {
	if claim == nil {
		return nil
	}
	if claim.Mode != ClaimBodyEdit && !claim.SignatureInvariant {
		return nil
	}
	if claim.ExpectedSignatureHash == "" {
		return nil
	}
	if currentSignatureHash == "" {
		return fmt.Errorf("%w: entity %s (%s) missing current signature hash (expected %s)",
			ErrSignatureInvarianceViolation, claim.EntityKey, claim.File, claim.ExpectedSignatureHash)
	}
	if currentSignatureHash != claim.ExpectedSignatureHash {
		return fmt.Errorf("%w: entity %s (%s) signature changed from %s to %s; acquire a %s lease instead",
			ErrSignatureInvarianceViolation, claim.EntityKey, claim.File, claim.ExpectedSignatureHash, currentSignatureHash, ClaimSignatureEdit)
	}
	return nil
}

// ClaimConflictError is returned when a claim is held by another agent.
type ClaimConflictError struct {
	EntityKey string
	HeldBy    string
	HeldByID  string
	Mode      string
	Decision  *ClaimPolicyDecision `json:"decision,omitempty"`
}

func (e *ClaimConflictError) Error() string {
	if e.HeldBy == "" && e.Decision != nil && e.Decision.Reason != "" {
		return fmt.Sprintf("claim %s blocked by policy (%s): %s", e.EntityKey, e.Decision.Code, e.Decision.Reason)
	}
	return fmt.Sprintf("entity %s already claimed by %s (mode: %s)", e.EntityKey, e.HeldBy, e.Mode)
}

// EntityKeyHash returns the SHA-256 hex hash of an entity identity key.
func EntityKeyHash(key string) string {
	h := sha256.Sum256([]byte(key))
	return fmt.Sprintf("%x", h)
}

// ForceClaimResult describes what happened when a force acquire succeeded.
type ForceClaimResult struct {
	Transferred       bool
	PreviousAgentID   string
	PreviousAgentName string
}

// AcquireClaim attempts to claim an entity for the given agent.
// Returns ErrEntityProtected if the entity matches a protected pattern.
//
// Watches are non-exclusive: multiple agents can watch the same entity.
// Each watch is stored at refs/coord/watches/{entity-key-hash}/{agent-id}.
// Exclusive claims (editing, body_edit, signature_edit) are stored at
// refs/coord/claims/{entity-key-hash}.
func (c *Coordinator) AcquireClaim(agentID string, req ClaimRequest) error {
	_, err := c.AcquireClaimWithReport(agentID, req)
	return err
}

// AcquireClaimWithReport attempts to claim an entity for the given agent and
// returns a structured report including the persisted claim, any TurboQuant
// semantic intent collisions with other agents, and any 1-hop caller claims
// impacted by a signature_edit lease.
func (c *Coordinator) AcquireClaimWithReport(agentID string, req ClaimRequest) (*ClaimAcquireReport, error) {
	req, err := normalizeClaimRequest(req)
	if err != nil {
		return nil, err
	}
	if req.Mode == ClaimBodyEdit && req.ExpectedSignatureHash == "" {
		req.ExpectedSignatureHash = c.resolveEntitySignatureHash(req.File, req.EntityKey)
	}

	// Check if entity is protected (hard block regardless of conflict mode)
	if IsWriteClaimMode(req.Mode) && c.IsEntityProtected(req.EntityKey) {
		return nil, fmt.Errorf("claim %q: %w", req.EntityKey, ErrEntityProtected)
	}

	keyHash := EntityKeyHash(req.EntityKey)

	// Watches always go to the watches namespace (non-exclusive).
	if req.Mode == ClaimWatching {
		watchRef := refPath("watches", keyHash, sanitizeClaimRefSegment(agentID))
		info, err := c.writeClaimToRef(watchRef, agentID, req, keyHash, false, "")
		if err != nil {
			return nil, err
		}
		_ = c.PublishToFeed("claim_acquired", map[string]any{
			"entity_key": req.EntityKey,
			"file":       req.File,
			"mode":       req.Mode,
		})
		return &ClaimAcquireReport{Claim: info}, nil
	}

	// Exclusive claims (editing, body_edit, signature_edit) use the claims namespace.
	ref := refPath("claims", keyHash)

	const maxCASAttempts = 3
	for attempt := 0; attempt < maxCASAttempts; attempt++ {
		// Check if already claimed on this exact EntityKey (ignoring tombstones).
		existing, expectedOld, err := c.loadClaimWithHash(req.EntityKey)
		if err != nil {
			return nil, err
		}

		// Scan active claims when needed for TQ intent radar or signature_edit 1-hop caller impact.
		// Note: body_edit leases intentionally do NOT inspect or block callers.
		var (
			intentCollisions []IntentCollision
			affectedCallers  []CallerLeaseImpact
			maxIntentScore   float32
		)
		if len(req.IntentTQ) > 0 || req.Mode == ClaimSignatureEdit {
			activeClaims, listErr := c.ListClaims()
			if listErr == nil {
				if len(req.IntentTQ) > 0 {
					var scanErr error
					intentCollisions, maxIntentScore, scanErr = scanIntentCollisionsWithMax(
						req.IntentTQ, agentID, activeClaims, DefaultIntentCollisionThreshold,
					)
					if scanErr != nil {
						return nil, scanErr
					}
				}
				if req.Mode == ClaimSignatureEdit {
					affectedCallers = c.findAffectedCallerClaims(agentID, req, activeClaims)
				}
			}
		}

		if existing != nil && existing.Agent != agentID {
			decision, err := c.evaluateClaimDecisionWithSignals(agentID, req, existing, len(affectedCallers), float64(maxIntentScore))
			if err != nil {
				return nil, fmt.Errorf("evaluate claim decision: %w", err)
			}

			// Conflict: existing exclusive claim held by another agent
			return nil, &ClaimConflictError{
				EntityKey: req.EntityKey,
				HeldBy:    existing.AgentName,
				HeldByID:  existing.Agent,
				Mode:      existing.Mode,
				Decision:  decision,
			}
		}

		// Evaluate Arbiter policy even when unclaimed (or same-agent upgrade) whenever
		// caller impacts or semantic intent similarity signals are present.
		if len(affectedCallers) > 0 || maxIntentScore > 0 {
			decision, err := c.evaluateClaimDecisionWithSignals(agentID, req, existing, len(affectedCallers), float64(maxIntentScore))
			if err != nil {
				return nil, fmt.Errorf("evaluate claim decision: %w", err)
			}
			if decision != nil && (decision.Action == "HardBlock" || decision.Action == "SoftBlock") {
				return nil, &ClaimConflictError{
					EntityKey: req.EntityKey,
					Mode:      req.Mode,
					Decision:  decision,
				}
			}
		}

		// Atomically create or update via CAS against expectedOld ("" if ref does not exist,
		// or the existing/tombstone hash if replacing our own claim or an orphaned tombstone).
		info, err := c.writeClaimToRef(ref, agentID, req, keyHash, true, expectedOld)
		if err != nil {
			if errors.Is(err, graftrepo.ErrRefCASMismatch) {
				current, loadErr := c.LoadClaim(req.EntityKey)
				if loadErr == nil && current != nil && current.Agent != agentID {
					decision, decisionErr := c.evaluateClaimDecisionWithSignals(agentID, req, current, len(affectedCallers), float64(maxIntentScore))
					if decisionErr != nil {
						return nil, fmt.Errorf("evaluate claim decision: %w", decisionErr)
					}
					return nil, &ClaimConflictError{
						EntityKey: req.EntityKey,
						HeldBy:    current.AgentName,
						HeldByID:  current.Agent,
						Mode:      current.Mode,
						Decision:  decision,
					}
				}
				// Concurrent tombstone cleanup or same-agent update: retry CAS.
				continue
			}
			return nil, err
		}

		c.publishClaimAcquiredFeed(req, len(affectedCallers), len(intentCollisions))
		return &ClaimAcquireReport{
			Claim:                info,
			IntentCollisions:     intentCollisions,
			AffectedCallerClaims: affectedCallers,
		}, nil
	}

	return nil, fmt.Errorf("acquire claim %q: exceeded CAS retry limit", req.EntityKey)
}

func (c *Coordinator) publishClaimAcquiredFeed(req ClaimRequest, callerImpactCount, intentCollisionCount int) {
	detail := map[string]any{
		"entity_key": req.EntityKey,
		"file":       req.File,
		"mode":       req.Mode,
	}
	if req.Intent != "" {
		detail["intent"] = req.Intent
	}
	if callerImpactCount > 0 {
		detail["caller_impact_count"] = callerImpactCount
	}
	if intentCollisionCount > 0 {
		detail["intent_collision_count"] = intentCollisionCount
	}
	_ = c.PublishToFeed("claim_acquired", detail)
}

// ForceAcquireClaim atomically takes over an editing claim for the requesting
// agent. Callers should only use this after policy has produced a soft-block
// decision and the user has explicitly asked to override it.
func (c *Coordinator) ForceAcquireClaim(agentID string, req ClaimRequest, expectedOwnerID string) (*ForceClaimResult, error) {
	req, err := normalizeClaimRequest(req)
	if err != nil {
		return nil, err
	}
	if req.Mode == ClaimBodyEdit && req.ExpectedSignatureHash == "" {
		req.ExpectedSignatureHash = c.resolveEntitySignatureHash(req.File, req.EntityKey)
	}

	if IsWriteClaimMode(req.Mode) && c.IsEntityProtected(req.EntityKey) {
		return nil, fmt.Errorf("claim %q: %w", req.EntityKey, ErrEntityProtected)
	}
	if req.Mode == ClaimWatching {
		return &ForceClaimResult{}, c.AcquireClaim(agentID, req)
	}

	keyHash := EntityKeyHash(req.EntityKey)
	ref := refPath("claims", keyHash)
	oldHash, err := c.Repo.ResolveRef(ref)
	if err != nil {
		if _, err := c.writeClaimToRef(ref, agentID, req, keyHash, true, ""); err != nil {
			if errors.Is(err, graftrepo.ErrRefCASMismatch) {
				current, loadErr := c.LoadClaim(req.EntityKey)
				if loadErr == nil && current != nil {
					decision, decisionErr := c.EvaluateClaimDecision(agentID, req, current)
					if decisionErr != nil {
						return nil, fmt.Errorf("evaluate claim decision: %w", decisionErr)
					}
					return nil, &ClaimConflictError{
						EntityKey: req.EntityKey,
						HeldBy:    current.AgentName,
						HeldByID:  current.Agent,
						Mode:      current.Mode,
						Decision:  decision,
					}
				}
			}
			return nil, err
		}
		return &ForceClaimResult{}, nil
	}

	var existing ClaimInfo
	if err := c.readJSONBlob(oldHash, &existing); err != nil {
		return nil, fmt.Errorf("read existing claim: %w", err)
	}
	if existing.Agent == "" {
		// Orphaned tombstone from an interrupted ReleaseClaim: replace atomically without Transfer.
		if _, err := c.writeClaimToRef(ref, agentID, req, keyHash, true, oldHash); err != nil {
			return nil, err
		}
		return &ForceClaimResult{}, nil
	}
	if existing.Agent == agentID {
		if _, err := c.writeClaimToRef(ref, agentID, req, keyHash, true, oldHash); err != nil {
			return nil, err
		}
		return &ForceClaimResult{}, nil
	}
	if expectedOwnerID != "" && existing.Agent != expectedOwnerID {
		decision, decisionErr := c.EvaluateClaimDecision(agentID, req, &existing)
		if decisionErr != nil {
			return nil, fmt.Errorf("evaluate claim decision: %w", decisionErr)
		}
		return nil, &ClaimConflictError{
			EntityKey: req.EntityKey,
			HeldBy:    existing.AgentName,
			HeldByID:  existing.Agent,
			Mode:      existing.Mode,
			Decision:  decision,
		}
	}

	agentName := agentID
	if agent, err := c.GetAgent(agentID); err == nil {
		agentName = agent.Name
	}
	previousAgentID := existing.Agent
	previousAgentName := existing.AgentName

	existing.File = req.File
	existing.Mode = req.Mode
	existing.Agent = agentID
	existing.AgentName = agentName
	existing.ClaimedAt = time.Now().UTC()
	existing.Intent = req.Intent
	existing.IntentTQ = append([]byte(nil), req.IntentTQ...)
	existing.ExpectedSignatureHash = req.ExpectedSignatureHash
	existing.SignatureInvariant = req.SignatureInvariant

	newHash, err := c.writeJSONBlob(existing)
	if err != nil {
		return nil, err
	}
	if err := c.Repo.UpdateRefCAS(ref, newHash, oldHash); err != nil {
		if errors.Is(err, graftrepo.ErrRefCASMismatch) {
			current, loadErr := c.LoadClaim(req.EntityKey)
			if loadErr == nil && current != nil {
				decision, decisionErr := c.EvaluateClaimDecision(agentID, req, current)
				if decisionErr != nil {
					return nil, fmt.Errorf("evaluate claim decision: %w", decisionErr)
				}
				return nil, &ClaimConflictError{
					EntityKey: req.EntityKey,
					HeldBy:    current.AgentName,
					HeldByID:  current.Agent,
					Mode:      current.Mode,
					Decision:  decision,
				}
			}
		}
		return nil, err
	}

	return &ForceClaimResult{
		Transferred:       true,
		PreviousAgentID:   previousAgentID,
		PreviousAgentName: previousAgentName,
	}, nil
}

// LoadClaim returns the active editing claim for an entity, if one exists.
// Tombstone blobs (Agent == "") left by an interrupted ReleaseClaim are treated as absent.
func (c *Coordinator) LoadClaim(entityKey string) (*ClaimInfo, error) {
	info, _, err := c.loadClaimWithHash(entityKey)
	return info, err
}

func (c *Coordinator) loadClaimWithHash(entityKey string) (*ClaimInfo, object.Hash, error) {
	ref := refPath("claims", EntityKeyHash(entityKey))
	h, err := c.Repo.ResolveRef(ref)
	if err != nil {
		return nil, "", nil
	}

	var info ClaimInfo
	if err := c.readJSONBlob(h, &info); err != nil {
		return nil, "", fmt.Errorf("read existing claim: %w", err)
	}
	if info.Agent == "" {
		return nil, h, nil
	}
	return &info, h, nil
}

// writeClaimToRef writes a claim blob and atomically updates the given ref via UpdateRefCAS.
// When checkExpected is true, UpdateRefCAS asserts the current ref value matches expectedOld
// ("" requires the ref not to exist yet).
func (c *Coordinator) writeClaimToRef(ref, agentID string, req ClaimRequest, keyHash string, checkExpected bool, expectedOld object.Hash) (*ClaimInfo, error) {
	agentName := agentID
	if agent, err := c.GetAgent(agentID); err == nil {
		agentName = agent.Name
	}

	info := ClaimInfo{
		EntityKey:             req.EntityKey,
		EntityKeyHash:         keyHash,
		File:                  req.File,
		Agent:                 agentID,
		AgentName:             agentName,
		Mode:                  req.Mode,
		ClaimedAt:             time.Now().UTC(),
		Intent:                req.Intent,
		IntentTQ:              append([]byte(nil), req.IntentTQ...),
		ExpectedSignatureHash: req.ExpectedSignatureHash,
		SignatureInvariant:    req.SignatureInvariant,
	}

	h, err := c.writeJSONBlob(info)
	if err != nil {
		return nil, err
	}

	if checkExpected {
		if err := c.Repo.UpdateRefCAS(ref, h, expectedOld); err != nil {
			return nil, err
		}
	} else {
		if err := c.Repo.UpdateRefCAS(ref, h); err != nil {
			return nil, err
		}
	}
	return &info, nil
}

// resolveEntitySignatureHash extracts the current AST SignatureHash for entityKey
// in filePath (checking the working tree first, then HEAD) so body_edit leases
// automatically pin contract invariance even when the caller omits ExpectedSignatureHash.
func (c *Coordinator) resolveEntitySignatureHash(filePath, entityKey string) string {
	if c.Repo == nil || c.Repo.RootDir == "" || strings.TrimSpace(filePath) == "" || strings.TrimSpace(entityKey) == "" {
		return ""
	}
	if filepath.IsAbs(filePath) {
		return ""
	}
	rel := filepath.ToSlash(filepath.Clean(filePath))
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return ""
	}

	src, err := os.ReadFile(filepath.Join(c.Repo.RootDir, filepath.FromSlash(rel)))
	if err != nil {
		// Fall back to committed HEAD tree if the file isn't in the working tree.
		headHash, rErr := c.Repo.ResolveRef("HEAD")
		if rErr != nil || headHash == "" {
			return ""
		}
		commit, cErr := c.Repo.Store.ReadCommit(headHash)
		if cErr != nil || commit.TreeHash == "" {
			return ""
		}
		entries, fErr := c.Repo.FlattenTree(commit.TreeHash)
		if fErr != nil {
			return ""
		}
		for _, entry := range entries {
			if filepath.ToSlash(entry.Path) == rel {
				blob, bErr := c.Repo.Store.ReadBlob(entry.BlobHash)
				if bErr == nil && blob != nil {
					src = blob.Data
				}
				break
			}
		}
		if len(src) == 0 {
			return ""
		}
	}

	el, err := entity.Extract(rel, src)
	if err != nil || el == nil {
		return ""
	}
	if sig := matchEntitySignatureHash(el.Entities, entityKey); sig != "" {
		return sig
	}
	if collapsed := entity.CollapseSubChunks(el, nil); collapsed != nil {
		if sig := matchEntitySignatureHash(collapsed.Entities, entityKey); sig != "" {
			return sig
		}
	}
	return ""
}

func matchEntitySignatureHash(entities []entity.Entity, entityKey string) string {
	for i := range entities {
		if entities[i].IdentityKey() == entityKey && entities[i].SignatureHash != "" {
			return entities[i].SignatureHash
		}
	}
	sym := extractEntitySymbolName(entityKey)
	if sym == "" {
		return ""
	}
	var matchedSig string
	matches := 0
	for i := range entities {
		e := &entities[i]
		if e.Kind == entity.KindDeclaration && !e.IsSubChunk() && e.Name == sym && e.SignatureHash != "" {
			matchedSig = e.SignatureHash
			matches++
		}
	}
	if matches == 1 {
		return matchedSig
	}
	return ""
}

// findAffectedCallerClaims inspects 1-hop pkg/codegraph callers/dependents of
// req.EntityKey and detects active edit/body_edit claims held by other agents
// on those caller entities.
func (c *Coordinator) findAffectedCallerClaims(agentID string, req ClaimRequest, activeClaims []ClaimInfo) []CallerLeaseImpact {
	var otherClaims []ClaimInfo
	for _, cl := range activeClaims {
		if cl.Agent == "" || cl.Agent == agentID {
			continue
		}
		if cl.Mode == ClaimWatching {
			continue
		}
		if cl.EntityKey == req.EntityKey {
			continue
		}
		otherClaims = append(otherClaims, cl)
	}
	if len(otherClaims) == 0 {
		return nil
	}

	targetName := extractEntitySymbolName(req.EntityKey)
	if targetName == "" {
		return nil
	}

	var callerSites []codegraph.RefSite
	refIdx, err := c.LoadRefIndex()
	if (err != nil || refIdx == nil) && c.Repo != nil && c.Repo.RootDir != "" {
		refIdx, _ = codegraph.LoadOrBuildRefIndex(c.Repo)
	}
	if refIdx != nil {
		callerSites = append(callerSites, refIdx.DependentsByName(targetName)...)
	}

	// Also consult persisted cross-package XrefIndex if present.
	if xrefIdx, xErr := c.LoadXrefIndex(); xErr == nil && xrefIdx != nil {
		suffix := "." + targetName
		for qualName, sites := range xrefIdx.Refs {
			if qualName == targetName || strings.HasSuffix(qualName, suffix) {
				for _, s := range sites {
					callerSites = append(callerSites, codegraph.RefSite{
						FromEntity: s.Entity,
						File:       s.File,
						Line:       s.Line,
					})
				}
			}
		}
	}

	if len(callerSites) == 0 {
		return nil
	}

	byKey := make(map[string]CallerLeaseImpact)
	for _, cl := range otherClaims {
		claimSym := extractEntitySymbolName(cl.EntityKey)
		claimFile := filepath.ToSlash(cl.File)
		for _, site := range callerSites {
			if !callerSiteMatchesClaim(site, cl, claimSym, claimFile) {
				continue
			}
			dedupeKey := cl.EntityKey + "\x00" + cl.Agent
			prev, exists := byKey[dedupeKey]
			if !exists || (site.Line > 0 && (prev.CallerLine == 0 || site.Line < prev.CallerLine)) {
				callerFile := cl.File
				if callerFile == "" {
					callerFile = site.File
				}
				byKey[dedupeKey] = CallerLeaseImpact{
					CallerEntityKey: cl.EntityKey,
					CallerFile:      callerFile,
					CallerLine:      site.Line,
					AgentID:         cl.Agent,
					AgentName:       cl.AgentName,
					ClaimMode:       cl.Mode,
				}
			}
		}
	}

	if len(byKey) == 0 {
		return nil
	}

	impacts := make([]CallerLeaseImpact, 0, len(byKey))
	for _, imp := range byKey {
		impacts = append(impacts, imp)
	}
	sort.Slice(impacts, func(i, j int) bool {
		if impacts[i].CallerFile != impacts[j].CallerFile {
			return impacts[i].CallerFile < impacts[j].CallerFile
		}
		if impacts[i].CallerEntityKey != impacts[j].CallerEntityKey {
			return impacts[i].CallerEntityKey < impacts[j].CallerEntityKey
		}
		return impacts[i].AgentID < impacts[j].AgentID
	})
	return impacts
}

func callerSiteMatchesClaim(site codegraph.RefSite, cl ClaimInfo, claimSym, claimFile string) bool {
	if site.FromEntity == cl.EntityKey {
		return true
	}
	siteSym := extractEntitySymbolName(site.FromEntity)
	if claimSym == "" || siteSym == "" || claimSym != siteSym {
		return false
	}
	siteFile := filepath.ToSlash(site.File)
	if claimFile != "" && siteFile != "" && claimFile != siteFile {
		return false
	}
	return true
}

// extractEntitySymbolName extracts the bare declaration symbol name from a
// graft entity identity key, export key, or qualified name.
func extractEntitySymbolName(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	if idx := strings.Index(key, "#sub:"); idx >= 0 {
		key = key[:idx]
	}
	name := extractNameFromKey(key)
	if idx := strings.LastIndex(name, "."); idx >= 0 && idx+1 < len(name) {
		name = name[idx+1:]
	}
	return strings.TrimSpace(name)
}

// ReleaseClaim removes a claim using the two-step tombstone protocol:
// 1. Write tombstone blob (empty Agent) via CAS -- crash-safe marker
// 2. Delete ref via DeleteRefCAS
// If step 1 succeeds but step 2 fails (crash), GC cleans up tombstones.
func (c *Coordinator) ReleaseClaim(keyHash string) error {
	return c.releaseClaim(keyHash, "")
}

// ReleaseClaimIfOwned removes a claim only if it is still owned by expectedAgent.
// If the claim has already been released or transferred to another agent, it is
// left untouched and nil is returned.
func (c *Coordinator) ReleaseClaimIfOwned(keyHash, expectedAgent string) error {
	if strings.TrimSpace(expectedAgent) == "" {
		return fmt.Errorf("expected agent ID is required")
	}
	return c.releaseClaim(keyHash, expectedAgent)
}

func (c *Coordinator) releaseClaim(keyHash, expectedAgent string) error {
	ref := refPath("claims", keyHash)
	oldHash, err := c.Repo.ResolveRef(ref)
	if err != nil {
		return nil // already released
	}

	// Step 1: Write tombstone (empty Agent field)
	var existing ClaimInfo
	if err := c.readJSONBlob(oldHash, &existing); err != nil {
		return err
	}
	if expectedAgent != "" && existing.Agent != expectedAgent {
		return nil // transferred or re-claimed by another agent
	}
	releasedEntityKey := existing.EntityKey
	releasedFile := existing.File

	existing.Agent = ""
	existing.AgentName = ""
	tombstoneHash, err := c.writeJSONBlob(existing)
	if err != nil {
		return err
	}
	if err := c.Repo.UpdateRefCAS(ref, tombstoneHash, oldHash); err != nil {
		if expectedAgent != "" && errors.Is(err, graftrepo.ErrRefCASMismatch) {
			return nil // concurrent mutation (e.g. transfer/re-claim)
		}
		return fmt.Errorf("write tombstone: %w", err)
	}

	// Step 2: Delete the ref
	if err := c.Repo.DeleteRefCAS(ref, tombstoneHash); err != nil {
		if expectedAgent != "" && errors.Is(err, graftrepo.ErrRefCASMismatch) {
			return nil
		}
		return err
	}

	_ = c.PublishToFeed("claim_released", map[string]any{
		"entity_key": releasedEntityKey,
		"file":       releasedFile,
		"reason":     "released",
	})
	return nil
}

// TransferClaim atomically transfers a claim from the current owner to a target agent.
// Caller must own the claim (verified via CAS).
func (c *Coordinator) TransferClaim(keyHash, fromAgentID, toAgentID string) error {
	ref := refPath("claims", keyHash)
	oldHash, err := c.Repo.ResolveRef(ref)
	if err != nil {
		return fmt.Errorf("claim not found: %w", err)
	}

	var existing ClaimInfo
	if err := c.readJSONBlob(oldHash, &existing); err != nil {
		return err
	}
	if existing.Agent != fromAgentID {
		return fmt.Errorf("claim owned by %s, not %s", existing.Agent, fromAgentID)
	}

	// Update owner to target agent
	targetAgent, err := c.GetAgent(toAgentID)
	if err != nil {
		return fmt.Errorf("target agent: %w", err)
	}
	existing.Agent = toAgentID
	existing.AgentName = targetAgent.Name
	existing.ClaimedAt = time.Now().UTC()

	newHash, err := c.writeJSONBlob(existing)
	if err != nil {
		return err
	}
	return c.Repo.UpdateRefCAS(ref, newHash, oldHash)
}

// ClaimsForFile returns all claims touching entities in a given file.
func (c *Coordinator) ClaimsForFile(filePath string) ([]ClaimInfo, error) {
	all, err := c.ListClaims()
	if err != nil {
		return nil, err
	}
	var matching []ClaimInfo
	for _, cl := range all {
		if cl.File == filePath {
			matching = append(matching, cl)
		}
	}
	return matching, nil
}

// ListClaims returns all active editing claims, filtering out crash-safe
// tombstone markers (Agent == "") left by interrupted ReleaseClaim operations.
func (c *Coordinator) ListClaims() ([]ClaimInfo, error) {
	refs, err := c.Repo.ListRefs("coord/claims")
	if err != nil {
		return nil, fmt.Errorf("list claim refs: %w", err)
	}

	var claims []ClaimInfo
	for _, h := range refs {
		var info ClaimInfo
		if err := c.readJSONBlob(h, &info); err != nil {
			continue
		}
		if info.Agent == "" {
			continue
		}
		claims = append(claims, info)
	}
	return claims, nil
}

// ListWatches returns all active watch claims.
func (c *Coordinator) ListWatches() ([]ClaimInfo, error) {
	refs, err := c.Repo.ListRefs("coord/watches")
	if err != nil {
		return nil, fmt.Errorf("list watch refs: %w", err)
	}

	var watches []ClaimInfo
	for _, h := range refs {
		var info ClaimInfo
		if err := c.readJSONBlob(h, &info); err != nil {
			continue
		}
		watches = append(watches, info)
	}
	return watches, nil
}

// ResolveEntityFile attempts to find the file path for an entity key
// by looking it up in the export index. Returns empty string if not found.
func (c *Coordinator) ResolveEntityFile(entityKey string) string {
	idx, err := c.LoadExportIndex()
	if err != nil {
		return ""
	}
	for _, pkg := range idx.Packages {
		for key, entity := range pkg {
			if key == entityKey {
				return entity.File
			}
		}
	}
	return ""
}

// ReleaseWatch removes a watch claim for a specific agent.
func (c *Coordinator) ReleaseWatch(keyHash, agentID string) error {
	ref := refPath("watches", keyHash, sanitizeClaimRefSegment(agentID))
	oldHash, err := c.Repo.ResolveRef(ref)
	if err != nil {
		return nil // already released
	}
	return c.Repo.DeleteRefCAS(ref, oldHash)
}
