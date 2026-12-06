package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/odvcencio/graft/pkg/coord"
	"github.com/odvcencio/graft/pkg/coordd"
	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/repo"
)

const (
	mcpTopicFeedEvent            = "feed_event"
	mcpTopicSpeculativeCollision = "speculative_collision"

	mcpMethodFeedEvent            = "notifications/graft/feed_event"
	mcpMethodSpeculativeCollision = "notifications/graft/speculative_collision"

	mcpDefaultWatchPollInterval = 500 * time.Millisecond
	mcpMinWatchPollInterval     = 10 * time.Millisecond
	mcpMaxWatchPollInterval     = 60 * time.Second
	mcpMaxFeedBackwalkPerPoll   = 64
)

// --- Tool Definitions ---

func mcpLiveToolDefs() []mcpTool {
	return []mcpTool{
		{
			Name:        "graft_coord_subscribe",
			Description: "Enable or disable live JSON-RPC server push notifications for sharded coordination feed events and speculative merge collisions.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"enable": map[string]any{
						"type":        "boolean",
						"description": "true to start or reconfigure live push notifications, false to stop them (required)",
					},
					"poll_interval_ms": map[string]any{
						"type":        "integer",
						"description": "polling interval in milliseconds (default: 500, bounded 10..60000)",
					},
					"relay_url": map[string]any{
						"type":        "string",
						"description": "Orchard repository SSE URL for feed_event updates (defaults to --relay-url)",
					},
					"topics": map[string]any{
						"type":        "array",
						"description": "notification topics to watch: feed_event, speculative_collision (defaults to both)",
						"items": map[string]any{
							"type": "string",
						},
					},
				},
				"required": []string{"enable"},
			},
		},
		{
			Name:        "graft_coordd_speculative_status",
			Description: "Return the current pairwise SpeculativeMergeMatrix snapshot across active agents, including clean/conflict/semantic-duplicate counts, colliding paths and chunks, and last update timestamp.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"refresh_overlays": map[string]any{
						"type":        "boolean",
						"description": "re-inspect active overlay sandboxes and refresh draft trees before computing status",
					},
				},
			},
		},
		{
			Name:        "graft_coordd_integration_queue",
			Description: "Show the integration ref and recent receipts, or integrate a mutually clean batch of agent drafts.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"action":     map[string]any{"type": "string", "enum": []string{"status", "run"}},
					"target_ref": map[string]any{"type": "string", "description": "target branch or integration ref (default: main)"},
					"dry_run":    map[string]any{"type": "boolean", "description": "build a candidate without publishing it or recording a receipt"},
					"agents":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "optional agent IDs to include in a run"},
				},
				"required": []string{"action"},
			},
		},
		{
			Name:        "graft_coordd_sync_overlay_draft",
			Description: "Materialize an agent's ephemeral overlay sandbox mutations into a pure object-store draft tree and update the coordd SpeculativeMergeMatrix, returning any newly detected pairwise collisions.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"agent_id": map[string]any{
						"type":        "string",
						"description": "agent identifier whose overlay draft is being synced (required)",
					},
					"overlay_id": map[string]any{
						"type":        "string",
						"description": "optional spawn/overlay record ID (auto-resolved from active spawn records for agent_id if omitted)",
					},
					"sandbox_root": map[string]any{
						"type":        "string",
						"description": "optional explicit overlay sandbox agent directory containing upper/ (used when no matching spawn record is given)",
					},
					"leased_paths": map[string]any{
						"type":        "array",
						"description": "optional repo-relative leased paths when syncing from an explicit sandbox_root",
						"items": map[string]any{
							"type": "string",
						},
					},
				},
				"required": []string{"agent_id"},
			},
		},
	}
}

// --- JSON Output & Notification Contracts ---

type mcpFeedEventNotification struct {
	SchemaVersion int             `json:"schemaVersion"`
	Topic         string          `json:"topic"`
	Ref           string          `json:"ref"`
	Shard         string          `json:"shard,omitempty"`
	FeedHash      string          `json:"feed_hash"`
	ParentHash    string          `json:"parent_hash,omitempty"`
	Timestamp     time.Time       `json:"timestamp"`
	Event         coord.FeedEvent `json:"event"`
}

type mcpRelayEventNotification struct {
	SchemaVersion int              `json:"schemaVersion"`
	Topic         string           `json:"topic"`
	Event         coord.RelayEvent `json:"event"`
}

type mcpSpeculativeCollisionNotification struct {
	SchemaVersion int                           `json:"schemaVersion"`
	Topic         string                        `json:"topic"`
	BaseTree      object.Hash                   `json:"base_tree,omitempty"`
	AgentA        string                        `json:"agent_a"`
	AgentB        string                        `json:"agent_b"`
	TreeA         object.Hash                   `json:"tree_a"`
	TreeB         object.Hash                   `json:"tree_b"`
	Status        coordd.CellStatus             `json:"status"`
	Collisions    []coordd.SpeculativeCollision `json:"collisions"`
	CheckedAt     time.Time                     `json:"checked_at"`
}

type JSONMCPSubscribeOutput struct {
	SchemaVersion  int      `json:"schemaVersion"`
	Subscribed     bool     `json:"subscribed"`
	Topics         []string `json:"topics"`
	PollIntervalMs int64    `json:"poll_interval_ms"`
}

type JSONCoorddSpeculativeCounts struct {
	Agents            int `json:"agents"`
	Pairs             int `json:"pairs"`
	Clean             int `json:"clean"`
	Conflict          int `json:"conflict"`
	Advisory          int `json:"advisory"`
	SemanticDuplicate int `json:"semantic_duplicate"`
	CrossFileMove     int `json:"cross_file_move"`
	TotalCollisions   int `json:"total_collisions"`
}

type JSONCoorddSpeculativeStatusOutput struct {
	SchemaVersion   int                           `json:"schemaVersion"`
	Source          string                        `json:"source"`
	BaseTree        object.Hash                   `json:"base_tree,omitempty"`
	Agents          []coordd.AgentDraftSummary    `json:"agents"`
	Pairs           []coordd.MatrixCell           `json:"pairs"`
	Collisions      []coordd.SpeculativeCollision `json:"collisions,omitempty"`
	Counts          JSONCoorddSpeculativeCounts   `json:"counts"`
	CollidingPaths  []string                      `json:"colliding_paths,omitempty"`
	CollidingChunks []string                      `json:"colliding_chunks,omitempty"`
	UpdatedAt       *time.Time                    `json:"updated_at,omitempty"`
}

