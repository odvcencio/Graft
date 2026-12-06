package coordd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/odvcencio/graft/pkg/repo"
)

// OverlayMode indicates whether the prepared sandbox uses bubblewrap's kernel
// overlayfs mount or the portable read-only base + scoped-RW bind fallback.
type OverlayMode string

const (
	OverlayModeKernel   OverlayMode = "kernel_overlay"
	OverlayModePortable OverlayMode = "portable_scoped_rw"
)

// OverlayChangeKind classifies a file mutation inside an agent's ephemeral
// overlay sandbox relative to the shared read-only base checkout.
type OverlayChangeKind string

const (
	OverlayChangeAdded    OverlayChangeKind = "added"
	OverlayChangeModified OverlayChangeKind = "modified"
	OverlayChangeDeleted  OverlayChangeKind = "deleted"
)

// reservedVCSDirs are repository metadata directories that may never be leased
// for mutation and must always be masked read-only inside sandboxes.
var reservedVCSDirs = map[string]struct{}{
	".graft": {},
	".git":   {},
	".got":   {},
	".gts":   {},
}

// OverlaySandboxSpec configures an ephemeral per-agent scoped overlay sandbox
// backed by a shared read-only base checkout and a tiny per-agent writable
// upper directory.
type OverlaySandboxSpec struct {
	BaseRootDir      string
	AgentID          string
	StateRoot        string
	LeasedPaths      []string
	UseKernelOverlay bool
	Command          []string
	WorkDir          string
	Profile          RuntimeProfile
	DieWithParent    bool
}

// OverlayFileDiff describes a single mutated leased file discovered in the
// agent's upper directory relative to BaseRootDir.
type OverlayFileDiff struct {
	Path      string            `json:"path"`
	Kind      OverlayChangeKind `json:"kind"`
	BaseHash  string            `json:"base_hash,omitempty"`
	UpperHash string            `json:"upper_hash,omitempty"`
	UpperPath string            `json:"upper_path,omitempty"`
	Size      int64             `json:"size,omitempty"`
}

// PreparedOverlaySandbox represents a provisioned per-agent sandbox directory
// layout and deterministic bubblewrap arguments.
type PreparedOverlaySandbox struct {
	AgentID        string      `json:"agent_id"`
	Mode           OverlayMode `json:"mode"`
	FallbackReason string      `json:"fallback_reason,omitempty"`
	BaseRootDir    string      `json:"base_root_dir"`
	StateRoot      string      `json:"state_root"`
	AgentDir       string      `json:"agent_dir"`
	UpperDir       string      `json:"upper_dir"`
	WorkDir        string      `json:"work_dir"`
	MergedDir      string      `json:"merged_dir"`
	LeasedPaths    []string    `json:"leased_paths"`
	BwrapArgs      []string    `json:"bwrap_args"`
	BindMounts     [][2]string `json:"bind_mounts,omitempty"`
	ROMaskPaths    []string    `json:"ro_mask_paths,omitempty"`
}

// probeKernelOverlay is a package-level hook for testing kernel-overlay vs
// portable fallback selection deterministically across host bwrap versions.
var probeKernelOverlay = BwrapSupportsKernelOverlay

// BwrapSupportsKernelOverlay probes whether the local bwrap binary supports
// --overlay-src and --overlay flags (bubblewrap >= 0.10.0 on Linux).
func BwrapSupportsKernelOverlay() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var buf bytes.Buffer
	err := repo.RunExternalProcess(repo.ExternalProcessSpec{
		Context: ctx,
		Dir:     os.TempDir(),
		Path:    "bwrap",
		Args:    []string{"--help"},
		Stdout:  &buf,
		Stderr:  &buf,
		Label:   "overlay:bwrap-help",
	})
	if err != nil {
		return false
	}
	help := buf.String()
	return strings.Contains(help, "--overlay-src") && strings.Contains(help, "--overlay ")
}

