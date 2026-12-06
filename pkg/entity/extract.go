package entity

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	gotreesitter "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
	classify "m31labs.dev/canopy/pkg/lang/treesitter"
)

// ErrDataFormatSkipped is returned when extraction is skipped because the file
// is a large data format file (JSON, YAML, TOML, etc.) above the size threshold.
var ErrDataFormatSkipped = errors.New("data format file skipped")

// ExtractOptions configures optional behaviour for ExtractWithOptions.
type ExtractOptions struct {
	// ForceEntities bypasses the data format size denylist and always extracts.
	ForceEntities bool
	// DisableSubChunking disables splitting oversized declarations into sub-chunks.
	DisableSubChunking bool
	// SubChunkLineThreshold overrides DefaultSubChunkLineThreshold when > 0.
	SubChunkLineThreshold int
	// SubChunkByteThreshold overrides DefaultSubChunkByteThreshold when > 0.
	SubChunkByteThreshold int
}

// Aliases for the shared node type classification maps.
var (
	importTypes         = classify.ImportNodeTypes
	declarationTypes    = classify.DeclarationNodeTypes
	preambleTypes       = classify.PreambleNodeTypes
	commentTypes        = classify.CommentNodeTypes
	nameIdentifierTypes = classify.NameIdentifierTypes
)

type classifiedNode struct {
	node           *gotreesitter.Node
	kind           EntityKind
	start          uint32
	end            uint32
	declKind       string
	name           string
	receiver       string
	signature      string
	isSubChunk     bool
	isSubContainer bool
	subKind        string
	subLabel       string
}

// Extract parses source using tree-sitter and returns an EntityList
// containing structural entities. The critical invariant is that
// concatenating all entity bodies reproduces the original source exactly.
func Extract(filename string, source []byte) (*EntityList, error) {
	return extractImpl(filename, source, ExtractOptions{})
}

// ExtractWithOptions is like Extract but accepts ExtractOptions for additional
// control (e.g. forcing extraction of data format files above the size threshold).
func ExtractWithOptions(filename string, source []byte, opts ExtractOptions) (*EntityList, error) {
	return extractImpl(filename, source, opts)
}

func extractImpl(filename string, source []byte, opts ExtractOptions) (*EntityList, error) {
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
		return el, nil
	}

	bt, err := parseFilePooled(filename, source)
	if err != nil {
		return nil, fmt.Errorf("parse error: %w", err)
	}
	defer bt.Release()

	return extractFromBoundTree(el, source, bt, opts)
}

