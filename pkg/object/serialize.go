package object

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

const objectSerializationVersion = "1"

// maxCommitTimestamp is year 3000 in Unix seconds, used to reject absurd values.
const maxCommitTimestamp = 32503680000

// ---------------------------------------------------------------------------
// Blob
// ---------------------------------------------------------------------------

// MarshalBlob serializes a Blob to raw bytes (identity).
func MarshalBlob(b *Blob) []byte {
	// Keep zero-copy on write path to avoid doubling memory for large blobs.
	// Callers must treat returned bytes as immutable until write is complete.
	return b.Data
}

// UnmarshalBlob deserializes raw bytes into a Blob and copies input data.
// This preserves ownership semantics for callers that reuse input buffers.
func UnmarshalBlob(data []byte) (*Blob, error) {
	out := make([]byte, len(data))
	copy(out, data)
	return &Blob{Data: out}, nil
}

// UnmarshalBlobNoCopy deserializes raw bytes into a Blob without copying.
// The returned Blob aliases data; callers must keep data immutable while the
// Blob is in use.
func UnmarshalBlobNoCopy(data []byte) (*Blob, error) {
	return &Blob{Data: data}, nil
}

// ---------------------------------------------------------------------------
// TagObj
// ---------------------------------------------------------------------------

// MarshalTag serializes a TagObj:
//
//	version X
//	target H
//
//	<tag bytes>
func MarshalTag(t *TagObj) []byte {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "version %s\n", objectSerializationVersion)
	fmt.Fprintf(&buf, "target %s\n", t.TargetHash)
	buf.WriteByte('\n')
	buf.Write(t.Data)
	return buf.Bytes()
}

