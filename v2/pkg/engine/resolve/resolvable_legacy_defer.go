package resolve

import (
	"strconv"

	"github.com/wundergraph/astjson"
	"github.com/wundergraph/go-arena"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/fastjsonext"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/internal/unsafebytes"
)

// This file writes defer frames in the deferSpec=20220824 format. A frame looks like this:
//
//	{
//	  "incremental": [
//	    {"data": {"name": "A"}, "path": ["items", 0], "label": "d"},
//	    {"data": null, "path": ["items", 1], "label": "d", "errors": [...]}
//	  ],
//	  "hasNext": false
//	}
//
// It is a frame of the query
//
//	{ items { id ... @defer(label: "d") { name } } }
//
// An anchor is an object in the data that the deferred fragment is on.
// Here each object in items is an anchor.
// The frame has one item for each anchor, and "path" is the full path of the anchor, with the list indices.
// "label" and "errors" are left out when empty.
// A frame with no item has only "hasNext".
//
// The frame walks the data once. Each anchor is resolved on its own, like a whole defer in v0.2:
// a check walk of its deferred fields, then a write walk if the check passed.
// So a failed item fails alone, and it keeps its anchor in the data.
// While the walk looks for anchors, it only reads the data.

// legacyDeferFrame holds the items of one frame. The Resolvable reuses it for every frame.
type legacyDeferFrame struct {
	// items holds one item for each anchor, in the order of the walk.
	items []legacyDeferItem
	// paths holds the item paths back to back.
	paths []fastjsonext.PathElement
	// dataBuf holds the data of all items back to back.
	dataBuf *arena.Buffer

	// fetchErrs are the loader errors of the group.
	fetchErrs []*astjson.Value
	// hardErr is the error of a failed group fetch; every item gets a copy.
	// The caller sets it before each frame, so reset keeps it.
	hardErr error
	// authErr is the first error returned by the authorizer.
	// A denied field is not such an error: it is an error of its own item, and so is a render error.
	// With authErr, every item of the frame is written as null, and the first item gets this error.
	authErr error

	itemByPath map[string]int
	keyBuf     []byte
}

type legacyDeferItem struct {
	// path is a copy of the anchor path, saved when the walk finds the anchor.
	// The item is printed after the walk, when r.path points elsewhere.
	path []fastjsonext.PathElement

	// data is the written data of the item, or nil when the item is null.
	// It is a part of the frame dataBuf. dataBuf only grows, so these bytes do not change.
	data []byte

	// errs is the list of the item errors, or nil when there are none.
	errs *astjson.Value
}

func (f *legacyDeferFrame) reset() {
	f.items = f.items[:0]
	f.paths = f.paths[:0]
	f.dataBuf = nil
	f.fetchErrs = nil
	f.authErr = nil
}

// legacyLookingForAnchors reports whether the walk of a legacy frame is looking for anchors.
func (r *Resolvable) legacyLookingForAnchors() bool {
	return r.currentDefer != nil &&
		r.ctx.ExecutionOptions.DeferResponseFormat == DeferResponseFormatLegacy &&
		!r.enableDeferRender
}

// startLegacyFrame starts the frame of r.currentDefer.
// With a hard error, every item gets a copy of it and the loader errors are dropped.
func (r *Resolvable) startLegacyFrame() {
	f := &r.legacyFrame
	f.reset()
	f.dataBuf = arena.NewArenaBuffer(r.astjsonArena)
	if f.hardErr == nil {
		f.fetchErrs = r.errors.GetArray()
	}
}

// walkLegacyItem adds the item of the anchor obj, whose data is value, and reports whether it has data.
func (r *Resolvable) walkLegacyItem(obj *Object, value *astjson.Value, fields map[int]struct{}) bool {
	f := &r.legacyFrame
	start := len(f.paths)
	f.paths = append(f.paths, r.path...)
	it := legacyDeferItem{path: f.paths[start:]}
	// After an authorizer error the items are only listed.
	if f.authErr == nil {
		r.errors = nil
		r.enableDeferRender = true
		it.data = r.walkLegacyItemFields(obj, value, fields)
		r.enableDeferRender = false
		it.errs, r.errors = r.errors, nil
		if f.hardErr != nil {
			// After a failed fetch, the item gets the hard error alone, at the item path.
			// The walk only decides the data.
			it.errs = nil
			r.appendLegacyError(&it, fastjsonext.CreateErrorObjectWithPath(r.astjsonArena, f.hardErr.Error(), r.path))
		}
	}
	f.items = append(f.items, it)
	return it.data != nil
}

// walkLegacyItemFields checks the deferred fields and then writes them if the check passed.
// It returns the written data, or nil when the item is null.
// A nil parent keeps the anchor in the data.
func (r *Resolvable) walkLegacyItemFields(obj *Object, value *astjson.Value, fields map[int]struct{}) []byte {
	filter := walkFieldsFilter{renderFields: fields, enabled: true}
	failed := r.walkFields(obj, value, nil, filter)
	if r.takeLegacyAuthorizerError() || failed {
		return nil
	}
	f := &r.legacyFrame
	out := r.out
	r.out, r.enableRender = f.dataBuf, true
	start := f.dataBuf.Len()
	r.printBytes(lBrace)
	r.walkFields(obj, value, nil, filter)
	r.printBytes(rBrace)
	r.out, r.enableRender = out, false
	if r.printErr != nil {
		// A render error fails only this item.
		r.addError(r.printErr.Error(), nil)
		r.printErr = nil
		return nil
	}
	return f.dataBuf.Bytes()[start:]
}

