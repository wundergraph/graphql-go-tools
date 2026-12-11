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

// The field path below the provider feeds the argument.
func contextFieldsForType(definition, doc *ast.Document, set int, typeName string) (string, error) {
	ref := contextFieldForType(definition, doc, set, typeName)
	if ref == ast.InvalidRef {
		return "", nil
	}
	var selected strings.Builder
	if err := printContextField(doc, ref, &selected); err != nil {
		return "", err
	}
	if doc.Fields[ref].HasSelections {
		child, err := contextFieldsForType(definition, doc, doc.Fields[ref].SelectionSet, "")
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&selected, " { %s }", child)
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

// unsupportedContextArgument names the part of a binding that this planner cannot execute.
// The planner supports one context argument per field, fed by one direct scalar field
// of one concrete provider.
func unsupportedContextArgument(providers contextProviders, arguments []ContextArgument, arg ContextArgument) string {
	if len(arguments) > 1 {
		return "more than one context argument on one field"
	}
	// Several data sources can repeat the record of one provider type.
	var providerType string
	for _, p := range providers {
		if p.ContextName != arg.ContextName {
			continue
		}
		concrete, ok := p.Provider.(ConcreteContextProvider)
		if !ok {
			return "an abstract context provider"
		}
		if providerType != "" && providerType != concrete.TypeName {
			return "more than one provider of the context"
		}
		providerType = concrete.TypeName
	}
	schema := arg.upstreamSchema
	if schema.TypeIsList(arg.typeRef) {
		return "a list argument"
	}
	if node, ok := schema.NodeByNameStr(schema.ResolveTypeNameString(arg.typeRef)); ok && node.Kind == ast.NodeKindInputObjectTypeDefinition {
		return "an input object argument"
	}
	selection := arg.selection.SelectionSets[arg.selection.FragmentDefinitions[0].SelectionSet].SelectionRefs
	if len(selection) != 1 || arg.selection.Selections[selection[0]].Kind != ast.SelectionKindField {
		return "a selection with fragments or several fields"
	}
	if arg.selection.Fields[arg.selection.Selections[selection[0]].Ref].HasSelections {
		return "a nested selection"
	}
	return ""
}

func (c *nodeSelectionVisitor) addContextSource(ref int, scope contextScope, matches []string, fragment *ast.Document, field fieldRequirementsContext) (source resolve.ContextSource, result AddRequiredFieldsResult, err error) {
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
		path, err := contextFieldsForType(c.definition, fragment, set, name)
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
	source.Selection = c.contextSelection(selected, selected.FragmentDefinitions[0].SelectionSet, config.typeName, result.remappedPaths)
	return source, result, nil
}

func (c *nodeSelectionVisitor) handleContextArguments(field fieldRequirementsContext, key fieldIndexKey) {
	metadata := field.dsConfig.FederationConfiguration()
	arguments := metadata.contextArguments(field.typeName, field.fieldName)
	for _, arg := range arguments {
		if reason := unsupportedContextArgument(c.contextProviders, arguments, arg); reason != "" {
			c.walker.StopWithInternalErr(fmt.Errorf("data source %q: %s.%s(%s:) receives context %q, and the planner does not support %s",
				field.dsConfig.Id(), field.typeName, field.fieldName, arg.ArgumentName, arg.ContextName, reason))
			return
		}
		binding := &plannedContext{fieldRef: field.fieldRef, PlannedContextArgument: PlannedContextArgument{ContextArgument: arg}}
		fragment := arg.selection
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
			source, result, err := c.addContextSource(ref, scope, matches, fragment, field)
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

func (c *nodeSelectionVisitor) contextSelection(doc *ast.Document, ref int, prefix string, aliases map[string]string) (out []resolve.ContextSelection) {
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
			step.Children = c.contextSelection(doc, doc.InlineFragments[node.Ref].SelectionSet, prefix+"."+ast.InlineFragmentPathPrefix+strconv.Itoa(node.Ref)+condition, aliases)
		case ast.SelectionKindField:
			name := doc.FieldNameString(node.Ref)
			path := prefix + "." + name
			step.Field = name
			if alias := aliases[path]; alias != "" {
				step.Field = alias
			}
			if doc.Fields[node.Ref].HasSelections {
				step.Children = c.contextSelection(doc, doc.Fields[node.Ref].SelectionSet, path, aliases)
			}
		}
		out = append(out, step)
	}
	return
}
