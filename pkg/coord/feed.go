package coord

import (
	"container/heap"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/odvcencio/graft/pkg/object"
)

// FeedEntry is the persisted feed blob -- a linked list via Parent hash.
type FeedEntry struct {
	Parent       string            `json:"parent,omitempty"` // hash of previous feed blob
	Event        FeedEvent         `json:"event"`
	Timestamp    time.Time         `json:"timestamp"`
	ObservedTips map[string]string `json:"observed_tips,omitempty"` // vector clock of known peer feed tips at append time
	Epoch        int               `json:"epoch,omitempty"`
}

// FeedEpochCheckpoint captures the per-agent feed tips at a point in time so
// large histories do not require full genesis walks.
type FeedEpochCheckpoint struct {
	Epoch      int               `json:"epoch"`
	Timestamp  time.Time         `json:"timestamp"`
	Tips       map[string]string `json:"tips"`                  // agentID -> tip blob hash
	LegacyHead string            `json:"legacy_head,omitempty"` // legacy refs/coord/feed/head if present
	PrevEpoch  string            `json:"prev_epoch,omitempty"`  // hash of previous epoch checkpoint blob
	Hash       object.Hash       `json:"-"`                     // blob hash of this checkpoint
}

// FeedEvent is a single coordination event.
type FeedEvent struct {
	Event      string          `json:"event"`
	AgentID    string          `json:"agent_id"`
	AgentName  string          `json:"agent_name"`
	CommitHash string          `json:"commit_hash,omitempty"`
	Entities   []EntityChange  `json:"entities,omitempty"`
	Impact     *ImpactReport   `json:"impact,omitempty"`
	FeedHash   string          `json:"-"`
	Detail     map[string]any  `json:"detail,omitempty"`
	Digest     *ActivityDigest `json:"digest,omitempty"`
	Source     string          `json:"source,omitempty"`
}

// ActivityDigest summarizes agent activity over a time period.
type ActivityDigest struct {
	ToolCalls    int      `json:"tool_calls"`
	FilesRead    []string `json:"files_read,omitempty"`
	FilesWritten []string `json:"files_written,omitempty"`
	ActiveFiles  []string `json:"active_files"`
	Period       int      `json:"period_s"`
	Blocked      int      `json:"blocked,omitempty"`
	Advisories   int      `json:"advisories,omitempty"`
}

// EntityChange describes a single entity modification.
type EntityChange struct {
	Key          string `json:"key"`
	File         string `json:"file"`
	Change       string `json:"change"` // signature_changed, body_changed, entity_added, entity_removed
	Breaking     bool   `json:"breaking,omitempty"`
	OldSignature string `json:"old_signature,omitempty"`
	NewSignature string `json:"new_signature,omitempty"`
}

// ImpactReport summarizes cross-repo impact.
type ImpactReport struct {
	Workspaces map[string]WorkspaceImpact `json:"workspaces,omitempty"`
}

type WorkspaceImpact struct {
	Callers        []string `json:"callers,omitempty"`
	AgentsAffected []string `json:"agents_affected,omitempty"`
}

const (
	feedHeadRef         = "refs/coord/feed/head"
	feedHeadRelRef      = "coord/feed/head"
	feedShardsPrefix    = "refs/coord/feeds/"
	feedShardsRelPrefix = "coord/feeds/"
	feedEpochPrefix     = "refs/coord/feeds/_epoch/"
	feedEpochRelPrefix  = "coord/feeds/_epoch/"
	maxFeedRetries      = 20
)

// sanitizeFeedAgentID normalizes an agent ID into a safe single ref/filename
// segment containing only [A-Za-z0-9_-] so it cannot escape directories,
// collide with the _epoch namespace, or end in ".lock".
func sanitizeFeedAgentID(agentID string) string {
	raw := strings.TrimSpace(agentID)
	if raw == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' {
			b.WriteByte(ch)
		} else {
			fmt.Fprintf(&b, "_x%02x_", ch)
		}
	}
	id := b.String()
	if id == "_epoch" {
		id = "_agent_epoch"
	}
	return id
}

