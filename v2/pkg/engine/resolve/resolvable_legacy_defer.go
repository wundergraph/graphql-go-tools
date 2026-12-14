package resolve

import (
	"slices"
	"strconv"

	"github.com/wundergraph/astjson"
	"github.com/wundergraph/go-arena"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/fastjsonext"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/internal/unsafebytes"
)

// This file writes defer frames in the deferSpec=20220824 format:
// `{"incremental":[item,...],"hasNext":b}`, where each item is
// `{"data":...,"path":[...],"label":"l","errors":[...]}` for one anchor object of the defer.
//
// The frame runs the two passes of ResolveDeferBatch. At each anchor, the check pass adds an item
// and checks it; the write pass writes the data of an item that passed. A failed item fails alone.
// Outside an item the walk only reads the data. An object in a list of lists is an anchor like any other.
// The items (data, path, label, errors) are written after the walk, when all items are known.

// legacyDeferFrame holds the items of one frame. The Resolvable reuses it for every frame.
type legacyDeferFrame struct {
	items []legacyDeferItem
	// paths holds the item paths back to back.
	paths []fastjsonext.PathElement
	// data is the buffer of the write pass; it holds the item data back to back.
	data *arena.Buffer
	// next is the item that the write pass finds next.
	next int

	// fetchErrs are the loader errors of the group.
	fetchErrs []*astjson.Value
	// fetchErrNext links the fetch errors of one item in order; -1 ends the list.
	fetchErrNext []int

	// hardErr is the JSON message of a failed group fetch; every written item gets a copy.
	hardErr []byte
	// fragErr is the JSON message of the first authorizer or render error; it fails every item.
	fragErr []byte

	// walking is set while the walk of the frame runs.
	walking bool
	// inItem is set below an item: the items found there are nested.
	inItem bool
	// inFailed is set below a failed item: anchors there are only listed.
	inFailed bool

	// itemByPath maps the path key of each item to the item.
	// It is built only when a fetch error has a path.
	itemByPath map[string]int
	keyBuf     []byte
}

type legacyDeferItem struct {
	pathStart, pathEnd int
	dataStart, dataEnd int
	// ownStart and ownEnd index the errors of the item check in r.errors.
	ownStart, ownEnd int
	// nested marks an item inside another item of the same defer.
	nested bool
	// end is the index after the last item inside this one.
	end int
	// firstFetchErr is the first fetch error of the item, or -1.
	firstFetchErr int
	failed        bool
	// dropped marks an item below a failed item.
	// It is not written; its errors go to the written item that holds it.
	dropped bool
}

func (f *legacyDeferFrame) reset() {
	f.items = f.items[:0]
	f.paths = f.paths[:0]
	f.data = nil
	f.next = 0
	f.fetchErrs = nil
	f.hardErr = f.hardErr[:0]
	f.fragErr = f.fragErr[:0]
	f.walking = false
	f.inItem = false
	f.inFailed = false
}

// listOnly reports whether anchors are only listed, with no check and no data.
func (f *legacyDeferFrame) listOnly() bool {
	return f.inFailed || len(f.fragErr) > 0
}

// fail records the first fragment error.
func (f *legacyDeferFrame) fail(message string) {
	if len(f.fragErr) == 0 {
		f.fragErr = appendJSONString(f.fragErr, message)
	}
}

// written reports whether item k is written to the frame.
// After a fragment error only the outermost items are written.
func (f *legacyDeferFrame) written(k int) bool {
	it := &f.items[k]
	return !it.nested || (len(f.fragErr) == 0 && !it.dropped)
}

func (f *legacyDeferFrame) addItem(path []fastjsonext.PathElement) int {
	start := len(f.paths)
	f.paths = append(f.paths, path...)
	f.items = append(f.items, legacyDeferItem{
		pathStart:     start,
		pathEnd:       len(f.paths),
		end:           len(f.items) + 1,
		nested:        f.inItem,
		firstFetchErr: -1,
		dropped:       f.inFailed,
	})
	return len(f.items) - 1
}

