package coordd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/repo"
)

const integrationRefPrefix = "refs/coord/integration/"
const recentIntegrationReceipts = 20

// VerifyFunc verifies an object-store commit and the paths it changes.
type VerifyFunc func(ctx context.Context, candidateCommit object.Hash, touchedPaths []string) error

type IntegrationQueueOptions struct {
	VerifyFunc VerifyFunc
}

type IntegrationRunOptions struct {
	TargetRef string
	DryRun    bool
	Agents    []string
}

type IntegrationReceipt struct {
	Timestamp          time.Time   `json:"timestamp"`
	TargetRef          string      `json:"target_ref"`
	IntegrationRef     string      `json:"integration_ref"`
	Status             string      `json:"status"`
	DryRun             bool        `json:"dry_run"`
	BaseCommit         object.Hash `json:"base_commit,omitempty"`
	PreviousTip        object.Hash `json:"previous_tip,omitempty"`
	IncludedAgents     []string    `json:"included_agents"`
	SkippedAgents      []string    `json:"skipped_conflicting_agents"`
	ConflictingAgent   string      `json:"conflicting_agent,omitempty"`
	ConflictPaths      []string    `json:"conflict_paths,omitempty"`
	TouchedPaths       []string    `json:"touched_paths,omitempty"`
	VerificationResult string      `json:"verification_result"`
	CandidateCommit    object.Hash `json:"candidate_commit,omitempty"`
	ResultingCommit    object.Hash `json:"resulting_commit,omitempty"`
	Error              string      `json:"error,omitempty"`
}

type IntegrationQueueStatus struct {
	TargetRef      string               `json:"target_ref"`
	IntegrationRef string               `json:"integration_ref"`
	Tip            object.Hash          `json:"tip"`
	Receipts       []IntegrationReceipt `json:"receipts"`
}

// IntegrationQueue builds and verifies candidate commits from a matrix snapshot
// and publishes successful candidates to a dedicated coordination ref.
type IntegrationQueue struct {
	repo   *repo.Repo
	matrix *SpeculativeMergeMatrix
	verify VerifyFunc
}

func NewIntegrationQueue(r *repo.Repo, matrix *SpeculativeMergeMatrix, opts IntegrationQueueOptions) *IntegrationQueue {
	return &IntegrationQueue{repo: r, matrix: matrix, verify: opts.VerifyFunc}
}

// integrationRefs accepts a branch name or its full branch or integration ref.
func integrationRefs(target string) (string, string, error) {
	name := strings.TrimSpace(target)
	if name == "" {
		name = "main"
	}
	if strings.HasPrefix(name, "refs/") {
		switch {
		case strings.HasPrefix(name, "refs/heads/"):
			name = strings.TrimPrefix(name, "refs/heads/")
		case strings.HasPrefix(name, integrationRefPrefix):
			name = strings.TrimPrefix(name, integrationRefPrefix)
		default:
			return "", "", fmt.Errorf("invalid integration target %q", target)
		}
	}
	for _, segment := range strings.Split(name, "/") {
		if segment == "" || strings.HasPrefix(segment, ".") || strings.HasSuffix(segment, ".") ||
			strings.HasSuffix(segment, ".lock") || strings.Contains(segment, "..") ||
			strings.Contains(segment, "@{") || strings.ContainsAny(segment, "~^:?*[\\") ||
			strings.ContainsFunc(segment, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return "", "", fmt.Errorf("invalid integration target %q", target)
		}
	}
	return "refs/heads/" + name, integrationRefPrefix + name, nil
}

func (q *IntegrationQueue) tip(ref string) (object.Hash, error) {
	tip, err := q.repo.ResolveRef(ref)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return tip, err
}

