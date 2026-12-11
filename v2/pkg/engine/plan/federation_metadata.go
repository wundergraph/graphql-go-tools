package plan

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
)

type ContextProvider struct {
	ContextName string
	Provider    ContextProviderType
}

type ContextProviderType interface {
	matchesRuntimeType(definition *ast.Document, scope, runtimeType string) bool
}

type ConcreteContextProvider struct {
	TypeName string
}

func (p ConcreteContextProvider) matchesRuntimeType(_ *ast.Document, _, runtimeType string) bool {
	return p.TypeName == runtimeType
}

type AbstractContextProvider struct {
	TypeName          string
	ConcreteTypeNames []string
}

func (p AbstractContextProvider) matchesRuntimeType(definition *ast.Document, scope, runtimeType string) bool {
	return p.TypeName == scope || slices.Contains(p.ConcreteTypeNames, runtimeType) ||
		slices.Contains(contextRuntimeTypes(definition, p.TypeName), runtimeType)
}

type ContextArgument struct {
	ContextName, TypeName, FieldName, ArgumentName, ContextSelection string

	// Resolved against the receiving datasource's schema at configuration time.
	upstreamSchema *ast.Document
	typeRef        int
	// inputObject is the input object definition that the argument receives, or ast.InvalidRef.
	inputObject int
	// selection is ContextSelection parsed as a fragment on TypeName at configuration time.
	// Concurrent planners share it and only read it.
	selection *ast.Document
}

type contextArgumentKey struct {
	typeName, fieldName string
}

type FederationMetaData struct {
	ContextProviders []ContextProvider
	ContextArguments []ContextArgument
	Keys             FederationFieldConfigurations
	Requires         FederationFieldConfigurations
	Provides         FederationFieldConfigurations
	EntityInterfaces []EntityInterfaceConfiguration
	InterfaceObjects []EntityInterfaceConfiguration

	entityTypeNames map[string]struct{}
	// contextArgumentsByField indexes ContextArguments by the receiving field.
	contextArgumentsByField map[contextArgumentKey][]ContextArgument
}

// unsupportedContextSelection names an alias, a directive or a fragment spread in a selection.
// The context value has the shape of the provider type, so these parts have no meaning there.
func unsupportedContextSelection(doc *ast.Document) string {
	for ref := range doc.Fields {
		if doc.FieldAliasIsDefined(ref) {
			return fmt.Sprintf("alias %s on field %s", doc.FieldAliasString(ref), doc.FieldNameString(ref))
		}
		if doc.FieldHasDirectives(ref) {
			return fmt.Sprintf("directive on field %s", doc.FieldNameString(ref))
		}
	}
	for ref := range doc.InlineFragments {
		if doc.InlineFragments[ref].HasDirectives {
			return "directive on an inline fragment"
		}
	}
	if len(doc.FragmentSpreads) > 0 {
		return "fragment spread"
	}
	return ""
}

// compileContextArguments parses each context selection once and indexes the
// arguments by their receiving field. It runs after the upstream types are resolved.
func (m *FederationMetaData) compileContextArguments() error {
	m.contextArgumentsByField = make(map[contextArgumentKey][]ContextArgument, len(m.ContextArguments))
	for i := range m.ContextArguments {
		arg := &m.ContextArguments[i]
		set := strings.TrimSpace(arg.ContextSelection)
		if len(set) < 2 || set[0] != '{' || set[len(set)-1] != '}' {
			return fmt.Errorf("invalid selection for context argument %s.%s(%s:)", arg.TypeName, arg.FieldName, arg.ArgumentName)
		}
		fragment, report := RequiredFieldsFragment(arg.TypeName, set[1:len(set)-1], false)
		if report.HasErrors() {
			return fmt.Errorf("invalid selection for context argument %s.%s(%s:): %w", arg.TypeName, arg.FieldName, arg.ArgumentName, report)
		}
		if reason := unsupportedContextSelection(fragment); reason != "" {
			return fmt.Errorf("invalid selection for context argument %s.%s(%s:): %s", arg.TypeName, arg.FieldName, arg.ArgumentName, reason)
		}
		arg.selection = fragment
		arg.inputObject = contextInputObject(arg.upstreamSchema, arg.typeRef)
		if arg.inputObject != ast.InvalidRef {
			if err := validateContextInput(arg.upstreamSchema, arg.inputObject, fragment, fragment.FragmentDefinitions[0].SelectionSet); err != nil {
				return fmt.Errorf("context argument %s.%s(%s:): %w", arg.TypeName, arg.FieldName, arg.ArgumentName, err)
			}
		}
		key := contextArgumentKey{typeName: arg.TypeName, fieldName: arg.FieldName}
		m.contextArgumentsByField[key] = append(m.contextArgumentsByField[key], *arg)
	}
	return nil
}

