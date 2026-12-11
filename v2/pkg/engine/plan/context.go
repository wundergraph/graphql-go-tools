package plan

import (
	"fmt"
)

// handleContextArguments rejects a selected field that receives a context argument.
// The configuration carries context metadata, but this planner cannot bind its values.
func (c *nodeSelectionVisitor) handleContextArguments(field fieldRequirementsContext, _ fieldIndexKey) {
	metadata := field.dsConfig.FederationConfiguration()
	arguments := metadata.contextArguments(field.typeName, field.fieldName)
	if len(arguments) == 0 {
		return
	}
	c.walker.StopWithInternalErr(fmt.Errorf("data source %q: %s.%s(%s:) receives context %q, and the planner does not support context arguments",
		field.dsConfig.Id(), field.typeName, field.fieldName, arguments[0].ArgumentName, arguments[0].ContextName))
}