// UnmarshalTag parses a TagObj from its serialized form.
func UnmarshalTag(data []byte) (*TagObj, error) {
	idx := bytes.Index(data, []byte("\n\n"))
	if idx < 0 {
		return nil, fmt.Errorf("unmarshal tag: missing header/body separator")
	}
	header := string(data[:idx])
	body := data[idx+2:]

	out := &TagObj{
		Data: make([]byte, len(body)),
	}
	copy(out.Data, body)

	for _, line := range strings.Split(header, "\n") {
		key, val, ok := strings.Cut(line, " ")
		if !ok {
			return nil, fmt.Errorf("unmarshal tag: malformed header line %q", line)
		}
		switch key {
		case "version":
			if val != objectSerializationVersion {
				return nil, fmt.Errorf("unmarshal tag: unsupported version %q", val)
			}
		case "target":
			out.TargetHash = Hash(strings.TrimSpace(val))
		default:
			// Skip unknown keys for forward compatibility.
			continue
		}
	}
	if out.TargetHash == "" {
		return nil, fmt.Errorf("unmarshal tag: missing target hash")
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// EntityObj
// ---------------------------------------------------------------------------

func sanitizeHeaderLineValue(s string) string {
	if !strings.ContainsAny(s, "\r\n") {
		return s
	}
	return strings.Join(strings.Fields(s), " ")
}

// MarshalEntity serializes an EntityObj to a deterministic text format:
//
//	kind X
//	name Y
//	declkind Z
//	receiver R
//	bodyhash H
//	[optional v2 chunk metadata headers]
//
//	<body bytes>
func MarshalEntity(e *EntityObj) []byte {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "version %s\n", objectSerializationVersion)
	fmt.Fprintf(&buf, "kind %s\n", sanitizeHeaderLineValue(e.Kind))
	fmt.Fprintf(&buf, "name %s\n", sanitizeHeaderLineValue(e.Name))
	fmt.Fprintf(&buf, "declkind %s\n", sanitizeHeaderLineValue(e.DeclKind))
	fmt.Fprintf(&buf, "receiver %s\n", sanitizeHeaderLineValue(e.Receiver))
	fmt.Fprintf(&buf, "bodyhash %s\n", string(e.BodyHash))
	if e.IdentityKey != "" {
		fmt.Fprintf(&buf, "identity_key %s\n", sanitizeHeaderLineValue(e.IdentityKey))
	}
	if e.HasOrdinal || e.Ordinal != 0 {
		fmt.Fprintf(&buf, "ordinal %d\n", e.Ordinal)
	}
	if e.Signature != "" {
		fmt.Fprintf(&buf, "signature %s\n", sanitizeHeaderLineValue(e.Signature))
	}
	if e.SignatureHash != "" {
		fmt.Fprintf(&buf, "signature_hash %s\n", sanitizeHeaderLineValue(e.SignatureHash))
	}
	if e.SkeletonHash != "" {
		fmt.Fprintf(&buf, "skeleton_hash %s\n", sanitizeHeaderLineValue(e.SkeletonHash))
	}
	if e.ParentKey != "" {
		fmt.Fprintf(&buf, "parent_key %s\n", sanitizeHeaderLineValue(e.ParentKey))
	}
	if e.SubChunkKind != "" {
		fmt.Fprintf(&buf, "subchunk_kind %s\n", sanitizeHeaderLineValue(e.SubChunkKind))
	}
	if e.SubChunkLabel != "" {
		fmt.Fprintf(&buf, "subchunk_label %s\n", sanitizeHeaderLineValue(e.SubChunkLabel))
	}
	if e.PrevEntityKey != "" {
		fmt.Fprintf(&buf, "prev_key %s\n", sanitizeHeaderLineValue(e.PrevEntityKey))
	}
	if e.NextEntityKey != "" {
		fmt.Fprintf(&buf, "next_key %s\n", sanitizeHeaderLineValue(e.NextEntityKey))
	}
	if e.StartLine > 0 {
		fmt.Fprintf(&buf, "start_line %d\n", e.StartLine)
	}
	if e.EndLine > 0 {
		fmt.Fprintf(&buf, "end_line %d\n", e.EndLine)
	}
	buf.WriteByte('\n')
	buf.Write(e.Body)
	return buf.Bytes()
}

// UnmarshalEntity parses an EntityObj from its serialized form.
func UnmarshalEntity(data []byte) (*EntityObj, error) {
	// Split at the first blank line (double newline).
	idx := bytes.Index(data, []byte("\n\n"))
	if idx < 0 {
		return nil, fmt.Errorf("unmarshal entity: missing header/body separator")
	}
	header := string(data[:idx])
	body := data[idx+2:]

	e := &EntityObj{
		Body: make([]byte, len(body)),
	}
	copy(e.Body, body)

	for _, line := range strings.Split(header, "\n") {
		key, val, ok := strings.Cut(line, " ")
		if !ok {
			// Allow empty value (e.g. "receiver ")
			key = line
			val = ""
		}
		switch key {
		case "version":
			if val != objectSerializationVersion {
				return nil, fmt.Errorf("unmarshal entity: unsupported version %q", val)
			}
		case "kind":
			e.Kind = val
		case "name":
			e.Name = val
		case "declkind":
			e.DeclKind = val
		case "receiver":
			e.Receiver = val
		case "bodyhash":
			e.BodyHash = Hash(val)
		case "identity_key":
			e.IdentityKey = val
		case "ordinal":
			if ord, err := strconv.Atoi(strings.TrimSpace(val)); err == nil {
				e.Ordinal = ord
				e.HasOrdinal = true
			}
		case "signature":
			e.Signature = val
		case "signature_hash":
			e.SignatureHash = val
		case "skeleton_hash":
			e.SkeletonHash = val
		case "parent_key":
			e.ParentKey = val
		case "subchunk_kind":
			e.SubChunkKind = val
		case "subchunk_label":
			e.SubChunkLabel = val
		case "prev_key":
			e.PrevEntityKey = val
		case "next_key":
			e.NextEntityKey = val
		case "start_line":
			if ln, err := strconv.Atoi(strings.TrimSpace(val)); err == nil {
				e.StartLine = ln
			}
		case "end_line":
			if ln, err := strconv.Atoi(strings.TrimSpace(val)); err == nil {
				e.EndLine = ln
			}
		default:
			// Skip unknown keys for forward compatibility.
			continue
		}
	}
	return e, nil
}

// ---------------------------------------------------------------------------
// EntityListObj
// ---------------------------------------------------------------------------

// MarshalEntityList serializes an EntityListObj:
//
//	language X
//	path Y
//
//	hash1
//	hash2
//	...
func MarshalEntityList(el *EntityListObj) []byte {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "version %s\n", objectSerializationVersion)
	fmt.Fprintf(&buf, "language %s\n", el.Language)
	fmt.Fprintf(&buf, "path %s\n", el.Path)
	if el.BlobHash != "" {
		fmt.Fprintf(&buf, "blobhash %s\n", string(el.BlobHash))
	}
	if el.HasSyntaxErrors {
		fmt.Fprintf(&buf, "syntax_errors true\n")
	}
	if len(el.Diagnostics) > 0 {
		data, err := json.Marshal(el.Diagnostics)
		if err == nil {
			fmt.Fprintf(&buf, "diagnostics %s\n", base64.StdEncoding.EncodeToString(data))
		}
	}
	buf.WriteByte('\n')
	for _, h := range el.EntityRefs {
		fmt.Fprintf(&buf, "%s\n", string(h))
	}
	return buf.Bytes()
}