func extractFromBoundTree(el *EntityList, source []byte, bt *gotreesitter.BoundTree, opts ExtractOptions) (*EntityList, error) {
	root := bt.RootNode()
	if root != nil && root.HasError() {
		el.HasSyntaxErrors = true
	}
	childCount := 0
	if root != nil {
		childCount = root.ChildCount()
	}

	if childCount == 0 {
		// Source is non-empty but no children — treat entire source as interstitial.
		e := makeEntity(KindInterstitial, source, 0, uint32(len(source)), 0, 0)
		el.Entities = append(el.Entities, e)
		return el, nil
	}

	// Collect classified nodes from root's immediate children.
	var nodes []classifiedNode

	for i := 0; i < childCount; i++ {
		child := root.Child(i)
		childType := bt.NodeType(child)
		// Some TypeScript parses surface "class" as a token plus adjacent
		// identifier instead of a single class_declaration node. Synthesize a
		// class declaration entity so class-level identity remains available.
		if childType == "class" && i+1 < childCount {
			next := root.Child(i + 1)
			if next != nil && bt.NodeType(next) == "identifier" {
				nodes = append(nodes, classifiedNode{
					kind:     KindDeclaration,
					start:    child.StartByte(),
					end:      child.EndByte(),
					declKind: "class_declaration",
					name:     bt.NodeText(next),
				})
				continue
			}
		}

		kind := classifyNode(bt, child)
		if kind == KindDeclaration && isContainerDeclaration(bt.NodeType(child)) {
			nested := collectNestedDeclarationNodes(bt, child)
			if len(nested) > 0 {
				sort.Slice(nested, func(i, j int) bool {
					return nested[i].StartByte() < nested[j].StartByte()
				})

				// Preserve class/interface identity by emitting a declaration
				// entity for the container header before flattened members.
				containerStart := child.StartByte()
				containerEnd := nested[0].StartByte()
				if containerEnd < containerStart {
					containerEnd = containerStart
				}
				name, receiver := extractNameAndReceiver(bt, child)
				nodes = append(nodes, classifiedNode{
					kind:     KindDeclaration,
					start:    containerStart,
					end:      containerEnd,
					declKind: bt.NodeType(child),
					name:     name,
					receiver: receiver,
				})

				for _, n := range nested {
					nodes = append(nodes, classifiedNode{node: n, kind: KindDeclaration})
				}
				continue
			}
		}
		if kind == KindDeclaration && !isContainerDeclaration(bt.NodeType(child)) && shouldSubChunkDeclaration(child, opts) {
			subs := collectSubDeclarationChunks(bt, child, child.StartByte())
			if len(subs) >= 2 {
				name, receiver := extractNameAndReceiver(bt, child)
				fullSig := declarationSignature(source[child.StartByte():child.EndByte()])
				nodes = append(nodes, classifiedNode{
					kind:           KindDeclaration,
					start:          child.StartByte(),
					end:            subs[0].start,
					declKind:       bt.NodeType(child),
					name:           name,
					receiver:       receiver,
					signature:      fullSig,
					isSubContainer: true,
				})
				for _, sc := range subs {
					nodes = append(nodes, classifiedNode{
						node:       sc.node,
						kind:       KindDeclaration,
						start:      sc.start,
						end:        sc.end,
						declKind:   sc.declKind,
						name:       sc.name,
						isSubChunk: true,
						subKind:    sc.subKind,
						subLabel:   sc.label,
					})
				}
				if lastEnd := subs[len(subs)-1].end; lastEnd < child.EndByte() {
					nodes = append(nodes, classifiedNode{
						kind:       KindInterstitial,
						start:      lastEnd,
						end:        child.EndByte(),
						isSubChunk: true,
						subKind:    "closing",
					})
				}
				continue
			}
		}
		if kind == KindInterstitial {
			nested := collectNestedDeclarationNodes(bt, child)
			if len(nested) > 0 {
				for _, n := range nested {
					nodes = append(nodes, classifiedNode{node: n, kind: KindDeclaration})
				}
				continue
			}
		}
		nodes = append(nodes, classifiedNode{node: child, kind: kind})
	}
	hasStructuralNode := false
	for _, node := range nodes {
		if node.kind != KindInterstitial {
			hasStructuralNode = true
			break
		}
	}
	if !hasStructuralNode {
		return nil, fmt.Errorf("unsupported file type: %s", el.Path)
	}
	el.Entities = append(el.Entities, buildCoveringEntities(source, nodes, bt)...)
	if el.Language != "" {
		for i := range el.Entities {
			if el.Entities[i].Kind == KindDeclaration {
				el.Entities[i].SkeletonHash = ComputeSkeletonHashForLanguage(el.Language, el.Entities[i].Body)
			}
		}
	}

	assignIdentityOrdinals(el)
	// Set PrevEntityKey/NextEntityKey on interstitials.
	setInterstitialNeighborKeys(el)

	return el, nil
}

