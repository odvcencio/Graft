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

	// WalkFeed with sinceHash at index 25 must return exactly the 25 newer events.
	sinceIdx := 25
	sinceEvents, err := c.WalkFeed(walk1[sinceIdx].FeedHash, 200)
	if err != nil {
		t.Fatalf("WalkFeed since: %v", err)
	}
	if len(sinceEvents) != sinceIdx {
		t.Fatalf("WalkFeed(since=%s) returned %d events, want %d", walk1[sinceIdx].FeedHash, len(sinceEvents), sinceIdx)
	}
	for i := 0; i < sinceIdx; i++ {
		if sinceEvents[i].FeedHash != walk1[i].FeedHash {
			t.Fatalf("WalkFeed(since) mismatch at %d: got %s, want %s", i, sinceEvents[i].FeedHash, walk1[i].FeedHash)
		}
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
