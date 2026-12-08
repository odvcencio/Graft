package repo

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/odvcencio/graft/pkg/object"
)

// ModuleSync reads .graftmodules and .graftmodules.lock, then materializes
// each locked module's working tree at the path declared in .graftmodules.
// Modules that appear in the config but have no lock entry are silently
// skipped. If neither file exists, ModuleSync returns nil.
func (r *Repo) ModuleSync() error {
	entries, err := r.ReadGraftModulesFile()
	if err != nil {
		return fmt.Errorf("module sync: %w", err)
	}
	if len(entries) == 0 {
		return nil
	}

	lock, err := r.ReadModuleLock()
	if err != nil {
		return fmt.Errorf("module sync: %w", err)
	}
	if lock == nil {
		// No lock file at all — nothing to sync.
		return nil
	}

	for _, entry := range entries {
		le, ok := lock.Modules[entry.Name]
		if !ok {
			// Module declared but not yet locked — skip silently.
			continue
		}
		if err := r.syncModule(entry, le); err != nil {
			return fmt.Errorf("module sync: %s: %w", entry.Name, err)
		}
	}
	return nil
}

// syncModule materializes a single module's working tree from its locked
// commit.
//
//  1. Read the commit object to obtain the tree hash.
//  2. Flatten the tree into a list of file entries.
//  3. Clean the existing module directory (preserving a .graft symlink).
//  4. Create the module directory and write all files from the tree.
//  5. Create a .graft symlink pointing to the module metadata directory.
//  6. Write a HEAD file inside the metadata directory with the commit hash.
func (r *Repo) syncModule(entry ModuleEntry, lockEntry ModuleLockEntry) error {
	if err := validateModuleEntry(&entry); err != nil {
		return fmt.Errorf("invalid module entry: %w", err)
	}

	commit, err := r.Store.ReadCommit(lockEntry.Commit)
	if err != nil {
		return fmt.Errorf("read commit %s: %w", lockEntry.Commit, err)
	}

	files, err := r.FlattenTree(commit.TreeHash)
	if err != nil {
		return fmt.Errorf("flatten tree: %w", err)
	}

	// Confine module target path strictly within the repository working tree.
	moduleDir, err := r.safeWorktreePath(entry.Path)
	if err != nil {
		return fmt.Errorf("unsafe module path %q: %w", entry.Path, err)
	}
	if err := ensureSafeParentDir(r.RootDir, moduleDir); err != nil {
		return fmt.Errorf("unsafe module parent %q: %w", entry.Path, err)
	}
	metaDir := r.ModuleMetadataDir(entry.Name)
	absMetaDir, err := filepath.Abs(metaDir)
	if err != nil {
		return fmt.Errorf("resolve metadata dir: %w", err)
	}

	if info, statErr := os.Lstat(moduleDir); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("module path %q exists and is not a regular directory", entry.Path)
		}
		if err := verifyAndCleanModuleDir(moduleDir, absMetaDir); err != nil {
			return fmt.Errorf("clean module dir: %w", err)
		}
	} else if !os.IsNotExist(statErr) {
		return fmt.Errorf("stat module dir: %w", statErr)
	} else {
		root, err := os.OpenRoot(r.RootDir)
		if err != nil {
			return fmt.Errorf("open repo root: %w", err)
		}
		mkErr := root.MkdirAll(filepath.FromSlash(entry.Path), 0o755)
		root.Close()
		if mkErr != nil {
			return fmt.Errorf("mkdir module dir: %w", mkErr)
		}
	}

	// Write all files from the tree using root-confined safe writes.
	for _, f := range files {
		blob, err := r.Store.ReadBlob(f.BlobHash)
		if err != nil {
			return fmt.Errorf("read blob for %q: %w", f.Path, err)
		}

		if err := writeWorktreeFileSafe(moduleDir, f.Path, blob.Data, filePermFromMode(f.Mode)); err != nil {
			return fmt.Errorf("write %q: %w", f.Path, err)
		}
	}

	// Create .graft symlink pointing to module metadata dir.
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		return fmt.Errorf("mkdir metadata dir: %w", err)
	}

	symlinkPath := filepath.Join(moduleDir, ".graft")
	// Remove any existing symlink (verifyAndCleanModuleDir preserves it, but we
	// recreate to ensure correctness).
	_ = os.Remove(symlinkPath)

	// Compute a relative path from the module directory to the metadata dir.
	relPath, err := filepath.Rel(moduleDir, metaDir)
	if err != nil {
		return fmt.Errorf("compute relative path: %w", err)
	}
	if err := os.Symlink(relPath, symlinkPath); err != nil {
		return fmt.Errorf("create .graft symlink: %w", err)
	}

	// Write HEAD file inside the metadata directory.
	headPath := filepath.Join(metaDir, "HEAD")
	if err := os.WriteFile(headPath, []byte(string(lockEntry.Commit)+"\n"), 0o644); err != nil {
		return fmt.Errorf("write module HEAD: %w", err)
	}

	return nil
}

