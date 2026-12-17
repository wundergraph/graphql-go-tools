package resolve

import "github.com/wundergraph/astjson"

func (r *Resolvable) requiresFieldWalk() bool {
	return r.deferMode || r.options.EnableCostControl ||
		r.ctx != nil && (r.ctx.fieldRenderer != nil || r.ctx.authorizer != nil) ||
		r.authorization != nil && r.authorization.preFetchEnabled()
}

// Check the selection once before appending any data. Each list contributes
// just its item plan, even when the response contains thousands of items.
func fastPlanEligible(node Node, truncateFloats bool) bool {
	switch n := node.(type) {
	case *Object:
		if n.Unresolvable {
			return false
		}
		for _, field := range n.Fields {
			if len(field.ParentOnTypeNames) != 0 || field.Defer != nil || field.Stream != nil ||
				!fastPlanEligible(field.Value, truncateFloats) {
				return false
			}
		}
		return true
	case *Array:
		return n.SkipItem == nil && fastPlanEligible(n.Item, truncateFloats)
	case *String:
		return !n.UnescapeResponseJson
	case *Float:
		return !truncateFloats
	case *Boolean, *Integer, *BigInt, *Scalar, *Enum, *StaticString, *Null, *EmptyObject, *EmptyArray:
		return true
	default:
		return false
	}
}

// The append helpers return nil if any selection needs the regular walk.
// They leave the data tree intact for null propagation and write only into
// scratch space until every field has been checked.
func (r *Resolvable) appendFastResponse(dst []byte, root *Object) []byte {
	// Extension filtering and authorizer callbacks belong to the regular walk.
	if r.requiresFieldWalk() || r.hasErrors() || len(r.subgraphExtensions) != 0 || r.hasExtensions() ||
		!fastPlanEligible(root, r.options.ApolloCompatibilityTruncateFloatValues) {
		return nil
	}

	value := r.data.Get(root.Path...)
	if astjson.ValueIsNull(value) {
		return nil
	}
	dst = r.appendFastObject(append(dst, `{"data":`...), root, value, nil)
	if dst == nil {
		return nil
	}
	return append(dst, '}')
}

// Hints live on the stack for one list. Shared plans never retain a row
// or a position learned from another request.
type fieldHint struct {
	key      string
	position int
	value    *astjson.Value
}

type fieldHints struct {
	layout   *rowLayout
	fields   []fieldHint
	typeName int  // Index of the __typename path, or -1 when absent.
	concrete bool // Only the object's own type is possible and none are inaccessible.
}

func (obj *Object) prepareFieldHints(buf []fieldHint) fieldHints {
	if len(obj.Path) != 0 || len(obj.Fields) > len(buf) {
		return fieldHints{}
	}
	typeName := -1
	for i, field := range obj.Fields {
		path := field.Value.NodePath()
		if len(path) != 1 || field.OnTypeNames != nil || field.Value.NodeKind() == NodeKindStaticString {
			return fieldHints{}
		}
		for j := range i {
			if buf[j].key == path[0] {
				return fieldHints{}
			}
		}
		if path[0] == "__typename" {
			typeName = i
		}
		buf[i] = fieldHint{key: path[0], position: i}
	}
	return fieldHints{
		fields:   buf[:len(obj.Fields)],
		typeName: typeName,
		concrete: len(obj.PossibleTypes) == 1 && len(obj.InaccessibleTypes) == 0 && !obj.isAbstract(),
	}
}

// A hint can match a later duplicate. Accept a row only when every
// distinct planned key is present and together they account for every
// member. Otherwise use the ordinary first-match lookup for the whole row.
func (h *fieldHints) lookup(row *astjson.Object) bool {
	if row.Len() != len(h.fields) {
		return false
	}
	for i := range h.fields {
		v, next := row.GetHinted(h.fields[i].key, h.fields[i].position)
		if v == nil {
			return false
		}
		h.fields[i].value = v
		h.fields[i].position = next - 1
	}
	return true
}

