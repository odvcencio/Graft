package coord

import (
	"fmt"

	"github.com/odvcencio/graft/pkg/codegraph"
)

// RefSite and RefIndex alias Layer 1's 206-language codegraph reference types.
type RefSite = codegraph.RefSite
type RefIndex = codegraph.RefIndex

// BuildRefIndex delegates to Layer 1's 206-language codegraph engine.
func BuildRefIndex(repoRoot string) (*RefIndex, error) {
	return codegraph.BuildRefIndex(repoRoot)
}

// SaveRefIndex serializes the reference index to a JSON blob and stores it at
// refs/coord/meta/refindex.
func (c *Coordinator) SaveRefIndex(idx *RefIndex) error {
	h, err := c.writeJSONBlob(idx)
	if err != nil {
		return fmt.Errorf("save ref index: %w", err)
	}
	return c.Repo.UpdateRef(refPath("meta", "refindex"), h)
}

// LoadRefIndex reads the reference index from refs/coord/meta/refindex.
func (c *Coordinator) LoadRefIndex() (*RefIndex, error) {
	h, err := c.Repo.ResolveRef(refPath("meta", "refindex"))
	if err != nil {
		return nil, fmt.Errorf("ref index not found: %w", err)
	}
	var idx RefIndex
	if err := c.readJSONBlob(h, &idx); err != nil {
		return nil, fmt.Errorf("read ref index: %w", err)
	}
	return &idx, nil
}