// PrepareOverlaySandbox provisions per-agent upper/, work/, and merged/
// directories under spec.StateRoot, validates spec.LeasedPaths against path
// traversal, reserved VCS dirs, and symlink escapes, and builds deterministic
// bwrap arguments for either kernel overlayfs or the portable scoped-RW
// bind-mount fallback.
func PrepareOverlaySandbox(spec OverlaySandboxSpec) (*PreparedOverlaySandbox, error) {
	baseRoot, err := validateBaseRootDir(spec.BaseRootDir)
	if err != nil {
		return nil, err
	}
	agentID, err := validateSandboxAgentID(spec.AgentID)
	if err != nil {
		return nil, err
	}

	stateRoot, err := resolveAndValidateStateRoot(baseRoot, spec.StateRoot)
	if err != nil {
		return nil, err
	}

	leasedPaths, err := normalizeAndValidateLeasedPaths(baseRoot, spec.LeasedPaths)
	if err != nil {
		return nil, err
	}

	agentDir := filepath.Join(stateRoot, agentID)
	relAgent, err := filepath.Rel(stateRoot, agentDir)
	if err != nil || relAgent != agentID {
		return nil, fmt.Errorf("overlay sandbox: invalid agent directory for %q", agentID)
	}
	if pathsOverlap(baseRoot, agentDir) {
		return nil, fmt.Errorf("overlay sandbox: agent sandbox directory %q overlaps base root %q", agentDir, baseRoot)
	}

	upperDir := filepath.Join(agentDir, "upper")
	workDir := filepath.Join(agentDir, "work")
	mergedDir := filepath.Join(agentDir, "merged")

	// Start from a clean per-agent ephemeral directory so stale files from an
	// earlier crashed run never bleed into the new sandbox.
	if err := os.RemoveAll(agentDir); err != nil {
		return nil, fmt.Errorf("overlay sandbox: reset agent dir: %w", err)
	}
	for _, dir := range []string{upperDir, workDir, mergedDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("overlay sandbox: create %s: %w", dir, err)
		}
	}

	profile := spec.Profile
	if strings.TrimSpace(profile.Network) == "" {
		profile.Network = NetworkDeny
	}

	mode := OverlayModePortable
	fallbackReason := ""
	if spec.UseKernelOverlay {
		if probeKernelOverlay() {
			mode = OverlayModeKernel
		} else {
			fallbackReason = "bwrap --overlay-src unsupported on host; using portable scoped-rw fallback"
		}
	}

	var (
		bindMounts [][2]string
		roMasks    []string
	)

	if mode == OverlayModeKernel {
		roMasks, err = computeKernelOverlayROMasks(baseRoot, leasedPaths)
		if err != nil {
			_ = os.RemoveAll(agentDir)
			return nil, fmt.Errorf("overlay sandbox: compute read-only masks: %w", err)
		}
	} else {
		bindMounts, roMasks, err = preparePortableUpper(baseRoot, upperDir, leasedPaths)
		if err != nil {
			_ = os.RemoveAll(agentDir)
			return nil, fmt.Errorf("overlay sandbox: prepare portable upper: %w", err)
		}
	}

	cwd := strings.TrimSpace(spec.WorkDir)
	if cwd == "" {
		cwd = baseRoot
	} else if !filepath.IsAbs(cwd) {
		cwd = filepath.Join(baseRoot, cwd)
	}
	cwd = filepath.Clean(cwd)

	bwrapArgs := buildBwrapScopedOverlayArgs(bwrapScopedOverlayConfig{
		BaseRootDir:      baseRoot,
		Cwd:              cwd,
		UpperDir:         upperDir,
		WorkDir:          workDir,
		UseKernelOverlay: mode == OverlayModeKernel,
		BindMounts:       bindMounts,
		ROMaskPaths:      roMasks,
		Command:          append([]string(nil), spec.Command...),
		Profile:          profile,
		DieWithParent:    spec.DieWithParent,
	})

	return &PreparedOverlaySandbox{
		AgentID:        agentID,
		Mode:           mode,
		FallbackReason: fallbackReason,
		BaseRootDir:    baseRoot,
		StateRoot:      stateRoot,
		AgentDir:       agentDir,
		UpperDir:       upperDir,
		WorkDir:        workDir,
		MergedDir:      mergedDir,
		LeasedPaths:    leasedPaths,
		BwrapArgs:      bwrapArgs,
		BindMounts:     bindMounts,
		ROMaskPaths:    roMasks,
	}, nil
}

