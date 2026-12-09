package ast

import (
	"io"
	"strings"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/lexer/literal"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/lexer/position"
)

type Description struct {
	IsDefined     bool
	IsBlockString bool               // true if -> """content""" ; else "content"
	Content       ByteSliceReference // literal
	Position      position.Position
}

// PrintDescription writes a description indented to depth. A block string gets
// its quotes and each line on a line of their own. Indentation beyond what the
// lines share is kept, e.g. for a code block.
func (d *Document) PrintDescription(description Description, indent []byte, depth int, writer io.Writer) error {
	w := &printWriter{w: writer}
	w.emitIndent(indent, depth)

	content := d.Input.ByteSlice(description.Content)
	if !description.IsBlockString {
		w.emit(literal.QUOTE)
		w.emit(content)
		w.emit(literal.QUOTE)
		return w.err
	}

	w.emit(blockQuotes)
	w.emit(literal.LINETERMINATOR)
	lines := splitBytesIntoLines(content)
	commonIndent := max(commonBlockStringIndent(lines), 0)
	for i, line := range lines {
		if i > 0 {
			line = line[min(len(line), commonIndent):]
		}
		if len(line) > 0 {
			w.emitIndent(indent, depth)
			w.emit(line)
		}
		w.emit(literal.LINETERMINATOR)
	}
	w.emitIndent(indent, depth)
	w.emit(blockQuotes)
	return w.err
}

var blockQuotes = []byte(`"""`)

func (d *Document) ImportDescription(desc string) (description Description) {
	if desc == "" {
		return
	}

	isBlockString := strings.Contains(desc, "\n") || strings.Contains(desc, `"`)

	return Description{
		IsDefined:     true,
		IsBlockString: isBlockString,
		Content:       d.Input.AppendInputString(desc),
	}
}
