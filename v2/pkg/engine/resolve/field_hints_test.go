package resolve

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/wundergraph/astjson"
)

func hintedList(item *Object) *Object {
	return &Object{Fields: []*Field{{
		Name: []byte("rows"), Value: &Array{Path: []string{"items"}, Item: item},
	}}}
}

func TestSinglePassFieldHints(t *testing.T) {
	id := &Field{Name: []byte("id"), Value: &Integer{Path: []string{"id"}}}
	label := &Field{Name: []byte("label"), Value: &String{Path: []string{"name"}, Nullable: true}}
	item := &Object{Nullable: true, Fields: []*Field{id, label}}
	var buf [2]fieldHint
	hints := item.prepareFieldHints(buf[:])
	require.Equal(t, fieldHints{fields: []fieldHint{{key: "id"}, {key: "name", position: 1}}, typeName: -1}, hints)
	require.Same(t, &buf[0], &hints.fields[0])

	check := func(row string, idPos, namePos int) {
		t.Helper()
		object := astjson.MustParse(row).GetObject()
		require.True(t, hints.lookup(object))
		require.Equal(t, idPos, hints.fields[0].position)
		require.Equal(t, namePos, hints.fields[1].position)
		require.Same(t, object.Get("id"), hints.fields[0].value)
		require.Same(t, object.Get("name"), hints.fields[1].value)
	}
	check(`{"name":"Sam","id":1}`, 1, 0)
	check(`{"name":"Kim","id":2}`, 1, 0)
	check(`{"id":3,"name":null}`, 0, 1)
	for _, row := range []string{`{"id":4}`, `{"id":5,"other":true}`, `{"name":"first","name":"second","id":6}`} {
		require.False(t, hints.lookup(astjson.MustParse(row).GetObject()))
	}
	check(`{"name":"Zoe","id":7}`, 1, 0)
	require.Zero(t, item.prepareFieldHints(buf[:1]))
	for _, obj := range []*Object{
		{Path: []string{"nested"}, Fields: item.Fields},
		{Fields: []*Field{{Value: &String{}}}},
		{Fields: []*Field{{Value: &StaticString{Path: []string{"name"}}}}},
		{Fields: []*Field{{Value: &String{Path: []string{"nested", "id"}}}}},
		{Fields: []*Field{id, {Name: []byte("alias"), Value: &Integer{Path: []string{"id"}}}}},
		{Fields: []*Field{id, {Value: &String{Path: []string{"name"}}, OnTypeNames: [][]byte{}}}},
	} {
		require.Zero(t, obj.prepareFieldHints(buf[:]))
	}
}

