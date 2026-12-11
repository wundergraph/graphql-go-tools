package plan

import (
	"fmt"
	"slices"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
)

// selectionSetScope is one selection set the walker is currently inside.
type selectionSetScope struct {
	ref        int    // the selection set
	typeName   string // the type the selection set is on
	fieldDepth int    // number of fields between the query root and this set
}

// fieldDepth counts the fields above the walker's current position.
// For a selection set under one root field it is 1, under a field of that field it is 2.
func (c *nodeSelectionVisitor) fieldDepth() int {
	depth := 0
	for _, ancestor := range c.walker.Ancestors {
		if ancestor.Kind == ast.NodeKindField {
			depth++
		}
	}
	return depth
}

// nearestProvider returns the closest selection set above the current field
// whose type is one of typeNames.
func (c *nodeSelectionVisitor) nearestProvider(typeNames []string) (selectionSetScope, bool) {
	for _, v := range slices.Backward(c.selectionSetScopes) { // top first: the nearest one wins
		if slices.Contains(typeNames, v.typeName) {
			return v, true
		}
	}
	return selectionSetScope{}, false
}

// handleFieldContextArguments adds the fields that fill a field's @fromContext arguments
// to the selection set of the nearest provider, and records that the field waits for them.
// It follows addFieldRequirementsToOperation, with two differences:
// the fields go into an ancestor's selection set, and they are recorded in fieldContextArguments
// instead of fieldRequirementsConfigs, because they do not belong in the field's representations.
func (c *nodeSelectionVisitor) handleFieldContextArguments(fieldCtx fieldRequirementsContext) {
	// Node selection runs several times over the same query. Handle each
	// field once per data source, as handleFieldRequiredByRequires does.
	fieldKey := fieldIndexKey{fieldCtx.fieldRef, fieldCtx.dsConfig.Hash()}
	if _, visited := c.visitedFieldsContextChecks[fieldKey]; visited {
		return
	}
	c.visitedFieldsContextChecks[fieldKey] = struct{}{}

	// Most fields have no context arguments.
	for _, argument := range fieldCtx.dsConfig.ContextArgumentsForField(fieldCtx.typeName, fieldCtx.fieldName) {
		provider, ok := c.nearestProvider(fieldCtx.dsConfig.ContextProviderTypeNames(argument.ContextName))
		if !ok {
			// No provider above this field: there is no value to send.
			c.walker.StopWithInternalErr(fmt.Errorf("no context provider for %s.%s(%s:) at path %s",
				fieldCtx.typeName, fieldCtx.fieldName, argument.ArgumentName, fieldCtx.currentPath))
			return
		}

		// Add the context fields to the provider's selection set right away.
		// They are not queued in pendingFieldRequirements as @requires fields are:
		// that queue belongs to the selection set being entered now (the field's own),
		// and the queue of the provider's set was already processed when it was entered.
		result, report := addRequiredFields(&addRequiredFieldsConfiguration{
			operation:                     c.operation,
			definition:                    c.definition,
			operationSelectionSetRef:      provider.ref,
			typeName:                      provider.typeName,
			fieldSet:                      argument.fieldSet,
			deferInfo:                     fieldCtx.deferInfo,
			parentFieldDeferID:            fieldCtx.parentFieldDeferID,
			addTypenameInNestedSelections: c.addTypenameInNestedSelections,
		})
		if report.HasErrors() {
			c.walker.StopWithInternalErr(fmt.Errorf("failed to add context field %s for %s at path %s: %w",
				argument.fieldSet, provider.typeName, fieldCtx.currentPath, report))
			return
		}
		c.resetVisitedAbstractChecksForModifiedFields(result.modifiedFieldRefs)

		// Fetch the context fields, but leave them out of the client response.
		c.addSkipFieldRefs(result.skipFieldRefs...)

		// The field waits for the context fields.
		for _, requiredFieldRef := range result.requiredFieldRefs {
			c.addFieldDependency(fieldKey, requiredFieldRef)
			c.fieldDependencyKind[fieldDependencyKey{field: fieldCtx.fieldRef, dependsOn: requiredFieldRef}] = fieldDependencyKindContext
		}

		// Record what the request needs to know about this argument.
		c.fieldContextArguments[fieldKey] = append(c.fieldContextArguments[fieldKey], ContextArgumentPlan{
			ArgumentName:  argument.ArgumentName,
			ProviderDepth: provider.fieldDepth,
			ValuePath:     argument.valuePath,
		})

		// Fields were added: run node selection again so they get a data source.
		c.hasNewFields = true
	}

	// If the field's data source can resolve the context fields itself, they may be planned
	// in the same request that fetches the object the field is on. The field must then wait
	// for that request, so it moves to a second request to the same data source,
	// which needs the key of that object.
	// When the data source cannot resolve them (they are @external there),
	// they always come from an earlier request, and no key is needed.
	if c.contextFieldsResolvableOnSameDataSource(fieldCtx) {
		c.handleKeyRequirementsForBackJumpOnSameDataSource(fieldCtx)
	}
}

// contextFieldsResolvableOnSameDataSource reports whether the data source of the field
// can resolve the first field of any of the field's context selections on its provider type.
func (c *nodeSelectionVisitor) contextFieldsResolvableOnSameDataSource(fieldCtx fieldRequirementsContext) bool {
	for _, argument := range fieldCtx.dsConfig.ContextArgumentsForField(fieldCtx.typeName, fieldCtx.fieldName) {
		firstFieldName := argument.valuePath[0]
		for _, providerTypeName := range fieldCtx.dsConfig.ContextProviderTypeNames(argument.ContextName) {
			if fieldCtx.dsConfig.HasRootNode(providerTypeName, firstFieldName) || fieldCtx.dsConfig.HasChildNode(providerTypeName, firstFieldName) {
				return true
			}
		}
	}
	return false
}
