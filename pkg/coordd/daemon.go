package coordd

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/odvcencio/graft/pkg/coord"
	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/repo"
)

type Event struct {
	ID        string         `json:"id"`
	Type      string         `json:"type"`
	Timestamp time.Time      `json:"timestamp"`
	RepoRoot  string         `json:"repo_root,omitempty"`
	AgentID   string         `json:"agent_id,omitempty"`
	Data      map[string]any `json:"data,omitempty"`
}

type Snapshot struct {
	ID        string          `json:"id"`
	CreatedAt time.Time       `json:"created_at"`
	RepoRoot  string          `json:"repo_root,omitempty"`
	AgentID   string          `json:"agent_id,omitempty"`
	BaseHead  string          `json:"base_head,omitempty"`
	Summary   WorktreeSummary `json:"summary"`
	Entries   []SnapshotEntry `json:"entries,omitempty"`
}

type SnapshotEntry struct {
	Path        string `json:"path"`
	IndexStatus string `json:"index_status,omitempty"`
	WorkStatus  string `json:"work_status,omitempty"`
	BlobHash    string `json:"blob_hash,omitempty"`
	Size        int64  `json:"size,omitempty"`
	Stored      bool   `json:"stored,omitempty"`
	Missing     bool   `json:"missing,omitempty"`
}

type WorktreeSummary struct {
	Changed     int      `json:"changed"`
	Staged      int      `json:"staged"`
	Dirty       int      `json:"dirty"`
	Untracked   int      `json:"untracked"`
	Deleted     int      `json:"deleted"`
	Conflicts   int      `json:"conflicts"`
	Fingerprint string   `json:"fingerprint,omitempty"`
	Paths       []string `json:"paths,omitempty"`
}

type State struct {
	UpdatedAt      time.Time       `json:"updated_at"`
	ActiveAgentID  string          `json:"active_agent_id,omitempty"`
	FeedHead       string          `json:"feed_head,omitempty"`
	ClaimCount     int             `json:"claim_count"`
	TaskCount      int             `json:"task_count"`
	PlanCount      int             `json:"plan_count"`
	DecisionCount  int             `json:"decision_count"`
	SessionCount   int             `json:"session_count"`
	PresenceCount  int             `json:"presence_count"`
	LastSnapshotID string          `json:"last_snapshot_id,omitempty"`
	Worktree       WorktreeSummary `json:"worktree"`
}

type Options struct {
	Interval          time.Duration
	SnapshotFileLimit int
	PrintWriter       io.Writer
}

type Daemon struct {
	repo  *repo.Repo
	coord *coord.Coordinator
	opts  Options

	speculativeMu       sync.Mutex
	speculative         *SpeculativeMergeMatrix
	publishedCollisions map[string]struct{}
}

func New(r *repo.Repo, c *coord.Coordinator, opts Options) *Daemon {
	if opts.Interval <= 0 {
		opts.Interval = 2 * time.Second
	}
	if opts.SnapshotFileLimit <= 0 {
		opts.SnapshotFileLimit = 256
	}
	matrix := NewSpeculativeMergeMatrix(r, nil)
	if baseTree, err := resolveHeadTreeHash(r); err == nil && baseTree != "" {
		matrix.SetBaseTree(baseTree)
	}
	return &Daemon{
		repo:                r,
		coord:               c,
		opts:                opts,
		speculative:         matrix,
		publishedCollisions: make(map[string]struct{}),
	}
}

// SpeculativeMatrix returns the daemon's continuous speculative merge matrix,
// initializing it lazily if needed.
func (d *Daemon) SpeculativeMatrix() *SpeculativeMergeMatrix {
	d.speculativeMu.Lock()
	defer d.speculativeMu.Unlock()
	if d.speculative == nil {
		d.speculative = NewSpeculativeMergeMatrix(d.repo, nil)
		if baseTree, err := resolveHeadTreeHash(d.repo); err == nil && baseTree != "" {
			d.speculative.SetBaseTree(baseTree)
		}
	}
	if d.publishedCollisions == nil {
		d.publishedCollisions = make(map[string]struct{})
	}
	return d.speculative
}

