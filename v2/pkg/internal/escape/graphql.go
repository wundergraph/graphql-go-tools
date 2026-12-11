package escape

import (
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

var quotedStringEscapes = [256]byte{
	'"': '"', '\\': '\\', '/': '/',
	'b': '\b', 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t',
}

// UnescapeGraphQLString decodes the content of a regular GraphQL string.
// Unrecognized escapes accepted by the lexer are preserved.
func UnescapeGraphQLString(s string) string {
	slash := strings.IndexByte(s, '\\')
	if slash < 0 {
		return s
	}

	var out strings.Builder
	out.Grow(len(s))
	for slash >= 0 {
		out.WriteString(s[:slash])
		decoded, rest := readEscapedRune(s[slash:])
		out.WriteRune(decoded)
		s = rest
		slash = strings.IndexByte(s, '\\')
	}
	out.WriteString(s)
	return out.String()
}

// readEscapedRune reads one escape starting at the backslash and returns the
// remaining source. For an invalid escape it consumes only the literal backslash.
func readEscapedRune(s string) (rune, string) {
	if len(s) == 1 {
		return '\\', ""
	}
	if decoded := quotedStringEscapes[s[1]]; decoded != 0 {
		return rune(decoded), s[2:]
	}
	if decoded, rest, ok := readBracedScalar(s); ok {
		return decoded, rest
	}
	if first, rest, ok := readUTF16Escape(s); ok {
		if !utf16.IsSurrogate(first) {
			return first, rest
		}
		second, tail, ok := readUTF16Escape(rest)
		if decoded := utf16.DecodeRune(first, second); ok && decoded != utf8.RuneError {
			return decoded, tail
		}
	}
	return '\\', s[1:]
}

// readBracedScalar reads one Unicode scalar in the \u{...} form.
func readBracedScalar(s string) (rune, string, bool) {
	digits, ok := strings.CutPrefix(s, `\u{`)
	if !ok {
		return 0, s, false
	}
	// Stop at the next backslash if the closing brace is missing.
	end := strings.IndexAny(digits, `}\`)
	if end < 0 || digits[end] != '}' {
		return 0, s, false
	}
	value, err := strconv.ParseUint(digits[:end], 16, 32)
	if err != nil || !utf8.ValidRune(rune(value)) {
		return 0, s, false
	}
	return rune(value), digits[end+1:], true
}

// readUTF16Escape reads one fixed-width \uXXXX code unit.
func readUTF16Escape(s string) (rune, string, bool) {
	digits, ok := strings.CutPrefix(s, `\u`)
	if !ok || len(digits) < 4 {
		return 0, s, false
	}
	unit, err := strconv.ParseUint(digits[:4], 16, 16)
	if err != nil {
		return 0, s, false
	}
	return rune(unit), digits[4:], true
}
