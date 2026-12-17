package resolve

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/wundergraph/astjson"
	"github.com/wundergraph/go-arena"
)

type entityKeyWriter struct{ bytes.Buffer }

func (w *entityKeyWriter) Write(p []byte) (int, error) {
	if w.Len() >= 2 {
		return 0, io.ErrClosedPipe
	}
	return w.Buffer.Write(p)
}

func TestEntityKeyWriterError(t *testing.T) {
	const product = `{"__typename":"Product","id":123}`
	for _, in := range []string{product, `{"__typename":"Product"}`} {
		for _, planned := range []bool{false, true} {
			renderer := representationRenderer(productKey(), planned)
			var out entityKeyWriter
			err := renderer.RenderVariable(t.Context(), astjson.MustParse(in), &out)
			require.ErrorIs(t, err, io.ErrClosedPipe)
			require.Equal(t, `{"`, out.String())

			// A subsequent walk must not inherit a pooled resolver's writer error.
			var retry bytes.Buffer
			require.NoError(t, renderer.RenderVariable(t.Context(), astjson.MustParse(product), struct{ io.Writer }{&retry}))
			require.Equal(t, product, retry.String())
		}
	}
}

func TestEntityKeyMutableRenderer(t *testing.T) {
	obj := productKey()
	variable := NewResolvableObjectVariable(obj)
	obj.Fields[1].Value.(*Scalar).Path[0] = "sku"
	data := astjson.MustParse(`{"__typename":"Product","id":1,"sku":2}`)
	for _, r := range []VariableRenderer{variable.Renderer, variable.TemplateSegment().Renderer} {
		var plain, buffered bytes.Buffer
		err := r.RenderVariable(t.Context(), data, struct{ io.Writer }{&plain})
		require.NoError(t, err)
		require.Equal(t, `{"__typename":"Product","id":2}`, plain.String())
		require.Equal(t, err, r.RenderVariable(t.Context(), data, &buffered))
		require.Equal(t, plain.Bytes(), buffered.Bytes())
	}
}

func TestEntityKeyTemplateOwnsSelection(t *testing.T) {
	obj := productKey()
	// The public renderer also supports positional literals.
	variable := ResolvableObjectVariable{Renderer: &GraphQLVariableResolveRenderer{"entity", obj}}
	planned := variable.TemplateSegment().Renderer
	require.Equal(t, "entity", planned.GetKind())
	wantJSON, err := json.Marshal(variable.Renderer)
	require.NoError(t, err)

	obj.Fields[0].Name[0] = 'x'
	obj.Fields[1].Name[0] = 'y'
	obj.Fields[0].Value.(*String).Path[0] = "kind"
	obj.Fields[1].Value.(*Scalar).Path[0] = "sku"
	obj.Fields[0].OnTypeNames[0][0] = 'A'
	obj.Fields[1].OnTypeNames[0][0] = 'B'
	obj.Fields[1].Value.(*Scalar).Nullable = false

	gotJSON, err := json.Marshal(planned)
	require.NoError(t, err)
	require.Equal(t, wantJSON, gotJSON)
	for _, tc := range []struct{ input, want string }{
		{`{"__typename":"Product","id":1,"sku":2}`, `{"__typename":"Product","id":1}`},
		{`{"__typename":"Product","sku":2}`, `{"__typename":"Product","id":null}`},
	} {
		var plain, buffered bytes.Buffer
		data := astjson.MustParse(tc.input)
		require.NoError(t, planned.RenderVariable(t.Context(), data, struct{ io.Writer }{&plain}))
		require.Equal(t, tc.want, plain.String())
		require.NoError(t, planned.RenderVariable(t.Context(), data, &buffered))
		require.Equal(t, plain.Bytes(), buffered.Bytes())
	}
}