// UnmarshalEntityList parses an EntityListObj from its serialized form.
func UnmarshalEntityList(data []byte) (*EntityListObj, error) {
	idx := bytes.Index(data, []byte("\n\n"))
	if idx < 0 {
		return nil, fmt.Errorf("unmarshal entitylist: missing header/body separator")
	}
	header := string(data[:idx])
	body := string(data[idx+2:])

	el := &EntityListObj{}
	for _, line := range strings.Split(header, "\n") {
		key, val, ok := strings.Cut(line, " ")
		if !ok {
			return nil, fmt.Errorf("unmarshal entitylist: malformed header line %q", line)
		}
		switch key {
		case "version":
			if val != objectSerializationVersion {
				return nil, fmt.Errorf("unmarshal entitylist: unsupported version %q", val)
			}
		case "language":
			el.Language = val
		case "path":
			el.Path = val
		case "blobhash":
			el.BlobHash = Hash(strings.TrimSpace(val))
		case "syntax_errors":
			el.HasSyntaxErrors = strings.TrimSpace(val) == "true"
		case "diagnostics":
			data, err := base64.StdEncoding.DecodeString(val)
			if err != nil {
				return nil, fmt.Errorf("unmarshal entitylist: diagnostics decode: %w", err)
			}
			if err := json.Unmarshal(data, &el.Diagnostics); err != nil {
				return nil, fmt.Errorf("unmarshal entitylist: diagnostics unmarshal: %w", err)
			}
		default:
			// Skip unknown keys for forward compatibility.
			continue
		}
	}

	// Parse hash lines (skip empty trailing lines).
	if strings.TrimSpace(body) != "" {
		for _, line := range strings.Split(strings.TrimRight(body, "\n"), "\n") {
			line = strings.TrimSpace(line)
			if line != "" {
				el.EntityRefs = append(el.EntityRefs, Hash(line))
			}
		}
	}
	return el, nil
}

// ---------------------------------------------------------------------------
// TreeObj
// ---------------------------------------------------------------------------