func (f *legacyDeferFrame) itemPath(k int) []fastjsonext.PathElement {
	return f.paths[f.items[k].pathStart:f.items[k].pathEnd]
}

// enter makes the items found below item k nested in it.
func (f *legacyDeferFrame) enter(k int) {
	f.inItem = true
	f.inFailed = f.inFailed || f.items[k].failed
}

// appendJSONString appends s as a JSON string.
func appendJSONString(dst []byte, s string) []byte {
	return astjson.StringValue(nil, s).MarshalTo(dst)
}

// legacyOutsideItem reports whether the walk of a legacy frame is outside an item.
// There it only reads the data: an error nulls nothing and ends the walk of that object or list.
func (r *Resolvable) legacyOutsideItem() bool {
	return r.legacyFrame.walking && !r.enableDeferRender
}

// startLegacyFrame starts the frame of r.currentDefer.
// With hardErr, every item gets a copy of it and the loader errors are dropped.
func (r *Resolvable) startLegacyFrame(hardErr string) {
	f := &r.legacyFrame
	f.reset()
	if hardErr != "" {
		f.hardErr = appendJSONString(f.hardErr, hardErr)
	} else {
		f.fetchErrs = r.errors.GetArray()
	}
	// From here on, r.errors holds the errors of the item checks.
	// Errors added outside an item are in no item range, so they are not written.
	r.errors = nil
	f.walking = true
}

// openLegacyItem starts the item of an anchor and reports whether the walk goes into its deferred fields.
// The check pass adds the item. The write pass starts the data of an item that passed.
func (r *Resolvable) openLegacyItem() (k int, walk bool) {
	f := &r.legacyFrame
	if r.enableRender {
		k = f.next
		f.next++
		if f.items[k].failed || !f.written(k) {
			return k, false
		}
		f.items[k].dataStart = f.data.Len()
		r.printBytes(lBrace)
		return k, true
	}
	k = f.addItem(r.path)
	if f.listOnly() {
		return k, false
	}
	if len(f.hardErr) > 0 && len(r.path) == 0 {
		// The root item of a failed fetch is null and not checked.
		f.items[k].failed = true
		return k, false
	}
	f.items[k].ownStart = r.errorCount()
	return k, true
}

// closeLegacyItem ends item k. walked tells whether the walk went into it, and failed whether its check failed.
func (r *Resolvable) closeLegacyItem(k int, walked, failed bool) {
	f := &r.legacyFrame
	if !walked {
		return
	}
	it := &f.items[k]
	if r.enableRender {
		r.printBytes(rBrace)
		it.dataEnd = f.data.Len()
		return
	}
	it.ownEnd = r.errorCount()
	it.failed = failed || r.authorizationError != nil
	r.takeLegacyFragmentError()
}

// walkLegacyPassThrough walks the fields that lead to other anchors, outside an item.
// The anchors found below item k are nested in it.
// An error ends the walk of this object only, so its result is not used.
func (r *Resolvable) walkLegacyPassThrough(obj *Object, value, parent *astjson.Value, passThrough map[int]struct{}, k int) {
	f := &r.legacyFrame
	inItem, inFailed := f.inItem, f.inFailed
	if k >= 0 {
		f.enter(k)
	}
	r.walkFields(obj, value, parent, walkFieldsFilter{passThroughFields: passThrough, passThrough: true, enabled: true})
	if k >= 0 && !r.enableRender {
		f.items[k].end = len(f.items)
	}
	f.inItem, f.inFailed = inItem, inFailed
}

// legacyFieldDenied asks the authorizer whether field is denied. It adds no error.
// An authorizer error is a fragment error.
// When anchors are only listed, it reads only cached decisions and does not call the authorizer.
func (r *Resolvable) legacyFieldDenied(value *astjson.Value, field *Field) bool {
	if r.legacyFrame.listOnly() {
		return r.fieldHasDenyDecision(value, field)
	}
	deny, err := r.decideField(value, field)
	if err != nil {
		r.legacyFrame.fail(err.Error())
		return false
	}
	return deny != nil
}