// buildCoveringEntities turns classified nodes into a gap-filled entity slice
// whose bodies concatenate to source. Extracted as a seam so the byte-coverage
// invariant can be unit-tested directly with crafted ranges.
func buildCoveringEntities(source []byte, nodes []classifiedNode, bt *gotreesitter.BoundTree) []Entity {
	sort.Slice(nodes, func(i, j int) bool {
		li, ei := classifiedNodeRange(nodes[i])
		lj, ej := classifiedNodeRange(nodes[j])
		if li == lj {
			return ei < ej
		}
		return li < lj
	})

	out := make([]Entity, 0, len(nodes)*2+1)
	var cursor uint32 // tracks current position in source

	for _, cn := range nodes {
		startByte, endByte := classifiedNodeRange(cn)
		// Defensive clamp: never overlap already-covered bytes or move the
		// cursor backward. This makes byte-for-byte reconstruction unconditional
		// even if the parser yields overlapping or out-of-order sibling ranges.
		if startByte < cursor {
			startByte = cursor
		}
		if endByte < startByte {
			endByte = startByte
		}

		// Fill gap before this node as interstitial.
		if startByte > cursor {
			out = append(out, makeEntity(KindInterstitial, source, cursor, startByte, 0, 0))
		}

		// Create the entity for this node.
		e := makeEntity(cn.kind, source, startByte, endByte, 0, 0)
		if cn.node != nil {
			e.DeclKind = bt.NodeType(cn.node)
		} else {
			e.DeclKind = cn.declKind
		}

		if cn.kind == KindInterstitial && cn.isSubChunk && cn.subKind != "" {
			e.SubChunkKind = cn.subKind
		}

		// Extract name and receiver for declarations.
		if cn.kind == KindDeclaration {
			if cn.isSubChunk {
				e.Name = cn.name
				e.DeclKind = cn.declKind
				e.SubChunkKind = cn.subKind
				e.SubChunkLabel = cn.subLabel
				e.Signature = declarationSignature(e.Body)
			} else if cn.node != nil {
				e.Name, e.Receiver = extractNameAndReceiver(bt, cn.node)
				e.Signature = declarationSignature(e.Body)
			} else {
				e.Name, e.Receiver = cn.name, cn.receiver
				if cn.signature != "" {
					e.Signature = cn.signature
				} else {
					e.Signature = declarationSignature(e.Body)
				}
			}
			e.ComputeHash()
		}

		// Set line numbers from tree-sitter points (0-indexed rows).
		if cn.node != nil {
			e.StartLine = int(cn.node.StartPoint().Row) + 1
			e.EndLine = int(cn.node.EndPoint().Row) + 1
		} else {
			e.StartLine = lineNumberAtByte(source, startByte)
			e.EndLine = lineNumberAtByte(source, endByte)
		}

		out = append(out, e)
		cursor = endByte
	}

	// Fill trailing gap as interstitial.
	if cursor < uint32(len(source)) {
		out = append(out, makeEntity(KindInterstitial, source, cursor, uint32(len(source)), 0, 0))
	}
	return out
}

// classifyNode determines the EntityKind for a root-level tree-sitter node.
func classifyNode(bt *gotreesitter.BoundTree, node *gotreesitter.Node) EntityKind {
	nodeType := bt.NodeType(node)

	if preambleTypes[nodeType] {
		return KindPreamble
	}
	if importTypes[nodeType] {
		return KindImportBlock
	}
	if isDeclarationNode(bt, node) {
		return KindDeclaration
	}
	if commentTypes[nodeType] {
		return KindInterstitial
	}

	return KindInterstitial
}

func isDeclarationNode(bt *gotreesitter.BoundTree, node *gotreesitter.Node) bool {
	nodeType := bt.NodeType(node)
	if declarationTypes[nodeType] {
		return true
	}
	// Some grammars use node names not covered by the shared table.
	if nodeType == "method_definition" {
		return true
	}
	if !node.IsNamed() || !looksLikeDeclarationNodeType(nodeType) {
		return false
	}
	return hasNameIdentifierDescendant(bt, node)
}

func looksLikeDeclarationNodeType(nodeType string) bool {
	return strings.Contains(nodeType, "declaration") ||
		strings.Contains(nodeType, "definition")
}

func hasNameIdentifierDescendant(bt *gotreesitter.BoundTree, node *gotreesitter.Node) bool {
	return hasNameIdentifierImpl(bt, node, 0)
}

func hasNameIdentifierImpl(bt *gotreesitter.BoundTree, node *gotreesitter.Node, depth int) bool {
	if depth > maxTreeDepth {
		return false
	}
	for i := 0; i < node.ChildCount(); i++ {
		child := node.Child(i)
		if child == nil {
			continue
		}
		childType := bt.NodeType(child)
		if nameIdentifierTypes[childType] {
			return true
		}
		if hasNameIdentifierImpl(bt, child, depth+1) {
			return true
		}
	}
	return false
}

var containerDeclarationNodeTypes = map[string]bool{
	"class_definition":      true,
	"class_declaration":     true,
	"interface_declaration": true,
	"struct_declaration":    true,
	"struct_item":           true,
	"enum_declaration":      true,
	"enum_item":             true,
	"trait_declaration":     true,
	"trait_item":            true,
	"impl_item":             true,
	"object_declaration":    true,
	"record_declaration":    true,
	"protocol_declaration":  true,
}

