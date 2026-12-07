package repo

import (
	"fmt"
	"strings"

	"github.com/odvcencio/graft/pkg/object"
)

// commitGraphReachabilityDiagnostics walks every local branch and tag commit
// graph to verify that reachable commits, their root trees, and their direct
// blob/subtree entries exist and are readable in the object store.
func (r *Repo) commitGraphReachabilityDiagnostics() []RepositoryDiagnostic {
	var out []RepositoryDiagnostic
	refs, err := r.ListRefs("")
	if err != nil {
		return nil
	}

	visitedCommits := make(map[object.Hash]bool)
	visitedTrees := make(map[object.Hash]bool)

	var walkTree func(refName string, treeHash object.Hash, depth int)
	walkTree = func(refName string, treeHash object.Hash, depth int) {
		if treeHash == "" || visitedTrees[treeHash] || depth > 64 {
			return
		}
		visitedTrees[treeHash] = true
		tree, err := r.Store.ReadTree(treeHash)
		if err != nil {
			out = append(out, RepositoryDiagnostic{
				Severity: DiagnosticError,
				Code:     "reachable_tree_missing",
				Message:  fmt.Sprintf("ref %s references unreadable tree %s: %v", refName, treeHash, err),
				Ref:      refName,
				Object:   string(treeHash),
				Repair:   "fetch missing objects from a trusted remote or backup",
			})
			return
		}
		for _, entry := range tree.Entries {
			if entry.IsDir {
				if entry.SubtreeHash != "" {
					walkTree(refName, entry.SubtreeHash, depth+1)
				}
				continue
			}
			if entry.BlobHash != "" && !r.Store.Has(entry.BlobHash) {
				out = append(out, RepositoryDiagnostic{
					Severity: DiagnosticError,
					Code:     "reachable_blob_missing",
					Message:  fmt.Sprintf("tree %s entry %q references missing blob %s", treeHash, entry.Name, entry.BlobHash),
					Ref:      refName,
					Object:   string(entry.BlobHash),
					Repair:   "fetch missing objects from a trusted remote or backup",
				})
			}
		}
	}

	for refName, hash := range refs {
		if strings.HasPrefix(refName, "coord/") {
			continue
		}
		// Unwrap annotated tags to target commit if applicable.
		target := hash
		if objType, data, err := r.Store.Read(hash); err == nil && objType == object.TypeTag {
			if tag, err := object.UnmarshalTag(data); err == nil {
				target = tag.TargetHash
			}
		}

		queue := []object.Hash{target}
		for len(queue) > 0 && len(visitedCommits) < 4096 {
			cur := queue[0]
			queue = queue[1:]
			if cur == "" || visitedCommits[cur] {
				continue
			}
			visitedCommits[cur] = true

			commit, err := r.Store.ReadCommit(cur)
			if err != nil {
				out = append(out, RepositoryDiagnostic{
					Severity: DiagnosticError,
					Code:     "reachable_commit_missing",
					Message:  fmt.Sprintf("ref %s references unreadable commit %s: %v", refName, cur, err),
					Ref:      refName,
					Object:   string(cur),
					Repair:   "fetch missing objects from a trusted remote or backup",
				})
				continue
			}
			if commit.TreeHash != "" {
				walkTree(refName, commit.TreeHash, 0)
			}
			for _, parent := range commit.Parents {
				if !visitedCommits[parent] {
					queue = append(queue, parent)
				}
			}
		}
	}
	return out
}
