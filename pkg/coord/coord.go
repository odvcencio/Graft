package coord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/odvcencio/graft/pkg/entity"
	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/remote"
	"github.com/odvcencio/graft/pkg/repo"
)

// Coordinator manages agent coordination for a graft repository.
type Coordinator struct {
	Repo    *repo.Repo
	AgentID string
	Config  CoordinatorConfig
}

type CoordinatorConfig struct {
	HeartbeatInterval time.Duration
	StaleThreshold    time.Duration
	ConflictMode      string // "advisory", "soft_block", "hard_block"
	AutoPushCoord     bool
}

var DefaultConfig = CoordinatorConfig{
	HeartbeatInterval: 30 * time.Second,
	StaleThreshold:    120 * time.Second,
	ConflictMode:      "advisory",
}

// New creates a Coordinator for the given repo.
func New(r *repo.Repo, cfg CoordinatorConfig) *Coordinator {
	return &Coordinator{Repo: r, Config: cfg}
}

// refPath returns the full ref name for a coord sub-namespace.
func refPath(parts ...string) string {
	path := "refs/coord"
	for _, p := range parts {
		path += "/" + p
	}
	return path
}

// writeJSONBlob serializes v to JSON, writes as a blob, returns the hash.
func (c *Coordinator) writeJSONBlob(v any) (object.Hash, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("marshal: %w", err)
	}
	return c.Repo.Store.WriteBlob(&object.Blob{Data: data})
}

// readJSONBlob reads a blob by hash and unmarshals JSON into v.
func (c *Coordinator) readJSONBlob(h object.Hash, v any) error {
	blob, err := c.Repo.Store.ReadBlob(h)
	if err != nil {
		return fmt.Errorf("read blob %s: %w", h, err)
	}
	return json.Unmarshal(blob.Data, v)
}

// ShouldAutoPush returns true when coord refs should be pushed after mutations.
func (c *Coordinator) ShouldAutoPush() bool {
	return c.Config.AutoPushCoord
}

// collectCoordPushRoots returns every object hash that must be pushed to fully
// transfer the coord state named by coordRefs, optionally stopping whenever a
// hash is already present in remoteHave (avoiding full genesis walks on every
// push). Most coord families store one self-contained blob per ref (the tip IS
// the whole object). Sharded feed chains (refs/coord/feeds/*) and legacy
// refs/coord/feed/head are hash-linked chains whose Parent pointers live inside
// blob bodies and are invisible to graft's object-graph traversal (pkg/remote
// referencedHashes returns nil for TypeBlob), so we walk every feed chain
// explicitly until reaching a hash in remoteHave or the chain tail.
func (c *Coordinator) collectCoordPushRoots(coordRefs map[string]object.Hash, remoteHave ...map[object.Hash]struct{}) []object.Hash {
	var have map[object.Hash]struct{}
	if len(remoteHave) == 1 {
		have = remoteHave[0]
	} else if len(remoteHave) > 1 {
		have = make(map[object.Hash]struct{})
		for _, m := range remoteHave {
			for h := range m {
				have[h] = struct{}{}
			}
		}
	}

	isRemote := func(h object.Hash) bool {
		if len(have) == 0 {
			return false
		}
		_, ok := have[h]
		return ok
	}

	seen := make(map[object.Hash]bool, len(coordRefs))
	var roots []object.Hash
	add := func(h object.Hash) bool {
		if h == "" || seen[h] || isRemote(h) {
			return false
		}
		seen[h] = true
		roots = append(roots, h)
		return true
	}

	names := make([]string, 0, len(coordRefs))
	for name := range coordRefs {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		tip := coordRefs[name]
		if tip == "" || isRemote(tip) {
			continue
		}
		fullName := "refs/" + name
		isLegacyFeed := fullName == feedHeadRef
		isEpochRef := strings.HasPrefix(fullName, feedEpochPrefix)
		isShardedFeed := strings.HasPrefix(fullName, feedShardsPrefix) && !isEpochRef

		switch {
		case isLegacyFeed || isShardedFeed:
			// Walk feed chain head -> parent, stopping at any hash already on remote.
			cur := tip
			for cur != "" {
				if !add(cur) {
					break
				}
				blob, err := c.Repo.Store.ReadBlob(cur)
				if err != nil {
					break
				}
				var entry FeedEntry
				if err := json.Unmarshal(blob.Data, &entry); err != nil {
					break
				}
				cur = object.Hash(entry.Parent)
			}
		case isEpochRef:
			// Walk epoch checkpoint chain via PrevEpoch, stopping at remoteHave.
			cur := tip
			for cur != "" {
				if !add(cur) {
					break
				}
				blob, err := c.Repo.Store.ReadBlob(cur)
				if err != nil {
					break
				}
				var cp FeedEpochCheckpoint
				if err := json.Unmarshal(blob.Data, &cp); err != nil {
					break
				}
				cur = object.Hash(cp.PrevEpoch)
			}
		default:
			add(tip)
		}
	}
	return roots
}

