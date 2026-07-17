// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package views

import (
	"sort"
	"strconv"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/request"
)

// RelatedResolver resolves a relation field kind relative to its host collection.
type RelatedResolver func(client.CollectionVersion, client.FieldKind) (client.CollectionVersion, bool, error)

// HistoryResolver returns every collection version connected to the given version.
type HistoryResolver func(client.CollectionVersion) []client.CollectionVersion

type finding struct {
	code ReasonCode
	path []string
}

type classifier struct {
	resolve        RelatedResolver
	resolveHistory HistoryResolver
	rootGrouped    bool
	findings       []finding
}

// Classify returns nil when source is supported by incremental views.
func Classify(
	source client.QuerySource,
	root client.CollectionVersion,
	resolve RelatedResolver,
	resolveHistory HistoryResolver,
) error {
	c := classifier{
		resolve:        resolve,
		resolveHistory: resolveHistory,
		rootGrouped:    source.Query.GroupBy.HasValue(),
	}
	c.inspectCollection(root, []string{"source"})
	if source.Transform.HasValue() {
		c.add(ReasonViewLens, []string{"transform"})
	}
	if err := c.walkSelect(&source.Query, root, nil, false, 0); err != nil {
		return err
	}
	if len(c.findings) == 0 {
		return nil
	}

	sort.Slice(c.findings, func(i, j int) bool {
		left, right := c.findings[i], c.findings[j]
		if reasonPriority(left.code) != reasonPriority(right.code) {
			return reasonPriority(left.code) < reasonPriority(right.code)
		}
		return pathLess(left.path, right.path)
	})
	selected := c.findings[0]
	return &UnsupportedError{Code: selected.code, Path: selected.path}
}

