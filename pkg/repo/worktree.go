package repo

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/odvcencio/graft/pkg/object"
)

// writeWorktreeFileAtomic atomically writes a file in the given directory.
func writeWorktreeFileAtomic(dir, name, content string) error {
	if err := writeFileAtomic(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	return nil
}

// WorktreeInfo describes a single worktree (main or linked).
type WorktreeInfo struct {
	Name   string      // worktree name (directory name under .graft/worktrees/)
	Path   string      // absolute path to the worktree working directory
	Branch string      // branch checked out (e.g., "feature") or empty if detached
	Head   object.Hash // current HEAD hash
}

// IsLinkedWorktree returns true if this Repo was opened from a linked
// worktree, i.e. the .graft entry at the working directory root is a file
// rather than a directory.
func (r *Repo) IsLinkedWorktree() bool {
	return r.CommonDir != ""
}

// WorktreeAdd creates a linked worktree at path, checked out on the given
// branch. It returns a *Repo pointing at the new worktree.
func (r *Repo) WorktreeAdd(path, branch string) (*Repo, error) {
	var wtRepo *Repo
	err := r.withRepositoryLock("worktree-add", func() error {
		var addErr error
		wtRepo, addErr = r.worktreeAdd(path, branch)
		return addErr
	})
	return wtRepo, err
}

func (r *Repo) worktreeAdd(path, branch string) (wtRepo *Repo, err error) {
	// Cannot nest: linked worktrees cannot create further worktrees.
	if r.IsLinkedWorktree() {
		return nil, fmt.Errorf("worktree add: cannot add a worktree from a linked worktree")
	}

	// Resolve branch to a commit hash.
	branchHash, err := r.ResolveRef("refs/heads/" + branch)
	if err != nil {
		return nil, fmt.Errorf("worktree add: resolve branch %q: %w", branch, err)
	}

	// Make path absolute.
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("worktree add: abs path: %w", err)
	}

	// Derive name from the last segment of path.
	name := filepath.Base(absPath)

	// Check that worktree metadata dir doesn't already exist.
	wtMetaDir := filepath.Join(r.GraftDir, "worktrees", name)
	if _, err := os.Stat(wtMetaDir); err == nil {
		return nil, fmt.Errorf("worktree add: worktree %q already exists", name)
	}

	tx, err := r.BeginTransaction("worktree-add")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = tx.MarkNeedsRepair(err.Error())
		}
	}()
	if err := tx.AddFiles([]string{
		filepath.ToSlash(filepath.Join(".graft", "worktrees", name)),
		"worktree:" + filepath.ToSlash(absPath),
	}); err != nil {
		return nil, err
	}
	if err := tx.Prepare(); err != nil {
		return nil, err
	}

	// Require a fresh or empty destination directory so worktree add never
	// overwrites unrelated user files.
	if existingInfo, statErr := os.Lstat(absPath); statErr == nil {
		if existingInfo.Mode()&os.ModeSymlink != 0 || !existingInfo.IsDir() {
			return nil, fmt.Errorf("worktree add: destination %q already exists and is not an empty directory", absPath)
		}
		existingEntries, readErr := os.ReadDir(absPath)
		if readErr != nil {
			return nil, fmt.Errorf("worktree add: read destination %q: %w", absPath, readErr)
		}
		if len(existingEntries) > 0 {
			return nil, fmt.Errorf("worktree add: destination %q is not empty", absPath)
		}
	} else if !os.IsNotExist(statErr) {
		return nil, fmt.Errorf("worktree add: stat %q: %w", absPath, statErr)
	}

	// Create the worktree working directory.
	if err := os.MkdirAll(absPath, 0o755); err != nil {
		return nil, fmt.Errorf("worktree add: mkdir %q: %w", absPath, err)
	}

	// Create .graft/worktrees/<name>/ in the main repo.
	if err := os.MkdirAll(wtMetaDir, 0o755); err != nil {
		return nil, fmt.Errorf("worktree add: mkdir metadata: %w", err)
	}

	// Write HEAD for the worktree (symbolic ref to the branch).
	headContent := "ref: refs/heads/" + branch + "\n"
	if err := writeWorktreeFileAtomic(wtMetaDir, "HEAD", headContent); err != nil {
		return nil, fmt.Errorf("worktree add: write HEAD: %w", err)
	}

	// Write commondir: relative path from wtMetaDir back to main .graft/.
	commonRel, err := filepath.Rel(wtMetaDir, r.GraftDir)
	if err != nil {
		return nil, fmt.Errorf("worktree add: compute commondir: %w", err)
	}
	if err := writeWorktreeFileAtomic(wtMetaDir, "commondir", commonRel+"\n"); err != nil {
		return nil, fmt.Errorf("worktree add: write commondir: %w", err)
	}

	// Write path file: absolute path to the worktree working directory (for listing/removal).
	if err := writeWorktreeFileAtomic(wtMetaDir, "path", absPath+"\n"); err != nil {
		return nil, fmt.Errorf("worktree add: write path: %w", err)
	}

	// Write a .graft FILE (not directory) in the worktree path.
	graftFileContent := "gitdir: " + wtMetaDir + "\n"
	if err := writeFileAtomic(filepath.Join(absPath, ".graft"), []byte(graftFileContent), 0o644); err != nil {
		return nil, fmt.Errorf("worktree add: write .graft file: %w", err)
	}

	// Build the worktree Repo for writing files and staging.
	wtRepo = &Repo{
		RootDir:   absPath,
		GraftDir:  wtMetaDir,
		CommonDir: r.GraftDir,
		Store:     object.NewStore(r.GraftDir),
	}

	// Read the commit and flatten its tree into the worktree directory.
	commit, err := wtRepo.Store.ReadCommit(branchHash)
	if err != nil {
		return nil, fmt.Errorf("worktree add: read commit %s: %w", branchHash, err)
	}

	files, err := wtRepo.FlattenTree(commit.TreeHash)
	if err != nil {
		return nil, fmt.Errorf("worktree add: flatten tree: %w", err)
	}

	// Write files to the worktree working directory using root-confined safe writes.
	for _, f := range files {
		blob, err := wtRepo.Store.ReadBlob(f.BlobHash)
		if err != nil {
			return nil, fmt.Errorf("worktree add: read blob for %q: %w", f.Path, err)
		}
		if err := writeWorktreeFileSafe(absPath, f.Path, blob.Data, filePermFromMode(f.Mode)); err != nil {
			return nil, fmt.Errorf("worktree add: write %q: %w", f.Path, err)
		}
	}

	// Build staging index for the worktree.
	stg := &Staging{Entries: make(map[string]*StagingEntry, len(files))}
	for _, f := range files {
		absFilePath := filepath.Join(absPath, filepath.FromSlash(f.Path))
		info, err := os.Stat(absFilePath)
		if err != nil {
			return nil, fmt.Errorf("worktree add: stat %q: %w", f.Path, err)
		}
		entry := &StagingEntry{
			Path:           f.Path,
			BlobHash:       f.BlobHash,
			EntityListHash: f.EntityListHash,
		}
		setStagingEntryStat(entry, info, normalizeFileMode(f.Mode))
		stg.Entries[f.Path] = entry
	}
	if err := wtRepo.WriteStaging(stg); err != nil {
		return nil, fmt.Errorf("worktree add: write staging: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return wtRepo, nil
}

// WorktreeList returns information about all worktrees. The main worktree
// is always first, followed by any linked worktrees sorted by name.
func (r *Repo) WorktreeList() ([]WorktreeInfo, error) {
	// Determine the main repo's GraftDir and RootDir.
	mainGraftDir := r.GraftDir
	mainRootDir := r.RootDir
	if r.IsLinkedWorktree() {
		mainGraftDir = r.CommonDir
		mainRootDir = filepath.Dir(mainGraftDir)
	}

	var infos []WorktreeInfo

	// Main worktree entry.
	mainInfo := WorktreeInfo{
		Name: filepath.Base(mainRootDir),
		Path: mainRootDir,
	}
	// Read main HEAD.
	mainHeadData, err := os.ReadFile(filepath.Join(mainGraftDir, "HEAD"))
	if err == nil {
		headStr := strings.TrimRight(string(mainHeadData), "\n")
		if strings.HasPrefix(headStr, "ref: refs/heads/") {
			mainInfo.Branch = strings.TrimPrefix(headStr, "ref: refs/heads/")
			// Try to resolve the branch to a hash.
			refData, err := os.ReadFile(filepath.Join(mainGraftDir, "refs", "heads", mainInfo.Branch))
			if err == nil {
				mainInfo.Head = object.Hash(strings.TrimSpace(string(refData)))
			}
		} else if strings.HasPrefix(headStr, "ref: ") {
			// Some other ref format.
		} else {
			mainInfo.Head = object.Hash(headStr)
		}
	}
	infos = append(infos, mainInfo)

	// Read linked worktrees from .graft/worktrees/.
	worktreesDir := filepath.Join(mainGraftDir, "worktrees")
	entries, err := os.ReadDir(worktreesDir)
	if err != nil {
		if os.IsNotExist(err) {
			return infos, nil
		}
		return nil, fmt.Errorf("worktree list: read worktrees dir: %w", err)
	}

	// Sort entries by name.
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name() < entries[j].Name()
	})

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		wtMetaDir := filepath.Join(worktreesDir, name)

		wi := WorktreeInfo{Name: name}

		// Read the worktree's working directory path from the "path" file
		// written during WorktreeAdd.

		pathData, err := os.ReadFile(filepath.Join(wtMetaDir, "path"))
		if err == nil {
			wi.Path = strings.TrimSpace(string(pathData))
		}

		// Read HEAD for this worktree.
		headData, err := os.ReadFile(filepath.Join(wtMetaDir, "HEAD"))
		if err == nil {
			headStr := strings.TrimRight(string(headData), "\n")
			if strings.HasPrefix(headStr, "ref: refs/heads/") {
				wi.Branch = strings.TrimPrefix(headStr, "ref: refs/heads/")
				// Resolve the branch to a hash from the shared refs.
				refData, err := os.ReadFile(filepath.Join(mainGraftDir, "refs", "heads", wi.Branch))
				if err == nil {
					wi.Head = object.Hash(strings.TrimSpace(string(refData)))
				}
			} else if strings.HasPrefix(headStr, "ref: ") {
				// other ref
			} else {
				wi.Head = object.Hash(headStr)
			}
		}

		infos = append(infos, wi)
	}

	return infos, nil
}

