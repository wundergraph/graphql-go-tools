package resolve

import (
	"slices"
)

// ContextWriteMarks lists the fetches that the context arguments of a plan affect, by fetch ID.
type ContextWriteMarks struct {
	// Affected holds the contextual fetches and their transitive dependents.
	Affected map[int]struct{}
	// RecordErrors holds the contextual fetches and the fetches that they depend on.
	RecordErrors map[int]struct{}
	// Isolate holds the entity batch fetches that merge into a path below which an affected fetch writes.
	Isolate map[int]struct{}
}

// FindContextWrites marks what the contextual items and their dependents can affect.
// It returns nil when no item is contextual. Items must include deferred fetches,
// because a dependency can cross a @defer boundary.
//   - A context group can fail for only some targets, so the dependents of a failed
//     source must skip only those targets.
//   - A deduplicated entity is merged into all its targets by reference. The targets
//     can have different ancestors, so a contextual write below the merge needs copies.
func FindContextWrites(items []*FetchItem, contextual func(*FetchItem) bool) *ContextWriteMarks {
	var queue []*FetchItem
	children := make(map[int][]*FetchItem)
	for _, item := range items {
		deps := item.Fetch.Dependencies()
		if deps == nil {
			continue
		}
		if contextual(item) {
			queue = append(queue, item)
		}
		for _, id := range deps.DependsOnFetchIDs {
			children[id] = append(children[id], item)
		}
	}
	if len(queue) == 0 {
		return nil
	}
	marks := &ContextWriteMarks{
		Affected:     make(map[int]struct{}),
		RecordErrors: make(map[int]struct{}),
		Isolate:      make(map[int]struct{}),
	}
	// A context source field comes from a fetch that the contextual fetch depends on.
	// The contextual fetch itself reports the errors of its failed representations.
	for _, item := range queue {
		deps := item.Fetch.Dependencies()
		marks.RecordErrors[deps.FetchID] = struct{}{}
		for _, id := range deps.DependsOnFetchIDs {
			marks.RecordErrors[id] = struct{}{}
		}
	}
	var writes [][]string
	for len(queue) > 0 {
		item := queue[0]
		queue = queue[1:]
		id := item.Fetch.Dependencies().FetchID
		if _, seen := marks.Affected[id]; seen {
			continue
		}
		marks.Affected[id] = struct{}{}
		var path []string
		for _, element := range item.FetchPath {
			path = append(path, element.Path...)
		}
		writes = append(writes, path)
		queue = append(queue, children[id]...)
	}
	for _, item := range items {
		mergePath, ok := entityBatchMergePath(item.Fetch)
		if !ok {
			continue
		}
		if slices.ContainsFunc(writes, func(write []string) bool { return mergeOverlapsContext(item.FetchPath, mergePath, write) }) {
			marks.Isolate[item.Fetch.Dependencies().FetchID] = struct{}{}
		}
	}
	return marks
}

// entityBatchMergePath returns the merge path of a fetch that can merge one entity into several targets.
func entityBatchMergePath(fetch Fetch) ([]string, bool) {
	switch f := fetch.(type) {
	case *SingleFetch:
		return f.PostProcessing.MergePath, f.RequiresEntityBatchFetch
	case *BatchEntityFetch:
		return f.PostProcessing.MergePath, true
	}
	return nil, false
}

// Either the contextual fetch or the merge can be the ancestor. Ignore list
// wrappers and type conditions, so all runtime variants of a field are covered.
func mergeOverlapsContext(fetchPath []FetchItemPathElement, mergePath, contextPath []string) bool {
	matches := func(fields []string) bool {
		common := min(len(fields), len(contextPath))
		if !slices.Equal(fields[:common], contextPath[:common]) {
			return false
		}
		contextPath = contextPath[common:]
		return true
	}
	for _, element := range fetchPath {
		if !matches(element.Path) {
			return false
		}
	}
	return matches(mergePath)
}

// readsContext reports whether the input of a fetch renders a context argument.
func readsContext(item *FetchItem) bool {
	switch f := item.Fetch.(type) {
	case *SingleFetch:
		return templateReadsContext(f.InputTemplate)
	case *BatchEntityFetch:
		return templateReadsContext(f.Input.Header) || slices.ContainsFunc(f.Input.Items, templateReadsContext) ||
			templateReadsContext(f.Input.Separator) || templateReadsContext(f.Input.Footer)
	case *EntityFetch:
		return templateReadsContext(f.Input.Header) || templateReadsContext(f.Input.Item) || templateReadsContext(f.Input.Footer)
	}
	return false
}

func templateReadsContext(template InputTemplate) bool {
	return slices.ContainsFunc(template.Segments, func(segment TemplateSegment) bool {
		return segment.VariableKind == AncestorVariableKind
	})
}

// fetchTreeReadsContext reports whether any fetch of the trees renders a context argument.
func fetchTreeReadsContext(nodes ...*FetchTreeNode) bool {
	for _, node := range nodes {
		if node == nil {
			continue
		}
		if node.Item != nil && readsContext(node.Item) {
			return true
		}
		if fetchTreeReadsContext(node.ChildNodes...) {
			return true
		}
	}
	return false
}

func appendFetchItems(items []*FetchItem, nodes ...*FetchTreeNode) []*FetchItem {
	for _, node := range nodes {
		if node == nil {
			continue
		}
		if node.Item != nil {
			items = append(items, node.Item)
		}
		items = appendFetchItems(items, node.ChildNodes...)
	}
	return items
}

// initContextMarks runs after Init. It keeps the postprocess marks of a prepared plan.
// A plan without them, for example a hand-built plan, gets the marks derived for this
// request only, because plans are shared across requests.
func (l *Loader) initContextMarks(trees ...*FetchTreeNode) {
	if l.contextFetches || !fetchTreeReadsContext(trees...) {
		return
	}
	l.contextMarks = FindContextWrites(appendFetchItems(nil, trees...), readsContext)
	l.contextFetches = l.contextMarks != nil
}

// contextPostProcessing adds the derived marks of this request to a copy of the plan configuration.
func (l *Loader) contextPostProcessing(fetchID int, post PostProcessingConfiguration) PostProcessingConfiguration {
	if l.contextMarks == nil {
		return post
	}
	if _, ok := l.contextMarks.RecordErrors[fetchID]; ok {
		post.RecordContextFieldErrors = true
	}
	if _, ok := l.contextMarks.Isolate[fetchID]; ok {
		post.IsolateDuplicateTargets = true
	}
	return post
}