// takeLegacyAuthorizerError moves an authorizer error into the frame and reports it.
func (r *Resolvable) takeLegacyAuthorizerError() bool {
	if r.authorizationError == nil {
		return false
	}
	if r.legacyFrame.authErr == nil {
		r.legacyFrame.authErr = r.authorizationError
	}
	r.authorizationError = nil
	return true
}

// printLegacyDeferFrame writes `{"incremental":[...],"hasNext":b}`, or `{"hasNext":b}` with no item.
// With no item, the errors are dropped: the format has no other place for them.
func (r *Resolvable) printLegacyDeferFrame(hasNext bool) {
	f := &r.legacyFrame
	r.printBytes(lBrace)
	if len(f.items) > 0 {
		r.placeLegacyFetchErrors()
		if f.authErr != nil {
			r.appendLegacyError(&f.items[0], fastjsonext.CreateErrorObjectWithPath(r.astjsonArena, f.authErr.Error(), nil))
		}
		r.printLegacyKey(literalIncremental)
		r.printBytes(lBrack)
		for k := range f.items {
			if k > 0 {
				r.printBytes(comma)
			}
			r.printLegacyDeferItem(&f.items[k])
		}
		r.printBytes(rBrack)
		r.printBytes(comma)
	}
	r.printHasNext(hasNext)
	r.printBytes(rBrace)
}

// printLegacyDeferItem writes `{"data":...,"path":[...],"label":"l","errors":[...]}`.
func (r *Resolvable) printLegacyDeferItem(it *legacyDeferItem) {
	f := &r.legacyFrame
	r.printBytes(lBrace)
	r.printLegacyKey(literalData)
	if it.data != nil && f.authErr == nil {
		r.printBytes(it.data)
	} else {
		r.printBytes(null)
	}
	r.printBytes(comma)
	r.printLegacyKey(literalPath)
	r.renderPath(it.path)
	if label := r.currentDefer.Label; label != "" {
		r.printBytes(comma)
		r.printLegacyKey(literalLabel)
		r.marshalBuf = strconv.AppendQuote(r.marshalBuf[:0], label)
		r.printBytes(r.marshalBuf)
	}
	if it.errs != nil {
		r.printBytes(comma)
		r.printLegacyKey(literalErrors)
		r.printNode(it.errs)
	}
	r.printBytes(rBrace)
}

func (r *Resolvable) printLegacyKey(key []byte) {
	r.printBytes(quote)
	r.printBytes(key)
	r.printBytes(quote)
	r.printBytes(colon)
}

func (r *Resolvable) appendLegacyError(it *legacyDeferItem, e *astjson.Value) {
	if it.errs == nil {
		it.errs = astjson.ArrayValue(r.astjsonArena)
	}
	astjson.AppendToArray(r.astjsonArena, it.errs, e)
}

// placeLegacyFetchErrors gives each fetch error to the deepest item whose path is a prefix of the error path.
// An error without a path, or under no item, goes to the first item.
func (r *Resolvable) placeLegacyFetchErrors() {
	f := &r.legacyFrame
	clear(f.itemByPath)
	for _, e := range f.fetchErrs {
		k := 0
		if path := e.GetArray("path"); len(path) > 0 {
			if len(f.itemByPath) == 0 {
				f.indexItemPaths()
			}
			k = f.deepestItem(path)
		}
		r.appendLegacyError(&f.items[k], e)
	}
}

// deepestItem returns the deepest item whose path is a prefix of the error path, or 0.
// It stops at an element that is not a name or an index.
func (f *legacyDeferFrame) deepestItem(path []*astjson.Value) int {
	k := 0
	f.keyBuf = f.keyBuf[:0]
	for _, el := range path {
		switch el.Type() {
		case astjson.TypeString:
			f.keyBuf = appendLegacyPathName(f.keyBuf, unsafebytes.BytesToString(el.GetStringBytes()))
		case astjson.TypeNumber:
			f.keyBuf = appendLegacyPathIndex(f.keyBuf, el.GetInt())
		default:
			return k
		}
		if i, ok := f.itemByPath[string(f.keyBuf)]; ok {
			k = i
		}
	}
	return k
}

func (f *legacyDeferFrame) indexItemPaths() {
	if f.itemByPath == nil {
		f.itemByPath = make(map[string]int, len(f.items))
	}
	for k := range f.items {
		f.keyBuf = f.keyBuf[:0]
		for _, el := range f.items[k].path {
			if el.Name != "" {
				f.keyBuf = appendLegacyPathName(f.keyBuf, el.Name)
			} else {
				f.keyBuf = appendLegacyPathIndex(f.keyBuf, el.Idx)
			}
		}
		f.itemByPath[string(f.keyBuf)] = k
	}
}

// appendLegacyPathName and appendLegacyPathIndex add one path element to a path key.
// Names are quoted, so a name never looks like an index.
func appendLegacyPathName(key []byte, name string) []byte {
	return append(strconv.AppendQuote(key, name), ',')
}

func appendLegacyPathIndex(key []byte, idx int) []byte {
	return append(strconv.AppendInt(key, int64(idx), 10), ',')
}
