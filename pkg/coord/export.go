package coord

import (
	"fmt"

	"github.com/odvcencio/graft/pkg/codegraph"
	"github.com/odvcencio/graft/pkg/repo"
)

// ExportIndex and ExportedEntity alias Layer 1's multi-language codegraph types.
type ExportIndex = codegraph.ExportIndex
type ExportedEntity = codegraph.ExportedEntity

// BuildExportIndex delegates to Layer 1's multi-language codegraph engine.
func BuildExportIndex(r *repo.Repo) (*ExportIndex, error) {
	return codegraph.BuildExportIndex(r)
}

func isExported(name string) bool {
	return codegraph.IsGoExported(name)
}

// SaveExportIndex serializes the export index to a JSON blob and stores it
// at refs/coord/meta/exports.
func (c *Coordinator) SaveExportIndex(idx *ExportIndex) error {
	h, err := c.writeJSONBlob(idx)
	if err != nil {
		return fmt.Errorf("save export index: %w", err)
	}
	ref := refPath("meta", "exports")
	return c.Repo.UpdateRef(ref, h)
}

// LoadExportIndex reads the export index from refs/coord/meta/exports.
func (c *Coordinator) LoadExportIndex() (*ExportIndex, error) {
	ref := refPath("meta", "exports")
	h, err := c.Repo.ResolveRef(ref)
	if err != nil {
		return nil, fmt.Errorf("export index not found: %w", err)
	}
	var idx ExportIndex
	if err := c.readJSONBlob(h, &idx); err != nil {
		return nil, fmt.Errorf("read export index: %w", err)
	}
	return &idx, nil
}
