package coordd

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/odvcencio/graft/pkg/entity"
	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/repo"
)

// CollisionKind classifies a speculative pairwise merge finding between two
// concurrent agent draft trees before either commits.
type CollisionKind string

const (
	KindConflict          CollisionKind = "conflict"
	KindSemanticDuplicate CollisionKind = "semantic_duplicate"
	KindCrossFileMove     CollisionKind = "cross_file_move"
)

// CellStatus summarizes the speculative merge outcome for an unordered pair of
// active agents in the matrix.
type CellStatus string

const (
	CellStatusClean    CellStatus = "clean"
	CellStatusConflict CellStatus = "conflict"
	CellStatusAdvisory CellStatus = "advisory"
)

// SpeculativeEntityConflict captures an entity-level merge conflict inside a
// specific file path.
type SpeculativeEntityConflict struct {
	Path     string            `json:"path"`
	Key      string            `json:"key"`
	Name     string            `json:"name"`
	Kind     entity.EntityKind `json:"kind"`
	DeclKind string            `json:"decl_kind,omitempty"`
	Type     string            `json:"type"`
}

// SpeculativeCollision represents a concrete conflict or semantic advisory
// discovered by running a speculative 3-way tree merge between two active
// agents' draft trees.
type SpeculativeCollision struct {
	ID                string                          `json:"id"`
	Kind              CollisionKind                   `json:"kind"`
	BaseTree          object.Hash                     `json:"base_tree"`
	AgentA            string                          `json:"agent_a"`
	AgentB            string                          `json:"agent_b"`
	TreeA             object.Hash                     `json:"tree_a"`
	TreeB             object.Hash                     `json:"tree_b"`
	Message           string                          `json:"message"`
	ConflictingPaths  []string                        `json:"conflicting_paths,omitempty"`
	EntityConflicts   []SpeculativeEntityConflict     `json:"entity_conflicts,omitempty"`
	SemanticDuplicate *repo.SemanticDuplicateAdvisory `json:"semantic_duplicate,omitempty"`
	CrossFileMove     *repo.CrossFileMoveResolution   `json:"cross_file_move,omitempty"`
	DetectedAt        time.Time                       `json:"detected_at"`
}

// AgentDraftSummary describes an active agent's latest draft tree tracked by
// the speculative merge matrix.
type AgentDraftSummary struct {
	AgentID   string      `json:"agent_id"`
	TreeHash  object.Hash `json:"tree_hash"`
	UpdatedAt time.Time   `json:"updated_at"`
}

// MatrixCell captures the pairwise speculative merge status between AgentA and
// AgentB (canonicalized with AgentA < AgentB).
type MatrixCell struct {
	AgentA     string                 `json:"agent_a"`
	AgentB     string                 `json:"agent_b"`
	TreeA      object.Hash            `json:"tree_a"`
	TreeB      object.Hash            `json:"tree_b"`
	Status     CellStatus             `json:"status"`
	Collisions []SpeculativeCollision `json:"collisions,omitempty"`
	CheckedAt  time.Time              `json:"checked_at"`
}

// MatrixSnapshot is a point-in-time immutable view of the SpeculativeMergeMatrix.
type MatrixSnapshot struct {
	BaseTree   object.Hash            `json:"base_tree,omitempty"`
	Agents     []AgentDraftSummary    `json:"agents"`
	Cells      []MatrixCell           `json:"cells"`
	Collisions []SpeculativeCollision `json:"collisions,omitempty"`
	UpdatedAt  time.Time              `json:"updated_at"`
}

// Cell looks up the pairwise matrix cell for agentA and agentB regardless of
// argument order.
func (s MatrixSnapshot) Cell(agentA, agentB string) (MatrixCell, bool) {
	a, b := canonicalPair(agentA, agentB)
	for _, cell := range s.Cells {
		if cell.AgentA == a && cell.AgentB == b {
			return cell, true
		}
	}
	return MatrixCell{}, false
}

