package resolve

import (
	"context"
	"encoding/binary"
	"io"
	"slices"

	"golang.org/x/sync/errgroup"

	"github.com/wundergraph/astjson"
	"github.com/wundergraph/go-arena"
)

// ContextSource describes how to read a hidden argument from the ancestor at Depth.
type ContextSource struct {
	// An operation root has a statically known __typename, even when the subgraph never selects it.
	RootTypeName string
	Types        []string
	Depth        int
	Selection    []ContextSelection
}

type ContextSelection struct {
	// Field is the response key of the selected field. The planner can set an alias here.
	Field    string
	Types    []string
	Children []ContextSelection
	// Object marks a field whose value feeds an input object. The loader builds a new
	// object from the Children only, so other fields of the value never reach the subgraph.
	Object bool
	// InputName is the input object field that receives the value of a child of an Object field.
	InputName string
}

func (s ContextSource) Equal(other ContextSource) bool {
	return s.Depth == other.Depth && s.RootTypeName == other.RootTypeName &&
		slices.Equal(s.Types, other.Types) && slices.EqualFunc(s.Selection, other.Selection, ContextSelection.equal)
}

func (s ContextSelection) equal(other ContextSelection) bool {
	return s.Field == other.Field && s.Object == other.Object && s.InputName == other.InputName &&
		slices.Equal(s.Types, other.Types) && slices.EqualFunc(s.Children, other.Children, ContextSelection.equal)
}

type ContextBinding struct {
	Variable string
	Sources  []ContextSource
}

func (b *ContextBinding) GetVariableKind() VariableKind { return AncestorVariableKind }
func (b *ContextBinding) Equals(other Variable) bool {
	next, ok := other.(*ContextBinding)
	if !ok || b == nil || next == nil {
		return ok && b == next
	}
	return b.Variable == next.Variable && slices.EqualFunc(b.Sources, next.Sources, ContextSource.Equal)
}
func (b *ContextBinding) TemplateSegment() TemplateSegment {
	return TemplateSegment{SegmentType: VariableSegmentType, VariableKind: AncestorVariableKind, VariableSourcePath: []string{b.Variable}, Renderer: b}
}
func (b *ContextBinding) GetKind() string { return VariableRendererKindJson }
func (b *ContextBinding) RenderVariable(_ context.Context, value *astjson.Value, out io.Writer) error {
	_, err := out.Write(value.MarshalTo(nil))
	return err
}

func fetchContextBindings(fetch Fetch) (out []ContextBinding) {
	var header, footer *InputTemplate
	switch f := fetch.(type) {
	case *BatchEntityFetch:
		header, footer = &f.Input.Header, &f.Input.Footer
	case *EntityFetch:
		header, footer = &f.Input.Header, &f.Input.Footer
	default:
		return nil
	}
	for _, t := range []*InputTemplate{header, footer} {
		for _, s := range t.Segments {
			if b, ok := s.Renderer.(*ContextBinding); ok {
				out = append(out, *b)
			}
		}
	}
	return
}

// The entity and all its targets already belong to the response arena. Scalar
// values can be shared because subsequent merges replace them in their parent.
func copyEntityContainers(a arena.Arena, value *astjson.Value) *astjson.Value {
	switch value.Type() {
	case astjson.TypeObject:
		out := astjson.ObjectValue(a)
		value.GetObject().Visit(func(key []byte, field *astjson.Value) {
			out.Set(a, string(key), copyEntityContainers(a, field))
		})
		return out
	case astjson.TypeArray:
		out := astjson.ArrayValue(a)
		for i, element := range value.GetArray() {
			out.SetArrayItem(a, i, copyEntityContainers(a, element))
		}
		return out
	default:
		return value
	}
}

type contextGroup struct {
	variables *astjson.Value
	items     []*astjson.Value
}

