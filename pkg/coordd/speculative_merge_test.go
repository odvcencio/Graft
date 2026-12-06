package coordd

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/odvcencio/graft/pkg/coord"
	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/repo"
)

// buildDraftTree writes a complete set of repo-relative files into the repo's
// object store as an isolated draft tree without mutating the working tree or
// creating commits.
func buildDraftTree(t *testing.T, r *repo.Repo, files map[string]string) object.Hash {
	t.Helper()

	type dirNode struct {
		files map[string]object.Hash
		dirs  map[string]*dirNode
	}
	root := &dirNode{
		files: make(map[string]object.Hash),
		dirs:  make(map[string]*dirNode),
	}

	for relPath, content := range files {
		blobHash, err := r.Store.WriteBlob(&object.Blob{Data: []byte(content)})
		if err != nil {
			t.Fatalf("WriteBlob(%s): %v", relPath, err)
		}
		parts := strings.Split(filepath.ToSlash(relPath), "/")
		cur := root
		for _, part := range parts[:len(parts)-1] {
			next, ok := cur.dirs[part]
			if !ok {
				next = &dirNode{
					files: make(map[string]object.Hash),
					dirs:  make(map[string]*dirNode),
				}
				cur.dirs[part] = next
			}
			cur = next
		}
		cur.files[parts[len(parts)-1]] = blobHash
	}

	var writeNode func(n *dirNode) object.Hash
	writeNode = func(n *dirNode) object.Hash {
		var entries []object.TreeEntry
		for name, h := range n.files {
			entries = append(entries, object.TreeEntry{
				Name:     name,
				Mode:     object.TreeModeFile,
				BlobHash: h,
			})
		}
		for name, child := range n.dirs {
			subHash := writeNode(child)
			entries = append(entries, object.TreeEntry{
				Name:        name,
				IsDir:       true,
				Mode:        object.TreeModeDir,
				SubtreeHash: subHash,
			})
		}
		slices.SortFunc(entries, func(a, b object.TreeEntry) int {
			return strings.Compare(a.Name, b.Name)
		})
		treeHash, err := r.Store.WriteTree(&object.TreeObj{Entries: entries})
		if err != nil {
			t.Fatalf("WriteTree: %v", err)
		}
		return treeHash
	}

	return writeNode(root)
}