type JSONCoorddSyncOverlayDraftOutput struct {
	SchemaVersion int                               `json:"schemaVersion"`
	AgentID       string                            `json:"agent_id"`
	OverlayID     string                            `json:"overlay_id,omitempty"`
	SandboxRoot   string                            `json:"sandbox_root,omitempty"`
	BaseTree      object.Hash                       `json:"base_tree,omitempty"`
	DraftTreeHash object.Hash                       `json:"draft_tree_hash"`
	Collisions    []coordd.SpeculativeCollision     `json:"collisions"`
	NewCollisions []coordd.SpeculativeCollision     `json:"new_collisions"`
	Counts        JSONCoorddSpeculativeCounts       `json:"counts"`
	Snapshot      JSONCoorddSpeculativeStatusOutput `json:"snapshot"`
}

type persistedSpeculativeState struct {
	SchemaVersion int                    `json:"schemaVersion"`
	BaseTree      object.Hash            `json:"base_tree,omitempty"`
	Drafts        map[string]object.Hash `json:"drafts,omitempty"`
	Snapshot      coordd.MatrixSnapshot  `json:"snapshot"`
	UpdatedAt     time.Time              `json:"updated_at"`
}

// --- Live Controller & Watcher ---

type mcpLiveController struct {
	server *mcpServer

	mu            sync.Mutex
	repoDir       string
	daemon        *coordd.Daemon
	matrix        *coordd.SpeculativeMergeMatrix
	defaultPollMs int

	watcherMu sync.Mutex
	watcher   *mcpLiveWatcher
	closed    bool
}

func newMCPLiveController(s *mcpServer) *mcpLiveController {
	return &mcpLiveController{
		server: s,
	}
}

// attachMatrix binds an existing SpeculativeMergeMatrix (e.g. from a live
// coordd daemon or test harness) to the MCP server session.
func (c *mcpLiveController) attachMatrix(m *coordd.SpeculativeMergeMatrix) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.matrix = m
}

// attachDaemon binds an existing coordd.Daemon to the MCP server session.
func (c *mcpLiveController) attachDaemon(d *coordd.Daemon) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.daemon = d
	if d != nil {
		c.matrix = d.SpeculativeMatrix()
	}
}

func (c *mcpLiveController) setRepoDir(dir string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.repoDir = dir
}

func (c *mcpLiveController) resolveRepoDir() string {
	c.mu.Lock()
	dir := c.repoDir
	c.mu.Unlock()
	if strings.TrimSpace(dir) != "" {
		return dir
	}
	if abs, err := filepath.Abs("."); err == nil {
		return abs
	}
	return "."
}

func (c *mcpLiveController) ensureDaemon(r *repo.Repo, crd *coord.Coordinator) *coordd.Daemon {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.daemon != nil {
		return c.daemon
	}
	d := coordd.New(r, crd, coordd.Options{})
	if c.matrix != nil {
		// Preserve any pre-attached matrix snapshots while using daemon for sync.
		snap := c.matrix.Snapshot()
		if snap.BaseTree != "" {
			d.SpeculativeMatrix().SetBaseTree(snap.BaseTree)
		}
		for _, ag := range snap.Agents {
			_, _ = d.SpeculativeMatrix().UpdateAgentDraft(ag.AgentID, ag.TreeHash)
		}
	}
	c.daemon = d
	c.matrix = d.SpeculativeMatrix()
	return c.daemon
}

func (c *mcpLiveController) attachedMatrix() *coordd.SpeculativeMergeMatrix {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.matrix != nil {
		return c.matrix
	}
	if c.daemon != nil {
		return c.daemon.SpeculativeMatrix()
	}
	return nil
}

func (s *mcpServer) ensureLiveController() *mcpLiveController {
	s.liveOnce.Do(func() {
		s.live = newMCPLiveController(s)
	})
	return s.live
}

func (c *mcpLiveController) replaceWatcher(next *mcpLiveWatcher, closing bool) bool {
	c.watcherMu.Lock()
	defer c.watcherMu.Unlock()
	if closing {
		c.closed = true
	}
	if c.closed && next != nil {
		return false
	}
	if c.watcher != nil {
		c.watcher.Stop()
	}
	if next != nil {
		next.Start(context.Background())
	}
	c.watcher = next
	return true
}

func (s *mcpServer) stopLiveWatcher() {
	if s == nil {
		return
	}
	s.ensureLiveController().replaceWatcher(nil, true)
}

func (s *mcpServer) configureLiveSubscription(enable bool, pollInterval time.Duration, topics []string, relayURL string) (JSONMCPSubscribeOutput, error) {
	ctrl := s.ensureLiveController()

	if !enable {
		ctrl.replaceWatcher(nil, false)
		return JSONMCPSubscribeOutput{
			SchemaVersion:  JSONSchemaVersion,
			Subscribed:     false,
			Topics:         []string{},
			PollIntervalMs: 0,
		}, nil
	}

	normalizedTopics, err := normalizeMCPWatchTopics(topics)
	if err != nil {
		return JSONMCPSubscribeOutput{}, err
	}
	if relayURL == "" {
		relayURL = s.relayURL
	}
	var relay *coord.RelayClient
	if relayURL != "" {
		config := coord.RelayConfig{URL: relayURL, HTTPClient: s.relayHTTP}
		// A tool caller can override the URL. Keep the operator's token bound to its configured endpoint.
		if relayURL == s.relayURL {
			config.Token = s.relayToken
		}
		relay, err = coord.NewRelayClient(config)
		if err != nil {
			return JSONMCPSubscribeOutput{}, err
		}
	}

	if pollInterval <= 0 {
		ctrl.mu.Lock()
		defaultMs := ctrl.defaultPollMs
		ctrl.mu.Unlock()
		if defaultMs > 0 {
			pollInterval = time.Duration(defaultMs) * time.Millisecond
		} else {
			pollInterval = mcpDefaultWatchPollInterval
		}
	}
	if pollInterval < mcpMinWatchPollInterval {
		pollInterval = mcpMinWatchPollInterval
	}
	if pollInterval > mcpMaxWatchPollInterval {
		pollInterval = mcpMaxWatchPollInterval
	}

	watcher := newMCPLiveWatcher(mcpLiveWatcherOptions{
		RepoDir:      ctrl.resolveRepoDir(),
		PollInterval: pollInterval,
		Topics:       normalizedTopics,
		Notify:       s.sendNotification,
		Log:          s.log,
		SnapshotFn:   ctrl.liveMatrixSnapshot,
		Relay:        relay,
	})
	if !ctrl.replaceWatcher(watcher, false) {
		return JSONMCPSubscribeOutput{}, fmt.Errorf("live subscription is closed")
	}

	return JSONMCPSubscribeOutput{
		SchemaVersion:  JSONSchemaVersion,
		Subscribed:     true,
		Topics:         normalizedTopics,
		PollIntervalMs: pollInterval.Milliseconds(),
	}, nil
}

