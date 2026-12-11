package plan

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"
)

type PlannedContextArgument struct {
	ContextArgument

	Sources []resolve.ContextSource
}

// UpstreamType returns the receiving argument's type in its owning schema.
func (a PlannedContextArgument) UpstreamType() (*ast.Document, int) {
	return a.upstreamSchema, a.typeRef
}

// SameInput reports whether one upstream variable can supply both arguments.
// Arguments with equal sources and different types need separate variables.
func (a PlannedContextArgument) SameInput(b PlannedContextArgument) bool {
	return a.upstreamSchema != nil && a.upstreamSchema == b.upstreamSchema &&
		a.upstreamSchema.TypesAreEqualDeep(a.typeRef, b.typeRef) &&
		slices.EqualFunc(a.Sources, b.Sources, resolve.ContextSource.Equal)
}

type plannedContext struct {
	PlannedContextArgument

	fieldRef int
}

type contextScope struct {
	typeName string
	depth    int
}

func (c *nodeSelectionVisitor) contextDepth() int {
	depth := 0
	for _, n := range c.walker.Ancestors {
		if n.Kind == ast.NodeKindField {
			depth++
		}
	}
	return depth
}

// Context selections are single field paths, optionally dispatched by top-level object fragments.
func contextFieldForType(definition, doc *ast.Document, set int, typeName string) int {
	for _, s := range doc.SelectionSets[set].SelectionRefs {
		node := doc.Selections[s]
		switch node.Kind {
		case ast.SelectionKindInlineFragment:
			// Normalized root projections place the concrete override before
			// the original abstract provider's fallback.
			condition := doc.InlineFragmentTypeConditionNameString(node.Ref)
			parent, _ := definition.NodeByNameStr(typeName)
			fragment, _ := definition.NodeByNameStr(condition)
			if condition == typeName || (parent.Kind == ast.NodeKindObjectTypeDefinition && definition.NodeFragmentIsAllowedOnNode(fragment, parent)) {
				return contextFieldForType(definition, doc, doc.InlineFragments[node.Ref].SelectionSet, typeName)
			}
		case ast.SelectionKindField:
			return node.Ref
		}
	}
	return ast.InvalidRef
}

// The field below the provider feeds the argument. For an input object argument,
// select every field below it, because the loader builds the object from all of them.
func contextFieldsForType(definition, doc *ast.Document, set int, typeName string, object bool) (string, error) {
	ref := contextFieldForType(definition, doc, set, typeName)
	if ref == ast.InvalidRef {
		return "", nil
	}
	var selected strings.Builder
	if err := printContextField(doc, ref, &selected); err != nil {
		return "", err
	}
	if doc.Fields[ref].HasSelections {
		var child string
		var err error
		if object {
			child, err = contextAllFields(doc, doc.Fields[ref].SelectionSet)
		} else {
			child, err = contextFieldsForType(definition, doc, doc.Fields[ref].SelectionSet, "", false)
		}
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&selected, " { %s }", child)
	}
	return selected.String(), nil
}

func contextAllFields(doc *ast.Document, set int) (string, error) {
	var selected strings.Builder
	for i, ref := range doc.SelectionSetFieldSelections(set) {
		field := doc.Selections[ref].Ref
		if i > 0 {
			selected.WriteByte(' ')
		}
		if err := printContextField(doc, field, &selected); err != nil {
			return "", err
		}
		if doc.Fields[field].HasSelections {
			child, err := contextAllFields(doc, doc.Fields[field].SelectionSet)
			if err != nil {
				return "", err
			}
			fmt.Fprintf(&selected, " { %s }", child)
		}
	}
	return selected.String(), nil
}

func printContextField(doc *ast.Document, ref int, out *strings.Builder) error {
	out.WriteString(doc.FieldNameString(ref))
	if doc.FieldHasArguments(ref) {
		return doc.PrintArguments(doc.FieldArguments(ref), out)
	}
	return nil
}

// contextInputObject returns the input object definition that receives a value of
// typeRef, or ast.InvalidRef for any other named type. List and non-null wrappers do not count.
func contextInputObject(schema *ast.Document, typeRef int) int {
	if schema == nil || typeRef == ast.InvalidRef {
		return ast.InvalidRef
	}
	node, ok := schema.NodeByNameStr(schema.ResolveTypeNameString(typeRef))
	if !ok || node.Kind != ast.NodeKindInputObjectTypeDefinition {
		return ast.InvalidRef
	}
	return node.Ref
}

// contextInputField returns the input object definition of the input field name, or
// ast.InvalidRef for a leaf input field. ok is false when the input object has no such field.
func contextInputField(schema *ast.Document, object int, name string) (child int, ok bool) {
	def := schema.InputObjectTypeDefinitionInputValueDefinitionByName(object, []byte(name))
	if def == ast.InvalidRef {
		return ast.InvalidRef, false
	}
	return contextInputObject(schema, schema.InputValueDefinitionType(def)), true
}