// SyncBackDiff inspects the agent's upper/ directory relative to BaseRootDir
// and returns only mutated (added, modified, or deleted) files within
// LeasedPaths. Symlinks inside leased paths are rejected fail-closed so an
// untrusted agent can never exfiltrate host files. It never mutates BaseRootDir.
func (s *PreparedOverlaySandbox) SyncBackDiff() ([]OverlayFileDiff, error) {
	if s == nil {
		return nil, fmt.Errorf("overlay sandbox: nil prepared sandbox")
	}
	if s.BaseRootDir == "" || s.UpperDir == "" {
		return nil, fmt.Errorf("overlay sandbox: incomplete sandbox paths")
	}

	diffsByPath := make(map[string]OverlayFileDiff)

	if _, err := os.Stat(s.UpperDir); err == nil {
		walkErr := filepath.Walk(s.UpperDir, func(current string, info os.FileInfo, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			relOS, err := filepath.Rel(s.UpperDir, current)
			if err != nil || relOS == "." {
				return nil
			}
			rel := filepath.ToSlash(relOS)

			// Handle kernel overlayfs whiteout files (char device 0/0 or .wh.<name>).
			baseName := path.Base(rel)
			if info.Mode()&os.ModeCharDevice != 0 {
				if isWithinLeasedPaths(rel, s.LeasedPaths) {
					basePath := filepath.Join(s.BaseRootDir, filepath.FromSlash(rel))
					if baseHash, _, err := hashRegularFileSHA256(basePath); err == nil {
						diffsByPath[rel] = OverlayFileDiff{
							Path:     rel,
							Kind:     OverlayChangeDeleted,
							BaseHash: baseHash,
						}
					}
				}
				return nil
			}
			if strings.HasPrefix(baseName, ".wh.") {
				targetName := strings.TrimPrefix(baseName, ".wh.")
				targetRel := targetName
				if dir := path.Dir(rel); dir != "." {
					targetRel = dir + "/" + targetName
				}
				if isWithinLeasedPaths(targetRel, s.LeasedPaths) {
					basePath := filepath.Join(s.BaseRootDir, filepath.FromSlash(targetRel))
					if baseHash, _, err := hashRegularFileSHA256(basePath); err == nil {
						diffsByPath[targetRel] = OverlayFileDiff{
							Path:     targetRel,
							Kind:     OverlayChangeDeleted,
							BaseHash: baseHash,
						}
					}
				}
				return nil
			}

			if !isWithinLeasedPaths(rel, s.LeasedPaths) {
				if info.Mode()&os.ModeSymlink != 0 {
					return nil
				}
				return nil
			}

			// Fail closed on symlinks inside leased paths to prevent host file
			// read/exfiltration during diff inspection or sync-back.
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("symlink not permitted in leased upper path %s", rel)
			}
			if info.IsDir() {
				return nil
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("unsupported non-regular file in leased upper path %s", rel)
			}

			upperHash, size, err := hashRegularFileSHA256(current)
			if err != nil {
				return fmt.Errorf("hash upper file %s: %w", rel, err)
			}

			basePath := filepath.Join(s.BaseRootDir, filepath.FromSlash(rel))
			baseInfo, err := os.Lstat(basePath)
			if os.IsNotExist(err) {
				diffsByPath[rel] = OverlayFileDiff{
					Path:      rel,
					Kind:      OverlayChangeAdded,
					UpperHash: upperHash,
					UpperPath: current,
					Size:      size,
				}
				return nil
			}
			if err != nil {
				return fmt.Errorf("stat base file %s: %w", rel, err)
			}
			if baseInfo.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("symlink not permitted in leased base path %s", rel)
			}
			if baseInfo.IsDir() {
				return nil
			}

			baseHash, _, err := hashRegularFileSHA256(basePath)
			if err != nil {
				return fmt.Errorf("hash base file %s: %w", rel, err)
			}
			if upperHash != baseHash {
				diffsByPath[rel] = OverlayFileDiff{
					Path:      rel,
					Kind:      OverlayChangeModified,
					BaseHash:  baseHash,
					UpperHash: upperHash,
					UpperPath: current,
					Size:      size,
				}
			}
			return nil
		})
		if walkErr != nil {
			return nil, fmt.Errorf("overlay sandbox: walk upper dir: %w", walkErr)
		}
	}

	// In portable mode, all existing leased files/dirs were copied into upper/,
	// so any leased base file missing from upper/ was deleted by the agent.
	if s.Mode == OverlayModePortable {
		for _, lp := range s.LeasedPaths {
			baseTarget := filepath.Join(s.BaseRootDir, filepath.FromSlash(lp))
			baseInfo, err := os.Lstat(baseTarget)
			if err != nil || baseInfo.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if !baseInfo.IsDir() {
				if _, seen := diffsByPath[lp]; seen {
					continue
				}
				upperTarget := filepath.Join(s.UpperDir, filepath.FromSlash(lp))
				if _, err := os.Lstat(upperTarget); os.IsNotExist(err) {
					baseHash, _, err := hashRegularFileSHA256(baseTarget)
					if err == nil {
						diffsByPath[lp] = OverlayFileDiff{
							Path:     lp,
							Kind:     OverlayChangeDeleted,
							BaseHash: baseHash,
						}
					}
				}
				continue
			}

			walkErr := filepath.Walk(baseTarget, func(current string, info os.FileInfo, walkErr error) error {
				if walkErr != nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
					return walkErr
				}
				relOS, err := filepath.Rel(s.BaseRootDir, current)
				if err != nil {
					return nil
				}
				rel := filepath.ToSlash(relOS)
				if _, seen := diffsByPath[rel]; seen {
					return nil
				}
				upperTarget := filepath.Join(s.UpperDir, filepath.FromSlash(rel))
				if _, err := os.Lstat(upperTarget); os.IsNotExist(err) {
					baseHash, _, err := hashRegularFileSHA256(current)
					if err == nil {
						diffsByPath[rel] = OverlayFileDiff{
							Path:     rel,
							Kind:     OverlayChangeDeleted,
							BaseHash: baseHash,
						}
					}
				}
				return nil
			})
			if walkErr != nil {
				return nil, fmt.Errorf("overlay sandbox: walk base leased dir %s: %w", lp, walkErr)
			}
		}
	}

	diffs := make([]OverlayFileDiff, 0, len(diffsByPath))
	for _, d := range diffsByPath {
		diffs = append(diffs, d)
	}
	sort.Slice(diffs, func(i, j int) bool {
		return diffs[i].Path < diffs[j].Path
	})
	return diffs, nil
}