func TestSpeculativeMergeMatrix_ThreeConcurrentAgents(t *testing.T) {
	dir := t.TempDir()
	r, err := repo.Init(dir)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}

	baseServiceGo := `package svc

func Alpha(x int) int {
	return x + 1
}

func Beta(y int) int {
	return y * 2
}
`
	baseTree := buildDraftTree(t, r, map[string]string{
		"service.go": baseServiceGo,
	})

	// Agent A: edits Alpha in service.go.
	draftA := buildDraftTree(t, r, map[string]string{
		"service.go": `package svc

func Alpha(x int) int {
	return x + 100
}

func Beta(y int) int {
	return y * 2
}
`,
	})

	// Agent B: edits Beta in service.go (disjoint from A!) AND adds a retry helper in retry_b.go.
	draftB := buildDraftTree(t, r, map[string]string{
		"service.go": `package svc

func Alpha(x int) int {
	return x + 1
}

func Beta(y int) int {
	return y * 20
}
`,
		"retry_b.go": `package svc

func RetryWithBackoff(maxAttempts int, delayMs int, fn func() error) error {
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := fn(); err == nil {
			return nil
		} else {
			lastErr = err
		}
		sleepBackoff(delayMs, attempt)
	}
	return lastErr
}
`,
	})

	// Agent C: ALSO edits Alpha in service.go (conflicts with A!) AND adds a
	// near-identical retry helper in retry_c.go (semantic duplicate with B!).
	draftC := buildDraftTree(t, r, map[string]string{
		"service.go": `package svc

func Alpha(x int) int {
	return x - 999
}

func Beta(y int) int {
	return y * 2
}
`,
		"retry_c.go": `package svc

func ExecuteRetryBackoff(maxAttempts int, delayMs int, fn func() error) error {
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := fn(); err == nil {
			return nil
		} else {
			lastErr = err
		}
		sleepBackoff(delayMs, attempt)
	}
	return lastErr
}
`,
	})

	var (
		cbMu     sync.Mutex
		callback []SpeculativeCollision
	)
	var matrix *SpeculativeMergeMatrix
	matrix = NewSpeculativeMergeMatrix(r, func(c SpeculativeCollision) {
		// Verify callback is invoked outside the matrix lock (must not deadlock).
		_ = matrix.Snapshot()
		cbMu.Lock()
		callback = append(callback, c)
		cbMu.Unlock()
	})
	matrix.SetBaseTree(baseTree)

	// 1. Agent A reports draft alone -> no peers, no collisions.
	colsA, err := matrix.UpdateAgentDraft("agent-a", draftA)
	if err != nil {
		t.Fatalf("UpdateAgentDraft(agent-a): %v", err)
	}
	if len(colsA) != 0 {
		t.Fatalf("expected 0 collisions for single agent, got %+v", colsA)
	}

	// 2. Agent B reports draft -> pair (A, B) edits disjoint functions -> clean!
	colsB, err := matrix.UpdateAgentDraft("agent-b", draftB)
	if err != nil {
		t.Fatalf("UpdateAgentDraft(agent-b): %v", err)
	}
	if len(colsB) != 0 {
		t.Fatalf("expected clean merge between disjoint agents A and B, got %+v", colsB)
	}

	// 3. Agent C reports draft -> pair (A, C) conflicts on Alpha, pair (B, C) emits semantic duplicate!
	colsC, err := matrix.UpdateAgentDraft("agent-c", draftC)
	if err != nil {
		t.Fatalf("UpdateAgentDraft(agent-c): %v", err)
	}
	if len(colsC) < 2 {
		t.Fatalf("expected at least 2 collisions (conflict with A + semantic duplicate with B), got %+v", colsC)
	}

	snap := matrix.Snapshot()
	if snap.BaseTree != baseTree {
		t.Fatalf("snapshot BaseTree = %s, want %s", snap.BaseTree, baseTree)
	}
	if len(snap.Agents) != 3 {
		t.Fatalf("len(snap.Agents) = %d, want 3", len(snap.Agents))
	}
	if len(snap.Cells) != 3 {
		t.Fatalf("len(snap.Cells) = %d, want 3", len(snap.Cells))
	}

	// Check pair (A, B): clean.
	cellAB, ok := snap.Cell("agent-a", "agent-b")
	if !ok {
		t.Fatal("missing cell (agent-a, agent-b)")
	}
	if cellAB.Status != CellStatusClean {
		t.Fatalf("cell (A, B) status = %q, want %q (collisions=%+v)", cellAB.Status, CellStatusClean, cellAB.Collisions)
	}

	// Check pair (A, C): conflict on service.go / Alpha.
	cellAC, ok := snap.Cell("agent-c", "agent-a") // intentionally reversed order
	if !ok {
		t.Fatal("missing cell (agent-a, agent-c)")
	}
	if cellAC.Status != CellStatusConflict {
		t.Fatalf("cell (A, C) status = %q, want %q", cellAC.Status, CellStatusConflict)
	}
	var conflictCol *SpeculativeCollision
	for i := range cellAC.Collisions {
		if cellAC.Collisions[i].Kind == KindConflict {
			conflictCol = &cellAC.Collisions[i]
			break
		}
	}
	if conflictCol == nil {
		t.Fatalf("expected KindConflict in cell (A, C), got %+v", cellAC.Collisions)
	}
	if !slices.Contains(conflictCol.ConflictingPaths, "service.go") {
		t.Fatalf("expected service.go in ConflictingPaths, got %+v", conflictCol.ConflictingPaths)
	}
	if len(conflictCol.EntityConflicts) == 0 {
		t.Fatalf("expected entity conflict details for Alpha, got none")
	}
	foundAlpha := false
	for _, ec := range conflictCol.EntityConflicts {
		if ec.Path == "service.go" && strings.Contains(ec.Name, "Alpha") {
			foundAlpha = true
			break
		}
	}
	if !foundAlpha {
		t.Fatalf("expected Alpha entity conflict, got %+v", conflictCol.EntityConflicts)
	}

	// Check pair (B, C): advisory with semantic-duplicate-candidate.
	cellBC, ok := snap.Cell("agent-b", "agent-c")
	if !ok {
		t.Fatal("missing cell (agent-b, agent-c)")
	}
	if cellBC.Status != CellStatusAdvisory {
		t.Fatalf("cell (B, C) status = %q, want %q (collisions=%+v)", cellBC.Status, CellStatusAdvisory, cellBC.Collisions)
	}
	var dupCol *SpeculativeCollision
	for i := range cellBC.Collisions {
		if cellBC.Collisions[i].Kind == KindSemanticDuplicate {
			dupCol = &cellBC.Collisions[i]
			break
		}
	}
	if dupCol == nil || dupCol.SemanticDuplicate == nil {
		t.Fatalf("expected KindSemanticDuplicate in cell (B, C), got %+v", cellBC.Collisions)
	}
	if dupCol.SemanticDuplicate.Code != "semantic-duplicate-candidate" {
		t.Fatalf("semantic duplicate code = %q, want semantic-duplicate-candidate", dupCol.SemanticDuplicate.Code)
	}
	if dupCol.SemanticDuplicate.CosineSim < repo.SemanticDuplicateMinCosine {
		t.Fatalf("cosine = %.2f, want >= %.2f", dupCol.SemanticDuplicate.CosineSim, repo.SemanticDuplicateMinCosine)
	}
	if dupCol.SemanticDuplicate.OursPath != "retry_b.go" || dupCol.SemanticDuplicate.TheirsPath != "retry_c.go" {
		t.Fatalf("unexpected semantic duplicate paths: %+v", dupCol.SemanticDuplicate)
	}

	// Verify advisory callback fired for both conflict and semantic duplicate.
	cbMu.Lock()
	cbLen := len(callback)
	cbMu.Unlock()
	if cbLen < 2 {
		t.Fatalf("expected callback invoked at least twice, got %d", cbLen)
	}

	// RemoveAgent should clean up cells involving agent-c.
	matrix.RemoveAgent("agent-c")
	afterRemove := matrix.Snapshot()
	if len(afterRemove.Agents) != 2 || len(afterRemove.Cells) != 1 || len(afterRemove.Collisions) != 0 {
		t.Fatalf("unexpected snapshot after RemoveAgent(agent-c): %+v", afterRemove)
	}

	// SetBaseTree with a new base tree invalidates stale pairwise cells.
	newBaseTree := buildDraftTree(t, r, map[string]string{
		"service.go": baseServiceGo + "\nfunc Gamma() int { return 3 }\n",
	})
	matrix.SetBaseTree(newBaseTree)
	afterBaseChange := matrix.Snapshot()
	if afterBaseChange.BaseTree != newBaseTree || len(afterBaseChange.Cells) != 0 {
		t.Fatalf("expected SetBaseTree to update base and clear stale cells, got %+v", afterBaseChange)
	}
}

