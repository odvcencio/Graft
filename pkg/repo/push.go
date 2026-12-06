package repo

import (
	"context"
	"fmt"

	"github.com/odvcencio/graft/pkg/object"
	"github.com/odvcencio/graft/pkg/remote"
)

// PushHTTP uploads an object batch and applies the caller's CAS ref updates,
// then synchronizes the repository's pack sidecars. The caller prepares the
// objects and ref updates, including any branch policy checks.
// If sidecar sync fails, the returned refs describe the updates already applied.
// Pass empty objects and updates to retry just the sidecar sync.
func (r *Repo) PushHTTP(ctx context.Context, client *remote.Client, objects []remote.ObjectRecord, updates []remote.RefUpdate) (map[string]object.Hash, error) {
	if client.ServerCapabilities() == nil {
		if _, err := client.ListRefs(ctx); err != nil {
			return nil, fmt.Errorf("push: list remote refs: %w", err)
		}
	}
	if err := client.PushObjects(ctx, objects); err != nil {
		return nil, fmt.Errorf("push: upload objects: %w", err)
	}
	var updated map[string]object.Hash
	if len(updates) > 0 {
		var err error
		updated, err = client.UpdateRefs(ctx, updates)
		if err != nil {
			return nil, fmt.Errorf("push: update remote refs: %w", err)
		}
	}
	if _, err := client.PushMissingSidecars(ctx, r.VectorPackDir()); err != nil {
		return updated, fmt.Errorf("push: sync vector sidecars: %w", err)
	}
	return updated, nil
}