func (c *mcpLiveController) liveMatrixSnapshot() (coordd.MatrixSnapshot, bool) {
	if m := c.attachedMatrix(); m != nil {
		return m.Snapshot(), true
	}
	repoDir := c.resolveRepoDir()
	if r, err := repo.Open(repoDir); err == nil {
		if persisted, err := loadPersistedSpeculativeState(r.GraftDir); err == nil && persisted != nil {
			return persisted.Snapshot, true
		}
	}
	return coordd.MatrixSnapshot{}, false
}

// mcpLiveWatcherOptions configures an mcpLiveWatcher.
type mcpLiveWatcherOptions struct {
	RepoDir      string
	PollInterval time.Duration
	Topics       []string
	Notify       func(method string, params any) error
	Log          interface{ Printf(string, ...any) }
	SnapshotFn   func() (coordd.MatrixSnapshot, bool)
	Relay        *coord.RelayClient
}

// mcpLiveWatcher polls sharded coordination feeds (refs/coord/feeds/*) and
// coordd SpeculativeMergeMatrix state on a bounded interval, emitting
// thread-safe JSON-RPC notifications whenever new entries or collisions appear.
type mcpLiveWatcher struct {
	repoDir      string
	pollInterval time.Duration
	watchFeed    bool
	watchSpec    bool
	notify       func(method string, params any) error
	logf         func(string, ...any)
	snapshotFn   func() (coordd.MatrixSnapshot, bool)
	relay        *coord.RelayClient

	mu           sync.Mutex
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	started      bool
	lastFeedTips map[string]object.Hash
	lastPairSigs map[string]string
}

func newMCPLiveWatcher(opts mcpLiveWatcherOptions) *mcpLiveWatcher {
	interval := opts.PollInterval
	if interval <= 0 {
		interval = mcpDefaultWatchPollInterval
	}
	if interval < mcpMinWatchPollInterval {
		interval = mcpMinWatchPollInterval
	}
	if interval > mcpMaxWatchPollInterval {
		interval = mcpMaxWatchPollInterval
	}

	topics := opts.Topics
	if len(topics) == 0 {
		topics = []string{mcpTopicFeedEvent, mcpTopicSpeculativeCollision}
	}
	var watchFeed, watchSpec bool
	for _, t := range topics {
		switch t {
		case mcpTopicFeedEvent:
			watchFeed = true
		case mcpTopicSpeculativeCollision:
			watchSpec = true
		}
	}

	logf := func(string, ...any) {}
	if opts.Log != nil {
		logf = opts.Log.Printf
	}

	return &mcpLiveWatcher{
		repoDir:      opts.RepoDir,
		pollInterval: interval,
		watchFeed:    watchFeed,
		watchSpec:    watchSpec,
		notify:       opts.Notify,
		logf:         logf,
		snapshotFn:   opts.SnapshotFn,
		relay:        opts.Relay,
		lastFeedTips: make(map[string]object.Hash),
		lastPairSigs: make(map[string]string),
	}
}

// Start synchronously captures the baseline state (preventing spurious replays
// of historical feed events) and starts polling and any configured relay.
func (w *mcpLiveWatcher) Start(parent context.Context) {
	w.mu.Lock()
	if w.started {
		w.mu.Unlock()
		return
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	w.cancel = cancel
	w.started = true

	// Capture baseline synchronously before returning so any write performed
	// after Start() returns is deterministically detected on the next poll.
	w.captureBaselineLocked()

	w.wg.Go(func() { w.loop(ctx) })
	if w.watchFeed && w.relay != nil {
		w.wg.Go(func() { w.runRelay(ctx) })
	}
	w.mu.Unlock()
}

// Stop cancels the watcher context and waits for polling and relay to exit.
func (w *mcpLiveWatcher) Stop() {
	w.mu.Lock()
	if w.cancel != nil {
		w.cancel()
	}
	w.mu.Unlock()
	w.wg.Wait()
}

func (w *mcpLiveWatcher) captureBaselineLocked() {
	if w.watchFeed {
		if tips, err := scanFeedTipsForRepoDir(w.repoDir); err == nil {
			for ref, hash := range tips {
				w.lastFeedTips[ref] = hash
			}
		}
	}
	if w.watchSpec {
		if snap, ok := w.readSnapshot(); ok {
			for key, info := range extractSpeculativePairSignatures(snap) {
				w.lastPairSigs[key] = info.sig
			}
		}
	}
}

func (w *mcpLiveWatcher) loop(ctx context.Context) {
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.pollOnce(ctx)
		}
	}
}

func (w *mcpLiveWatcher) runRelay(ctx context.Context) {
	err := w.relay.Run(ctx, func(event coord.RelayEvent) error {
		return w.notify(mcpMethodFeedEvent, mcpRelayEventNotification{
			SchemaVersion: JSONSchemaVersion,
			Topic:         mcpTopicFeedEvent,
			Event:         event,
		})
	})
	if err != nil && ctx.Err() == nil {
		w.logf("relay notification: %v", err)
	}
}

func (w *mcpLiveWatcher) pollOnce(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	if w.watchFeed {
		w.pollFeeds(ctx)
	}
	if ctx.Err() != nil {
		return
	}
	if w.watchSpec {
		w.pollSpeculative(ctx)
	}
}

func (w *mcpLiveWatcher) pollFeeds(ctx context.Context) {
	tips, err := scanFeedTipsForRepoDir(w.repoDir)
	if err != nil || len(tips) == 0 {
		return
	}

	type changedShard struct {
		ref    string
		oldTip object.Hash
		newTip object.Hash
	}

	var changed []changedShard
	w.mu.Lock()
	refs := make([]string, 0, len(tips))
	for ref := range tips {
		refs = append(refs, ref)
	}
	sort.Strings(refs)

	for _, ref := range refs {
		newTip := tips[ref]
		oldTip := w.lastFeedTips[ref]
		if newTip != "" && newTip != oldTip {
			changed = append(changed, changedShard{
				ref:    ref,
				oldTip: oldTip,
				newTip: newTip,
			})
		}
	}
	w.mu.Unlock()

	if len(changed) == 0 {
		return
	}

	r, err := repo.Open(w.repoDir)
	if err != nil {
		return
	}

	for _, ch := range changed {
		if ctx.Err() != nil {
			return
		}
		entries := readNewFeedEntries(r, ch.oldTip, ch.newTip, mcpMaxFeedBackwalkPerPoll)
		shard := strings.TrimPrefix(ch.ref, "refs/coord/feeds/")
		if shard == ch.ref {
			shard = ""
		}

		// Record the new tip before emitting so a transient write error doesn't loop forever.
		w.mu.Lock()
		w.lastFeedTips[ch.ref] = ch.newTip
		w.mu.Unlock()

		for _, item := range entries {
			if ctx.Err() != nil {
				return
			}
			ev := item.entry.Event
			ev.FeedHash = string(item.hash)
			notif := mcpFeedEventNotification{
				SchemaVersion: JSONSchemaVersion,
				Topic:         mcpTopicFeedEvent,
				Ref:           ch.ref,
				Shard:         shard,
				FeedHash:      string(item.hash),
				ParentHash:    item.entry.Parent,
				Timestamp:     item.entry.Timestamp,
				Event:         ev,
			}
			if w.notify != nil {
				if err := w.notify(mcpMethodFeedEvent, notif); err != nil {
					w.logf("feed notification send failed: %v", err)
					return
				}
			}
		}
	}
}

