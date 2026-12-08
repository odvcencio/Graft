package repo

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/odvcencio/graft/pkg/object"
)

var ErrRefCASMismatch = errors.New("ref compare-and-swap mismatch")
var ErrRefUpdatedButReflogAppendFailed = errors.New("ref updated but reflog append failed")

// RefUpdateReflogError indicates the ref file update succeeded, but appending
// the corresponding reflog entry failed.
type RefUpdateReflogError struct {
	Ref     string
	OldHash object.Hash
	NewHash object.Hash
	Err     error
}

func (e *RefUpdateReflogError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf(
		"update ref %q: %s (old=%s new=%s): %v",
		e.Ref,
		ErrRefUpdatedButReflogAppendFailed,
		e.OldHash,
		e.NewHash,
		e.Err,
	)
}

func (e *RefUpdateReflogError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func (e *RefUpdateReflogError) Is(target error) bool {
	return target == ErrRefUpdatedButReflogAppendFailed
}

const (
	refLockRetryDelay = 5 * time.Millisecond
	refLockWaitLimit  = 2 * time.Second
)

// Init creates a new Graft repository at path. It creates the .graft/ directory
// structure: HEAD, objects/, and refs/heads/. Returns an error if a .graft/
// directory already exists.
func Init(path string) (*Repo, error) {
	graftDir := filepath.Join(path, ".graft")

	// Fail if .graft/ already exists.
	if _, err := os.Stat(graftDir); err == nil {
		return nil, fmt.Errorf("init: repository already exists at %s", graftDir)
	}

	// Create directory structure.
	dirs := []string{
		filepath.Join(graftDir, "objects"),
		filepath.Join(graftDir, "refs", "heads"),
		filepath.Join(graftDir, "logs", "refs", "heads"),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("init: mkdir %s: %w", d, err)
		}
	}

	// Write default HEAD.
	headPath := filepath.Join(graftDir, "HEAD")
	if err := writeFileAtomic(headPath, []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		return nil, fmt.Errorf("init: write HEAD: %w", err)
	}

	r := &Repo{
		RootDir:  path,
		GraftDir: graftDir,
		Store:    object.NewStore(graftDir),
	}
	if err := r.WriteRepositoryConfig(defaultRepositoryConfig(time.Now())); err != nil {
		return nil, fmt.Errorf("init: write repository config: %w", err)
	}
	if err := r.SetHooksTrusted(true); err != nil {
		return nil, fmt.Errorf("init: trust local hooks: %w", err)
	}
	return r, nil
}

// Open searches upward from path for a .graft/ directory (or .graft file for
// linked worktrees, or .graft symlink for module working trees) and opens the
// repository. Returns an error if no .graft entry is found.
func Open(path string) (*Repo, error) {
	// Resolve to absolute path for consistent traversal.
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("open: abs path: %w", err)
	}

	cur := abs
	for {
		graftPath := filepath.Join(cur, ".graft")

		// Use Lstat so we can distinguish symlinks from regular
		// files/directories without following them.
		linfo, lerr := os.Lstat(graftPath)
		if lerr == nil {
			// 1. Real directory — normal repository.
			if linfo.IsDir() {
				return openRepoChecked(&Repo{
					RootDir:  cur,
					GraftDir: graftPath,
					Store:    object.NewStore(graftPath),
				})
			}

			// 2. Symlink — check for module working tree.
			if linfo.Mode()&os.ModeSymlink != 0 {
				target, err := os.Readlink(graftPath)
				if err != nil {
					return nil, fmt.Errorf("open: readlink .graft: %w", err)
				}
				if strings.Contains(target, "/modules/") {
					return openModuleWorktree(cur, graftPath, target)
				}
				// Non-module symlink: follow it and treat as the
				// resolved type (directory or file).
				info, err := os.Stat(graftPath)
				if err != nil {
					return nil, fmt.Errorf("open: stat .graft symlink target: %w", err)
				}
				if info.IsDir() {
					return openRepoChecked(&Repo{
						RootDir:  cur,
						GraftDir: graftPath,
						Store:    object.NewStore(graftPath),
					})
				}
				// Symlink to a file — treat as linked worktree.
				return openLinkedWorktree(cur, graftPath)
			}

			// 3. Regular file — linked worktree (gitdir: line).
			return openLinkedWorktree(cur, graftPath)
		}

		parent := filepath.Dir(cur)
		if parent == cur {
			// Reached filesystem root without finding .graft/.
			return nil, fmt.Errorf("open: not a graft repository (or any parent up to /)")
		}
		cur = parent
	}
}