func (l *Loader) resolveContextGroups(ctx context.Context, item *FetchItem, bindings []ContextBinding) error {
	l.dataBuffer.Lock()
	blocked, skip := l.failedDependencyTargetsLocked(item)
	if skip {
		l.dataBuffer.Unlock()
		return nil
	}
	groups, failedItems := l.contextGroups(item.FetchPath, bindings, blocked)
	if len(failedItems) > 0 {
		l.recordContextTargetsLocked(item.Fetch.Dependencies().FetchID, failedItems)
	}
	l.dataBuffer.Unlock()
	// Each distinct ancestor binding can require a separate subgraph request.
	// Bound per-fetch fan-out even when every item in a large list has a different binding.
	const maxConcurrentContextGroups = 8
	var loads errgroup.Group
	if len(groups) > 1 {
		loads.SetLimit(maxConcurrentContextGroups)
	}
	if len(groups) == 0 {
		// Prepare the fetch without items, as for an ordinary fetch, so this request gets its own skipped-load trace.
		groups = []contextGroup{{}}
	}
	for _, group := range groups {
		l.dataBuffer.Lock()
		prepared, err := l.prepareItems(item, group.items, group.variables)
		l.dataBuffer.Unlock()
		if len(groups) == 1 {
			return l.executePrepared(ctx, prepared, err)
		}
		loads.Go(func() error { return l.executePrepared(ctx, prepared, err) })
	}
	return loads.Wait()
}

func (b *ContextBinding) sourceFor(ancestors []*astjson.Value) (*ContextSource, *astjson.Value) {
	for i := range b.Sources {
		source := &b.Sources[i]
		if source.Depth < 0 || source.Depth >= len(ancestors) {
			continue
		}
		ancestor := ancestors[source.Depth]
		if len(source.Types) == 0 || slices.Contains(source.Types, string(ancestor.GetStringBytes("__typename"))) {
			return source, ancestor
		}
	}
	return nil, nil
}

// A depth-first walk visits the receivers of an ancestor consecutively. Keep
// the last projection per argument so a changing inner binding doesn't cause
// a shared outer list to be projected and serialized again.
type contextProjection struct {
	source   *ContextSource
	ancestor *astjson.Value
	value    *astjson.Value
	failed   bool
	id       uint64

	valueIDs map[string]uint64
	encoded  []byte
}

func (p *contextProjection) read(l *Loader, binding *ContextBinding, ancestors []*astjson.Value, blocked taintedObjects) {
	source, ancestor := binding.sourceFor(ancestors)
	if p.value != nil && p.source == source && p.ancestor == ancestor {
		return
	}
	p.source, p.ancestor = source, ancestor
	p.value, p.failed, p.id = astjson.NullValue, false, 0
	if source == nil {
		return
	}
	if source.RootTypeName != "" {
		p.value = astjson.StringValue(l.jsonArena, source.RootTypeName)
	} else if len(source.Selection) > 0 {
		p.value, p.failed = l.contextValue(ancestor, source.Selection, blocked)
	}
	if p.failed || p.value.Type() == astjson.TypeNull {
		return
	}

	// Equal values on different ancestors belong to the same group. Intern the
	// encoded value once and use the small ID in each receiver's argument tuple.
	p.encoded = p.value.MarshalTo(p.encoded[:0])
	if p.id = p.valueIDs[string(p.encoded)]; p.id == 0 {
		if p.valueIDs == nil {
			p.valueIDs = make(map[string]uint64)
		}
		p.id = uint64(len(p.valueIDs) + 1)
		p.valueIDs[string(p.encoded)] = p.id
	}
}

