package escape

import "bytes"

var (
	templateOpen        = []byte("{{")
	templateOpenEscaped = []byte(`{\u007b`)
	variableMark        = []byte("$$")
	variableMarkEscaped = []byte(`$\u0024`)
)

// TemplateDelimiters escapes {{ and $$ in text of an operation, so that the
// input of a fetch does not read them as a template or as the placeholder of a
// variable.
//
// The second byte of each is written as a JSON escape sequence, so b must end
// up inside a JSON string. Whoever decodes the JSON reads the original text.
func TemplateDelimiters(b []byte) []byte {
	if !bytes.Contains(b, templateOpen) && !bytes.Contains(b, variableMark) {
		return b
	}
	b = bytes.ReplaceAll(b, templateOpen, templateOpenEscaped)
	return bytes.ReplaceAll(b, variableMark, variableMarkEscaped)
}
