package entity

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

// ComputeSignatureHash returns the hex SHA-256 digest of a normalized signature.
func ComputeSignatureHash(sig string) string {
	norm := strings.Join(strings.Fields(strings.TrimSpace(sig)), " ")
	if norm == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:])
}

// skeletonKeywords is a compact cross-language structural keyword set preserved
// verbatim during alpha-normalizing skeleton hashing so control-flow shapes stay
// distinct while renamed identifiers map to canonical positional placeholders.
var skeletonKeywords = map[string]struct{}{
	"func": {}, "fn": {}, "def": {}, "class": {}, "struct": {}, "interface": {},
	"trait": {}, "impl": {}, "enum": {}, "type": {}, "const": {}, "var": {}, "let": {},
	"mut": {}, "pub": {}, "public": {}, "private": {}, "protected": {}, "static": {},
	"async": {}, "await": {}, "return": {}, "if": {}, "else": {}, "elif": {},
	"switch": {}, "case": {}, "default": {}, "match": {}, "for": {}, "while": {},
	"loop": {}, "break": {}, "continue": {}, "defer": {}, "go": {}, "select": {},
	"try": {}, "catch": {}, "except": {}, "finally": {}, "throw": {}, "raise": {},
	"import": {}, "from": {}, "export": {}, "package": {}, "module": {}, "mod": {},
	"true": {}, "false": {}, "nil": {}, "null": {}, "None": {}, "self": {}, "this": {},
}

// ComputeSkeletonHash hashes a comment-stripped, whitespace-normalized, and
// alpha-normalized representation of a declaration body. Renaming the function
// or its parameters/locals and editing comments leaves SkeletonHash unchanged,
// while changing control flow, literals, or operators changes SkeletonHash.
func ComputeSkeletonHash(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	h := sha256.New()
	identIndex := make(map[string]int, 16)
	var numBuf [16]byte

	n := len(body)
	i := 0
	for i < n {
		c := body[i]

		// Whitespace
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v' {
			i++
			continue
		}

		// Line comment: //
		if c == '/' && i+1 < n && body[i+1] == '/' {
			i += 2
			for i < n && body[i] != '\n' {
				i++
			}
			continue
		}

		// Block comment: /* ... */
		if c == '/' && i+1 < n && body[i+1] == '*' {
			i += 2
			for i+1 < n && !(body[i] == '*' && body[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			} else {
				i = n
			}
			continue
		}

		// Hash line comment (# ...) for Python/Ruby/Shell when not inside string
		if c == '#' {
			i++
			for i < n && body[i] != '\n' {
				i++
			}
			continue
		}

		// String / char / raw string literals: preserve verbatim so literal changes alter hash
		if c == '"' || c == '\'' || c == '`' {
			quote := c
			start := i
			i++
			for i < n {
				if quote != '`' && body[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if body[i] == quote {
					i++
					break
				}
				i++
			}
			_, _ = h.Write(body[start:i])
			_, _ = h.Write([]byte{' '})
			continue
		}

		// Identifier or keyword
		if isASCIIIdentStart(c) {
			start := i
			i++
			for i < n && isASCIIIdentCont(body[i]) {
				i++
			}
			tok := string(body[start:i])
			if _, isKw := skeletonKeywords[tok]; isKw {
				_, _ = h.Write([]byte(tok))
				_, _ = h.Write([]byte{' '})
			} else {
				idx, ok := identIndex[tok]
				if !ok {
					idx = len(identIndex)
					identIndex[tok] = idx
				}
				_, _ = h.Write([]byte{'$'})
				_, _ = h.Write(strconv.AppendInt(numBuf[:0], int64(idx), 10))
				_, _ = h.Write([]byte{' '})
			}
			continue
		}

		// Numeric literal
		if c >= '0' && c <= '9' {
			start := i
			i++
			for i < n && (isASCIIIdentCont(body[i]) || body[i] == '.') {
				i++
			}
			_, _ = h.Write(body[start:i])
			_, _ = h.Write([]byte{' '})
			continue
		}

		// Operator / punctuation byte
		_, _ = h.Write(body[i : i+1])
		i++
	}

	sum := h.Sum(nil)
	return hex.EncodeToString(sum)
}

func isASCIIIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isASCIIIdentCont(c byte) bool {
	return isASCIIIdentStart(c) || (c >= '0' && c <= '9')
}