func (c *classifier) walkSelect(
	selectRequest *request.Select,
	collection client.CollectionVersion,
	path []string,
	grouped bool,
	depth int,
) error {
	c.inspectOptions(selectRequest, path)
	if selectRequest.Filter.HasValue() {
		if err := c.walkFilter(
			selectRequest.Filter.Value().Conditions,
			collection,
			appendPath(path, "filter"),
			false,
			selectionAliases(selectRequest.Fields),
		); err != nil {
			return err
		}
	}

	if selectRequest.GroupBy.HasValue() {
		grouped = true
		groupByPath := appendPath(path, "groupBy")
		if depth > 0 {
			c.add(ReasonViewGroupByPhase3, groupByPath)
		} else {
			for _, name := range selectRequest.GroupBy.Value().Fields {
				if field, ok := collection.GetFieldByName(name); ok && field.Kind.IsObject() {
					c.add(ReasonViewGroupedRelation, appendPath(groupByPath, name))
				}
			}
		}
	}

	for _, selection := range selectRequest.Fields {
		switch typed := selection.(type) {
		case *request.Field:
			if typed.Name == request.VersionFieldName {
				c.add(ReasonViewVersion, appendPath(path, typed.Name))
			}

		case *request.Select:
			childPath := appendPath(path, typed.Name)
			if typed.Name == request.VersionFieldName {
				c.add(ReasonViewVersion, childPath)
				if err := c.walkSelect(typed, collection, childPath, grouped, depth+1); err != nil {
					return err
				}
				continue
			}
			if typed.Name == request.GroupFieldName {
				if !c.rootGrouped {
					c.add(ReasonViewAggregatePhase3, childPath)
				}
				if err := c.walkSelect(typed, collection, childPath, true, depth+1); err != nil {
					return err
				}
				continue
			}

			field, isField := collection.GetFieldByName(typed.Name)
			if !isField || !field.Kind.IsObject() {
				if err := c.walkSelect(typed, collection, childPath, grouped, depth+1); err != nil {
					return err
				}
				continue
			}

			if grouped {
				c.add(ReasonViewGroupedRelation, childPath)
			}
			related, found, err := c.related(collection, field.Kind)
			if err != nil {
				return err
			}
			if found {
				c.inspectCollection(related, childPath)
				if err := c.walkSelect(typed, related, childPath, grouped, depth+1); err != nil {
					return err
				}
			} else if err := c.walkSelect(typed, collection, childPath, grouped, depth+1); err != nil {
				return err
			}

		case *request.Aggregate:
			if selectRequest.Name == request.GroupFieldName {
				c.add(ReasonViewAggregatePhase3, appendPath(path, typed.Name))
			}
			if err := c.walkAggregate(typed, collection, appendPath(path, typed.Name)); err != nil {
				return err
			}

		case *request.Similarity:
			c.add(ReasonViewSimilarity, appendPath(path, typed.Name))

		case *request.CommitSelect:
			childPath := appendPath(path, typed.Name)
			c.add(ReasonViewVersion, childPath)
			if err := c.walkSelect(typed.ToSelect(), collection, childPath, grouped, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *classifier) inspectOptions(selectRequest *request.Select, path []string) {
	if selectRequest.OrderBy.HasValue() {
		c.add(ReasonViewDefinitionOrder, appendPath(path, "order"))
	}
	if selectRequest.Limit.HasValue() {
		c.add(ReasonViewDefinitionLimit, appendPath(path, "limit"))
	}
	if selectRequest.Offset.HasValue() {
		c.add(ReasonViewDefinitionOffset, appendPath(path, "offset"))
	}
	if selectRequest.CIDs.HasValue() {
		c.add(ReasonViewCIDTarget, appendPath(path, "cid"))
	}
	if selectRequest.DocIDs.HasValue() {
		c.add(ReasonViewDocIDTarget, appendPath(path, "docID"))
	}
	if selectRequest.ShowDeleted {
		c.add(ReasonViewShowDeleted, appendPath(path, "showDeleted"))
	}
}

func (c *classifier) walkAggregate(
	aggregate *request.Aggregate,
	collection client.CollectionVersion,
	path []string,
) error {
	switch aggregate.Name {
	case request.CountFieldName,
		request.SumFieldName,
		request.AverageFieldName,
		request.MinFieldName,
		request.MaxFieldName:
	default:
		c.add(ReasonViewAggregatePhase3, path)
	}
	for _, target := range aggregate.Targets {
		if target == nil {
			continue
		}
		targetPath := appendPath(path, target.HostName)
		if target.HostName == request.GroupFieldName && !c.rootGrouped {
			c.add(ReasonViewAggregatePhase3, targetPath)
		}
		if target.OrderBy.HasValue() {
			c.add(ReasonViewAggregateTargetOrder, appendPath(targetPath, "order"))
		}
		if target.Limit.HasValue() {
			c.add(ReasonViewAggregateTargetLimit, appendPath(targetPath, "limit"))
		}
		if target.Offset.HasValue() {
			c.add(ReasonViewAggregateTargetOffset, appendPath(targetPath, "offset"))
		}
		if target.GroupBy.HasValue() {
			c.add(ReasonViewGroupByPhase3, appendPath(targetPath, "groupBy"))
		}

		filterCollection := collection
		if field, ok := collection.GetFieldByName(target.HostName); ok && field.Kind.IsObject() {
			related, found, err := c.related(collection, field.Kind)
			if err != nil {
				return err
			}
			if found {
				filterCollection = related
				c.inspectCollection(related, targetPath)
			}
		}
		if target.Filter.HasValue() {
			if err := c.walkFilter(
				target.Filter.Value().Conditions,
				filterCollection,
				appendPath(targetPath, "filter"),
				true,
				nil,
			); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *classifier) walkFilter(
	value any,
	collection client.CollectionVersion,
	path []string,
	aggregate bool,
	aliases map[string]string,
) error {
	switch typed := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			child := typed[key]
			childPath := appendPath(path, key)
			switch key {
			case request.FilterOpAnd, request.FilterOpOr, request.FilterOpNot, request.AliasFieldName:
				if err := c.walkFilter(child, collection, childPath, aggregate, aliases); err != nil {
					return err
				}
				continue
			}

			fieldName := key
			if originalName, ok := aliases[key]; ok {
				fieldName = originalName
			}

			if _, isRelationID := request.ToRelatedObjectName(fieldName); isRelationID {
				continue
			}
			field, found := collection.GetFieldByName(fieldName)
			if found {
				if !field.Kind.IsObject() {
					continue
				}
				if aggregate {
					c.add(ReasonViewAggregateRelationFilter, childPath)
				}
				related, relatedFound, err := c.related(collection, field.Kind)
				if err != nil {
					return err
				}
				if relatedFound {
					c.inspectCollection(related, childPath)
					if err := c.walkFilter(child, related, childPath, aggregate, nil); err != nil {
						return err
					}
				}
				continue
			}
			if len(key) == 0 || key[0] != '_' {
				if err := c.walkFilter(child, collection, childPath, aggregate, aliases); err != nil {
					return err
				}
			}
		}

	case []any:
		for i, child := range typed {
			if err := c.walkFilter(child, collection, appendPath(path, indexName(i)), aggregate, aliases); err != nil {
				return err
			}
		}
	}
	return nil
}

func selectionAliases(selections []request.Selection) map[string]string {
	var aliases map[string]string
	for _, selection := range selections {
		var field *request.Field
		switch typed := selection.(type) {
		case *request.Field:
			field = typed
		case *request.Select:
			field = &typed.Field
		case *request.Aggregate:
			field = &typed.Field
		case *request.Similarity:
			field = &typed.Field
		case *request.CommitSelect:
			field = &typed.Field
		}
		if field == nil || !field.Alias.HasValue() {
			continue
		}
		alias := field.Alias.Value()
		if aliases == nil {
			aliases = make(map[string]string)
		}
		if _, exists := aliases[alias]; !exists {
			aliases[alias] = field.Name
		}
	}
	return aliases
}

func (c *classifier) inspectCollection(collection client.CollectionVersion, path []string) {
	history := []client.CollectionVersion{collection}
	if c.resolveHistory != nil {
		if resolved := c.resolveHistory(collection); len(resolved) > 0 {
			history = resolved
		}
	}
	for _, version := range history {
		if version.Query.HasValue() {
			c.add(ReasonViewSource, path)
			if version.Query.Value().Transform.HasValue() {
				c.add(ReasonViewLens, appendPath(path, "transform"))
			}
		}
		if version.PreviousVersion.HasValue() && version.PreviousVersion.Value().Transform.HasValue() {
			c.add(ReasonViewLens, appendPath(path, "transform"))
		}
		if version.Policy.HasValue() {
			c.add(ReasonViewSourcePolicy, path)
		}
	}
}

func (c *classifier) related(
	collection client.CollectionVersion,
	kind client.FieldKind,
) (client.CollectionVersion, bool, error) {
	if c.resolve == nil {
		return client.CollectionVersion{}, false, nil
	}
	return c.resolve(collection, kind)
}

func (c *classifier) add(code ReasonCode, path []string) {
	copiedPath := append([]string(nil), path...)
	c.findings = append(c.findings, finding{code: code, path: copiedPath})
}

func appendPath(path []string, element string) []string {
	result := make([]string, len(path), len(path)+1)
	copy(result, path)
	return append(result, element)
}

func indexName(index int) string {
	return strconv.Itoa(index)
}

func pathLess(left, right []string) bool {
	for i := 0; i < len(left) && i < len(right); i++ {
		if left[i] != right[i] {
			return left[i] < right[i]
		}
	}
	return len(left) < len(right)
}

func reasonPriority(code ReasonCode) int {
	switch code {
	case ReasonViewDefinitionOrder:
		return 0
	case ReasonViewDefinitionLimit:
		return 1
	case ReasonViewDefinitionOffset:
		return 2
	case ReasonViewGroupedRelation:
		return 3
	case ReasonViewAggregateRelationFilter:
		return 4
	case ReasonViewAggregateTargetOrder:
		return 5
	case ReasonViewAggregateTargetLimit:
		return 6
	case ReasonViewAggregateTargetOffset:
		return 7
	case ReasonViewSource:
		return 8
	case ReasonViewVersion:
		return 9
	case ReasonViewCIDTarget:
		return 10
	case ReasonViewDocIDTarget:
		return 11
	case ReasonViewShowDeleted:
		return 12
	case ReasonViewLens:
		return 13
	case ReasonViewSimilarity:
		return 14
	case ReasonViewSourcePolicy:
		return 15
	case ReasonViewGroupByPhase3:
		return 16
	case ReasonViewAggregatePhase3:
		return 17
	default:
		return 18
	}
}
