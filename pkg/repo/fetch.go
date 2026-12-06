package repo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/remote"
)

// RefUpdate describes how a single reference changed during a fetch.
type RefUpdate struct {
	Name    string      // tracking ref name, e.g. "refs/remotes/origin/heads/main"
	OldHash object.Hash // previous value ("" if newly created)
	NewHash object.Hash // current value after fetch
}

// FetchResult summarizes the outcome of a Fetch operation.
type FetchResult struct {
	RemoteName  string
	RemoteURL   string
	UpdatedRefs []RefUpdate
	ObjectCount int // number of new objects written to the store
}

// Fetch downloads objects and refs from the named remote without modifying
// the working tree or current branch. Remote refs are stored under
// refs/remotes/<remoteName>/.
//
// For local-path remotes the source repository is opened directly and objects
// are copied by walking the object graph, along with verified pack vector
// sidecars. HTTP remotes use remote.Client and fetch sidecars when advertised.
func (r *Repo) Fetch(remoteName string) (*FetchResult, error) {
	return r.FetchContext(context.Background(), remoteName)
}

// FetchContext is like Fetch but accepts an explicit context.
func (r *Repo) FetchContext(ctx context.Context, remoteName string) (*FetchResult, error) {
	var result *FetchResult
	err := r.withRepositoryLock("fetch", func() error {
		var fetchErr error
		result, fetchErr = r.fetchContext(ctx, remoteName)
		return fetchErr
	})
	return result, err
}

func (r *Repo) fetchContext(ctx context.Context, remoteName string) (result *FetchResult, err error) {
	remoteName = strings.TrimSpace(remoteName)
	if remoteName == "" {
		remoteName = "origin"
	}

	remoteURL, err := r.RemoteURL(remoteName)
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}

	result = &FetchResult{
		RemoteName: remoteName,
		RemoteURL:  remoteURL,
	}

	tx, err := r.BeginTransaction("fetch")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = tx.MarkNeedsRepair(err.Error())
		}
	}()
	if err := tx.AddFiles([]string{
		filepath.ToSlash(filepath.Join(".graft", "objects")),
		filepath.ToSlash(filepath.Join(".graft", "refs", "remotes", remoteName)),
	}); err != nil {
		return nil, err
	}
	if err := tx.Prepare(); err != nil {
		return nil, err
	}

	// Determine whether the remote is a local path or an HTTP endpoint.
	if isLocalPath(remoteURL) {
		if err := r.fetchFromLocal(ctx, remoteName, remoteURL, result, tx); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return result, nil
	}

	if err := r.fetchFromRemote(ctx, remoteName, remoteURL, result, tx); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}

// isLocalPath returns true when the URL looks like a filesystem path rather
// than an HTTP(S) endpoint.
func isLocalPath(url string) bool {
	if strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "https://") {
		return false
	}
	// Absolute or relative filesystem path.
	return true
}

// fetchFromLocal fetches from a local graft repository by opening it,
// listing its refs, and copying the full object graph.
func (r *Repo) fetchFromLocal(_ context.Context, remoteName, path string, result *FetchResult, tx *Transaction) error {
	srcRepo, err := Open(path)
	if err != nil {
		return fmt.Errorf("fetch: open local remote %q: %w", path, err)
	}

	// List the source repo's refs.
	srcRefs, err := srcRepo.ListRefs("")
	if err != nil {
		return fmt.Errorf("fetch: list remote refs: %w", err)
	}

	if len(srcRefs) == 0 {
		return nil
	}

	// Collect all ref tip hashes we need to fetch.
	wants := make([]object.Hash, 0, len(srcRefs))
	for _, h := range srcRefs {
		if strings.TrimSpace(string(h)) != "" {
			wants = append(wants, h)
		}
	}

	// Copy objects by walking the graph from each want root.
	written := 0
	for _, wantHash := range wants {
		n, err := copyObjectGraph(srcRepo.Store, r.Store, wantHash)
		if err != nil {
			return fmt.Errorf("fetch: copy objects: %w", err)
		}
		written += n
	}
	result.ObjectCount = written

	if err := remote.SyncPackSidecars(srcRepo.VectorPackDir(), r.VectorPackDir(), r.VectorsIndexPath()); err != nil {
		return fmt.Errorf("fetch: sync vector sidecars: %w", err)
	}

	// Update tracking refs.
	for refName, h := range srcRefs {
		trackingRef := trackingRefName(remoteName, refName)
		oldHash, _ := r.ResolveRef(trackingRef)
		if oldHash == h {
			continue // already up to date
		}
		if err := tx.AddRef(trackingRef, oldHash, h); err != nil {
			return fmt.Errorf("fetch: record tracking ref %q: %w", trackingRef, err)
		}
		if err := r.UpdateRef(trackingRef, h); err != nil {
			return fmt.Errorf("fetch: update tracking ref %q: %w", trackingRef, err)
		}
		result.UpdatedRefs = append(result.UpdatedRefs, RefUpdate{
			Name:    trackingRef,
			OldHash: oldHash,
			NewHash: h,
		})
	}

	return nil
}

