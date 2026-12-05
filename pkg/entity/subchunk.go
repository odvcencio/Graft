package entity

import (
	"sort"
	"strings"

	gotreesitter "github.com/odvcencio/gotreesitter"
)

const (
	// DefaultSubChunkLineThreshold is the minimum declaration span in lines
	// before sub-declaration AST chunking activates.
	DefaultSubChunkLineThreshold = 120
	// DefaultSubChunkByteThreshold is the minimum declaration size in bytes
	// before sub-declaration AST chunking activates.
	DefaultSubChunkByteThreshold = 4096
)

var switchCaseNodeTypes = map[string]bool{
	"expression_case":    true, // Go
	"type_case":          true, // Go type switch
	"communication_case": true, // Go select
	"default_case":       true, // Go
	"switch_case":        true, // JS/TS/Java
	"switch_default":     true, // JS/TS
	"case_statement":     true, // C/C++
	"case_pattern":       true, // Python match
	"case_clause":        true, // Python/Ruby/Bash
	"match_arm":          true, // Rust
}

var subtestRunnerNames = map[string]bool{
	"Run":      true, // Go t.Run / b.Run
	"describe": true, // JS/TS
	"it":       true, // JS/TS
	"test":     true, // JS/TS
}

type subChunkCandidate struct {
	node     *gotreesitter.Node
	start    uint32
	end      uint32
	declKind string
	name     string
	subKind  string
	label    string
}

func shouldSubChunkDeclaration(node *gotreesitter.Node, opts ExtractOptions) bool {
	if opts.DisableSubChunking || node == nil {
		return false
	}
	lineThresh := opts.SubChunkLineThreshold
	if lineThresh <= 0 {
		lineThresh = DefaultSubChunkLineThreshold
	}
	byteThresh := opts.SubChunkByteThreshold
	if byteThresh <= 0 {
		byteThresh = DefaultSubChunkByteThreshold
	}

	byteLen := int(node.EndByte() - node.StartByte())
	lineSpan := int(node.EndPoint().Row-node.StartPoint().Row) + 1
	return lineSpan > lineThresh || byteLen > byteThresh
}

// collectSubDeclarationChunks inspects an oversized non-container declaration
// (such as a large function or test suite) and decomposes independent AST
// constructs—switch/match arms, subtests (t.Run/describe/it), or nested local
// function declarations—into non-overlapping child chunks.
//
// Returns nil if fewer than 2 non-overlapping sub-chunks exist, leaving the
// declaration intact as a single entity.
func collectSubDeclarationChunks(bt *gotreesitter.BoundTree, declNode *gotreesitter.Node, declStart uint32) []subChunkCandidate {
	var raw []subChunkCandidate

	var walk func(n *gotreesitter.Node, depth int)
	walk = func(n *gotreesitter.Node, depth int) {
		if n == nil || depth > maxTreeDepth {
			return
		}
		nt := bt.NodeType(n)

		// 1. Switch / match / select case arms (top-most within the function;
		// do not split nested switches inside an already-captured arm).
		if switchCaseNodeTypes[nt] && n.StartByte() > declStart {
			label := normalizeSubChunkLabel(extractCaseHeaderLabel(bt, n))
			raw = append(raw, subChunkCandidate{
				node:     n,
				start:    n.StartByte(),
				end:      n.EndByte(),
				declKind: nt,
				name:     label,
				subKind:  "case",
				label:    label,
			})
			return
		}

		// 2. Subtest invocations: t.Run("name", ...), describe("name", ...), it("name", ...)
		if callNodeTypes[nt] && n.StartByte() > declStart {
			if subName, ok := extractSubtestCallLabel(bt, n); ok {
				spanNode := enclosingStatementOrSelf(bt, n, declStart)
				label := normalizeSubChunkLabel(subName)
				raw = append(raw, subChunkCandidate{
					node:     spanNode,
					start:    spanNode.StartByte(),
					end:      spanNode.EndByte(),
					declKind: nt,
					name:     subName,
					subKind:  "subtest",
					label:    label,
				})
				return
			}
		}

		// 3. Nested named function definitions (e.g. Python nested def, Rust inner fn, JS inner function)
		if depth > 0 && (nt == "function_definition" || nt == "function_declaration" || nt == "function_item") && n.StartByte() > declStart {
			innerName := extractFirstIdentifierName(bt, n)
			if innerName != "" {
				label := normalizeSubChunkLabel(innerName)
				raw = append(raw, subChunkCandidate{
					node:     n,
					start:    n.StartByte(),
					end:      n.EndByte(),
					declKind: nt,
					name:     innerName,
					subKind:  "local_decl",
					label:    label,
				})
				return
			}
		}

		for i := 0; i < n.ChildCount(); i++ {
			walk(n.Child(i), depth+1)
		}
	}

	for i := 0; i < declNode.ChildCount(); i++ {
		walk(declNode.Child(i), 1)
	}

	if len(raw) < 2 {
		return nil
	}

	sort.Slice(raw, func(i, j int) bool {
		if raw[i].start == raw[j].start {
			return raw[i].end < raw[j].end
		}
		return raw[i].start < raw[j].start
	})

	// Filter to strictly non-overlapping spans after declStart.
	filtered := make([]subChunkCandidate, 0, len(raw))
	cursor := declStart
	for _, c := range raw {
		if c.start <= declStart || c.start < cursor || c.end <= c.start {
			continue
		}
		filtered = append(filtered, c)
		cursor = c.end
	}
	if len(filtered) < 2 {
		return nil
	}
	return filtered
}

