package graphql_datasource

import (
	"fmt"
	"maps"
	"slices"

	"github.com/pkg/errors"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"
)

// contextArgumentVariablePrefix starts the name of the variable that carries a @fromContext argument.
// The argument name follows it: $contextArg_<argument>.
const contextArgumentVariablePrefix = "contextArg_"

// addContextArguments writes a field's @fromContext arguments into the subgraph query.
// Each argument gets a variable whose value is read from the provider object at run time.
// It replaces three steps of configureFieldArgumentSource, which only works for arguments the client wrote:
// the argument is looked up in the subgraph schema instead of the client query,
// its variable reads from an object instead of the client's variables,
// and its type comes from the subgraph schema instead of the client's variable definition.
func (p *Planner[T]) addContextArguments(upstreamFieldRef, fieldRef int, typeName string) {
	plans := p.dataSourcePlannerConfig.ContextArguments[fieldRef]
	if len(plans) == 0 {
		return // almost every field: nothing to do
	}

	// The subgraph's own schema. The argument is hidden from the client schema,
	// so this is the only place its type is defined.
	upstreamSchema, err := p.config.UpstreamSchema()
	if err != nil {
		p.stopWithError(errors.WithStack(fmt.Errorf("failed to get upstream schema: %w", err)))
		return
	}

	fieldName := p.visitor.Operation.FieldNameBytes(fieldRef)
	typeNode, ok := upstreamSchema.NodeByNameStr(typeName)
	if !ok {
		p.stopWithError(errors.WithStack(fmt.Errorf("context argument type %s is not in the subgraph schema", typeName)))
		return
	}

	for _, plan := range plans {
		// Find the argument definition in the subgraph schema.
		argDefRef := upstreamSchema.NodeFieldDefinitionArgumentDefinitionByName(typeNode, fieldName, []byte(plan.ArgumentName))
		if argDefRef == ast.InvalidRef {
			p.stopWithError(errors.WithStack(fmt.Errorf("context argument %s.%s(%s:) is not in the subgraph schema", typeName, fieldName, plan.ArgumentName)))
			return
		}

		// A variable that reads plan.ValuePath from the object the template is rendered with,
		// instead of reading the client's variables.
		variableName := contextArgumentVariablePrefix + plan.ArgumentName
		variable := &resolve.ObjectVariable{Path: plan.ValuePath, Renderer: resolve.NewJSONVariableRenderer()}
		placeholder, exists := p.variables.AddVariable(variable)

		// Write <argument>: $contextArg_<argument> on the field.
		variableValueRef, argRef := p.upstreamOperation.AddVariableValueArgument([]byte(plan.ArgumentName), []byte(variableName))
		p.upstreamOperation.AddArgumentToField(upstreamFieldRef, argRef)
		if exists {
			continue // another field already declared this variable
		}

		// Declare $contextArg_<argument> with the type from the subgraph schema.
		typeRef := p.visitor.Importer.ImportType(upstreamSchema.InputValueDefinitionType(argDefRef), upstreamSchema, p.upstreamOperation)
		p.upstreamOperation.AddVariableDefinitionToOperationDefinition(p.nodes[0].Ref, variableValueRef, typeRef)

		// Put the placeholder into the request's "variables" JSON.
		p.upstreamVariables, _ = p.setUpstreamVariable(p.upstreamVariables, variableName, []byte(placeholder))
	}
}

// contextArgumentFetches copies the planner's context arguments onto the fetch.
// At run time the loader only sees the fetch, so it needs to know where each value is.
// Two fields can read the same value, so each (depth, path) pair is listed once,
// in field ref order to keep the fetch the same between runs.
func (p *Planner[T]) contextArgumentFetches() []resolve.ContextArgumentFetch {
	fieldRefs := slices.Sorted(maps.Keys(p.dataSourcePlannerConfig.ContextArguments))

	var out []resolve.ContextArgumentFetch
	for _, fieldRef := range fieldRefs {
		for _, plan := range p.dataSourcePlannerConfig.ContextArguments[fieldRef] {
			fetchArgument := resolve.ContextArgumentFetch{ProviderDepth: plan.ProviderDepth, ValuePath: plan.ValuePath}
			if slices.ContainsFunc(out, func(existing resolve.ContextArgumentFetch) bool {
				return existing.ProviderDepth == fetchArgument.ProviderDepth && slices.Equal(existing.ValuePath, fetchArgument.ValuePath)
			}) {
				continue
			}
			if len(out) > 0 && out[0].ProviderDepth != fetchArgument.ProviderDepth {
				// The loader fills a request from one provider object.
				p.stopWithError(errors.WithStack(errors.New("context arguments read from providers at different depths in one request are not supported yet")))
				return nil
			}
			out = append(out, fetchArgument)
		}
	}
	return out
}