func (l *Loader) contextGroups(path []FetchItemPathElement, bindings []ContextBinding, blocked taintedObjects) ([]contextGroup, []*astjson.Value) {
	projections := make([]contextProjection, len(bindings))
	byValues := make(map[string]int)
	var groups []contextGroup
	var failedItems []*astjson.Value
	var tuple []byte
	l.walkFetchPath(path, blocked, true, func(obj *astjson.Value, ancestors []*astjson.Value) {
		if obj == nil || obj.Type() == astjson.TypeNull {
			return
		}
		tuple = tuple[:0]
		for i := range bindings {
			projection := &projections[i]
			projection.read(l, &bindings[i], ancestors, blocked)
			if projection.failed {
				failedItems = append(failedItems, obj)
				return
			}
			tuple = binary.AppendUvarint(tuple, projection.id)
		}
		idx, ok := byValues[string(tuple)]
		if !ok {
			idx = len(groups)
			byValues[string(tuple)] = idx
			vars := astjson.ObjectValue(l.jsonArena)
			for i := range bindings {
				vars.Set(l.jsonArena, bindings[i].Variable, projections[i].value)
			}
			groups = append(groups, contextGroup{variables: vars})
		}
		groups[idx].items = append(groups[idx].items, obj)
	})
	return groups, failedItems
}

// Follow only the selected response path. A failed source can live on a
// sibling of the receiving entity, and must not be mistaken for a nullable value.
func (l *Loader) contextValue(obj *astjson.Value, selection []ContextSelection, blocked taintedObjects) (value *astjson.Value, failed bool) {
	if _, failed := blocked[obj]; failed {
		return astjson.NullValue, true
	}
	if obj == nil {
		// The subgraph omitted a selected field. Only an explicit null is a successful value.
		return astjson.NullValue, true
	}
	if obj.Type() == astjson.TypeNull {
		return astjson.NullValue, false
	}
	if obj.Type() == astjson.TypeArray {
		if _, failed := l.dataBuffer.failedContextFields[contextField{parent: obj}]; failed {
			return astjson.NullValue, true
		}
	}
	if len(selection) == 0 {
		return obj, false
	}
	if obj.Type() == astjson.TypeArray {
		result := astjson.ArrayValue(l.jsonArena)
		for i, element := range obj.GetArray() {
			value, failed := l.contextValue(element, selection, blocked)
			if failed {
				return astjson.NullValue, true
			}
			result.SetArrayItem(l.jsonArena, i, value)
		}
		return result, false
	}
	for _, step := range selection {
		if step.Field != "" {
			if _, failed := l.dataBuffer.failedContextFields[contextField{parent: obj, name: step.Field}]; failed {
				return astjson.NullValue, true
			}
			if step.Object {
				return l.contextObject(obj.Get(step.Field), step.Children, blocked)
			}
			return l.contextValue(obj.Get(step.Field), step.Children, blocked)
		}
		if slices.Contains(step.Types, string(obj.GetStringBytes("__typename"))) {
			return l.contextValue(obj, step.Children, blocked)
		}
	}
	return astjson.NullValue, false
}

// contextObject builds the input object of a projection on the loader arena, with
// the fields in selection order. A list maps the projection over its elements.
func (l *Loader) contextObject(obj *astjson.Value, fields []ContextSelection, blocked taintedObjects) (*astjson.Value, bool) {
	if _, failed := blocked[obj]; failed {
		return astjson.NullValue, true
	}
	if obj == nil || obj.Type() == astjson.TypeNull {
		return astjson.NullValue, false
	}
	if obj.Type() == astjson.TypeArray {
		if _, failed := l.dataBuffer.failedContextFields[contextField{parent: obj}]; failed {
			return astjson.NullValue, true
		}
		result := astjson.ArrayValue(l.jsonArena)
		for i, element := range obj.GetArray() {
			value, failed := l.contextObject(element, fields, blocked)
			if failed {
				return astjson.NullValue, true
			}
			result.SetArrayItem(l.jsonArena, i, value)
		}
		return result, false
	}
	result := astjson.ObjectValue(l.jsonArena)
	for _, field := range fields {
		if _, failed := l.dataBuffer.failedContextFields[contextField{parent: obj, name: field.Field}]; failed {
			return astjson.NullValue, true
		}
		var value *astjson.Value
		var failed bool
		if field.Object {
			value, failed = l.contextObject(obj.Get(field.Field), field.Children, blocked)
		} else {
			value, failed = l.contextValue(obj.Get(field.Field), nil, blocked)
		}
		if failed {
			return astjson.NullValue, true
		}
		result.Set(l.jsonArena, field.InputName, value)
	}
	return result, false
}