// feedShardRef returns the contention-free per-agent feed ref path.
func feedShardRef(agentID string) string {
	return feedShardsPrefix + sanitizeFeedAgentID(agentID)
}

func (c *Coordinator) refsBaseDir() string {
	if c.Repo.CommonDir != "" {
		return c.Repo.CommonDir
	}
	return c.Repo.GraftDir
}

// listCoordRefsSafe walks .graft/refs/coord without failing on transient .lock
// files created by concurrent UpdateRefCAS calls.
func (c *Coordinator) listCoordRefsSafe() map[string]object.Hash {
	root := filepath.Join(c.refsBaseDir(), "refs")
	dir := filepath.Join(root, "coord")
	refs := make(map[string]object.Hash)
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() || strings.HasSuffix(d.Name(), ".lock") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		hashStr := strings.TrimSpace(string(data))
		if err := object.ValidateHash(hashStr); err != nil {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		refs[filepath.ToSlash(rel)] = object.Hash(hashStr)
		return nil
	})
	return refs
}

// listFeedRefs scans refs/coord/feeds/ in a lock-safe manner, separating
// per-agent feed shards from _epoch/<n> checkpoints.
func (c *Coordinator) listFeedRefs() (shards map[string]object.Hash, epochs map[int]object.Hash) {
	shards = make(map[string]object.Hash)
	epochs = make(map[int]object.Hash)

	base := filepath.Join(c.refsBaseDir(), "refs", "coord", "feeds")
	_ = filepath.WalkDir(base, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() || strings.HasSuffix(d.Name(), ".lock") {
			return nil
		}
		rel, err := filepath.Rel(base, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		hashStr := strings.TrimSpace(string(data))
		if err := object.ValidateHash(hashStr); err != nil {
			return nil
		}
		h := object.Hash(hashStr)
		if strings.HasPrefix(rel, "_epoch/") {
			numStr := strings.TrimPrefix(rel, "_epoch/")
			if n, err := strconv.Atoi(numStr); err == nil && n > 0 {
				epochs[n] = h
			}
			return nil
		}
		shards[rel] = h
		return nil
	})
	return shards, epochs
}

// AppendFeed appends an event to the agent's contention-free sharded feed ref
// (refs/coord/feeds/<agent-id>) when an agent ID is present, falling back to
// legacy refs/coord/feed/head only when neither event.AgentID nor c.AgentID is set.
// Feed entries are stored as blobs (not commits) to avoid format coupling.
// On retry exhaustion, writes to overflow log -- events are never dropped.
func (c *Coordinator) AppendFeed(event FeedEvent) error {
	_, err := c.appendFeedCounted(event)
	return err
}