// takeLegacyFragmentError moves an authorizer or render error into the frame and reports it.
func (r *Resolvable) takeLegacyFragmentError() bool {
	switch {
	case r.authorizationError != nil:
		r.legacyFrame.fail(r.authorizationError.Error())
		r.authorizationError = nil
	case r.printErr != nil:
		r.legacyFrame.fail(r.printErr.Error())
		r.printErr = nil
	default:
		return false
	}
	return true
}

func (r *Resolvable) errorCount() int {
	return len(r.errors.GetArray())
}

// printLegacyDeferFrame writes `{"incremental":[...],"hasNext":b}`, or `{"hasNext":b}` with no item.
// With no item, the errors are dropped: the format has no other place for them.
func (r *Resolvable) printLegacyDeferFrame(hasNext bool) {
	f := &r.legacyFrame
	f.placeFetchErrors()
	r.printBytes(lBrace)
	if len(f.items) > 0 {
		r.printLegacyKey(literalIncremental)
		r.printBytes(lBrack)
		for k := range f.items {
			if !f.written(k) {
				continue
			}
			// Item 0 is always written.
			if k > 0 {
				r.printBytes(comma)
			}
			r.printLegacyDeferItem(k)
		}
		r.printBytes(rBrack)
		r.printBytes(comma)
	}
	r.printHasNext(hasNext)
	r.printBytes(rBrace)
}

// printLegacyDeferItem writes `{"data":...,"path":[...],"label":"l","errors":[...]}`.
// The errors come in this order: the copy of a failed fetch, the fetch errors, the errors of the check,
// the errors of the items inside it that are not written, and on item 0 the fragment error.
func (r *Resolvable) printLegacyDeferItem(k int) {
	f := &r.legacyFrame
	it := &f.items[k]
	path := f.itemPath(k)
	r.printBytes(lBrace)
	r.printLegacyKey(literalData)
	if it.failed || len(f.fragErr) > 0 {
		r.printBytes(null)
	} else {
		r.printBytes(f.data.Bytes()[it.dataStart:it.dataEnd])
	}
	r.printBytes(comma)
	r.printLegacyKey(literalPath)
	r.renderPath(path)
	if label := r.currentDefer.Label; label != "" {
		r.printBytes(comma)
		r.printLegacyKey(literalLabel)
		r.marshalBuf = strconv.AppendQuote(r.marshalBuf[:0], label)
		r.printBytes(r.marshalBuf)
	}
	n := 0
	if len(f.hardErr) > 0 {
		r.printLegacyErrorSeparator(&n)
		r.printLegacyError(f.hardErr, path)
	}
	r.printLegacyItemErrors(k, &n)
	for j := k + 1; j < it.end; {
		if f.written(j) {
			j = f.items[j].end
			continue
		}
		r.printLegacyItemErrors(j, &n)
		j++
	}
	if k == 0 && len(f.fragErr) > 0 {
		r.printLegacyErrorSeparator(&n)
		r.printLegacyError(f.fragErr, nil)
	}
	if n > 0 {
		r.printBytes(rBrack)
	}
	r.printBytes(rBrace)
}

// printLegacyItemErrors writes the fetch errors and the errors of the check of item k.
func (r *Resolvable) printLegacyItemErrors(k int, n *int) {
	f := &r.legacyFrame
	it := &f.items[k]
	for e := it.firstFetchErr; e >= 0; e = f.fetchErrNext[e] {
		r.printLegacyErrorSeparator(n)
		r.printNode(f.fetchErrs[e])
	}
	for _, e := range r.errors.GetArray()[it.ownStart:it.ownEnd] {
		r.printLegacyErrorSeparator(n)
		r.printNode(e)
	}
}