func TestSpeculativeMergeMatrix_CrossFileMoveAdvisory(t *testing.T) {
	dir := t.TempDir()
	r, err := repo.Init(dir)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}

	baseTree := buildDraftTree(t, r, map[string]string{
		"a.go": `package svc

func KeepInA() int {
	return 1
}

func ComputeTax(amount int, rate int) int {
	subtotal := amount * rate
	return subtotal / 100
}
`,
		"b.go": `package svc

func ExistingInB() string {
	return "b"
}
`,
	})

	// agent-a moves ComputeTax from a.go to b.go.
	draftA := buildDraftTree(t, r, map[string]string{
		"a.go": `package svc

func KeepInA() int {
	return 1
}
`,
		"b.go": `package svc

func ExistingInB() string {
	return "b"
}

func ComputeTax(amount int, rate int) int {
	subtotal := amount * rate
	return subtotal / 100
}
`,
	})

	// agent-b concurrently edits ComputeTax in a.go.
	draftB := buildDraftTree(t, r, map[string]string{
		"a.go": `package svc

func KeepInA() int {
	return 1
}

func ComputeTax(amount int, rate int) int {
	subtotal := amount * rate
	if subtotal < 0 {
		return 0
	}
	return subtotal / 100
}
`,
		"b.go": `package svc

func ExistingInB() string {
	return "b"
}
`,
	})

	matrix := NewSpeculativeMergeMatrix(r, nil)
	matrix.SetBaseTree(baseTree)

	if _, err := matrix.UpdateAgentDraft("agent-a", draftA); err != nil {
		t.Fatalf("UpdateAgentDraft(agent-a): %v", err)
	}
	cols, err := matrix.UpdateAgentDraft("agent-b", draftB)
	if err != nil {
		t.Fatalf("UpdateAgentDraft(agent-b): %v", err)
	}

	var moveCol *SpeculativeCollision
	for i := range cols {
		if cols[i].Kind == KindCrossFileMove {
			moveCol = &cols[i]
			break
		}
	}
	if moveCol == nil || moveCol.CrossFileMove == nil {
		t.Fatalf("expected KindCrossFileMove advisory, got %+v", cols)
	}
	if moveCol.CrossFileMove.FromPath != "a.go" || moveCol.CrossFileMove.ToPath != "b.go" {
		t.Fatalf("unexpected cross-file move details: %+v", moveCol.CrossFileMove)
	}

	cell, ok := matrix.Snapshot().Cell("agent-a", "agent-b")
	if !ok || cell.Status != CellStatusAdvisory {
		t.Fatalf("expected CellStatusAdvisory for clean cross-file move, got ok=%v status=%q", ok, cell.Status)
	}
}