// Status returns the current integration ref tip and the latest receipts for
// the target, newest first.
func (q *IntegrationQueue) Status(targetRef string) (*IntegrationQueueStatus, error) {
	target, ref, err := integrationRefs(targetRef)
	if err != nil {
		return nil, err
	}
	tip, err := q.tip(ref)
	if err != nil {
		return nil, err
	}
	history, err := q.readReceipts()
	if err != nil {
		return nil, err
	}
	status := &IntegrationQueueStatus{
		TargetRef: target, IntegrationRef: ref, Tip: tip, Receipts: []IntegrationReceipt{},
	}
	for i := len(history) - 1; i >= 0 && len(status.Receipts) < recentIntegrationReceipts; i-- {
		if history[i].IntegrationRef == ref {
			status.Receipts = append(status.Receipts, history[i])
		}
	}
	return status, nil
}

// Run selects a deterministic maximal batch and attempts to integrate it.
// Merge conflicts and verification failures are returned as receipt statuses.
// Dry runs verify the candidate and omit ref and receipt writes.
func (q *IntegrationQueue) Run(ctx context.Context, opts IntegrationRunOptions) (*IntegrationReceipt, error) {
	target, ref, err := integrationRefs(opts.TargetRef)
	if err != nil {
		return nil, err
	}
	tip, err := q.tip(ref)
	if err != nil {
		return nil, err
	}
	receipt := &IntegrationReceipt{
		TargetRef: target, IntegrationRef: ref, PreviousTip: tip, ResultingCommit: tip,
		DryRun: opts.DryRun, IncludedAgents: []string{}, SkippedAgents: []string{},
		VerificationResult: "not_run",
	}

	runErr := q.prepareCandidate(ctx, opts.Agents, receipt)
	if runErr != nil {
		receipt.Status, receipt.Error = "failed", runErr.Error()
	}
	if opts.DryRun {
		receipt.Timestamp = time.Now().UTC()
		return receipt, runErr
	}
	return receipt, errors.Join(runErr, q.publishReceipt(ctx, receipt))
}