// isFeedChainRelRef reports whether relRef (without "refs/" prefix) is a
// hash-linked feed chain (sharded coord/feeds/<agent> or legacy
// coord/feed/head), excluding immutable epoch checkpoints.
func isFeedChainRelRef(relRef string) bool {
	if relRef == feedHeadRelRef {
		return true
	}
	return strings.HasPrefix(relRef, feedShardsRelPrefix) && !strings.HasPrefix(relRef, feedEpochRelPrefix)
}

// isFeedFastForward reports whether localTip is a fast-forward descendant of
// remoteTip (remoteTip is empty, equal to localTip, or reachable by walking
// FeedEntry.Parent links from localTip in the local object store). Returns
// false when remoteTip is ahead, diverged, or absent locally so a stale peer
// copy can never rewind a remote feed tip.
func (c *Coordinator) isFeedFastForward(localTip, remoteTip object.Hash) bool {
	if remoteTip == "" || remoteTip == localTip {
		return true
	}
	if localTip == "" {
		return false
	}
	seen := make(map[object.Hash]bool)
	cur := localTip
	for cur != "" && !seen[cur] {
		if cur == remoteTip {
			return true
		}
		seen[cur] = true
		entry, ok := c.readFeedEntry(cur)
		if !ok {
			return false
		}
		cur = object.Hash(entry.Parent)
	}
	return false
}

// shouldPushCoordRef reports whether local refName -> newHash may safely update
// remoteRefs[refName]. Feed shards enforce ownership (when c.AgentID is set,
// only push self's shard) and strict fast-forward chain ancestry; epoch
// checkpoints are immutable once published on the remote.
func (c *Coordinator) shouldPushCoordRef(refName string, newHash object.Hash, remoteTip object.Hash) bool {
	if newHash == "" || remoteTip == newHash {
		return false
	}
	if strings.HasPrefix(refName, feedEpochRelPrefix) {
		return remoteTip == ""
	}
	if isFeedChainRelRef(refName) {
		if refName != feedHeadRelRef && c.AgentID != "" {
			selfShard := feedShardsRelPrefix + sanitizeFeedAgentID(c.AgentID)
			if refName != selfShard {
				return false
			}
		}
		return c.isFeedFastForward(newHash, remoteTip)
	}
	return true
}

func (c *Coordinator) newestShardedFeedTip(coordRefs map[string]object.Hash) object.Hash {
	var bestHash object.Hash
	var bestTime time.Time
	hasBest := false

	for name, tip := range coordRefs {
		if tip == "" || !strings.HasPrefix(name, feedShardsRelPrefix) || strings.HasPrefix(name, feedEpochRelPrefix) {
			continue
		}
		var ts time.Time
		if entry, ok := c.readFeedEntry(tip); ok {
			ts = entry.Timestamp
		}
		if !hasBest || ts.After(bestTime) || (ts.Equal(bestTime) && string(tip) > string(bestHash)) {
			bestHash = tip
			bestTime = ts
			hasBest = true
		}
	}
	return bestHash
}

