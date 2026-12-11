package plan

import (
	"errors"
	"fmt"
	"slices"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
)

// ValidateContextMetadata checks the context metadata of all data sources against the
// federated schema. It is optional: the planner does not call it, because a router only
// has the federated schema after composition. Every problem is reported, joined.
func ValidateContextMetadata(definition *ast.Document, dataSources []DataSource) error {
	return errors.Join(
		validateContextNames(definition, dataSources),
		validateContextSelectionFields(definition, dataSources),
		validateContextSourceType(definition, dataSources),
	)
}

func contextCoordinate(arg ContextArgument) string {
	return fmt.Sprintf("%s.%s(%s:)", arg.TypeName, arg.FieldName, arg.ArgumentName)
}

// rootTypes returns the provider type names declared for a context name.
func (providers contextProviders) rootTypes(contextName string) []string {
	var names []string
	for _, p := range providers {
		if p.ContextName != contextName {
			continue
		}
		switch provider := p.Provider.(type) {
		case ConcreteContextProvider:
			names = append(names, provider.TypeName)
		case AbstractContextProvider:
			names = append(names, provider.TypeName)
		}
	}
	return names
}

// contextProviderConcreteTypes expands abstract providers, so every result is an object type.
func contextProviderConcreteTypes(definition *ast.Document, providers contextProviders, contextName string) []string {
	var names []string
	for _, root := range providers.rootTypes(contextName) {
		for _, name := range contextRuntimeTypes(definition, root) {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	return names
}

// contextErrors collects messages once, so a selection that several provider types share is reported once.
type contextErrors struct {
	seen map[string]struct{}
	errs []error
}

func (c *contextErrors) add(dataSourceID, scope, message string) {
	text := fmt.Sprintf("data source %q: %s: %s", dataSourceID, scope, message)
	if _, ok := c.seen[text]; ok {
		return
	}
	if c.seen == nil {
		c.seen = make(map[string]struct{})
	}
	c.seen[text] = struct{}{}
	c.errs = append(c.errs, errors.New(text))
}

// validateContextNames checks the metadata alone: context names and provider types.
func validateContextNames(definition *ast.Document, dataSources []DataSource) error {
	var out contextErrors
	providers := collectContextProviders(dataSources)
	for _, ds := range dataSources {
		meta := ds.FederationConfiguration()
		for _, arg := range meta.ContextArguments {
			if !slices.ContainsFunc(providers, func(p ContextProvider) bool { return p.ContextName == arg.ContextName }) {
				out.add(ds.Id(), contextCoordinate(arg), fmt.Sprintf("unknown context %q", arg.ContextName))
			}
		}
		for _, p := range meta.ContextProviders {
			scope := fmt.Sprintf("context provider %q", p.ContextName)
			switch provider := p.Provider.(type) {
			case ConcreteContextProvider:
				node, ok := definition.NodeByNameStr(provider.TypeName)
				switch {
				case !ok:
					out.add(ds.Id(), scope, fmt.Sprintf("unknown provider type %s", provider.TypeName))
				case node.Kind != ast.NodeKindObjectTypeDefinition:
					out.add(ds.Id(), scope, fmt.Sprintf("concrete provider type %s is not an object type", provider.TypeName))
				}
			case AbstractContextProvider:
				node, ok := definition.NodeByNameStr(provider.TypeName)
				switch {
				case !ok:
					out.add(ds.Id(), scope, fmt.Sprintf("unknown provider type %s", provider.TypeName))
				case node.Kind != ast.NodeKindInterfaceTypeDefinition && node.Kind != ast.NodeKindUnionTypeDefinition:
					out.add(ds.Id(), scope, fmt.Sprintf("abstract provider type %s is not an interface or union", provider.TypeName))
				}
			}
		}
	}
	return errors.Join(out.errs...)
}

// validateContextSelectionFields walks every selection from every provider type and checks
// that the fields exist in the federated schema.
func validateContextSelectionFields(definition *ast.Document, dataSources []DataSource) error {
	var out contextErrors
	providers := collectContextProviders(dataSources)
	for _, ds := range dataSources {
		meta := ds.FederationConfiguration()
		for _, arg := range meta.ContextArguments {
			if arg.selection == nil {
				continue
			}
			set := arg.selection.FragmentDefinitions[0].SelectionSet
			var roots []string
			for _, root := range providers.rootTypes(arg.ContextName) {
				if _, ok := definition.NodeByNameStr(root); !ok {
					continue
				}
				roots = append(roots, root)
				for _, message := range walkContextSelection(definition, arg.selection, set, root, true) {
					out.add(ds.Id(), contextCoordinate(arg), message)
				}
			}
			for _, message := range unusedContextConditions(definition, arg.selection, set, roots, arg.ContextName) {
				out.add(ds.Id(), contextCoordinate(arg), message)
			}
		}
	}
	return errors.Join(out.errs...)
}

// unusedContextConditions reports top-level type conditions that apply to none of the provider roots.
func unusedContextConditions(definition, doc *ast.Document, set int, roots []string, contextName string) (messages []string) {
	if len(roots) == 0 {
		return nil
	}
	for _, ref := range doc.SelectionSets[set].SelectionRefs {
		selection := doc.Selections[ref]
		if selection.Kind != ast.SelectionKindInlineFragment || !doc.InlineFragmentHasTypeCondition(selection.Ref) {
			continue
		}
		condition := doc.InlineFragmentTypeConditionNameString(selection.Ref)
		node, ok := definition.NodeByNameStr(condition)
		if !ok {
			continue
		}
		applies := slices.ContainsFunc(roots, func(root string) bool {
			rootNode, _ := definition.NodeByNameStr(root)
			return condition == root || definition.NodeFragmentIsAllowedOnNode(node, rootNode)
		})
		if !applies {
			messages = append(messages, fmt.Sprintf("type condition %s applies to no provider of context %q", condition, contextName))
		}
	}
	return messages
}

// top is true for the top-level selection set, where a condition may target another provider type.
func walkContextSelection(definition, doc *ast.Document, set int, typeName string, top bool) (messages []string) {
	parent, _ := definition.NodeByNameStr(typeName)
	for _, ref := range doc.SelectionSets[set].SelectionRefs {
		selection := doc.Selections[ref]
		switch selection.Kind {
		case ast.SelectionKindField:
			name := doc.FieldNameString(selection.Ref)
			if name == "__typename" {
				continue
			}
			fieldDef, ok := definition.NodeFieldDefinitionByName(parent, []byte(name))
			if !ok {
				messages = append(messages, fmt.Sprintf("field %s does not exist on %s", name, typeName))
				continue
			}
			if !doc.Fields[selection.Ref].HasSelections {
				continue
			}
			next := definition.FieldDefinitionTypeNameString(fieldDef)
			if node, ok := definition.NodeByNameStr(next); !ok || !isCompositeNode(node) {
				messages = append(messages, fmt.Sprintf("field %s.%s has type %s, which cannot have a selection", typeName, name, next))
				continue
			}
			messages = append(messages, walkContextSelection(definition, doc, doc.Fields[selection.Ref].SelectionSet, next, false)...)
		case ast.SelectionKindInlineFragment:
			fragment := doc.InlineFragments[selection.Ref]
			condition := typeName
			if doc.InlineFragmentHasTypeCondition(selection.Ref) {
				condition = doc.InlineFragmentTypeConditionNameString(selection.Ref)
				node, ok := definition.NodeByNameStr(condition)
				if !ok {
					messages = append(messages, fmt.Sprintf("unknown type %s in type condition", condition))
					continue
				}
				if condition != typeName && !definition.NodeFragmentIsAllowedOnNode(node, parent) {
					// At the top level a condition may target another provider type.
					if !top {
						messages = append(messages, fmt.Sprintf("type condition %s is not allowed on %s", condition, typeName))
					}
					continue
				}
			}
			messages = append(messages, walkContextSelection(definition, doc, fragment.SelectionSet, condition, false)...)
		}
	}
	return messages
}

func isCompositeNode(node ast.Node) bool {
	switch node.Kind {
	case ast.NodeKindObjectTypeDefinition, ast.NodeKindInterfaceTypeDefinition, ast.NodeKindUnionTypeDefinition:
		return true
	}
	return false
}

// contextShape describes a type as its wrappers: one entry per level, outer first, true when
// that level is non-null. The last entry is the named type, so the list rank is len-1.
type contextShape struct {
	nonNull []bool
	name    string
}

func newContextShape(doc *ast.Document, ref int) contextShape {
	var shape contextShape
	for {
		nonNull := false
		if doc.Types[ref].TypeKind == ast.TypeKindNonNull {
			nonNull = true
			ref = doc.Types[ref].OfType
		}
		shape.nonNull = append(shape.nonNull, nonNull)
		if doc.Types[ref].TypeKind != ast.TypeKindList {
			shape.name = doc.TypeNameString(ref)
			return shape
		}
		ref = doc.Types[ref].OfType
	}
}

func (s contextShape) String() string {
	bang := func(nonNull bool) string {
		if nonNull {
			return "!"
		}
		return ""
	}
	out := s.name + bang(s.nonNull[len(s.nonNull)-1])
	for i := len(s.nonNull) - 2; i >= 0; i-- {
		out = "[" + out + "]" + bang(s.nonNull[i])
	}
	return out
}

// below appends the shape of a field selected inside an object of shape s. A nullable
// object makes the first level of the nested value nullable.
func (s contextShape) below(next contextShape) contextShape {
	last := len(s.nonNull) - 1
	levels := slices.Clone(s.nonNull[:last])
	nested := slices.Clone(next.nonNull)
	nested[0] = nested[0] && s.nonNull[last]
	return contextShape{nonNull: append(levels, nested...), name: next.name}
}

// compareContextShapes reports why a value of the source shape cannot feed the argument shape.
// Named types are compared by the caller, because an input object is compared field by field.
func compareContextShapes(source, argument contextShape) []string {
	if len(source.nonNull) != len(argument.nonNull) {
		return []string{fmt.Sprintf("source type %s has list depth %d but argument type %s has list depth %d",
			source, len(source.nonNull)-1, argument, len(argument.nonNull)-1)}
	}
	var messages []string
	for i := range argument.nonNull {
		if argument.nonNull[i] && !source.nonNull[i] {
			messages = append(messages, fmt.Sprintf("source type %s is nullable at level %d but argument type %s is non-null", source, i, argument))
		}
	}
	return messages
}

// validateContextSourceType checks that the value selected for each concrete provider
// type can be passed to the argument: list depth, nullability and the named type.
func validateContextSourceType(definition *ast.Document, dataSources []DataSource) error {
	var out contextErrors
	providers := collectContextProviders(dataSources)
	for _, ds := range dataSources {
		meta := ds.FederationConfiguration()
		for _, arg := range meta.ContextArguments {
			if arg.selection == nil || arg.upstreamSchema == nil {
				continue
			}
			for _, provider := range contextProviderConcreteTypes(definition, providers, arg.ContextName) {
				for _, message := range contextSourceTypeMessages(definition, arg, provider) {
					out.add(ds.Id(), contextCoordinate(arg), fmt.Sprintf("provider %s: %s", provider, message))
				}
			}
		}
	}
	return errors.Join(out.errs...)
}

func contextSourceTypeMessages(definition *ast.Document, arg ContextArgument, provider string) []string {
	doc := arg.selection
	if _, ok := definition.NodeByNameStr(provider); !ok {
		return nil
	}
	ref := contextFieldForType(definition, doc, doc.FragmentDefinitions[0].SelectionSet, provider)
	input := contextInputObject(arg.upstreamSchema, arg.typeRef)
	argument := newContextShape(arg.upstreamSchema, arg.typeRef)

	var source contextShape
	typeName := provider
	for first := true; ref != ast.InvalidRef; first = false {
		next, ok := contextFieldShape(definition, typeName, doc.FieldNameString(ref))
		if !ok {
			return nil
		}
		if first {
			source = next
		} else {
			source = source.below(next)
		}
		typeName = next.name
		if input != ast.InvalidRef || !doc.Fields[ref].HasSelections {
			break
		}
		ref = contextFieldForType(definition, doc, doc.Fields[ref].SelectionSet, typeName)
		if ref == ast.InvalidRef {
			return nil
		}
	}
	if len(source.nonNull) == 0 {
		return nil
	}

	messages := compareContextShapes(source, argument)
	if input == ast.InvalidRef {
		if source.name != argument.name {
			messages = append(messages, fmt.Sprintf("source type %s does not match argument type %s", source, argument))
		}
		return messages
	}
	return append(messages, validateContextObjectProjection(definition, doc, ref, source.name, arg.upstreamSchema, input, arg.upstreamSchema.InputObjectTypeDefinitionNameString(input))...)
}

func contextFieldShape(definition *ast.Document, typeName, fieldName string) (contextShape, bool) {
	if fieldName == "__typename" {
		return contextShape{nonNull: []bool{true}, name: "String"}, true
	}
	node, ok := definition.NodeByNameStr(typeName)
	if !ok {
		return contextShape{}, false
	}
	fieldDef, ok := definition.NodeFieldDefinitionByName(node, []byte(fieldName))
	if !ok {
		return contextShape{}, false
	}
	return newContextShape(definition, definition.FieldDefinitionType(fieldDef)), true
}

// validateContextObjectProjection checks the children of the selected field against an
// input object: every child names an input field with a compatible type, and every required
// input field is selected. path is the coordinate of the input object, such as AddressInput.geo.
func validateContextObjectProjection(definition, doc *ast.Document, field int, sourceType string, schema *ast.Document, input int, path string) (messages []string) {
	sourceNode, _ := definition.NodeByNameStr(sourceType)
	if sourceNode.Kind != ast.NodeKindObjectTypeDefinition && sourceNode.Kind != ast.NodeKindInterfaceTypeDefinition {
		return []string{fmt.Sprintf("input object %s needs an object source, got %s", path, sourceType)}
	}
	if !doc.Fields[field].HasSelections {
		return []string{fmt.Sprintf("input object %s needs a selection of its fields", path)}
	}
	selected := map[string]struct{}{}
	for _, ref := range doc.SelectionSets[doc.Fields[field].SelectionSet].SelectionRefs {
		if doc.Selections[ref].Kind != ast.SelectionKindField {
			continue
		}
		child := doc.Selections[ref].Ref
		name := doc.FieldNameString(child)
		selected[name] = struct{}{}
		childPath := path + "." + name
		inputField := schema.InputObjectTypeDefinitionInputValueDefinitionByName(input, []byte(name))
		if inputField == ast.InvalidRef {
			messages = append(messages, fmt.Sprintf("unknown input field %s", childPath))
			continue
		}
		sourceShape, ok := contextFieldShape(definition, sourceType, name)
		if !ok {
			continue
		}
		argument := newContextShape(schema, schema.InputValueDefinitionType(inputField))
		for _, message := range compareContextShapes(sourceShape, argument) {
			messages = append(messages, fmt.Sprintf("input field %s: %s", childPath, message))
		}
		nested := contextInputObject(schema, schema.InputValueDefinitionType(inputField))
		if nested == ast.InvalidRef {
			if sourceShape.name != argument.name {
				messages = append(messages, fmt.Sprintf("input field %s: source type %s does not match input type %s", childPath, sourceShape, argument))
			}
			continue
		}
		messages = append(messages, validateContextObjectProjection(definition, doc, child, sourceShape.name, schema, nested, childPath)...)
	}
	for _, ref := range schema.InputObjectTypeDefinitions[input].InputFieldsDefinition.Refs {
		name := schema.InputValueDefinitionNameString(ref)
		if _, ok := selected[name]; ok {
			continue
		}
		if schema.TypeIsNonNull(schema.InputValueDefinitionType(ref)) && !schema.InputValueDefinitionHasDefaultValue(ref) {
			messages = append(messages, fmt.Sprintf("required input field %s is not selected", path+"."+name))
		}
	}
	return messages
}