type speculativePairInfo struct {
	sig        string
	cell       coordd.MatrixCell
	collisions []coordd.SpeculativeCollision
}

func (w *mcpLiveWatcher) readSnapshot() (coordd.MatrixSnapshot, bool) {
	if w.snapshotFn != nil {
		if snap, ok := w.snapshotFn(); ok {
			return snap, true
		}
	}
	r, err := repo.Open(w.repoDir)
	if err != nil {
		return coordd.MatrixSnapshot{}, false
	}
	persisted, err := loadPersistedSpeculativeState(r.GraftDir)
	if err != nil || persisted == nil {
		return coordd.MatrixSnapshot{}, false
	}
	return persisted.Snapshot, true
}

func (w *mcpLiveWatcher) pollSpeculative(ctx context.Context) {
	snap, ok := w.readSnapshot()
	if !ok {
		return
	}

	current := extractSpeculativePairSignatures(snap)

	var toEmit []speculativePairInfo
	w.mu.Lock()
	for prevKey := range w.lastPairSigs {
		if _, stillColliding := current[prevKey]; !stillColliding {
			delete(w.lastPairSigs, prevKey)
		}
	}
	keys := make([]string, 0, len(current))
	for k := range current {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		info := current[k]
		if prevSig, seen := w.lastPairSigs[k]; !seen || prevSig != info.sig {
			w.lastPairSigs[k] = info.sig
			toEmit = append(toEmit, info)
		}
	}
	w.mu.Unlock()

	for _, item := range toEmit {
		if ctx.Err() != nil {
			return
		}
		notif := mcpSpeculativeCollisionNotification{
			SchemaVersion: JSONSchemaVersion,
			Topic:         mcpTopicSpeculativeCollision,
			BaseTree:      snap.BaseTree,
			AgentA:        item.cell.AgentA,
			AgentB:        item.cell.AgentB,
			TreeA:         item.cell.TreeA,
			TreeB:         item.cell.TreeB,
			Status:        item.cell.Status,
			Collisions:    item.collisions,
			CheckedAt:     item.cell.CheckedAt,
		}
		if w.notify != nil {
			if err := w.notify(mcpMethodSpeculativeCollision, notif); err != nil {
				w.logf("speculative collision notification send failed: %v", err)
				return
			}
		}
	}
}

func extractSpeculativePairSignatures(snap coordd.MatrixSnapshot) map[string]speculativePairInfo {
	out := make(map[string]speculativePairInfo)
	for _, cell := range snap.Cells {
		var relevant []coordd.SpeculativeCollision
		for _, col := range cell.Collisions {
			if col.Kind == coordd.KindConflict || col.Kind == coordd.KindSemanticDuplicate {
				relevant = append(relevant, col)
			}
		}
		if len(relevant) == 0 && cell.Status != coordd.CellStatusConflict {
			continue
		}
		var b strings.Builder
		b.WriteString(string(snap.BaseTree))
		b.WriteByte('|')
		b.WriteString(string(cell.Status))
		b.WriteByte('|')
		b.WriteString(string(cell.TreeA))
		b.WriteByte('|')
		b.WriteString(string(cell.TreeB))
		for _, col := range relevant {
			b.WriteByte('|')
			b.WriteString(string(col.Kind))
			b.WriteByte(':')
			b.WriteString(col.ID)
		}
		key := cell.AgentA + "\x00" + cell.AgentB
		out[key] = speculativePairInfo{
			sig:        b.String(),
			cell:       cell,
			collisions: relevant,
		}
	}
	return out
}

type feedEntryWithHash struct {
	hash  object.Hash
	entry coord.FeedEntry
}

func readNewFeedEntries(r *repo.Repo, oldTip, newTip object.Hash, limit int) []feedEntryWithHash {
	if r == nil || newTip == "" || newTip == oldTip {
		return nil
	}
	if limit <= 0 {
		limit = mcpMaxFeedBackwalkPerPoll
	}

	var reversed []feedEntryWithHash
	visited := make(map[object.Hash]bool)
	cur := newTip
	for cur != "" && cur != oldTip && len(reversed) < limit {
		if visited[cur] {
			break
		}
		visited[cur] = true
		blob, err := r.Store.ReadBlob(cur)
		if err != nil {
			break
		}
		var entry coord.FeedEntry
		if err := json.Unmarshal(blob.Data, &entry); err != nil {
			break
		}
		reversed = append(reversed, feedEntryWithHash{
			hash:  cur,
			entry: entry,
		})
		cur = object.Hash(strings.TrimSpace(entry.Parent))
	}

	// Reverse so notifications arrive in chronological order (oldest new entry first).
	for i, j := 0, len(reversed)-1; i < j; i, j = i+1, j-1 {
		reversed[i], reversed[j] = reversed[j], reversed[i]
	}
	return reversed
}

func scanFeedTipsForRepoDir(repoDir string) (map[string]object.Hash, error) {
	r, err := repo.Open(repoDir)
	if err != nil {
		return nil, err
	}
	return scanFeedTips(r), nil
}

func scanFeedTips(r *repo.Repo) map[string]object.Hash {
	tips := make(map[string]object.Hash)
	if r == nil {
		return tips
	}

	if legacy, err := r.ResolveRef("refs/coord/feed/head"); err == nil {
		h := strings.TrimSpace(string(legacy))
		if err := object.ValidateHash(h); err == nil {
			tips["refs/coord/feed/head"] = object.Hash(h)
		}
	}

	refsBase := r.GraftDir
	if r.CommonDir != "" {
		refsBase = r.CommonDir
	}
	feedsDir := filepath.Join(refsBase, "refs", "coord", "feeds")
	_ = filepath.WalkDir(feedsDir, func(current string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == "_epoch" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), ".lock") || strings.HasPrefix(d.Name(), "_") {
			return nil
		}
		rel, err := filepath.Rel(feedsDir, current)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, "_epoch/") {
			return nil
		}
		if info, err := d.Info(); err != nil || !info.Mode().IsRegular() || info.Size() > 256 {
			return nil
		}
		data, err := os.ReadFile(current)
		if err != nil {
			return nil
		}
		h := strings.TrimSpace(string(data))
		if err := object.ValidateHash(h); err != nil {
			return nil
		}
		tips["refs/coord/feeds/"+rel] = object.Hash(h)
		return nil
	})

	return tips
}