// Cleanup removes the agent's ephemeral sandbox directory (upper/, work/,
// merged/) under StateRoot without touching BaseRootDir.
func (s *PreparedOverlaySandbox) Cleanup() error {
	if s == nil || s.AgentDir == "" {
		return nil
	}
	if s.StateRoot == "" {
		return fmt.Errorf("overlay sandbox: refusing cleanup without state root")
	}
	agentDir := filepath.Clean(s.AgentDir)
	stateRoot := filepath.Clean(s.StateRoot)
	if s.BaseRootDir != "" {
		baseRoot := filepath.Clean(s.BaseRootDir)
		if pathsOverlap(baseRoot, agentDir) {
			return fmt.Errorf("overlay sandbox: refusing cleanup overlapping base root: %s", s.AgentDir)
		}
		if realBase, err := filepath.EvalSymlinks(baseRoot); err == nil {
			if realAgent, err := evalExistingPath(agentDir); err == nil && pathsOverlap(realBase, realAgent) {
				return fmt.Errorf("overlay sandbox: refusing cleanup overlapping base root: %s", s.AgentDir)
			}
		}
	}
	rel, err := filepath.Rel(stateRoot, agentDir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.Contains(rel, string(filepath.Separator)) {
		return fmt.Errorf("overlay sandbox: refusing cleanup outside state root: %s", s.AgentDir)
	}
	return os.RemoveAll(agentDir)
}

func validateBaseRootDir(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("overlay sandbox: base root dir is required")
	}
	abs, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return "", fmt.Errorf("overlay sandbox: resolve base root dir: %w", err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("overlay sandbox: stat base root dir: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("overlay sandbox: base root %q is not a directory", abs)
	}
	return abs, nil
}

func defaultOverlayStateRoot(baseRoot string) string {
	sum := sha256.Sum256([]byte(baseRoot))
	repoKey := hex.EncodeToString(sum[:8])

	if cacheDir, err := os.UserCacheDir(); err == nil && strings.TrimSpace(cacheDir) != "" {
		candidate := filepath.Join(cacheDir, "graft", "coordd-sandboxes", repoKey)
		if abs, err := filepath.Abs(filepath.Clean(candidate)); err == nil && !isSubpathOrEqual(baseRoot, abs) {
			return abs
		}
	}
	return filepath.Join(os.TempDir(), "graft-coordd-sandboxes", repoKey)
}

func resolveAndValidateStateRoot(baseRoot, rawStateRoot string) (string, error) {
	stateRoot := strings.TrimSpace(rawStateRoot)
	if stateRoot == "" {
		stateRoot = defaultOverlayStateRoot(baseRoot)
	}
	absState, err := filepath.Abs(filepath.Clean(stateRoot))
	if err != nil {
		return "", fmt.Errorf("overlay sandbox: resolve state root: %w", err)
	}
	if isSubpathOrEqual(baseRoot, absState) {
		return "", fmt.Errorf("overlay sandbox: state root %q must not be nested inside base root %q", absState, baseRoot)
	}

	realBase, err := filepath.EvalSymlinks(baseRoot)
	if err != nil {
		realBase = baseRoot
	}
	if realState, err := evalExistingPath(absState); err == nil {
		if isSubpathOrEqual(realBase, realState) {
			return "", fmt.Errorf("overlay sandbox: state root %q resolves inside base root %q", absState, baseRoot)
		}
	}
	return absState, nil
}

func evalExistingPath(target string) (string, error) {
	cur := target
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Join(parts...), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return target, fmt.Errorf("unable to resolve %s", target)
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
	}
}

