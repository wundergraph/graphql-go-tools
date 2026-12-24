package escape

import (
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

// EqualGraphQLStrings compares regular string values without building decoded strings.
func EqualGraphQLStrings(left, right string) bool {
	if left == right {
		return true
	}
	if !strings.Contains(left, `\`) && !strings.Contains(right, `\`) {
		return false
	}
	for len(left) > 0 && len(right) > 0 {
		l, leftRest := readStringRune(left)
		r, rightRest := readStringRune(right)
		if l != r {
			return false
		}
		left, right = leftRest, rightRest
	}
	return len(left) == len(right)
}

func readStringRune(s string) (rune, string) {
	if s[0] == '\\' {
		return readEscapedRune(s)
	}
	r, size := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError && size == 1 {
		// Preserve byte equality for invalid UTF-8 accepted by the lexer.
		r = -rune(s[0])
	}
	return r, s[size:]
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
	value, ok := parseHexRune(digits[:end])
	if !ok || !utf8.ValidRune(value) {
		return 0, s, false
	}
	return value, digits[end+1:], true
}

// readUTF16Escape reads one fixed-width \uXXXX code unit.
func readUTF16Escape(s string) (rune, string, bool) {
	digits, ok := strings.CutPrefix(s, `\u`)
	if !ok || len(digits) < 4 {
		return 0, s, false
	}
	unit, ok := parseHexRune(digits[:4])
	return unit, digits[4:], ok
}

// parseHexRune accepts surrogate code units for UTF-16 pairs. Invalid escapes
// are literal text, so avoid allocating a parse error for each comparison.
func parseHexRune(digits string) (rune, bool) {
	var value rune
	for _, c := range digits {
		value <<= 4
		switch {
		case '0' <= c && c <= '9':
			value += c - '0'
		case 'a' <= c && c <= 'f':
			value += c - 'a' + 10
		case 'A' <= c && c <= 'F':
			value += c - 'A' + 10
		default:
			return 0, false
		}
		if value > utf8.MaxRune {
			return 0, false
		}
	}
	return value, len(digits) > 0
}