// fetchFromRemote fetches from an HTTP remote using the graft protocol client.
func (r *Repo) fetchFromRemote(ctx context.Context, remoteName, remoteURL string, result *FetchResult, tx *Transaction) error {
	client, err := remote.NewClient(remoteURL)
	if err != nil {
		return fmt.Errorf("fetch: create client: %w", err)
	}

	remoteRefs, err := client.ListRefs(ctx)
	if err != nil {
		return fmt.Errorf("fetch: list remote refs: %w", err)
	}

	// Collect wants from all remote refs.
	wants := make([]object.Hash, 0, len(remoteRefs))
	for _, h := range remoteRefs {
		if strings.TrimSpace(string(h)) != "" {
			wants = append(wants, h)
		}
	}

	// Fetch objects into store.
	if len(wants) > 0 {
		haves, err := r.localRefTips()
		if err != nil {
			return fmt.Errorf("fetch: collect local refs: %w", err)
		}
		written, err := remote.FetchIntoStore(ctx, client, r.Store, wants, haves)
		if err != nil {
			return fmt.Errorf("fetch: download objects: %w", err)
		}
		result.ObjectCount = written
	}

	if _, err := client.FetchMissingSidecars(ctx, r.VectorPackDir()); err != nil {
		return fmt.Errorf("fetch: sync vector sidecars: %w", err)
	}

	// Update tracking refs.
	for refName, h := range remoteRefs {
		trackingRef := trackingRefName(remoteName, refName)
		oldHash, _ := r.ResolveRef(trackingRef)
		if oldHash == h {
			continue
		}
		if err := tx.AddRef(trackingRef, oldHash, h); err != nil {
			return fmt.Errorf("fetch: record tracking ref %q: %w", trackingRef, err)
		}
		if err := r.UpdateRef(trackingRef, h); err != nil {
			return fmt.Errorf("fetch: update tracking ref %q: %w", trackingRef, err)
		}
		result.UpdatedRefs = append(result.UpdatedRefs, RefUpdate{
			Name:    trackingRef,
			OldHash: oldHash,
			NewHash: h,
		})
	}

	return nil
}

// localRefTips returns hash tips from all local refs for have negotiation.
func (r *Repo) localRefTips() ([]object.Hash, error) {
	refs, err := r.ListRefs("")
	if err != nil {
		return nil, err
	}
	tips := make([]object.Hash, 0, len(refs))
	for _, h := range refs {
		if strings.TrimSpace(string(h)) != "" {
			tips = append(tips, h)
		}
	}
	return tips, nil
}

// trackingRefName converts a remote ref name (e.g. "heads/main") into a
// local tracking ref path (e.g. "refs/remotes/origin/heads/main").
func trackingRefName(remoteName, refName string) string {
	return fmt.Sprintf("refs/remotes/%s/%s", remoteName, strings.TrimPrefix(refName, "/"))
}