func normalizeMCPWatchTopics(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{mcpTopicFeedEvent, mcpTopicSpeculativeCollision}, nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, topic := range raw {
		t := strings.TrimSpace(strings.ToLower(topic))
		if t == "" {
			continue
		}
		switch t {
		case mcpTopicFeedEvent, mcpTopicSpeculativeCollision:
			if _, dup := seen[t]; !dup {
				seen[t] = struct{}{}
				out = append(out, t)
			}
		default:
			return nil, fmt.Errorf("unsupported subscription topic %q (supported: %s, %s)", topic, mcpTopicFeedEvent, mcpTopicSpeculativeCollision)
		}
	}
	if len(out) == 0 {
		return []string{mcpTopicFeedEvent, mcpTopicSpeculativeCollision}, nil
	}
	sort.Strings(out)
	return out, nil
}

// --- Dispatch & Tool Implementations ---

func (s *mcpServer) dispatchLiveTool(name string, args map[string]any) (bool, any, error) {
	switch name {
	case "graft_coord_subscribe":
		res, err := s.mcpToolCoordSubscribe(args)
		return true, res, err
	case "graft_coordd_speculative_status":
		res, err := mcpToolCoorddSpeculativeStatus(s.ensureLiveController(), args)
		return true, res, err
	case "graft_coordd_sync_overlay_draft":
		res, err := mcpToolCoorddSyncOverlayDraft(s.ensureLiveController(), args)
		return true, res, err
	case "graft_coordd_integration_queue":
		res, err := mcpToolCoorddIntegrationQueue(s.ensureLiveController(), args)
		return true, res, err
	default:
		return false, nil, nil
	}
}

func mcpDispatchCoorddTool(name string, args map[string]any) (any, error) {
	switch name {
	case "graft_coordd_speculative_status":
		return mcpToolCoorddSpeculativeStatus(nil, args)
	case "graft_coordd_sync_overlay_draft":
		return mcpToolCoorddSyncOverlayDraft(nil, args)
	case "graft_coordd_integration_queue":
		return mcpToolCoorddIntegrationQueue(nil, args)
	default:
		return nil, fmt.Errorf("unknown coordd tool %q", name)
	}
}

func (s *mcpServer) mcpToolCoordSubscribe(args map[string]any) (any, error) {
	rawEnable, hasEnable := args["enable"]
	if !hasEnable || rawEnable == nil {
		return nil, fmt.Errorf("enable is required (boolean)")
	}
	var enable bool
	switch v := rawEnable.(type) {
	case bool:
		enable = v
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true":
			enable = true
		case "false":
			enable = false
		default:
			return nil, fmt.Errorf("enable must be a boolean")
		}
	default:
		return nil, fmt.Errorf("enable must be a boolean")
	}

	var pollInterval time.Duration
	if ms, hasMs, err := mcpArgOptionalInt(args, "poll_interval_ms"); err != nil {
		return nil, err
	} else if hasMs {
		if ms <= 0 {
			return nil, fmt.Errorf("poll_interval_ms must be positive")
		}
		pollInterval = time.Duration(ms) * time.Millisecond
	}

	topics := mcpArgStringSlice(args, "topics")
	var relayURL string
	if raw, ok := args["relay_url"]; ok {
		value, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("relay_url must be a string")
		}
		relayURL = strings.TrimSpace(value)
	}
	return s.configureLiveSubscription(enable, pollInterval, topics, relayURL)
}

func openMCPCoorddRuntime(ctrl *mcpLiveController) (*repo.Repo, *coord.Coordinator, error) {
	if ctrl == nil {
		return openCoorddRuntime()
	}
	return openCoorddRuntimeWithRepoOpener(func(string) (*repo.Repo, error) {
		return openRepo(ctrl.resolveRepoDir())
	})
}

func mcpToolCoorddIntegrationQueue(ctrl *mcpLiveController, args map[string]any) (any, error) {
	action := mcpArgString(args, "action")
	if action != "status" && action != "run" {
		return nil, fmt.Errorf("action must be status or run")
	}
	var opts coordd.IntegrationRunOptions
	if raw, present := args["target_ref"]; present {
		var ok bool
		if opts.TargetRef, ok = raw.(string); !ok {
			return nil, fmt.Errorf("target_ref must be a string")
		}
	}
	if raw, present := args["dry_run"]; present {
		var ok bool
		if opts.DryRun, ok = raw.(bool); !ok {
			return nil, fmt.Errorf("dry_run must be a boolean")
		}
	}
	if raw, present := args["agents"]; present {
		switch agents := raw.(type) {
		case []string:
			opts.Agents = agents
		case []any:
			for _, item := range agents {
				agent, ok := item.(string)
				if !ok {
					return nil, fmt.Errorf("agents must contain only strings")
				}
				opts.Agents = append(opts.Agents, agent)
			}
		default:
			return nil, fmt.Errorf("agents must be an array of strings")
		}
	}

	r, _, err := openMCPCoorddRuntime(ctrl)
	if err != nil {
		return nil, err
	}
	if action == "status" {
		return coordd.NewIntegrationQueue(r, nil, coordd.IntegrationQueueOptions{}).Status(opts.TargetRef)
	}
	var matrix *coordd.SpeculativeMergeMatrix
	if ctrl != nil {
		matrix = ctrl.attachedMatrix()
	}
	if matrix == nil || len(matrix.Snapshot().Agents) == 0 {
		matrix = coordd.NewSpeculativeMergeMatrix(r, nil)
		persisted, err := loadPersistedSpeculativeState(r.GraftDir)
		if err != nil {
			return nil, fmt.Errorf("read persisted draft matrix: %w", err)
		}
		if persisted != nil {
			hydrateDraftsIntoMatrix(r, matrix, persisted.BaseTree, persisted.Drafts)
		}
		if err := evaluateDraftRefsIntoMatrix(r, matrix); err != nil {
			return nil, err
		}
	}
	return coordd.NewIntegrationQueue(r, matrix, coordd.IntegrationQueueOptions{}).Run(context.Background(), opts)
}