func (r *Resolvable) appendFastObject(dst []byte, obj *Object, value *astjson.Value, hints *fieldHints) []byte {
	row := value.GetObject()
	if row == nil {
		return nil
	}
	var typeValue *astjson.Value
	matched := hints != nil && hints.lookup(row)
	if matched {
		// Layouts exclude type conditions and __typename. A full key
		// match proves there is no extra __typename to check.
		if hints.layout != nil {
			for i, prefix := range hints.layout.prefixes {
				dst = append(dst, prefix...)
				v := hints.fields[i].value
				if v.Type() == hints.layout.fields[i].Kind {
					dst = v.MarshalTo(dst)
					continue
				}
				dst = r.appendFastValue(dst, obj.Fields[i].Value, v)
				if dst == nil {
					return nil
				}
			}
			return append(dst, '}')
		}
		// An exact match also proves the absence of an unselected __typename.
		if hints.typeName >= 0 {
			typeValue = hints.fields[hints.typeName].value
		}
	} else {
		typeValue = row.Get("__typename")
	}
	var typeName []byte
	if typeValue != nil {
		typeName = typeValue.GetStringBytes()
	}
	// The type constraint applies even when this row misses the field hints.
	if hints != nil && hints.concrete {
		if typeName != nil && string(typeName) != obj.TypeName {
			return nil
		}
	} else if typeName == nil {
		if obj.isAbstract() {
			return nil
		}
	} else if len(obj.PossibleTypes) != 0 {
		if _, ok := obj.PossibleTypes[string(typeName)]; !ok {
			return nil
		}
	}

	dst = append(dst, '{')
	first := true
	for i, field := range obj.Fields {
		if field.OnTypeNames != nil && skipFieldOnTypeNames(field, typeName) {
			continue
		}
		if !first {
			dst = append(dst, ',')
		}
		first = false
		dst = append(dst, '"')
		dst = append(dst, field.Name...)
		dst = append(dst, '"', ':')
		_, static := field.Value.(*StaticString)
		if matched {
			dst = r.appendFastValue(dst, field.Value, hints.fields[i].value)
		} else if path := field.Value.NodePath(); len(path) == 1 && !static {
			v := typeValue
			if path[0] != "__typename" {
				v = row.Get(path[0])
			}
			dst = r.appendFastValue(dst, field.Value, v)
		} else {
			dst = r.appendFastPath(dst, field.Value, value, path)
		}
		if dst == nil {
			return nil
		}
	}
	return append(dst, '}')
}

func (r *Resolvable) appendFastNode(dst []byte, node Node, parent *astjson.Value) []byte {
	return r.appendFastPath(dst, node, parent, node.NodePath())
}

func (r *Resolvable) appendFastPath(dst []byte, node Node, parent *astjson.Value, path []string) []byte {
	switch n := node.(type) {
	case *StaticString:
		dst = append(dst, '"')
		dst = append(dst, n.Value...)
		return append(dst, '"')
	case *Null:
		return append(dst, "null"...)
	case *EmptyObject:
		return append(dst, '{', '}')
	case *EmptyArray:
		return append(dst, '[', ']')
	}
	if len(path) != 0 {
		parent = parent.Get(path...)
	}
	return r.appendFastValue(dst, node, parent)
}

func (r *Resolvable) appendFastValue(dst []byte, node Node, value *astjson.Value) []byte {
	if astjson.ValueIsNull(value) {
		if !node.NodeNullable() {
			return nil
		}
		return append(dst, "null"...)
	}

	switch n := node.(type) {
	case *Object:
		return r.appendFastObject(dst, n, value, nil)
	case *Array:
		if value.Type() != astjson.TypeArray {
			return nil
		}
		return r.appendFastArray(dst, n.Item, value)
	case *String:
		if value.Type() != astjson.TypeString || n.IsTypeName && len(r.renameTypeNames) != 0 {
			return nil
		}
	case *Enum:
		if value.Type() != astjson.TypeString {
			return nil
		}
		name := string(value.GetStringBytes())
		if !n.isValidValue(name) || !n.isAccessibleValue(name) {
			return nil
		}
	case *Boolean:
		if value.Type() != astjson.TypeTrue && value.Type() != astjson.TypeFalse {
			return nil
		}
	case *Integer, *Float:
		if value.Type() != astjson.TypeNumber {
			return nil
		}
	}
	return value.MarshalTo(dst)
}

func (r *Resolvable) appendFastArray(dst []byte, item Node, array *astjson.Value) []byte {
	// Another selection can request different fields from the same list.
	// Element access (including an entity merge) invalidates the range.
	var layout *rowLayout
	if r.rows.plan != nil {
		layout = r.rows.plan.rows.forItem(item)
		if layout != nil && r.rows.decoder != nil {
			if out, ok := array.AppendRows(dst, layout.matcher); ok {
				return out
			}
		}
	}
	values := array.GetArray()
	if layout != nil && r.rows.decoder != nil && len(values) >= 128 {
		// A short list (including an empty sibling) shouldn't prevent
		// projection. Back off for 15 large bodies after a sizable miss.
		r.rows.plan.rows.skip.Store(15)
	}
	var hints fieldHints
	obj, ok := item.(*Object)
	if ok && len(values) > 1 {
		var buf [32]fieldHint
		hints = obj.prepareFieldHints(buf[:])
		hints.layout = layout
	}
	dst = append(dst, '[')
	for i, value := range values {
		if i != 0 {
			dst = append(dst, ',')
		}
		if hints.fields != nil && !astjson.ValueIsNull(value) {
			dst = r.appendFastObject(dst, obj, value, &hints)
		} else {
			dst = r.appendFastNode(dst, item, value)
		}
		if dst == nil {
			return nil
		}
	}
	return append(dst, ']')
}
