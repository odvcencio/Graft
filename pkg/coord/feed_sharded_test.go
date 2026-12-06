package coord

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/odvcencio/graft/pkg/object"
)

// orchardSpy wraps fakeOrchard's HTTP handler to count RPCs and inspect batch
// sizes and pushed object counts without modifying fakeorchard_test.go.
type orchardSpy struct {
	mu               sync.Mutex
	fake             *fakeOrchard
	listRefsCalls    int
	updateRefsCalls  int
	pushObjectsCalls int
	pushedObjects    []object.Hash
	updateBatches    [][]string
}

func newOrchardSpy(t *testing.T) (*orchardSpy, *httptest.Server) {
	t.Helper()
	fake := &fakeOrchard{
		store: object.NewStore(t.TempDir()),
		refs:  map[string]object.Hash{},
	}
	spy := &orchardSpy{fake: fake}
	ts := httptest.NewServer(http.HandlerFunc(spy.handle))
	return spy, ts
}

func (s *orchardSpy) baseURL(ts *httptest.Server) string {
	return s.fake.baseURL(ts)
}

func (s *orchardSpy) resetCounts() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listRefsCalls = 0
	s.updateRefsCalls = 0
	s.pushObjectsCalls = 0
	s.pushedObjects = nil
	s.updateBatches = nil
}

func (s *orchardSpy) handle(w http.ResponseWriter, r *http.Request) {
	var bodyCopy []byte
	if r.Body != nil {
		bodyCopy, _ = io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(bodyCopy))
	}

	switch {
	case r.Method == http.MethodGet && r.URL.Path == fakeBasePath+"/refs":
		s.mu.Lock()
		s.listRefsCalls++
		s.mu.Unlock()
	case r.Method == http.MethodPost && r.URL.Path == fakeBasePath+"/refs":
		var req struct {
			Updates []refUpdateWire `json:"updates"`
		}
		_ = json.Unmarshal(bodyCopy, &req)
		names := make([]string, 0, len(req.Updates))
		for _, u := range req.Updates {
			names = append(names, u.Name)
		}
		s.mu.Lock()
		s.updateRefsCalls++
		s.updateBatches = append(s.updateBatches, names)
		s.mu.Unlock()
	case r.Method == http.MethodPost && r.URL.Path == fakeBasePath+"/objects":
		if ct := r.Header.Get("Content-Type"); strings.Contains(ct, "x-ndjson") {
			dec := json.NewDecoder(bytes.NewReader(bodyCopy))
			var hashes []object.Hash
			for {
				var rec struct {
					Hash string `json:"hash"`
					Type string `json:"type"`
					Data []byte `json:"data"`
				}
				if err := dec.Decode(&rec); err != nil {
					break
				}
				h := object.Hash(rec.Hash)
				if h == "" {
					h = object.HashObject(object.ObjectType(rec.Type), rec.Data)
				}
				hashes = append(hashes, h)
			}
			s.mu.Lock()
			s.pushObjectsCalls++
			s.pushedObjects = append(s.pushedObjects, hashes...)
			s.mu.Unlock()
		}
	}

	s.fake.handle(w, r)
}

