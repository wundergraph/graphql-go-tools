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
	dst = r.appendFastObject(append(dst, `{"data":`...), root, value)
	if dst == nil {
		return nil
	}
	return append(dst, '}')
}

func (r *Resolvable) appendFastObject(dst []byte, obj *Object, value *astjson.Value) []byte {
	if value.Type() != astjson.TypeObject {
		return nil
	}
	typeName := value.GetStringBytes("__typename")
	if typeName == nil && obj.isAbstract() {
		return nil
	}
	if typeName != nil && len(obj.PossibleTypes) != 0 {
		if _, ok := obj.PossibleTypes[string(typeName)]; !ok {
			return nil
		}
	}

	dst = append(dst, '{')
	first := true
	for _, field := range obj.Fields {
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
		dst = r.appendFastNode(dst, field.Value, value)
		if dst == nil {
			return nil
		}
	}
	return append(dst, '}')
}

func (r *Resolvable) appendFastNode(dst []byte, node Node, parent *astjson.Value) []byte {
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

	value := parent.Get(node.NodePath()...)
	if astjson.ValueIsNull(value) {
		if !node.NodeNullable() {
			return nil
		}
		return append(dst, "null"...)
	}

	switch n := node.(type) {
	case *Object:
		return r.appendFastObject(dst, n, value)
	case *Array:
		if value.Type() != astjson.TypeArray {
			return nil
		}
		dst = append(dst, '[')
		for i, item := range value.GetArray() {
			if i != 0 {
				dst = append(dst, ',')
			}
			dst = r.appendFastNode(dst, n.Item, item)
			if dst == nil {
				return nil
			}
		}
		return append(dst, ']')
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