func (m *FederationMetaData) contextArguments(typeName, fieldName string) []ContextArgument {
	return m.contextArgumentsByField[contextArgumentKey{typeName: typeName, fieldName: fieldName}]
}

// A selection on an abstract ancestor may run under several concrete providers.
func contextRuntimeTypes(definition *ast.Document, typeName string) []string {
	node, ok := definition.NodeByNameStr(typeName)
	if !ok {
		return nil
	}
	switch node.Kind {
	case ast.NodeKindInterfaceTypeDefinition:
		names, _ := definition.InterfaceTypeDefinitionImplementedByObjectWithNames(node.Ref)
		return names
	case ast.NodeKindUnionTypeDefinition:
		names, _ := definition.UnionTypeDefinitionMemberTypeNames(node.Ref)
		return names
	default:
		return []string{typeName}
	}
}

// contextProviders holds the context providers of every data source of one graph.
// An argument and its provider can have records on different data sources.
type contextProviders []ContextProvider

func collectContextProviders(dataSources []DataSource) contextProviders {
	var providers contextProviders
	for _, ds := range dataSources {
		providers = append(providers, ds.FederationConfiguration().ContextProviders...)
	}
	return providers
}

// types returns the runtime types of scope that provide the context. It never matches the
// mutation or subscription root, because a root provider would need a hidden root selection,
// which runs another write or another event stream.
func (providers contextProviders) types(definition *ast.Document, contextName, scope string) (matches []string, coversScope bool) {
	possible := contextRuntimeTypes(definition, scope)
	for _, name := range possible {
		if name == string(definition.Index.MutationTypeName) || name == string(definition.Index.SubscriptionTypeName) {
			continue
		}
		for _, p := range providers {
			if p.ContextName != contextName {
				continue
			}
			if p.Provider != nil && p.Provider.matchesRuntimeType(definition, scope, name) {
				matches = append(matches, name)
				break
			}
		}
	}
	return matches, len(matches) > 0 && len(matches) == len(possible)
}

type FederationInfo interface {
	HasKeyRequirement(typeName, requiresFields string) bool
	RequiredFieldsByKey(typeName string) []FederationFieldConfiguration
	RequiredFieldsByRequires(typeName, fieldName string) (cfg FederationFieldConfiguration, exists bool)
	HasEntity(typeName string) bool
	HasInterfaceObject(typeName string) bool
	HasEntityInterface(typeName string) bool
	EntityInterfaceNames() []string
}

func (d *FederationMetaData) HasKeyRequirement(typeName, requiresFields string) bool {
	return d.Keys.HasSelectionSet(typeName, "", requiresFields)
}

func (d *FederationMetaData) RequiredFieldsByKey(typeName string) []FederationFieldConfiguration {
	return d.Keys.FilterByTypeAndResolvability(typeName, true)
}

func (d *FederationMetaData) HasEntity(typeName string) bool {
	_, ok := d.entityTypeNames[typeName]
	return ok
}

func (d *FederationMetaData) RequiredFieldsByRequires(typeName, fieldName string) (cfg FederationFieldConfiguration, exists bool) {
	return d.Requires.FirstByTypeAndField(typeName, fieldName)
}

func (d *FederationMetaData) HasInterfaceObject(typeName string) bool {
	return slices.ContainsFunc(d.InterfaceObjects, func(interfaceObjCfg EntityInterfaceConfiguration) bool {
		return slices.Contains(interfaceObjCfg.ConcreteTypeNames, typeName) || interfaceObjCfg.InterfaceTypeName == typeName
	})
}

func (d *FederationMetaData) HasEntityInterface(typeName string) bool {
	return slices.ContainsFunc(d.EntityInterfaces, func(interfaceObjCfg EntityInterfaceConfiguration) bool {
		return slices.Contains(interfaceObjCfg.ConcreteTypeNames, typeName) || interfaceObjCfg.InterfaceTypeName == typeName
	})
}

func (d *FederationMetaData) EntityInterfaceNames() (out []string) {
	if len(d.EntityInterfaces) == 0 {
		return nil
	}

	for i := range d.EntityInterfaces {
		out = append(out, d.EntityInterfaces[i].InterfaceTypeName)
	}

	return out
}

type EntityInterfaceConfiguration struct {
	InterfaceTypeName string
	ConcreteTypeNames []string
}

type FederationFieldConfiguration struct {
	TypeName              string         `json:"type_name"`            // TypeName is the name of the Entity the Fragment is for
	FieldName             string         `json:"field_name,omitempty"` // FieldName is empty for key requirements, otherwise, it is the name of the field that has requires or provides directive
	SelectionSet          string         `json:"selection_set"`        // SelectionSet is the selection set that is required for the given field (keys, requires, provides)
	DisableEntityResolver bool           `json:"-"`                    // applicable only for the keys. If true it means that the given entity could not be resolved by this key.
	Conditions            []KeyCondition `json:"conditions,omitempty"` // conditions stores coordinates under which we could use implicit key, while on other paths this key is not available

	parsedSelectionSet     *ast.Document
	RemappedPaths          map[string]string
	RequiredFieldArguments []RequiredFieldArgumentInfo
}