// ReportAgentDraftTree updates agentID's latest draft tree in the speculative
// merge matrix and publishes deduplicated collision advisories to the coord feed.
func (d *Daemon) ReportAgentDraftTree(agentID string, treeHash object.Hash) ([]SpeculativeCollision, error) {
	matrix := d.SpeculativeMatrix()
	if matrix.BaseTree() == "" {
		if baseTree, err := resolveHeadTreeHash(d.repo); err == nil && baseTree != "" {
			matrix.SetBaseTree(baseTree)
		}
	}

	collisions, err := matrix.UpdateAgentDraft(agentID, treeHash)
	if err != nil {
		return nil, err
	}

	snap := matrix.Snapshot()
	activeIDs := make(map[string]struct{}, len(snap.Collisions))
	for _, c := range snap.Collisions {
		activeIDs[c.ID] = struct{}{}
	}

	var toPublish []SpeculativeCollision
	d.speculativeMu.Lock()
	if d.publishedCollisions == nil {
		d.publishedCollisions = make(map[string]struct{})
	}
	for id := range d.publishedCollisions {
		if _, stillActive := activeIDs[id]; !stillActive {
			delete(d.publishedCollisions, id)
		}
	}
	for _, c := range collisions {
		if _, seen := d.publishedCollisions[c.ID]; seen {
			continue
		}
		d.publishedCollisions[c.ID] = struct{}{}
		toPublish = append(toPublish, cloneSpeculativeCollision(c))
	}
	d.speculativeMu.Unlock()

	if d.coord != nil && len(toPublish) > 0 {
		reportingAgent := strings.TrimSpace(agentID)
		if reportingAgent == "" {
			reportingAgent = "coordd"
		}
		agentName := reportingAgent
		if agent, err := d.coord.GetAgent(reportingAgent); err == nil && agent != nil && agent.Name != "" {
			agentName = agent.Name
		}
		for _, c := range toPublish {
			detail := map[string]any{
				"collision_id": c.ID,
				"kind":         string(c.Kind),
				"base_tree":    string(c.BaseTree),
				"agent_a":      c.AgentA,
				"agent_b":      c.AgentB,
				"tree_a":       string(c.TreeA),
				"tree_b":       string(c.TreeB),
				"message":      c.Message,
			}
			if len(c.ConflictingPaths) > 0 {
				detail["conflicting_paths"] = append([]string(nil), c.ConflictingPaths...)
			}
			if len(c.EntityConflicts) > 0 {
				detail["entity_conflicts"] = c.EntityConflicts
			}
			if c.SemanticDuplicate != nil {
				detail["semantic_duplicate"] = c.SemanticDuplicate
			}
			if c.CrossFileMove != nil {
				detail["cross_file_move"] = c.CrossFileMove
			}
			if err := d.coord.AppendFeed(coord.FeedEvent{
				Event:     "speculative_collision",
				AgentID:   reportingAgent,
				AgentName: agentName,
				Detail:    detail,
				Source:    "coordd",
			}); err != nil {
				d.speculativeMu.Lock()
				delete(d.publishedCollisions, c.ID)
				d.speculativeMu.Unlock()
				return collisions, fmt.Errorf("publish speculative collision to coord feed: %w", err)
			}
		}
	}

	return collisions, nil
}

func BaseDir(graftDir string) string {
	return filepath.Join(graftDir, "coordd")
}

func EventsPath(graftDir string) string {
	return filepath.Join(BaseDir(graftDir), "events.jsonl")
}

func SnapshotsDir(graftDir string) string {
	return filepath.Join(BaseDir(graftDir), "snapshots")
}

func SnapshotPath(graftDir, id string) string {
	return filepath.Join(SnapshotsDir(graftDir), id+".json")
}

func StatePath(graftDir string) string {
	return filepath.Join(BaseDir(graftDir), "state.json")
}

func (d *Daemon) Run(ctx context.Context) error {
	if _, err := d.RunOnce(); err != nil {
		return err
	}

	ticker := time.NewTicker(d.opts.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if _, err := d.RunOnce(); err != nil {
				return err
			}
		}
	}
}