func isSubpathOrEqual(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func pathsOverlap(a, b string) bool {
	return isSubpathOrEqual(a, b) || isSubpathOrEqual(b, a)
}

func validateSandboxAgentID(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return "", fmt.Errorf("overlay sandbox: agent ID is required")
	}
	if id == "." || id == ".." || strings.ContainsAny(id, "/\\\x00") || strings.Contains(id, "..") {
		return "", fmt.Errorf("overlay sandbox: invalid agent ID %q", raw)
	}
	return id, nil
}

func isReservedVCSSegment(seg string) bool {
	_, reserved := reservedVCSDirs[strings.ToLower(seg)]
	return reserved
}

func normalizeAndValidateLeasedPaths(baseRoot string, rawPaths []string) ([]string, error) {
	realBase, err := filepath.EvalSymlinks(baseRoot)
	if err != nil {
		realBase = baseRoot
	}

	seen := make(map[string]struct{}, len(rawPaths))
	normalized := make([]string, 0, len(rawPaths))

	for _, raw := range rawPaths {
		if strings.TrimSpace(raw) == "" {
			return nil, fmt.Errorf("overlay sandbox: leased path cannot be empty")
		}
		if strings.ContainsRune(raw, '\x00') {
			return nil, fmt.Errorf("overlay sandbox: leased path %q contains null byte", raw)
		}
		if filepath.IsAbs(raw) || strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "\\") {
			return nil, fmt.Errorf("overlay sandbox: leased path %q must be repo-relative", raw)
		}

		slash := strings.ReplaceAll(raw, "\\", "/")
		for _, seg := range strings.Split(slash, "/") {
			if seg == ".." {
				return nil, fmt.Errorf("overlay sandbox: leased path %q escapes repository root", raw)
			}
			if isReservedVCSSegment(seg) {
				return nil, fmt.Errorf("overlay sandbox: leased path %q targets reserved VCS directory %q", raw, seg)
			}
		}

		cleaned := path.Clean(slash)
		if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
			return nil, fmt.Errorf("overlay sandbox: leased path %q escapes repository root", raw)
		}
		for _, seg := range strings.Split(cleaned, "/") {
			if isReservedVCSSegment(seg) {
				return nil, fmt.Errorf("overlay sandbox: leased path %q targets reserved VCS directory %q", raw, seg)
			}
		}

		target := filepath.Join(baseRoot, filepath.FromSlash(cleaned))
		rel, err := filepath.Rel(baseRoot, target)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("overlay sandbox: leased path %q escapes repository root", raw)
		}

		if err := verifyNoSymlinkEscape(baseRoot, realBase, cleaned); err != nil {
			return nil, fmt.Errorf("overlay sandbox: leased path %q: %w", raw, err)
		}

		if _, dup := seen[cleaned]; !dup {
			seen[cleaned] = struct{}{}
			normalized = append(normalized, cleaned)
		}
	}

	sort.Strings(normalized)

	// Collapse nested paths already covered by a leased ancestor directory.
	collapsed := make([]string, 0, len(normalized))
	for _, candidate := range normalized {
		covered := false
		for _, parent := range collapsed {
			if strings.HasPrefix(candidate, parent+"/") {
				parentTarget := filepath.Join(baseRoot, filepath.FromSlash(parent))
				if info, err := os.Lstat(parentTarget); err == nil && !info.IsDir() {
					return nil, fmt.Errorf("overlay sandbox: leased path %q has non-directory leased ancestor %q", candidate, parent)
				}
				covered = true
				break
			}
		}
		if !covered {
			collapsed = append(collapsed, candidate)
		}
	}

	return collapsed, nil
}