func TestShardedFeed_16ConcurrentAgentsZeroCASContention(t *testing.T) {
	c := newTestCoordinator(t)

	const numAgents = 16
	const eventsPerAgent = 5
	const totalEvents = numAgents * eventsPerAgent

	var totalRetries atomic.Int64
	var errCount atomic.Int64
	errCh := make(chan error, totalEvents)

	start := make(chan struct{})
	var wg sync.WaitGroup
	for a := 0; a < numAgents; a++ {
		wg.Add(1)
		go func(agentIdx int) {
			defer wg.Done()
			agentID := fmt.Sprintf("agent-%02d", agentIdx)
			<-start
			for seq := 0; seq < eventsPerAgent; seq++ {
				retries, err := c.appendFeedCounted(FeedEvent{
					Event:     "entity_changed",
					AgentID:   agentID,
					AgentName: agentID,
					Entities: []EntityChange{{
						Key:    fmt.Sprintf("func:%s_%d", agentID, seq),
						File:   fmt.Sprintf("%s.go", agentID),
						Change: "body_changed",
					}},
				})
				totalRetries.Add(int64(retries))
				if err != nil {
					errCount.Add(1)
					errCh <- fmt.Errorf("%s seq %d: %w", agentID, seq, err)
				}
			}
		}(a)
	}
	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Errorf("concurrent AppendFeed error: %v", err)
	}
	if errCount.Load() != 0 {
		t.Fatalf("expected 0 errors, got %d", errCount.Load())
	}
	if totalRetries.Load() != 0 {
		t.Fatalf("expected ZERO CAS retries across 16 sharded agents, got %d", totalRetries.Load())
	}

	// Verify overflow directory was never needed.
	overflowDir := filepath.Join(c.Repo.GraftDir, "coord", "feed-overflow")
	if entries, err := os.ReadDir(overflowDir); err == nil && len(entries) > 0 {
		t.Fatalf("expected 0 overflow files, got %d", len(entries))
	}

	// Verify all 16 per-agent shard refs exist and legacy refs/coord/feed/head was not created.
	if _, err := c.Repo.ResolveRef(feedHeadRef); err == nil {
		t.Fatalf("expected legacy %s to remain unused when AgentID is set", feedHeadRef)
	}
	shards, _ := c.listFeedRefs()
	if len(shards) != numAgents {
		t.Fatalf("expected %d sharded feed refs, got %d", numAgents, len(shards))
	}
	observedPeerTips := 0
	for a := 0; a < numAgents; a++ {
		agentID := fmt.Sprintf("agent-%02d", a)
		tip, ok := shards[agentID]
		if !ok || tip == "" {
			t.Fatalf("missing shard ref for %s", agentID)
		}
		// Walk shard chain directly to confirm length == eventsPerAgent.
		chainLen := 0
		cur := tip
		for cur != "" {
			entry, ok := c.readFeedEntry(cur)
			if !ok {
				t.Fatalf("failed to read shard %s entry %s", agentID, cur)
			}
			if len(entry.ObservedTips) > 0 {
				observedPeerTips++
			}
			chainLen++
			cur = object.Hash(entry.Parent)
		}
		if chainLen != eventsPerAgent {
			t.Errorf("shard %s chain len = %d, want %d", agentID, chainLen, eventsPerAgent)
		}
	}
	if observedPeerTips == 0 {
		t.Errorf("expected vector clock ObservedTips to record peer tips across concurrent agents")
	}

	// WalkFeed must merge all 80 events deterministically in reverse-chronological order.
	walk1, err := c.WalkFeed("", 200)
	if err != nil {
		t.Fatalf("WalkFeed 1: %v", err)
	}
	walk2, err := c.WalkFeed("", 200)
	if err != nil {
		t.Fatalf("WalkFeed 2: %v", err)
	}
	if len(walk1) != totalEvents {
		t.Fatalf("WalkFeed returned %d events, want %d", len(walk1), totalEvents)
	}
	if len(walk2) != totalEvents {
		t.Fatalf("WalkFeed 2 returned %d events, want %d", len(walk2), totalEvents)
	}
	seenHashes := make(map[string]bool, totalEvents)
	var prevEntry FeedEntry
	var prevHash string
	for i := range walk1 {
		if walk1[i].FeedHash != walk2[i].FeedHash {
			t.Fatalf("non-deterministic WalkFeed order at index %d: %s vs %s", i, walk1[i].FeedHash, walk2[i].FeedHash)
		}
		if seenHashes[walk1[i].FeedHash] {
			t.Fatalf("duplicate event hash %s in WalkFeed", walk1[i].FeedHash)
		}
		seenHashes[walk1[i].FeedHash] = true

		curEntry, ok := c.readFeedEntry(object.Hash(walk1[i].FeedHash))
		if !ok {
			t.Fatalf("failed to read entry %s", walk1[i].FeedHash)
		}
		if i > 0 {
			// Verify ordering: Timestamp desc, then hash desc.
			if curEntry.Timestamp.After(prevEntry.Timestamp) {
				t.Fatalf("out-of-order timestamps at %d: %v > %v", i, curEntry.Timestamp, prevEntry.Timestamp)
			}
			if curEntry.Timestamp.Equal(prevEntry.Timestamp) && walk1[i].FeedHash > prevHash {
				t.Fatalf("tie-break violated at %d: %s > %s", i, walk1[i].FeedHash, prevHash)
			}
		}
		prevEntry = curEntry
		prevHash = walk1[i].FeedHash
	}

	// WalkFeed with sinceHash at index 25 must exclude walk1[sinceIdx] and its
	// ancestors on that shard, include all newer events (walk1[:sinceIdx]), and
	// preserve any concurrent unobserved peer events rather than breaking the heap.
	sinceIdx := 25
	sinceHash := walk1[sinceIdx].FeedHash
	sinceEvents, err := c.WalkFeed(sinceHash, 200)
	if err != nil {
		t.Fatalf("WalkFeed since: %v", err)
	}
	sinceSet := make(map[string]bool, len(sinceEvents))
	for _, ev := range sinceEvents {
		sinceSet[ev.FeedHash] = true
	}
	if sinceSet[sinceHash] {
		t.Fatalf("WalkFeed(since=%s) must not include sinceHash itself", sinceHash)
	}
	// Every event strictly newer than sinceIdx in the merged stream must be returned.
	for i := 0; i < sinceIdx; i++ {
		if !sinceSet[walk1[i].FeedHash] {
			t.Fatalf("WalkFeed(since) missing newer event at index %d (%s)", i, walk1[i].FeedHash)
		}
	}
	// No ancestor of sinceHash on its own shard may be returned.
	cur := object.Hash(sinceHash)
	for cur != "" {
		if sinceSet[string(cur)] {
			t.Fatalf("WalkFeed(since) returned ancestor %s on matched shard", cur)
		}
		entry, ok := c.readFeedEntry(cur)
		if !ok {
			break
		}
		cur = object.Hash(entry.Parent)
	}
}