// PushCoordRefs pushes refs/coord/ to all configured remotes.
// Called after AppendFeed and OnCommit when AutoPushCoord is enabled.
// Uses the repo config to discover remotes and pushes coord refs in batch.
func (c *Coordinator) PushCoordRefs() error {
	cfg, err := c.Repo.ReadConfig()
	if err != nil || len(cfg.Remotes) == 0 {
		return nil // no remotes configured
	}
	coordRefs := c.listCoordRefsSafe()
	if len(coordRefs) == 0 {
		return nil // no coord refs to push
	}
	var lastErr error
	for name, remoteURL := range cfg.Remotes {
		if err := c.pushCoordRefsToRemote(coordRefs, remoteURL); err != nil {
			lastErr = fmt.Errorf("push coord refs to %q: %w", name, err)
		}
	}
	return lastErr
}

// pushCoordRefsToRemote fetches remote refs once, filters out stale/non-fast-forward
// feed refs so peers' newer remote tips are never rewound, pushes only the delta
// coord objects not already present on the remote (incremental feed walks via
// collectCoordPushRoots), and applies all changed coord ref updates in a single
// batch UpdateRefs RPC with partial-conflict retry.
func (c *Coordinator) pushCoordRefsToRemote(coordRefs map[string]object.Hash, remoteURL string) error {
	ctx := context.Background()
	client, err := remote.NewClient(remoteURL)
	if err != nil {
		return err
	}

	remoteRefs, err := client.ListRefs(ctx)
	if err != nil {
		return err
	}

	pending := make(map[string]object.Hash, len(coordRefs)+1)
	for refName, newHash := range coordRefs {
		if c.shouldPushCoordRef(refName, newHash, remoteRefs[refName]) {
			pending[refName] = newHash
		}
	}

	// Backward-compatibility seed: when a remote has never had coord/feed/head
	// set (and no local legacy coord/feed/head exists), seed it once alongside
	// the initial sharded push. Once set on the remote, sharded agents never
	// contend on coord/feed/head again.
	compatSeedHead := false
	if _, hasLocalLegacy := coordRefs[feedHeadRelRef]; !hasLocalLegacy && remoteRefs[feedHeadRelRef] == "" {
		if newestTip := c.newestShardedFeedTip(pending); newestTip != "" {
			pending[feedHeadRelRef] = newestTip
			compatSeedHead = true
		}
	}
	if len(pending) == 0 {
		return nil
	}

	remoteHave := make(map[object.Hash]struct{}, len(remoteRefs))
	for _, h := range remoteRefs {
		if h != "" {
			remoteHave[h] = struct{}{}
		}
	}

	roots := c.collectCoordPushRoots(pending, remoteHave)
	if len(roots) > 0 {
		objs := make([]remote.ObjectRecord, 0, len(roots))
		for _, h := range roots {
			typ, data, err := c.Repo.Store.Read(h)
			if err != nil {
				return fmt.Errorf("read coord object %s: %w", h, err)
			}
			objs = append(objs, remote.ObjectRecord{Hash: h, Type: typ, Data: data})
		}
		if err := client.PushObjects(ctx, objs); err != nil {
			return err
		}
	}

	return c.batchCASUpdateRemoteRefs(ctx, client, remoteRefs, pending, compatSeedHead)
}