func verifyNoSymlinkEscape(baseRoot, realBase, relSlash string) error {
	parts := strings.Split(relSlash, "/")
	cur := baseRoot
	for i, part := range parts {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return fmt.Errorf("lstat %q: %w", part, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return fmt.Errorf("dangling or unreadable symlink %q: %w", part, err)
			}
			rel, err := filepath.Rel(realBase, resolved)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("symlink %q escapes repository root", part)
			}
			if i == len(parts)-1 {
				return fmt.Errorf("symlink not permitted as leased target %q", part)
			}
		}
	}
	return nil
}

func computeKernelOverlayROMasks(baseRoot string, leasedPaths []string) ([]string, error) {
	maskSet := make(map[string]struct{})
	addMask := func(absPath string) {
		maskSet[absPath] = struct{}{}
	}

	// Always mask reserved VCS directories (.graft, .git, .got, .gts) when present.
	for vcsDir := range reservedVCSDirs {
		vcsPath := filepath.Join(baseRoot, vcsDir)
		if _, err := os.Lstat(vcsPath); err == nil {
			addMask(vcsPath)
		}
	}

	if len(leasedPaths) == 0 {
		addMask(baseRoot)
	} else {
		leasedSet := make(map[string]bool, len(leasedPaths))
		ancestorSet := map[string]bool{".": true}

		for _, lp := range leasedPaths {
			leasedSet[lp] = true
			cur := path.Dir(lp)
			for cur != "." && cur != "/" && cur != "" {
				ancestorSet[cur] = true
				cur = path.Dir(cur)
			}
		}

		ancestors := make([]string, 0, len(ancestorSet))
		for dir := range ancestorSet {
			ancestors = append(ancestors, dir)
		}
		sort.Strings(ancestors)

		for _, dir := range ancestors {
			absDir := baseRoot
			if dir != "." {
				absDir = filepath.Join(baseRoot, filepath.FromSlash(dir))
			}
			entries, err := os.ReadDir(absDir)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return nil, err
			}
			for _, entry := range entries {
				childRel := entry.Name()
				if dir != "." {
					childRel = dir + "/" + entry.Name()
				}
				if leasedSet[childRel] || ancestorSet[childRel] {
					continue
				}
				addMask(filepath.Join(baseRoot, filepath.FromSlash(childRel)))
			}
		}
	}

	masks := make([]string, 0, len(maskSet))
	for m := range maskSet {
		masks = append(masks, m)
	}
	sort.Strings(masks)
	return masks, nil
}