// appendFeedCounted performs AppendFeed and returns the number of CAS retries incurred.
func (c *Coordinator) appendFeedCounted(event FeedEvent) (int, error) {
	agentID := strings.TrimSpace(event.AgentID)
	if agentID == "" {
		agentID = strings.TrimSpace(c.AgentID)
	}

	targetRef := feedHeadRef
	selfShardKey := ""
	if agentID != "" {
		selfShardKey = sanitizeFeedAgentID(agentID)
		targetRef = feedShardsPrefix + selfShardKey
	}

	retries := 0
	for attempt := 0; attempt < maxFeedRetries; attempt++ {
		// Read current head for target ref.
		parentHash, _ := c.Repo.ResolveRef(targetRef)

		// Snapshot peer shard tips (vector clock) and current epoch without contention.
		shards, epochs := c.listFeedRefs()
		var observedTips map[string]string
		for peerID, tip := range shards {
			if peerID == selfShardKey || tip == "" {
				continue
			}
			if observedTips == nil {
				observedTips = make(map[string]string, len(shards))
			}
			observedTips[peerID] = string(tip)
		}
		currentEpoch := 0
		for n := range epochs {
			if n > currentEpoch {
				currentEpoch = n
			}
		}

		ts := time.Now().UTC()
		if parentHash != "" {
			if parentEntry, ok := c.readFeedEntry(parentHash); ok && !ts.After(parentEntry.Timestamp) {
				ts = parentEntry.Timestamp.Add(time.Nanosecond)
			}
		}

		entry := FeedEntry{
			Parent:       string(parentHash),
			Event:        event,
			Timestamp:    ts,
			ObservedTips: observedTips,
			Epoch:        currentEpoch,
		}

		data, err := json.Marshal(entry)
		if err != nil {
			return retries, fmt.Errorf("marshal feed entry: %w", err)
		}

		blobHash, err := c.Repo.Store.WriteBlob(&object.Blob{Data: data})
		if err != nil {
			return retries, fmt.Errorf("write feed blob: %w", err)
		}

		// CAS update target ref (single-writer per agent = zero cross-agent contention).
		err = c.Repo.UpdateRefCAS(targetRef, blobHash, parentHash)
		if err == nil {
			// Auto-push coord refs if configured.
			if c.ShouldAutoPush() {
				_ = c.PushCoordRefs()
			}
			return retries, nil
		}

		retries++
		// CAS mismatch -- retry with jitter.
		jitter := time.Duration(rand.Intn(10*(attempt+1))) * time.Millisecond
		time.Sleep(jitter)
	}

	// Overflow: write to local overflow log so events are never dropped.
	return retries, c.writeOverflow(event)
}

// WriteFeedEpochCheckpoint writes an epoch summary blob under
// refs/coord/feeds/_epoch/<n> capturing current per-agent feed tips so large
// histories do not require full genesis walks.
func (c *Coordinator) WriteFeedEpochCheckpoint() (*FeedEpochCheckpoint, error) {
	for attempt := 0; attempt < maxFeedRetries; attempt++ {
		shards, epochs := c.listFeedRefs()
		maxEpoch := 0
		var prevHash object.Hash
		for n, h := range epochs {
			if n > maxEpoch {
				maxEpoch = n
				prevHash = h
			}
		}

		nextEpoch := maxEpoch + 1
		tips := make(map[string]string, len(shards))
		for agentID, h := range shards {
			tips[agentID] = string(h)
		}
		legacyHead, _ := c.Repo.ResolveRef(feedHeadRef)

		cp := FeedEpochCheckpoint{
			Epoch:      nextEpoch,
			Timestamp:  time.Now().UTC(),
			Tips:       tips,
			LegacyHead: string(legacyHead),
			PrevEpoch:  string(prevHash),
		}

		data, err := json.Marshal(cp)
		if err != nil {
			return nil, fmt.Errorf("marshal feed epoch checkpoint: %w", err)
		}
		blobHash, err := c.Repo.Store.WriteBlob(&object.Blob{Data: data})
		if err != nil {
			return nil, fmt.Errorf("write feed epoch checkpoint blob: %w", err)
		}

		refName := fmt.Sprintf("%s%d", feedEpochPrefix, nextEpoch)
		if err := c.Repo.UpdateRefCAS(refName, blobHash, ""); err == nil {
			cp.Hash = blobHash
			if c.ShouldAutoPush() {
				_ = c.PushCoordRefs()
			}
			return &cp, nil
		}

		jitter := time.Duration(rand.Intn(10*(attempt+1))) * time.Millisecond
		time.Sleep(jitter)
	}
	return nil, fmt.Errorf("write feed epoch checkpoint: exceeded %d CAS retries", maxFeedRetries)
}

// ReadFeedEpochCheckpoint reads the checkpoint for epoch n.
func (c *Coordinator) ReadFeedEpochCheckpoint(epoch int) (*FeedEpochCheckpoint, error) {
	refName := fmt.Sprintf("%s%d", feedEpochPrefix, epoch)
	h, err := c.Repo.ResolveRef(refName)
	if err != nil {
		return nil, fmt.Errorf("resolve epoch %d: %w", epoch, err)
	}
	var cp FeedEpochCheckpoint
	if err := c.readJSONBlob(h, &cp); err != nil {
		return nil, fmt.Errorf("read epoch %d: %w", epoch, err)
	}
	cp.Hash = h
	return &cp, nil
}

