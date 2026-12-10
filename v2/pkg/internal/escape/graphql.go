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
		s = s[slash:]
		if len(s) == 1 {
			break
		}
		switch {
		case quotedStringEscapes[s[1]] != 0:
			out.WriteByte(quotedStringEscapes[s[1]])
			s = s[2:]
		case s[1] == 'u':
			r, size := unicodeEscape(s[2:])
			if size == 0 {
				out.WriteString(s[:2])
			} else {
				out.WriteRune(r)
			}
			s = s[2+size:]
		default:
			out.WriteString(s[:2])
			s = s[2:]
		}
		slash = strings.IndexByte(s, '\\')
	}
	out.WriteString(s)
	return out.String()
}

// unicodeEscape reads the text after \u. A zero size leaves the escape intact.
func unicodeEscape(s string) (rune, int) {
	if strings.HasPrefix(s, "{") {
		end := strings.IndexAny(s, "}\\")
		if end < 0 || s[end] != '}' {
			return 0, 0
		}
		value, err := strconv.ParseUint(s[1:end], 16, 32)
		if err != nil || !utf8.ValidRune(rune(value)) {
			return 0, 0
		}
		return rune(value), end + 1
	}
	if len(s) < 4 {
		return 0, 0
	}
	first, err := strconv.ParseUint(s[:4], 16, 16)
	if err != nil {
		return 0, 0
	}
	if !utf16.IsSurrogate(rune(first)) {
		return rune(first), 4
	}
	if len(s) < 10 || s[4:6] != `\u` {
		return 0, 0
	}
	second, err := strconv.ParseUint(s[6:10], 16, 16)
	r := utf16.DecodeRune(rune(first), rune(second))
	if err != nil || r == utf8.RuneError {
		return 0, 0
	}
	return r, 10
}