type agentDraftEntry struct {
	treeHash  object.Hash
	seq       uint64
	updatedAt time.Time
}

type pairKey struct {
	agentA string
	agentB string
}

type matrixCellEntry struct {
	cell MatrixCell
	seqA uint64
	seqB uint64
}

// SpeculativeMergeMatrix continuously maintains an N x N pairwise speculative
// merge table across active agents' staged/draft trees using Layer 1's pure
// object-store repo.MergeTrees.
type SpeculativeMergeMatrix struct {
	mu          sync.RWMutex
	repo        *repo.Repo
	onCollision func(SpeculativeCollision)
	baseTree    object.Hash
	seq         uint64
	drafts      map[string]agentDraftEntry
	cells       map[pairKey]matrixCellEntry
	updatedAt   time.Time
}

// NewSpeculativeMergeMatrix constructs a thread-safe speculative merge matrix
// bound to r and an optional collision callback invoked outside the matrix lock.
func NewSpeculativeMergeMatrix(r *repo.Repo, onCollision func(SpeculativeCollision)) *SpeculativeMergeMatrix {
	return &SpeculativeMergeMatrix{
		repo:        r,
		onCollision: onCollision,
		drafts:      make(map[string]agentDraftEntry),
		cells:       make(map[pairKey]matrixCellEntry),
	}
}

// SetBaseTree updates the common ancestor base tree used for pairwise
// speculative merges. If the base tree changes, cached pairwise cells are
// invalidated so subsequent snapshots never expose stale results.
func (m *SpeculativeMergeMatrix) SetBaseTree(treeHash object.Hash) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.baseTree == treeHash {
		return
	}
	m.baseTree = treeHash
	m.cells = make(map[pairKey]matrixCellEntry)
	m.updatedAt = time.Now().UTC()
}

// BaseTree returns the currently configured base tree hash.
func (m *SpeculativeMergeMatrix) BaseTree() object.Hash {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.baseTree
}

// RemoveAgent unregisters agentID and removes all pairwise cells involving it.
func (m *SpeculativeMergeMatrix) RemoveAgent(agentID string) {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.drafts[agentID]; !ok {
		return
	}
	delete(m.drafts, agentID)
	for key := range m.cells {
		if key.agentA == agentID || key.agentB == agentID {
			delete(m.cells, key)
		}
	}
	m.updatedAt = time.Now().UTC()
}