func isContainerDeclaration(nodeType string) bool {
	return containerDeclarationNodeTypes[nodeType]
}

const maxTreeDepth = 200

func collectNestedDeclarationNodes(bt *gotreesitter.BoundTree, node *gotreesitter.Node) []*gotreesitter.Node {
	return collectNestedDeclNodesImpl(bt, node, 0)
}

func collectNestedDeclNodesImpl(bt *gotreesitter.BoundTree, node *gotreesitter.Node, depth int) []*gotreesitter.Node {
	if depth > maxTreeDepth {
		return nil
	}
	var out []*gotreesitter.Node
	for i := 0; i < node.ChildCount(); i++ {
		child := node.Child(i)
		if child == nil {
			continue
		}
		if isDeclarationNode(bt, child) {
			childType := bt.NodeType(child)
			if isContainerDeclaration(childType) {
				nested := collectNestedDeclNodesImpl(bt, child, depth+1)
				if len(nested) > 0 {
					out = append(out, nested...)
					continue
				}
			}
			out = append(out, child)
			continue
		}
		out = append(out, collectNestedDeclNodesImpl(bt, child, depth+1)...)
	}
	return out
}

// extractNameAndReceiver extracts the declaration name and optional receiver
// from a tree-sitter node based on its type.
func extractNameAndReceiver(bt *gotreesitter.BoundTree, node *gotreesitter.Node) (name, receiver string) {
	nodeType := bt.NodeType(node)

	switch nodeType {
	case "method_declaration":
		// Go method: children are [parameter_list(receiver), field_identifier(name), parameter_list(params), block]
		return extractGoMethodNameReceiver(bt, node)

	case "function_declaration", "function_definition", "function_item":
		// For C/C++ function_definition, the identifier is nested inside
		// a function_declarator child rather than being a direct child.
		name = extractFirstIdentifierName(bt, node)
		if name == "" {
			name = extractDeclaratorName(bt, node)
		}
		return name, ""

	case "type_declaration":
		// Go: type_declaration -> type_spec -> type_identifier
		return extractGoTypeName(bt, node), ""

	case "class_definition", "class_declaration":
		return extractFirstIdentifierName(bt, node), ""

	case "struct_item", "struct_declaration", "enum_item", "enum_declaration", "trait_item", "trait_declaration", "impl_item":
		return extractFirstIdentifierName(bt, node), ""

	case "interface_declaration", "protocol_declaration", "record_declaration", "object_declaration":
		return extractFirstIdentifierName(bt, node), ""

	case "var_declaration":
		return extractGoVarConstName(bt, node), ""

	case "const_declaration":
		return extractGoVarConstName(bt, node), ""

	case "decorated_definition":
		// Python: decorated_definition wraps function_definition or class_definition
		return extractDecoratedName(bt, node), ""

	case "export_statement":
		// TypeScript/JS: export_statement wraps a declaration
		return extractExportName(bt, node), ""

	case "lexical_declaration":
		return extractFirstIdentifierName(bt, node), ""

	case "short_var_declaration":
		return extractFirstIdentifierName(bt, node), ""

	default:
		// Generic fallback: look for first identifier-like named child
		return extractFirstIdentifierName(bt, node), ""
	}
}

// extractDeclaratorName looks for a function_declarator (or similar declarator)
// child and extracts the identifier from it. This handles C/C++ where the name
// is nested inside a declarator node rather than being a direct child.
func extractDeclaratorName(bt *gotreesitter.BoundTree, node *gotreesitter.Node) string {
	declaratorTypes := map[string]bool{
		"function_declarator": true,
		"init_declarator":     true,
	}
	for i := 0; i < node.NamedChildCount(); i++ {
		child := node.NamedChild(i)
		childType := bt.NodeType(child)
		if declaratorTypes[childType] {
			return extractFirstIdentifierName(bt, child)
		}
	}
	return ""
}

// extractFirstIdentifierName finds the first named child that looks like an
// identifier and returns its text.
func extractFirstIdentifierName(bt *gotreesitter.BoundTree, node *gotreesitter.Node) string {
	return extractFirstIdentifierNameImpl(bt, node, 0)
}