// batchCASUpdateRemoteRefs sends all pending coord ref updates in a single
// UpdateRefs RPC. On ref_conflict it re-fetches remoteRefs, drops any refs that
// already landed, drops compat coord/feed/head if another agent already seeded
// it, drops any feed ref whose remote tip advanced past local (never rewinding),
// and retries only the remaining refs up to maxCASRetries.
func (c *Coordinator) batchCASUpdateRemoteRefs(ctx context.Context, client *remote.Client, remoteRefs map[string]object.Hash, pending map[string]object.Hash, compatSeedHead bool) error {
	var lastErr error
	zeroProgressRetries := 0
	prevPendingCount := len(pending)

	sortPending := func() []string {
		names := make([]string, 0, len(pending))
		for name := range pending {
			if compatSeedHead && name == feedHeadRelRef {
				continue
			}
			names = append(names, name)
		}
		sort.Strings(names)
		// Place the one-time compat coord/feed/head seed last so sharded refs
		// land first even if two agents race on an empty remote.
		if compatSeedHead {
			if _, ok := pending[feedHeadRelRef]; ok {
				names = append(names, feedHeadRelRef)
			}
		}
		return names
	}

	for attempt := 0; attempt < maxCASRetries && len(pending) > 0; attempt++ {
		if attempt > 0 {
			var err error
			remoteRefs, err = client.ListRefs(ctx)
			if err != nil {
				return err
			}
			if compatSeedHead && remoteRefs[feedHeadRelRef] != "" {
				delete(pending, feedHeadRelRef)
				compatSeedHead = false
			}
			for refName, newHash := range pending {
				if !c.shouldPushCoordRef(refName, newHash, remoteRefs[refName]) {
					delete(pending, refName)
				}
			}
			if len(pending) == 0 {
				return nil
			}
			if len(pending) >= prevPendingCount {
				zeroProgressRetries++
			} else {
				zeroProgressRetries = 0
			}
			prevPendingCount = len(pending)

			// If repeated batch attempts make zero progress across multiple refs,
			// update remaining refs individually so healthy refs land and only
			// persistently conflicted refs retry.
			if zeroProgressRetries >= 2 && len(pending) > 1 {
				names := sortPending()
				var firstErr error
				for _, name := range names {
					isCompat := compatSeedHead && name == feedHeadRelRef
					if err := c.casUpdateRemoteRefChecked(ctx, client, name, pending[name], isCompat); err != nil && firstErr == nil {
						firstErr = err
					}
				}
				return firstErr
			}
		}

		names := sortPending()
		updates := make([]remote.RefUpdate, 0, len(names))
		for _, name := range names {
			old := remoteRefs[name]
			nh := pending[name]
			updates = append(updates, remote.RefUpdate{
				Name: name,
				Old:  &old,
				New:  &nh,
			})
		}

		if _, err := client.UpdateRefs(ctx, updates); err != nil {
			var re *remote.RemoteError
			if errors.As(err, &re) && re.Code == "ref_conflict" {
				lastErr = err
				continue
			}
			return err
		}
		return nil
	}
	if len(pending) > 0 {
		return fmt.Errorf("batch update %d coord refs: exceeded %d CAS retries: %w", len(pending), maxCASRetries, lastErr)
	}
	return nil
}

// casUpdateRemoteRefChecked updates a single ref with compare-and-swap while
// enforcing fast-forward ancestry on feed refs and dropping compat
// coord/feed/head seeds once any agent has populated it.
func (c *Coordinator) casUpdateRemoteRefChecked(ctx context.Context, client *remote.Client, refName string, newHash object.Hash, isCompatSeed bool) error {
	var lastErr error
	for attempt := 0; attempt < maxCASRetries; attempt++ {
		remoteRefs, err := client.ListRefs(ctx)
		if err != nil {
			return err
		}
		old := remoteRefs[refName] // "" if absent
		if isCompatSeed && old != "" {
			return nil
		}
		if !c.shouldPushCoordRef(refName, newHash, old) {
			return nil // already current, or remote moved ahead (never rewind)
		}
		nh := newHash
		if _, err := client.UpdateRefs(ctx, []remote.RefUpdate{{Name: refName, Old: &old, New: &nh}}); err != nil {
			var re *remote.RemoteError
			if errors.As(err, &re) && re.Code == "ref_conflict" {
				lastErr = err
				continue // remote moved; re-read and re-check ancestry
			}
			return err
		}
		return nil
	}
	return fmt.Errorf("ref %q: exceeded %d CAS retries: %w", refName, maxCASRetries, lastErr)
}