// UpdateAgentDraft registers or updates agentID's draft tree hash and
// immediately runs pairwise speculative merges against every other active
// agent's draft tree.
func (m *SpeculativeMergeMatrix) UpdateAgentDraft(agentID string, draftTreeHash object.Hash) ([]SpeculativeCollision, error) {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return nil, fmt.Errorf("speculative merge matrix: agent ID is required")
	}
	if strings.TrimSpace(string(draftTreeHash)) == "" {
		return nil, fmt.Errorf("speculative merge matrix: draft tree hash is required")
	}
	if m.repo == nil {
		return nil, fmt.Errorf("speculative merge matrix: nil repository")
	}

	// Validate draft tree exists in the object store BEFORE mutating m.drafts
	// so an invalid hash can never poison active matrix state.
	if _, err := m.repo.Store.ReadTree(draftTreeHash); err != nil {
		return nil, fmt.Errorf("speculative merge matrix: invalid draft tree %s: %w", draftTreeHash, err)
	}

	type peerSnapshot struct {
		agentID  string
		treeHash object.Hash
		seq      uint64
	}

	now := time.Now().UTC()

	m.mu.Lock()
	baseTree := m.baseTree
	if baseTree == "" {
		if resolved, err := resolveHeadTreeHash(m.repo); err == nil && resolved != "" {
			m.baseTree = resolved
			baseTree = resolved
		}
	}
	if baseTree == "" {
		m.mu.Unlock()
		return nil, fmt.Errorf("speculative merge matrix: base tree is not set")
	}

	m.seq++
	mySeq := m.seq
	m.drafts[agentID] = agentDraftEntry{
		treeHash:  draftTreeHash,
		seq:       mySeq,
		updatedAt: now,
	}
	m.updatedAt = now

	peers := make([]peerSnapshot, 0, len(m.drafts))
	for otherID, entry := range m.drafts {
		if otherID == agentID {
			continue
		}
		peers = append(peers, peerSnapshot{
			agentID:  otherID,
			treeHash: entry.treeHash,
			seq:      entry.seq,
		})
	}
	onCollision := m.onCollision
	m.mu.Unlock()

	type computedCell struct {
		key      pairKey
		otherID  string
		otherSeq uint64
		seqA     uint64
		seqB     uint64
		cell     MatrixCell
	}

	const maxLeapfrogRounds = 8
	finalByPair := make(map[pairKey][]SpeculativeCollision)

	for round := 0; round < maxLeapfrogRounds && len(peers) > 0; round++ {
		sort.Slice(peers, func(i, j int) bool {
			return peers[i].agentID < peers[j].agentID
		})

		computed := make([]computedCell, 0, len(peers))
		for _, peer := range peers {
			a, b := canonicalPair(agentID, peer.agentID)
			treeA, treeB := draftTreeHash, peer.treeHash
			seqA, seqB := mySeq, peer.seq
			if a != agentID {
				treeA, treeB = peer.treeHash, draftTreeHash
				seqA, seqB = peer.seq, mySeq
			}

			res, err := m.repo.MergeTrees(baseTree, treeA, treeB)
			if err != nil {
				return nil, fmt.Errorf("speculative merge (%s vs %s): %w", a, b, err)
			}

			checkedAt := time.Now().UTC()
			collisions := classifyTreeMergeCollisions(baseTree, a, b, treeA, treeB, res, checkedAt)
			status := deriveCellStatus(res, collisions)

			computed = append(computed, computedCell{
				key:      pairKey{agentA: a, agentB: b},
				otherID:  peer.agentID,
				otherSeq: peer.seq,
				seqA:     seqA,
				seqB:     seqB,
				cell: MatrixCell{
					AgentA:     a,
					AgentB:     b,
					TreeA:      treeA,
					TreeB:      treeB,
					Status:     status,
					Collisions: collisions,
					CheckedAt:  checkedAt,
				},
			})
		}

		var nextPeers []peerSnapshot
		queued := make(map[string]struct{})

		m.mu.Lock()
		if m.baseTree != baseTree {
			m.mu.Unlock()
			break
		}
		curSelf, selfOK := m.drafts[agentID]
		if !selfOK || curSelf.seq != mySeq {
			m.mu.Unlock()
			break
		}

		for _, item := range computed {
			curOther, otherOK := m.drafts[item.otherID]
			if !otherOK {
				delete(finalByPair, item.key)
				continue
			}

			// Commit monotonically by per-cell (seqA, seqB) so concurrent
			// leapfrog updates never drop cells and never regress newer state.
			existing, hasExisting := m.cells[item.key]
			if !hasExisting || (item.seqA >= existing.seqA && item.seqB >= existing.seqB) {
				m.cells[item.key] = matrixCellEntry{
					cell: cloneMatrixCell(item.cell),
					seqA: item.seqA,
					seqB: item.seqB,
				}
				m.updatedAt = item.cell.CheckedAt
				clonedCols := make([]SpeculativeCollision, len(item.cell.Collisions))
				for i, c := range item.cell.Collisions {
					clonedCols[i] = cloneSpeculativeCollision(c)
				}
				finalByPair[item.key] = clonedCols
			}

			// If the peer advanced while we were merging, recompute against
			// its latest draft so the cell converges instead of staying stale.
			if curOther.seq != item.otherSeq {
				if _, seen := queued[item.otherID]; !seen {
					queued[item.otherID] = struct{}{}
					nextPeers = append(nextPeers, peerSnapshot{
						agentID:  item.otherID,
						treeHash: curOther.treeHash,
						seq:      curOther.seq,
					})
				}
			}
		}

		// Also catch any peer that joined mid-merge while agentID stayed at mySeq.
		for otherID, entry := range m.drafts {
			if otherID == agentID {
				continue
			}
			a, b := canonicalPair(agentID, otherID)
			key := pairKey{agentA: a, agentB: b}
			existing, hasExisting := m.cells[key]
			wantSeqA, wantSeqB := mySeq, entry.seq
			if a != agentID {
				wantSeqA, wantSeqB = entry.seq, mySeq
			}
			if !hasExisting || existing.seqA < wantSeqA || existing.seqB < wantSeqB {
				if _, seen := queued[otherID]; !seen {
					queued[otherID] = struct{}{}
					nextPeers = append(nextPeers, peerSnapshot{
						agentID:  otherID,
						treeHash: entry.treeHash,
						seq:      entry.seq,
					})
				}
			}
		}
		m.mu.Unlock()

		peers = nextPeers
	}

	var emitted []SpeculativeCollision
	for _, cols := range finalByPair {
		emitted = append(emitted, cols...)
	}
	sortCollisions(emitted)
	if onCollision != nil {
		for _, c := range emitted {
			onCollision(cloneSpeculativeCollision(c))
		}
	}
	return emitted, nil
}

