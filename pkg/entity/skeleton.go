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

// skeletonKeywords is a compact cross-language structural keyword and primitive
// type set preserved verbatim during alpha-normalizing skeleton hashing so
// control-flow and primitive type signatures stay distinct while user-defined
// identifiers map to canonical positional placeholders.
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
	// Primitive / built-in types preserved so typed declarations don't falsely collide.
	"bool": {}, "boolean": {}, "byte": {}, "rune": {}, "char": {}, "string": {}, "str": {},
	"error": {}, "any": {}, "void": {}, "number": {}, "object": {},
	"int": {}, "int8": {}, "int16": {}, "int32": {}, "int64": {},
	"uint": {}, "uint8": {}, "uint16": {}, "uint32": {}, "uint64": {}, "uintptr": {},
	"float32": {}, "float64": {}, "float": {}, "double": {},
	"i8": {}, "i16": {}, "i32": {}, "i64": {}, "isize": {},
	"u8": {}, "u16": {}, "u32": {}, "u64": {}, "usize": {}, "f32": {}, "f64": {},
}

// hashCommentLanguages are languages where `#` introduces a line comment.
// Languages like C/C++ (#include/#define), JS/TS (#private), and Rust (#[attr])
// must NOT strip `#` lines as comments.
var hashCommentLanguages = map[string]bool{
	"python": true, "ruby": true, "bash": true, "sh": true, "shell": true,
	"zsh": true, "fish": true, "yaml": true, "toml": true, "perl": true,
	"r": true, "elixir": true, "make": true, "makefile": true, "dockerfile": true,
	"cmake": true, "nix": true, "hcl": true, "terraform": true, "nim": true,
}

// ComputeSkeletonHash hashes a comment-stripped, whitespace-normalized, and
// alpha-normalized representation of a declaration body using language-neutral
// C-family comment rules (preserving `#` directives/private fields and Rust
// lifetimes). Prefer ComputeSkeletonHashForLanguage when language is known.
func ComputeSkeletonHash(body []byte) string {
	return ComputeSkeletonHashForLanguage("", body)
}

// ComputeSkeletonHashForLanguage hashes an alpha-normalized skeleton of body
// with language-aware comment and quote handling.
func ComputeSkeletonHashForLanguage(lang string, body []byte) string {
	if len(body) == 0 {
		return ""
	}
	langLower := strings.ToLower(strings.TrimSpace(lang))
	allowHashComment := hashCommentLanguages[langLower]
	isRust := langLower == "rust" || langLower == "rs"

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

		// Hash line comment (# ...) only for hash-comment languages.
		if c == '#' && allowHashComment {
			i++
			for i < n && body[i] != '\n' {
				i++
			}
			continue
		}

		// Rust lifetime ('a, 'static) or unclosed single quote: do NOT swallow to next '.
		if c == '\'' && (isRust || isRustLifetimeAt(body, i)) {
			// Still treat genuine Rust char literals like 'x' or '\n' as literals.
			if end, ok := scanSingleQuotedCharLiteral(body, i); ok {
				_, _ = h.Write(body[i:end])
				_, _ = h.Write([]byte{' '})
				i = end
				continue
			}
			// Emit lifetime sigil + alpha-normalized identifier.
			_, _ = h.Write([]byte{'\''})
			i++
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

func isRustLifetimeAt(body []byte, i int) bool {
	if i+1 >= len(body) || !isASCIIIdentStart(body[i+1]) {
		return false
	}
	// If it's a 1-char literal like 'a', it has a closing quote immediately after.
	if i+2 < len(body) && body[i+2] == '\'' {
		return false
	}
	// If there is no closing single quote on the same line, treat as lifetime.
	for j := i + 1; j < len(body) && body[j] != '\n'; j++ {
		if body[j] == '\'' {
			return false
		}
	}
	return true
}

func scanSingleQuotedCharLiteral(body []byte, i int) (int, bool) {
	n := len(body)
	if i+2 >= n || body[i] != '\'' {
		return 0, false
	}
	if body[i+1] == '\\' {
		for j := i + 2; j < n && j <= i+10 && body[j] != '\n'; j++ {
			if body[j] == '\'' {
				return j + 1, true
			}
		}
		return 0, false
	}
	if i+2 < n && body[i+2] == '\'' {
		return i + 3, true
	}
	return 0, false
}

func isASCIIIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isASCIIIdentCont(c byte) bool {
	return isASCIIIdentStart(c) || (c >= '0' && c <= '9')
}