// copyObjectGraph walks the object graph starting from root in the source
// store and copies all reachable objects into the destination store. It
// returns the number of new objects written.
func copyObjectGraph(src, dst *object.Store, root object.Hash) (written int, err error) {
	if strings.TrimSpace(string(root)) == "" {
		return 0, nil
	}

	dst.BeginChunkBlobBatch()
	defer func() {
		if flushErr := dst.EndChunkBlobBatch(); flushErr != nil && err == nil {
			err = fmt.Errorf("flush chunk blob index: %w", flushErr)
		}
	}()

	type pendingChunkBlob struct {
		blobHash  object.Hash
		remaining int
	}
	pendingELs := make(map[object.Hash]*pendingChunkBlob)
	waitingOn := make(map[object.Hash][]object.Hash)

	observeChunkBlob := func(objType object.ObjectType, h object.Hash, data []byte) error {
		switch objType {
		case object.TypeEntityList:
			el, parseErr := object.UnmarshalEntityList(data)
			if parseErr != nil || el.BlobHash == "" || len(el.EntityRefs) == 0 {
				return nil
			}
			if dst.HasChunkBackedBlob(el.BlobHash) {
				return nil
			}
			if _, exists := pendingELs[h]; exists {
				return nil
			}
			missing := make(map[object.Hash]struct{})
			for _, ref := range el.EntityRefs {
				if !dst.Has(ref) {
					missing[ref] = struct{}{}
				}
			}
			if len(missing) == 0 {
				_, regErr := dst.TryRegisterChunkBlob(el.BlobHash, h)
				return regErr
			}
			pendingELs[h] = &pendingChunkBlob{
				blobHash:  el.BlobHash,
				remaining: len(missing),
			}
			for ref := range missing {
				waitingOn[ref] = append(waitingOn[ref], h)
			}
		case object.TypeEntity:
			elHashes := waitingOn[h]
			if len(elHashes) == 0 {
				return nil
			}
			delete(waitingOn, h)
			for _, elh := range elHashes {
				p, ok := pendingELs[elh]
				if !ok {
					continue
				}
				p.remaining--
				if p.remaining <= 0 {
					delete(pendingELs, elh)
					if _, regErr := dst.TryRegisterChunkBlob(p.blobHash, elh); regErr != nil {
						return regErr
					}
				}
			}
		}
		return nil
	}

	seen := make(map[object.Hash]struct{})
	stack := []object.Hash{root}

	for len(stack) > 0 {
		h := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		if strings.TrimSpace(string(h)) == "" {
			continue
		}
		if _, ok := seen[h]; ok {
			continue
		}
		seen[h] = struct{}{}

		// Skip if destination already has the object.
		if dst.Has(h) {
			// Still need to check children aren't missing — but if the
			// destination already has this object we assume it has the full
			// subgraph (same assumption as git). Skipping avoids re-reading.
			continue
		}

		objType, data, readErr := src.Read(h)
		if readErr != nil {
			if os.IsNotExist(readErr) {
				continue // dangling reference; skip
			}
			return written, fmt.Errorf("read object %s: %w", h, readErr)
		}

		if _, writeErr := dst.Write(objType, data); writeErr != nil {
			return written, fmt.Errorf("write object %s: %w", h, writeErr)
		}
		written++

		if obsErr := observeChunkBlob(objType, h, data); obsErr != nil {
			return written, fmt.Errorf("register chunk blob %s: %w", h, obsErr)
		}

		// Walk children.
		children, parseErr := objectChildren(objType, data)
		if parseErr != nil {
			return written, fmt.Errorf("parse object %s (%s): %w", h, objType, parseErr)
		}
		stack = append(stack, children...)
	}

	for elh, p := range pendingELs {
		if _, regErr := dst.TryRegisterChunkBlob(p.blobHash, elh); regErr != nil {
			return written, fmt.Errorf("register chunk blob %s: %w", elh, regErr)
		}
	}

	return written, nil
}

// objectChildren returns the hashes directly referenced by an object.
func objectChildren(objType object.ObjectType, data []byte) ([]object.Hash, error) {
	switch objType {
	case object.TypeBlob, object.TypeEntity:
		return nil, nil
	case object.TypeTag:
		tag, err := object.UnmarshalTag(data)
		if err != nil {
			return nil, err
		}
		return []object.Hash{tag.TargetHash}, nil
	case object.TypeCommit:
		commit, err := object.UnmarshalCommit(data)
		if err != nil {
			return nil, err
		}
		refs := make([]object.Hash, 0, 1+len(commit.Parents))
		refs = append(refs, commit.TreeHash)
		refs = append(refs, commit.Parents...)
		return refs, nil
	case object.TypeTree:
		tree, err := object.UnmarshalTree(data)
		if err != nil {
			return nil, err
		}
		refs := make([]object.Hash, 0, len(tree.Entries)*2)
		for _, e := range tree.Entries {
			if e.IsDir {
				refs = append(refs, e.SubtreeHash)
				continue
			}
			refs = append(refs, e.BlobHash)
			if e.EntityListHash != "" {
				refs = append(refs, e.EntityListHash)
			}
		}
		return refs, nil
	case object.TypeEntityList:
		el, err := object.UnmarshalEntityList(data)
		if err != nil {
			return nil, err
		}
		refs := make([]object.Hash, 0, len(el.EntityRefs))
		refs = append(refs, el.EntityRefs...)
		return refs, nil
	default:
		return nil, fmt.Errorf("unsupported object type %q", objType)
	}
}