func TestDaemonReportAgentDraftTree_PublishesDeduplicatedFeedAdvisories(t *testing.T) {
	dir := t.TempDir()
	r, err := repo.Init(dir)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}

	baseCode := `package demo

func Shared(v int) int {
	return v + 1
}
`
	if err := os.WriteFile(filepath.Join(dir, "demo.go"), []byte(baseCode), 0o644); err != nil {
		t.Fatalf("write demo.go: %v", err)
	}
	if err := r.Add([]string{"demo.go"}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if _, err := r.Commit("initial", "Tester <test@example.com>"); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	c := coord.New(r, coord.DefaultConfig)
	d := New(r, c, Options{})
	if d.SpeculativeMatrix().BaseTree() == "" {
		t.Fatal("expected Daemon.New to initialize SpeculativeMatrix base tree from HEAD")
	}

	draftA := buildDraftTree(t, r, map[string]string{
		"demo.go": `package demo

func Shared(v int) int {
	return v + 10
}
`,
	})
	draftB := buildDraftTree(t, r, map[string]string{
		"demo.go": `package demo

func Shared(v int) int {
	return v + 20
}
`,
	})
	draftBClean := buildDraftTree(t, r, map[string]string{
		"demo.go": baseCode,
		"extra.go": `package demo

func Extra() int {
	return 7
}
`,
	})

	if _, err := d.ReportAgentDraftTree("agent-a", draftA); err != nil {
		t.Fatalf("ReportAgentDraftTree(agent-a): %v", err)
	}
	cols, err := d.ReportAgentDraftTree("agent-b", draftB)
	if err != nil {
		t.Fatalf("ReportAgentDraftTree(agent-b): %v", err)
	}
	if len(cols) != 1 || cols[0].Kind != KindConflict {
		t.Fatalf("expected 1 conflict collision, got %+v", cols)
	}

	// Reporting the same conflicting draft again must deduplicate feed publication.
	if _, err := d.ReportAgentDraftTree("agent-b", draftB); err != nil {
		t.Fatalf("second ReportAgentDraftTree(agent-b): %v", err)
	}

	events, err := c.WalkFeed("", 20)
	if err != nil {
		t.Fatalf("WalkFeed: %v", err)
	}
	collisionEvents := 0
	for _, ev := range events {
		if ev.Event == "speculative_collision" {
			collisionEvents++
			if ev.Detail["kind"] != string(KindConflict) {
				t.Fatalf("unexpected feed detail kind: %+v", ev.Detail)
			}
		}
	}
	if collisionEvents != 1 {
		t.Fatalf("expected 1 deduplicated speculative_collision feed event, got %d (%+v)", collisionEvents, events)
	}

	// Resolving and later re-introducing the collision should publish a fresh event.
	if _, err := d.ReportAgentDraftTree("agent-b", draftBClean); err != nil {
		t.Fatalf("ReportAgentDraftTree(clean): %v", err)
	}
	if _, err := d.ReportAgentDraftTree("agent-b", draftB); err != nil {
		t.Fatalf("ReportAgentDraftTree(reintroduced): %v", err)
	}

	eventsAfter, err := c.WalkFeed("", 20)
	if err != nil {
		t.Fatalf("WalkFeed after reintroduction: %v", err)
	}
	collisionEventsAfter := 0
	for _, ev := range eventsAfter {
		if ev.Event == "speculative_collision" {
			collisionEventsAfter++
		}
	}
	if collisionEventsAfter != 2 {
		t.Fatalf("expected 2 speculative_collision events after resolve+reintroduce, got %d", collisionEventsAfter)
	}
}

