package graphql

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/astparser"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/operationreport"
)

const (
	schemaIntrospectionFieldName = "__schema"
	typeIntrospectionFieldName   = "__type"
)

type OperationType ast.OperationType

const (
	OperationTypeUnknown      = OperationType(ast.OperationTypeUnknown)
	OperationTypeQuery        = OperationType(ast.OperationTypeQuery)
	OperationTypeMutation     = OperationType(ast.OperationTypeMutation)
	OperationTypeSubscription = OperationType(ast.OperationTypeSubscription)
)

var (
	ErrEmptyRequest = errors.New("the provided request is empty")
	ErrNilSchema    = errors.New("the provided schema is nil")
)

type Request struct {
	OperationName string          `json:"operationName"`
	Variables     json.RawMessage `json:"variables,omitempty"`
	Query         string          `json:"query"`

	document     ast.Document
	isParsed     bool
	isNormalized bool
	request      resolve.Request

	validForSchema map[uint64]ValidationResult

	estimatedCost int
	actualCost    int
}

func UnmarshalRequest(reader io.Reader, request *Request) error {
	requestBytes, err := io.ReadAll(reader)
	if err != nil {
		return err
	}

	if len(requestBytes) == 0 {
		return ErrEmptyRequest
	}

	return json.Unmarshal(requestBytes, &request)
}

func UnmarshalHttpRequest(r *http.Request, request *Request) error {
	request.request.Header = r.Header
	return UnmarshalRequest(r.Body, request)
}

func (r *Request) SetHeader(header http.Header) {
	r.request.Header = header
}

func (r *Request) Document() *ast.Document {
	return &r.document
}

func (r *Request) InternalRequest() resolve.Request {
	return r.request
}

func (r *Request) Print(writer io.Writer) (n int, err error) {
	report := r.parseQueryOnce()
	if report.HasErrors() {
		return 0, &report
	}

	return writer.Write(r.document.Input.RawBytes)
}

func (r *Request) IsNormalized() bool {
	return r.isNormalized
}

func (r *Request) parseQueryOnce() (report operationreport.Report) {
	if r.isParsed {
		return report
	}

	r.document, report = astparser.ParseGraphqlDocumentString(r.Query)
	if !report.HasErrors() {
		// If the given query has problems, and we failed to parse it,
		// we shouldn't mark it as parsed. It can be misleading for
		// the rest of the components.
		r.isParsed = true
	}
	return report
}

func (r *Request) IsIntrospectionQuery() (result bool, err error) {
	report := r.parseQueryOnce()
	if report.HasErrors() {
		return false, &report
	}

	var operationDefinitionRef = ast.InvalidRef
	var possibleOperationDefinitionRefs = make([]int, 0)

	for i := 0; i < len(r.document.RootNodes); i++ {
		if r.document.RootNodes[i].Kind == ast.NodeKindOperationDefinition {
			possibleOperationDefinitionRefs = append(possibleOperationDefinitionRefs, r.document.RootNodes[i].Ref)
		}
	}

	if len(possibleOperationDefinitionRefs) == 0 {
		return
	} else if len(possibleOperationDefinitionRefs) == 1 {
		operationDefinitionRef = possibleOperationDefinitionRefs[0]
	} else {
		for i := 0; i < len(possibleOperationDefinitionRefs); i++ {
			ref := possibleOperationDefinitionRefs[i]
			name := r.document.OperationDefinitionNameString(ref)

			if r.OperationName == name {
				operationDefinitionRef = ref
				break
			}
		}
	}

	if operationDefinitionRef == ast.InvalidRef {
		return
	}

	operationDef := r.document.OperationDefinitions[operationDefinitionRef]
	if operationDef.OperationType != ast.OperationTypeQuery {
		return
	}
	if !operationDef.HasSelections {
		return
	}

	return r.isIntrospectionOnly(operationDef.SelectionSet), nil
}

// isIntrospectionOnly reports whether the selection set selects at least one
// __schema or __type field and no other root fields. Inline fragments and
// fragment spreads are followed, so a data field cannot hide behind them.
// An undefined fragment makes the result false.
func (r *Request) isIntrospectionOnly(selectionSetRef int) bool {
	var (
		foundIntrospection bool
		visitedFragments   = make(map[int]struct{})
		walk               func(selectionSetRef int) bool
	)

	walk = func(selectionSetRef int) bool {
		for _, ref := range r.document.SelectionSets[selectionSetRef].SelectionRefs {
			selection := r.document.Selections[ref]
			switch selection.Kind {
			case ast.SelectionKindField:
				switch r.document.FieldNameUnsafeString(selection.Ref) {
				case schemaIntrospectionFieldName, typeIntrospectionFieldName:
					foundIntrospection = true
				default:
					return false
				}
			case ast.SelectionKindInlineFragment:
				fragment := r.document.InlineFragments[selection.Ref]
				if !fragment.HasSelections || !walk(fragment.SelectionSet) {
					return false
				}
			case ast.SelectionKindFragmentSpread:
				fragmentRef, exists :=
					r.document.FragmentDefinitionRef(r.document.FragmentSpreadNameBytes(selection.Ref))
				if !exists {
					return false
				}
				// Already checked or a cycle: the fields are being checked
				// by the outer call, so there is nothing new to see.
				if _, visited := visitedFragments[fragmentRef]; visited {
					continue
				}
				visitedFragments[fragmentRef] = struct{}{}
				fragment := r.document.FragmentDefinitions[fragmentRef]
				if !fragment.HasSelections || !walk(fragment.SelectionSet) {
					return false
				}
			default:
				return false
			}
		}
		return true
	}

	return walk(selectionSetRef) && foundIntrospection
}

func (r *Request) OperationType() (OperationType, error) {
	report := r.parseQueryOnce()
	if report.HasErrors() {
		return OperationTypeUnknown, &report
	}

	for _, rootNode := range r.document.RootNodes {
		if rootNode.Kind != ast.NodeKindOperationDefinition {
			continue
		}

		if r.OperationName != "" && r.document.OperationDefinitionNameString(rootNode.Ref) != r.OperationName {
			continue
		}

		opType := r.document.OperationDefinitions[rootNode.Ref].OperationType
		return OperationType(opType), nil
	}

	return OperationTypeUnknown, nil
}

func (r *Request) ComputeEstimatedCost(calc *plan.CostCalculator, vars resolve.VariablesView) {
	if calc == nil {
		r.estimatedCost = 0
		return
	}
	r.estimatedCost = calc.EstimateCost(vars)
	// Debugging of cost trees. Uncomment to debug:
	// fmt.Println(calc.DebugPrint(vars, nil))
}

func (r *Request) EstimatedCost() int {
	return r.estimatedCost
}

func (r *Request) ComputeActualCost(calc *plan.CostCalculator, vars resolve.VariablesView, resolveCtx *resolve.Context) {
	// typeStats is nil unless the resolver was built with ResolvableOptions.EnableCostControl;
	// without runtime stats the actual cost cannot be computed.
	if calc == nil || resolveCtx == nil || resolveCtx.TypeNameStats == nil {
		r.actualCost = 0
		return
	}
	r.actualCost = calc.ActualCost(vars, resolveCtx.TypeNameStats)
	// Debugging of cost trees. Uncomment to debug:
	// fmt.Println(calc.DebugPrint(vars, resolveCtx.TypeNameStats))
}

func (r *Request) ActualCost() int {
	return r.actualCost
}