// casUpdateRemoteRef sets refName to newHash on the remote via compare-and-swap
// against the remote's current value, retrying on a remote CAS conflict (e.g.
// another agent advanced coord/feed/head concurrently).
func casUpdateRemoteRef(ctx context.Context, client *remote.Client, refName string, newHash object.Hash) error {
	var lastErr error
	for attempt := 0; attempt < maxCASRetries; attempt++ {
		remoteRefs, err := client.ListRefs(ctx)
		if err != nil {
			return err
		}
		old := remoteRefs[refName] // "" if absent
		if old == newHash {
			return nil // already current
		}
		nh := newHash
		if _, err := client.UpdateRefs(ctx, []remote.RefUpdate{{Name: refName, Old: &old, New: &nh}}); err != nil {
			var re *remote.RemoteError
			if errors.As(err, &re) && re.Code == "ref_conflict" {
				lastErr = err
				continue // remote moved; re-read and retry
			}
			return err
		}
		return nil
	}
	return fmt.Errorf("ref %q: exceeded %d CAS retries: %w", refName, maxCASRetries, lastErr)
}

// OnCommit runs after a successful graft commit:
// 1. Builds entity change list from committed entities (by diffing HEAD vs parent)
// 2. Runs AnalyzeImpact to determine cross-repo effects
// 3. Appends a feed event with the impact report
// 4. Releases editing claims on committed entities
func (c *Coordinator) OnCommit(commitHash object.Hash, workspaces map[string]string) error {
	if c.AgentID == "" {
		return fmt.Errorf("no active agent; call RegisterAgent first")
	}

	// Read the commit to find parent and tree
	commit, err := c.Repo.Store.ReadCommit(commitHash)
	if err != nil {
		return fmt.Errorf("read commit: %w", err)
	}

	// Diff the commit tree against parent to identify changed entities
	var changes []EntityChange
	if len(commit.Parents) > 0 {
		parentCommit, err := c.Repo.Store.ReadCommit(commit.Parents[0])
		if err != nil {
			return fmt.Errorf("read parent commit %s: %w", commit.Parents[0], err)
		}
		changes = c.diffTrees(parentCommit.TreeHash, commit.TreeHash)
	}
	// If no parent (initial commit), treat all entities as added
	if len(commit.Parents) == 0 {
		changes = c.treeEntities(commit.TreeHash, "entity_added")
	}

	// Run impact analysis
	var impact *ImpactReport
	if len(changes) > 0 && len(workspaces) > 0 {
		impact, _ = c.AnalyzeImpact(changes, workspaces)
	}

	// Release editing claims on committed entities before publishing the commit
	// event so peers reacting to the feed see the locks already cleared.
	claims, err := c.ListClaims()
	if err != nil {
		return fmt.Errorf("list claims: %w", err)
	}
	for _, cl := range claims {
		if cl.Agent != c.AgentID || !IsWriteClaimMode(cl.Mode) {
			continue
		}
		for _, change := range changes {
			sameFile := cl.File == "" || cl.File == change.File
			if cl.EntityKey == change.Key ||
				cl.EntityKey == "file:"+change.File ||
				(sameFile && extractNameFromKey(cl.EntityKey) != "" && extractNameFromKey(cl.EntityKey) == extractNameFromKey(change.Key)) {
				if relErr := c.ReleaseClaim(cl.EntityKeyHash); relErr != nil {
					return fmt.Errorf("release claim %s: %w", cl.EntityKey, relErr)
				}
				break
			}
		}
	}

	// Get agent info for the feed event
	agentName := c.AgentID
	if agent, err := c.GetAgent(c.AgentID); err == nil {
		agentName = agent.Name
	}

	// Append feed event
	event := FeedEvent{
		Event:      "commit",
		AgentID:    c.AgentID,
		AgentName:  agentName,
		CommitHash: string(commitHash),
		Entities:   changes,
		Impact:     impact,
		Source:     "coord",
	}
	if err := c.AppendFeed(event); err != nil {
		return fmt.Errorf("append feed: %w", err)
	}

	// Auto-push coord refs if configured
	if c.ShouldAutoPush() {
		_ = c.PushCoordRefs()
	}

	return nil
}

