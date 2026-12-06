package entity

import (
	"fmt"
	"sort"
	"sync"

	gotreesitter "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// Reference is a name-based call/use edge: the declaration FromEntity refers to
// a symbol named Callee (optionally qualified with Receiver) at the given
// source line. Derived syntactically via gotreesitter in a single parse pass.
type Reference struct {
	FromEntity string // IdentityKey of the enclosing declaration
	Callee     string // bare name of the called symbol
	Receiver   string // optional receiver / package alias qualifier (e.g. "pkg" in pkg.Fn())
	Line       int
}

// ImportSpec is a language-neutral import edge extracted during the same parse.
type ImportSpec struct {
	Path     string
	From     string
	Name     string
	Alias    string
	Static   bool
	Wildcard bool
	Relative int
	Line     int
}

// ExtractedFileFacts bundles the covering EntityList, call references, and
// imports produced from a single gotreesitter parse pass.
type ExtractedFileFacts struct {
	EntityList *EntityList
	References []Reference
	Imports    []ImportSpec
}

// callNodeTypes are the tree-sitter node types that represent a call or
// invocation across the languages graft extracts.
var callNodeTypes = map[string]bool{
	"call_expression":          true, // Go, JS, TS, Rust, C, C++
	"call":                     true, // Python, Ruby
	"method_invocation":        true, // Java
	"function_call_expression": true, // PHP
	"invocation_expression":    true, // C#
	"method_call":              true, // Ruby (alt)
}

// identifierNodeTypes are the leaf node types that carry a usable symbol name.
var identifierNodeTypes = map[string]bool{
	"identifier":          true,
	"field_identifier":    true,
	"property_identifier": true,
	"type_identifier":     true,
	"name":                true,
}

var factPrograms sync.Map // map[*gotreesitter.Language]*gotreesitter.FactProgram

func getFactProgram(lang *gotreesitter.Language) *gotreesitter.FactProgram {
	if lang == nil {
		return nil
	}
	if v, ok := factPrograms.Load(lang); ok {
		return v.(*gotreesitter.FactProgram)
	}
	fp, err := gotreesitter.NewFactProgram(lang, gotreesitter.FactCalls|gotreesitter.FactImports)
	if err != nil {
		return nil
	}
	actual, _ := factPrograms.LoadOrStore(lang, fp)
	return actual.(*gotreesitter.FactProgram)
}

// ExtractWithFacts parses source once via gotreesitter's ccore engine and
// extracts structural entities, call references, and language-neutral imports
// in a single pass without re-parsing.
func ExtractWithFacts(filename string, source []byte, opts ExtractOptions) (*ExtractedFileFacts, error) {
	entry := grammars.DetectLanguage(filename)
	if entry == nil {
		return nil, fmt.Errorf("unsupported file type: %s", filename)
	}
	if ShouldSkipExtraction(entry.Name, int64(len(source)), opts.ForceEntities) {
		return nil, fmt.Errorf("%w: %s (%d bytes, threshold %d)",
			ErrDataFormatSkipped, filename, len(source), DataFormatSizeThreshold)
	}

	el := &EntityList{
		Language: entry.Name,
		Path:     filename,
		Source:   source,
	}
	if len(source) == 0 {
		return &ExtractedFileFacts{EntityList: el}, nil
	}

	bt, err := parseFilePooled(filename, source)
	if err != nil {
		return nil, fmt.Errorf("parse error: %w", err)
	}
	defer bt.Release()

	el, err = extractFromBoundTree(el, source, bt, opts)
	if err != nil {
		return nil, err
	}

	lines := buildLineOffsets(source)
	var refs []Reference
	var imports []ImportSpec

	// Fast path: ccore.NodeReader zero-Node-allocation FactProgram where supported.
	usedFastCalls := false
	if fp := getFactProgram(bt.Language()); fp != nil {
		facts := fp.ExtractBound(bt)
		if len(facts.Imports) > 0 {
			imports = make([]ImportSpec, 0, len(facts.Imports))
			for _, imp := range facts.Imports {
				imports = append(imports, ImportSpec{
					Path:     imp.Path,
					From:     imp.From,
					Name:     imp.Name,
					Alias:    imp.Alias,
					Static:   imp.Static,
					Wildcard: imp.Wildcard,
					Relative: imp.Relative,
					Line:     lines.lineAt(imp.StartByte),
				})
			}
		}
		if len(facts.Calls) > 0 {
			usedFastCalls = true
			refs = make([]Reference, 0, len(facts.Calls))
			for _, c := range facts.Calls {
				if c.Name == "" {
					continue
				}
				from := enclosingEntityKey(el, c.StartByte)
				if from == "" {
					continue
				}
				refs = append(refs, Reference{
					FromEntity: from,
					Callee:     c.Name,
					Receiver:   c.Receiver,
					Line:       lines.lineAt(c.StartByte),
				})
			}
		}
	}

	// Fallback on the ALREADY-PARSED BoundTree when FactProgram emitted no calls
	// (e.g. grammars without compiled FactCalls rules such as Ruby/PHP/C#).
	if !usedFastCalls {
		var walk func(node *gotreesitter.Node)
		walk = func(node *gotreesitter.Node) {
			if node == nil {
				return
			}
			if callNodeTypes[bt.NodeType(node)] {
				if callee, recv := calleeAndReceiver(bt, node); callee != "" {
					if from := enclosingEntityKey(el, node.StartByte()); from != "" {
						refs = append(refs, Reference{
							FromEntity: from,
							Callee:     callee,
							Receiver:   recv,
							Line:       lines.lineAt(node.StartByte()),
						})
					}
				}
			}
			for i := 0; i < node.ChildCount(); i++ {
				walk(node.Child(i))
			}
		}
		walk(bt.RootNode())
	}

	return &ExtractedFileFacts{
		EntityList: el,
		References: refs,
		Imports:    imports,
	}, nil
}

// ExtractReferences parses a file once and returns the call references made
// from within each declaration, keyed by the enclosing entity's identity.
func ExtractReferences(filename string, source []byte) ([]Reference, error) {
	facts, err := ExtractWithFacts(filename, source, ExtractOptions{})
	if err != nil {
		return nil, err
	}
	return facts.References, nil
}

func calleeName(bt *gotreesitter.BoundTree, call *gotreesitter.Node) string {
	callee, _ := calleeAndReceiver(bt, call)
	return callee
}

func calleeAndReceiver(bt *gotreesitter.BoundTree, call *gotreesitter.Node) (callee, receiver string) {
	target := firstNamedChild(call)
	if target == nil {
		return "", ""
	}
	if identifierNodeTypes[bt.NodeType(target)] {
		return bt.NodeText(target), ""
	}
	// Selector / member expression: first named child is receiver/object, last identifier is callee.
	if first := firstNamedChild(target); first != nil && identifierNodeTypes[bt.NodeType(first)] {
		receiver = bt.NodeText(first)
	}
	callee = lastIdentifier(bt, target)
	if receiver == callee {
		receiver = ""
	}
	return callee, receiver
}

func firstNamedChild(node *gotreesitter.Node) *gotreesitter.Node {
	for i := 0; i < node.ChildCount(); i++ {
		if c := node.Child(i); c != nil && c.IsNamed() {
			return c
		}
	}
	return nil
}

func lastIdentifier(bt *gotreesitter.BoundTree, node *gotreesitter.Node) string {
	if identifierNodeTypes[bt.NodeType(node)] {
		return bt.NodeText(node)
	}
	for i := node.ChildCount() - 1; i >= 0; i-- {
		c := node.Child(i)
		if c == nil || !c.IsNamed() {
			continue
		}
		if name := lastIdentifier(bt, c); name != "" {
			return name
		}
	}
	return ""
}

// enclosingEntityKey returns the identity key of the declaration entity owning
// pos. When an oversized declaration is split into a header chunk plus child
// sub-chunks, calls inside a sub-chunk match that sub-chunk; calls in gaps
// inside the parent body still resolve to the parent declaration header.
func enclosingEntityKey(el *EntityList, pos uint32) string {
	best := ""
	var bestSize uint32 = ^uint32(0)
	for i := range el.Entities {
		e := &el.Entities[i]
		if e.Kind != KindDeclaration {
			continue
		}
		if pos >= e.StartByte && pos < e.EndByte {
			if size := e.EndByte - e.StartByte; size < bestSize {
				bestSize = size
				best = e.IdentityKey()
			}
		}
	}
	if best != "" {
		return best
	}
	// If pos falls inside an interstitial between sub-chunks of a split parent,
	// attribute to the nearest preceding top-level declaration.
	for i := len(el.Entities) - 1; i >= 0; i-- {
		e := &el.Entities[i]
		if e.Kind == KindDeclaration && e.SubChunkKind == "" && e.StartByte <= pos {
			return e.IdentityKey()
		}
	}
	return ""
}

type lineOffsets []uint32

func buildLineOffsets(source []byte) lineOffsets {
	offs := make([]uint32, 1, len(source)/40+2)
	offs[0] = 0
	for i, b := range source {
		if b == '\n' && i+1 <= len(source) {
			offs = append(offs, uint32(i+1))
		}
	}
	return offs
}

func (lo lineOffsets) lineAt(bytePos uint32) int {
	if len(lo) <= 1 || bytePos == 0 {
		return 1
	}
	idx := sort.Search(len(lo), func(i int) bool {
		return lo[i] > bytePos
	})
	if idx <= 0 {
		return 1
	}
	return idx
}