// preparePortableUpper binds writable copies of leased directories and leased
// parent directories into upper/ while emitting --ro-bind masks for unleased
// sibling entries. Binding leased parent directories ensures creating new
// leased files, unlink, and atomic temp-file rename work cleanly inside bwrap
// without mutating the shared read-only BaseRootDir.
func preparePortableUpper(baseRoot, upperDir string, leasedPaths []string) ([][2]string, []string, error) {
	if len(leasedPaths) == 0 {
		return nil, nil, nil
	}

	leasedSet := make(map[string]bool, len(leasedPaths))
	ancestorSet := make(map[string]bool)
	mountDirSet := make(map[string]bool)

	for _, lp := range leasedPaths {
		leasedSet[lp] = true
		cur := path.Dir(lp)
		for cur != "." && cur != "/" && cur != "" {
			ancestorSet[cur] = true
			cur = path.Dir(cur)
		}
		ancestorSet["."] = true

		baseTarget := filepath.Join(baseRoot, filepath.FromSlash(lp))
		info, err := os.Lstat(baseTarget)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return nil, nil, fmt.Errorf("symlink not permitted in leased path %s", lp)
			}
			if info.IsDir() {
				mountDirSet[lp] = true
				continue
			}
		} else if !os.IsNotExist(err) {
			return nil, nil, err
		}

		// File (existing or brand-new) or new directory: bind its nearest
		// existing ancestor directory RW and ro-mask all unleased siblings.
		mountDir := nearestExistingAncestorDir(baseRoot, lp)
		mountDirSet[mountDir] = true
	}

	// Collapse nested mount dirs (e.g. if "." or "pkg" is mounted RW, it already
	// covers "pkg/single").
	rawMountDirs := make([]string, 0, len(mountDirSet))
	for dir := range mountDirSet {
		rawMountDirs = append(rawMountDirs, dir)
	}
	sort.Strings(rawMountDirs)

	mountDirs := make([]string, 0, len(rawMountDirs))
	for _, candidate := range rawMountDirs {
		covered := false
		for _, parent := range mountDirs {
			if parent == "." || strings.HasPrefix(candidate, parent+"/") {
				covered = true
				break
			}
		}
		if !covered {
			mountDirs = append(mountDirs, candidate)
		}
	}

	bindMounts := make([][2]string, 0, len(mountDirs))
	roMaskSet := make(map[string]struct{})

	for _, mountRel := range mountDirs {
		baseMount := baseRoot
		upperMount := upperDir
		if mountRel != "." {
			baseMount = filepath.Join(baseRoot, filepath.FromSlash(mountRel))
			upperMount = filepath.Join(upperDir, filepath.FromSlash(mountRel))
		}

		if leasedSet[mountRel] {
			if err := copyDirIntoUpper(baseMount, upperMount); err != nil {
				return nil, nil, err
			}
		} else {
			if err := stageScopedParentDir(baseRoot, upperDir, mountRel, leasedSet, ancestorSet, roMaskSet); err != nil {
				return nil, nil, err
			}
		}
		bindMounts = append(bindMounts, [2]string{upperMount, baseMount})
	}

	// Ensure parent directories exist inside upper/ for any brand-new leased
	// paths whose intermediate directories do not yet exist in BaseRootDir.
	for _, lp := range leasedPaths {
		parentRel := path.Dir(lp)
		if parentRel != "." {
			if err := os.MkdirAll(filepath.Join(upperDir, filepath.FromSlash(parentRel)), 0o755); err != nil {
				return nil, nil, err
			}
		}
	}

	roMasks := make([]string, 0, len(roMaskSet))
	for m := range roMaskSet {
		roMasks = append(roMasks, m)
	}
	sort.Strings(roMasks)
	return bindMounts, roMasks, nil
}

func nearestExistingAncestorDir(baseRoot, relSlash string) string {
	cur := path.Dir(relSlash)
	for cur != "." && cur != "/" && cur != "" {
		abs := filepath.Join(baseRoot, filepath.FromSlash(cur))
		if info, err := os.Lstat(abs); err == nil && info.IsDir() {
			return cur
		}
		cur = path.Dir(cur)
	}
	return "."
}