func mcpToolCoorddSpeculativeStatus(ctrl *mcpLiveController, args map[string]any) (any, error) {
	r, _, err := openMCPCoorddRuntime(ctrl)
	if err != nil {
		return nil, err
	}

	refreshOverlays := mcpArgBool(args, "refresh_overlays")

	// 1. Prefer attached live matrix if present and populated (or refreshed).
	if ctrl != nil {
		if m := ctrl.attachedMatrix(); m != nil {
			if refreshOverlays {
				_ = refreshActiveOverlaysIntoMatrix(r, m)
			}
			snap := m.Snapshot()
			if len(snap.Agents) > 0 || len(snap.Cells) > 0 {
				return buildSpeculativeStatusOutput("live_matrix", snap), nil
			}
		}
	}

	// 2. Check persisted speculative matrix state (when not explicitly refreshing).
	if !refreshOverlays {
		if persisted, err := loadPersistedSpeculativeState(r.GraftDir); err == nil && persisted != nil {
			if len(persisted.Snapshot.Agents) > 0 || len(persisted.Snapshot.Cells) > 0 {
				return buildSpeculativeStatusOutput("persisted_state", persisted.Snapshot), nil
			}
		}
	}

	// 3. On-demand evaluation over active overlay sandboxes and draft refs.
	onDemand := coordd.New(r, nil, coordd.Options{})
	m := onDemand.SpeculativeMatrix()
	if persisted, err := loadPersistedSpeculativeState(r.GraftDir); err == nil && persisted != nil {
		hydrateDraftsIntoMatrix(r, m, persisted.BaseTree, persisted.Drafts)
	}
	_ = refreshActiveOverlaysIntoMatrix(r, m)
	_ = evaluateDraftRefsIntoMatrix(r, m)

	snap := m.Snapshot()
	return buildSpeculativeStatusOutput("on_demand", snap), nil
}

func mcpToolCoorddSyncOverlayDraft(ctrl *mcpLiveController, args map[string]any) (any, error) {
	agentID, err := validateOverlayAgentIDArg(mcpArgString(args, "agent_id"))
	if err != nil {
		return nil, err
	}

	var overlayID string
	if raw, provided := args["overlay_id"]; provided {
		id, _ := raw.(string)
		overlayID = strings.TrimSpace(id)
		if overlayID == "" || overlayID == "." || strings.ContainsAny(overlayID, "/\\\x00") || strings.Contains(overlayID, "..") {
			return nil, fmt.Errorf("invalid overlay_id %q", overlayID)
		}
	}

	r, c, err := openMCPCoorddRuntime(ctrl)
	if err != nil {
		return nil, err
	}

	sandboxRoot := strings.TrimSpace(mcpArgString(args, "sandbox_root"))
	leasedPaths := mcpArgStringSlice(args, "leased_paths")

	sandbox, resolvedOverlayID, err := resolveOverlaySandboxForSync(r, agentID, overlayID, sandboxRoot, leasedPaths)
	if err != nil {
		return nil, err
	}

	var d *coordd.Daemon
	if ctrl != nil {
		d = ctrl.ensureDaemon(r, c)
	} else {
		d = coordd.New(r, c, coordd.Options{})
	}

	// Hydrate any previously persisted peer drafts if the in-memory matrix is empty
	// so multi-agent collisions are preserved across restarts or standalone calls.
	matrix := d.SpeculativeMatrix()
	if len(matrix.Snapshot().Agents) == 0 {
		if persisted, err := loadPersistedSpeculativeState(r.GraftDir); err == nil && persisted != nil {
			hydrateDraftsIntoMatrix(r, matrix, persisted.BaseTree, persisted.Drafts)
		}
	}

	beforeSnap := matrix.Snapshot()
	prevCollisionIDs := make(map[string]struct{}, len(beforeSnap.Collisions))
	for _, col := range beforeSnap.Collisions {
		prevCollisionIDs[col.ID] = struct{}{}
	}

	draftTreeHash, collisions, err := d.SyncOverlayDraftToSpeculativeMatrix(agentID, sandbox)
	if err != nil {
		return nil, err
	}

	afterSnap := matrix.Snapshot()
	_ = savePersistedSpeculativeState(r.GraftDir, afterSnap)

	if collisions == nil {
		collisions = []coordd.SpeculativeCollision{}
	}
	newCollisions := make([]coordd.SpeculativeCollision, 0, len(collisions))
	for _, col := range collisions {
		if _, existed := prevCollisionIDs[col.ID]; !existed {
			newCollisions = append(newCollisions, col)
		}
	}

	statusOut := buildSpeculativeStatusOutput("live_matrix", afterSnap)

	return JSONCoorddSyncOverlayDraftOutput{
		SchemaVersion: JSONSchemaVersion,
		AgentID:       agentID,
		OverlayID:     resolvedOverlayID,
		SandboxRoot:   sandbox.AgentDir,
		BaseTree:      afterSnap.BaseTree,
		DraftTreeHash: draftTreeHash,
		Collisions:    collisions,
		NewCollisions: newCollisions,
		Counts:        statusOut.Counts,
		Snapshot:      statusOut,
	}, nil
}

// --- Overlay Resolution & Speculative State Helpers ---

func validateOverlayAgentIDArg(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return "", fmt.Errorf("agent_id is required")
	}
	if id == "." || id == ".." || strings.ContainsAny(id, "/\\\x00") || strings.Contains(id, "..") {
		return "", fmt.Errorf("invalid agent_id %q", raw)
	}
	return id, nil
}

func resolveOverlaySandboxForSync(
	r *repo.Repo,
	agentID, overlayID, sandboxRoot string,
	leasedPaths []string,
) (*coordd.PreparedOverlaySandbox, string, error) {
	// 1. Explicit overlay_id / spawn record lookup.
	if overlayID != "" {
		rec, err := coordd.LoadSpawnRecord(r.GraftDir, overlayID)
		if err != nil {
			return nil, "", fmt.Errorf("load spawn record %q: %w", overlayID, err)
		}
		if rec == nil {
			return nil, "", fmt.Errorf("overlay record %q not found", overlayID)
		}
		sb := rec.OverlaySandbox()
		if sb == nil {
			return nil, "", fmt.Errorf("spawn record %q does not have an overlay sandbox", overlayID)
		}
		if err := validateResolvedOverlaySandbox(r.RootDir, sb); err != nil {
			return nil, "", fmt.Errorf("validate overlay sandbox for %q: %w", overlayID, err)
		}
		return sb, rec.ID, nil
	}

	records, _ := coordd.ListSpawnRecords(r.GraftDir)

	// 2. Explicit sandbox_root lookup (matching existing spawn record or ad-hoc sandbox dir).
	if sandboxRoot != "" {
		absRoot, err := filepath.Abs(filepath.Clean(sandboxRoot))
		if err != nil {
			return nil, "", fmt.Errorf("resolve sandbox_root %q: %w", sandboxRoot, err)
		}
		for i := range records {
			rec := &records[i]
			if strings.TrimSpace(rec.OverlaySandboxPath) != "" && filepath.Clean(rec.OverlaySandboxPath) == absRoot {
				if sb := rec.OverlaySandbox(); sb != nil {
					if err := validateResolvedOverlaySandbox(r.RootDir, sb); err != nil {
						return nil, "", err
					}
					return sb, rec.ID, nil
				}
			}
		}

		sb := &coordd.PreparedOverlaySandbox{
			AgentID:     agentID,
			Mode:        coordd.OverlayModePortable,
			BaseRootDir: r.RootDir,
			StateRoot:   filepath.Dir(absRoot),
			AgentDir:    absRoot,
			UpperDir:    filepath.Join(absRoot, "upper"),
			WorkDir:     filepath.Join(absRoot, "work"),
			MergedDir:   filepath.Join(absRoot, "merged"),
			LeasedPaths: leasedPaths,
		}
		if err := validateResolvedOverlaySandbox(r.RootDir, sb); err != nil {
			return nil, "", err
		}
		if len(sb.LeasedPaths) == 0 {
			sb.LeasedPaths, err = resolveLeasedPathsForAdHocSandbox(sb.UpperDir, nil)
			if err != nil {
				return nil, "", err
			}
		}
		return sb, "", nil
	}

	// 3. Auto-discover from active spawn records matching agent_id.
	var fallback *coordd.PreparedOverlaySandbox
	var fallbackID string
	for i := range records {
		rec := &records[i]
		sb := rec.OverlaySandbox()
		if sb == nil {
			continue
		}
		matches := rec.ChildAgentID == agentID ||
			rec.Name == agentID ||
			rec.ID == agentID ||
			filepath.Base(rec.OverlaySandboxPath) == agentID
		if !matches {
			continue
		}
		if err := validateResolvedOverlaySandbox(r.RootDir, sb); err != nil {
			continue
		}
		if !isTerminalSpawnStatus(rec.Status) {
			return sb, rec.ID, nil
		}
		if fallback == nil {
			fallback, fallbackID = sb, rec.ID
		}
	}
	if fallback != nil {
		return fallback, fallbackID, nil
	}

	return nil, "", fmt.Errorf("no overlay sandbox found for agent %q (provide overlay_id or sandbox_root)", agentID)
}