func (d *Daemon) RunOnce() ([]Event, error) {
	prev, err := LoadState(d.repo.GraftDir)
	if err != nil {
		return nil, err
	}

	current, statusEntries, err := d.collectState()
	if err != nil {
		return nil, err
	}

	var events []Event
	if prev == nil {
		events = append(events, newEvent("coordd_started", d.repo.RootDir, current.ActiveAgentID, map[string]any{
			"claims":    current.ClaimCount,
			"tasks":     current.TaskCount,
			"plans":     current.PlanCount,
			"decisions": current.DecisionCount,
			"worktree":  current.Worktree,
		}))
	}

	if prev == nil || prev.ActiveAgentID != current.ActiveAgentID {
		events = append(events, newEvent("active_agent_changed", d.repo.RootDir, current.ActiveAgentID, map[string]any{
			"previous": valueOrEmpty(prev, func(s *State) string { return s.ActiveAgentID }),
			"current":  current.ActiveAgentID,
		}))
	}
	if prev == nil || prev.FeedHead != current.FeedHead {
		if current.FeedHead != "" {
			events = append(events, newEvent("feed_advanced", d.repo.RootDir, current.ActiveAgentID, map[string]any{
				"previous": valueOrEmpty(prev, func(s *State) string { return s.FeedHead }),
				"current":  current.FeedHead,
			}))
		}
	}
	if prev == nil || prev.ClaimCount != current.ClaimCount {
		events = append(events, newEvent("claims_changed", d.repo.RootDir, current.ActiveAgentID, map[string]any{
			"previous": valueOrZero(prev, func(s *State) int { return s.ClaimCount }),
			"current":  current.ClaimCount,
		}))
	}
	if prev == nil || prev.TaskCount != current.TaskCount {
		events = append(events, newEvent("tasks_changed", d.repo.RootDir, current.ActiveAgentID, map[string]any{
			"previous": valueOrZero(prev, func(s *State) int { return s.TaskCount }),
			"current":  current.TaskCount,
		}))
	}
	if prev == nil || prev.PlanCount != current.PlanCount {
		events = append(events, newEvent("plans_changed", d.repo.RootDir, current.ActiveAgentID, map[string]any{
			"previous": valueOrZero(prev, func(s *State) int { return s.PlanCount }),
			"current":  current.PlanCount,
		}))
	}
	if prev == nil || prev.DecisionCount != current.DecisionCount {
		events = append(events, newEvent("decisions_changed", d.repo.RootDir, current.ActiveAgentID, map[string]any{
			"previous": valueOrZero(prev, func(s *State) int { return s.DecisionCount }),
			"current":  current.DecisionCount,
		}))
	}
	if prev == nil || prev.SessionCount != current.SessionCount {
		events = append(events, newEvent("sessions_changed", d.repo.RootDir, current.ActiveAgentID, map[string]any{
			"previous": valueOrZero(prev, func(s *State) int { return s.SessionCount }),
			"current":  current.SessionCount,
		}))
	}
	if prev == nil || prev.PresenceCount != current.PresenceCount {
		events = append(events, newEvent("presence_changed", d.repo.RootDir, current.ActiveAgentID, map[string]any{
			"previous": valueOrZero(prev, func(s *State) int { return s.PresenceCount }),
			"current":  current.PresenceCount,
		}))
	}

	if prev == nil || prev.Worktree.Fingerprint != current.Worktree.Fingerprint {
		if current.Worktree.Changed > 0 {
			snapshot, err := CaptureSnapshot(d.repo, current.ActiveAgentID, statusEntries, d.opts.SnapshotFileLimit)
			if err != nil {
				return nil, err
			}
			if snapshot != nil {
				current.LastSnapshotID = snapshot.ID
				events = append(events, newEvent("worktree_snapshot", d.repo.RootDir, current.ActiveAgentID, map[string]any{
					"snapshot_id": snapshot.ID,
					"summary":     snapshot.Summary,
				}))
			}
		} else if prev != nil && prev.Worktree.Changed > 0 {
			events = append(events, newEvent("worktree_clean", d.repo.RootDir, current.ActiveAgentID, map[string]any{
				"previous_changed": prev.Worktree.Changed,
			}))
		}
	}
	if current.LastSnapshotID == "" && prev != nil {
		current.LastSnapshotID = prev.LastSnapshotID
	}

	for _, event := range events {
		if err := AppendEvent(d.repo.GraftDir, event); err != nil {
			return nil, err
		}
		if d.opts.PrintWriter != nil {
			if err := writeEventJSONL(d.opts.PrintWriter, event); err != nil {
				return nil, err
			}
		}
	}
	if err := SaveState(d.repo.GraftDir, current); err != nil {
		return nil, err
	}
	return events, nil
}