func stageScopedParentDir(
	baseRoot, upperDir, dirRel string,
	leasedSet, ancestorSet map[string]bool,
	roMaskSet map[string]struct{},
) error {
	baseDir := baseRoot
	upperTargetDir := upperDir
	if dirRel != "." {
		baseDir = filepath.Join(baseRoot, filepath.FromSlash(dirRel))
		upperTargetDir = filepath.Join(upperDir, filepath.FromSlash(dirRel))
	}
	if err := os.MkdirAll(upperTargetDir, 0o755); err != nil {
		return err
	}

	entries, err := os.ReadDir(baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	for _, entry := range entries {
		name := entry.Name()
		childRel := name
		if dirRel != "." {
			childRel = dirRel + "/" + name
		}
		baseChild := filepath.Join(baseRoot, filepath.FromSlash(childRel))
		upperChild := filepath.Join(upperDir, filepath.FromSlash(childRel))

		info, err := os.Lstat(baseChild)
		if err != nil {
			return err
		}

		if leasedSet[childRel] {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("symlink not permitted in leased path %s", childRel)
			}
			if info.IsDir() {
				if err := copyDirIntoUpper(baseChild, upperChild); err != nil {
					return err
				}
			} else {
				if err := copyFileIntoUpper(baseChild, upperChild, info.Mode().Perm()); err != nil {
					return err
				}
			}
			continue
		}

		if ancestorSet[childRel] && info.IsDir() {
			if err := stageScopedParentDir(baseRoot, upperDir, childRel, leasedSet, ancestorSet, roMaskSet); err != nil {
				return err
			}
			continue
		}

		// Unleased sibling entry: create an empty mountpoint stub inside upper/
		// and mask the base entry read-only over it.
		if info.Mode()&os.ModeSymlink != 0 {
			// Skip masking broken symlinks; for valid symlinks, create a stub matching target type.
			statInfo, err := os.Stat(baseChild)
			if err != nil {
				continue
			}
			if statInfo.IsDir() {
				if err := os.MkdirAll(upperChild, 0o755); err != nil {
					return err
				}
			} else {
				if err := os.WriteFile(upperChild, nil, 0o444); err != nil {
					return err
				}
			}
			roMaskSet[baseChild] = struct{}{}
			continue
		}

		if info.IsDir() {
			if err := os.MkdirAll(upperChild, 0o755); err != nil {
				return err
			}
		} else {
			if err := os.WriteFile(upperChild, nil, 0o444); err != nil {
				return err
			}
		}
		roMaskSet[baseChild] = struct{}{}
	}
	return nil
}

func copyDirIntoUpper(srcDir, dstDir string) error {
	return filepath.Walk(srcDir, func(current string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcDir, current)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink not permitted in leased directory: %s", filepath.ToSlash(rel))
		}
		target := filepath.Join(dstDir, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported non-regular file in leased directory: %s", filepath.ToSlash(rel))
		}
		return copyFileIntoUpper(current, target, info.Mode().Perm())
	})
}

func copyFileIntoUpper(srcFile, dstFile string, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dstFile), 0o755); err != nil {
		return err
	}
	in, err := os.Open(srcFile)
	if err != nil {
		return err
	}
	defer in.Close()

	if perm == 0 {
		perm = 0o644
	}
	out, err := os.OpenFile(dstFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func isWithinLeasedPaths(relSlash string, leasedPaths []string) bool {
	for _, lp := range leasedPaths {
		if relSlash == lp || strings.HasPrefix(relSlash, lp+"/") {
			return true
		}
	}
	return false
}

func hashRegularFileSHA256(filePath string) (string, int64, error) {
	info, err := os.Lstat(filePath)
	if err != nil {
		return "", 0, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", 0, fmt.Errorf("refusing to hash symlink %s", filePath)
	}
	if !info.Mode().IsRegular() {
		return "", 0, fmt.Errorf("refusing to hash non-regular file %s", filePath)
	}

	f, err := os.Open(filePath)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}