// LatestFeedEpochCheckpoint returns the most recent epoch checkpoint, or nil if none exist.
func (c *Coordinator) LatestFeedEpochCheckpoint() (*FeedEpochCheckpoint, error) {
	_, epochs := c.listFeedRefs()
	maxEpoch := 0
	var latestHash object.Hash
	for n, h := range epochs {
		if n > maxEpoch {
			maxEpoch = n
			latestHash = h
		}
	}
	if maxEpoch == 0 {
		return nil, nil
	}
	var cp FeedEpochCheckpoint
	if err := c.readJSONBlob(latestHash, &cp); err != nil {
		return nil, fmt.Errorf("read latest epoch %d: %w", maxEpoch, err)
	}
	cp.Hash = latestHash
	return &cp, nil
}

// writeOverflow persists a feed event to .graft/coord/feed-overflow/ for later merge.
func (c *Coordinator) writeOverflow(event FeedEvent) error {
	dir := filepath.Join(c.Repo.GraftDir, "coord", "feed-overflow")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, _ := json.Marshal(event)
	safeID := sanitizeFeedAgentID(event.AgentID)
	if safeID == "" {
		safeID = "anonymous"
	}
	name := fmt.Sprintf("%d-%s.json", time.Now().UnixNano(), safeID)
	return os.WriteFile(filepath.Join(dir, name), data, 0o644)
}

type feedHeapItem struct {
	hash  object.Hash
	entry FeedEntry
}

// feedMaxHeap orders feed entries newest-first by Timestamp desc, then Hash desc.
type feedMaxHeap []feedHeapItem