func TestSpeculativeMergeMatrix_ConcurrentUpdatesRaceFree(t *testing.T) {
	dir := t.TempDir()
	r, err := repo.Init(dir)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}

	baseTree := buildDraftTree(t, r, map[string]string{
		"app.go": "package app\n\nfunc Run() int {\n\treturn 0\n}\n",
	})
	drafts := make([]object.Hash, 4)
	for i := range drafts {
		drafts[i] = buildDraftTree(t, r, map[string]string{
			"app.go": fmt.Sprintf("package app\n\nfunc Run() int {\n\treturn %d\n}\n", i+1),
		})
	}

	matrix := NewSpeculativeMergeMatrix(r, func(SpeculativeCollision) {})
	matrix.SetBaseTree(baseTree)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		agentID := fmt.Sprintf("worker-%d", i)
		draft := drafts[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			for round := 0; round < 5; round++ {
				if _, err := matrix.UpdateAgentDraft(agentID, draft); err != nil {
					t.Errorf("UpdateAgentDraft(%s): %v", agentID, err)
					return
				}
				_ = matrix.Snapshot()
			}
		}()
	}
	wg.Wait()

	snap := matrix.Snapshot()
	if len(snap.Agents) != 4 {
		t.Fatalf("len(snap.Agents) = %d, want 4", len(snap.Agents))
	}
	if len(snap.Cells) != 6 {
		t.Fatalf("len(snap.Cells) = %d, want 6 pairwise cells", len(snap.Cells))
	}
}

func TestSpeculativeMergeMatrix_InvalidTreeDoesNotPoison(t *testing.T) {
	dir := t.TempDir()
	r, err := repo.Init(dir)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}

	baseTree := buildDraftTree(t, r, map[string]string{
		"app.go": "package app\n\nfunc Run() int { return 0 }\n",
	})
	validTree := buildDraftTree(t, r, map[string]string{
		"app.go": "package app\n\nfunc Run() int { return 1 }\n",
	})

	matrix := NewSpeculativeMergeMatrix(r, nil)
	matrix.SetBaseTree(baseTree)

	badHash := object.Hash("0000000000000000000000000000000000000000000000000000000000000000")
	if _, err := matrix.UpdateAgentDraft("bad-agent", badHash); err == nil {
		t.Fatal("expected UpdateAgentDraft to reject nonexistent draft tree hash")
	}

	// Matrix must NOT have been poisoned with bad-agent.
	if snap := matrix.Snapshot(); len(snap.Agents) != 0 {
		t.Fatalf("expected 0 active agents after rejected draft, got %+v", snap.Agents)
	}

	// Subsequent valid agent updates must succeed cleanly.
	if _, err := matrix.UpdateAgentDraft("good-agent", validTree); err != nil {
		t.Fatalf("UpdateAgentDraft(good-agent) failed after rejected bad draft: %v", err)
	}
}