func validateResolvedOverlaySandbox(repoRoot string, sb *coordd.PreparedOverlaySandbox) error {
	if err := validateSandboxRootNotOverlappingRepo(repoRoot, sb.AgentDir); err != nil {
		return err
	}
	info, err := os.Lstat(sb.UpperDir)
	if err != nil {
		return fmt.Errorf("overlay sandbox upper dir unavailable at %q: %w", sb.UpperDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("overlay sandbox upper dir %q must be a non-symlink directory", sb.UpperDir)
	}
	if err := validateSandboxRootNotOverlappingRepo(repoRoot, sb.UpperDir); err != nil {
		return err
	}
	if len(sb.LeasedPaths) > 0 {
		leasedPaths, err := resolveLeasedPathsForAdHocSandbox(sb.UpperDir, sb.LeasedPaths)
		if err != nil {
			return err
		}
		sb.LeasedPaths = leasedPaths
	}
	return nil
}

func validateSandboxRootNotOverlappingRepo(repoRoot, sandboxRoot string) error {
	absRepo, err := filepath.Abs(filepath.Clean(repoRoot))
	if err != nil {
		return fmt.Errorf("resolve repo root: %w", err)
	}
	absSandbox, err := filepath.Abs(filepath.Clean(sandboxRoot))
	if err != nil {
		return fmt.Errorf("resolve sandbox_root %q: %w", sandboxRoot, err)
	}
	if mcpPathsOverlap(absRepo, absSandbox) {
		return fmt.Errorf("sandbox_root %q must not overlap repository root %q", sandboxRoot, absRepo)
	}
	realRepo, err := filepath.EvalSymlinks(absRepo)
	if err != nil {
		return fmt.Errorf("resolve repository root %q symlinks: %w", repoRoot, err)
	}
	realSandbox, err := filepath.EvalSymlinks(absSandbox)
	if err != nil {
		return fmt.Errorf("resolve sandbox_root %q symlinks: %w", sandboxRoot, err)
	}
	if mcpPathsOverlap(realRepo, realSandbox) {
		return fmt.Errorf("sandbox_root %q resolves to a path that overlaps repository root %q", sandboxRoot, absRepo)
	}
	return nil
}

func mcpPathsOverlap(a, b string) bool {
	return mcpIsSubpathOrEqual(a, b) || mcpIsSubpathOrEqual(b, a)
}

func mcpIsSubpathOrEqual(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func resolveLeasedPathsForAdHocSandbox(upperDir string, explicit []string) ([]string, error) {
	reserved := map[string]bool{".graft": true, ".git": true, ".got": true, ".gts": true}
	if len(explicit) > 0 {
		out := make([]string, 0, len(explicit))
		for _, raw := range explicit {
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" || filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "\\") || strings.ContainsRune(trimmed, '\x00') {
				return nil, fmt.Errorf("invalid leased path %q", raw)
			}
			slash := strings.ReplaceAll(trimmed, "\\", "/")
			cleaned := path.Clean(slash)
			if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
				return nil, fmt.Errorf("leased path %q escapes repository root", raw)
			}
			for _, seg := range strings.Split(cleaned, "/") {
				if seg == ".." || reserved[strings.ToLower(seg)] {
					return nil, fmt.Errorf("leased path %q contains disallowed segment %q", raw, seg)
				}
			}
			out = append(out, cleaned)
		}
		sort.Strings(out)
		return out, nil
	}

	entries, err := os.ReadDir(upperDir)
	if err != nil {
		return nil, fmt.Errorf("read sandbox upper dir: %w", err)
	}
	var discovered []string
	for _, entry := range entries {
		name := entry.Name()
		if reserved[strings.ToLower(name)] {
			continue
		}
		discovered = append(discovered, name)
	}
	sort.Strings(discovered)
	return discovered, nil
}

func isTerminalSpawnStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "failed", "aborted", "blocked":
		return true
	default:
		return false
	}
}

func refreshActiveOverlaysIntoMatrix(r *repo.Repo, m *coordd.SpeculativeMergeMatrix) error {
	records, err := coordd.ListSpawnRecords(r.GraftDir)
	if err != nil || len(records) == 0 {
		return err
	}
	// Use a temporary daemon bound to r with nil coord so refreshing read-only
	// status never writes duplicate feed events.
	tmp := coordd.New(r, nil, coordd.Options{})
	if base := m.BaseTree(); base != "" {
		tmp.SpeculativeMatrix().SetBaseTree(base)
	}
	seenAgents := make(map[string]bool)
	for i := range records {
		rec := &records[i]
		if isTerminalSpawnStatus(rec.Status) {
			continue
		}
		sb := rec.OverlaySandbox()
		if sb == nil {
			continue
		}
		if err := validateResolvedOverlaySandbox(r.RootDir, sb); err != nil {
			continue
		}
		agentID := strings.TrimSpace(rec.ChildAgentID)
		if agentID == "" {
			agentID = strings.TrimSpace(rec.Name)
		}
		if agentID == "" {
			agentID = rec.ID
		}
		if seenAgents[agentID] {
			continue
		}
		seenAgents[agentID] = true
		draftHash, _, err := tmp.SyncOverlayDraftToSpeculativeMatrix(agentID, sb)
		if err == nil && draftHash != "" {
			_, _ = m.UpdateAgentDraft(agentID, draftHash)
		}
	}
	return nil
}