func CaptureSnapshot(r *repo.Repo, activeAgentID string, statusEntries []repo.StatusEntry, fileLimit int) (*Snapshot, error) {
	summary := summarizeWorktreeWithRoot(r.RootDir, statusEntries)
	if summary.Changed == 0 {
		return nil, nil
	}

	if fileLimit <= 0 {
		fileLimit = 256
	}

	entries := make([]SnapshotEntry, 0, len(statusEntries))
	for _, status := range statusEntries {
		if status.IndexStatus == repo.StatusClean && status.WorkStatus == repo.StatusClean {
			continue
		}
		entry := SnapshotEntry{
			Path:        status.Path,
			IndexStatus: fileStatusName(status.IndexStatus),
			WorkStatus:  fileStatusName(status.WorkStatus),
		}
		const maxSnapshotFileBytes = 32 << 20
		if len(entries) < fileLimit {
			if data, err := repo.ReadWorktreeFileSafe(r.RootDir, status.Path, maxSnapshotFileBytes); err == nil {
				h, err := r.Store.WriteBlob(&object.Blob{Data: data})
				if err != nil {
					return nil, fmt.Errorf("write snapshot blob for %s: %w", status.Path, err)
				}
				entry.BlobHash = string(h)
				entry.Size = int64(len(data))
				entry.Stored = true
			} else if os.IsNotExist(err) {
				entry.Missing = true
			}
		}
		entries = append(entries, entry)
	}

	headHash := ""
	if resolved, err := r.ResolveTreeish("HEAD"); err == nil {
		headHash = string(resolved)
	}

	snapshot := &Snapshot{
		ID:        newID(),
		CreatedAt: time.Now().UTC(),
		RepoRoot:  r.RootDir,
		AgentID:   activeAgentID,
		BaseHead:  headHash,
		Summary:   summary,
		Entries:   entries,
	}
	if err := SaveSnapshot(r.GraftDir, snapshot); err != nil {
		return nil, err
	}
	return snapshot, nil
}

func SaveSnapshot(graftDir string, snapshot *Snapshot) error {
	if snapshot == nil {
		return fmt.Errorf("nil snapshot")
	}
	if snapshot.ID == "" {
		snapshot.ID = newID()
	}
	if snapshot.CreatedAt.IsZero() {
		snapshot.CreatedAt = time.Now().UTC()
	}

	if err := os.MkdirAll(SnapshotsDir(graftDir), 0o755); err != nil {
		return fmt.Errorf("create snapshots dir: %w", err)
	}
	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal snapshot: %w", err)
	}
	if err := writeCoorddFileAtomic(SnapshotPath(graftDir, snapshot.ID), data, 0o644); err != nil {
		return fmt.Errorf("write snapshot: %w", err)
	}
	return nil
}

func LoadSnapshot(graftDir, id string) (*Snapshot, error) {
	data, err := os.ReadFile(SnapshotPath(graftDir, id))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read snapshot: %w", err)
	}
	var snapshot Snapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return nil, fmt.Errorf("unmarshal snapshot: %w", err)
	}
	return &snapshot, nil
}

func ListSnapshots(graftDir string, limit int) ([]Snapshot, error) {
	entries, err := os.ReadDir(SnapshotsDir(graftDir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read snapshots dir: %w", err)
	}

	var snapshots []Snapshot
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(SnapshotsDir(graftDir), entry.Name()))
		if err != nil {
			continue
		}
		var snapshot Snapshot
		if err := json.Unmarshal(data, &snapshot); err != nil {
			continue
		}
		snapshots = append(snapshots, snapshot)
	}
	sort.SliceStable(snapshots, func(i, j int) bool {
		return snapshots[i].CreatedAt.After(snapshots[j].CreatedAt)
	})
	if limit > 0 && len(snapshots) > limit {
		snapshots = snapshots[:limit]
	}
	return snapshots, nil
}

