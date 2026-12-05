package entity

import (
	"errors"
	"fmt"

	gotreesitter "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// ErrParseStoppedEarly indicates tree-sitter terminated parsing before consuming
// the full input due to a safety or work budget limit.
var ErrParseStoppedEarly = errors.New("parse stopped early")

func parseFilePooled(filename string, source []byte) (*gotreesitter.BoundTree, error) {
	bt, err := grammars.ParseFilePooled(filename, source)
	if err != nil {
		return nil, err
	}
	if bt.ParseStoppedEarly() {
		reason := bt.ParseStopReason()
		bt.Release()
		return nil, fmt.Errorf("%w (%v): %s", ErrParseStoppedEarly, reason, filename)
	}
	return bt, nil
}
