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
			for _, root := range providers.rootTypes(arg.ContextName) {
				if _, ok := definition.NodeByNameStr(root); !ok {
					continue
				}
				for _, message := range walkContextSelection(definition, arg.selection, set, root) {
					out.add(ds.Id(), contextCoordinate(arg), message)
				}
			}
		}
	}
	return errors.Join(out.errs...)
}

func walkContextSelection(definition, doc *ast.Document, set int, typeName string) (messages []string) {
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
			messages = append(messages, walkContextSelection(definition, doc, doc.Fields[selection.Ref].SelectionSet, next)...)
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
				// A condition that cannot apply here targets another provider type.
				if condition != typeName && !definition.NodeFragmentIsAllowedOnNode(node, parent) {
					continue
				}
			}
			messages = append(messages, walkContextSelection(definition, doc, fragment.SelectionSet, condition)...)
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
