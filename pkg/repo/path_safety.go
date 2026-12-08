package repo

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

func validateRepoPath(rel string) (string, error) {
	if strings.TrimSpace(rel) == "" {
		return "", fmt.Errorf("path is empty")
	}
	if strings.ContainsRune(rel, '\x00') {
		return "", fmt.Errorf("path %q contains NUL byte", rel)
	}
	if strings.Contains(rel, "\\") {
		return "", fmt.Errorf("path %q contains backslash separator", rel)
	}
	if strings.HasPrefix(rel, "/") || looksLikeWindowsAbsPath(rel) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("path %q is absolute", rel)
	}

	clean := path.Clean(filepath.ToSlash(rel))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("path %q is outside repository", rel)
	}
	if clean != filepath.ToSlash(rel) {
		return "", fmt.Errorf("path %q is not clean", rel)
	}

	for _, segment := range strings.Split(clean, "/") {
		if err := validateRepoPathElement(segment); err != nil {
			return "", fmt.Errorf("path %q: %w", rel, err)
		}
	}
	return clean, nil
}

func validateRepoPathElement(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("invalid path segment %q", name)
	}
	if strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("path segment %q contains a separator", name)
	}
	if strings.ContainsRune(name, '\x00') {
		return fmt.Errorf("path segment %q contains NUL byte", name)
	}
	if strings.ContainsAny(name, "\t\r\n") {
		return fmt.Errorf("path segment %q contains disallowed control/delimiter character", name)
	}
	if strings.EqualFold(name, ".graft") || strings.EqualFold(name, ".got") || strings.EqualFold(name, ".git") {
		return fmt.Errorf("path segment %q is a reserved VCS directory", name)
	}
	if strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return fmt.Errorf("path segment %q is not portable across supported filesystems", name)
	}
	if isReservedWindowsPathElement(name) {
		return fmt.Errorf("path segment %q is reserved on Windows", name)
	}
	return nil
}

func validateRepoPathSet(paths []string) error {
	seenFolded := make(map[string]string, len(paths))
	for _, rel := range paths {
		clean, err := validateRepoPath(rel)
		if err != nil {
			return err
		}
		folded := strings.ToLower(clean)
		if existing, ok := seenFolded[folded]; ok && existing != clean {
			return fmt.Errorf("path %q conflicts with %q on case-insensitive filesystems", clean, existing)
		}
		seenFolded[folded] = clean
	}
	return nil
}

func validateStagingPaths(stg *Staging) error {
	if stg == nil {
		return fmt.Errorf("nil staging")
	}
	paths := make([]string, 0, len(stg.Entries))
	for key, entry := range stg.Entries {
		if entry == nil {
			return fmt.Errorf("staging entry %q is nil", key)
		}
		cleanKey, err := validateRepoPath(key)
		if err != nil {
			return fmt.Errorf("invalid staging path %q: %w", key, err)
		}
		if strings.TrimSpace(entry.Path) == "" {
			entry.Path = cleanKey
		}
		cleanEntry, err := validateRepoPath(entry.Path)
		if err != nil {
			return fmt.Errorf("invalid staging entry path %q: %w", entry.Path, err)
		}
		if cleanKey != cleanEntry {
			return fmt.Errorf("staging entry key %q does not match entry path %q", key, entry.Path)
		}
		paths = append(paths, cleanKey)
	}
	return validateRepoPathSet(paths)
}

func safeTreePath(prefix, name string) (string, error) {
	if err := validateRepoPathElement(name); err != nil {
		return "", err
	}
	if prefix == "" {
		return name, nil
	}
	full := prefix + "/" + name
	if _, err := validateRepoPath(full); err != nil {
		return "", err
	}
	return full, nil
}

func safeModuleTreePath(prefix, name string) (string, error) {
	full := name
	if prefix != "" {
		full = prefix + "/" + name
	}
	return validateRepoPath(full)
}