// Snapshot returns a deep-copied, deterministically ordered snapshot of all
// active agents, pairwise cell statuses, and active collisions.
func (m *SpeculativeMergeMatrix) Snapshot() MatrixSnapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()

	agents := make([]AgentDraftSummary, 0, len(m.drafts))
	for id, entry := range m.drafts {
		agents = append(agents, AgentDraftSummary{
			AgentID:   id,
			TreeHash:  entry.treeHash,
			UpdatedAt: entry.updatedAt,
		})
	}
	sort.Slice(agents, func(i, j int) bool {
		return agents[i].AgentID < agents[j].AgentID
	})

	cells := make([]MatrixCell, 0, len(m.cells))
	var collisions []SpeculativeCollision
	for _, entry := range m.cells {
		cloned := cloneMatrixCell(entry.cell)
		cells = append(cells, cloned)
		for _, c := range cloned.Collisions {
			collisions = append(collisions, cloneSpeculativeCollision(c))
		}
	}
	sort.Slice(cells, func(i, j int) bool {
		if cells[i].AgentA != cells[j].AgentA {
			return cells[i].AgentA < cells[j].AgentA
		}
		return cells[i].AgentB < cells[j].AgentB
	})
	sortCollisions(collisions)

	return MatrixSnapshot{
		BaseTree:   m.baseTree,
		Agents:     agents,
		Cells:      cells,
		Collisions: collisions,
		UpdatedAt:  m.updatedAt,
	}
}