func (q *IntegrationQueue) prepareCandidate(ctx context.Context, filter []string, receipt *IntegrationReceipt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if q.matrix == nil {
		return fmt.Errorf("integration queue: missing speculative merge matrix")
	}
	snapshot := q.matrix.Snapshot()
	batch, err := q.selectBatch(ctx, snapshot, filter, receipt)
	if err != nil {
		return err
	}
	if len(batch) == 0 {
		receipt.Status = "no_changes"
		return nil
	}

	tip := receipt.PreviousTip
	if tip == "" {
		tip, err = q.repo.ResolveRef(receipt.TargetRef)
		if err != nil {
			return err
		}
	}
	receipt.BaseCommit = tip
	base, err := q.repo.Store.ReadCommit(tip)
	if err != nil {
		return err
	}

	mergedTree := base.TreeHash
	parents := []object.Hash{tip}
	for _, agent := range batch {
		if err := ctx.Err(); err != nil {
			return err
		}
		ancestor := snapshot.BaseTree
		draft, err := q.draftCommit(agent)
		if err != nil {
			return err
		}
		if draft != "" {
			mergeBase, err := q.repo.FindMergeBase(tip, draft)
			if err != nil {
				return err
			}
			if mergeBase == draft {
				continue
			}
			if mergeBase == "" {
				return fmt.Errorf("draft commit for %q has no common ancestor with %s", agent.AgentID, tip)
			}
			commit, err := q.repo.Store.ReadCommit(mergeBase)
			if err != nil {
				return err
			}
			ancestor = commit.TreeHash
			if !slices.Contains(parents, draft) {
				parents = append(parents, draft)
			}
		}
		mergedTree, err = q.mergeTrees(ancestor, mergedTree, agent.TreeHash)
		var conflict *integrationConflict
		if errors.As(err, &conflict) {
			receipt.Status, receipt.ConflictingAgent = "conflict", agent.AgentID
			receipt.ConflictPaths, receipt.Error = conflict.paths, conflict.Error()
			return nil
		}
		if err != nil {
			return fmt.Errorf("merge draft for %q: %w", agent.AgentID, err)
		}
	}

	receipt.TouchedPaths, err = q.changedPaths(base.TreeHash, mergedTree)
	if err != nil {
		return err
	}
	if len(receipt.TouchedPaths) == 0 && len(parents) == 1 {
		receipt.Status = "no_changes"
		return nil
	}
	receipt.CandidateCommit, err = q.repo.Store.WriteCommit(&object.CommitObj{
		TreeHash: mergedTree, Parents: parents, Author: "graft integration queue",
		Timestamp: time.Now().Unix(), Message: "Integrate agent drafts: " + strings.Join(receipt.IncludedAgents, ", "),
	})
	if err != nil {
		return err
	}

	receipt.VerificationResult = "skipped"
	if q.verify != nil {
		if err := q.verify(ctx, receipt.CandidateCommit, slices.Clone(receipt.TouchedPaths)); err != nil {
			receipt.Status, receipt.VerificationResult, receipt.Error = "verification_failed", "failed", err.Error()
			return nil
		}
		receipt.VerificationResult = "passed"
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	receipt.Status = "ready"
	if receipt.DryRun {
		receipt.Status = "dry_run"
	}
	return nil
}

func (q *IntegrationQueue) selectBatch(ctx context.Context, snap MatrixSnapshot, filter []string, receipt *IntegrationReceipt) ([]AgentDraftSummary, error) {
	allowed := make(map[string]bool, len(filter))
	for _, id := range filter {
		allowed[strings.TrimSpace(id)] = true
	}
	cells := make(map[pairKey]MatrixCell, len(snap.Cells))
	for _, cell := range snap.Cells {
		cells[pairKey{cell.AgentA, cell.AgentB}] = cell
	}

	var batch []AgentDraftSummary
	// Snapshot orders agents by ID. Every skipped agent conflicts with an
	// agent already in the batch, so the result is maximal.
	for _, candidate := range snap.Agents {
		if len(allowed) > 0 && !allowed[candidate.AgentID] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		conflicts := false
		for _, selected := range batch {
			cell, ok := cells[pairKey{selected.AgentID, candidate.AgentID}]
			if ok && cell.TreeA == selected.TreeHash && cell.TreeB == candidate.TreeHash {
				conflicts = cell.Status == CellStatusConflict
			} else {
				// A concurrent matrix update can leave a pair unchecked.
				result, err := q.repo.MergeTrees(snap.BaseTree, selected.TreeHash, candidate.TreeHash)
				if err != nil {
					return nil, err
				}
				conflicts = result.HasConflicts
			}
			if conflicts {
				break
			}
		}
		if conflicts {
			receipt.SkippedAgents = append(receipt.SkippedAgents, candidate.AgentID)
			continue
		}
		batch = append(batch, candidate)
		receipt.IncludedAgents = append(receipt.IncludedAgents, candidate.AgentID)
	}
	return batch, nil
}

// The matrix stores trees. Preserve draft commit ancestry when the current
// draft ref names a commit with the exact tree in the snapshot.
func (q *IntegrationQueue) draftCommit(agent AgentDraftSummary) (object.Hash, error) {
	if agent.AgentID == "." || agent.AgentID == ".." || strings.ContainsAny(agent.AgentID, "/\\\x00") {
		return "", nil
	}
	hash, err := q.tip("refs/coord/drafts/" + agent.AgentID)
	if err != nil || hash == "" || hash == agent.TreeHash {
		return "", err
	}
	commit, err := q.repo.Store.ReadCommit(hash)
	if err == nil && commit.TreeHash == agent.TreeHash {
		return hash, nil
	}
	return "", nil
}

type integrationConflict struct {
	paths []string
}

func (c *integrationConflict) Error() string {
	return "integration merge conflict: " + strings.Join(c.paths, ", ")
}

func (q *IntegrationQueue) mergeTrees(baseTree, oursTree, theirsTree object.Hash) (object.Hash, error) {
	switch {
	case baseTree == theirsTree, oursTree == theirsTree:
		return oursTree, nil
	case baseTree == oursTree:
		return theirsTree, nil
	}
	result, err := q.repo.MergeTrees(baseTree, oursTree, theirsTree)
	if err != nil {
		return "", err
	}
	if result.HasConflicts {
		return "", &integrationConflict{result.ConflictDetails}
	}

	base, err := q.treeEntries(baseTree)
	if err != nil {
		return "", err
	}
	ours, err := q.treeEntries(oursTree)
	if err != nil {
		return "", err
	}
	theirs, err := q.treeEntries(theirsTree)
	if err != nil {
		return "", err
	}
	merged := maps.Clone(ours)
	for _, file := range result.Files {
		b, o, t := base[file.Path], ours[file.Path], theirs[file.Path]
		if isIntegrationModule(b, o, t) {
			continue
		}
		if file.Status == "deleted" {
			if (o.Mode != "" && o.Mode != b.Mode) || (t.Mode != "" && t.Mode != b.Mode) {
				return "", &integrationConflict{[]string{file.Path}}
			}
			delete(merged, file.Path)
			continue
		}

		entry := o
		if file.Status != "unchanged" {
			hash, err := q.repo.Store.WriteBlob(&object.Blob{Data: file.Content})
			if err != nil {
				return "", err
			}
			switch hash {
			case o.BlobHash:
			case t.BlobHash:
				entry = t
			default:
				entry = object.TreeEntry{Name: path.Base(file.Path), BlobHash: hash}
			}
		}
		// MergeTrees chooses contents. Resolve executable-bit edits independently.
		entry.Mode = o.Mode
		if t.Mode != "" && (o.Mode == "" || o.Mode == b.Mode) {
			entry.Mode = t.Mode
		}
		merged[file.Path] = entry
	}

	// MergeTrees omits gitlinks. Merge their pins and file-to-module changes
	// by comparing whole entries, including deletion.
	all := maps.Clone(base)
	maps.Copy(all, ours)
	maps.Copy(all, theirs)
	for _, p := range slices.Sorted(maps.Keys(all)) {
		b, o, t := base[p], ours[p], theirs[p]
		if !isIntegrationModule(b, o, t) {
			continue
		}
		switch {
		case sameIntegrationEntry(o, t), sameIntegrationEntry(b, t):
		case sameIntegrationEntry(b, o):
			if t.Name == "" {
				delete(merged, p)
			} else {
				merged[p] = t
			}
		default:
			return "", &integrationConflict{[]string{p}}
		}
	}
	return q.writeTree(merged)
}

func isIntegrationModule(base, ours, theirs object.TreeEntry) bool {
	return base.Mode == object.TreeModeModule || ours.Mode == object.TreeModeModule || theirs.Mode == object.TreeModeModule
}

func sameIntegrationEntry(a, b object.TreeEntry) bool {
	return a.BlobHash == b.BlobHash && a.Mode == b.Mode
}

func (q *IntegrationQueue) treeEntries(hash object.Hash) (map[string]object.TreeEntry, error) {
	files, modules, err := q.repo.FlattenTreeWithModules(hash)
	if err != nil {
		return nil, err
	}
	entries := make(map[string]object.TreeEntry, len(files)+len(modules))
	for _, f := range files {
		entries[f.Path] = object.TreeEntry{
			Name: path.Base(f.Path), BlobHash: f.BlobHash, EntityListHash: f.EntityListHash, Mode: f.Mode,
		}
	}
	for _, m := range modules {
		entries[m.Path] = object.TreeEntry{Name: path.Base(m.Path), BlobHash: m.BlobHash, Mode: object.TreeModeModule}
	}
	return entries, nil
}

func (q *IntegrationQueue) changedPaths(from, to object.Hash) ([]string, error) {
	if from == to {
		return nil, nil
	}
	before, err := q.treeEntries(from)
	if err != nil {
		return nil, err
	}
	after, err := q.treeEntries(to)
	if err != nil {
		return nil, err
	}
	var changed []string
	for p, entry := range after {
		if !sameIntegrationEntry(before[p], entry) {
			changed = append(changed, p)
		}
	}
	for p := range before {
		if _, ok := after[p]; !ok {
			changed = append(changed, p)
		}
	}
	slices.Sort(changed)
	return changed, nil
}

func (q *IntegrationQueue) writeTree(entries map[string]object.TreeEntry) (object.Hash, error) {
	dirs := map[string]*object.TreeObj{".": {}}
	for _, p := range slices.Sorted(maps.Keys(entries)) {
		dir := path.Dir(p)
		for parent := dir; dirs[parent] == nil; parent = path.Dir(parent) {
			if _, exists := entries[parent]; exists {
				return "", &integrationConflict{[]string{parent}}
			}
			dirs[parent] = &object.TreeObj{}
		}
		dirs[dir].Entries = append(dirs[dir].Entries, entries[p])
	}
	names := slices.SortedFunc(maps.Keys(dirs), func(a, b string) int {
		// Children sort after their parent and are written first.
		return strings.Compare(b, a)
	})
	for _, dir := range names {
		if dir == "." {
			continue
		}
		hash, err := q.repo.Store.WriteTree(dirs[dir])
		if err != nil {
			return "", err
		}
		parent := dirs[path.Dir(dir)]
		parent.Entries = append(parent.Entries, object.TreeEntry{
			Name: path.Base(dir), IsDir: true, Mode: object.TreeModeDir, SubtreeHash: hash,
		})
	}
	return q.repo.Store.WriteTree(dirs["."])
}

func (q *IntegrationQueue) receiptsPath() string {
	return filepath.Join(BaseDir(q.repo.GraftDir), "integration_receipts.json")
}

func (q *IntegrationQueue) readReceipts() ([]IntegrationReceipt, error) {
	data, err := os.ReadFile(q.receiptsPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var history []IntegrationReceipt
	if err := json.Unmarshal(data, &history); err != nil {
		return nil, fmt.Errorf("decode integration receipts: %w", err)
	}
	return history, nil
}

func (q *IntegrationQueue) publishReceipt(ctx context.Context, receipt *IntegrationReceipt) (err error) {
	// Serialize receipt updates across queue instances and processes. The
	// verifier runs outside this lock, so ref publication still requires CAS.
	lock, err := q.repo.AcquireRepositoryLock("integration-queue")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Release()) }()
	history, err := q.readReceipts()
	if err != nil {
		return err
	}
	name := q.receiptsPath()
	dir := filepath.Dir(name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "integration_receipts.*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())

	receipt.Timestamp = time.Now().UTC()
	if receipt.Status == "ready" {
		if err := ctx.Err(); err != nil {
			receipt.Status, receipt.Error = "failed", err.Error()
		} else {
			// Persist a durable prepared intent record BEFORE advancing the ref so
			// a crash between UpdateRefCAS and final receipt write is recoverable.
			prepared := *receipt
			prepared.Status = "integrating"
			if err := writeIntegrationReceiptsAtomic(dir, name, append(append([]IntegrationReceipt(nil), history...), prepared)); err != nil {
				return err
			}
			q.advanceRef(receipt)
		}
	}
	writeErr := json.NewEncoder(f).Encode(append(history, *receipt))
	if writeErr == nil {
		writeErr = f.Sync()
	}
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), name); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func writeIntegrationReceiptsAtomic(dir, name string, receipts []IntegrationReceipt) error {
	f, err := os.CreateTemp(dir, "integration_receipts.intent.*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	writeErr := json.NewEncoder(f).Encode(receipts)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), name); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func (q *IntegrationQueue) advanceRef(receipt *IntegrationReceipt) {
	err := q.repo.UpdateRefCAS(receipt.IntegrationRef, receipt.CandidateCommit, receipt.PreviousTip)
	var reflogErr *repo.RefUpdateReflogError
	if err == nil || errors.As(err, &reflogErr) {
		receipt.Status, receipt.ResultingCommit = "integrated", receipt.CandidateCommit
		if err != nil {
			receipt.Error = err.Error()
		}
		return
	}
	receipt.Status, receipt.Error = "failed", err.Error()
	if errors.Is(err, repo.ErrRefCASMismatch) {
		receipt.Status = "ref_changed"
	}
	if tip, tipErr := q.tip(receipt.IntegrationRef); tipErr == nil {
		receipt.ResultingCommit = tip
		if tip == receipt.CandidateCommit && receipt.Status != "ref_changed" {
			receipt.Status = "integrated"
		}
	}
}
