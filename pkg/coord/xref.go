package coord

import (
	"fmt"

	"github.com/odvcencio/graft/pkg/codegraph"
)

// XrefIndex and XrefCallSite alias Layer 1's multi-language codegraph types.
type XrefIndex = codegraph.XrefIndex
type XrefCallSite = codegraph.XrefCallSite

// BuildXrefIndex delegates to Layer 1's multi-language codegraph engine.
func BuildXrefIndex(repoDir string, modulePath string) (*XrefIndex, error) {
	return codegraph.BuildXrefIndex(repoDir, modulePath)
}

// SaveXrefIndex serializes the xref index to a JSON blob and stores it
// at refs/coord/meta/xrefs.
func (c *Coordinator) SaveXrefIndex(idx *XrefIndex) error {
	h, err := c.writeJSONBlob(idx)
	if err != nil {
		return fmt.Errorf("save xref index: %w", err)
	}
	ref := refPath("meta", "xrefs")
	return c.Repo.UpdateRef(ref, h)
}

// LoadXrefIndex reads the xref index from refs/coord/meta/xrefs.
func (c *Coordinator) LoadXrefIndex() (*XrefIndex, error) {
	ref := refPath("meta", "xrefs")
	h, err := c.Repo.ResolveRef(ref)
	if err != nil {
		return nil, fmt.Errorf("xref index not found: %w", err)
	}
	var idx XrefIndex
	if err := c.readJSONBlob(h, &idx); err != nil {
		return nil, fmt.Errorf("read xref index: %w", err)
	}
	return &idx, nil
}