func evaluateDraftRefsIntoMatrix(r *repo.Repo, m *coordd.SpeculativeMergeMatrix) error {
	if r == nil || m == nil {
		return nil
	}
	refsBase := r.GraftDir
	if r.CommonDir != "" {
		refsBase = r.CommonDir
	}
	draftsDir := filepath.Join(refsBase, "refs", "coord", "drafts")
	entries, err := os.ReadDir(draftsDir)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		if entry.IsDir() || strings.HasSuffix(entry.Name(), ".lock") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(draftsDir, entry.Name()))
		if err != nil {
			continue
		}
		h := object.Hash(strings.TrimSpace(string(data)))
		if err := object.ValidateHash(string(h)); err != nil {
			continue
		}
		treeHash := h
		if _, err := r.Store.ReadTree(h); err != nil {
			if commit, cErr := r.Store.ReadCommit(h); cErr == nil && commit.TreeHash != "" {
				treeHash = commit.TreeHash
			} else {
				continue
			}
		}
		_, _ = m.UpdateAgentDraft(entry.Name(), treeHash)
	}
	return nil
}

func hydrateDraftsIntoMatrix(r *repo.Repo, m *coordd.SpeculativeMergeMatrix, baseTree object.Hash, drafts map[string]object.Hash) {
	if m == nil || len(drafts) == 0 {
		return
	}
	if baseTree != "" && m.BaseTree() == "" {
		m.SetBaseTree(baseTree)
	}
	agentIDs := make([]string, 0, len(drafts))
	for id := range drafts {
		agentIDs = append(agentIDs, id)
	}
	sort.Strings(agentIDs)
	for _, id := range agentIDs {
		treeHash := drafts[id]
		if treeHash == "" {
			continue
		}
		if _, err := r.Store.ReadTree(treeHash); err != nil {
			continue
		}
		_, _ = m.UpdateAgentDraft(id, treeHash)
	}
}

func buildSpeculativeStatusOutput(source string, snap coordd.MatrixSnapshot) JSONCoorddSpeculativeStatusOutput {
	agents := snap.Agents
	if agents == nil {
		agents = []coordd.AgentDraftSummary{}
	}
	pairs := snap.Cells
	if pairs == nil {
		pairs = []coordd.MatrixCell{}
	}

	counts := JSONCoorddSpeculativeCounts{
		Agents:          len(agents),
		Pairs:           len(pairs),
		TotalCollisions: len(snap.Collisions),
	}

	for _, cell := range pairs {
		switch cell.Status {
		case coordd.CellStatusClean:
			counts.Clean++
		case coordd.CellStatusConflict:
			counts.Conflict++
		case coordd.CellStatusAdvisory:
			counts.Advisory++
		}
	}

	pathSet := make(map[string]struct{})
	chunkSet := make(map[string]struct{})
	for _, col := range snap.Collisions {
		switch col.Kind {
		case coordd.KindSemanticDuplicate:
			counts.SemanticDuplicate++
		case coordd.KindCrossFileMove:
			counts.CrossFileMove++
		}
		for _, p := range col.ConflictingPaths {
			if p != "" {
				pathSet[p] = struct{}{}
			}
		}
		for _, ec := range col.EntityConflicts {
			if ec.Path != "" {
				pathSet[ec.Path] = struct{}{}
			}
			label := ec.Key
			if label == "" {
				label = ec.Name
			}
			if label != "" {
				if ec.Path != "" {
					chunkSet[ec.Path+"::"+label] = struct{}{}
				} else {
					chunkSet[label] = struct{}{}
				}
			}
		}
		if col.SemanticDuplicate != nil {
			sd := col.SemanticDuplicate
			if sd.OursPath != "" {
				pathSet[sd.OursPath] = struct{}{}
			}
			if sd.TheirsPath != "" {
				pathSet[sd.TheirsPath] = struct{}{}
			}
			if sd.OursKey != "" {
				chunkSet[sd.OursPath+"::"+sd.OursKey] = struct{}{}
			}
			if sd.TheirsKey != "" {
				chunkSet[sd.TheirsPath+"::"+sd.TheirsKey] = struct{}{}
			}
		}
		if col.CrossFileMove != nil {
			mv := col.CrossFileMove
			if mv.FromPath != "" {
				pathSet[mv.FromPath] = struct{}{}
			}
			if mv.ToPath != "" {
				pathSet[mv.ToPath] = struct{}{}
			}
			if mv.IdentityKey != "" {
				chunkSet[mv.ToPath+"::"+mv.IdentityKey] = struct{}{}
			}
		}
	}

	collidingPaths := make([]string, 0, len(pathSet))
	for p := range pathSet {
		collidingPaths = append(collidingPaths, p)
	}
	sort.Strings(collidingPaths)

	collidingChunks := make([]string, 0, len(chunkSet))
	for ch := range chunkSet {
		collidingChunks = append(collidingChunks, ch)
	}
	sort.Strings(collidingChunks)

	var updatedAt *time.Time
	if !snap.UpdatedAt.IsZero() {
		t := snap.UpdatedAt.UTC()
		updatedAt = &t
	}

	return JSONCoorddSpeculativeStatusOutput{
		SchemaVersion:   JSONSchemaVersion,
		Source:          source,
		BaseTree:        snap.BaseTree,
		Agents:          agents,
		Pairs:           pairs,
		Collisions:      snap.Collisions,
		Counts:          counts,
		CollidingPaths:  collidingPaths,
		CollidingChunks: collidingChunks,
		UpdatedAt:       updatedAt,
	}
}

func speculativeStatePath(graftDir string) string {
	return filepath.Join(coordd.BaseDir(graftDir), "speculative_matrix.json")
}

func loadPersistedSpeculativeState(graftDir string) (*persistedSpeculativeState, error) {
	data, err := os.ReadFile(speculativeStatePath(graftDir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var st persistedSpeculativeState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func savePersistedSpeculativeState(graftDir string, snap coordd.MatrixSnapshot) error {
	dir := coordd.BaseDir(graftDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	drafts := make(map[string]object.Hash, len(snap.Agents))
	for _, ag := range snap.Agents {
		drafts[ag.AgentID] = ag.TreeHash
	}
	st := persistedSpeculativeState{
		SchemaVersion: JSONSchemaVersion,
		BaseTree:      snap.BaseTree,
		Drafts:        drafts,
		Snapshot:      snap,
		UpdatedAt:     time.Now().UTC(),
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(dir, "speculative_matrix.*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, speculativeStatePath(graftDir))
}