func looksLikeWindowsAbsPath(p string) bool {
	if len(p) >= 3 && isASCIIAlpha(p[0]) && p[1] == ':' && (p[2] == '/' || p[2] == '\\') {
		return true
	}
	return strings.HasPrefix(p, "//") || strings.HasPrefix(p, `\\`)
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isReservedWindowsPathElement(name string) bool {
	base := strings.TrimRight(name, " .")
	if idx := strings.IndexByte(base, '.'); idx >= 0 {
		base = base[:idx]
	}
	switch strings.ToUpper(base) {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(base) == 4 {
		upper := strings.ToUpper(base[:3])
		if (upper == "COM" || upper == "LPT") && base[3] >= '1' && base[3] <= '9' {
			return true
		}
	}
	return false
}

func rejectSymlinkPath(pathForUser, absPath string) error {
	info, err := os.Lstat(absPath)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("path %q is a symlink; graft does not stage symlink targets", pathForUser)
	}
	return nil
}

func ensureSafeParentDir(rootDir, absPath string) error {
	dir := filepath.Dir(absPath)
	rel, err := filepath.Rel(rootDir, dir)
	if err != nil {
		return fmt.Errorf("resolve parent %q: %w", dir, err)
	}
	rel = filepath.ToSlash(rel)
	if rel == "." {
		return nil
	}
	if isOutsideRepo(rel) {
		return fmt.Errorf("parent directory %q is outside repository", dir)
	}

	current := rootDir
	for _, segment := range strings.Split(rel, "/") {
		if segment == "" || segment == "." {
			continue
		}
		current = filepath.Join(current, filepath.FromSlash(segment))
		info, statErr := os.Lstat(current)
		if os.IsNotExist(statErr) {
			if err := os.Mkdir(current, 0o755); err != nil && !os.IsExist(err) {
				return fmt.Errorf("mkdir %q: %w", current, err)
			}
			continue
		}
		if statErr != nil {
			return fmt.Errorf("stat parent %q: %w", current, statErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write through symlinked parent directory %q", current)
		}
		if !info.IsDir() {
			return fmt.Errorf("parent path %q exists and is not a directory", current)
		}
	}
	return nil
}

func (r *Repo) safeWorktreePath(rel string) (string, error) {
	clean, err := validateRepoPath(rel)
	if err != nil {
		return "", err
	}
	return filepath.Join(r.RootDir, filepath.FromSlash(clean)), nil
}

// ValidateRefName checks that a reference name is either "HEAD" or a strict,
// traversal-free ref path under "refs/".
func ValidateRefName(name string) error {
	if name == "HEAD" {
		return nil
	}
	if !strings.HasPrefix(name, "refs/") || len(name) <= len("refs/") {
		return fmt.Errorf("invalid ref name %q: must be HEAD or under refs/", name)
	}
	if strings.ContainsAny(name, "\\\x00 \t\r\n~^:?*[") {
		return fmt.Errorf("invalid ref name %q: contains disallowed characters", name)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("invalid ref name %q: contains control character", name)
		}
	}
	if !fs.ValidPath(name) {
		return fmt.Errorf("invalid ref name %q", name)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.Contains(seg, "..") || strings.HasSuffix(seg, ".lock") || strings.HasPrefix(seg, ".") {
			return fmt.Errorf("invalid ref name %q: disallowed segment %q", name, seg)
		}
	}
	return nil
}

func resolveSafeRefPath(baseDir, name string) (string, error) {
	if err := ValidateRefName(name); err != nil {
		return "", err
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", err
	}
	absTarget, err := filepath.Abs(filepath.Join(absBase, filepath.FromSlash(name)))
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(absBase, absTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("ref path %q escapes repository metadata directory", name)
	}
	return absTarget, nil
}

// writeWorktreeFileSafe materializes a tracked file inside rootDir using
// os.OpenRoot so neither parent symlinks nor a pre-existing final-component
// symlink can redirect writes outside the working tree, and explicitly enforces
// the requested file permissions.
func writeWorktreeFileSafe(rootDir, relPath string, data []byte, perm os.FileMode) error {
	clean, err := validateRepoPath(relPath)
	if err != nil {
		return err
	}
	osRel := filepath.FromSlash(clean)
	if err := ensureSafeParentDir(rootDir, filepath.Join(rootDir, osRel)); err != nil {
		return err
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return fmt.Errorf("open worktree root: %w", err)
	}
	defer root.Close()

	if dir := filepath.Dir(osRel); dir != "." && dir != "" {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("mkdir %q: %w", dir, err)
		}
	}
	if info, err := root.Lstat(osRel); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write through symlink %q", relPath)
		}
		if info.IsDir() {
			return fmt.Errorf("path %q exists and is a directory", relPath)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("lstat %q: %w", relPath, err)
	}
	if err := root.WriteFile(osRel, data, perm); err != nil {
		return err
	}
	if err := root.Chmod(osRel, perm); err != nil {
		return err
	}
	return nil
}