func extractFirstIdentifierNameImpl(bt *gotreesitter.BoundTree, node *gotreesitter.Node, depth int) string {
	if depth > maxTreeDepth {
		return ""
	}
	for i := 0; i < node.ChildCount(); i++ {
		child := node.Child(i)
		if child == nil {
			continue
		}
		childType := bt.NodeType(child)
		if nameIdentifierTypes[childType] {
			return bt.NodeText(child)
		}
		if nested := extractFirstIdentifierNameImpl(bt, child, depth+1); nested != "" {
			return nested
		}
	}
	return ""
}

// extractGoMethodNameReceiver extracts name and receiver from a Go method_declaration.
// Structure: func (receiver) name(params) [result] body
// Named children: [parameter_list(receiver), field_identifier(name), parameter_list(params), ...]
func extractGoMethodNameReceiver(bt *gotreesitter.BoundTree, node *gotreesitter.Node) (name, receiver string) {
	seenFirstParamList := false
	for i := 0; i < node.NamedChildCount(); i++ {
		child := node.NamedChild(i)
		childType := bt.NodeType(child)

		if childType == "parameter_list" && !seenFirstParamList {
			// First parameter_list is the receiver
			receiver = extractReceiverText(bt, child)
			seenFirstParamList = true
			continue
		}
		if childType == "field_identifier" {
			name = bt.NodeText(child)
			break
		}
		if nameIdentifierTypes[childType] {
			name = bt.NodeText(child)
			break
		}
	}
	return
}

// extractReceiverText extracts a clean receiver representation from a parameter_list.
// E.g., "(t T)" -> "t T", "(t *T)" -> "t *T"
func extractReceiverText(bt *gotreesitter.BoundTree, paramList *gotreesitter.Node) string {
	// Look for a parameter_declaration child
	for i := 0; i < paramList.NamedChildCount(); i++ {
		child := paramList.NamedChild(i)
		childType := bt.NodeType(child)
		if childType == "parameter_declaration" {
			return bt.NodeText(child)
		}
	}
	// Fallback: return the inner text (strip parens)
	text := bt.NodeText(paramList)
	if len(text) >= 2 && text[0] == '(' && text[len(text)-1] == ')' {
		return text[1 : len(text)-1]
	}
	return text
}

// extractGoTypeName extracts the name from a Go type_declaration.
// Structure: type_declaration -> type_spec -> type_identifier
func extractGoTypeName(bt *gotreesitter.BoundTree, node *gotreesitter.Node) string {
	for i := 0; i < node.NamedChildCount(); i++ {
		child := node.NamedChild(i)
		childType := bt.NodeType(child)
		if childType == "type_spec" {
			// type_spec has type_identifier as first named child
			for j := 0; j < child.NamedChildCount(); j++ {
				gc := child.NamedChild(j)
				gcType := bt.NodeType(gc)
				if gcType == "type_identifier" {
					return bt.NodeText(gc)
				}
			}
		}
	}
	return extractFirstIdentifierName(bt, node)
}

// extractGoVarConstName extracts the name from var_declaration or const_declaration.
// Structure: var_declaration -> var_spec -> identifier
// Or: const_declaration -> const_spec -> identifier
func extractGoVarConstName(bt *gotreesitter.BoundTree, node *gotreesitter.Node) string {
	for i := 0; i < node.NamedChildCount(); i++ {
		child := node.NamedChild(i)
		childType := bt.NodeType(child)
		if childType == "var_spec" || childType == "const_spec" {
			return extractFirstIdentifierName(bt, child)
		}
	}
	return extractFirstIdentifierName(bt, node)
}

// extractDecoratedName extracts the name from a Python decorated_definition.
// It wraps function_definition or class_definition.
func extractDecoratedName(bt *gotreesitter.BoundTree, node *gotreesitter.Node) string {
	for i := 0; i < node.NamedChildCount(); i++ {
		child := node.NamedChild(i)
		childType := bt.NodeType(child)
		if childType == "function_definition" || childType == "class_definition" {
			return extractFirstIdentifierName(bt, child)
		}
	}
	return extractFirstIdentifierName(bt, node)
}