func TestSpeculativeMergeMatrix_RapidLeapfrogConverges(t *testing.T) {
	dir := t.TempDir()
	r, err := repo.Init(dir)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}

	baseTree := buildDraftTree(t, r, map[string]string{
		"a.go": "package app\n\nfunc A() int { return 0 }\n",
		"b.go": "package app\n\nfunc B() int { return 0 }\n",
	})

	const rounds = 8
	draftsA := make([]object.Hash, rounds)
	draftsB := make([]object.Hash, rounds)
	for i := 0; i < rounds; i++ {
		draftsA[i] = buildDraftTree(t, r, map[string]string{
			"a.go": fmt.Sprintf("package app\n\nfunc A() int { return %d }\n", i+1),
			"b.go": "package app\n\nfunc B() int { return 0 }\n",
		})
		draftsB[i] = buildDraftTree(t, r, map[string]string{
			"a.go": "package app\n\nfunc A() int { return 0 }\n",
			"b.go": fmt.Sprintf("package app\n\nfunc B() int { return %d }\n", i+1),
		})
	}

	matrix := NewSpeculativeMergeMatrix(r, nil)
	matrix.SetBaseTree(baseTree)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for _, h := range draftsA {
			if _, err := matrix.UpdateAgentDraft("agent-a", h); err != nil {
				t.Errorf("agent-a update: %v", err)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for _, h := range draftsB {
			if _, err := matrix.UpdateAgentDraft("agent-b", h); err != nil {
				t.Errorf("agent-b update: %v", err)
			}
		}
	}()
	wg.Wait()

	snap := matrix.Snapshot()
	cell, ok := snap.Cell("agent-a", "agent-b")
	if !ok {
		t.Fatal("expected pairwise cell (agent-a, agent-b) after concurrent leapfrog updates")
	}
	wantA := draftsA[rounds-1]
	wantB := draftsB[rounds-1]
	if cell.TreeA != wantA || cell.TreeB != wantB {
		t.Fatalf("cell did not converge to latest drafts: got (%s, %s), want (%s, %s)", cell.TreeA, cell.TreeB, wantA, wantB)
	}
	if cell.Status != CellStatusClean {
		t.Fatalf("cell status = %q, want %q", cell.Status, CellStatusClean)
	}
}

func TestDaemonRunOnce_EmitsFeedAdvancedForShardedFeeds(t *testing.T) {
	dir := t.TempDir()
	r, err := repo.Init(dir)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}
	c := coord.New(r, coord.DefaultConfig)
	d := New(r, c, Options{})

	// First run with no feeds yet.
	if _, err := d.RunOnce(); err != nil {
		t.Fatalf("first RunOnce: %v", err)
	}

	// Write a sharded feed ref plus a transient .lock file that must be ignored.
	feedsDir := filepath.Join(r.GraftDir, "refs", "coord", "feeds")
	if err := os.MkdirAll(feedsDir, 0o755); err != nil {
		t.Fatalf("mkdir feeds dir: %v", err)
	}
	tip1 := strings.Repeat("a", 64)
	if err := os.WriteFile(filepath.Join(feedsDir, "agent-alpha"), []byte(tip1+"\n"), 0o644); err != nil {
		t.Fatalf("write sharded feed ref: %v", err)
	}
	if err := os.WriteFile(filepath.Join(feedsDir, "agent-alpha.lock"), []byte("lock"), 0o644); err != nil {
		t.Fatalf("write lockfile: %v", err)
	}

	events1, err := d.RunOnce()
	if err != nil {
		t.Fatalf("second RunOnce: %v", err)
	}
	sawAdvance1 := false
	for _, ev := range events1 {
		if ev.Type == "feed_advanced" {
			sawAdvance1 = true
			break
		}
	}
	if !sawAdvance1 {
		t.Fatalf("expected feed_advanced event when sharded feed ref appears, got %+v", events1)
	}

	// Advance sharded feed tip to a new hash and verify another feed_advanced fires.
	tip2 := strings.Repeat("b", 64)
	if err := os.WriteFile(filepath.Join(feedsDir, "agent-alpha"), []byte(tip2+"\n"), 0o644); err != nil {
		t.Fatalf("update sharded feed ref: %v", err)
	}
	events2, err := d.RunOnce()
	if err != nil {
		t.Fatalf("third RunOnce: %v", err)
	}
	sawAdvance2 := false
	for _, ev := range events2 {
		if ev.Type == "feed_advanced" {
			sawAdvance2 = true
			break
		}
	}
	if !sawAdvance2 {
		t.Fatalf("expected feed_advanced event when sharded feed tip advances, got %+v", events2)
	}
}
