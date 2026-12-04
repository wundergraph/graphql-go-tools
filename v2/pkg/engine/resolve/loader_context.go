package resolve

import (
	"context"
	"fmt"
	"strings"

	"github.com/pkg/errors"

	"github.com/wundergraph/astjson"
)

// itemWithProvider is one item and the provider object its context value comes from.
type itemWithProvider struct {
	item     *astjson.Value // the object the fetch works on: the provider itself, or an object below it
	provider *astjson.Value // the nearest provider above the item, which holds its context values
}

// contextGroup is the items that share the same context values.
type contextGroup struct {
	provider *astjson.Value   // one provider with these values; the header and footer are rendered from it
	items    []*astjson.Value // the items sent together in this group's request
}

// contextArgumentsOf returns the @fromContext arguments of an entity fetch, and nothing for every other fetch.
func contextArgumentsOf(fetch Fetch) []ContextArgumentFetch {
	switch f := fetch.(type) {
	case *BatchEntityFetch:
		return f.ContextArguments
	case *EntityFetch:
		return f.ContextArguments
	default:
		return nil
	}
}

// resolveSingleByContextValue runs the three phases of resolveSingle once per group of items
// that share the same context values, so each request carries one value per variable.
// Groups are sent one after another: it is the simplest correct version and needs no new locking.
func (l *Loader) resolveSingleByContextValue(ctx context.Context, item *FetchItem, arguments []ContextArgumentFetch) error {
	groups, skip, err := l.contextGroups(item, arguments)
	if err != nil {
		return errors.WithStack(err)
	}
	if skip {
		return nil
	}

	for _, group := range groups { // one request per distinct value, in the order each value is first seen
		prepared, err := l.prepareGroup(item, group)
		if err != nil {
			if prepared != nil {
				batchEntityToolPool.Put(prepared.res.tools)
			}
			return errors.WithStack(err)
		}

		// From here on, exactly what resolveSingle does for one fetch.
		err = l.loadPhase(ctx, prepared)
		if err == nil {
			// merging by position works, since a group is just a shorter list of items
			err = l.mergePhase(prepared)
		}
		written, writeErr := l.responseCacheFlush(prepared)
		l.setResponseCacheTrace(prepared, written, writeErr)
		batchEntityToolPool.Put(prepared.res.tools)
		if err != nil {
			return errors.WithStack(err)
		}
	}
	return nil
}

// contextGroups reads the response under the data lock:
// it pairs each item with its provider, then groups the items by context value.
func (l *Loader) contextGroups(item *FetchItem, arguments []ContextArgumentFetch) (groups []contextGroup, skip bool, err error) {
	l.dataBuffer.Lock()
	defer l.dataBuffer.Unlock()

	if l.shouldSkipErroredDependencyLocked(item) {
		return nil, true, nil
	}

	// planning makes every argument of one fetch read from the same provider depth
	pairs, err := l.selectItemsWithProvider(item.FetchPath, arguments[0].ProviderDepth)
	if err != nil {
		return nil, false, err
	}
	return groupItemsByContextValue(pairs, arguments), false, nil
}

// prepareGroup fills the fetch's request template for one group, under the data lock.
// The items go into the representations; the header and footer, which hold the
// context variables, are rendered from the group's provider.
func (l *Loader) prepareGroup(item *FetchItem, group contextGroup) (*preparedFetch, error) {
	l.dataBuffer.Lock()
	defer l.dataBuffer.Unlock()

	return l.prepareItems(item, group.items, group.provider)
}

// selectItemsWithProvider walks path like selectItemsForPath. After providerDepth
// field names from the root, it remembers the object it reached as the provider of
// everything below it. Lists are flattened as in selectItems; each list entry
// keeps its own provider.
//
// One path element can hold several field names (its Path is passed to Get(path...)),
// so the function counts field names, not elements. That matches how ProviderDepth
// was counted during planning: fields in the query.
func (l *Loader) selectItemsWithProvider(path []FetchItemPathElement, providerDepth int) ([]itemWithProvider, error) {
	root := l.dataBuffer.Get()
	pairs := []itemWithProvider{{item: root}}
	fieldNames := 0
	if providerDepth == 0 {
		pairs[0].provider = root
	}

	for _, element := range path {
		if len(pairs) == 0 {
			break
		}
		if len(element.Path) > 0 && fieldNames < providerDepth && fieldNames+len(element.Path) > providerDepth {
			// The provider is in the middle of one path element, so its object is never visited.
			return nil, fmt.Errorf("context provider at depth %d is inside the fetch path element %v", providerDepth, element.Path)
		}

		next := make([]itemWithProvider, 0, len(pairs))
		for _, pair := range pairs {
			for _, selected := range selectItems(l.jsonArena, []*astjson.Value{pair.item}, element) {
				next = append(next, itemWithProvider{item: selected, provider: pair.provider})
			}
		}
		pairs = next
		fieldNames += len(element.Path)

		if fieldNames == providerDepth {
			// The objects reached now are the providers of everything below them.
			for i := range pairs {
				pairs[i].provider = pairs[i].item
			}
		}
	}

	if fieldNames < providerDepth {
		// The fetch's items are above the provider, so one item can hold several providers.
		return nil, fmt.Errorf("context provider at depth %d is below the fetch path, which has %d fields", providerDepth, fieldNames)
	}

	if len(l.taintedObjs) == 0 {
		return pairs, nil
	}
	filtered := pairs[:0]
	for _, pair := range pairs {
		if !l.taintedObjs.isTainted(pair.item, 0) {
			filtered = append(filtered, pair)
		}
	}
	return filtered, nil
}

// groupItemsByContextValue groups items by the JSON text of their context values,
// in the order each value is first seen. A missing value counts as null.
//
// The JSON text compares strings, numbers and null correctly without code for each type,
// and with several context arguments their texts are joined.
// All providers in a group have the same values, so any of them renders the template the same way.
func groupItemsByContextValue(pairs []itemWithProvider, arguments []ContextArgumentFetch) []contextGroup {
	var groups []contextGroup
	groupIndex := make(map[string]int)

	var key strings.Builder
	for _, pair := range pairs {
		key.Reset()
		for i, argument := range arguments {
			if i > 0 {
				key.WriteByte(0)
			}
			key.WriteString(contextValueText(pair.provider, argument.ValuePath))
		}

		index, exists := groupIndex[key.String()]
		if !exists {
			index = len(groups)
			groupIndex[key.String()] = index
			groups = append(groups, contextGroup{provider: pair.provider})
		}
		groups[index].items = append(groups[index].items, pair.item)
	}
	return groups
}

// contextValueText returns the JSON text of the value at path in provider, or null when it is missing.
// That is also what the ObjectVariable writes for a missing value.
func contextValueText(provider *astjson.Value, path []string) string {
	if provider == nil {
		return "null"
	}
	value := provider.Get(path...)
	if value == nil {
		return "null"
	}
	return string(value.MarshalTo(nil))
}