// printLegacyErrorSeparator opens the errors of an item before the first one, and separates the others.
func (r *Resolvable) printLegacyErrorSeparator(n *int) {
	if *n == 0 {
		r.printBytes(comma)
		r.printLegacyKey(literalErrors)
		r.printBytes(lBrack)
	} else {
		r.printBytes(comma)
	}
	*n++
}

// printLegacyError writes `{"message":m,"path":[...]}`, without "path" when it is empty.
func (r *Resolvable) printLegacyError(message []byte, path []fastjsonext.PathElement) {
	r.printBytes(lBrace)
	r.printLegacyKey(literalMessage)
	r.printBytes(message)
	if len(path) > 0 {
		r.printBytes(comma)
		r.printLegacyKey(literalPath)
		r.renderPath(path)
	}
	r.printBytes(rBrace)
}

func (r *Resolvable) printLegacyKey(key []byte) {
	r.printBytes(quote)
	r.printBytes(key)
	r.printBytes(quote)
	r.printBytes(colon)
}

// placeFetchErrors gives each fetch error to the deepest item whose path is a prefix of the error path.
// An error without a path, or under no item, goes to the first item.
func (f *legacyDeferFrame) placeFetchErrors() {
	if len(f.items) == 0 || len(f.fetchErrs) == 0 {
		return
	}
	withPath := slices.ContainsFunc(f.fetchErrs, func(e *astjson.Value) bool {
		return e.Get("path") != nil
	})
	if withPath {
		if f.itemByPath == nil {
			f.itemByPath = make(map[string]int, len(f.items))
		}
		clear(f.itemByPath)
		for k := range f.items {
			f.keyBuf = appendLegacyDeferPathKey(f.keyBuf[:0], f.itemPath(k))
			if _, ok := f.itemByPath[string(f.keyBuf)]; !ok {
				f.itemByPath[string(f.keyBuf)] = k
			}
		}
	}
	f.fetchErrNext = slices.Grow(f.fetchErrNext[:0], len(f.fetchErrs))[:len(f.fetchErrs)]
	// Going backwards and adding at the head keeps each list in order.
	for e := len(f.fetchErrs) - 1; e >= 0; e-- {
		k := 0
		if withPath {
			k = f.deepestItem(f.fetchErrs[e])
		}
		f.fetchErrNext[e] = f.items[k].firstFetchErr
		f.items[k].firstFetchErr = e
	}
}

// deepestItem returns the index of the deepest item whose path is a prefix of the path of error e, or 0.
func (f *legacyDeferFrame) deepestItem(e *astjson.Value) int {
	path := e.Get("path")
	if path == nil || path.Type() != astjson.TypeArray {
		return 0
	}
	item := 0
	f.keyBuf = f.keyBuf[:0]
	if k, ok := f.itemByPath[""]; ok {
		item = k
	}
	for _, el := range path.GetArray() {
		switch el.Type() {
		case astjson.TypeString:
			f.keyBuf = legacyDeferPathKeyName(f.keyBuf, el.GetStringBytes())
		case astjson.TypeNumber:
			f.keyBuf = legacyDeferPathKeyIndex(f.keyBuf, el.GetInt())
		default:
			return item
		}
		if k, ok := f.itemByPath[string(f.keyBuf)]; ok {
			item = k
		}
	}
	return item
}

// legacyDeferPathKeyName and legacyDeferPathKeyIndex append one path element to a path key.
// A name can not hold the 0 byte, so a key of names and indices is unique.
func legacyDeferPathKeyName(key []byte, name []byte) []byte {
	return append(append(key, 0, 'n'), name...)
}

func legacyDeferPathKeyIndex(key []byte, idx int) []byte {
	return strconv.AppendInt(append(key, 0, 'i'), int64(idx), 10)
}

func appendLegacyDeferPathKey(key []byte, path []fastjsonext.PathElement) []byte {
	for _, el := range path {
		if el.Name != "" {
			key = legacyDeferPathKeyName(key, unsafebytes.StringToBytes(el.Name))
		} else {
			key = legacyDeferPathKeyIndex(key, el.Idx)
		}
	}
	return key
}