// WorktreeRemove removes a linked worktree by name. It removes both the
// worktree working directory and the metadata in .graft/worktrees/<name>/.
func (r *Repo) WorktreeRemove(name string) error {
	return r.withRepositoryLock("worktree-remove", func() error {
		return r.worktreeRemove(name)
	})
}

func (r *Repo) worktreeRemove(name string) (err error) {
	if err := validateRepoPathElement(name); err != nil {
		return fmt.Errorf("worktree remove: invalid worktree name %q: %w", name, err)
	}
	mainGraftDir := r.GraftDir
	if r.IsLinkedWorktree() {
		mainGraftDir = r.CommonDir
	}

	worktreesDir := filepath.Join(mainGraftDir, "worktrees")
	wtRoot, err := os.OpenRoot(worktreesDir)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("worktree remove: worktree %q not found", name)
		}
		return fmt.Errorf("worktree remove: open worktrees root: %w", err)
	}
	defer wtRoot.Close()

	wtMetaDir := filepath.Join(worktreesDir, name)
	metaInfo, err := wtRoot.Lstat(name)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("worktree remove: worktree %q not found", name)
		}
		return fmt.Errorf("worktree remove: stat metadata: %w", err)
	}
	if metaInfo.Mode()&os.ModeSymlink != 0 || !metaInfo.IsDir() {
		return fmt.Errorf("worktree remove: metadata %q is not a regular directory", name)
	}

	// Read the worktree path; fail closed if unreadable so we never delete unverified paths.
	pathData, err := wtRoot.ReadFile(filepath.Join(name, "path"))
	if err != nil {
		return fmt.Errorf("worktree remove: read worktree path metadata for %q: %w", name, err)
	}
	wtPath := strings.TrimSpace(string(pathData))
	if wtPath == "" {
		return fmt.Errorf("worktree remove: empty worktree path metadata for %q", name)
	}

	touchedPaths := []string{filepath.ToSlash(filepath.Join(".graft", "worktrees", name))}
	if wtPath != "" {
		touchedPaths = append(touchedPaths, "worktree:"+filepath.ToSlash(wtPath))
	}
	tx, err := r.BeginTransaction("worktree-remove")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.MarkNeedsRepair(err.Error())
		}
	}()
	if err := tx.AddFiles(touchedPaths); err != nil {
		return err
	}
	if err := tx.Prepare(); err != nil {
		return err
	}

	if wtPath != "" {
		// Verify reciprocal worktree ownership before removing wtPath so tampered
		// or recycled paths cannot delete unrelated directories.
		if info, statErr := os.Lstat(wtPath); statErr == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return fmt.Errorf("worktree remove: path %q is not a worktree directory", wtPath)
			}
			marker, readErr := os.ReadFile(filepath.Join(wtPath, ".graft"))
			if readErr != nil {
				return fmt.Errorf("worktree remove: refusing to delete %q: missing .graft worktree pointer (%w)", wtPath, readErr)
			}
			gotGitDir := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(marker)), "gitdir:"))
			absGot, _ := filepath.Abs(gotGitDir)
			absWant, _ := filepath.Abs(wtMetaDir)
			if absGot == "" || absGot != absWant {
				return fmt.Errorf("worktree remove: refusing to delete %q: .graft pointer %q does not match %q", wtPath, absGot, absWant)
			}
			if err := os.RemoveAll(wtPath); err != nil {
				return fmt.Errorf("worktree remove: remove working directory %q: %w", wtPath, err)
			}
		} else if !os.IsNotExist(statErr) {
			return fmt.Errorf("worktree remove: stat working directory %q: %w", wtPath, statErr)
		}
	}

	// Remove the metadata directory relative to the opened worktrees root.
	if err := wtRoot.RemoveAll(name); err != nil {
		return fmt.Errorf("worktree remove: remove metadata %q: %w", wtMetaDir, err)
	}

	return tx.Commit()
}