func TestSinglePassChangingRows(t *testing.T) {
	t.Parallel()
	item := &Object{Nullable: true, Fields: []*Field{
		{Name: []byte("id"), Value: &Integer{Path: []string{"id"}}},
		{Name: []byte("label"), Value: &String{Path: []string{"name"}, Nullable: true}},
	}}
	root := hintedList(item)
	// The first row teaches the lookup to try id at position one. Both
	// duplicate rows have another id there, including an escaped key.
	const input = `{"items":[{"name":"A","id":1},{"id":2,"id":20},{"id":3,"\u0069d":30,"name":"C"},null,{"id":4,"name":null},{"other":0,"id":5},{"id":6},{"name":"G","id":7}]}`
	const want = `{"data":{"rows":[{"id":1,"label":"A"},{"id":2,"label":null},{"id":3,"label":"C"},null,{"id":4,"label":null},{"id":5,"label":null},{"id":6,"label":null},{"id":7,"label":"G"}]}}`
	require.Equal(t, want, compareSinglePass(t, root, input, nil, true))
	compareSinglePass(t, root, `{"items":[{"id":1},{"name":"A"}]}`, nil, false)
	compareSinglePass(t, root, `{"items":[{"id":1},42]}`, nil, false)

	t.Run("nested lists", func(t *testing.T) {
		outer := hintedList(&Object{Fields: []*Field{
			{Name: []byte("people"), Value: root.Fields[0].Value},
			{Name: []byte("team"), Value: &String{Path: []string{"team"}}},
		}})
		const input = `{"items":[{"team":"A","items":[{"id":1,"name":"X"},{"name":"Y","id":2}]},{"items":[{"name":null,"id":3},{"id":4}],"team":"B"}]}`
		const want = `{"data":{"rows":[{"people":[{"id":1,"label":"X"},{"id":2,"label":"Y"}],"team":"A"},{"people":[{"id":3,"label":null},{"id":4,"label":null}],"team":"B"}]}}`
		require.Equal(t, want, compareSinglePass(t, outer, input, nil, true))
	})

	t.Run("same path twice", func(t *testing.T) {
		aliases := hintedList(&Object{Fields: []*Field{
			item.Fields[0], {Name: []byte("copy"), Value: item.Fields[0].Value},
		}})
		const input = `{"items":[{"id":1,"id":2},{"id":3,"id":4}]}`
		const want = `{"data":{"rows":[{"id":1,"copy":1},{"id":3,"copy":3}]}}`
		require.Equal(t, want, compareSinglePass(t, aliases, input, nil, true))
	})

	for _, tc := range []struct{ name, input string }{
		{"id first", `{"items":[{"id":1,"name":"A"},{"id":2,"name":"B"}]}`},
		{"name first", `{"items":[{"name":"A","id":1},{"name":"B","id":2}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const want = `{"data":{"rows":[{"id":1,"label":"A"},{"id":2,"label":"B"}]}}`
			require.Equal(t, want, compareSinglePass(t, root, tc.input, nil, true))
		})
	}
}

func TestSinglePassHintedTypeNames(t *testing.T) {
	id := &Field{Name: []byte("id"), Value: &Integer{Path: []string{"id"}}}
	kind := &Field{Name: []byte("kind"), Value: &String{Path: []string{"__typename"}, IsTypeName: true, Nullable: true}}
	obj := &Object{TypeName: "Node", PossibleTypes: map[string]struct{}{"User": {}}, Fields: []*Field{kind, id}}
	root := hintedList(obj)
	var buf [2]fieldHint
	require.False(t, obj.prepareFieldHints(buf[:]).concrete)
	const input = `{"items":[{"id":1,"__typename":"User"},{"__typename":"User","id":2}]}`
	require.Equal(t, `{"data":{"rows":[{"kind":"User","id":1},{"kind":"User","id":2}]}}`, compareSinglePass(t, root, input, nil, true))
	const missing = `{"items":[{"id":1,"__typename":"User"},{"id":2}]}`
	compareSinglePass(t, root, missing, nil, false)
	obj.TypeName = "User"
	require.True(t, obj.prepareFieldHints(buf[:]).concrete)
	require.Equal(t, `{"data":{"rows":[{"kind":"User","id":1},{"kind":null,"id":2}]}}`, compareSinglePass(t, root, missing, nil, true))
	compareSinglePass(t, root, `{"items":[{"id":1,"__typename":"User"},{"id":2,"__typename":"Office"}]}`, nil, false)
	t.Run("typename position follows the source path", func(t *testing.T) {
		item := &Object{TypeName: "Node", PossibleTypes: obj.PossibleTypes, Fields: []*Field{id, kind}}
		var buf [2]fieldHint
		hints := item.prepareFieldHints(buf[:])
		require.Equal(t, 1, hints.typeName)
		require.Equal(t, `{"data":{"rows":[{"id":1,"kind":"User"},{"id":2,"kind":"User"}]}}`, compareSinglePass(t, hintedList(item), input, nil, true))
	})
	t.Run("concrete type without a selected typename", func(t *testing.T) {
		name := &Field{Name: []byte("name"), Value: &String{Path: []string{"name"}, Nullable: true}}
		item := &Object{TypeName: "User", PossibleTypes: map[string]struct{}{"User": {}}, Fields: []*Field{id, name}}
		users := hintedList(item)
		const rows = `{"items":[{"name":"Sam","id":1},{"id":2,"name":"Kim"}]}`
		const want = `{"data":{"rows":[{"id":1,"name":"Sam"},{"id":2,"name":"Kim"}]}}`
		require.Equal(t, want, compareSinglePass(t, users, rows, nil, true))
		const extra = `{"items":[{"id":1,"name":"Sam","__typename":"User"},{"id":2,"name":"Kim"}]}`
		require.Equal(t, want, compareSinglePass(t, users, extra, nil, true))
		compareSinglePass(t, users, `{"items":[{"id":1,"name":"Sam"},{"id":2,"name":"Kim","__typename":"Office"}]}`, nil, false)
		compareSinglePass(t, users, `{"items":[{"id":1,"name":"Sam"},{"id":2,"__typename":"Office"}]}`, nil, false)
		item.TypeName = "Node"
		compareSinglePass(t, users, rows, nil, false)
	})
	obj.InaccessibleTypes = map[string]struct{}{"Hidden": {}}
	require.False(t, obj.prepareFieldHints(buf[:]).concrete)
	obj.InaccessibleTypes = nil
	obj.PossibleTypes = nil
	id.OnTypeNames = [][]byte{[]byte("User")}
	const mixed = `{"items":[{"id":1,"__typename":"User"},{"id":2,"__typename":"Office"},{"id":3}]}`
	require.Equal(t, `{"data":{"rows":[{"kind":"User","id":1},{"kind":"Office"},{"kind":null}]}}`, compareSinglePass(t, root, mixed, nil, true))
}

func TestSinglePassConcreteTypeHint(t *testing.T) {
	item := &Object{
		TypeName:      "User",
		PossibleTypes: map[string]struct{}{"User": {}},
		Fields:        []*Field{{Name: []byte("id"), Value: &Integer{Path: []string{"id"}}}},
	}
	var buf [1]fieldHint
	hints := item.prepareFieldHints(buf[:])

	// Replace the map after preparing the hints so a second membership
	// lookup would reject User and accept Office.
	item.PossibleTypes = map[string]struct{}{"Office": {}}
	r := NewResolvable(nil, ResolvableOptions{})
	for _, row := range []string{`{"id":1}`, `{"id":1,"__typename":"User"}`} {
		require.Equal(t, `{"id":1}`, string(r.appendFastObject(nil, item, astjson.MustParse(row), &hints)), row)
	}
	require.Nil(t, r.appendFastObject(nil, item, astjson.MustParse(`{"id":1,"__typename":"Office"}`), &hints))
}

func TestSinglePassRepresentationFields(t *testing.T) {
	onUser := [][]byte{[]byte("User")}
	item := &Object{Nullable: true, Fields: []*Field{
		{Name: []byte("__typename"), Value: &StaticString{Path: []string{"__typename"}, Value: "Node"}, OnTypeNames: onUser},
		{Name: []byte("id"), Value: &Scalar{Path: []string{"id"}}, OnTypeNames: onUser},
	}}
	const input = `{"items":[{"__typename":"User","id":1},{"__typename":"User","id":2}]}`
	const want = `{"data":{"rows":[{"__typename":"Node","id":1},{"__typename":"Node","id":2}]}}`
	require.Equal(t, want, compareSinglePass(t, hintedList(item), input, nil, true))
}

type countedFieldPath struct {
	Node

	reads int
}

func (n *countedFieldPath) NodePath() []string {
	n.reads++
	return n.Node.NodePath()
}

func TestSinglePassListPathReads(t *testing.T) {
	field := &countedFieldPath{Node: &Scalar{Path: []string{"code"}}}
	obj := &Object{Fields: []*Field{{Name: []byte("id"), Value: field}}}
	rows := astjson.MustParse(`[{"code":1},{"extra":true,"code":2},{"code":3}]`)
	r := NewResolvable(nil, ResolvableOptions{})
	got := r.appendFastArray(nil, obj, rows)
	require.Equal(t, `[{"id":1},{"id":2},{"id":3}]`, string(got))
	require.Equal(t, 2, field.reads, "the plan and the row with an extra key each need the path once")
	field.reads = 0
	require.Equal(t, `[{"id":2}]`, string(r.appendFastArray(nil, obj, astjson.MustParse(`[{"extra":true,"code":2}]`))))
	require.Equal(t, 1, field.reads)
}