// validateContextInput checks the fields below each top-level field of a selection
// against the input object that the top-level field feeds.
func validateContextInput(schema *ast.Document, object int, doc *ast.Document, set int) error {
	for _, ref := range doc.SelectionSets[set].SelectionRefs {
		node := doc.Selections[ref]
		switch node.Kind {
		case ast.SelectionKindInlineFragment:
			if err := validateContextInput(schema, object, doc, doc.InlineFragments[node.Ref].SelectionSet); err != nil {
				return err
			}
		case ast.SelectionKindField:
			if err := validateContextInputFields(schema, object, doc, node.Ref); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateContextInputFields(schema *ast.Document, object int, doc *ast.Document, field int) error {
	inputName := schema.InputObjectTypeDefinitionNameString(object)
	if !doc.Fields[field].HasSelections {
		return fmt.Errorf("field %s selects no fields of input object %s", doc.FieldNameString(field), inputName)
	}
	selected := map[string]struct{}{}
	for _, ref := range doc.SelectionSets[doc.Fields[field].SelectionSet].SelectionRefs {
		node := doc.Selections[ref]
		if node.Kind != ast.SelectionKindField {
			return fmt.Errorf("field %s selects a fragment for input object %s", doc.FieldNameString(field), inputName)
		}
		name := doc.FieldNameString(node.Ref)
		if _, dup := selected[name]; dup {
			return fmt.Errorf("input object %s selects field %s more than once", inputName, name)
		}
		selected[name] = struct{}{}
		child, ok := contextInputField(schema, object, name)
		switch {
		case !ok:
			return fmt.Errorf("input object %s has no field %s", inputName, name)
		case child != ast.InvalidRef:
			if err := validateContextInputFields(schema, child, doc, node.Ref); err != nil {
				return err
			}
		case doc.Fields[node.Ref].HasSelections:
			return fmt.Errorf("input field %s.%s is not an input object", inputName, name)
		}
	}
	for _, ref := range schema.InputObjectTypeDefinitions[object].InputFieldsDefinition.Refs {
		name := schema.InputValueDefinitionNameString(ref)
		if _, ok := selected[name]; ok {
			continue
		}
		if schema.TypeIsNonNull(schema.InputValueDefinitionType(ref)) && !schema.InputValueDefinitionHasDefaultValue(ref) {
			return fmt.Errorf("selection omits required field %s of input object %s", name, inputName)
		}
	}
	return nil
}

// contextInput is the upstream input object that a context value feeds.
type contextInput struct {
	schema *ast.Document
	// object is ast.InvalidRef when the receiving argument is not an input object.
	object int
}

func (c *nodeSelectionVisitor) addContextSource(ref int, scope contextScope, matches []string, fragment *ast.Document, field fieldRequirementsContext, input contextInput) (source resolve.ContextSource, result AddRequiredFieldsResult, err error) {
	source.Depth = scope.depth
	config := addRequiredFieldsConfiguration{
		operation: c.operation, definition: c.definition, operationSelectionSetRef: ref,
		typeName: scope.typeName, allowTypename: true, deferInfo: field.deferInfo, parentFieldDeferID: field.parentFieldDeferID,
	}
	set := fragment.FragmentDefinitions[0].SelectionSet
	if scope.depth == 0 {
		projected := contextFieldForType(c.definition, fragment, set, scope.typeName)
		if projected == ast.InvalidRef {
			return source, result, nil
		}
		if fragment.FieldNameString(projected) == "__typename" {
			source.RootTypeName = scope.typeName
			return source, result, nil
		}
	}

	// A normalized interface fallback applies directly to that interface below
	// the operation root. Expanding it into every implementation can schedule
	// fields on types that the subgraph returning the interface cannot produce.
	scopeType, _ := c.definition.NodeByNameStr(scope.typeName)
	if scopeType.Kind == ast.NodeKindInterfaceTypeDefinition {
		for _, ref := range fragment.SelectionSets[set].SelectionRefs {
			s := fragment.Selections[ref]
			if s.Kind == ast.SelectionKindInlineFragment && fragment.InlineFragmentTypeConditionNameString(s.Ref) == scope.typeName {
				matches = []string{scope.typeName}
				break
			}
		}
	}

	var fields strings.Builder
	for _, name := range matches {
		path, err := contextFieldsForType(c.definition, fragment, set, name, input.object != ast.InvalidRef)
		if err != nil {
			return source, result, err
		}
		if path == "" {
			continue
		}
		if name == config.typeName {
			fields.WriteString(path)
		} else {
			fmt.Fprintf(&fields, " ... on %s { %s }", name, path)
		}
	}
	config.fieldSet = fields.String()
	result, report := c.addRequiredFields(&config)
	if report.HasErrors() {
		return source, result, report
	}
	if config.fieldSet == "" {
		return source, result, nil
	}
	// Only include the selected value in the binding. The added __typename is for dispatch.
	selected, report := RequiredFieldsFragment(config.typeName, config.fieldSet, false)
	if report.HasErrors() {
		return source, result, report
	}
	source.Selection = c.contextSelection(selected, selected.FragmentDefinitions[0].SelectionSet, config.typeName, result.remappedPaths, input, false)
	return source, result, nil
}

func (c *nodeSelectionVisitor) handleContextArguments(field fieldRequirementsContext, key fieldIndexKey) {
	metadata := field.dsConfig.FederationConfiguration()
	for _, arg := range metadata.contextArguments(field.typeName, field.fieldName) {
		binding := &plannedContext{fieldRef: field.fieldRef, PlannedContextArgument: PlannedContextArgument{ContextArgument: arg}}
		fragment := arg.selection
		input := contextInput{schema: arg.upstreamSchema, object: arg.inputObject}
		receiverDepth := c.contextScopes[c.selectionSetRefs[len(c.selectionSetRefs)-1]].depth
		for i := len(c.selectionSetRefs) - 2; i >= 0; i-- {
			ref := c.selectionSetRefs[i]
			scope := c.contextScopes[ref]
			// A fragment on the receiving object is still at the receiver depth.
			if scope.depth >= receiverDepth {
				continue
			}
			matches, all := c.contextProviders.types(c.definition, arg.ContextName, scope.typeName)
			if len(matches) == 0 {
				continue
			}
			source, result, err := c.addContextSource(ref, scope, matches, fragment, field, input)
			if err != nil {
				c.walker.StopWithInternalErr(err)
				return
			}
			c.addSkipFieldRefs(result.skipFieldRefs...)
			c.resetVisitedAbstractChecksForModifiedFields(result.modifiedFieldRefs)
			for _, dep := range result.requiredFieldRefs {
				c.addFieldDependency(key, dep)
				depKey := fieldDependencyKey{field: field.fieldRef, dependsOn: dep}
				if _, exists := c.fieldDependencyKind[depKey]; !exists {
					c.fieldDependencyKind[depKey] = fieldDependencyKindContext
				}
			}
			if !all {
				source.Types = matches
			}
			binding.Sources = append(binding.Sources, source)
			c.hasNewFields = true
			if all {
				break
			}
		}
		if c.fieldContextArguments == nil {
			c.fieldContextArguments = make(map[fieldIndexKey][]*plannedContext)
		}
		c.fieldContextArguments[key] = append(c.fieldContextArguments[key], binding)
		c.handleKeyRequirementsForBackJumpOnSameDataSource(field)
	}
}

// A top-level field feeds the argument, so it is an Object node for an input object
// argument. Below an Object node, every field is an input field, and its own input
// type decides if it is an Object node too.
func (c *nodeSelectionVisitor) contextSelection(doc *ast.Document, ref int, prefix string, aliases map[string]string, input contextInput, inObject bool) (out []resolve.ContextSelection) {
	for _, s := range doc.SelectionSets[ref].SelectionRefs {
		node := doc.Selections[s]
		var step resolve.ContextSelection
		switch node.Kind {
		case ast.SelectionKindInlineFragment:
			condition := doc.InlineFragmentTypeConditionNameString(node.Ref)
			t, _ := c.definition.NodeByNameStr(condition)
			switch t.Kind {
			case ast.NodeKindInterfaceTypeDefinition:
				step.Types, _ = c.definition.InterfaceTypeDefinitionImplementedByObjectWithNames(t.Ref)
			case ast.NodeKindUnionTypeDefinition:
				step.Types, _ = c.definition.UnionTypeDefinitionMemberTypeNames(t.Ref)
			default:
				step.Types = []string{condition}
			}
			step.Children = c.contextSelection(doc, doc.InlineFragments[node.Ref].SelectionSet, prefix+"."+ast.InlineFragmentPathPrefix+strconv.Itoa(node.Ref)+condition, aliases, input, inObject)
		case ast.SelectionKindField:
			name := doc.FieldNameString(node.Ref)
			path := prefix + "." + name
			step.Field = name
			if alias := aliases[path]; alias != "" {
				step.Field = alias
			}
			feeds := input.object
			if inObject {
				step.InputName = name
				feeds, _ = contextInputField(input.schema, input.object, name)
			}
			step.Object = feeds != ast.InvalidRef
			if doc.Fields[node.Ref].HasSelections {
				step.Children = c.contextSelection(doc, doc.Fields[node.Ref].SelectionSet, path, aliases, contextInput{schema: input.schema, object: feeds}, step.Object)
			}
		}
		out = append(out, step)
	}
	return
}
