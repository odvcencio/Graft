package coordd

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func setupOverlayTestBase(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	files := map[string]string{
		"README.md":             "# base repo\n",
		"go.mod":                "module example.com/test\n",
		"pkg/alpha/a.go":        "package alpha\n\nfunc A() int { return 1 }\n",
		"pkg/alpha/keep.go":     "package alpha\n\nfunc Keep() int { return 2 }\n",
		"pkg/alpha/delete.go":   "package alpha\n\nfunc RemoveMe() {}\n",
		"pkg/beta/b.go":         "package beta\n\nfunc B() int { return 3 }\n",
		"pkg/single/target.go":  "package single\n\nfunc Target() int { return 4 }\n",
		"pkg/single/sibling.go": "package single\n\nfunc Sibling() int { return 5 }\n",
	}
	for rel, content := range files {
		full := filepath.Join(base, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	return base
}

func hasArgSequence(args []string, seq ...string) bool {
	if len(seq) == 0 || len(seq) > len(args) {
		return false
	}
	for i := 0; i <= len(args)-len(seq); i++ {
		matched := true
		for j := range seq {
			if args[i+j] != seq[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func TestPrepareOverlaySandbox_KernelOverlayMode(t *testing.T) {
	origProbe := probeKernelOverlay
	probeKernelOverlay = func() bool { return true }
	t.Cleanup(func() { probeKernelOverlay = origProbe })

	base := setupOverlayTestBase(t)
	stateRoot := t.TempDir()

	sb, err := PrepareOverlaySandbox(OverlaySandboxSpec{
		BaseRootDir:      base,
		AgentID:          "agent-kernel",
		StateRoot:        stateRoot,
		LeasedPaths:      []string{"pkg/single/target.go"},
		UseKernelOverlay: true,
		Command:          []string{"go", "test", "./pkg/single/..."},
		DieWithParent:    true,
	})
	if err != nil {
		t.Fatalf("PrepareOverlaySandbox(kernel): %v", err)
	}
	defer func() {
		if err := sb.Cleanup(); err != nil {
			t.Errorf("Cleanup: %v", err)
		}
	}()

	if sb.Mode != OverlayModeKernel {
		t.Fatalf("Mode = %q, want %q", sb.Mode, OverlayModeKernel)
	}
	for _, dir := range []string{sb.UpperDir, sb.WorkDir, sb.MergedDir} {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			t.Fatalf("expected directory %s to exist, err=%v", dir, err)
		}
	}

	// Verify exact kernel overlay flags.
	if !hasArgSequence(sb.BwrapArgs, "--overlay-src", sb.BaseRootDir, "--overlay", sb.UpperDir, sb.WorkDir, sb.BaseRootDir) {
		t.Fatalf("missing kernel overlay flags in %v", sb.BwrapArgs)
	}
	if !slices.Contains(sb.BwrapArgs, "--die-with-parent") {
		t.Fatalf("expected --die-with-parent in %v", sb.BwrapArgs)
	}
	if !slices.Contains(sb.BwrapArgs, "--unshare-net") {
		t.Fatalf("expected --unshare-net by default in %v", sb.BwrapArgs)
	}

	// Verify unleased paths are masked read-only while leased path is NOT masked.
	wantMasked := []string{
		filepath.Join(sb.BaseRootDir, "README.md"),
		filepath.Join(sb.BaseRootDir, "go.mod"),
		filepath.Join(sb.BaseRootDir, "pkg", "alpha"),
		filepath.Join(sb.BaseRootDir, "pkg", "beta"),
		filepath.Join(sb.BaseRootDir, "pkg", "single", "sibling.go"),
	}
	for _, m := range wantMasked {
		if !hasArgSequence(sb.BwrapArgs, "--ro-bind", m, m) {
			t.Fatalf("expected ro-bind mask for unleased path %s in %v", m, sb.BwrapArgs)
		}
	}
	leasedAbs := filepath.Join(sb.BaseRootDir, "pkg", "single", "target.go")
	if hasArgSequence(sb.BwrapArgs, "--ro-bind", leasedAbs, leasedAbs) {
		t.Fatalf("leased path %s must not be ro-bind masked in %v", leasedAbs, sb.BwrapArgs)
	}
	if !hasArgSequence(sb.BwrapArgs, "--", "go", "test", "./pkg/single/...") {
		t.Fatalf("missing command suffix in %v", sb.BwrapArgs)
	}

	// Calling again produces identical deterministic bwrap args.
	sb2, err := PrepareOverlaySandbox(OverlaySandboxSpec{
		BaseRootDir:      base,
		AgentID:          "agent-kernel",
		StateRoot:        stateRoot,
		LeasedPaths:      []string{"pkg/single/target.go"},
		UseKernelOverlay: true,
		Command:          []string{"go", "test", "./pkg/single/..."},
		DieWithParent:    true,
	})
	if err != nil {
		t.Fatalf("second PrepareOverlaySandbox(kernel): %v", err)
	}
	if !slices.Equal(sb.BwrapArgs, sb2.BwrapArgs) {
		t.Fatalf("bwrap args not deterministic:\nfirst:  %v\nsecond: %v", sb.BwrapArgs, sb2.BwrapArgs)
	}

	// Verify SyncBackDiff in kernel overlay mode detects modified files and whiteouts only within LeasedPaths.
	upperTarget := filepath.Join(sb2.UpperDir, "pkg", "single", "target.go")
	if err := os.MkdirAll(filepath.Dir(upperTarget), 0o755); err != nil {
		t.Fatalf("mkdir upper target: %v", err)
	}
	if err := os.WriteFile(upperTarget, []byte("package single\n\nfunc Target() int { return 77 }\n"), 0o644); err != nil {
		t.Fatalf("write upper target: %v", err)
	}
	// Plant an unleased file in upper/ -> must be ignored by SyncBackDiff.
	upperUnleased := filepath.Join(sb2.UpperDir, "pkg", "beta", "b.go")
	if err := os.MkdirAll(filepath.Dir(upperUnleased), 0o755); err != nil {
		t.Fatalf("mkdir upper unleased: %v", err)
	}
	if err := os.WriteFile(upperUnleased, []byte("package beta\n\nfunc B() int { return 0 }\n"), 0o644); err != nil {
		t.Fatalf("write upper unleased: %v", err)
	}
	diffs, err := sb2.SyncBackDiff()
	if err != nil {
		t.Fatalf("SyncBackDiff(kernel): %v", err)
	}
	if len(diffs) != 1 || diffs[0].Path != "pkg/single/target.go" || diffs[0].Kind != OverlayChangeModified {
		t.Fatalf("expected 1 modified diff for pkg/single/target.go, got %+v", diffs)
	}
}

func TestPrepareOverlaySandbox_PortableFallbackAndSyncBackDiff(t *testing.T) {
	origProbe := probeKernelOverlay
	probeKernelOverlay = func() bool { return false }
	t.Cleanup(func() { probeKernelOverlay = origProbe })

	base := setupOverlayTestBase(t)
	stateRoot := t.TempDir()

	sb, err := PrepareOverlaySandbox(OverlaySandboxSpec{
		BaseRootDir:      base,
		AgentID:          "agent-portable",
		StateRoot:        stateRoot,
		LeasedPaths:      []string{"pkg/alpha", "pkg/alpha/a.go", "pkg/single/target.go"},
		UseKernelOverlay: true, // should fall back cleanly to portable mode when probe returns false
		Command:          []string{"sh", "-c", "true"},
	})
	if err != nil {
		t.Fatalf("PrepareOverlaySandbox(portable): %v", err)
	}

	if sb.Mode != OverlayModePortable {
		t.Fatalf("Mode = %q, want %q", sb.Mode, OverlayModePortable)
	}
	if sb.FallbackReason == "" {
		t.Fatal("expected FallbackReason when kernel overlay is unavailable")
	}

	// Nested pkg/alpha/a.go should have been collapsed into pkg/alpha.
	wantLeased := []string{"pkg/alpha", "pkg/single/target.go"}
	if !slices.Equal(sb.LeasedPaths, wantLeased) {
		t.Fatalf("LeasedPaths = %v, want %v", sb.LeasedPaths, wantLeased)
	}

	// Verify portable bwrap args: --ro-bind base base + per-leased --bind upper/path base/path.
	if !hasArgSequence(sb.BwrapArgs, "--ro-bind", sb.BaseRootDir, sb.BaseRootDir) {
		t.Fatalf("missing base ro-bind in %v", sb.BwrapArgs)
	}
	for _, rel := range wantLeased {
		u := filepath.Join(sb.UpperDir, filepath.FromSlash(rel))
		b := filepath.Join(sb.BaseRootDir, filepath.FromSlash(rel))
		if !hasArgSequence(sb.BwrapArgs, "--bind", u, b) {
			t.Fatalf("missing scoped RW bind for %s in %v", rel, sb.BwrapArgs)
		}
	}

	// Before any mutations, SyncBackDiff must report 0 diffs (even though leased files were copied into upper/).
	initialDiff, err := sb.SyncBackDiff()
	if err != nil {
		t.Fatalf("SyncBackDiff(initial): %v", err)
	}
	if len(initialDiff) != 0 {
		t.Fatalf("expected 0 initial diffs, got %+v", initialDiff)
	}

	// Simulate mutations in upper/:
	// 1. Modify leased file pkg/single/target.go
	targetUpper := filepath.Join(sb.UpperDir, "pkg", "single", "target.go")
	if err := os.WriteFile(targetUpper, []byte("package single\n\nfunc Target() int { return 42 }\n"), 0o644); err != nil {
		t.Fatalf("modify target.go: %v", err)
	}
	// 2. Add new file inside leased dir pkg/alpha/new.go
	newUpper := filepath.Join(sb.UpperDir, "pkg", "alpha", "new.go")
	if err := os.WriteFile(newUpper, []byte("package alpha\n\nfunc New() int { return 99 }\n"), 0o644); err != nil {
		t.Fatalf("write new.go: %v", err)
	}
	// 3. Delete existing file inside leased dir pkg/alpha/delete.go
	delUpper := filepath.Join(sb.UpperDir, "pkg", "alpha", "delete.go")
	if err := os.Remove(delUpper); err != nil {
		t.Fatalf("remove delete.go: %v", err)
	}
	// 4. Plant an out-of-lease rogue file inside upper/pkg/beta/b.go -> MUST be ignored by SyncBackDiff!
	rogueUpper := filepath.Join(sb.UpperDir, "pkg", "beta", "b.go")
	if err := os.MkdirAll(filepath.Dir(rogueUpper), 0o755); err != nil {
		t.Fatalf("mkdir rogue: %v", err)
	}
	if err := os.WriteFile(rogueUpper, []byte("package beta\n\nfunc B() int { return 999 }\n"), 0o644); err != nil {
		t.Fatalf("write rogue b.go: %v", err)
	}

	diffs, err := sb.SyncBackDiff()
	if err != nil {
		t.Fatalf("SyncBackDiff(mutated): %v", err)
	}
	if len(diffs) != 3 {
		t.Fatalf("expected exactly 3 leased diffs (added, deleted, modified), got %d: %+v", len(diffs), diffs)
	}

	byPath := make(map[string]OverlayFileDiff, len(diffs))
	for _, d := range diffs {
		byPath[d.Path] = d
	}
	if d, ok := byPath["pkg/alpha/delete.go"]; !ok || d.Kind != OverlayChangeDeleted || d.BaseHash == "" {
		t.Fatalf("expected deleted diff for pkg/alpha/delete.go, got %+v", byPath["pkg/alpha/delete.go"])
	}
	if d, ok := byPath["pkg/alpha/new.go"]; !ok || d.Kind != OverlayChangeAdded || d.UpperHash == "" {
		t.Fatalf("expected added diff for pkg/alpha/new.go, got %+v", byPath["pkg/alpha/new.go"])
	}
	if d, ok := byPath["pkg/single/target.go"]; !ok || d.Kind != OverlayChangeModified || d.BaseHash == "" || d.UpperHash == "" || d.BaseHash == d.UpperHash {
		t.Fatalf("expected modified diff for pkg/single/target.go, got %+v", byPath["pkg/single/target.go"])
	}
	if _, leaked := byPath["pkg/alpha/keep.go"]; leaked {
		t.Fatal("unmodified leased file pkg/alpha/keep.go must not appear in SyncBackDiff")
	}
	if _, leaked := byPath["pkg/beta/b.go"]; leaked {
		t.Fatal("unleased file pkg/beta/b.go must not appear in SyncBackDiff")
	}

	// Verify shared base checkout was never mutated.
	baseTargetBytes, err := os.ReadFile(filepath.Join(base, "pkg", "single", "target.go"))
	if err != nil {
		t.Fatalf("read base target.go: %v", err)
	}
	if !strings.Contains(string(baseTargetBytes), "return 4") {
		t.Fatalf("base checkout was unexpectedly mutated: %s", string(baseTargetBytes))
	}

	// Cleanup must tear down per-agent dir cleanly without touching BaseRootDir or StateRoot.
	if err := sb.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if _, err := os.Stat(sb.AgentDir); !os.IsNotExist(err) {
		t.Fatalf("expected AgentDir %s to be removed, err=%v", sb.AgentDir, err)
	}
	if _, err := os.Stat(base); err != nil {
		t.Fatalf("BaseRootDir must remain intact after Cleanup: %v", err)
	}
	if _, err := os.Stat(stateRoot); err != nil {
		t.Fatalf("StateRoot must remain intact after Cleanup: %v", err)
	}
	// Cleanup is idempotent.
	if err := sb.Cleanup(); err != nil {
		t.Fatalf("second Cleanup should be idempotent: %v", err)
	}
}

func TestPrepareOverlaySandbox_RejectsPathTraversalAndInvalidSpecs(t *testing.T) {
	base := setupOverlayTestBase(t)
	stateRoot := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	escapeLink := filepath.Join(base, "escape-link")
	if err := os.Symlink(outsideDir, escapeLink); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	badPaths := []string{
		"../etc",
		"../etc/passwd",
		"pkg/../../etc/passwd",
		"/etc/passwd",
		`..\etc`,
		".",
		"",
		"pkg/alpha\x00evil",
		"escape-link/secret.txt",
	}
	for _, bad := range badPaths {
		_, err := PrepareOverlaySandbox(OverlaySandboxSpec{
			BaseRootDir: base,
			AgentID:     "agent-bad-path",
			StateRoot:   stateRoot,
			LeasedPaths: []string{bad},
			Command:     []string{"true"},
		})
		if err == nil {
			t.Fatalf("expected PrepareOverlaySandbox to reject leased path %q", bad)
		}
	}

	badAgentIDs := []string{"", "   ", "..", "../escape", "a/b", `a\b`, "bad\x00id"}
	for _, badID := range badAgentIDs {
		_, err := PrepareOverlaySandbox(OverlaySandboxSpec{
			BaseRootDir: base,
			AgentID:     badID,
			StateRoot:   stateRoot,
			LeasedPaths: []string{"pkg/alpha"},
			Command:     []string{"true"},
		})
		if err == nil {
			t.Fatalf("expected PrepareOverlaySandbox to reject agent ID %q", badID)
		}
	}
}