func TestEntityKeyJSONDecode(t *testing.T) {
	variable := NewResolvableObjectVariable(productKey())
	planned := variable.TemplateSegment().Renderer
	require.NoError(t, json.Unmarshal([]byte(`{"Kind":"other","Node":{"Fields":[]},"key":{"path":"sku"}}`), planned))
	require.Equal(t, variable.Renderer.GetKind(), planned.GetKind())

	for _, input := range []string{`{"__typename":"Product","id":1,"sku":2}`, `{"__typename":"Product"}`} {
		data := astjson.MustParse(input)
		var want, plain, buffered bytes.Buffer
		require.NoError(t, variable.Renderer.RenderVariable(t.Context(), data, struct{ io.Writer }{&want}))
		require.NoError(t, planned.RenderVariable(t.Context(), data, struct{ io.Writer }{&plain}))
		require.NoError(t, planned.RenderVariable(t.Context(), data, &buffered))
		require.Equal(t, want.Bytes(), plain.Bytes())
		require.Equal(t, want.Bytes(), buffered.Bytes())
	}
}

func TestEntityKeyEmptyRootPath(t *testing.T) {
	scratch := make([]string, 1024)
	obj := productKey()
	obj.Path = scratch[:0]
	variable := NewResolvableObjectVariable(obj)
	planned := variable.TemplateSegment().Renderer.(*entityKeyRenderer)
	require.Zero(t, cap(planned.node.Path))
	require.NotSame(t, unsafe.SliceData(scratch), unsafe.SliceData(planned.node.Path))
	want, err := json.Marshal(variable.Renderer)
	require.NoError(t, err)
	got, err := json.Marshal(planned)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestEntityKeyEligibility(t *testing.T) {
	var empty ResolvableObjectVariable
	require.Equal(t, VariableRenderer(empty.Renderer), empty.TemplateSegment().Renderer)
	require.Nil(t, compileEntityKey(&Scalar{}))
	require.Nil(t, compileEntityKey((*Object)(nil)))
	for _, tc := range []struct {
		name   string
		change func(*Object)
	}{
		{"subpath", func(o *Object) { o.Path = []string{"product"} }},
		{"typename only", func(o *Object) { o.Fields = o.Fields[:1] }},
		{"composite", func(o *Object) {
			o.Fields = append(o.Fields, &Field{Name: []byte("sku"), Value: &Scalar{Path: []string{"sku"}}})
		}},
		{"unresolvable", func(o *Object) { o.Unresolvable = true }},
		{"abstract", func(o *Object) { o.PossibleTypes = map[string]struct{}{"Product": {}} }},
		{"inaccessible", func(o *Object) { o.InaccessibleTypes = map[string]struct{}{"Book": {}} }},
		{"reversed", func(o *Object) { o.Fields[0], o.Fields[1] = o.Fields[1], o.Fields[0] }},
		{"nil first field", func(o *Object) { o.Fields[0] = nil }},
		{"nil second field", func(o *Object) { o.Fields[1] = nil }},
		{"nil typename", func(o *Object) { o.Fields[0].Value = (*String)(nil) }},
		{"nil key", func(o *Object) { o.Fields[1].Value = (*Scalar)(nil) }},
		{"static typename", func(o *Object) { o.Fields[0].Value = &StaticString{Value: "Product"} }},
		{"other string", func(o *Object) { o.Fields[0].Value = &String{Path: []string{"kind"}} }},
		{"nested typename", func(o *Object) { o.Fields[0].Value.(*String).Path = []string{"__typename", "kind"} }},
		{"unescape", func(o *Object) { o.Fields[0].Value.(*String).UnescapeResponseJson = true }},
		{"typename export", func(o *Object) { o.Fields[0].Value.(*String).Export = &FieldExport{} }},
		{"key export", func(o *Object) { o.Fields[1].Value.(*Scalar).Export = &FieldExport{} }},
		{"typed key", func(o *Object) { o.Fields[1].Value = &Integer{Path: []string{"id"}} }},
		{"nested key", func(o *Object) { o.Fields[1].Value = &Object{Path: []string{"owner"}} }},
		{"missing path", func(o *Object) { o.Fields[1].Value = &Scalar{} }},
		{"empty path", func(o *Object) { o.Fields[1].Value = &Scalar{Path: []string{""}} }},
		{"same path", func(o *Object) { o.Fields[1].Value = &Scalar{Path: []string{"__typename"}} }},
		{"long path", func(o *Object) { o.Fields[1].Value = &Scalar{Path: []string{"owner", "id"}} }},
		{"defer", func(o *Object) { o.Fields[0].Defer = &DeferField{} }},
		{"stream", func(o *Object) { o.Fields[1].Stream = &StreamField{} }},
		{"protected", func(o *Object) { o.Fields[1].Info = &FieldInfo{HasAuthorizationRule: true} }},
		{"parent guard", func(o *Object) { o.Fields[1].ParentOnTypeNames = [][]ParentOnTypeNames{{{Depth: 1}}} }},
		{"conflicting guards", func(o *Object) { o.Fields[1].OnTypeNames = [][]byte{[]byte("Book")} }},
		{"multiple guards", func(o *Object) { o.Fields[0].OnTypeNames = [][]byte{[]byte("Book"), []byte("Product")} }},
		{"no matches", func(o *Object) { o.Fields[1].OnTypeNames = [][]byte{} }},
		{"empty guard", func(o *Object) { o.Fields[0].OnTypeNames = [][]byte{nil} }},
		{"empty name", func(o *Object) { o.Fields[0].Name = nil }},
		{"quote", func(o *Object) { o.Fields[1].Name = []byte(`i"d`) }},
		{"backslash", func(o *Object) { o.Fields[0].Name = []byte(`ty\pe`) }},
		{"control byte", func(o *Object) { o.Fields[1].Name = []byte("id\n") }},
		{"first non-ASCII byte", func(o *Object) { o.Fields[1].Name = []byte("id\x80") }},
		{"invalid encoding", func(o *Object) { o.Fields[1].Name = []byte{0xff} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := productKey()
			tc.change(obj)
			variable := NewResolvableObjectVariable(obj)
			require.Same(t, variable.Renderer, variable.TemplateSegment().Renderer)
		})
	}
}

func TestEntityKeyDescriptor(t *testing.T) {
	obj := productKey()
	obj.Fields[0].Name = []byte("kind")
	obj.Fields[1].Name = []byte("code")
	source := strings.Repeat("x", 4096) + "sku}"
	path := source[4096:4099]
	obj.Fields[1].Value.(*Scalar).Path = []string{path}
	plan := representationRenderer(obj, true).(*entityKeyRenderer).key
	require.Equal(t, path, plan.path)
	require.NotSame(t, unsafe.StringData(path), unsafe.StringData(plan.path))
	// The descriptor owns the output names and the guard.
	obj.Fields[0].Name[0] = 'x'
	obj.Fields[1].Name[0] = 'y'
	obj.Fields[1].OnTypeNames[0][0] = 'z'
	require.Equal(t, entityKeyPlan{prefix: `{"kind":`, separator: `,"code":`, path: "sku", typeName: "Product"}, plan)

	var hits, misses int
	for _, tc := range []struct {
		input, want string
	}{
		{`{"__typename":"Product","sku":""}`, `{"kind":"Product","code":""}`},
		{`{"sku":1.20e+03,"__typename":"Product"}`, `{"kind":"Product","code":1.20e+03}`},
		{`{"sku":false,"__typename":"Product"}`, `{"kind":"Product","code":false}`},
		{`{"__typename":"Product","sku":"a\"b\\c\n"}`, `{"kind":"Product","code":"a\"b\\c\n"}`},
		{"", ""},
		{`null`, ""},
		{`[]`, ""},
		{`{"sku":1}`, ""},
		{`{"__typename":true,"sku":1}`, ""},
		{`{"__typename":"Book","sku":1}`, ""},
		{`{"__typename":"Product","code":1}`, ""},
		{`{"__typename":"Product","sku":null}`, ""},
		{`{"__typename":"Product","sku":{"x":1}}`, ""},
		{`{"__typename":"Product","sku":[1]}`, ""},
	} {
		var data *astjson.Value
		if tc.input != "" {
			data = astjson.MustParse(tc.input)
		}
		scratch := bytes.Repeat([]byte{'!'}, 128)
		got := plan.appendTo(scratch[:2], data)
		if tc.want == "" {
			require.Nil(t, got, tc.input)
			require.Equal(t, strings.Repeat("!", 128), string(scratch), tc.input)
			misses++
		} else {
			require.Equal(t, "!!"+tc.want, string(got), tc.input)
			hits++
		}
	}
	require.Equal(t, 4, hits)
	require.Equal(t, 10, misses)
}

func TestEntityKeyRendering(t *testing.T) {
	const input = `{"__typename":"Product","id":123,"sku":"q\"u\\o\nt","owner":{"id":5}}`
	const product = `{"__typename":"Product","id":123}`
	const other = `{"__typename":"Book","id":1}`
	const missing = `{"__typename":"Product","id":null}`
	const failed = "error resolving node"
	unguarded := func(o *Object) {
		o.Fields[0].OnTypeNames = nil
		o.Fields[1].OnTypeNames = nil
	}
	for _, tc := range []struct {
		name             string
		change           func(*Object)
		input, want, err string
		eligible         bool
	}{
		{"id", nil, input, product, "", true},
		{"boolean", nil, `{"__typename":"Product","id":true}`, `{"__typename":"Product","id":true}`, "", true},
		{"escaped", func(o *Object) {
			o.Fields[0].Name = []byte("kind")
			o.Fields[1].Name = []byte("upc")
			o.Fields[1].Value.(*Scalar).Path = []string{"sku"}
		}, input, `{"kind":"Product","upc":"q\"u\\o\nt"}`, "", true},
		{"unguarded", func(o *Object) {
			o.Fields[0].OnTypeNames = nil
			o.Fields[0].Value.(*String).IsTypeName = true
			o.Fields[1].OnTypeNames = nil
		}, `{"__typename":"A\"B","id":9007199254740993}`, `{"__typename":"A\"B","id":9007199254740993}`, "", true},
		{"wrong type", nil, other, `{}`, "", true},
		{"guard on key", func(o *Object) { o.Fields[0].OnTypeNames = nil }, other, `{"__typename":"Book"}`, "", true},
		{"guard on typename", func(o *Object) { o.Fields[1].OnTypeNames = nil }, other, `{"id":1}`, "", true},
		{"conflicting guards", func(o *Object) { o.Fields[0].OnTypeNames = [][]byte{[]byte("Book")} }, input, `{"id":123}`, "", false},
		{"both guards skip", nil, `{"id":123}`, `{}`, "", true},
		{"numeric typename", nil, `{"__typename":1,"id":1}`, `{}`, "", true},
		{"boolean typename", nil, `{"__typename":true,"id":1}`, `{}`, "", true},
		{"unguarded numeric typename", unguarded, `{"__typename":1,"id":1}`, "", failed, true},
		{"unguarded null typename", unguarded, `{"__typename":null,"id":1}`, "", failed, true},
		{"unguarded boolean typename", unguarded, `{"__typename":false,"id":1}`, "", failed, true},
		{"missing typename", func(o *Object) { o.Fields[0].OnTypeNames = nil }, `{"id":1}`, "", failed, true},
		{"null typename", nil, `{"__typename":null,"id":1}`, `{}`, "", true},
		{"missing nullable", nil, `{"__typename":"Product"}`, missing, "", true},
		{"null nullable", nil, missing, missing, "", true},
		{"missing required", func(o *Object) { o.Fields[1].Value.(*Scalar).Nullable = false }, `{"__typename":"Product"}`, "", failed, true},
		{"null required", func(o *Object) { o.Fields[1].Value.(*Scalar).Nullable = false }, missing, "", failed, true},
		{"nil", nil, "", "null", "", true},
		{"null", nil, "null", "null", "", true},
		{"not an object", nil, "123", "", failed, true},
		{"custom scalar", nil, `{"__typename":"Product","id":{"nested":[1]}}`, `{"__typename":"Product","id":{"nested":[1]}}`, "", true},
		{"nested object", func(o *Object) {
			o.Fields[1] = &Field{Name: []byte("user"), Value: &Object{Path: []string{"owner"}, Fields: []*Field{
				{Name: []byte("id"), Value: &Scalar{Path: []string{"id"}}},
			}}}
		}, input, `{"__typename":"Product","user":{"id":5}}`, "", false},
		{"composite", func(o *Object) {
			o.Fields = append(o.Fields, &Field{Name: []byte("sku"), Value: &Scalar{Path: []string{"sku"}}})
		}, input, `{"__typename":"Product","id":123,"sku":"q\"u\\o\nt"}`, "", false},
		{"deferred", func(o *Object) { o.Fields[1].Defer = &DeferField{} }, input, product, "", false},
		{"export", func(o *Object) { o.Fields[1].Value.(*Scalar).Export = &FieldExport{} }, input, product, "", false},
		{"protected", func(o *Object) { o.Fields[1].Info = &FieldInfo{HasAuthorizationRule: true} }, input, product, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := productKey()
			if tc.change != nil {
				tc.change(obj)
			}
			planned, control := representationRenderer(obj, true), representationRenderer(obj, false)
			_, eligible := planned.(*entityKeyRenderer)
			require.Equal(t, tc.eligible, eligible)
			require.IsType(t, &GraphQLVariableResolveRenderer{}, control)
			for _, out := range []InputTemplateWriter{&bytes.Buffer{}, arena.NewArenaBuffer(nil)} {
				render := func(r VariableRenderer) (string, error) {
					out.Reset()
					_, err := out.WriteString("prefix:")
					require.NoError(t, err)
					var data *astjson.Value
					if tc.input != "" {
						data = astjson.MustParse(tc.input)
					}
					err = r.RenderVariable(t.Context(), data, out)
					return string(out.Bytes()), err
				}
				want, wantErr := render(control)
				if tc.err != "" {
					require.EqualError(t, wantErr, tc.err)
				} else {
					require.NoError(t, wantErr)
				}
				require.Equal(t, "prefix:"+tc.want, want)
				got, gotErr := render(planned)
				require.Equal(t, wantErr, gotErr)
				require.Equal(t, want, got)
			}
		})
	}
}