func classifyTreeMergeCollisions(
	baseTree object.Hash,
	agentA, agentB string,
	treeA, treeB object.Hash,
	res *repo.TreeMergeResult,
	detectedAt time.Time,
) []SpeculativeCollision {
	if res == nil {
		return nil
	}

	var collisions []SpeculativeCollision

	if res.HasConflicts {
		pathSet := make(map[string]struct{})
		for _, p := range res.ConflictDetails {
			if p != "" {
				pathSet[p] = struct{}{}
			}
		}
		var entityConflicts []SpeculativeEntityConflict
		for _, f := range res.Files {
			if f.Status == "conflict" || f.Conflicts > 0 || len(f.EntityConflicts) > 0 {
				if f.Path != "" {
					pathSet[f.Path] = struct{}{}
				}
				for _, ec := range f.EntityConflicts {
					entityConflicts = append(entityConflicts, SpeculativeEntityConflict{
						Path:     f.Path,
						Key:      ec.Key,
						Name:     ec.Name,
						Kind:     ec.Kind,
						DeclKind: ec.DeclKind,
						Type:     ec.Type,
					})
				}
			}
		}
		paths := make([]string, 0, len(pathSet))
		for p := range pathSet {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		sort.Slice(entityConflicts, func(i, j int) bool {
			if entityConflicts[i].Path != entityConflicts[j].Path {
				return entityConflicts[i].Path < entityConflicts[j].Path
			}
			if entityConflicts[i].Key != entityConflicts[j].Key {
				return entityConflicts[i].Key < entityConflicts[j].Key
			}
			return entityConflicts[i].Type < entityConflicts[j].Type
		})

		msg := fmt.Sprintf("speculative merge conflict between %s and %s in %s", agentA, agentB, strings.Join(paths, ", "))
		if len(entityConflicts) > 0 {
			names := make([]string, 0, len(entityConflicts))
			for _, ec := range entityConflicts {
				label := ec.Name
				if label == "" {
					label = ec.Key
				}
				names = append(names, fmt.Sprintf("%s::%s(%s)", ec.Path, label, ec.Type))
			}
			msg = fmt.Sprintf("speculative merge conflict between %s and %s: %s", agentA, agentB, strings.Join(names, "; "))
		}

		c := SpeculativeCollision{
			Kind:             KindConflict,
			BaseTree:         baseTree,
			AgentA:           agentA,
			AgentB:           agentB,
			TreeA:            treeA,
			TreeB:            treeB,
			Message:          msg,
			ConflictingPaths: paths,
			EntityConflicts:  entityConflicts,
			DetectedAt:       detectedAt,
		}
		c.ID = collisionFingerprint(c)
		collisions = append(collisions, c)
	}

	for _, dup := range res.SemanticDuplicates {
		dupCopy := dup
		msg := dupCopy.AdvisoryMessage
		if msg == "" {
			msg = fmt.Sprintf(
				"semantic duplicate candidate between %s (%s::%s) and %s (%s::%s), cosine %.2f",
				agentA, dupCopy.OursPath, dupCopy.OursName,
				agentB, dupCopy.TheirsPath, dupCopy.TheirsName,
				dupCopy.CosineSim,
			)
		}
		c := SpeculativeCollision{
			Kind:              KindSemanticDuplicate,
			BaseTree:          baseTree,
			AgentA:            agentA,
			AgentB:            agentB,
			TreeA:             treeA,
			TreeB:             treeB,
			Message:           msg,
			SemanticDuplicate: &dupCopy,
			DetectedAt:        detectedAt,
		}
		c.ID = collisionFingerprint(c)
		collisions = append(collisions, c)
	}

	for _, mv := range res.CrossFileMoves {
		mvCopy := mv
		mover, editor := agentA, agentB
		if mvCopy.MovedBy == "theirs" {
			mover, editor = agentB, agentA
		}
		msg := fmt.Sprintf(
			"cross-file move advisory: %s moved %s from %s to %s while %s edited it (match=%s, conflict=%v)",
			mover, mvCopy.Name, mvCopy.FromPath, mvCopy.ToPath, editor, mvCopy.MatchTier, mvCopy.HasConflict,
		)
		c := SpeculativeCollision{
			Kind:          KindCrossFileMove,
			BaseTree:      baseTree,
			AgentA:        agentA,
			AgentB:        agentB,
			TreeA:         treeA,
			TreeB:         treeB,
			Message:       msg,
			CrossFileMove: &mvCopy,
			DetectedAt:    detectedAt,
		}
		c.ID = collisionFingerprint(c)
		collisions = append(collisions, c)
	}

	sortCollisions(collisions)
	return collisions
}

func deriveCellStatus(res *repo.TreeMergeResult, collisions []SpeculativeCollision) CellStatus {
	if res != nil && res.HasConflicts {
		return CellStatusConflict
	}
	for _, c := range collisions {
		if c.Kind == KindConflict {
			return CellStatusConflict
		}
	}
	if len(collisions) > 0 {
		return CellStatusAdvisory
	}
	return CellStatusClean
}

func collisionFingerprint(c SpeculativeCollision) string {
	var b strings.Builder
	b.WriteString(string(c.Kind))
	b.WriteByte('|')
	b.WriteString(string(c.BaseTree))
	b.WriteByte('|')
	b.WriteString(c.AgentA)
	b.WriteByte('|')
	b.WriteString(c.AgentB)
	switch c.Kind {
	case KindConflict:
		b.WriteByte('|')
		b.WriteString(strings.Join(c.ConflictingPaths, ","))
		for _, ec := range c.EntityConflicts {
			b.WriteByte('|')
			b.WriteString(ec.Path)
			b.WriteByte(':')
			b.WriteString(ec.Key)
			b.WriteByte(':')
			b.WriteString(ec.Type)
		}
	case KindSemanticDuplicate:
		if c.SemanticDuplicate != nil {
			b.WriteByte('|')
			b.WriteString(c.SemanticDuplicate.Code)
			b.WriteByte('|')
			b.WriteString(c.SemanticDuplicate.OursPath)
			b.WriteByte(':')
			b.WriteString(c.SemanticDuplicate.OursKey)
			b.WriteByte('|')
			b.WriteString(c.SemanticDuplicate.TheirsPath)
			b.WriteByte(':')
			b.WriteString(c.SemanticDuplicate.TheirsKey)
		}
	case KindCrossFileMove:
		if c.CrossFileMove != nil {
			b.WriteByte('|')
			b.WriteString(c.CrossFileMove.FromPath)
			b.WriteString("->")
			b.WriteString(c.CrossFileMove.ToPath)
			b.WriteByte('|')
			b.WriteString(c.CrossFileMove.IdentityKey)
			b.WriteByte('|')
			b.WriteString(c.CrossFileMove.MovedBy)
		}
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:12])
}