// MarshalTree serializes a TreeObj. Entries are sorted by Name for
// deterministic output. Each entry is one line:
//
//	name mode blobhash entitylisthash subtreehash
//
// where mode is a Git-compatible mode string (e.g. 40000, 100644, 100755),
// and empty hashes are represented as "-".
func MarshalTree(tr *TreeObj) []byte {
	// Sort entries by Name for determinism.
	sorted := make([]TreeEntry, len(tr.Entries))
	copy(sorted, tr.Entries)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Name < sorted[j].Name
	})

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "version %s\n", objectSerializationVersion)
	for _, e := range sorted {
		mode := treeModeOrDefault(e)
		bh := hashOrDash(e.BlobHash)
		elh := hashOrDash(e.EntityListHash)
		sth := hashOrDash(e.SubtreeHash)
		fmt.Fprintf(&buf, "%s\t%s %s %s %s\n", e.Name, mode, bh, elh, sth)
	}
	return buf.Bytes()
}

func hashOrDash(h Hash) string {
	if h == "" {
		return "-"
	}
	return string(h)
}

func dashOrHash(s string) Hash {
	if s == "-" {
		return Hash("")
	}
	return Hash(s)
}

// UnmarshalTree parses a TreeObj from its serialized form.
func UnmarshalTree(data []byte) (*TreeObj, error) {
	tr := &TreeObj{}
	text := strings.TrimRight(string(data), "\n")
	if text == "" {
		return tr, nil
	}
	lines := strings.Split(text, "\n")
	if len(lines) > 0 {
		if key, val, ok := strings.Cut(lines[0], " "); ok && key == "version" {
			if val != objectSerializationVersion {
				return nil, fmt.Errorf("unmarshal tree: unsupported version %q", val)
			}
			lines = lines[1:]
		}
	}
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		// Try tab-delimited format first (new format supports names with spaces).
		var name, rest string
		if tabIdx := strings.IndexByte(line, '\t'); tabIdx >= 0 {
			name = line[:tabIdx]
			rest = line[tabIdx+1:]
		} else {
			// Legacy space-delimited format (names without spaces).
			parts := strings.SplitN(line, " ", 5)
			if len(parts) != 5 {
				return nil, fmt.Errorf("unmarshal tree: expected 5 fields, got %d in line %q", len(parts), line)
			}
			name = parts[0]
			rest = strings.Join(parts[1:], " ")
		}
		fields := strings.SplitN(rest, " ", 4)
		if len(fields) != 4 {
			return nil, fmt.Errorf("unmarshal tree: expected 4 fields after name in line %q", line)
		}
		mode := fields[0]
		blobHash := Hash(fields[1])
		entityListHash := Hash(fields[2])
		subtreeHash := Hash(fields[3])
		isDir, parsedMode, err := parseTreeMode(mode)
		if err != nil {
			return nil, fmt.Errorf("unmarshal tree: %w", err)
		}
		entry := TreeEntry{
			Name:           name,
			IsDir:          isDir,
			Mode:           parsedMode,
			BlobHash:       dashOrHash(string(blobHash)),
			EntityListHash: dashOrHash(string(entityListHash)),
			SubtreeHash:    dashOrHash(string(subtreeHash)),
		}
		if !entry.IsDir && entry.BlobHash == "" {
			return nil, fmt.Errorf("unmarshal tree: non-directory entry %q has empty blob hash", name)
		}
		tr.Entries = append(tr.Entries, entry)
	}
	return tr, nil
}

func treeModeOrDefault(e TreeEntry) string {
	if e.IsDir {
		return TreeModeDir
	}
	if strings.TrimSpace(e.Mode) == "" {
		return TreeModeFile
	}
	return e.Mode
}

func parseTreeMode(mode string) (bool, string, error) {
	// Backward compatibility for older serialized trees.
	switch mode {
	case "dir":
		return true, TreeModeDir, nil
	case "file":
		return false, TreeModeFile, nil
	}

	switch mode {
	case TreeModeDir:
		return true, TreeModeDir, nil
	case TreeModeFile:
		return false, TreeModeFile, nil
	case TreeModeExecutable:
		return false, TreeModeExecutable, nil
	case TreeModeModule:
		return false, TreeModeModule, nil
	default:
		return false, "", fmt.Errorf("unknown mode %q", mode)
	}
}