// cleanModuleDir removes all contents of dir except the .graft symlink using
// root-confined operations. If the directory does not exist, it returns nil.
func cleanModuleDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, e := range entries {
		if e.Name() == ".graft" {
			continue
		}
		if err := root.RemoveAll(e.Name()); err != nil {
			return fmt.Errorf("remove %q: %w", e.Name(), err)
		}
	}
	return nil
}

// verifyAndCleanModuleDir removes all contents of dir except the .graft symlink.
// If dir is non-empty, it requires reciprocal ownership via a .graft symlink
// pointing to expectedMetaDir so module sync cannot wipe unrelated directories.
func verifyAndCleanModuleDir(dir, expectedMetaDir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if len(entries) == 0 {
		return nil
	}

	markerPath := filepath.Join(dir, ".graft")
	target, err := os.Readlink(markerPath)
	if err != nil {
		return fmt.Errorf("refusing to clean non-empty directory %q without .graft module marker", dir)
	}
	resolvedTarget := target
	if !filepath.IsAbs(resolvedTarget) {
		resolvedTarget = filepath.Join(dir, resolvedTarget)
	}
	absTarget, err := filepath.Abs(resolvedTarget)
	if err != nil || filepath.Clean(absTarget) != filepath.Clean(expectedMetaDir) {
		return fmt.Errorf("refusing to clean %q: .graft marker %q does not match expected metadata %q", dir, absTarget, expectedMetaDir)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()

	for _, e := range entries {
		if e.Name() == ".graft" {
			continue
		}
		if err := root.RemoveAll(e.Name()); err != nil {
			return fmt.Errorf("remove %q: %w", e.Name(), err)
		}
	}
	return nil
}

// ModuleSyncForCheckout performs an optimized module sync that only updates
// modules whose lock entries have changed between oldLock and newLock.
// If oldLock is nil, all modules in newLock are synced. If newLock is nil,
// no modules are synced (existing module dirs are left as-is).
func (r *Repo) ModuleSyncForCheckout(oldLock, newLock *ModuleLock) error {
	if newLock == nil || len(newLock.Modules) == 0 {
		return nil
	}

	entries, err := r.ReadGraftModulesFile()
	if err != nil {
		return fmt.Errorf("module sync for checkout: %w", err)
	}
	if len(entries) == 0 {
		return nil
	}

	// Build a lookup from module name to config entry.
	entryMap := make(map[string]ModuleEntry, len(entries))
	for _, e := range entries {
		entryMap[e.Name] = e
	}

	for name, newLE := range newLock.Modules {
		entry, ok := entryMap[name]
		if !ok {
			// Module in lock but not in config — skip.
			continue
		}

		// Check if this module actually changed.
		if oldLock != nil {
			if oldLE, exists := oldLock.Modules[name]; exists {
				if oldLE.Commit == newLE.Commit {
					continue // unchanged, skip
				}
			}
		}

		if err := r.syncModule(entry, newLE); err != nil {
			return fmt.Errorf("module sync for checkout: %s: %w", name, err)
		}
	}

	// Remove modules that were in the old lock but not in the new lock.
	if oldLock != nil {
		for name := range oldLock.Modules {
			if _, stillPresent := newLock.Modules[name]; stillPresent {
				continue
			}
			entry, ok := entryMap[name]
			if !ok {
				continue
			}
			moduleDir := filepath.Join(r.RootDir, filepath.FromSlash(entry.Path))
			if err := os.RemoveAll(moduleDir); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("module sync for checkout: remove %s: %w", name, err)
			}
		}
	}

	return nil
}

// moduleHEADPath returns the path to the HEAD file inside a module's
// metadata directory. This is a convenience for reading/writing the
// currently checked-out commit of a module.
func (r *Repo) moduleHEADPath(name string) string {
	return filepath.Join(r.ModuleMetadataDir(name), "HEAD")
}

// ReadModuleHEAD reads the commit hash stored in a module's HEAD file.
// Returns an empty hash and nil error if the file does not exist.
func (r *Repo) ReadModuleHEAD(name string) (object.Hash, error) {
	data, err := os.ReadFile(r.moduleHEADPath(name))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", fmt.Errorf("read module HEAD for %q: %w", name, err)
	}
	return object.Hash(strings.TrimSpace(string(data))), nil
}