// PostCommitHook generates a feed event for any commit (including git/buckley commits).
// Unlike OnCommit, this does not release claims -- it only publishes the feed event.
// This enables external tooling to trigger coord feed events after non-graft commits.
func (c *Coordinator) PostCommitHook(commitHash object.Hash) error {
	if c.AgentID == "" {
		return fmt.Errorf("no active agent; call RegisterAgent first")
	}

	commit, err := c.Repo.Store.ReadCommit(commitHash)
	if err != nil {
		return fmt.Errorf("read commit: %w", err)
	}

	var changes []EntityChange
	if len(commit.Parents) > 0 {
		parentCommit, err := c.Repo.Store.ReadCommit(commit.Parents[0])
		if err == nil {
			changes = c.diffTrees(parentCommit.TreeHash, commit.TreeHash)
		}
	}
	if len(commit.Parents) == 0 {
		changes = c.treeEntities(commit.TreeHash, "entity_added")
	}

	agentName := c.AgentID
	if agent, err := c.GetAgent(c.AgentID); err == nil {
		agentName = agent.Name
	}

	event := FeedEvent{
		Event:      "commit",
		AgentID:    c.AgentID,
		AgentName:  agentName,
		CommitHash: string(commitHash),
		Entities:   changes,
		Source:     "coord",
	}

	if err := c.AppendFeed(event); err != nil {
		return fmt.Errorf("append feed: %w", err)
	}

	if c.ShouldAutoPush() {
		_ = c.PushCoordRefs()
	}

	return nil
}

// PublishToFeed publishes a state-transition event to the feed chain.
func (c *Coordinator) PublishToFeed(eventType string, detail map[string]any) error {
	if c.AgentID == "" {
		return nil
	}
	agentName := c.AgentID
	if agent, err := c.GetAgent(c.AgentID); err == nil {
		agentName = agent.Name
	}
	return c.AppendFeed(FeedEvent{
		Event:     eventType,
		AgentID:   c.AgentID,
		AgentName: agentName,
		Detail:    detail,
		Source:    "coord",
	})
}

// PublishDigestToFeed publishes an activity digest from the MCP layer.
func (c *Coordinator) PublishDigestToFeed(digest *ActivityDigest) error {
	if c.AgentID == "" {
		return nil
	}
	agentName := c.AgentID
	if agent, err := c.GetAgent(c.AgentID); err == nil {
		agentName = agent.Name
	}
	return c.AppendFeed(FeedEvent{
		Event:     "activity_digest",
		AgentID:   c.AgentID,
		AgentName: agentName,
		Digest:    digest,
		Source:    "mcp",
	})
}

// diffTrees compares two tree hashes and returns real structural entity changes
// across all supported languages (reusing persisted v2 chunks without re-parsing),
// falling back to file-level entries only when no declaration entities exist.
func (c *Coordinator) diffTrees(oldTree, newTree object.Hash) []EntityChange {
	oldEntries, err := c.Repo.FlattenTree(oldTree)
	if err != nil {
		return nil
	}
	newEntries, err := c.Repo.FlattenTree(newTree)
	if err != nil {
		return nil
	}

	oldMap := make(map[string]repo.TreeFileEntry, len(oldEntries))
	for _, e := range oldEntries {
		oldMap[e.Path] = e
	}
	newMap := make(map[string]repo.TreeFileEntry, len(newEntries))
	for _, e := range newEntries {
		newMap[e.Path] = e
	}

	var changes []EntityChange

	for path, newEntry := range newMap {
		oldEntry, existed := oldMap[path]
		if existed && oldEntry.BlobHash == newEntry.BlobHash {
			continue
		}
		if newEntry.EntityListHash != "" || (existed && oldEntry.EntityListHash != "") {
			var oldEL, newEL *entity.EntityList
			if existed {
				oldEL, _, _ = c.Repo.ReadOrExtractEntityList(oldEntry)
			}
			newEL, _, _ = c.Repo.ReadOrExtractEntityList(newEntry)
			if entChanges := diffEntityListsForCoord(path, oldEL, newEL); len(entChanges) > 0 {
				changes = append(changes, entChanges...)
				continue
			}
		}

		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		changeKind := "body_changed"
		if !existed {
			changeKind = "entity_added"
		}
		changes = append(changes, EntityChange{
			Key:    "file:" + path,
			File:   path,
			Change: changeKind,
		})
	}

	for path, oldEntry := range oldMap {
		if _, exists := newMap[path]; exists {
			continue
		}
		if oldEntry.EntityListHash != "" {
			if oldEL, _, lErr := c.Repo.ReadOrExtractEntityList(oldEntry); lErr == nil {
				if entChanges := diffEntityListsForCoord(path, oldEL, nil); len(entChanges) > 0 {
					changes = append(changes, entChanges...)
					continue
				}
			}
		}
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		changes = append(changes, EntityChange{
			Key:    "file:" + path,
			File:   path,
			Change: "entity_removed",
		})
	}

	return changes
}