// ---------------------------------------------------------------------------
// CommitObj
// ---------------------------------------------------------------------------

// MarshalCommit serializes a CommitObj:
//
//	tree H
//	parent H               (zero or more)
//	author A
//	timestamp T
//	author_tz TZ           (optional)
//	committer C            (optional)
//	committer_timestamp T  (optional)
//	committer_tz TZ        (optional)
//	signature S            (optional)
//
//	message
func MarshalCommit(c *CommitObj) []byte {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "version %s\n", objectSerializationVersion)
	fmt.Fprintf(&buf, "tree %s\n", string(c.TreeHash))
	for _, p := range c.Parents {
		fmt.Fprintf(&buf, "parent %s\n", string(p))
	}
	fmt.Fprintf(&buf, "author %s\n", c.Author)
	fmt.Fprintf(&buf, "timestamp %d\n", c.Timestamp)
	if strings.TrimSpace(c.AuthorTimezone) != "" {
		fmt.Fprintf(&buf, "author_tz %s\n", c.AuthorTimezone)
	}
	if strings.TrimSpace(c.Committer) != "" {
		fmt.Fprintf(&buf, "committer %s\n", c.Committer)
	}
	if c.CommitterTimestamp != 0 {
		fmt.Fprintf(&buf, "committer_timestamp %d\n", c.CommitterTimestamp)
	}
	if strings.TrimSpace(c.CommitterTimezone) != "" {
		fmt.Fprintf(&buf, "committer_tz %s\n", c.CommitterTimezone)
	}
	if strings.TrimSpace(c.Signature) != "" {
		fmt.Fprintf(&buf, "signature %s\n", c.Signature)
	}
	buf.WriteByte('\n')
	buf.WriteString(c.Message)
	return buf.Bytes()
}

// UnmarshalCommit parses a CommitObj from its serialized form.
func UnmarshalCommit(data []byte) (*CommitObj, error) {
	idx := bytes.Index(data, []byte("\n\n"))
	if idx < 0 {
		return nil, fmt.Errorf("unmarshal commit: missing header/message separator")
	}
	header := string(data[:idx])
	message := string(data[idx+2:])

	c := &CommitObj{Message: message}
	for _, line := range strings.Split(header, "\n") {
		key, val, ok := strings.Cut(line, " ")
		if !ok {
			return nil, fmt.Errorf("unmarshal commit: malformed header line %q", line)
		}
		switch key {
		case "version":
			if val != objectSerializationVersion {
				return nil, fmt.Errorf("unmarshal commit: unsupported version %q", val)
			}
		case "tree":
			c.TreeHash = Hash(val)
		case "parent":
			c.Parents = append(c.Parents, Hash(val))
		case "author":
			c.Author = val
		case "timestamp":
			ts, err := strconv.ParseInt(val, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("unmarshal commit: bad timestamp %q: %w", val, err)
			}
			if ts < 0 || ts > maxCommitTimestamp {
				return nil, fmt.Errorf("unmarshal commit: timestamp %d out of valid range [0, %d]", ts, maxCommitTimestamp)
			}
			c.Timestamp = ts
		case "author_tz":
			c.AuthorTimezone = val
		case "committer":
			c.Committer = val
		case "committer_timestamp":
			ts, err := strconv.ParseInt(val, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("unmarshal commit: bad committer timestamp %q: %w", val, err)
			}
			if ts < 0 || ts > maxCommitTimestamp {
				return nil, fmt.Errorf("unmarshal commit: committer timestamp %d out of valid range [0, %d]", ts, maxCommitTimestamp)
			}
			c.CommitterTimestamp = ts
		case "committer_tz":
			c.CommitterTimezone = val
		case "signature":
			c.Signature = val
		default:
			// Skip unknown keys for forward compatibility.
			continue
		}
	}
	return c, nil
}