func canonicalPair(a, b string) (string, string) {
	if a <= b {
		return a, b
	}
	return b, a
}

func resolveHeadTreeHash(r *repo.Repo) (object.Hash, error) {
	if r == nil {
		return "", fmt.Errorf("nil repo")
	}
	commitHash, err := r.ResolveTreeish("HEAD")
	if err != nil {
		return "", err
	}
	commit, err := r.Store.ReadCommit(commitHash)
	if err != nil {
		return "", err
	}
	return commit.TreeHash, nil
}

func sortCollisions(collisions []SpeculativeCollision) {
	sort.Slice(collisions, func(i, j int) bool {
		if collisions[i].AgentA != collisions[j].AgentA {
			return collisions[i].AgentA < collisions[j].AgentA
		}
		if collisions[i].AgentB != collisions[j].AgentB {
			return collisions[i].AgentB < collisions[j].AgentB
		}
		if collisions[i].Kind != collisions[j].Kind {
			return collisions[i].Kind < collisions[j].Kind
		}
		return collisions[i].ID < collisions[j].ID
	})
}

func cloneSpeculativeCollision(c SpeculativeCollision) SpeculativeCollision {
	cp := c
	if len(c.ConflictingPaths) > 0 {
		cp.ConflictingPaths = append([]string(nil), c.ConflictingPaths...)
	}
	if len(c.EntityConflicts) > 0 {
		cp.EntityConflicts = append([]SpeculativeEntityConflict(nil), c.EntityConflicts...)
	}
	if c.SemanticDuplicate != nil {
		dup := *c.SemanticDuplicate
		cp.SemanticDuplicate = &dup
	}
	if c.CrossFileMove != nil {
		mv := *c.CrossFileMove
		cp.CrossFileMove = &mv
	}
	return cp
}

func cloneMatrixCell(cell MatrixCell) MatrixCell {
	cp := cell
	if len(cell.Collisions) > 0 {
		cp.Collisions = make([]SpeculativeCollision, len(cell.Collisions))
		for i, c := range cell.Collisions {
			cp.Collisions[i] = cloneSpeculativeCollision(c)
		}
	}
	return cp
}