func TestShardedFeed_BackwardCompatLegacyAndShardedMixed(t *testing.T) {
	c := newTestCoordinator(t)

	// 1. Legacy appends (no event.AgentID and no c.AgentID) fall back to refs/coord/feed/head.
	if err := c.AppendFeed(FeedEvent{Event: "legacy_1", Source: "legacy"}); err != nil {
		t.Fatalf("AppendFeed legacy_1: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	// 2. Sharded appends for two distinct agents.
	if err := c.AppendFeed(FeedEvent{Event: "shard_a_1", AgentID: "alpha", AgentName: "alpha"}); err != nil {
		t.Fatalf("AppendFeed shard_a_1: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	if err := c.AppendFeed(FeedEvent{Event: "legacy_2", Source: "legacy"}); err != nil {
		t.Fatalf("AppendFeed legacy_2: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	if err := c.AppendFeed(FeedEvent{Event: "shard_b_1", AgentID: "beta", AgentName: "beta"}); err != nil {
		t.Fatalf("AppendFeed shard_b_1: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	// 3. Coordinator.AgentID fallback routes to sharded feed even when event.AgentID is empty.
	c.AgentID = "gamma"
	if err := c.AppendFeed(FeedEvent{Event: "shard_g_1"}); err != nil {
		t.Fatalf("AppendFeed shard_g_1: %v", err)
	}

	// Verify expected refs exist.
	if _, err := c.Repo.ResolveRef(feedHeadRef); err != nil {
		t.Fatalf("expected legacy %s to exist: %v", feedHeadRef, err)
	}
	for _, id := range []string{"alpha", "beta", "gamma"} {
		if _, err := c.Repo.ResolveRef(feedShardRef(id)); err != nil {
			t.Fatalf("expected shard ref for %s to exist: %v", id, err)
		}
	}

	// WalkFeed must return all 5 mixed events in reverse-chronological order.
	events, err := c.WalkFeed("", 20)
	if err != nil {
		t.Fatalf("WalkFeed mixed: %v", err)
	}
	wantOrder := []string{"shard_g_1", "shard_b_1", "legacy_2", "shard_a_1", "legacy_1"}
	if len(events) != len(wantOrder) {
		t.Fatalf("WalkFeed returned %d events, want %d", len(events), len(wantOrder))
	}
	for i, want := range wantOrder {
		if events[i].Event != want {
			t.Errorf("events[%d].Event = %q, want %q", i, events[i].Event, want)
		}
	}

	// 4. Verify deduplication when legacy feed/head shares a blob hash with a shard
	//    and deterministic tie-breaking on identical timestamps (hash desc).
	c2 := newTestCoordinator(t)
	ts := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	writeRaw := func(ref string, entry FeedEntry) object.Hash {
		data, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		h, err := c2.Repo.Store.WriteBlob(&object.Blob{Data: data})
		if err != nil {
			t.Fatal(err)
		}
		if err := c2.Repo.UpdateRef(ref, h); err != nil {
			t.Fatal(err)
		}
		return h
	}

	h1 := writeRaw(feedShardRef("tie-a"), FeedEntry{
		Event:     FeedEvent{Event: "tie_a", AgentID: "tie-a"},
		Timestamp: ts,
	})
	h2 := writeRaw(feedShardRef("tie-b"), FeedEntry{
		Event:     FeedEvent{Event: "tie_b", AgentID: "tie-b"},
		Timestamp: ts,
	})
	// Point legacy head to the exact same blob hash h1 to test hash deduplication.
	if err := c2.Repo.UpdateRef(feedHeadRef, h1); err != nil {
		t.Fatal(err)
	}

	merged, err := c2.WalkFeed("", 10)
	if err != nil {
		t.Fatalf("WalkFeed tie/dedup: %v", err)
	}
	if len(merged) != 2 {
		t.Fatalf("expected 2 deduplicated events, got %d", len(merged))
	}
	wantFirst := h1
	wantSecond := h2
	if string(h2) > string(h1) {
		wantFirst, wantSecond = h2, h1
	}
	if merged[0].FeedHash != string(wantFirst) || merged[1].FeedHash != string(wantSecond) {
		t.Fatalf("tie-break order = [%s, %s], want [%s, %s]", merged[0].FeedHash, merged[1].FeedHash, wantFirst, wantSecond)
	}

	// 5. Verify event_id deduplication across legacy and sharded chains does not truncate parent chain.
	c3 := newTestCoordinator(t)
	if err := c3.AppendFeed(FeedEvent{Event: "older_legacy", Detail: map[string]any{"event_id": "ev-0"}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	if err := c3.AppendFeed(FeedEvent{Event: "dup_event", Detail: map[string]any{"event_id": "ev-dup"}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	if err := c3.AppendFeed(FeedEvent{Event: "dup_event", AgentID: "alpha", Detail: map[string]any{"event_id": "ev-dup"}}); err != nil {
		t.Fatal(err)
	}
	deduped, err := c3.WalkFeed("", 10)
	if err != nil {
		t.Fatalf("WalkFeed event_id dedup: %v", err)
	}
	if len(deduped) != 2 {
		t.Fatalf("expected 2 deduplicated events (dup_event + older_legacy), got %d", len(deduped))
	}
	if deduped[0].Event != "dup_event" || deduped[1].Event != "older_legacy" {
		t.Fatalf("unexpected deduped events: %+v", deduped)
	}
}

func TestFeedEpochCheckpointAndIncrementalPushBatchCAS(t *testing.T) {
	c := newTestCoordinator(t)
	spy, ts := newOrchardSpy(t)
	defer ts.Close()

	if err := c.Repo.SetRemote("origin", spy.baseURL(ts)); err != nil {
		t.Fatalf("SetRemote: %v", err)
	}

	// Create 10 sharded agents, each appending 3 events (30 feed blobs across 10 shard refs).
	const numAgents = 10
	const initialEventsPerAgent = 3
	for a := 0; a < numAgents; a++ {
		agentID := fmt.Sprintf("agent-%02d", a)
		for seq := 0; seq < initialEventsPerAgent; seq++ {
			if err := c.AppendFeed(FeedEvent{
				Event:     fmt.Sprintf("ev-%d", seq),
				AgentID:   agentID,
				AgentName: agentID,
			}); err != nil {
				t.Fatalf("AppendFeed %s/%d: %v", agentID, seq, err)
			}
		}
	}

	// Write epoch checkpoint #1 capturing all 10 agent tips.
	cp1, err := c.WriteFeedEpochCheckpoint()
	if err != nil {
		t.Fatalf("WriteFeedEpochCheckpoint 1: %v", err)
	}
	if cp1.Epoch != 1 {
		t.Fatalf("cp1.Epoch = %d, want 1", cp1.Epoch)
	}
	if len(cp1.Tips) != numAgents {
		t.Fatalf("cp1.Tips len = %d, want %d", len(cp1.Tips), numAgents)
	}
	if _, err := c.Repo.ResolveRef(fmt.Sprintf("%s1", feedEpochPrefix)); err != nil {
		t.Fatalf("expected %s1 ref to exist: %v", feedEpochPrefix, err)
	}
	latestCP, err := c.LatestFeedEpochCheckpoint()
	if err != nil || latestCP == nil || latestCP.Epoch != 1 || latestCP.Hash != cp1.Hash {
		t.Fatalf("LatestFeedEpochCheckpoint = %+v, err=%v; want epoch 1 hash %s", latestCP, err, cp1.Hash)
	}

	// WalkFeed must NOT emit epoch checkpoint blobs as events.
	walked, err := c.WalkFeed("", 100)
	if err != nil {
		t.Fatalf("WalkFeed: %v", err)
	}
	if len(walked) != numAgents*initialEventsPerAgent {
		t.Fatalf("WalkFeed count = %d, want %d", len(walked), numAgents*initialEventsPerAgent)
	}

	// --- Push #1: initial push of 10 sharded feeds + 1 epoch checkpoint ---
	// Must issue 1 ListRefs + 1 PushObjects + 1 single-RPC batch UpdateRefs!
	if err := c.PushCoordRefs(); err != nil {
		t.Fatalf("PushCoordRefs #1: %v", err)
	}
	if spy.listRefsCalls != 1 {
		t.Errorf("Push #1 ListRefs calls = %d, want 1", spy.listRefsCalls)
	}
	if spy.updateRefsCalls != 1 {
		t.Errorf("Push #1 UpdateRefs calls = %d, want 1 (single batch RPC)", spy.updateRefsCalls)
	}
	if spy.pushObjectsCalls != 1 {
		t.Errorf("Push #1 PushObjects calls = %d, want 1", spy.pushObjectsCalls)
	}
	// 30 feed blobs + 1 epoch checkpoint blob = 31 objects.
	wantInitialObjects := numAgents*initialEventsPerAgent + 1
	if len(spy.pushedObjects) != wantInitialObjects {
		t.Errorf("Push #1 pushed %d objects, want %d", len(spy.pushedObjects), wantInitialObjects)
	}
	// Verify all 10 shard refs, epoch 1 ref, and compat feed/head landed on remote.
	for a := 0; a < numAgents; a++ {
		refName := fmt.Sprintf("coord/feeds/agent-%02d", a)
		if spy.fake.refHash(refName) == "" {
			t.Errorf("remote missing ref %s", refName)
		}
	}
	if spy.fake.refHash("coord/feeds/_epoch/1") != cp1.Hash {
		t.Errorf("remote coord/feeds/_epoch/1 = %s, want %s", spy.fake.refHash("coord/feeds/_epoch/1"), cp1.Hash)
	}
	if spy.fake.refHash("coord/feed/head") == "" {
		t.Errorf("remote missing compat coord/feed/head")
	}

	// --- Push #2: idempotent no-op push when nothing changed ---
	spy.resetCounts()
	if err := c.PushCoordRefs(); err != nil {
		t.Fatalf("PushCoordRefs #2: %v", err)
	}
	if spy.listRefsCalls != 1 {
		t.Errorf("Push #2 ListRefs calls = %d, want 1", spy.listRefsCalls)
	}
	if spy.pushObjectsCalls != 0 {
		t.Errorf("Push #2 PushObjects calls = %d, want 0 (nothing changed)", spy.pushObjectsCalls)
	}
	if spy.updateRefsCalls != 0 {
		t.Errorf("Push #2 UpdateRefs calls = %d, want 0 (nothing changed)", spy.updateRefsCalls)
	}

	// --- Append 3 new post-epoch events (2 on agent-00, 1 on agent-01) ---
	for _, ev := range []FeedEvent{
		{Event: "post_epoch_a0_1", AgentID: "agent-00", AgentName: "agent-00"},
		{Event: "post_epoch_a0_2", AgentID: "agent-00", AgentName: "agent-00"},
		{Event: "post_epoch_a1_1", AgentID: "agent-01", AgentName: "agent-01"},
	} {
		if err := c.AppendFeed(ev); err != nil {
			t.Fatalf("AppendFeed post-epoch %s: %v", ev.Event, err)
		}
	}

	// Verify WalkFeedSinceEpoch(1) returns ONLY the 3 post-epoch events and
	// that their persisted entries carry Epoch == 1.
	sinceEpoch, err := c.WalkFeedSinceEpoch(1, 50)
	if err != nil {
		t.Fatalf("WalkFeedSinceEpoch(1): %v", err)
	}
	if len(sinceEpoch) != 3 {
		t.Fatalf("WalkFeedSinceEpoch(1) returned %d events, want 3", len(sinceEpoch))
	}
	for _, ev := range sinceEpoch {
		entry, ok := c.readFeedEntry(object.Hash(ev.FeedHash))
		if !ok {
			t.Fatalf("failed to read post-epoch entry %s", ev.FeedHash)
		}
		if entry.Epoch != 1 {
			t.Errorf("post-epoch entry %s Epoch = %d, want 1", ev.Event, entry.Epoch)
		}
	}

	// --- Push #3: incremental delta push MUST stop at remote have tips ---
	// Only the 3 newly appended blobs should be uploaded (NOT the 31 already on remote)!
	spy.resetCounts()
	if err := c.PushCoordRefs(); err != nil {
		t.Fatalf("PushCoordRefs #3: %v", err)
	}
	if spy.listRefsCalls != 1 {
		t.Errorf("Push #3 ListRefs calls = %d, want 1", spy.listRefsCalls)
	}
	if spy.updateRefsCalls != 1 {
		t.Errorf("Push #3 UpdateRefs calls = %d, want 1", spy.updateRefsCalls)
	}
	if spy.pushObjectsCalls != 1 {
		t.Errorf("Push #3 PushObjects calls = %d, want 1", spy.pushObjectsCalls)
	}
	if len(spy.pushedObjects) != 3 {
		t.Fatalf("Push #3 pushed %d objects, want exactly 3 delta objects (incremental stop at remote have)", len(spy.pushedObjects))
	}
	for _, ev := range sinceEpoch {
		if !spy.fake.hasObject(object.Hash(ev.FeedHash)) {
			t.Errorf("remote missing incremental feed blob %s", ev.FeedHash)
		}
	}

	// Verify checkpoint #2 links PrevEpoch to cp1.Hash.
	cp2, err := c.WriteFeedEpochCheckpoint()
	if err != nil {
		t.Fatalf("WriteFeedEpochCheckpoint 2: %v", err)
	}
	if cp2.Epoch != 2 || cp2.PrevEpoch != string(cp1.Hash) {
		t.Fatalf("cp2 = {Epoch:%d PrevEpoch:%s}, want {Epoch:2 PrevEpoch:%s}", cp2.Epoch, cp2.PrevEpoch, cp1.Hash)
	}
}

func TestCollectCoordPushRoots_StopsAtRemoteHave(t *testing.T) {
	c := newTestCoordinator(t)
	for i := 0; i < 5; i++ {
		if err := c.AppendFeed(FeedEvent{Event: fmt.Sprintf("a-%d", i), AgentID: "agent-a"}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		if err := c.AppendFeed(FeedEvent{Event: fmt.Sprintf("b-%d", i), AgentID: "agent-b"}); err != nil {
			t.Fatal(err)
		}
	}

	// Walk full feed to find hashes.
	all, err := c.WalkFeed("", 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 8 {
		t.Fatalf("expected 8 total events, got %d", len(all))
	}

	// Locate the 3rd newest event on agent-a (index 2 in agent-a's chain) and tip of agent-b.
	tipA, _ := c.Repo.ResolveRef(feedShardRef("agent-a"))
	tipB, _ := c.Repo.ResolveRef(feedShardRef("agent-b"))
	eA4, _ := c.readFeedEntry(tipA) // newest (a-4)
	eA3, _ := c.readFeedEntry(object.Hash(eA4.Parent))
	remoteHaveA := object.Hash(eA3.Parent) // a-2 already on remote

	coordRefs := c.listCoordRefsSafe()
	remoteHave := map[object.Hash]struct{}{
		remoteHaveA: {},
		tipB:        {},
	}

	roots := c.collectCoordPushRoots(coordRefs, remoteHave)
	// Only a-4 (tipA) and a-3 (eA4.Parent) should be collected; a-2..a-0 and all of agent-b skipped!
	if len(roots) != 2 {
		t.Fatalf("collectCoordPushRoots returned %d roots (%v), want 2", len(roots), roots)
	}
	rootSet := map[object.Hash]bool{}
	for _, h := range roots {
		rootSet[h] = true
	}
	if !rootSet[tipA] || !rootSet[object.Hash(eA4.Parent)] {
		t.Fatalf("expected roots {%s, %s}, got %v", tipA, eA4.Parent, roots)
	}
}

func TestBatchCASUpdateRemoteRefs_PartialConflictRetriesOnlyConflicted(t *testing.T) {
	c := newTestCoordinator(t)
	spy, ts := newOrchardSpy(t)
	defer ts.Close()

	if err := c.Repo.SetRemote("origin", spy.baseURL(ts)); err != nil {
		t.Fatalf("SetRemote: %v", err)
	}

	// Create 10 sharded feeds.
	const numAgents = 10
	for a := 0; a < numAgents; a++ {
		agentID := fmt.Sprintf("agent-%02d", a)
		if err := c.AppendFeed(FeedEvent{Event: "init", AgentID: agentID, AgentName: agentID}); err != nil {
			t.Fatal(err)
		}
	}

	// Inject a single transient ref_conflict on coord/feeds/agent-05.
	var conflictedOnce atomic.Bool
	spy.fake.casFail = func(name string) bool {
		if name == "coord/feeds/agent-05" && !conflictedOnce.Swap(true) {
			return true
		}
		return false
	}

	if err := c.PushCoordRefs(); err != nil {
		t.Fatalf("PushCoordRefs with transient partial conflict failed: %v", err)
	}

	// Expect exactly 2 ListRefs and 2 UpdateRefs calls.
	if spy.listRefsCalls != 2 {
		t.Errorf("ListRefs calls = %d, want 2", spy.listRefsCalls)
	}
	if spy.updateRefsCalls != 2 {
		t.Errorf("UpdateRefs calls = %d, want 2", spy.updateRefsCalls)
	}
	if len(spy.updateBatches) != 2 {
		t.Fatalf("expected 2 update batches, got %d", len(spy.updateBatches))
	}
	// First batch includes all 11 refs (coord/feed/head + 10 agent shards).
	// On fakeOrchard, coord/feed/head and agent-00..04 succeed before agent-05 conflicts,
	// so retry batch must NOT re-send those already-landed refs!
	if len(spy.updateBatches[1]) >= len(spy.updateBatches[0]) {
		t.Fatalf("expected retry batch (%d refs) to be strictly smaller than initial batch (%d refs)",
			len(spy.updateBatches[1]), len(spy.updateBatches[0]))
	}
	for _, retriedName := range spy.updateBatches[1] {
		if retriedName == "coord/feeds/agent-00" || retriedName == "coord/feeds/agent-04" {
			t.Errorf("already-landed ref %q should not have been retried", retriedName)
		}
	}
	// Verify every shard ref landed on remote.
	for a := 0; a < numAgents; a++ {
		refName := fmt.Sprintf("coord/feeds/agent-%02d", a)
		if spy.fake.refHash(refName) == "" {
			t.Errorf("remote missing ref %s after partial-conflict retry", refName)
		}
	}

	// Persistent conflict on a single ref must still allow remaining healthy refs
	// after it in sorted order to land, and return a retry-exhausted error.
	c2 := newTestCoordinator(t)
	spy2, ts2 := newOrchardSpy(t)
	defer ts2.Close()
	if err := c2.Repo.SetRemote("origin", spy2.baseURL(ts2)); err != nil {
		t.Fatal(err)
	}
	for a := 0; a < 6; a++ {
		agentID := fmt.Sprintf("agent-%02d", a)
		if err := c2.AppendFeed(FeedEvent{Event: "init", AgentID: agentID}); err != nil {
			t.Fatal(err)
		}
	}
	spy2.fake.casFail = func(name string) bool {
		return name == "coord/feeds/agent-02"
	}
	err := c2.PushCoordRefs()
	if err == nil {
		t.Fatal("expected error when coord/feeds/agent-02 persistently conflicts")
	}
	for a := 0; a < 6; a++ {
		if a == 2 {
			continue
		}
		refName := fmt.Sprintf("coord/feeds/agent-%02d", a)
		if spy2.fake.refHash(refName) == "" {
			t.Errorf("healthy ref %s failed to land despite persistent conflict on agent-02", refName)
		}
	}
}

func TestPushCoordRefs_NeverRewindsNewerRemotePeerShard(t *testing.T) {
	spy, ts := newOrchardSpy(t)
	defer ts.Close()

	// Peer B pushes b1 -> b2 -> b3 to remote.
	peerB := newTestCoordinator(t)
	if err := peerB.Repo.SetRemote("origin", spy.baseURL(ts)); err != nil {
		t.Fatal(err)
	}
	if err := peerB.AppendFeed(FeedEvent{Event: "b1", AgentID: "peer-b"}); err != nil {
		t.Fatal(err)
	}
	b1Hash, err := peerB.Repo.ResolveRef(feedShardRef("peer-b"))
	if err != nil {
		t.Fatal(err)
	}
	b1Blob, err := peerB.Repo.Store.ReadBlob(b1Hash)
	if err != nil {
		t.Fatal(err)
	}
	if err := peerB.AppendFeed(FeedEvent{Event: "b2", AgentID: "peer-b"}); err != nil {
		t.Fatal(err)
	}
	if err := peerB.AppendFeed(FeedEvent{Event: "b3", AgentID: "peer-b"}); err != nil {
		t.Fatal(err)
	}
	b3Hash, err := peerB.Repo.ResolveRef(feedShardRef("peer-b"))
	if err != nil {
		t.Fatal(err)
	}
	if err := peerB.PushCoordRefs(); err != nil {
		t.Fatalf("peerB PushCoordRefs: %v", err)
	}
	if spy.fake.refHash("coord/feeds/peer-b") != b3Hash {
		t.Fatalf("remote peer-b = %s, want %s", spy.fake.refHash("coord/feeds/peer-b"), b3Hash)
	}

	// Peer A has a stale local copy of peer-b at b1 (without b2/b3 in its store)
	// plus its own new event a1 on peer-a.
	peerA := newTestCoordinator(t)
	if err := peerA.Repo.SetRemote("origin", spy.baseURL(ts)); err != nil {
		t.Fatal(err)
	}
	if _, err := peerA.Repo.Store.WriteBlob(&object.Blob{Data: b1Blob.Data}); err != nil {
		t.Fatal(err)
	}
	if err := peerA.Repo.UpdateRef(feedShardRef("peer-b"), b1Hash); err != nil {
		t.Fatal(err)
	}
	if err := peerA.AppendFeed(FeedEvent{Event: "a1", AgentID: "peer-a"}); err != nil {
		t.Fatal(err)
	}
	a1Hash, _ := peerA.Repo.ResolveRef(feedShardRef("peer-a"))

	// Even with c.AgentID == "" (unscoped push), fast-forward ancestry check
	// must refuse to rewind coord/feeds/peer-b from b3 back to b1!
	spy.resetCounts()
	if err := peerA.PushCoordRefs(); err != nil {
		t.Fatalf("peerA PushCoordRefs: %v", err)
	}
	if got := spy.fake.refHash("coord/feeds/peer-b"); got != b3Hash {
		t.Fatalf("peer-b was rewound on remote! got %s, want %s", got, b3Hash)
	}
	if got := spy.fake.refHash("coord/feeds/peer-a"); got != a1Hash {
		t.Fatalf("remote peer-a = %s, want %s", got, a1Hash)
	}
	// Only a1 should have been pushed (not stale b1), and coord/feed/head was
	// already set on remote so it must not be touched again.
	if len(spy.pushedObjects) != 1 || spy.pushedObjects[0] != a1Hash {
		t.Fatalf("expected only a1 (%s) pushed, got %v", a1Hash, spy.pushedObjects)
	}
	if spy.updateRefsCalls != 1 || len(spy.updateBatches[0]) != 1 || spy.updateBatches[0][0] != "coord/feeds/peer-a" {
		t.Fatalf("expected single update for coord/feeds/peer-a only, got batches=%v", spy.updateBatches)
	}

	// Also verify registered agent (c.AgentID == "peer-a") never pushes peer-c's shard
	// even if peer-c does not exist on the remote.
	peerA.AgentID = "peer-a"
	if err := peerA.AppendFeed(FeedEvent{Event: "c1", AgentID: "peer-c"}); err != nil {
		t.Fatal(err)
	}
	if err := peerA.AppendFeed(FeedEvent{Event: "a2", AgentID: "peer-a"}); err != nil {
		t.Fatal(err)
	}
	a2Hash, _ := peerA.Repo.ResolveRef(feedShardRef("peer-a"))
	if err := peerA.PushCoordRefs(); err != nil {
		t.Fatalf("peerA self-owned PushCoordRefs: %v", err)
	}
	if got := spy.fake.refHash("coord/feeds/peer-a"); got != a2Hash {
		t.Fatalf("remote peer-a = %s, want %s", got, a2Hash)
	}
	if got := spy.fake.refHash("coord/feeds/peer-c"); got != "" {
		t.Fatalf("registered peer-a should not push peer-c shard, got %s", got)
	}
}

func TestPushCoordRefs_16ConcurrentAgentsNoFeedHeadContention(t *testing.T) {
	spy, ts := newOrchardSpy(t)
	defer ts.Close()

	// Seed the remote once so coord/feed/head is already populated.
	seed := newTestCoordinator(t)
	if err := seed.Repo.SetRemote("origin", spy.baseURL(ts)); err != nil {
		t.Fatal(err)
	}
	if err := seed.AppendFeed(FeedEvent{Event: "seed", AgentID: "seeder"}); err != nil {
		t.Fatal(err)
	}
	if err := seed.PushCoordRefs(); err != nil {
		t.Fatalf("seed PushCoordRefs: %v", err)
	}
	seedHead := spy.fake.refHash("coord/feed/head")
	if seedHead == "" {
		t.Fatal("expected initial compat coord/feed/head seed")
	}

	const numAgents = 16
	agents := make([]*Coordinator, numAgents)
	for i := 0; i < numAgents; i++ {
		c := newTestCoordinator(t)
		if err := c.Repo.SetRemote("origin", spy.baseURL(ts)); err != nil {
			t.Fatal(err)
		}
		agentID := fmt.Sprintf("worker-%02d", i)
		c.AgentID = agentID
		if err := c.AppendFeed(FeedEvent{Event: "work", AgentID: agentID}); err != nil {
			t.Fatal(err)
		}
		agents[i] = c
	}

	spy.resetCounts()
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, numAgents)
	for i := 0; i < numAgents; i++ {
		wg.Add(1)
		go func(c *Coordinator) {
			defer wg.Done()
			<-start
			if err := c.PushCoordRefs(); err != nil {
				errCh <- err
			}
		}(agents[i])
	}
	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Errorf("concurrent PushCoordRefs error: %v", err)
	}
	// Each of the 16 agents must issue exactly 1 UpdateRefs with ZERO contention on coord/feed/head.
	if spy.updateRefsCalls != numAgents {
		t.Fatalf("UpdateRefs calls = %d, want %d (zero retries across 16 concurrent agents)", spy.updateRefsCalls, numAgents)
	}
	for _, batch := range spy.updateBatches {
		for _, refName := range batch {
			if refName == feedHeadRelRef {
				t.Fatalf("concurrent sharded push must not contend on %s (batch=%v)", feedHeadRelRef, batch)
			}
		}
	}
	if spy.fake.refHash("coord/feed/head") != seedHead {
		t.Fatalf("coord/feed/head changed unexpectedly from %s to %s", seedHead, spy.fake.refHash("coord/feed/head"))
	}
	for i := 0; i < numAgents; i++ {
		refName := fmt.Sprintf("coord/feeds/worker-%02d", i)
		if spy.fake.refHash(refName) == "" {
			t.Errorf("remote missing %s", refName)
		}
	}
}

func TestSanitizeFeedAgentID_AndCursorOverflowSafety(t *testing.T) {
	cases := []string{".", "..", "../etc/passwd", "agent.lock", "a/b\\c", "_epoch", "bad name!"}
	for _, raw := range cases {
		sanitized := sanitizeFeedAgentID(raw)
		if sanitized == "" || sanitized == "." || sanitized == ".." || sanitized == "_epoch" {
			t.Fatalf("sanitizeFeedAgentID(%q) = %q (unsafe)", raw, sanitized)
		}
		if strings.HasSuffix(sanitized, ".lock") || strings.ContainsAny(sanitized, "./\\ ") {
			t.Fatalf("sanitizeFeedAgentID(%q) = %q contains unsafe characters", raw, sanitized)
		}
		for i := 0; i < len(sanitized); i++ {
			ch := sanitized[i]
			valid := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_'
			if !valid {
				t.Fatalf("sanitizeFeedAgentID(%q) = %q contains non-[A-Za-z0-9_-] byte %q", raw, sanitized, ch)
			}
		}
	}
	if sanitizeFeedAgentID("agent.lock") == sanitizeFeedAgentID("agent_lock") {
		t.Fatal("agent.lock should not collide with agent_lock")
	}

	// End-to-end AppendFeed + WalkFeed + SaveCursor + writeOverflow with "." and "evil.lock" and traversal IDs.
	c := newTestCoordinator(t)
	for _, id := range []string{".", "evil.lock", "../../escape.lock"} {
		if err := c.AppendFeed(FeedEvent{Event: "safe_event", AgentID: id}); err != nil {
			t.Fatalf("AppendFeed(%q): %v", id, err)
		}
		if err := c.SaveCursor(id, "deadbeef"); err != nil {
			t.Fatalf("SaveCursor(%q): %v", id, err)
		}
		got, err := c.LoadCursor(id)
		if err != nil || got != "deadbeef" {
			t.Fatalf("LoadCursor(%q) = (%q, %v), want (deadbeef, nil)", id, got, err)
		}
		if err := c.writeOverflow(FeedEvent{Event: "ov", AgentID: id}); err != nil {
			t.Fatalf("writeOverflow(%q): %v", id, err)
		}
	}

	// All 3 events must be discoverable by WalkFeed (not silently skipped as .lock!).
	events, err := c.WalkFeed("", 20)
	if err != nil {
		t.Fatalf("WalkFeed: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("WalkFeed returned %d events for edge-case agent IDs, want 3", len(events))
	}
	// Cursor and overflow files must stay strictly inside their directories.
	cursorEntries, err := os.ReadDir(filepath.Join(c.Repo.GraftDir, "coord", "cursor"))
	if err != nil || len(cursorEntries) != 3 {
		t.Fatalf("expected 3 sanitized cursor files, got %d (err=%v)", len(cursorEntries), err)
	}
	overflowEntries, err := os.ReadDir(filepath.Join(c.Repo.GraftDir, "coord", "feed-overflow"))
	if err != nil || len(overflowEntries) != 3 {
		t.Fatalf("expected 3 sanitized overflow files, got %d (err=%v)", len(overflowEntries), err)
	}
}

func TestWalkFeedSinceHash_PreservesUnobservedOlderPeerEvent(t *testing.T) {
	c := newTestCoordinator(t)

	writeRaw := func(ref string, entry FeedEntry) object.Hash {
		data, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		h, err := c.Repo.Store.WriteBlob(&object.Blob{Data: data})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Repo.UpdateRef(ref, h); err != nil {
			t.Fatal(err)
		}
		return h
	}

	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	// Shard B: B0 (t=10s) -> B1 (t=15s, stamped before A1 but NOT observed by A1).
	b0 := writeRaw(feedShardRef("peer-b"), FeedEntry{
		Event:     FeedEvent{Event: "b0", AgentID: "peer-b"},
		Timestamp: t0.Add(10 * time.Second),
	})
	b1 := writeRaw(feedShardRef("peer-b"), FeedEntry{
		Parent:    string(b0),
		Event:     FeedEvent{Event: "b1_late", AgentID: "peer-b"},
		Timestamp: t0.Add(15 * time.Second),
	})

	// Shard A: A1 (t=20s, causally observed B0 only, NOT B1) -> A2 (t=30s).
	a1 := writeRaw(feedShardRef("peer-a"), FeedEntry{
		Event:        FeedEvent{Event: "a1", AgentID: "peer-a"},
		Timestamp:    t0.Add(20 * time.Second),
		ObservedTips: map[string]string{"peer-b": string(b0)},
	})
	a2 := writeRaw(feedShardRef("peer-a"), FeedEntry{
		Parent:    string(a1),
		Event:     FeedEvent{Event: "a2", AgentID: "peer-a"},
		Timestamp: t0.Add(30 * time.Second),
	})

	// WalkFeed(since=a1) must return BOTH a2 AND unobserved b1_late (not drop b1_late!),
	// while stopping peer-a at a1 and stopping peer-b at causally-observed b0.
	got, err := c.WalkFeed(string(a1), 20)
	if err != nil {
		t.Fatalf("WalkFeed(a1): %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("WalkFeed(a1) returned %d events (%+v), want 2 [a2, b1_late]", len(got), got)
	}
	if got[0].FeedHash != string(a2) || got[1].FeedHash != string(b1) {
		t.Fatalf("WalkFeed(a1) = [%s, %s], want [%s, %s]", got[0].Event, got[1].Event, "a2", "b1_late")
	}
}

func TestPruneFeed_PreservesEpochCheckpointsAndLiveCursors(t *testing.T) {
	c := newTestCoordinator(t)

	for _, name := range []string{"e1", "e2", "e3"} {
		if err := c.AppendFeed(FeedEvent{Event: name, AgentID: "agent-p"}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	cp1, err := c.WriteFeedEpochCheckpoint()
	if err != nil {
		t.Fatalf("WriteFeedEpochCheckpoint: %v", err)
	}
	if err := c.AppendFeed(FeedEvent{Event: "e4_post", AgentID: "agent-p"}); err != nil {
		t.Fatal(err)
	}

	allBefore, err := c.WalkFeed("", 10)
	if err != nil || len(allBefore) != 4 {
		t.Fatalf("expected 4 events before prune, got %d (err=%v)", len(allBefore), err)
	}
	// Save a live cursor at e3 (index 1, will be kept) and a stale cursor at e1 (index 3, will be pruned).
	if err := c.SaveCursor("live-reader", allBefore[1].FeedHash); err != nil {
		t.Fatal(err)
	}
	if err := c.SaveCursor("stale-reader", allBefore[3].FeedHash); err != nil {
		t.Fatal(err)
	}

	// Prune to keep 2 newest (e4_post, e3), pruning e2 and e1.
	pruned, err := c.PruneFeed(2)
	if err != nil {
		t.Fatalf("PruneFeed(2): %v", err)
	}
	if pruned != 2 {
		t.Fatalf("pruned = %d, want 2", pruned)
	}

	// Epoch checkpoint #1 must be refreshed so WalkFeedSinceEpoch(1) still returns ONLY e4_post!
	postEpoch, err := c.WalkFeedSinceEpoch(cp1.Epoch, 10)
	if err != nil {
		t.Fatalf("WalkFeedSinceEpoch after prune: %v", err)
	}
	if len(postEpoch) != 1 || postEpoch[0].Event != "e4_post" {
		t.Fatalf("WalkFeedSinceEpoch(1) after prune = %+v, want [e4_post]", postEpoch)
	}

	// Live cursor at kept e3 must still return ONLY e4_post!
	liveEvents, err := c.WalkFeedSinceCursor("live-reader", 10)
	if err != nil {
		t.Fatalf("WalkFeedSinceCursor(live-reader): %v", err)
	}
	if len(liveEvents) != 1 || liveEvents[0].Event != "e4_post" {
		t.Fatalf("WalkFeedSinceCursor(live-reader) = %+v, want [e4_post]", liveEvents)
	}

	// Stale cursor at pruned e1 must gracefully reset and return both kept events.
	staleEvents, err := c.WalkFeedSinceCursor("stale-reader", 10)
	if err != nil {
		t.Fatalf("WalkFeedSinceCursor(stale-reader): %v", err)
	}
	if len(staleEvents) != 2 {
		t.Fatalf("WalkFeedSinceCursor(stale-reader) returned %d events, want 2", len(staleEvents))
	}
}