type RequiredFieldArgumentInfo struct {
	TypeName string
	Path     string
	Value    string
}

type KeyCondition struct {
	Coordinates []FieldCoordinate `json:"coordinates"`
	FieldPath   []string          `json:"field_path"`
}

// FieldCoordinate contains coordinates of a field in a type
// TODO: rename to FieldCoordinates
type FieldCoordinate struct {
	TypeName  string `json:"type_name"`
	FieldName string `json:"field_name"`
}

func (f FieldCoordinate) String() string {
	return fmt.Sprintf("%s.%s", f.TypeName, f.FieldName)
}

// parseSelectionSet parses the selection set and stores the parsed AST in parsedSelectionSet.
// should have pointer receiver to preserve the value
func (f *FederationFieldConfiguration) parseSelectionSet() error {
	if f.parsedSelectionSet != nil {
		return nil
	}

	doc, report := RequiredFieldsFragment(f.TypeName, f.SelectionSet, false)
	if report.HasErrors() {
		return report
	}

	f.parsedSelectionSet = doc
	return nil
}

// String - implements fmt.Stringer
// NOTE: do not change to pointer receiver, it won't work for not pointer values
func (f FederationFieldConfiguration) String() string {
	b, _ := json.Marshal(f) //nolint:errchkjson // Federation metadata contains only JSON-safe fields.
	return string(b)
}

type FederationFieldConfigurations []FederationFieldConfiguration

// HasArgumentConflictWith checks if the field configurations have a conflict
// with the same field argument but a different value.
// Reason: If we require the same field argument with the same value, we can plan it to be resolved
// on the same planner. If the values differ, we need to resolve it on a different call because
// we currently cannot pass the same field with a different argument value in the same query.
//
// TODO: In the future we could think about using two entity fetches in a single fetch.
// e.g.:
//
//	query {
//	  __internal_fetch_requires_field_a: _entites(representations: $representations) { ... }
//	  __internal_fetch_requires_field_b: _entites(representations: $representations) { ... }
//	}
func (f FederationFieldConfigurations) HasArgumentConflictWith(other []FederationFieldConfiguration) bool {
	if len(f) == 0 || len(other) == 0 {
		return false
	}

	keyFunc := func(argInfo RequiredFieldArgumentInfo) string {
		return argInfo.TypeName + "|" + argInfo.Path
	}

	// Store all fields with arguments in a map
	seenFields := map[string]string{}
	for i := range f {
		if f[i].FieldName == "" || len(f[i].RequiredFieldArguments) == 0 {
			continue
		}

		for _, argInfo := range f[i].RequiredFieldArguments {
			seenFields[keyFunc(argInfo)] = argInfo.Value
		}
	}

	for i := range other {
		if other[i].FieldName == "" || len(other[i].RequiredFieldArguments) == 0 {
			continue
		}

		for _, argInfo := range other[i].RequiredFieldArguments {
			if value, ok := seenFields[keyFunc(argInfo)]; ok {
				if value != argInfo.Value {
					return true
				}
			}
		}
	}

	return false
}

func (f *FederationFieldConfigurations) FilterByTypeAndResolvability(typeName string, skipUnresovable bool) (out []FederationFieldConfiguration) {
	for i := range *f {
		if (*f)[i].TypeName != typeName || (*f)[i].FieldName != "" {
			continue
		}
		if skipUnresovable && (*f)[i].DisableEntityResolver {
			continue
		}
		out = append(out, (*f)[i])
	}
	return out
}

func (f *FederationFieldConfigurations) UniqueTypes() (out []string) {
	seen := map[string]struct{}{}
	for i := range *f {
		seen[(*f)[i].TypeName] = struct{}{}
	}

	for k := range seen {
		out = append(out, k)
	}
	return out
}

func (f *FederationFieldConfigurations) FirstByTypeAndField(typeName, fieldName string) (cfg FederationFieldConfiguration, exists bool) {
	for i := range *f {
		if (*f)[i].TypeName == typeName && (*f)[i].FieldName == fieldName {
			return (*f)[i], true
		}
	}
	return FederationFieldConfiguration{}, false
}

func (f *FederationFieldConfigurations) HasSelectionSet(typeName, fieldName, selectionSet string) bool {
	for i := range *f {
		if typeName == (*f)[i].TypeName &&
			fieldName == (*f)[i].FieldName &&
			selectionSet == (*f)[i].SelectionSet {
			return true
		}
	}
	return false
}

func (f *FederationFieldConfigurations) AppendIfNotPresent(config FederationFieldConfiguration) (added bool) {
	ok := f.HasSelectionSet(config.TypeName, config.FieldName, config.SelectionSet)
	if ok {
		return false
	}

	*f = append(*f, config)

	return true
}