func TestEntityKeyBufferedDispatch(t *testing.T) {
	renderer := representationRenderer(productKey(), true).(*entityKeyRenderer)
	// Count lookups on the private fallback selection.
	obj := renderer.node
	field := &countedFieldPath{Node: obj.Fields[1].Value}
	obj.Fields[1].Value = field
	for _, out := range []InputTemplateWriter{&bytes.Buffer{}, arena.NewArenaBuffer(nil)} {
		for _, tc := range []struct {
			input, want string
			reads       int
		}{
			{`{"__typename":"Product","id":0}`, `{"__typename":"Product","id":0}`, 0},
			{`{"__typename":"Product"}`, `{"__typename":"Product","id":null}`, 1},
			{`{"__typename":"Book","id":0}`, `{}`, 0},
		} {
			field.reads = 0
			out.Reset()
			require.NoError(t, renderer.RenderVariable(t.Context(), astjson.MustParse(tc.input), out))
			require.Equal(t, tc.want, string(out.Bytes()))
			require.Equal(t, tc.reads, field.reads)
		}
	}
}

func TestEntityKeyArenaFallback(t *testing.T) {
	obj := productKey()
	obj.Fields[1].Value.(*Scalar).Nullable = false
	template := InputTemplate{Segments: []TemplateSegment{NewResolvableObjectVariable(obj).TemplateSegment()}}
	a := arena.NewMonotonicArena()
	defer a.Release()
	data, err := astjson.ParseWithArena(a, `{"__typename":"Product"}`)
	require.NoError(t, err)
	before := a.Len()
	var out bytes.Buffer
	err = template.RenderWithArena(NewContext(t.Context()), a, data, &out)
	require.EqualError(t, err, "error resolving node")
	require.Empty(t, out.Bytes())
	// The walk allocates the field error in the input arena.
	require.Greater(t, a.Len(), before)
}

