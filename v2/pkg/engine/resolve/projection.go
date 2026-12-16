package resolve

import (
	"bytes"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/wundergraph/astjson"
	"github.com/wundergraph/go-arena"
)

const maxRowFields = 64

// Layouts are immutable and shared by requests. A matching field name alone
// doesn't establish that a scalar can be emitted without conversion.
type rowLayout struct {
	fields   []astjson.RowField
	matcher  *astjson.RowLayout
	prefixes []string
	quotes   int // Two per key and two per unescaped string value.
}

type rowLayouts struct {
	once  sync.Once
	lists []rowLayout
	skip  atomic.Uint32
}

func (g *GraphQLResponse) hasRowLayouts() bool {
	g.rows.once.Do(func() { g.rows.collect(g.Data, 256) })
	return len(g.rows.lists) != 0
}

func (l *rowLayouts) lookup(fields []astjson.RowField) *rowLayout {
	for i := range l.lists {
		if slices.Equal(l.lists[i].fields, fields) {
			return &l.lists[i]
		}
	}
	return nil
}

// Bound the plan walk even when many fields share the same subtree.
// RowDecoder accepts up to eight layouts. Other lists use ordinary parsing.
func (l *rowLayouts) collect(node Node, budget int) int {
	budget--
	switch n := node.(type) {
	case *Object:
		if n == nil {
			return budget
		}
		for _, f := range n.Fields {
			if budget == 0 || len(l.lists) == 8 {
				break
			}
			budget = l.collect(f.Value, budget)
		}
	case *Array:
		if n.SkipItem != nil {
			return budget
		}
		l.add(n.Item)
		if budget > 0 {
			budget = l.collect(n.Item, budget)
		}
	}
	return budget
}

func (l *rowLayouts) forItem(item Node) *rowLayout {
	var buf [maxRowFields]astjson.RowField
	return l.lookup(rowFields(item, buf[:]))
}

func (l *rowLayouts) add(item Node) {
	var buf [maxRowFields]astjson.RowField
	fields := rowFields(item, buf[:])
	if fields == nil || l.lookup(fields) != nil {
		return
	}
	if layout := astjson.NewRowLayout(fields); layout != nil {
		// If the input order differs, the checked keys can still be
		// emitted in selection order after looking up each value.
		prefixes := make([]string, len(fields))
		quotes := 2 * len(fields)
		start := `{"`
		for i, field := range fields {
			if field.Kind == astjson.TypeString {
				quotes += 2
			}
			prefixes[i] = start + field.Name + `":`
			start = `,"`
		}
		l.lists = append(l.lists, rowLayout{
			fields: slices.Clone(fields), matcher: layout, prefixes: prefixes, quotes: quotes,
		})
	}
}

func rowFields(item Node, buf []astjson.RowField) []astjson.RowField {
	obj, ok := item.(*Object)
	if !ok || len(obj.Path) != 0 || obj.Unresolvable || obj.isAbstract() || len(obj.Fields) == 0 || len(obj.Fields) > len(buf) {
		return nil
	}
	for i, f := range obj.Fields {
		if f.OnTypeNames != nil || len(f.ParentOnTypeNames) != 0 || f.Defer != nil || f.Stream != nil ||
			f.Info != nil && f.Info.HasAuthorizationRule {
			return nil
		}
		var kind astjson.Type
		switch n := f.Value.(type) {
		case *String:
			if n.UnescapeResponseJson || n.IsTypeName || n.Export != nil {
				return nil
			}
			kind = astjson.TypeString
		case *Integer:
			if n.Export != nil {
				return nil
			}
			kind = astjson.TypeNumber
		case *Float:
			if n.Export != nil {
				return nil
			}
			kind = astjson.TypeNumber
		case *Boolean:
			if n.Export != nil {
				return nil
			}
			kind = astjson.TypeTrue
		default:
			return nil
		}
		path := f.Value.NodePath()
		if len(path) != 1 || path[0] != string(f.Name) || path[0] == "__typename" {
			return nil
		}
		buf[i] = astjson.RowField{Name: path[0], Kind: kind}
	}
	return buf[:len(obj.Fields)]
}

// A failed match restarts the parser at the opening bracket. Reject likely
// misses cheaply before trying the decoder. Delimiters in strings or multiple
// arrays can give false positives here, which only cost a missed optimization.
func (l *rowLayouts) tryRows(body []byte) bool {
	if n := l.skip.Load(); n > 0 {
		l.skip.CompareAndSwap(n, n-1)
		return false
	}
	start := bytes.IndexByte(body, '[')
	if start < 0 {
		return false
	}
	end := bytes.LastIndexByte(body, ']')
	if end-start < 32<<10 {
		return true
	}
	rows := body[start:end]
	// Check the tail for nulls in any column, including numbers and
	// booleans. A null string anywhere also changes the quote count.
	tail := rows[len(rows)-4096:]
	if bytes.Contains(tail, []byte(":null")) || bytes.IndexByte(rows, '\\') >= 0 {
		return false
	}
	if len(l.lists) != 1 {
		return true
	}
	layout := &l.lists[0]
	if last := bytes.LastIndexByte(tail, '{'); last >= 0 {
		tail = tail[last:]
		for _, prefix := range layout.prefixes {
			var ok bool
			if _, tail, ok = bytes.Cut(tail, []byte(prefix)); !ok {
				return false
			}
		}
	}
	return bytes.Count(rows, []byte{'"'}) == layout.quotes*bytes.Count(rows, []byte("{"))
}

// The loader returns to its pool before rendering. Keep the decoder with
// the render so element access can still materialize rows on a fallback.
type rowProjection struct {
	plan    *GraphQLResponse
	decoder *astjson.RowDecoder
	pool    chan *astjson.RowDecoder
}

func (p *rowProjection) parse(a arena.Arena, body []byte) (*astjson.Value, error) {
	l := &p.plan.rows
	if p.decoder == nil {
		if !l.tryRows(body) {
			return astjson.ParseBytesWithArenaNoCopy(a, body)
		}
		select {
		case p.decoder = <-p.pool:
		default:
			p.decoder = new(astjson.RowDecoder)
		}
		for _, list := range l.lists {
			p.decoder.Add(list.matcher)
		}
	}
	return p.decoder.ParseBytesWithArenaNoCopy(a, body)
}

func (p *rowProjection) release() {
	if p.decoder != nil {
		p.decoder.Reset()
		select {
		case p.pool <- p.decoder:
		default:
		}
	}
	*p = rowProjection{}
}
