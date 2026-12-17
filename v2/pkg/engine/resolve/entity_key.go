package resolve

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/wundergraph/astjson"
	"github.com/wundergraph/go-arena"
)

type entityKeyRenderer struct {
	kind string
	node *Object
	key  entityKeyPlan
}

func (g *entityKeyRenderer) GetKind() string {
	return g.kind
}

// Preserve the plan JSON without exposing the snapshot to decoding.
func (g *entityKeyRenderer) MarshalJSON() ([]byte, error) {
	return json.Marshal(GraphQLVariableResolveRenderer{Kind: g.kind, Node: g.node})
}

func (g *GraphQLVariableResolveRenderer) planEntityKey() VariableRenderer {
	if g == nil {
		return g
	}
	key := compileEntityKey(g.Node)
	if key == nil {
		return g
	}

	// Copy leaves names, paths and guards shared. Detach them so the
	// fallback walk always sees the same selection as the descriptor.
	obj := g.Node.Copy().(*Object)
	if obj.Path != nil {
		obj.Path = []string{}
	}
	obj.Fields[0].Value.(*String).Path = []string{"__typename"}
	obj.Fields[1].Value.(*Scalar).Path = []string{key.path}
	for _, field := range obj.Fields {
		field.Name = bytes.Clone(field.Name)
		if field.OnTypeNames != nil {
			field.OnTypeNames = [][]byte{[]byte(key.typeName)}
		}
	}
	return &entityKeyRenderer{kind: g.Kind, node: obj, key: *key}
}

// entityKeyPlan describes a representation with a dynamic __typename and one
// scalar field. Output aliases are independent of the lookup path.
type entityKeyPlan struct {
	prefix, separator string
	path, typeName    string
}

func compileEntityKey(node Node) *entityKeyPlan {
	obj, ok := node.(*Object)
	if !ok || obj == nil || len(obj.Path) != 0 || len(obj.Fields) != 2 ||
		len(obj.PossibleTypes) != 0 || len(obj.InaccessibleTypes) != 0 {
		return nil
	}
	first, second := obj.Fields[0], obj.Fields[1]
	if first == nil || second == nil {
		return nil
	}
	typ, ok := first.Value.(*String)
	if !ok || typ == nil || typ.Export != nil || len(typ.Path) != 1 || typ.Path[0] != "__typename" {
		return nil
	}
	key, ok := second.Value.(*Scalar)
	if !ok || key == nil || key.Export != nil || len(key.Path) != 1 || key.Path[0] == "" || key.Path[0] == "__typename" {
		return nil
	}
	if !fastPlanEligible(obj, false) {
		return nil
	}

	var guard string
	for _, field := range obj.Fields {
		if field.Info != nil || len(field.Name) == 0 {
			return nil
		}
		// The ordinary writer emits field names literally. Only fold names
		// that can be used verbatim inside JSON quotes.
		for _, c := range field.Name {
			if c < ' ' || c == '"' || c == '\\' || c >= utf8.RuneSelf {
				return nil
			}
		}
		if field.OnTypeNames == nil {
			continue
		}
		if len(field.OnTypeNames) != 1 || len(field.OnTypeNames[0]) == 0 {
			return nil
		}
		name := string(field.OnTypeNames[0])
		if guard != "" && guard != name {
			return nil
		}
		guard = name
	}
	return &entityKeyPlan{
		prefix:    `{"` + string(first.Name) + `":`,
		separator: `,"` + string(second.Name) + `":`,
		path:      strings.Clone(key.Path[0]),
		typeName:  guard,
	}
}

// A miss leaves even the spare capacity of dst untouched for the ordinary walk.
func (k *entityKeyPlan) appendTo(dst []byte, data *astjson.Value) []byte {
	obj := data.GetObject()
	if obj == nil {
		return nil
	}
	typ := obj.Get("__typename")
	if typ == nil || typ.Type() != astjson.TypeString || k.typeName != "" && string(typ.GetStringBytes()) != k.typeName {
		return nil
	}
	value := obj.Get(k.path)
	if astjson.ValueIsNull(value) || value.Type() == astjson.TypeObject || value.Type() == astjson.TypeArray {
		return nil
	}

	dst = append(dst, k.prefix...)
	dst = typ.MarshalTo(dst)
	dst = append(dst, k.separator...)
	dst = value.MarshalTo(dst)
	return append(dst, '}')
}

func (g *entityKeyRenderer) RenderVariable(ctx context.Context, data *astjson.Value, out io.Writer) error {
	return g.RenderVariableWithArena(ctx, nil, data, out)
}

func (g *entityKeyRenderer) RenderVariableWithArena(_ context.Context, dataArena arena.Arena, data *astjson.Value, out io.Writer) error {
	r := getVariableResolvable()
	defer _graphQLVariableResolveRendererPool.Put(r)

	switch out.(type) {
	case *bytes.Buffer, *arena.Buffer:
		rendered := g.key.appendTo(r.marshalBuf[:0], data)
		if rendered == nil {
			// The selection already passed fastPlanEligible and has no root path.
			rendered = r.appendFastValue(r.marshalBuf[:0], g.node, data)
		}
		if rendered != nil {
			return r.writeVariable(out, rendered)
		}
	}

	// Only the walk installs request state on the pooled resolver.
	defer r.Reset()
	r.astjsonArena = dataArena
	r.depth = 1
	r.out = out
	return r.walkVariable(g.node, data)
}