// WorktreePrune removes stale worktree entries where the working directory
// no longer exists on disk.
func (r *Repo) WorktreePrune() error {
	return r.withRepositoryLock("worktree-prune", func() error {
		return r.worktreePrune()
	})
}

func (r *Repo) worktreePrune() (err error) {
	mainGraftDir := r.GraftDir
	if r.IsLinkedWorktree() {
		mainGraftDir = r.CommonDir
	}

	worktreesDir := filepath.Join(mainGraftDir, "worktrees")
	entries, err := os.ReadDir(worktreesDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("worktree prune: read worktrees dir: %w", err)
	}

	type staleWorktree struct {
		name    string
		metaDir string
		path    string
	}
	var stale []staleWorktree
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		wtMetaDir := filepath.Join(worktreesDir, name)

		pathData, err := os.ReadFile(filepath.Join(wtMetaDir, "path"))
		if err != nil {
			// No path file -- stale entry.
			stale = append(stale, staleWorktree{name: name, metaDir: wtMetaDir})
			continue
		}

		wtPath := strings.TrimSpace(string(pathData))
		if _, err := os.Stat(wtPath); os.IsNotExist(err) {
			// Working directory gone -- stale.
			stale = append(stale, staleWorktree{name: name, metaDir: wtMetaDir, path: wtPath})
		}
	}

	if len(stale) == 0 {
		return nil
	}

	touchedPaths := make([]string, 0, len(stale)*2)
	for _, wt := range stale {
		touchedPaths = append(touchedPaths, filepath.ToSlash(filepath.Join(".graft", "worktrees", wt.name)))
		if wt.path != "" {
			touchedPaths = append(touchedPaths, "worktree:"+filepath.ToSlash(wt.path))
		}
	}
	tx, err := r.BeginTransaction("worktree-prune")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.MarkNeedsRepair(err.Error())
		}
	}()
	if err := tx.AddFiles(touchedPaths); err != nil {
		return err
	}
	if err := tx.Prepare(); err != nil {
		return err
	}

	for _, wt := range stale {
		if err := os.RemoveAll(wt.metaDir); err != nil {
			return fmt.Errorf("worktree prune: remove %q: %w", wt.name, err)
		}
	}

	return tx.Commit()
}
