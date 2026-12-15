package plan

import (
	"errors"
	"fmt"
	"strings"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/astparser"
)

// ContextProvider is one @context declaration.
type ContextProvider struct {
	ContextName string              // the name given in @context(name:)
	Provider    ContextProviderType // ConcreteContextProvider or AbstractContextProvider
}

// ContextProviderType is "one of" the two provider kinds below.
// The unexported method stops other types from implementing it by accident.
type ContextProviderType interface {
	isContextProviderType()
}

// ConcreteContextProvider is @context on an object type.
type ConcreteContextProvider struct {
	TypeName string // the object type marked with @context
}

// AbstractContextProvider is @context on an interface or union.
// It is part of the config shape, but the first version rejects it in InitContextArguments.
type AbstractContextProvider struct {
	TypeName          string   // the interface or union
	ConcreteTypeNames []string // the object types that implement it
}

func (ConcreteContextProvider) isContextProviderType() {}
func (AbstractContextProvider) isContextProviderType() {}

// ContextArgument is one argument marked with @fromContext.
type ContextArgument struct {
	ContextName      string // which context to read from, as named in @context(name:)
	TypeName         string // the type that has the field
	FieldName        string // the field that has the argument
	ArgumentName     string // the argument to fill
	ContextSelection string // what to read from the provider, e.g. "{ a { b } }"

	// The two fields below are worked out from ContextSelection by InitContextArguments,
	// once, when the config is loaded, so planning never parses ContextSelection again.

	// fieldSet is the selection without its outer braces: "a { b }" for "{ a { b } }".
	// It is what the engine adds to the provider's selection set during node selection,
	// so the subgraph that owns the provider sends the value along (the hidden field).
	// addRequiredFields wraps it in a fragment on the provider type,
	// which is why it must not carry braces of its own.
	fieldSet string

	// valuePath is the field names to follow inside the provider's JSON object
	// to reach the value: ["a", "b"] for "{ a { b } }".
	// The query is no longer around at run time, only the response JSON, so the value
	// is found by following these names. It becomes ContextArgumentPlan.ValuePath, which the
	// GraphQL data source turns into the source path of the $contextArg_ variable and into
	// resolve.ContextArgumentFetch.ValuePath, which the loader reads to group items by value.
	// Its first name is also how node selection checks whether a data source can resolve
	// the value itself (contextFieldsResolvableOnSameDataSource).
	valuePath []string
}

// ContextArgumentPlan says where a field's context argument gets its value at run time.
// Node selection creates it, path building hands it to the planner of the field,
// and the GraphQL data source turns it into a variable and a resolve.ContextArgumentFetch.
type ContextArgumentPlan struct {
	ArgumentName  string   // the argument to fill
	ProviderDepth int      // number of fields between the query root and the provider's selection set
	ValuePath     []string // field names to follow inside the provider's JSON object to reach the value
}

var errAbstractContextProvider = errors.New("abstract context providers are not supported yet")

// InitContextArguments checks every context argument of the data source and fills fieldSet and valuePath.
// It runs once, when the config is loaded, so a bad config fails at the same moment a bad key would.
func (d *DataSourceMetadata) InitContextArguments() error {
	if d == nil || d.FederationMetaData.ContextArguments == nil {
		return nil
	}

	for i := range d.FederationMetaData.ContextArguments {
		argument := &d.FederationMetaData.ContextArguments[i]

		if err := d.FederationMetaData.checkContextProviders(argument); err != nil {
			return err
		}

		valuePath, err := parseContextSelection(argument.ContextSelection)
		if err != nil {
			return err
		}

		argument.valuePath = valuePath
		argument.fieldSet = contextFieldSet(valuePath)
	}

	return nil
}

// checkContextProviders fails when no provider declares the argument's context,
// or when one of them is an interface or a union.
func (d *FederationMetaData) checkContextProviders(argument *ContextArgument) error {
	found := false
	for _, provider := range d.ContextProviders {
		if provider.ContextName != argument.ContextName {
			continue
		}
		if _, ok := provider.Provider.(ConcreteContextProvider); !ok {
			return errAbstractContextProvider
		}
		found = true
	}

	if !found {
		return fmt.Errorf("context argument %s.%s(%s:) uses unknown context %q",
			argument.TypeName, argument.FieldName, argument.ArgumentName, argument.ContextName)
	}

	return nil
}

// parseContextSelection turns a selection such as "{ a }" or "{ a { b } }"
// into the path of field names to the value: ["a"] or ["a", "b"].
// The parser accepts "{ … }" as a short query, whatever its spacing.
func parseContextSelection(selection string) ([]string, error) {
	doc, report := astparser.ParseGraphqlDocumentString(selection)
	if report.HasErrors() {
		return nil, fmt.Errorf("context selection %q: %s", selection, report.Error())
	}
	if len(doc.OperationDefinitions) != 1 || !doc.OperationDefinitions[0].HasSelections {
		return nil, fmt.Errorf("context selection %q must select one field per level", selection)
	}

	var path []string
	selectionSetRef := doc.OperationDefinitions[0].SelectionSet
	for {
		selections := doc.SelectionSets[selectionSetRef].SelectionRefs
		if len(selections) != 1 || doc.Selections[selections[0]].Kind != ast.SelectionKindField {
			return nil, fmt.Errorf("context selection %q must select one field per level", selection)
		}

		fieldRef := doc.Selections[selections[0]].Ref
		field := doc.Fields[fieldRef]
		if field.HasArguments || field.Alias.IsDefined || field.HasDirectives {
			return nil, fmt.Errorf("context selection %q with arguments is not supported yet", selection)
		}

		path = append(path, doc.FieldNameString(fieldRef))

		if !field.HasSelections {
			return path, nil
		}
		selectionSetRef = field.SelectionSet
	}
}

// contextFieldSet prints a path as a field set without outer braces:
// ["a"] becomes "a", ["a", "b"] becomes "a { b }".
// addRequiredFields wraps it in a fragment, so it must not have its own braces.
func contextFieldSet(path []string) string {
	var sb strings.Builder
	for i, name := range path {
		if i > 0 {
			sb.WriteString(" { ")
		}
		sb.WriteString(name)
	}
	for i := 1; i < len(path); i++ {
		sb.WriteString(" }")
	}
	return sb.String()
}

// ContextArgumentsForField returns the context arguments of typeName.fieldName.
// Most fields have none.
func (d *FederationMetaData) ContextArgumentsForField(typeName, fieldName string) []ContextArgument {
	var out []ContextArgument
	for _, argument := range d.ContextArguments {
		if argument.TypeName == typeName && argument.FieldName == fieldName {
			out = append(out, argument)
		}
	}
	return out
}

// ContextProviderTypeNames returns the object types that provide contextName.
// Several types may share one context name.
func (d *FederationMetaData) ContextProviderTypeNames(contextName string) []string {
	var out []string
	for _, provider := range d.ContextProviders {
		concrete, ok := provider.Provider.(ConcreteContextProvider) // abstract providers were rejected by Init
		if ok && provider.ContextName == contextName {
			out = append(out, concrete.TypeName)
		}
	}
	return out
}