// openModuleWorktree opens a Repo configured for bidirectional development
// inside a module working tree. The .graft entry is a symlink whose target
// contains "/modules/", indicating it points to a per-module metadata
// directory under the parent repo's .graft/.
func openModuleWorktree(rootDir, symlinkPath, target string) (*Repo, error) {
	// The symlink is relative to the directory containing it.
	moduleDir := filepath.Dir(symlinkPath)
	metaDir := filepath.Join(moduleDir, target)
	metaDir = filepath.Clean(metaDir)

	// Derive the parent repo's .graft/ directory by stripping the
	// /modules/<name> suffix from the metadata dir path.
	// metaDir looks like: /path/to/repo/.graft/modules/mylib
	idx := strings.LastIndex(metaDir, string(filepath.Separator)+"modules"+string(filepath.Separator))
	if idx == -1 {
		return nil, fmt.Errorf("open: module metadata dir %q does not contain /modules/", metaDir)
	}
	parentGraftDir := metaDir[:idx]

	return openRepoChecked(&Repo{
		RootDir:   rootDir,
		GraftDir:  metaDir,
		CommonDir: parentGraftDir,
		Store:     object.NewStore(parentGraftDir),
	})
}

// openLinkedWorktree opens a Repo from a linked worktree where .graft is a
// file containing "gitdir: <path-to-worktree-metadata>".
func openLinkedWorktree(rootDir, graftFile string) (*Repo, error) {
	data, err := os.ReadFile(graftFile)
	if err != nil {
		return nil, fmt.Errorf("open: read .graft file: %w", err)
	}
	content := strings.TrimSpace(string(data))
	if !strings.HasPrefix(content, "gitdir: ") {
		return nil, fmt.Errorf("open: invalid .graft file (expected 'gitdir: <path>')")
	}
	wtGraftDir := strings.TrimPrefix(content, "gitdir: ")

	// Read commondir from the worktree metadata directory.
	commondirData, err := os.ReadFile(filepath.Join(wtGraftDir, "commondir"))
	if err != nil {
		return nil, fmt.Errorf("open: read commondir: %w", err)
	}
	commonRel := strings.TrimSpace(string(commondirData))
	commonDir := filepath.Join(wtGraftDir, commonRel)
	// Clean the path to resolve any ".." segments.
	commonDir = filepath.Clean(commonDir)

	return openRepoChecked(&Repo{
		RootDir:   rootDir,
		GraftDir:  wtGraftDir,
		CommonDir: commonDir,
		Store:     object.NewStore(commonDir),
	})
}

func openRepoChecked(r *Repo) (*Repo, error) {
	if err := r.CheckRepositoryFormat(); err != nil {
		return nil, fmt.Errorf("open: %w", err)
	}
	return r, nil
}

// writeHeadAtomic atomically writes the HEAD file using temp+fsync+rename.
func (r *Repo) writeHeadAtomic(content string) error {
	return writeFileAtomic(filepath.Join(r.GraftDir, "HEAD"), []byte(content), 0o644)
}

// setHeadSymbolic atomically sets HEAD to a symbolic ref.
func (r *Repo) setHeadSymbolic(refName string) error {
	return r.writeHeadAtomic("ref: " + refName + "\n")
}

// SetHeadSymbolic atomically sets HEAD to a symbolic ref (public API).
func (r *Repo) SetHeadSymbolic(refName string) error {
	return r.setHeadSymbolic(refName)
}

// setHeadDetached atomically sets HEAD to a detached commit hash.
func (r *Repo) setHeadDetached(hash object.Hash) error {
	return r.writeHeadAtomic(string(hash) + "\n")
}

// Head reads .graft/HEAD. If the content starts with "ref: ", it returns the
// ref path (e.g., "refs/heads/main"). Otherwise it returns the raw content
// as a detached hash string.
func (r *Repo) Head() (string, error) {
	data, err := os.ReadFile(filepath.Join(r.GraftDir, "HEAD"))
	if err != nil {
		return "", fmt.Errorf("head: %w", err)
	}
	content := strings.TrimRight(string(data), "\n")

	if strings.HasPrefix(content, "ref: ") {
		return strings.TrimPrefix(content, "ref: "), nil
	}
	return content, nil
}

