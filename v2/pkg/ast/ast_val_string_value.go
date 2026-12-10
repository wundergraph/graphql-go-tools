package ast

import (
	"bytes"
	"slices"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/internal/unsafebytes"
)

// StringValue
// example:
// "foo"
type StringValue struct {
	BlockString        bool               // """foo""" = blockString, "foo" string
	Content            ByteSliceReference // e.g. foo
	BlockStringLiteral ByteSliceReference `json:",omitzero"` // full text between the triple quotes
}

func (d *Document) CopyStringValue(ref int) int {
	return d.ImportStringValueFrom(d, ref)
}

func (s StringValue) literal() ByteSliceReference {
	if s.BlockStringLiteral != (ByteSliceReference{}) {
		return s.BlockStringLiteral
	}
	return s.Content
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

func (d *Document) StringValueIsBlockString(ref int) bool {
	return d.StringValues[ref].BlockString
}

func (d *Document) BlockStringValueContentRawBytes(ref int) []byte {
	value := d.StringValues[ref]
	if value.BlockStringLiteral != (ByteSliceReference{}) {
		return d.Input.ByteSlice(value.BlockStringLiteral)
	}
	content := value.Content
	raw := d.Input.RawBytes
	// Older ASTs may only have a trimmed Content range inside the quoted source.
	const whitespace = " \t\r\n"
	before := bytes.TrimRight(raw[:content.Start], whitespace)
	after := bytes.TrimLeft(raw[content.End:], whitespace)
	if bytes.HasSuffix(before, blockQuotes) && bytes.HasPrefix(after, blockQuotes) {
		return raw[len(before) : len(raw)-len(after)]
	}
	return d.Input.ByteSlice(content)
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

func (d *Document) ImportStringValue(raw ByteSlice, isBlockString bool) (ref int) {
	value := StringValue{
		BlockString: isBlockString,
		Content:     d.Input.AppendInputBytes(raw),
	}
	if isBlockString {
		value.BlockStringLiteral = value.Content
	}
	return d.AddStringValue(value)
}

// ImportStringValueFrom copies the literal and keeps Content at the same offset within it.
func (d *Document) ImportStringValueFrom(from *Document, ref int) int {
	value := from.StringValues[ref]
	if value.BlockStringLiteral == (ByteSliceReference{}) {
		return d.ImportStringValue(from.Input.ByteSlice(value.Content), value.BlockString)
	}
	original := value.BlockStringLiteral
	copied := d.Input.AppendInputBytes(from.Input.ByteSlice(original))
	value.Content = ByteSliceReference{
		Start: copied.Start + (value.Content.Start - original.Start),
		End:   copied.End - (original.End - value.Content.End),
	}
	value.BlockStringLiteral = copied
	return d.AddStringValue(value)
}