func TestEntityKeyBatch(t *testing.T) {
	items := astjson.MustParse(`[
		{"__typename":"Product","id":2},
		{"__typename":"Book","id":1},
		{"__typename":"Product","id":"a"},
		{"__typename":"Product","id":2,"extra":42},
		{"__typename":"Product"},
		null,
		{"__typename":"Product","id":false},
		{"__typename":1,"id":1},
		{"__typename":null,"id":1},
		{"__typename":true,"id":1}
	]`).GetArray()
	obj := productKey()
	obj.Fields[1].Value.(*Scalar).Nullable = false
	render := func(planned bool) []byte {
		segment := TemplateSegment{
			SegmentType: VariableSegmentType, VariableKind: ResolvableObjectVariableKind,
			Renderer: representationRenderer(obj, planned),
		}
		entry := &MultiEntityFetchEntry{
			Representations:      InputTemplate{Segments: []TemplateSegment{segment}},
			SkipEmptyObjectItems: true, SkipErrItems: true, SkipNullItems: true,
		}
		loader := &Loader{ctx: NewContext(t.Context())}
		tools := batchEntityToolPool.Get()
		t.Cleanup(func() { batchEntityToolPool.Put(tools) })
		res := &result{}
		rendered, err := loader.renderEntryRepresentations(entry, res, items, arena.NewArenaBuffer(tools.a), tools, false)
		require.NoError(t, err)
		checkBatchTargets(t, res.batchStats, items, [][]int{{0, 3}, {2}, {6}})
		return rendered.representationBuffer
	}
	want := render(false)
	require.Equal(t, `{"__typename":"Product","id":2},{"__typename":"Product","id":"a"},{"__typename":"Product","id":false}`, string(want))
	require.Equal(t, want, render(true))
}