// removeWorktreeFileSafe removes a tracked file inside rootDir using os.OpenRoot
// so parent symlinks cannot redirect removals outside the working tree.
func removeWorktreeFileSafe(rootDir, relPath string) error {
	clean, err := validateRepoPath(relPath)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return fmt.Errorf("open worktree root: %w", err)
	}
	defer root.Close()

	osRel := filepath.FromSlash(clean)
	if err := root.Remove(osRel); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// removeEmptyParentsSafe removes empty parent directories for relPath strictly
// inside rootDir using os.OpenRoot so symlinked ancestors cannot be followed.
func removeEmptyParentsSafe(rootDir, relPath string) {
	clean, err := validateRepoPath(relPath)
	if err != nil {
		return
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return
	}
	defer root.Close()

	dir := path.Dir(clean)
	for dir != "." && dir != "" && dir != "/" {
		osRel := filepath.FromSlash(dir)
		info, err := root.Lstat(osRel)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			break
		}
		if err := root.Remove(osRel); err != nil {
			break
		}
		dir = path.Dir(dir)
	}
}

// ReadWorktreeFileSafe reads a regular file strictly inside rootDir using
// os.OpenRoot. Symlinks, directories, FIFOs, and special files are rejected,
// and maxBytes (when > 0) caps the read size.
func ReadWorktreeFileSafe(rootDir, relPath string, maxBytes int64) ([]byte, error) {
	clean, err := validateRepoPath(relPath)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, fmt.Errorf("open worktree root: %w", err)
	}
	defer root.Close()

	osRel := filepath.FromSlash(clean)
	info, err := root.Lstat(osRel)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("path %q is not a regular file", relPath)
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		return nil, fmt.Errorf("file %q exceeds size limit (%d > %d)", relPath, info.Size(), maxBytes)
	}
	return root.ReadFile(osRel)
}

// WriteWorktreeFileSafe is the exported wrapper for root-confined regular-file
// writes inside rootDir (used by CLI/MCP tools).
func WriteWorktreeFileSafe(rootDir, relPath string, data []byte, perm os.FileMode) error {
	return writeWorktreeFileSafe(rootDir, relPath, data, perm)
}

// validateLFSObjectID checks that an LFS OID is strictly a 64-character lowercase hex SHA-256 digest.
func validateLFSObjectID(oid string) error {
	if len(oid) != 64 {
		return fmt.Errorf("invalid LFS OID %q: expected 64 hex chars", oid)
	}
	for i := 0; i < len(oid); i++ {
		c := oid[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return fmt.Errorf("invalid LFS OID %q: non-hex character", oid)
		}
	}
	return nil
}

func normalizeRefName(name string) (string, error) {
	if name == "HEAD" {
		return "HEAD", nil
	}
	full := name
	if !strings.HasPrefix(full, "refs/") {
		full = "refs/heads/" + name
	}
	if err := ValidateRefName(full); err != nil {
		return "", err
	}
	return full, nil
}