func enclosingStatementOrSelf(bt *gotreesitter.BoundTree, n *gotreesitter.Node, minStart uint32) *gotreesitter.Node {
	if p := n.Parent(); p != nil {
		pt := bt.NodeType(p)
		if (pt == "expression_statement" || pt == "statement") && p.StartByte() > minStart {
			return p
		}
	}
	return n
}

func extractCaseHeaderLabel(bt *gotreesitter.BoundTree, caseNode *gotreesitter.Node) string {
	text := bt.NodeText(caseNode)
	if idx := strings.IndexAny(text, ":\n{"); idx >= 0 {
		text = text[:idx]
	}
	if idx := strings.Index(text, "=>"); idx >= 0 {
		text = text[:idx]
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return bt.NodeType(caseNode)
	}
	return text
}

func extractSubtestCallLabel(bt *gotreesitter.BoundTree, callNode *gotreesitter.Node) (string, bool) {
	callee := calleeName(bt, callNode)
	if !subtestRunnerNames[callee] {
		return "", false
	}
	// Find arguments child and extract first string literal argument.
	for i := 0; i < callNode.ChildCount(); i++ {
		c := callNode.Child(i)
		if c == nil {
			continue
		}
		ct := bt.NodeType(c)
		if ct == "argument_list" || ct == "arguments" {
			if lit := firstStringLiteralText(bt, c, 0); lit != "" {
				return lit, true
			}
		}
	}
	return "", false
}

func firstStringLiteralText(bt *gotreesitter.BoundTree, n *gotreesitter.Node, depth int) string {
	if n == nil || depth > 4 {
		return ""
	}
	nt := bt.NodeType(n)
	if strings.Contains(nt, "string") && !strings.Contains(nt, "interpolation") {
		raw := strings.TrimSpace(bt.NodeText(n))
		raw = strings.Trim(raw, "\"'`")
		if raw != "" {
			return raw
		}
	}
	for i := 0; i < n.ChildCount(); i++ {
		if s := firstStringLiteralText(bt, n.Child(i), depth+1); s != "" {
			return s
		}
	}
	return ""
}

