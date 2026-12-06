package entity

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// EntityKind classifies what role an entity plays in a source file.
type EntityKind int

const (
	KindPreamble     EntityKind = iota // Package decl, license headers, file-level comments
	KindImportBlock                    // Import statements grouped together
	KindDeclaration                    // Function, method, class, struct, interface, enum
	KindInterstitial                   // Comments/whitespace between declarations
)

func (k EntityKind) String() string {
	switch k {
	case KindPreamble:
		return "preamble"
	case KindImportBlock:
		return "import_block"
	case KindDeclaration:
		return "declaration"
	case KindInterstitial:
		return "interstitial"
	}
	return fmt.Sprintf("unknown(%d)", int(k))
}

// Entity represents a structural unit (code chunk) within a source file.
type Entity struct {
	Kind      EntityKind
	Name      string // Declaration name (empty for preamble/interstitial)
	DeclKind  string // e.g. "function_definition", "type_definition" (empty for non-declarations)
	Receiver  string // Method receiver (empty for functions/types)
	Signature string // Normalized declaration signature/header text
	Ordinal   int    // Stable ordinal among entities sharing the same base identity

	// Sub-declaration chunk metadata (populated when an oversized declaration
	// is decomposed into independently addressable AST sub-chunks).
	ParentKey     string // Enclosing declaration's IdentityKey
	SubChunkKind  string // e.g. "case", "subtest", "local_decl", "section"
	SubChunkLabel string // Normalized semantic anchor for sub-chunk identity

	Body          []byte // Full source bytes of this entity
	BodyHash      string // SHA-256 of Body
	SignatureHash string // SHA-256 of normalized Signature (empty when Signature is empty)
	SkeletonHash  string // SHA-256 of comment/whitespace/local-ident normalized AST skeleton
	StartByte     uint32
	EndByte       uint32
	StartLine     int
	EndLine       int

	// For interstitial: identity is relative to neighbors
	PrevEntityKey string
	NextEntityKey string
}

// ComputeHash sets BodyHash, SignatureHash, and SkeletonHash from entity content.
func (e *Entity) ComputeHash() {
	h := sha256.Sum256(e.Body)
	e.BodyHash = hex.EncodeToString(h[:])
	if e.Signature != "" {
		e.SignatureHash = ComputeSignatureHash(e.Signature)
	} else {
		e.SignatureHash = ""
	}
	if e.Kind == KindDeclaration && len(e.Body) > 0 {
		e.SkeletonHash = ComputeSkeletonHash(e.Body)
	} else {
		e.SkeletonHash = ""
	}
}

// IsSubChunk reports whether this entity is a sub-declaration chunk nested
// within an oversized parent declaration.
func (e *Entity) IsSubChunk() bool {
	return e.Kind == KindDeclaration && e.SubChunkKind != ""
}

// IdentityKey returns the string used to match this entity across revisions.
func (e *Entity) IdentityKey() string {
	switch e.Kind {
	case KindPreamble:
		return fmt.Sprintf("preamble:%d", e.Ordinal)
	case KindImportBlock:
		return fmt.Sprintf("import_block:%d", e.Ordinal)
	case KindDeclaration:
		if e.SubChunkKind != "" && e.ParentKey != "" {
			return fmt.Sprintf("%s#sub:%s:%s:%d", e.ParentKey, e.SubChunkKind, e.SubChunkLabel, e.Ordinal)
		}
		// Signature is deliberately excluded: a signature change (e.g. adding a
		// parameter) must read as a modification of the same entity, not a
		// delete+add. Overloads are disambiguated by Ordinal, assigned from a
		// base key that likewise ignores the signature (see identityBaseKey).
		return fmt.Sprintf("decl:%s:%s:%s:%d", e.DeclKind, e.Receiver, e.Name, e.Ordinal)
	case KindInterstitial:
		return fmt.Sprintf("between:%s:%s", e.PrevEntityKey, e.NextEntityKey)
	}
	return ""
}

// EntityList is an ordered sequence of entities extracted from a source file.
type EntityList struct {
	Language        string
	Path            string
	Source          []byte
	Entities        []Entity
	Diagnostics     []ExtractionDiagnostic
	HasSyntaxErrors bool
}

type ExtractionDiagnostic struct {
	Severity string
	Code     string
	Message  string
}