// ResolveRef resolves a ref name to an object hash.
//
// Resolution order:
//  1. If name is "HEAD", read HEAD. If HEAD is symbolic, resolve the target ref.
//  2. If name starts with "refs/", read .graft/<name>.
//  3. Otherwise, try "refs/heads/<name>".
func (r *Repo) ResolveRef(name string) (object.Hash, error) {
	if name == "HEAD" {
		head, err := r.Head()
		if err != nil {
			return "", err
		}
		// If Head returned a ref path, resolve it recursively.
		if strings.HasPrefix(head, "refs/") {
			return r.ResolveRef(head)
		}
		// Detached HEAD: the value is a hash.
		if err := object.ValidateHash(head); err != nil {
			return "", fmt.Errorf("ref %q: %w", "HEAD", err)
		}
		return object.Hash(head), nil
	}

	// Normalize and validate the ref name BEFORE touching the filesystem, and
	// read strictly through an opened metadata root so symlinks cannot escape.
	fullName, err := normalizeRefName(name)
	if err != nil {
		return "", fmt.Errorf("resolve ref %q: %w", name, err)
	}
	baseDir := r.refsBaseDir()
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return "", fmt.Errorf("resolve ref %q: %w", name, err)
	}
	defer root.Close()

	osRel := filepath.FromSlash(fullName)
	info, err := root.Lstat(osRel)
	if err != nil {
		return "", fmt.Errorf("resolve ref %q: %w", name, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("resolve ref %q: not a regular file", name)
	}
	data, err := root.ReadFile(osRel)
	if err != nil {
		return "", fmt.Errorf("resolve ref %q: %w", name, err)
	}
	hashStr := strings.TrimRight(string(data), "\r\n")
	if err := object.ValidateHash(hashStr); err != nil {
		return "", fmt.Errorf("ref %q: invalid object hash", name)
	}
	return object.Hash(hashStr), nil
}

// UpdateRef writes a hash to the named ref file under .graft/. Parent
// directories are created as needed.
func (r *Repo) UpdateRef(name string, h object.Hash) error {
	return r.UpdateRefCAS(name, h)
}

// UpdateRefCAS writes a hash to the named ref file under .graft/ using
// lockfile + rename atomic semantics. If expectedOld is provided, the
// update only succeeds when the current ref hash matches it.
//
// Reflog append happens after the ref rename; if reflog append fails, the ref
// update remains committed and a RefUpdateReflogError is returned.
func (r *Repo) UpdateRefCAS(name string, h object.Hash, expectedOld ...object.Hash) error {
	if len(expectedOld) > 1 {
		return fmt.Errorf("update ref %q: expected at most one old hash", name)
	}
	hasExpectedOld := len(expectedOld) == 1
	wantOldHash := object.Hash("")
	if hasExpectedOld {
		wantOldHash = expectedOld[0]
	}

	// For HEAD, use GraftDir (worktree-specific). For all other refs, use
	// refsBaseDir (shared in linked worktrees).
	baseDir := r.refsBaseDir()
	if name == "HEAD" {
		baseDir = r.GraftDir
	}
	refPath, err := resolveSafeRefPath(baseDir, name)
	if err != nil {
		return fmt.Errorf("update ref %q: %w", name, err)
	}
	refRoot, err := os.OpenRoot(baseDir)
	if err != nil {
		return fmt.Errorf("update ref %q: open root: %w", name, err)
	}
	defer refRoot.Close()

	osRel := filepath.FromSlash(name)
	if relDir := filepath.Dir(osRel); relDir != "." && relDir != "" {
		if err := refRoot.MkdirAll(relDir, 0o755); err != nil {
			return fmt.Errorf("update ref %q: mkdir: %w", name, err)
		}
	}

	lockRel := osRel + ".lock"
	lockFile, err := acquireRefLockRoot(refRoot, lockRel)
	if err != nil {
		return fmt.Errorf("update ref %q: lock: %w", name, err)
	}
	cleanupLock := true
	defer func() {
		if lockFile != nil {
			_ = lockFile.Close()
		}
		if cleanupLock {
			_ = refRoot.Remove(lockRel)
		}
	}()

	oldHash, err := readRefHashRoot(refRoot, osRel)
	if err != nil {
		return fmt.Errorf("update ref %q: read old hash: %w", name, err)
	}
	if hasExpectedOld && oldHash != wantOldHash {
		return fmt.Errorf(
			"update ref %q: %w (expected %s, found %s)",
			name,
			ErrRefCASMismatch,
			wantOldHash,
			oldHash,
		)
	}

	if _, err := lockFile.WriteString(string(h) + "\n"); err != nil {
		return fmt.Errorf("update ref %q: write: %w", name, err)
	}
	if err := lockFile.Sync(); err != nil {
		return fmt.Errorf("update ref %q: sync: %w", name, err)
	}
	if err := lockFile.Close(); err != nil {
		lockFile = nil
		return fmt.Errorf("update ref %q: close: %w", name, err)
	}
	lockFile = nil

	if err := refRoot.Rename(lockRel, osRel); err != nil {
		return fmt.Errorf("update ref %q: rename: %w", name, err)
	}
	if err := fsyncParentDir(refPath); err != nil {
		return fmt.Errorf("update ref %q: sync parent: %w", name, err)
	}
	cleanupLock = false
	r.InvalidateMergeBaseCache()

	if err := r.appendReflogAutoEntities(name, oldHash, h, "update"); err != nil {
		return &RefUpdateReflogError{
			Ref:     name,
			OldHash: oldHash,
			NewHash: h,
			Err:     err,
		}
	}

	return nil
}

