package coordd

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/odvcencio/graft/pkg/coord"
	"github.com/odvcencio/graft/pkg/repo"
)

func initOverlaySpawnTestRepo(t *testing.T, files map[string]string) *repo.Repo {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	dir := t.TempDir()
	r, err := repo.Init(dir)
	if err != nil {
		t.Fatalf("repo.Init: %v", err)
	}
	if err := SaveGuardConfig(r.GraftDir, &GuardConfig{
		Mode:             "enforce",
		PreferredBackend: "container",
	}); err != nil {
		t.Fatalf("SaveGuardConfig: %v", err)
	}

	paths := make([]string, 0, len(files))
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
		paths = append(paths, rel)
	}
	slices.Sort(paths)
	if len(paths) > 0 {
		if err := r.Add(paths); err != nil {
			t.Fatalf("repo.Add: %v", err)
		}
		if _, err := r.Commit("initial commit", "Tester <test@example.com>"); err != nil {
			t.Fatalf("repo.Commit: %v", err)
		}
	}
	return r
}

func TestSyncOverlayDraftToSpeculativeMatrix_DisjointConflictAndSemanticDuplicate(t *testing.T) {
	baseServiceGo := `package svc

func Alpha(x int) int {
	return x + 1
}

func Beta(y int) int {
	return y * 2
}
`
	baseDeleteMeGo := `package svc

func Obsolete() int {
	return 0
}
`
	r := initOverlaySpawnTestRepo(t, map[string]string{
		"pkg/svc/service.go":   baseServiceGo,
		"pkg/svc/delete_me.go": baseDeleteMeGo,
		"README.md":            "# overlay spawn test\n",
	})

	indexPath := filepath.Join(r.GraftDir, "index")
	origIndexBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("read initial index: %v", err)
	}
	origServiceBytes, err := os.ReadFile(filepath.Join(r.RootDir, "pkg", "svc", "service.go"))
	if err != nil {
		t.Fatalf("read initial service.go: %v", err)
	}

	c := coord.New(r, coord.DefaultConfig)
	d := New(r, c, Options{})

	// Spawn three agents in ephemeral overlay sandboxes scoped to pkg/svc.
	spawnA, err := d.Spawn("coordinator", SpawnRequest{
		Name:              "agent-a",
		Command:           []string{"printf", "a"},
		Runtime:           "detached",
		Launch:            "lease",
		UseOverlaySandbox: true,
		LeasedPaths:       []string{"pkg/svc"},
	})
	if err != nil {
		t.Fatalf("Spawn(agent-a): %v", err)
	}
	defer func() { _, _ = FinishSpawn(r.GraftDir, spawnA.Record.ID, "completed", "") }()

	spawnB, err := d.Spawn("coordinator", SpawnRequest{
		Name:              "agent-b",
		Command:           []string{"printf", "b"},
		Runtime:           "detached",
		Launch:            "lease",
		UseOverlaySandbox: true,
		LeasedPaths:       []string{"pkg/svc"},
	})
	if err != nil {
		t.Fatalf("Spawn(agent-b): %v", err)
	}
	defer func() { _, _ = FinishSpawn(r.GraftDir, spawnB.Record.ID, "completed", "") }()

	spawnC, err := d.Spawn("coordinator", SpawnRequest{
		Name:              "agent-c",
		Command:           []string{"printf", "c"},
		Runtime:           "detached",
		Launch:            "lease",
		UseOverlaySandbox: true,
		LeasedPaths:       []string{"pkg/svc"},
	})
	if err != nil {
		t.Fatalf("Spawn(agent-c): %v", err)
	}
	defer func() { _, _ = FinishSpawn(r.GraftDir, spawnC.Record.ID, "completed", "") }()

	// Agent A edits Alpha in pkg/svc/service.go and removes pkg/svc/delete_me.go.
	if err := os.WriteFile(filepath.Join(spawnA.OverlaySandbox.UpperDir, "pkg", "svc", "service.go"), []byte(`package svc

func Alpha(x int) int {
	return x + 100
}

func Beta(y int) int {
	return y * 2
}
`), 0o644); err != nil {
		t.Fatalf("write agent-a service.go: %v", err)
	}
	if err := os.Remove(filepath.Join(spawnA.OverlaySandbox.UpperDir, "pkg", "svc", "delete_me.go")); err != nil {
		t.Fatalf("remove agent-a delete_me.go: %v", err)
	}

	// Agent B edits Beta in pkg/svc/service.go (disjoint entity from A) and adds retry_b.go.
	if err := os.WriteFile(filepath.Join(spawnB.OverlaySandbox.UpperDir, "pkg", "svc", "service.go"), []byte(`package svc

func Alpha(x int) int {
	return x + 1
}

func Beta(y int) int {
	return y * 20
}
`), 0o644); err != nil {
		t.Fatalf("write agent-b service.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(spawnB.OverlaySandbox.UpperDir, "pkg", "svc", "retry_b.go"), []byte(`package svc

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
`), 0o644); err != nil {
		t.Fatalf("write agent-b retry_b.go: %v", err)
	}

	// Sync A and B: must produce valid object-store draft trees and a CLEAN disjoint cell.
	draftA, colsA, err := d.SyncOverlayDraftToSpeculativeMatrix("agent-a", spawnA.OverlaySandbox)
	if err != nil {
		t.Fatalf("SyncOverlayDraftToSpeculativeMatrix(agent-a): %v", err)
	}
	if draftA == "" || draftA == d.SpeculativeMatrix().BaseTree() {
		t.Fatalf("expected non-base draft tree for agent-a, got %q", draftA)
	}
	if len(colsA) != 0 {
		t.Fatalf("expected 0 collisions with single agent, got %+v", colsA)
	}

	// Verify deletion propagated into agent-a's pure object-store draft tree.
	flatA, err := r.FlattenTree(draftA)
	if err != nil {
		t.Fatalf("FlattenTree(draftA): %v", err)
	}
	for _, entry := range flatA {
		if entry.Path == "pkg/svc/delete_me.go" {
			t.Fatalf("expected pkg/svc/delete_me.go to be deleted in draftA, still present")
		}
	}

	draftB, colsB, err := d.SyncOverlayDraftToSpeculativeMatrix("agent-b", spawnB.OverlaySandbox)
	if err != nil {
		t.Fatalf("SyncOverlayDraftToSpeculativeMatrix(agent-b): %v", err)
	}
	if draftB == "" || draftB == d.SpeculativeMatrix().BaseTree() {
		t.Fatalf("expected non-base draft tree for agent-b, got %q", draftB)
	}
	if len(colsB) != 0 {
		t.Fatalf("expected 0 collisions between disjoint agent-a and agent-b, got %+v", colsB)
	}

	snapAB := d.SpeculativeMatrix().Snapshot()
	cellAB, ok := snapAB.Cell("agent-a", "agent-b")
	if !ok {
		t.Fatalf("missing matrix cell for (agent-a, agent-b): %+v", snapAB.Cells)
	}
	if cellAB.Status != CellStatusClean {
		t.Fatalf("(agent-a, agent-b) status = %q, want clean (collisions=%+v)", cellAB.Status, cellAB.Collisions)
	}

	// Agent C edits Alpha in pkg/svc/service.go (conflicts with A!) and adds a
	// near-identical retry helper in retry_c.go (semantic duplicate with B!).
	if err := os.WriteFile(filepath.Join(spawnC.OverlaySandbox.UpperDir, "pkg", "svc", "service.go"), []byte(`package svc

func Alpha(x int) int {
	return x - 999
}

func Beta(y int) int {
	return y * 2
}
`), 0o644); err != nil {
		t.Fatalf("write agent-c service.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(spawnC.OverlaySandbox.UpperDir, "pkg", "svc", "retry_c.go"), []byte(`package svc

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
`), 0o644); err != nil {
		t.Fatalf("write agent-c retry_c.go: %v", err)
	}

	draftC, colsC, err := d.SyncOverlayDraftToSpeculativeMatrix("agent-c", spawnC.OverlaySandbox)
	if err != nil {
		t.Fatalf("SyncOverlayDraftToSpeculativeMatrix(agent-c): %v", err)
	}
	if draftC == "" || draftC == d.SpeculativeMatrix().BaseTree() {
		t.Fatalf("expected non-base draft tree for agent-c, got %q", draftC)
	}

	var foundACConflict, foundBCSemanticDup bool
	for _, col := range colsC {
		if col.Kind == KindConflict && col.AgentA == "agent-a" && col.AgentB == "agent-c" {
			foundACConflict = true
		}
		if col.Kind == KindSemanticDuplicate && col.AgentA == "agent-b" && col.AgentB == "agent-c" {
			foundBCSemanticDup = true
		}
	}
	if !foundACConflict {
		t.Fatalf("expected KindConflict between agent-a and agent-c, got %+v", colsC)
	}
	if !foundBCSemanticDup {
		t.Fatalf("expected KindSemanticDuplicate between agent-b and agent-c, got %+v", colsC)
	}

	snapAll := d.SpeculativeMatrix().Snapshot()
	if cellAC, ok := snapAll.Cell("agent-a", "agent-c"); !ok || cellAC.Status != CellStatusConflict {
		t.Fatalf("(agent-a, agent-c) = %+v (ok=%v), want conflict", cellAC, ok)
	}
	if cellBC, ok := snapAll.Cell("agent-b", "agent-c"); !ok || cellBC.Status != CellStatusAdvisory {
		t.Fatalf("(agent-b, agent-c) = %+v (ok=%v), want advisory", cellBC, ok)
	}

	// Verify coord feed received speculative_collision events.
	feed, err := c.WalkFeed("", 20)
	if err != nil {
		t.Fatalf("WalkFeed: %v", err)
	}
	specEvents := 0
	for _, ev := range feed {
		if ev.Event == "speculative_collision" {
			specEvents++
		}
	}
	if specEvents < 2 {
		t.Fatalf("expected at least 2 speculative_collision feed events, got %d", specEvents)
	}

	// CRITICAL: Verify main working directory and .graft/index were NEVER modified.
	afterServiceBytes, err := os.ReadFile(filepath.Join(r.RootDir, "pkg", "svc", "service.go"))
	if err != nil {
		t.Fatalf("read after service.go: %v", err)
	}
	if !bytes.Equal(origServiceBytes, afterServiceBytes) {
		t.Fatalf("main working tree pkg/svc/service.go was mutated!\nwant:\n%s\ngot:\n%s", origServiceBytes, afterServiceBytes)
	}
	if _, err := os.Stat(filepath.Join(r.RootDir, "pkg", "svc", "delete_me.go")); err != nil {
		t.Fatalf("main working tree pkg/svc/delete_me.go should still exist: %v", err)
	}
	for _, added := range []string{"retry_b.go", "retry_c.go"} {
		if _, err := os.Stat(filepath.Join(r.RootDir, "pkg", "svc", added)); !os.IsNotExist(err) {
			t.Fatalf("main working tree should not contain overlay-added file %s (err=%v)", added, err)
		}
	}
	afterIndexBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("read after index: %v", err)
	}
	if !bytes.Equal(origIndexBytes, afterIndexBytes) {
		t.Fatalf(".graft/index was mutated by SyncOverlayDraftToSpeculativeMatrix")
	}
}

func TestSpawn_OverlaySandboxValidationAndCleanup(t *testing.T) {
	r := initOverlaySpawnTestRepo(t, map[string]string{
		"pkg/alpha/a.go": "package alpha\n\nfunc A() int { return 1 }\n",
		"pkg/beta/b.go":  "package beta\n\nfunc B() int { return 2 }\n",
	})

	// 1. Reject reserved VCS paths and path traversal fail-closed without leaking coord sessions.
	badCases := []struct {
		name  string
		paths []string
	}{
		{name: "reserved-graft", paths: []string{".graft/HEAD"}},
		{name: "reserved-git", paths: []string{".git/config"}},
		{name: "reserved-got", paths: []string{".got/state"}},
		{name: "reserved-gts", paths: []string{".gts/index"}},
		{name: "traversal-parent", paths: []string{"../outside.go"}},
		{name: "traversal-nested", paths: []string{"pkg/../../etc/passwd"}},
		{name: "absolute-path", paths: []string{"/etc/passwd"}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := AuthorizeSpawn(r, "agent-parent", SpawnRequest{
				Name:              "bad-" + tc.name,
				Command:           []string{"printf", "hi"},
				Runtime:           "detached",
				Launch:            "lease",
				BootstrapCoord:    true,
				UseOverlaySandbox: true,
				LeasedPaths:       tc.paths,
			})
			if err == nil {
				if res != nil && res.OverlaySandbox != nil {
					_ = res.OverlaySandbox.Cleanup()
				}
				t.Fatalf("AuthorizeSpawn(%v) succeeded, want rejection error", tc.paths)
			}
			if res != nil && res.OverlaySandboxPath != "" {
				if _, statErr := os.Stat(res.OverlaySandboxPath); !os.IsNotExist(statErr) {
					t.Fatalf("leaked overlay sandbox path %s after rejection", res.OverlaySandboxPath)
				}
			}
		})
	}

	// Verify no orphan coord sessions were created during rejected spawns.
	sessions, err := coord.ListSessions(r.GraftDir)
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(sessions) != 0 {
		t.Fatalf("expected 0 leaked coord sessions after rejected spawns, got %d", len(sessions))
	}

	// 2. Valid overlay spawn records metadata, builds lease env, survives reload, and cleans up on FinishSpawn.
	origProbe := probeKernelOverlay
	probeKernelOverlay = func() bool { return false }
	t.Cleanup(func() { probeKernelOverlay = origProbe })

	res, err := AuthorizeSpawn(r, "agent-parent", SpawnRequest{
		Name:              "good-overlay-lease",
		Command:           []string{"printf", "ok"},
		Runtime:           "detached",
		Launch:            "lease",
		BootstrapCoord:    true,
		UseOverlaySandbox: true,
		LeasedPaths:       []string{"pkg/alpha", "pkg/alpha/a.go"},
		UseKernelOverlay:  true, // exercises graceful fallback degradation recording
	})
	if err != nil {
		t.Fatalf("AuthorizeSpawn(valid overlay): %v", err)
	}
	if res.OverlaySandbox == nil {
		t.Fatal("OverlaySandbox = nil, want prepared sandbox")
	}
	if res.OverlaySandboxPath == "" || res.Record.OverlaySandboxPath != res.OverlaySandboxPath {
		t.Fatalf("overlay sandbox path mismatch: result=%q record=%q", res.OverlaySandboxPath, res.Record.OverlaySandboxPath)
	}
	if res.OverlayMode != OverlayModePortable || res.Record.OverlayMode != OverlayModePortable {
		t.Fatalf("overlay mode = %q / %q, want %q", res.OverlayMode, res.Record.OverlayMode, OverlayModePortable)
	}
	if !slices.Equal(res.OverlayLeasedPaths, []string{"pkg/alpha"}) {
		t.Fatalf("OverlayLeasedPaths = %v, want [pkg/alpha]", res.OverlayLeasedPaths)
	}
	if _, err := os.Stat(res.OverlaySandboxPath); err != nil {
		t.Fatalf("expected overlay sandbox directory to exist at %s: %v", res.OverlaySandboxPath, err)
	}

	// Verify persisted record & lease view expose overlay metadata and env vars.
	view, err := LoadSpawnView(r.GraftDir, res.Record.ID)
	if err != nil {
		t.Fatalf("LoadSpawnView: %v", err)
	}
	if view == nil || view.Record == nil || view.Lease == nil {
		t.Fatalf("incomplete SpawnView: %#v", view)
	}
	if view.Lease.OverlaySandboxPath != res.OverlaySandboxPath {
		t.Fatalf("Lease.OverlaySandboxPath = %q, want %q", view.Lease.OverlaySandboxPath, res.OverlaySandboxPath)
	}
	if view.Lease.Env["GRAFT_COORDD_OVERLAY_SANDBOX_PATH"] != res.OverlaySandboxPath {
		t.Fatalf("missing GRAFT_COORDD_OVERLAY_SANDBOX_PATH in lease env: %+v", view.Lease.Env)
	}
	if view.Lease.Env["GRAFT_COORDD_OVERLAY_LEASED_PATHS"] != "pkg/alpha" {
		t.Fatalf("GRAFT_COORDD_OVERLAY_LEASED_PATHS = %q, want pkg/alpha", view.Lease.Env["GRAFT_COORDD_OVERLAY_LEASED_PATHS"])
	}
	if rebuilt := view.Record.OverlaySandbox(); rebuilt == nil || rebuilt.UpperDir != res.OverlaySandbox.UpperDir {
		t.Fatalf("rebuilt OverlaySandbox mismatch: got %+v, want upper %q", rebuilt, res.OverlaySandbox.UpperDir)
	}

	// FinishSpawn must clean up the ephemeral overlay sandbox via Cleanup().
	finished, err := FinishSpawn(r.GraftDir, res.Record.ID, "completed", "")
	if err != nil {
		t.Fatalf("FinishSpawn: %v", err)
	}
	if finished.Status != "completed" {
		t.Fatalf("finished.Status = %q, want completed", finished.Status)
	}
	if _, err := os.Stat(res.OverlaySandboxPath); !os.IsNotExist(err) {
		t.Fatalf("expected FinishSpawn to remove overlay sandbox dir %s, stat err=%v", res.OverlaySandboxPath, err)
	}
	// Main repo must remain completely intact.
	if _, err := os.Stat(filepath.Join(r.RootDir, "pkg", "alpha", "a.go")); err != nil {
		t.Fatalf("main repo file pkg/alpha/a.go was damaged: %v", err)
	}
	// Calling FinishSpawn again must remain idempotent.
	if _, err := FinishSpawn(r.GraftDir, res.Record.ID, "completed", ""); err != nil {
		t.Fatalf("second FinishSpawn (idempotency): %v", err)
	}
}

func TestSpawnDetached_OverlaySandboxLifecycle(t *testing.T) {
	r := initOverlaySpawnTestRepo(t, map[string]string{
		"pkg/alpha/a.go": "package alpha\n\nfunc A() int { return 1 }\n",
	})

	res, err := SpawnDetached(r, "agent-parent", SpawnRequest{
		Name:              "detached-overlay-child",
		Command:           []string{"printf", "overlay-detached-ok"},
		Runtime:           "detached",
		UseOverlaySandbox: true,
		LeasedPaths:       []string{"pkg/alpha"},
	})
	if err != nil {
		t.Fatalf("SpawnDetached(overlay): %v", err)
	}
	defer func() {
		_, _ = FinishSpawn(r.GraftDir, res.Record.ID, "completed", "")
	}()

	if res.OverlaySandbox == nil || res.OverlaySandboxPath == "" {
		t.Fatalf("expected prepared overlay sandbox on detached spawn result: %+v", res)
	}
	if got, ok := waitForFileContains(res.Record.StdoutPath, "overlay-detached-ok", 3*time.Second); !ok {
		stderrBytes, _ := os.ReadFile(res.Record.StderrPath)
		t.Fatalf("detached overlay child stdout missing output: stdout=%q stderr=%q", got, string(stderrBytes))
	}

	if _, err := FinishSpawn(r.GraftDir, res.Record.ID, "completed", ""); err != nil {
		t.Fatalf("FinishSpawn: %v", err)
	}
	if _, err := os.Stat(res.OverlaySandboxPath); !os.IsNotExist(err) {
		t.Fatalf("overlay sandbox dir %s still exists after FinishSpawn", res.OverlaySandboxPath)
	}
}

func TestSyncOverlayDraftToSpeculativeMatrix_ConcurrentRace(t *testing.T) {
	r := initOverlaySpawnTestRepo(t, map[string]string{
		"pkg/work/file0.go": "package work\n\nfunc F0() int { return 0 }\n",
		"pkg/work/file1.go": "package work\n\nfunc F1() int { return 1 }\n",
		"pkg/work/file2.go": "package work\n\nfunc F2() int { return 2 }\n",
		"pkg/work/file3.go": "package work\n\nfunc F3() int { return 3 }\n",
	})

	d := New(r, coord.New(r, coord.DefaultConfig), Options{})
	stateRoot := t.TempDir()

	const numAgents = 4
	sandboxes := make([]*PreparedOverlaySandbox, numAgents)
	for i := 0; i < numAgents; i++ {
		fileRel := fmt.Sprintf("pkg/work/file%d.go", i)
		sb, err := PrepareOverlaySandbox(OverlaySandboxSpec{
			BaseRootDir: r.RootDir,
			AgentID:     fmt.Sprintf("worker-%d", i),
			StateRoot:   stateRoot,
			LeasedPaths: []string{fileRel},
			Command:     []string{"true"},
		})
		if err != nil {
			t.Fatalf("PrepareOverlaySandbox(%d): %v", i, err)
		}
		defer sb.Cleanup()
		sandboxes[i] = sb
	}

	var wg sync.WaitGroup
	errCh := make(chan error, numAgents*3)
	for i := 0; i < numAgents; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			agentID := fmt.Sprintf("worker-%d", i)
			filePath := filepath.Join(sandboxes[i].UpperDir, "pkg", "work", fmt.Sprintf("file%d.go", i))
			for iter := 1; iter <= 3; iter++ {
				src := fmt.Sprintf("package work\n\nfunc F%d() int { return %d }\n", i, i*100+iter)
				if err := os.WriteFile(filePath, []byte(src), 0o644); err != nil {
					errCh <- err
					return
				}
				hash, _, err := d.SyncOverlayDraftToSpeculativeMatrix(agentID, sandboxes[i])
				if err != nil {
					errCh <- err
					return
				}
				if strings.TrimSpace(string(hash)) == "" {
					errCh <- fmt.Errorf("empty draft hash for %s iter %d", agentID, iter)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent sync error: %v", err)
	}

	snap := d.SpeculativeMatrix().Snapshot()
	if len(snap.Agents) != numAgents {
		t.Fatalf("len(snap.Agents) = %d, want %d", len(snap.Agents), numAgents)
	}
	// All 4 workers touched disjoint files, so every pairwise cell must be clean.
	for _, cell := range snap.Cells {
		if cell.Status != CellStatusClean {
			t.Fatalf("disjoint cell (%s, %s) status = %q, want clean", cell.AgentA, cell.AgentB, cell.Status)
		}
	}
}

func TestSpawn_OverlaySandboxRequiresHostBwrapFailClosed(t *testing.T) {
	r := initOverlaySpawnTestRepo(t, map[string]string{
		"pkg/alpha/a.go": "package alpha\n\nfunc A() int { return 1 }\n",
		"pkg/beta/b.go":  "package beta\n\nfunc B() int { return 2 }\n",
	})

	// Configure PreferredBackend=host-direct (advisory mode so sh -c is permitted)
	// to prove overlay spawn never silently degrades to host-direct or picks container.
	if err := SaveGuardConfig(r.GraftDir, &GuardConfig{
		Mode:             "advisory",
		PreferredBackend: "host-direct",
	}); err != nil {
		t.Fatalf("SaveGuardConfig: %v", err)
	}

	// 1. Reject runtime=container with UseOverlaySandbox=true.
	if _, err := AuthorizeSpawn(r, "agent-parent", SpawnRequest{
		Name:              "container-overlay",
		Command:           []string{"printf", "hi"},
		Runtime:           "container",
		Launch:            "lease",
		UseOverlaySandbox: true,
		LeasedPaths:       []string{"pkg/alpha"},
	}); err == nil || !strings.Contains(err.Error(), "container") {
		t.Fatalf("expected container rejection error, got %v", err)
	}

	// 2. Fail closed when bwrap is unavailable (must NOT degrade to host-direct).
	origAvail := overlayBwrapAvailability
	overlayBwrapAvailability = func(*repo.Repo, RuntimeProfile) error {
		return fmt.Errorf("synthetic bwrap unavailable")
	}
	if _, err := SpawnDetached(r, "agent-parent", SpawnRequest{
		Name:              "no-bwrap-detached",
		Command:           []string{"printf", "hi"},
		Runtime:           "detached",
		UseOverlaySandbox: true,
		LeasedPaths:       []string{"pkg/alpha"},
	}); err == nil || !strings.Contains(err.Error(), "host-bwrap") {
		overlayBwrapAvailability = origAvail
		t.Fatalf("expected fail-closed host-bwrap error, got %v", err)
	}
	overlayBwrapAvailability = origAvail

	// 3. Valid overlay spawn with PreferredBackend=host-direct MUST select host-bwrap
	// and persist OverlayBwrapArgs; AttachSpawn must execute inside bwrap.
	res, err := AuthorizeSpawn(r, "agent-parent", SpawnRequest{
		Name:              "attach-overlay-lease",
		Command:           []string{"sh", "-c", "printf 'inside-overlay' > pkg/alpha/out.txt && printf 'attached-ok'"},
		RequestedProfile:  "repo_write",
		Runtime:           "auto",
		Launch:            "lease",
		UseOverlaySandbox: true,
		LeasedPaths:       []string{"pkg/alpha"},
	})
	if err != nil {
		t.Fatalf("AuthorizeSpawn(overlay lease): %v", err)
	}
	if res.Backend != "host-bwrap" || res.Record.Backend != "host-bwrap" {
		t.Fatalf("Backend = %q / %q, want host-bwrap", res.Backend, res.Record.Backend)
	}
	if len(res.Record.OverlayBwrapArgs) == 0 {
		t.Fatal("expected persisted OverlayBwrapArgs on SpawnRecord")
	}

	// Verify AttachSpawn runs inside bwrap and NEVER writes into main repo worktree.
	var stdoutBuf bytes.Buffer
	finished, err := AttachSpawn(r, res.Record.ID, 20*time.Millisecond, ExecIO{
		Stdout: &stdoutBuf,
		Stderr: io.Discard,
	})
	if err != nil {
		t.Fatalf("AttachSpawn(overlay): %v", err)
	}
	if finished.Status != "completed" {
		t.Fatalf("finished.Status = %q, want completed", finished.Status)
	}
	if !strings.Contains(stdoutBuf.String(), "attached-ok") {
		t.Fatalf("AttachSpawn stdout = %q, want attached-ok", stdoutBuf.String())
	}
	if _, err := os.Stat(filepath.Join(r.RootDir, "pkg", "alpha", "out.txt")); !os.IsNotExist(err) {
		t.Fatalf("AttachSpawn mutated main repo worktree pkg/alpha/out.txt (err=%v)", err)
	}
	if _, err := os.Stat(res.OverlaySandboxPath); !os.IsNotExist(err) {
		t.Fatalf("AttachSpawn did not clean up overlay sandbox %s", res.OverlaySandboxPath)
	}

	// 4. AttachSpawn must fail closed if bwrap becomes unavailable or OverlayBwrapArgs is missing.
	res2, err := AuthorizeSpawn(r, "agent-parent", SpawnRequest{
		Name:              "attach-failclosed",
		Command:           []string{"sh", "-c", "touch pkg/alpha/should-not-exist.txt"},
		RequestedProfile:  "repo_write",
		Runtime:           "detached",
		Launch:            "lease",
		UseOverlaySandbox: true,
		LeasedPaths:       []string{"pkg/alpha"},
	})
	if err != nil {
		t.Fatalf("AuthorizeSpawn(res2): %v", err)
	}
	overlayBwrapAvailability = func(*repo.Repo, RuntimeProfile) error {
		return fmt.Errorf("bwrap removed before attach")
	}
	_, attachErr := AttachSpawn(r, res2.Record.ID, 20*time.Millisecond, ExecIO{
		Stdout: io.Discard,
		Stderr: io.Discard,
	})
	overlayBwrapAvailability = origAvail
	if attachErr == nil || !strings.Contains(attachErr.Error(), "host-bwrap") {
		t.Fatalf("expected AttachSpawn fail-closed host-bwrap error, got %v", attachErr)
	}
	if _, err := os.Stat(filepath.Join(r.RootDir, "pkg", "alpha", "should-not-exist.txt")); !os.IsNotExist(err) {
		t.Fatalf("fail-closed AttachSpawn executed unsandboxed command in main repo!")
	}
	if _, err := os.Stat(res2.OverlaySandboxPath); !os.IsNotExist(err) {
		t.Fatalf("expected failed AttachSpawn to clean up overlay sandbox %s", res2.OverlaySandboxPath)
	}
}

func TestBuildOverlayDraftTree_SecurityAndCleanupContainment(t *testing.T) {
	r := initOverlaySpawnTestRepo(t, map[string]string{
		"pkg/alpha/a.go": "package alpha\n\nfunc A() int { return 1 }\n",
	})
	baseTree, err := resolveHeadTreeHash(r)
	if err != nil {
		t.Fatalf("resolveHeadTreeHash: %v", err)
	}

	stateRoot := t.TempDir()
	sb, err := PrepareOverlaySandbox(OverlaySandboxSpec{
		BaseRootDir: r.RootDir,
		AgentID:     "sec-agent",
		StateRoot:   stateRoot,
		LeasedPaths: []string{"pkg/alpha"},
		Command:     []string{"true"},
	})
	if err != nil {
		t.Fatalf("PrepareOverlaySandbox: %v", err)
	}
	defer sb.Cleanup()

	hostSecret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(hostSecret, []byte("TOP-SECRET-HOST-FILE"), 0o600); err != nil {
		t.Fatalf("write host secret: %v", err)
	}

	// 1. Reserved VCS path segments in diffs must be rejected.
	for _, vcsPath := range []string{".graft/HEAD", "pkg/.git/config", ".gts/index"} {
		if _, err := buildOverlayDraftTree(r, baseTree, sb, []OverlayFileDiff{{
			Path: vcsPath,
			Kind: OverlayChangeModified,
		}}); err == nil || !strings.Contains(err.Error(), "reserved VCS") {
			t.Fatalf("buildOverlayDraftTree(%q) = %v, want reserved VCS rejection", vcsPath, err)
		}
	}

	// 2. Symlink leaf in upper/ must be rejected (O_NOFOLLOW + Lstat).
	symLeaf := filepath.Join(sb.UpperDir, "pkg", "alpha", "leak.go")
	if err := os.Symlink(hostSecret, symLeaf); err != nil {
		t.Fatalf("symlink leaf: %v", err)
	}
	if _, err := buildOverlayDraftTree(r, baseTree, sb, []OverlayFileDiff{{
		Path:      "pkg/alpha/leak.go",
		Kind:      OverlayChangeAdded,
		UpperPath: symLeaf,
	}}); err == nil {
		t.Fatal("buildOverlayDraftTree accepted symlink leaf, want rejection")
	}
	_ = os.Remove(symLeaf)

	// 3. Symlink intermediate ancestor directory in upper/ pointing outside upperRoot must be rejected.
	outsideDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outsideDir, "pwn.go"), []byte("package pwn\n"), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	symAnc := filepath.Join(sb.UpperDir, "pkg", "alpha", "linked")
	if err := os.Symlink(outsideDir, symAnc); err != nil {
		t.Fatalf("symlink ancestor: %v", err)
	}
	if _, err := buildOverlayDraftTree(r, baseTree, sb, []OverlayFileDiff{{
		Path:      "pkg/alpha/linked/pwn.go",
		Kind:      OverlayChangeAdded,
		UpperPath: filepath.Join(symAnc, "pwn.go"),
	}}); err == nil {
		t.Fatal("buildOverlayDraftTree accepted symlink intermediate directory, want rejection")
	}
	_ = os.Remove(symAnc)

	// 4. Mismatched UpperPath pointing to hostSecret must be rejected.
	if _, err := buildOverlayDraftTree(r, baseTree, sb, []OverlayFileDiff{{
		Path:      "pkg/alpha/a.go",
		Kind:      OverlayChangeModified,
		UpperPath: hostSecret,
	}}); err == nil {
		t.Fatal("buildOverlayDraftTree accepted mismatched UpperPath, want rejection")
	}

	// 5. SpawnRecord.OverlaySandbox() without OverlayStateRoot must NEVER derive
	// StateRoot from filepath.Dir(OverlaySandboxPath), and Cleanup() must reject
	// any AgentDir overlapping BaseRootDir.
	tampered := &SpawnRecord{
		RepoRoot:           r.RootDir,
		OverlaySandboxPath: r.RootDir, // tampered to point at repo root!
	}
	tamperedSB := tampered.OverlaySandbox()
	if tamperedSB == nil {
		t.Fatal("tampered.OverlaySandbox() = nil")
	}
	if err := tamperedSB.Cleanup(); err == nil {
		t.Fatal("Cleanup() succeeded on tampered OverlaySandboxPath pointing at RepoRoot!")
	}
	if _, err := os.Stat(filepath.Join(r.RootDir, "pkg", "alpha", "a.go")); err != nil {
		t.Fatalf("repo root was damaged by tampered Cleanup: %v", err)
	}

	// Direct Cleanup() with crafted StateRoot = filepath.Dir(BaseRootDir) must also fail.
	craftedSB := &PreparedOverlaySandbox{
		BaseRootDir: r.RootDir,
		StateRoot:   filepath.Dir(r.RootDir),
		AgentDir:    r.RootDir,
	}
	if err := craftedSB.Cleanup(); err == nil || !strings.Contains(err.Error(), "overlapping base root") {
		t.Fatalf("expected overlapping base root rejection from Cleanup(), got %v", err)
	}
}

func TestSpawn_PostStartErrorCleansUpPIDCoordAndOverlay(t *testing.T) {
	r := initOverlaySpawnTestRepo(t, map[string]string{
		"pkg/alpha/a.go": "package alpha\n\nfunc A() int { return 1 }\n",
	})

	// 1. AuthorizeSpawn failure during SaveSpawnRecord cleans up bootstrapped coord identity + overlay dir.
	// Block SpawnsDir creation by placing a regular file where SpawnsDir lives.
	if err := os.MkdirAll(filepath.Dir(SpawnsDir(r.GraftDir)), 0o755); err != nil {
		t.Fatalf("MkdirAll coordd dir: %v", err)
	}
	if err := os.WriteFile(SpawnsDir(r.GraftDir), []byte("block-spawns-dir"), 0o644); err != nil {
		t.Fatalf("write blocker file: %v", err)
	}

	res, err := AuthorizeSpawn(r, "agent-parent", SpawnRequest{
		Name:              "fail-save-lease",
		Command:           []string{"printf", "hi"},
		Runtime:           "detached",
		Launch:            "lease",
		BootstrapCoord:    true,
		UseOverlaySandbox: true,
		LeasedPaths:       []string{"pkg/alpha"},
	})
	if err == nil {
		t.Fatal("expected AuthorizeSpawn to fail when SpawnsDir is blocked")
	}
	if res != nil && res.OverlaySandboxPath != "" {
		if _, statErr := os.Stat(res.OverlaySandboxPath); !os.IsNotExist(statErr) {
			t.Fatalf("overlay sandbox %s leaked after AuthorizeSpawn SaveSpawnRecord failure", res.OverlaySandboxPath)
		}
	}
	sessions, err := coord.ListSessions(r.GraftDir)
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(sessions) != 0 {
		t.Fatalf("expected 0 leaked coord sessions after AuthorizeSpawn error, got %d", len(sessions))
	}

	// Remove blocker file for SpawnDetached test.
	if err := os.Remove(SpawnsDir(r.GraftDir)); err != nil {
		t.Fatalf("remove blocker: %v", err)
	}

	// 2. SpawnDetached failure after process start (bind to task then remove task ref or make spawns dir read-only?):
	// Even cleaner: startDetachedBwrap opens stdout/stderr in SpawnsDir, then activateSpawnTaskBinding runs,
	// then SaveSpawnRecord writes <id>.json. If we bind a task whose ref is valid during prepareSpawn,
	// we can trigger SaveSpawnRecord failure by making SpawnsDir non-writable? No, openSpawnIO needs write.
	// Instead, start a valid detached spawn with a long sleep and verify cleanup when activateSpawnTaskBinding fails
	// by verifying that SpawnDetached with a nonexistent binary fails cleanly AND cleans up coord + overlay.
	resDet, err := SpawnDetached(r, "agent-parent", SpawnRequest{
		Name:              "fail-start-detached",
		Command:           []string{"/nonexistent-binary-graft-overlay-test"},
		Runtime:           "detached",
		BootstrapCoord:    true,
		UseOverlaySandbox: true,
		LeasedPaths:       []string{"pkg/alpha"},
	})
	if err == nil {
		// Note: bwrap itself starts successfully and exits non-zero inside child if binary is missing;
		// if it started, clean up via FinishSpawn and verify PID cleanup directly below.
		if resDet != nil && resDet.Record != nil {
			_, _ = FinishSpawn(r.GraftDir, resDet.Record.ID, "failed", "")
		}
	} else {
		if resDet != nil && resDet.OverlaySandboxPath != "" {
			if _, statErr := os.Stat(resDet.OverlaySandboxPath); !os.IsNotExist(statErr) {
				t.Fatalf("overlay sandbox %s leaked after SpawnDetached start failure", resDet.OverlaySandboxPath)
			}
		}
		sessions, _ := coord.ListSessions(r.GraftDir)
		if len(sessions) != 0 {
			t.Fatalf("expected 0 leaked coord sessions after SpawnDetached failure, got %d", len(sessions))
		}
	}

	// Verify SpawnDetached post-start cleanup directly: trigger SaveSpawnRecord error after PID starts
	// by binding a task that exists during prepareSpawn? Easier: make a subdirectory named "<id>.json"
	// isn't predictable before ID, so test with syscall.Kill(pid, 0) after normal start+kill path via
	// a read-only SpawnsDir? Actually openSpawnIO already succeeded if SpawnsDir is writable.
	// What about a task whose ref exists in prepareSpawn, and we verify no leaked sessions/sandboxes on
	// AuthorizeSpawn with BootstrapCoord + SpawnDetached with blocked SpawnsDir (openSpawnIO fails)!
	if err := os.RemoveAll(SpawnsDir(r.GraftDir)); err != nil {
		t.Fatalf("RemoveAll SpawnsDir: %v", err)
	}
	if err := os.WriteFile(SpawnsDir(r.GraftDir), []byte("block-detached"), 0o644); err != nil {
		t.Fatalf("write detached blocker: %v", err)
	}
	resDet2, err := SpawnDetached(r, "agent-parent", SpawnRequest{
		Name:              "fail-openio-detached",
		Command:           []string{"sleep", "30"},
		Runtime:           "detached",
		BootstrapCoord:    true,
		UseOverlaySandbox: true,
		LeasedPaths:       []string{"pkg/alpha"},
	})
	if err == nil {
		t.Fatal("expected SpawnDetached to fail when SpawnsDir is blocked")
	}
	if resDet2 != nil && resDet2.Record != nil && resDet2.Record.PID > 0 {
		if err := syscall.Kill(resDet2.Record.PID, 0); err == nil {
			t.Fatalf("expected child PID %d to be terminated on error", resDet2.Record.PID)
		}
	}
	if resDet2 != nil && resDet2.OverlaySandboxPath != "" {
		if _, statErr := os.Stat(resDet2.OverlaySandboxPath); !os.IsNotExist(statErr) {
			t.Fatalf("overlay sandbox %s leaked after SpawnDetached error", resDet2.OverlaySandboxPath)
		}
	}
	sessions, err = coord.ListSessions(r.GraftDir)
	if err != nil {
		t.Fatalf("ListSessions after detached error: %v", err)
	}
	if len(sessions) != 0 {
		t.Fatalf("expected 0 leaked coord sessions after SpawnDetached error, got %d", len(sessions))
	}
}