func AppendEvent(graftDir string, event Event) error {
	if event.ID == "" {
		event.ID = newID()
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	}
	if err := os.MkdirAll(BaseDir(graftDir), 0o755); err != nil {
		return fmt.Errorf("create coordd dir: %w", err)
	}
	f, err := os.OpenFile(EventsPath(graftDir), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open event log: %w", err)
	}
	defer f.Close()
	if err := writeEventJSONL(f, event); err != nil {
		return err
	}
	return f.Sync()
}

func ListEvents(graftDir string, limit int) ([]Event, error) {
	data, err := os.ReadFile(EventsPath(graftDir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read event log: %w", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	var events []Event
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var event Event
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			continue
		}
		events = append(events, event)
	}
	if limit > 0 && len(events) > limit {
		events = events[len(events)-limit:]
	}
	return events, nil
}

func LoadState(graftDir string) (*State, error) {
	data, err := os.ReadFile(StatePath(graftDir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read coordd state: %w", err)
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("unmarshal coordd state: %w", err)
	}
	return &state, nil
}

func SaveState(graftDir string, state *State) error {
	if state == nil {
		return fmt.Errorf("nil coordd state")
	}
	state.UpdatedAt = time.Now().UTC()
	if err := os.MkdirAll(BaseDir(graftDir), 0o755); err != nil {
		return fmt.Errorf("create coordd dir: %w", err)
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal coordd state: %w", err)
	}
	if err := writeCoorddFileAtomic(StatePath(graftDir), data, 0o644); err != nil {
		return fmt.Errorf("write coordd state: %w", err)
	}
	return nil
}

func writeCoorddFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".coordd-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func (d *Daemon) collectState() (*State, []repo.StatusEntry, error) {
	activeAgentID := strings.TrimSpace(readFile(filepath.Join(d.repo.GraftDir, "coord", "agent-id")))

	claims, err := d.coord.ListClaims()
	if err != nil {
		return nil, nil, fmt.Errorf("list claims: %w", err)
	}
	tasks, err := d.coord.ListTasks()
	if err != nil {
		return nil, nil, fmt.Errorf("list tasks: %w", err)
	}
	plans, err := d.coord.ListPlans()
	if err != nil {
		return nil, nil, fmt.Errorf("list plans: %w", err)
	}
	decisions, err := coord.ListDecisions(d.repo.GraftDir, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("list decisions: %w", err)
	}
	sessions, err := coord.ListSessions(d.repo.GraftDir)
	if err != nil {
		return nil, nil, fmt.Errorf("list sessions: %w", err)
	}
	presence, err := coord.ListPresenceEntries(d.repo.GraftDir, coord.PresenceTTL)
	if err != nil {
		return nil, nil, fmt.Errorf("list presence: %w", err)
	}
	statusEntries, err := d.repo.Status()
	if err != nil {
		return nil, nil, fmt.Errorf("repo status: %w", err)
	}
	worktree := summarizeWorktreeWithRoot(d.repo.RootDir, statusEntries)

	feedHead := collectFeedHeadDigest(d.repo)

	return &State{
		ActiveAgentID: activeAgentID,
		FeedHead:      feedHead,
		ClaimCount:    len(claims),
		TaskCount:     len(tasks),
		PlanCount:     len(plans),
		DecisionCount: len(decisions),
		SessionCount:  len(sessions),
		PresenceCount: len(presence),
		Worktree:      worktree,
	}, statusEntries, nil
}