// DeleteRefCAS removes a ref atomically, only if its current value matches expectedOld.
// Follows the same lock pattern as UpdateRefCAS: acquireRefLock on lockPath,
// readRefHash under lock, remove ref file, then clean up lock.
func (r *Repo) DeleteRefCAS(name string, expectedOld object.Hash) error {
	baseDir := r.refsBaseDir()
	refPath, err := resolveSafeRefPath(baseDir, name)
	if err != nil {
		return fmt.Errorf("delete ref %q: %w", name, err)
	}
	refRoot, err := os.OpenRoot(baseDir)
	if err != nil {
		return fmt.Errorf("delete ref %q: open root: %w", name, err)
	}
	defer refRoot.Close()

	osRel := filepath.FromSlash(name)
	lockRel := osRel + ".lock"

	lockFile, err := acquireRefLockRoot(refRoot, lockRel)
	if err != nil {
		return fmt.Errorf("delete ref %q: lock: %w", name, err)
	}
	defer func() {
		if lockFile != nil {
			_ = lockFile.Close()
		}
		_ = refRoot.Remove(lockRel)
	}()

	// Read under lock — authoritative check
	oldHash, err := readRefHashRoot(refRoot, osRel)
	if err != nil {
		return fmt.Errorf("delete ref %q: read: %w", name, err)
	}
	if oldHash == "" {
		return fmt.Errorf("delete ref %q: not found", name)
	}
	if oldHash != expectedOld {
		return fmt.Errorf(
			"delete ref %q: %w (expected %s, found %s)",
			name, ErrRefCASMismatch, expectedOld, oldHash,
		)
	}

	if err := refRoot.Remove(osRel); err != nil {
		return fmt.Errorf("delete ref %q: remove: %w", name, err)
	}
	if err := fsyncParentDir(refPath); err != nil {
		return fmt.Errorf("delete ref %q: sync parent: %w", name, err)
	}

	_ = lockFile.Close()
	lockFile = nil

	// Clean up empty parent directories up to refs/ strictly inside refRoot.
	relDir := filepath.Dir(osRel)
	for relDir != "refs" && relDir != "." && relDir != "" {
		if err := refRoot.Remove(relDir); err != nil {
			break
		}
		relDir = filepath.Dir(relDir)
	}

	return nil
}

func acquireRefLockRoot(root *os.Root, lockRel string) (*os.File, error) {
	deadline := time.Now().Add(refLockWaitLimit)
	for {
		f, err := root.OpenFile(lockRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			return f, nil
		}
		if os.IsExist(err) {
			if info, statErr := root.Lstat(lockRel); statErr == nil {
				if time.Since(info.ModTime()) > 5*time.Minute {
					_ = root.Remove(lockRel)
					continue
				}
			}
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("timeout waiting for lock %q (may be stale — remove manually if no graft process is running)", lockRel)
			}
			time.Sleep(refLockRetryDelay)
			continue
		}
		return nil, err
	}
}

func readRefHashRoot(root *os.Root, refRel string) (object.Hash, error) {
	info, err := root.Lstat(refRel)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("ref file %q is not a regular file", refRel)
	}
	data, err := root.ReadFile(refRel)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	hashStr := strings.TrimSpace(string(data))
	if hashStr == "" {
		return "", nil
	}
	if err := object.ValidateHash(hashStr); err != nil {
		return "", fmt.Errorf("ref file %q: invalid object hash", refRel)
	}
	return object.Hash(hashStr), nil
}

func acquireRefLock(lockPath string) (*os.File, error) {
	deadline := time.Now().Add(refLockWaitLimit)
	for {
		f, err := os.OpenFile(lockPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			return f, nil
		}
		if os.IsExist(err) {
			// Check for stale lock: if the lock file is older than 5 minutes,
			// it was likely left by a crashed process. Remove it and retry.
			if info, statErr := os.Stat(lockPath); statErr == nil {
				if time.Since(info.ModTime()) > 5*time.Minute {
					os.Remove(lockPath)
					continue
				}
			}
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("timeout waiting for lock %q (may be stale — remove manually if no graft process is running)", lockPath)
			}
			time.Sleep(refLockRetryDelay)
			continue
		}
		return nil, err
	}
}

func readRefHash(refPath string) (object.Hash, error) {
	data, err := os.ReadFile(refPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	hashStr := strings.TrimSpace(string(data))
	if hashStr == "" {
		return "", nil
	}
	if err := object.ValidateHash(hashStr); err != nil {
		return "", fmt.Errorf("ref file %q: %w", refPath, err)
	}
	return object.Hash(hashStr), nil
}
