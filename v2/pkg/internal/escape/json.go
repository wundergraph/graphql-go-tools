// Package escape writes a value so that it keeps its meaning in the format it
// is written into. Each function names that format.
package escape

import (
	"io"
	"math/bits"
)

// jsonEscapes holds, for each byte that cannot stand for itself inside a JSON
// string, the sequence to write in its place. The other entries are empty.
var jsonEscapes = func() (table [256]string) {
	const hex = "0123456789abcdef"
	for c := range 0x20 {
		table[c] = string([]byte{'\\', 'u', '0', '0', hex[c>>4], hex[c&0xf]})
	}
	table['"'] = `\"`
	table['\\'] = `\\`
	table['\n'] = `\n`
	table['\r'] = `\r`
	table['\t'] = `\t`
	return table
}()

// JSONString appends s to dst as the content of a JSON string, without the
// surrounding quotes, and returns the extended slice. A JSON parser reads the
// result, placed between quotes, as s.
func JSONString(dst []byte, s string) []byte {
	for {
		i := jsonEscapeIndex(s)
		dst = append(dst, s[:i]...)
		if i == len(s) {
			return dst
		}
		// Bytes to escape tend to come together, so the ones that follow are
		// looked up one by one before the next scan.
		for ; i < len(s) && jsonEscapes[s[i]] != ""; i++ {
			dst = append(dst, jsonEscapes[s[i]]...)
		}
		s = s[i:]
	}
}

// WriteJSONString writes what JSONString appends to w. It does not allocate,
// and a value with nothing to escape is passed to w in one piece.
func WriteJSONString(w io.StringWriter, s string) error {
	for {
		i := jsonEscapeIndex(s)
		if i > 0 {
			if _, err := w.WriteString(s[:i]); err != nil {
				return err
			}
		}
		if i == len(s) {
			return nil
		}
		for ; i < len(s) && jsonEscapes[s[i]] != ""; i++ {
			if _, err := w.WriteString(jsonEscapes[s[i]]); err != nil {
				return err
			}
		}
		s = s[i:]
	}
}

const (
	lowBits  = 0x0101010101010101
	highBits = 0x8080808080808080
)

// jsonEscapeIndex returns the index of the first byte of s that has an entry
// in jsonEscapes, or len(s).
//
// It reads eight bytes at a time into a word and tests them together. For a
// word x, (x - lowBits*n) &^ x & highBits has the high bit set in the lowest
// byte that is below n, for n up to 0x80. Higher bytes can be flagged by
// mistake, but only above a byte that is flagged rightly, so the lowest flag is
// always exact. A byte equal to c is found the same way, as a byte below 1
// after an exclusive or with c. The word is read with its first byte lowest,
// so the lowest flag belongs to the first byte to escape.
func jsonEscapeIndex(s string) int {
	i := 0
	for ; i+8 <= len(s); i += 8 {
		x := uint64(s[i]) | uint64(s[i+1])<<8 | uint64(s[i+2])<<16 | uint64(s[i+3])<<24 |
			uint64(s[i+4])<<32 | uint64(s[i+5])<<40 | uint64(s[i+6])<<48 | uint64(s[i+7])<<56
		quote := x ^ (lowBits * '"')
		backslash := x ^ (lowBits * '\\')
		flags := ((x - lowBits*0x20) &^ x) | ((quote - lowBits) &^ quote) | ((backslash - lowBits) &^ backslash)
		if flags &= highBits; flags != 0 {
			return i + bits.TrailingZeros64(flags)/8
		}
	}
	for ; i < len(s); i++ {
		if jsonEscapes[s[i]] != "" {
			return i
		}
	}
	return len(s)
}
