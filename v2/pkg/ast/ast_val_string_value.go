package ast

import (
	"bytes"
	"slices"
	"strings"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/internal/escape"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/internal/unsafebytes"
)

// StringValue
// example:
// "foo"
type StringValue struct {
	BlockString    bool               // """foo""" = blockString, "foo" string
	Content        ByteSliceReference // source bytes between the quotes
	RawBlockString bool               `json:",omitzero"` // Content includes all block string whitespace
}

func (d *Document) CopyStringValue(ref int) int {
	value := d.StringValues[ref]
	value.Content = d.copyByteSliceReference(value.Content)
	return d.AddStringValue(value)
}

func (d *Document) StringValue(ref int) StringValue {
	return d.StringValues[ref]
}

func (d *Document) StringValueContentBytes(ref int) ByteSlice {
	return d.Input.ByteSlice(d.StringValues[ref].Content)
}

func (d *Document) StringValueContentString(ref int) string {
	return unsafebytes.BytesToString(d.StringValueContentBytes(ref))
}

// Escaping for the content of a regular string.
var stringContentEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`)

// StringValueAsString returns the GraphQL value of a regular or block string.
func (d *Document) StringValueAsString(ref int) string {
	if d.StringValues[ref].BlockString {
		return d.BlockStringValueContentString(ref)
	}
	return escape.UnescapeGraphQLString(d.StringValueContentString(ref))
}

func (d *Document) StringValueIsBlockString(ref int) bool {
	return d.StringValues[ref].BlockString
}

func (d *Document) BlockStringValueContentRawBytes(ref int) []byte {
	value := d.StringValues[ref]
	if value.RawBlockString {
		return d.Input.ByteSlice(value.Content)
	}
	// Older ASTs may only have a trimmed Content range inside the quoted source.
	literal := d.blockStringLiteral(value.Content)
	if bytes.HasSuffix(d.Input.RawBytes[:literal.Start], blockQuotes) && bytes.HasPrefix(d.Input.RawBytes[literal.End:], blockQuotes) {
		return d.Input.ByteSlice(literal)
	}
	return d.Input.ByteSlice(value.Content)
}

// blockStringLiteral includes the whitespace omitted from a lexer token.
func (d *Document) blockStringLiteral(content ByteSliceReference) ByteSliceReference {
	const whitespace = " \t\r\n"
	raw := d.Input.RawBytes
	return ByteSliceReference{
		Start: uint32(len(bytes.TrimRight(raw[:content.Start], whitespace))),
		End:   uint32(len(raw) - len(bytes.TrimLeft(raw[content.End:], whitespace))),
	}
}

func (d *Document) BlockStringValueContentRawString(ref int) string {
	return unsafebytes.BytesToString(d.BlockStringValueContentRawBytes(ref))
}

func (d *Document) BlockStringValueContentBytes(ref int) []byte {

	// Implements https://spec.graphql.org/October2021/#BlockStringValue()

	// NOTE: This implementation exactly follows the spec.
	// It likely could be optimized for performance.

	// split the raw value into lines
	rawValue := d.BlockStringValueContentRawBytes(ref)
	lines := splitBytesIntoLines(rawValue)

	// find the common indent size (-1 means no common indent)
	commonIndent := commonBlockStringIndent(lines)

	// remove the common indent from each line
	if commonIndent != -1 {
		for i := 1; i < len(lines); i++ {
			var indent = min(len(lines[i]), commonIndent)

			lines[i] = lines[i][indent:]
		}
	}

	// find first non-whitespace-only line
	firstLine := -1
	for i, line := range lines {
		if leadingWhitespaceCount(line) != len(line) {
			firstLine = i
			break
		}
	}
	if firstLine == -1 {
		// every line is blank
		return nil
	}

	// find last non-whitespace-only line
	lastLine := len(lines) - 1
	for i, v := range slices.Backward(lines) {
		if leadingWhitespaceCount(v) != len(v) {
			lastLine = i
			break
		}
	}

	// join the lines to keep
	value := bytes.Join(lines[firstLine:lastLine+1], []byte{'\n'})

	// \""" is the one escape sequence of a block string
	if bytes.Contains(value, escapedBlockQuotes) {
		value = bytes.ReplaceAll(value, escapedBlockQuotes, blockQuotes)
	}
	return value
}

var escapedBlockQuotes = []byte(`\"""`)

func (d *Document) BlockStringValueContentString(ref int) string {
	return unsafebytes.BytesToString(d.BlockStringValueContentBytes(ref))
}

func (d *Document) StringValuesAreEquals(left, right int) bool {
	return d.StringValueIsBlockString(left) == d.StringValueIsBlockString(right) &&
		bytes.Equal(d.StringValueContentBytes(left), d.StringValueContentBytes(right))
}

func (d *Document) AddStringValue(value StringValue) (ref int) {
	d.StringValues = append(d.StringValues, value)
	return len(d.StringValues) - 1
}

// AddParsedStringValue stores the full source literal for a parsed string value.
func (d *Document) AddParsedStringValue(value StringValue) int {
	if value.BlockString {
		value.Content = d.blockStringLiteral(value.Content)
		value.RawBlockString = true
	}
	return d.AddStringValue(value)
}

func (d *Document) ImportStringValue(raw ByteSlice, isBlockString bool) (ref int) {
	return d.AddStringValue(StringValue{
		BlockString:    isBlockString,
		RawBlockString: isBlockString,
		Content:        d.Input.AppendInputBytes(raw),
	})
}