func (h feedMaxHeap) Len() int { return len(h) }
func (h feedMaxHeap) Less(i, j int) bool {
	if !h[i].entry.Timestamp.Equal(h[j].entry.Timestamp) {
		return h[i].entry.Timestamp.After(h[j].entry.Timestamp)
	}
	return string(h[i].hash) > string(h[j].hash)
}
func (h feedMaxHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *feedMaxHeap) Push(x any)   { *h = append(*h, x.(feedHeapItem)) }
func (h *feedMaxHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

func (c *Coordinator) readFeedEntry(h object.Hash) (FeedEntry, bool) {
	blob, err := c.Repo.Store.ReadBlob(h)
	if err != nil {
		return FeedEntry{}, false
	}
	var entry FeedEntry
	if err := json.Unmarshal(blob.Data, &entry); err != nil {
		return FeedEntry{}, false
	}
	return entry, true
}

// WalkFeed merges all sharded refs/coord/feeds/<agent-id> chains plus legacy
// refs/coord/feed/head in reverse-chronological order (Timestamp desc, then
// hash desc), deduplicating by entry hash / event_id, returning up to limit events.
// If sinceHash is non-empty, only returns events newer than sinceHash.
// If sinceHash points to a pruned entry, resets to oldest available.
func (c *Coordinator) WalkFeed(sinceHash string, limit int) ([]FeedEvent, error) {
	return c.walkFeedBounded(sinceHash, nil, limit)
}

// WalkFeedSinceEpoch returns events appended after the given epoch checkpoint,
// stopping each chain walk at the tip recorded in the checkpoint.
func (c *Coordinator) WalkFeedSinceEpoch(epoch int, limit int) ([]FeedEvent, error) {
	cp, err := c.ReadFeedEpochCheckpoint(epoch)
	if err != nil {
		return nil, err
	}
	stopAt := make(map[object.Hash]struct{}, len(cp.Tips)+1)
	for _, tip := range cp.Tips {
		if tip != "" {
			stopAt[object.Hash(tip)] = struct{}{}
		}
	}
	if cp.LegacyHead != "" {
		stopAt[object.Hash(cp.LegacyHead)] = struct{}{}
	}
	return c.walkFeedBounded("", stopAt, limit)
}

func (c *Coordinator) walkFeedBounded(sinceHash string, stopHashes map[object.Hash]struct{}, limit int) ([]FeedEvent, error) {
	if limit <= 0 {
		return nil, nil
	}

	shards, _ := c.listFeedRefs()
	tipHashes := make([]object.Hash, 0, len(shards)+1)
	shardKeys := make([]string, 0, len(shards))
	for k := range shards {
		shardKeys = append(shardKeys, k)
	}
	sort.Strings(shardKeys)
	for _, k := range shardKeys {
		tipHashes = append(tipHashes, shards[k])
	}
	if legacyHead, err := c.Repo.ResolveRef(feedHeadRef); err == nil && legacyHead != "" {
		tipHashes = append(tipHashes, legacyHead)
	}
	if len(tipHashes) == 0 {
		return nil, nil
	}

	// Build causal per-chain stop bounds: stop ONLY the matched chain on
	// sinceHash (and peer chains at tips already causally observed in
	// sinceEntry.ObservedTips), never breaking the entire k-way heap so
	// concurrent unobserved peer events with slightly earlier timestamps
	// are never dropped.
	stopAt := make(map[object.Hash]struct{}, len(stopHashes)+1)
	for h := range stopHashes {
		stopAt[h] = struct{}{}
	}
	if sinceHash != "" {
		sh := object.Hash(sinceHash)
		stopAt[sh] = struct{}{}
		if sinceEntry, ok := c.readFeedEntry(sh); ok {
			for _, tip := range sinceEntry.ObservedTips {
				if tip != "" {
					stopAt[object.Hash(tip)] = struct{}{}
				}
			}
		}
	}

	seen := make(map[object.Hash]bool, len(tipHashes)*2)
	seenEventIDs := make(map[string]bool)
	h := &feedMaxHeap{}
	heap.Init(h)

	enqueue := func(hash object.Hash) {
		if hash == "" || seen[hash] {
			return
		}
		if _, stopped := stopAt[hash]; stopped {
			return
		}
		seen[hash] = true
		entry, ok := c.readFeedEntry(hash)
		if !ok {
			return
		}
		heap.Push(h, feedHeapItem{hash: hash, entry: entry})
	}

	for _, tip := range tipHashes {
		enqueue(tip)
	}

	var events []FeedEvent
	for h.Len() > 0 && len(events) < limit {
		item := heap.Pop(h).(feedHeapItem)
		if sinceHash != "" && string(item.hash) == sinceHash {
			// Stop walking only this chain; do not break the entire k-way heap.
			continue
		}
		if item.entry.Parent != "" {
			enqueue(object.Hash(item.entry.Parent))
		}
		if evID, ok := item.entry.Event.Detail["event_id"].(string); ok && evID != "" {
			if seenEventIDs[evID] {
				continue
			}
			seenEventIDs[evID] = true
		}
		ev := item.entry.Event
		ev.FeedHash = string(item.hash)
		events = append(events, ev)
	}

	return events, nil
}

// --- Task 20: Feed cursor management ---

func (c *Coordinator) cursorFilePath(agentID string) (string, error) {
	safeID := sanitizeFeedAgentID(agentID)
	if safeID == "" {
		return "", fmt.Errorf("invalid empty agent ID for cursor")
	}
	return filepath.Join(c.Repo.GraftDir, "coord", "cursor", safeID), nil
}

// SaveCursor persists an agent's feed read position.
// Stored at .graft/coord/cursor/{agent-id} (local-only, not synced via refs).
func (c *Coordinator) SaveCursor(agentID, feedHash string) error {
	path, err := c.cursorFilePath(agentID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(feedHash), 0o644)
}

// LoadCursor reads an agent's last-read feed position.
func (c *Coordinator) LoadCursor(agentID string) (string, error) {
	path, err := c.cursorFilePath(agentID)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil // no cursor = read from beginning
		}
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// WalkFeedSinceCursor walks the feed from head, stopping at the agent's cursor.
func (c *Coordinator) WalkFeedSinceCursor(agentID string, limit int) ([]FeedEvent, error) {
	cursor, err := c.LoadCursor(agentID)
	if err != nil {
		return nil, err
	}
	return c.WalkFeed(cursor, limit)
}

// --- Task 21: Feed pruning ---

// PruneFeed keeps the newest `keep` entries on each feed chain (all sharded
// refs/coord/feeds/<agent-id> chains plus legacy refs/coord/feed/head) and
// truncates the rest. The oldest retained entry is rewritten with an empty
// parent to break the chain, and any epoch checkpoints or local cursors
// referencing re-hashed kept entries are refreshed so WalkFeedSinceEpoch and
// live cursors remain valid. Returns the total number of entries pruned.
func (c *Coordinator) PruneFeed(keep int) (int, error) {
	if keep <= 0 {
		return 0, nil
	}

	var refs []string
	shards, _ := c.listFeedRefs()
	shardKeys := make([]string, 0, len(shards))
	for k := range shards {
		shardKeys = append(shardKeys, k)
	}
	sort.Strings(shardKeys)
	for _, k := range shardKeys {
		refs = append(refs, feedShardsPrefix+k)
	}
	if _, err := c.Repo.ResolveRef(feedHeadRef); err == nil {
		refs = append(refs, feedHeadRef)
	}

	totalPruned := 0
	remapped := make(map[object.Hash]object.Hash)
	for _, refName := range refs {
		pruned, chainRemap, err := c.pruneFeedChain(refName, keep)
		if err != nil {
			return totalPruned, err
		}
		totalPruned += pruned
		for oldH, newH := range chainRemap {
			remapped[oldH] = newH
		}
	}

	if len(remapped) > 0 {
		if err := c.refreshEpochCheckpointsAfterPrune(remapped); err != nil {
			return totalPruned, err
		}
		c.refreshCursorsAfterPrune(remapped)
	}
	return totalPruned, nil
}

func (c *Coordinator) pruneFeedChain(refName string, keep int) (int, map[object.Hash]object.Hash, error) {
	headHash, err := c.Repo.ResolveRef(refName)
	if err != nil {
		return 0, nil, nil // empty feed
	}

	// Walk the full chain to collect all entries with their original hashes.
	type rawEntry struct {
		oldHash object.Hash
		entry   FeedEntry
	}
	var all []rawEntry
	seen := make(map[object.Hash]bool)
	cur := headHash
	for cur != "" && !seen[cur] {
		seen[cur] = true
		blob, err := c.Repo.Store.ReadBlob(cur)
		if err != nil {
			break
		}
		var e FeedEntry
		if err := json.Unmarshal(blob.Data, &e); err != nil {
			break
		}
		all = append(all, rawEntry{oldHash: cur, entry: e})
		cur = object.Hash(e.Parent)
	}

	if len(all) <= keep {
		return 0, nil, nil // nothing to prune
	}

	pruned := len(all) - keep
	kept := all[:keep] // newest entries (head-first order)

	// Rebuild the chain from tail to head with corrected parent pointers.
	remap := make(map[object.Hash]object.Hash, len(kept))
	var prevHash string
	for i := len(kept) - 1; i >= 0; i-- {
		kept[i].entry.Parent = prevHash
		data, err := json.Marshal(kept[i].entry)
		if err != nil {
			return 0, nil, fmt.Errorf("marshal pruned entry: %w", err)
		}
		h, err := c.Repo.Store.WriteBlob(&object.Blob{Data: data})
		if err != nil {
			return 0, nil, fmt.Errorf("write pruned blob: %w", err)
		}
		remap[kept[i].oldHash] = h
		prevHash = string(h)
	}

	// Update head ref to new chain head via CAS.
	newHead := object.Hash(prevHash)
	if err := c.Repo.UpdateRefCAS(refName, newHead, headHash); err != nil {
		return 0, nil, fmt.Errorf("update head %s after prune: %w", refName, err)
	}

	return pruned, remap, nil
}

// refreshEpochCheckpointsAfterPrune updates epoch checkpoint tips that point to
// re-hashed kept feed entries so WalkFeedSinceEpoch continues stopping at the
// exact checkpoint boundary after PruneFeed.
func (c *Coordinator) refreshEpochCheckpointsAfterPrune(remapped map[object.Hash]object.Hash) error {
	_, epochs := c.listFeedRefs()
	if len(epochs) == 0 {
		return nil
	}
	nums := make([]int, 0, len(epochs))
	for n := range epochs {
		nums = append(nums, n)
	}
	sort.Ints(nums)

	epochRemap := make(map[object.Hash]object.Hash)
	for _, n := range nums {
		oldEpochHash := epochs[n]
		var cp FeedEpochCheckpoint
		if err := c.readJSONBlob(oldEpochHash, &cp); err != nil {
			continue
		}
		changed := false
		for agentID, tip := range cp.Tips {
			if newTip, ok := remapped[object.Hash(tip)]; ok && string(newTip) != tip {
				cp.Tips[agentID] = string(newTip)
				changed = true
			}
		}
		if cp.LegacyHead != "" {
			if newTip, ok := remapped[object.Hash(cp.LegacyHead)]; ok && string(newTip) != cp.LegacyHead {
				cp.LegacyHead = string(newTip)
				changed = true
			}
		}
		if cp.PrevEpoch != "" {
			if newPrev, ok := epochRemap[object.Hash(cp.PrevEpoch)]; ok && string(newPrev) != cp.PrevEpoch {
				cp.PrevEpoch = string(newPrev)
				changed = true
			}
		}
		if !changed {
			continue
		}
		data, err := json.Marshal(cp)
		if err != nil {
			return fmt.Errorf("marshal refreshed epoch %d: %w", n, err)
		}
		newEpochHash, err := c.Repo.Store.WriteBlob(&object.Blob{Data: data})
		if err != nil {
			return fmt.Errorf("write refreshed epoch %d: %w", n, err)
		}
		refName := fmt.Sprintf("%s%d", feedEpochPrefix, n)
		if err := c.Repo.UpdateRefCAS(refName, newEpochHash, oldEpochHash); err != nil {
			return fmt.Errorf("update refreshed epoch %d: %w", n, err)
		}
		epochRemap[oldEpochHash] = newEpochHash
	}
	return nil
}

// refreshCursorsAfterPrune updates saved local cursors that point to kept
// entries whose blob hashes changed during PruneFeed (leaving pruned/stale
// cursors untouched so WalkFeedSinceCursor gracefully resets them).
func (c *Coordinator) refreshCursorsAfterPrune(remapped map[object.Hash]object.Hash) {
	dir := filepath.Join(c.Repo.GraftDir, "coord", "cursor")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		oldHash := object.Hash(strings.TrimSpace(string(data)))
		if newHash, ok := remapped[oldHash]; ok && newHash != oldHash {
			_ = os.WriteFile(path, []byte(newHash), 0o644)
		}
	}
}

// --- Task 22: Feed overflow merge ---

// MergeOverflow reads .graft/coord/feed-overflow/*.json files and appends
// them to the feed chain. Successfully merged files are removed.
func (c *Coordinator) MergeOverflow() (int, error) {
	dir := filepath.Join(c.Repo.GraftDir, "coord", "feed-overflow")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}

	merged := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var evt FeedEvent
		if err := json.Unmarshal(data, &evt); err != nil {
			continue
		}
		if err := c.AppendFeed(evt); err != nil {
			continue // will retry next time
		}
		os.Remove(path)
		merged++
	}
	return merged, nil
}