func normalizeSubChunkLabel(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "unnamed"
	}
	var b strings.Builder
	b.Grow(len(s))
	lastUnderscore := false
	for i := 0; i < len(s) && b.Len() < 64; i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '/' || c == '.' {
			b.WriteByte(c)
			lastUnderscore = false
		} else if !lastUnderscore {
			b.WriteByte('_')
			lastUnderscore = true
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "unnamed"
	}
	return out
}

// CollapseSubChunks merges any sub-chunked declarations whose parent key is in
// collapseKeys (or all sub-chunked declarations when collapseKeys == nil) back
// into their monolithic parent declaration while preserving byte-exact
// Reconstruct(collapsed) == Reconstruct(el).
func CollapseSubChunks(el *EntityList, collapseKeys map[string]bool) *EntityList {
	if el == nil || len(el.Entities) == 0 {
		return el
	}
	hasTarget := false
	for i := range el.Entities {
		pk := el.Entities[i].ParentKey
		if pk != "" && (collapseKeys == nil || collapseKeys[pk]) {
			hasTarget = true
			break
		}
	}
	if !hasTarget {
		return el
	}

	cp := *el
	out := make([]Entity, 0, len(el.Entities))
	n := len(el.Entities)
	for i := 0; i < n; {
		ent := el.Entities[i]
		key := ent.IdentityKey()
		if ent.Kind == KindDeclaration && ent.ParentKey == "" && (collapseKeys == nil || collapseKeys[key]) {
			// Find the last entity belonging to this parentKey (sub-chunks and interstitials
			// strictly inside the declaration's original byte span).
			lastSub := -1
			for j := i + 1; j < n; j++ {
				ej := el.Entities[j]
				if ej.ParentKey == key {
					lastSub = j
					continue
				}
				if ej.Kind == KindInterstitial {
					continue
				}
				break
			}
			if lastSub > i {
				endIdx := lastSub
				var combined []byte
				for k := i; k <= endIdx; k++ {
					combined = append(combined, el.Entities[k].Body...)
				}
				merged := ent
				merged.Body = combined
				merged.EndByte = el.Entities[endIdx].EndByte
				if el.Entities[endIdx].EndLine > merged.EndLine {
					merged.EndLine = el.Entities[endIdx].EndLine
				}
				merged.ComputeHash()
				if el.Language != "" {
					merged.SkeletonHash = ComputeSkeletonHashForLanguage(el.Language, merged.Body)
				}
				out = append(out, merged)
				i = endIdx + 1
				continue
			}
		}
		out = append(out, ent)
		i++
	}
	cp.Entities = out
	return &cp
}

// NormalizeSubChunkGranularity ensures that any declaration parent key which is
// sub-chunked in one EntityList and monolithic in another is collapsed back to
// its monolithic parent across all provided lists, eliminating 120-line/4KiB
// threshold discontinuities during 3-way merges and entity cherry-picks.
func NormalizeSubChunkGranularity(lists ...*EntityList) []*EntityList {
	hasSubs := make(map[string]bool)
	for _, el := range lists {
		if el == nil {
			continue
		}
		for i := range el.Entities {
			if pk := el.Entities[i].ParentKey; pk != "" {
				hasSubs[pk] = true
			}
		}
	}
	if len(hasSubs) == 0 {
		return lists
	}

	needCollapse := make(map[string]bool)
	for _, el := range lists {
		if el == nil {
			continue
		}
		listSubs := make(map[string]bool)
		listDecls := make(map[string]bool)
		for i := range el.Entities {
			e := &el.Entities[i]
			if e.ParentKey != "" {
				listSubs[e.ParentKey] = true
			} else if e.Kind == KindDeclaration {
				listDecls[e.IdentityKey()] = true
			}
		}
		for pk := range hasSubs {
			if listDecls[pk] && !listSubs[pk] {
				needCollapse[pk] = true
			}
		}
	}
	if len(needCollapse) == 0 {
		return lists
	}

	out := make([]*EntityList, len(lists))
	for i, el := range lists {
		out[i] = CollapseSubChunks(el, needCollapse)
	}
	return out
}