// collectFeedHeadDigest computes a deterministic fingerprint across all sharded
// per-agent feed tips (refs/coord/feeds/*) plus the legacy refs/coord/feed/head
// ref so Daemon.RunOnce reliably emits feed_advanced events for both layouts.
func collectFeedHeadDigest(r *repo.Repo) string {
	if r == nil {
		return ""
	}
	tips := make(map[string]string)
	if h, err := r.ResolveRef("refs/coord/feed/head"); err == nil && strings.TrimSpace(string(h)) != "" {
		tips["refs/coord/feed/head"] = strings.TrimSpace(string(h))
	}

	refsBase := r.GraftDir
	if r.CommonDir != "" {
		refsBase = r.CommonDir
	}
	feedsDir := filepath.Join(refsBase, "refs", "coord", "feeds")
	if entries, err := os.ReadDir(feedsDir); err == nil {
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || strings.HasSuffix(name, ".lock") || strings.HasPrefix(name, "_") {
				continue
			}
			data, err := os.ReadFile(filepath.Join(feedsDir, name))
			if err != nil {
				continue
			}
			hashStr := strings.TrimSpace(string(data))
			if err := object.ValidateHash(hashStr); err != nil {
				continue
			}
			tips["refs/coord/feeds/"+name] = hashStr
		}
	}

	if len(tips) == 0 {
		return ""
	}
	if len(tips) == 1 {
		if legacy, ok := tips["refs/coord/feed/head"]; ok {
			return legacy
		}
	}

	keys := make([]string, 0, len(tips))
	for k := range tips {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(tips[k])
		b.WriteByte('\n')
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

func summarizeWorktree(entries []repo.StatusEntry) WorktreeSummary {
	return summarizeWorktreeWithRoot("", entries)
}

func summarizeWorktreeWithRoot(rootDir string, entries []repo.StatusEntry) WorktreeSummary {
	var summary WorktreeSummary
	var keys []string
	var paths []string

	for _, entry := range entries {
		if entry.IndexStatus == repo.StatusClean && entry.WorkStatus == repo.StatusClean {
			continue
		}
		summary.Changed++
		if entry.IndexStatus != repo.StatusClean {
			summary.Staged++
		}
		if entry.WorkStatus == repo.StatusDirty {
			summary.Dirty++
		}
		if entry.IndexStatus == repo.StatusUntracked || entry.WorkStatus == repo.StatusUntracked {
			summary.Untracked++
		}
		if entry.IndexStatus == repo.StatusDeleted || entry.WorkStatus == repo.StatusDeleted {
			summary.Deleted++
		}
		if entry.IndexStatus == repo.StatusConflict || entry.WorkStatus == repo.StatusConflict {
			summary.Conflicts++
		}

		contentTag := ""
		if rootDir != "" {
			if data, err := repo.ReadWorktreeFileSafe(rootDir, entry.Path, 8<<20); err == nil {
				sum := sha256.Sum256(data)
				contentTag = hex.EncodeToString(sum[:8])
			} else if info, stErr := os.Lstat(filepath.Join(rootDir, filepath.FromSlash(entry.Path))); stErr == nil {
				contentTag = fmt.Sprintf("%d:%d", info.Size(), info.ModTime().UnixNano())
			}
		}
		keys = append(keys, fmt.Sprintf("%s|%s|%s|%s", entry.Path, fileStatusName(entry.IndexStatus), fileStatusName(entry.WorkStatus), contentTag))
		paths = append(paths, entry.Path)
	}

	sort.Strings(keys)
	sort.Strings(paths)
	if len(paths) > 20 {
		paths = paths[:20]
	}
	summary.Paths = paths
	if len(keys) > 0 {
		h := sha256.Sum256([]byte(strings.Join(keys, "\n")))
		summary.Fingerprint = hex.EncodeToString(h[:])
	}
	return summary
}

func writeEventJSONL(w io.Writer, event Event) error {
	enc := json.NewEncoder(w)
	return enc.Encode(event)
}

func newEvent(eventType, repoRoot, agentID string, data map[string]any) Event {
	return Event{
		ID:        newID(),
		Type:      eventType,
		Timestamp: time.Now().UTC(),
		RepoRoot:  repoRoot,
		AgentID:   agentID,
		Data:      data,
	}
}

func newID() string {
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return fmt.Sprintf("%d-%s", time.Now().UnixNano(), hex.EncodeToString(suffix[:]))
}

func valueOrEmpty(state *State, fn func(*State) string) string {
	if state == nil {
		return ""
	}
	return fn(state)
}

func valueOrZero(state *State, fn func(*State) int) int {
	if state == nil {
		return 0
	}
	return fn(state)
}

func readFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}

func fileStatusName(status repo.FileStatus) string {
	switch status {
	case repo.StatusClean:
		return "clean"
	case repo.StatusNew:
		return "new"
	case repo.StatusModified:
		return "modified"
	case repo.StatusRenamed:
		return "renamed"
	case repo.StatusConflict:
		return "conflict"
	case repo.StatusDeleted:
		return "deleted"
	case repo.StatusUntracked:
		return "untracked"
	case repo.StatusDirty:
		return "dirty"
	default:
		return "unknown"
	}
}