// treeEntities returns all declarations (or file fallbacks) in a tree as entity changes.
func (c *Coordinator) treeEntities(treeHash object.Hash, changeType string) []EntityChange {
	entries, err := c.Repo.FlattenTree(treeHash)
	if err != nil {
		return nil
	}

	var changes []EntityChange
	for _, e := range entries {
		if e.EntityListHash != "" {
			if el, _, lErr := c.Repo.ReadOrExtractEntityList(e); lErr == nil && el != nil {
				var added []EntityChange
				for i := range el.Entities {
					ent := &el.Entities[i]
					if ent.Kind != entity.KindDeclaration || ent.Name == "" {
						continue
					}
					added = append(added, EntityChange{
						Key:          ent.IdentityKey(),
						File:         e.Path,
						Change:       changeType,
						NewSignature: ent.Signature,
					})
				}
				if len(added) > 0 {
					changes = append(changes, added...)
					continue
				}
			}
		}
		if strings.HasSuffix(e.Path, "_test.go") {
			continue
		}
		changes = append(changes, EntityChange{
			Key:    "file:" + e.Path,
			File:   e.Path,
			Change: changeType,
		})
	}
	return changes
}

func diffEntityListsForCoord(path string, oldEL, newEL *entity.EntityList) []EntityChange {
	oldMap := entity.BuildEntityMap(oldEL)
	newMap := entity.BuildEntityMap(newEL)

	var out []EntityChange
	if newEL != nil {
		for i := range newEL.Entities {
			ne := &newEL.Entities[i]
			if ne.Kind != entity.KindDeclaration || ne.Name == "" {
				continue
			}
			key := ne.IdentityKey()
			oe, existed := oldMap[key]
			if !existed {
				out = append(out, EntityChange{
					Key:          key,
					File:         path,
					Change:       "entity_added",
					NewSignature: ne.Signature,
				})
				continue
			}
			if oe.BodyHash == ne.BodyHash {
				continue
			}
			if oe.Signature != ne.Signature {
				out = append(out, EntityChange{
					Key:          key,
					File:         path,
					Change:       "signature_changed",
					Breaking:     true,
					OldSignature: oe.Signature,
					NewSignature: ne.Signature,
				})
			} else {
				out = append(out, EntityChange{
					Key:          key,
					File:         path,
					Change:       "body_changed",
					OldSignature: oe.Signature,
					NewSignature: ne.Signature,
				})
			}
		}
	}
	if oldEL != nil {
		for i := range oldEL.Entities {
			oe := &oldEL.Entities[i]
			if oe.Kind != entity.KindDeclaration || oe.Name == "" {
				continue
			}
			key := oe.IdentityKey()
			if _, stillExists := newMap[key]; !stillExists {
				out = append(out, EntityChange{
					Key:          key,
					File:         path,
					Change:       "entity_removed",
					Breaking:     true,
					OldSignature: oe.Signature,
				})
			}
		}
	}
	return out
}