func TestEntityKeyConcurrentReuse(t *testing.T) {
	t.Parallel()
	renderer := representationRenderer(productKey(), true)
	for i := range 12 {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			want := `{"__typename":"Product","id":` + strconv.Itoa(i) + `}`
			data := astjson.MustParse(want)
			miss := astjson.MustParse(`{"__typename":"Book","id":0}`)
			var out bytes.Buffer
			for range 100 {
				out.Reset()
				require.NoError(t, renderer.RenderVariable(t.Context(), data, &out))
				require.NoError(t, renderer.RenderVariable(t.Context(), miss, &out))
				require.Equal(t, want+`{}`, out.String())
			}
		})
	}
}

func TestEntityKeyVariableIdentity(t *testing.T) {
	var variables Variables
	for _, path := range []string{"id", "sku"} {
		obj := productKey()
		obj.Fields[1].Value.(*Scalar).Path = []string{path}
		_, exists := variables.AddVariable(NewResolvableObjectVariable(obj))
		require.False(t, exists)
	}
	segment := variables[0].TemplateSegment()
	require.Equal(t, VariableRendererKindGraphqlResolve, segment.Renderer.GetKind())
	data := astjson.MustParse(`{"__typename":"Product","sku":1,"id":2}`)
	var out bytes.Buffer
	for _, i := range []int{1, 0, 1} {
		require.NoError(t, variables[i].TemplateSegment().Renderer.RenderVariable(t.Context(), data, &out))
	}
	require.Equal(t, `{"__typename":"Product","id":1}{"__typename":"Product","id":2}{"__typename":"Product","id":1}`, out.String())
}

func TestEntityKeyScratch(t *testing.T) {
	r := NewResolvable(nil, ResolvableOptions{})
	plan := compileEntityKey(productKey())
	data := astjson.MustParse(`{"__typename":"Product","id":"a"}`)
	buf := plan.appendTo(make([]byte, 0, maxRetainedResponseSize), data)
	require.ErrorIs(t, r.writeVariable(failOnTokenWriter{token: string(buf), err: io.ErrShortWrite}, buf), io.ErrShortWrite)
	require.Same(t, &buf[0], &r.marshalBuf[0])

	var out bytes.Buffer
	large := plan.appendTo(make([]byte, 0, maxRetainedResponseSize+1), data)
	require.NoError(t, r.writeVariable(&out, large))
	require.Same(t, &buf[0], &r.marshalBuf[0])
	clear(large)
	require.Equal(t, `{"__typename":"Product","id":"a"}`, out.String())
}
