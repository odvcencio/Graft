package coordd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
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

	placeholders map[string]bool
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
	out, err := exec.CommandContext(ctx, "bwrap", "--help").CombinedOutput()
	if err != nil {
		return false
	}
	help := string(out)
	return strings.Contains(help, "--overlay-src") && strings.Contains(help, "--overlay ")
}

// PrepareOverlaySandbox provisions per-agent upper/, work/, and merged/
// directories under spec.StateRoot, validates spec.LeasedPaths against path
// traversal, and builds deterministic bwrap arguments for either kernel
// overlayfs or the portable scoped-RW bind-mount fallback.
func PrepareOverlaySandbox(spec OverlaySandboxSpec) (*PreparedOverlaySandbox, error) {
	baseRoot, err := validateBaseRootDir(spec.BaseRootDir)
	if err != nil {
		return nil, err
	}
	agentID, err := validateSandboxAgentID(spec.AgentID)
	if err != nil {
		return nil, err
	}

	stateRoot := strings.TrimSpace(spec.StateRoot)
	if stateRoot == "" {
		stateRoot = filepath.Join(baseRoot, ".graft", "coordd", "sandboxes")
	}
	stateRoot, err = filepath.Abs(filepath.Clean(stateRoot))
	if err != nil {
		return nil, fmt.Errorf("overlay sandbox: resolve state root: %w", err)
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
		bindMounts   [][2]string
		roMasks      []string
		placeholders map[string]bool
	)

	if mode == OverlayModeKernel {
		roMasks, err = computeKernelOverlayROMasks(baseRoot, leasedPaths)
		if err != nil {
			_ = os.RemoveAll(agentDir)
			return nil, fmt.Errorf("overlay sandbox: compute read-only masks: %w", err)
		}
	} else {
		bindMounts, placeholders, err = preparePortableUpper(baseRoot, upperDir, leasedPaths)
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
		placeholders:   placeholders,
	}, nil
}

// SyncBackDiff inspects the agent's upper/ directory relative to BaseRootDir
// and returns only mutated (added, modified, or deleted) files within
// LeasedPaths. It never mutates BaseRootDir.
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
					if baseHash, _, err := hashFileSHA256(basePath); err == nil {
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
					if baseHash, _, err := hashFileSHA256(basePath); err == nil {
						diffsByPath[targetRel] = OverlayFileDiff{
							Path:     targetRel,
							Kind:     OverlayChangeDeleted,
							BaseHash: baseHash,
						}
					}
				}
				return nil
			}

			if info.IsDir() {
				return nil
			}
			if !isWithinLeasedPaths(rel, s.LeasedPaths) {
				return nil
			}

			upperHash, size, err := hashFileSHA256(current)
			if err != nil {
				return fmt.Errorf("hash upper file %s: %w", rel, err)
			}

			basePath := filepath.Join(s.BaseRootDir, filepath.FromSlash(rel))
			baseInfo, err := os.Lstat(basePath)
			if os.IsNotExist(err) {
				if s.placeholders[rel] && size == 0 {
					return nil
				}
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
			if baseInfo.IsDir() {
				return nil
			}

			baseHash, _, err := hashFileSHA256(basePath)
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
			if err != nil {
				continue
			}
			if !baseInfo.IsDir() {
				if _, seen := diffsByPath[lp]; seen {
					continue
				}
				upperTarget := filepath.Join(s.UpperDir, filepath.FromSlash(lp))
				if _, err := os.Lstat(upperTarget); os.IsNotExist(err) {
					baseHash, _, err := hashFileSHA256(baseTarget)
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
				if walkErr != nil || info.IsDir() {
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
					baseHash, _, err := hashFileSHA256(current)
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
	rel, err := filepath.Rel(s.StateRoot, s.AgentDir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.Contains(rel, string(filepath.Separator)) {
		return fmt.Errorf("overlay sandbox: refusing cleanup outside state root: %s", s.AgentDir)
	}
	return os.RemoveAll(s.AgentDir)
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
		}

		cleaned := path.Clean(slash)
		if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
			return nil, fmt.Errorf("overlay sandbox: leased path %q escapes repository root", raw)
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
	for _, part := range parts {
		cur = filepath.Join(cur, part)
		if _, err := os.Lstat(cur); os.IsNotExist(err) {
			break
		}
		resolved, err := filepath.EvalSymlinks(cur)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(realBase, resolved)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("symlink escapes repository root")
		}
	}
	return nil
}

func computeKernelOverlayROMasks(baseRoot string, leasedPaths []string) ([]string, error) {
	if len(leasedPaths) == 0 {
		return []string{baseRoot}, nil
	}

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

	var masks []string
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
			masks = append(masks, filepath.Join(baseRoot, filepath.FromSlash(childRel)))
		}
	}

	sort.Strings(masks)
	return masks, nil
}

func preparePortableUpper(baseRoot, upperDir string, leasedPaths []string) ([][2]string, map[string]bool, error) {
	bindMounts := make([][2]string, 0, len(leasedPaths))
	placeholders := make(map[string]bool)

	for _, rel := range leasedPaths {
		basePath := filepath.Join(baseRoot, filepath.FromSlash(rel))
		upperPath := filepath.Join(upperDir, filepath.FromSlash(rel))

		info, err := os.Lstat(basePath)
		if os.IsNotExist(err) {
			if err := os.MkdirAll(filepath.Dir(upperPath), 0o755); err != nil {
				return nil, nil, err
			}
			if err := os.WriteFile(upperPath, nil, 0o644); err != nil {
				return nil, nil, err
			}
			placeholders[rel] = true
			bindMounts = append(bindMounts, [2]string{upperPath, basePath})
			continue
		}
		if err != nil {
			return nil, nil, err
		}

		if info.IsDir() {
			if err := copyDirIntoUpper(basePath, upperPath); err != nil {
				return nil, nil, err
			}
		} else {
			if err := copyFileIntoUpper(basePath, upperPath, info.Mode().Perm()); err != nil {
				return nil, nil, err
			}
		}
		bindMounts = append(bindMounts, [2]string{upperPath, basePath})
	}

	return bindMounts, placeholders, nil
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
		target := filepath.Join(dstDir, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(current)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			return os.Symlink(linkTarget, target)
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

func hashFileSHA256(filePath string) (string, int64, error) {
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