// extractExportName extracts the name from an export_statement.
// TypeScript/JS: export_statement wraps function_declaration, class_declaration, etc.
func extractExportName(bt *gotreesitter.BoundTree, node *gotreesitter.Node) string {
	for i := 0; i < node.NamedChildCount(); i++ {
		child := node.NamedChild(i)
		childType := bt.NodeType(child)
		if declarationTypes[childType] {
			n, _ := extractNameAndReceiver(bt, child)
			return n
		}
		// Also check for identifier directly
		if nameIdentifierTypes[childType] {
			return bt.NodeText(child)
		}
	}
	return extractFirstIdentifierName(bt, node)
}

func classifiedNodeRange(cn classifiedNode) (uint32, uint32) {
	if cn.node != nil {
		return cn.node.StartByte(), cn.node.EndByte()
	}
	return cn.start, cn.end
}

func declarationSignature(body []byte) string {
	text := strings.TrimSpace(string(body))
	if text == "" {
		return ""
	}
	if idx := strings.Index(text, "{"); idx >= 0 {
		text = strings.TrimSpace(text[:idx])
	}
	if idx := strings.Index(text, "\n"); idx >= 0 {
		text = strings.TrimSpace(text[:idx])
	}
	return strings.Join(strings.Fields(text), " ")
}

func assignIdentityOrdinals(el *EntityList) {
	counters := make(map[string]int)
	currentParentKey := ""
	for i := range el.Entities {
		ent := &el.Entities[i]
		if ent.SubChunkKind != "" && ent.ParentKey == "" {
			ent.ParentKey = currentParentKey
		}
		base := identityBaseKey(ent)
		if base == "" {
			continue
		}
		ent.Ordinal = counters[base]
		counters[base]++
		if ent.Kind == KindDeclaration && ent.SubChunkKind == "" {
			currentParentKey = ent.IdentityKey()
		}
	}
}

func identityBaseKey(e *Entity) string {
	switch e.Kind {
	case KindPreamble:
		return "preamble"
	case KindImportBlock:
		return "import_block"
	case KindDeclaration:
		if e.SubChunkKind != "" && e.ParentKey != "" {
			return fmt.Sprintf("%s#sub:%s:%s", e.ParentKey, e.SubChunkKind, e.SubChunkLabel)
		}
		// Must mirror IdentityKey's declaration components (minus Ordinal) so
		// overloads sharing a name/kind/receiver are counted together and get
		// distinct ordinals. Signature is excluded — see IdentityKey.
		return fmt.Sprintf("decl:%s:%s:%s", e.DeclKind, e.Receiver, e.Name)
	default:
		return ""
	}
}

func lineNumberAtByte(source []byte, bytePos uint32) int {
	if bytePos == 0 {
		return 1
	}
	if int(bytePos) > len(source) {
		bytePos = uint32(len(source))
	}
	line := 1
	for i := uint32(0); i < bytePos; i++ {
		if source[i] == '\n' {
			line++
		}
	}
	return line
}

// makeEntity creates an Entity with body bytes, hash, and byte range.
func makeEntity(kind EntityKind, source []byte, startByte, endByte uint32, startLine, endLine int) Entity {
	body := source[startByte:endByte]
	e := Entity{
		Kind:      kind,
		Body:      body,
		StartByte: startByte,
		EndByte:   endByte,
		StartLine: startLine,
		EndLine:   endLine,
	}
	e.ComputeHash()
	return e
}

// setInterstitialNeighborKeys populates PrevEntityKey and NextEntityKey on
// interstitial entities by looking at their non-interstitial neighbors.
func setInterstitialNeighborKeys(el *EntityList) {
	entities := el.Entities
	for i := range entities {
		if entities[i].Kind != KindInterstitial {
			continue
		}

		// Find previous non-interstitial entity
		for j := i - 1; j >= 0; j-- {
			if entities[j].Kind != KindInterstitial {
				entities[i].PrevEntityKey = entities[j].IdentityKey()
				break
			}
		}

		// Find next non-interstitial entity
		for j := i + 1; j < len(entities); j++ {
			if entities[j].Kind != KindInterstitial {
				entities[i].NextEntityKey = entities[j].IdentityKey()
				break
			}
		}
	}
}
