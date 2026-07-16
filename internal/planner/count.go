// Copyright 2022 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package planner

// Consider moving this file into an `aggregate` sub-package to keep them organized,
// or moving all aggregates to within an do-all `aggregate` node when adding the next few
// aggregates in.

import (
	"time"

	"github.com/sourcenetwork/immutable"

	"github.com/sourcenetwork/defradb/client/request"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/planner/mapper"
	"github.com/sourcenetwork/defradb/internal/query/semantics"
)

type countNode struct {
	documentIterator
	docMapper

	p    *Planner
	plan planNode

	virtualFieldIndex int
	aggregateMapping  []mapper.AggregateTarget
	aggregateFilter   *mapper.Filter

	execInfo countExecInfo
}

type countExecInfo struct {
	// Total number of times countNode was executed.
	iterations uint64
}

func (p *Planner) Count(field *mapper.Aggregate, host *mapper.Select, filter *mapper.Filter) (*countNode, error) {
	return &countNode{
		p:                 p,
		virtualFieldIndex: field.Index,
		aggregateMapping:  field.AggregateTargets,
		aggregateFilter:   filter,
		docMapper:         docMapper{field.DocumentMapping},
	}, nil
}

func (n *countNode) Kind() string {
	return "countNode"
}

func (n *countNode) Init() error {
	return n.plan.Init()
}

func (n *countNode) Start() error { return n.plan.Start() }

func (n *countNode) Prefixes(prefixes []keys.Walkable) { n.plan.Prefixes(prefixes) }

func (n *countNode) Close() error { return n.plan.Close() }

func (n *countNode) Source() planNode { return n.plan }

func (n *countNode) simpleExplain() (map[string]any, error) {
	sourceExplanations := make([]map[string]any, len(n.aggregateMapping))

	for i, source := range n.aggregateMapping {
		simpleExplainMap := map[string]any{}

		// Add the filter attribute if it exists.
		if source.Filter == nil {
			simpleExplainMap[filterLabel] = nil
		} else {
			// get the target aggregate document mapping. Since the filters
			// are relative to the target aggregate collection (and doc mapper).
			//
			// We can determine if there is a child map if the index from the
			// aggregate target is set (non nil) on the childMapping
			var targetMap *core.DocumentMapping
			if source.Index < len(n.documentMapping.ChildMappings) &&
				n.documentMapping.ChildMappings[source.Index] != nil {
				targetMap = n.documentMapping.ChildMappings[source.Index]
			} else {
				targetMap = n.documentMapping
			}
			simpleExplainMap[filterLabel] = source.Filter.ToMap(targetMap)
		}

		// Add the main field name.
		simpleExplainMap[fieldNameLabel] = source.Field.Name

		sourceExplanations[i] = simpleExplainMap
	}

	return map[string]any{
		sourcesLabel: sourceExplanations,
	}, nil
}

// Explain method returns a map containing all attributes of this node that
// are to be explained, subscribes / opts-in this node to be an explainablePlanNode.
func (n *countNode) Explain(explainType request.ExplainType) (map[string]any, error) {
	switch explainType {
	case request.SimpleExplain:
		return n.simpleExplain()

	case request.ExecuteExplain:
		return map[string]any{
			"iterations": n.execInfo.iterations,
		}, nil

	default:
		return nil, ErrUnknownExplainRequestType
	}
}

func (n *countNode) Next() (bool, error) {
	for {
		n.execInfo.iterations++

		hasValue, err := n.plan.Next()
		if err != nil || !hasValue {
			return hasValue, err
		}

		n.currentValue = n.plan.Value()
		var count int
		for index := range n.aggregateMapping {
			source := &n.aggregateMapping[index]
			property := n.currentValue.Fields[source.Index]
			if source.Filter == nil && source.Limit == nil {
				count += semantics.CountValue(property)
				continue
			}

			var values semantics.Values
			switch array := property.(type) {
			case []core.Doc:
				count += semantics.CountDocs(array)
				continue
			case []bool:
				values = itemValues(array, source, func(a, b bool) bool { return !a && b })
			case []immutable.Option[bool]:
				values = itemValues(array, source, func(a, b immutable.Option[bool]) bool {
					return !a.HasValue() || (b.HasValue() && !a.Value() && b.Value())
				})
			case []int64:
				values = itemValues(array, source, lessN[int64])
			case []immutable.Option[int64]:
				values = itemValues(array, source, lessO[int64])
			case []float32:
				values = itemValues(array, source, lessN[float32])
			case []immutable.Option[float32]:
				values = itemValues(array, source, lessO[float32])
			case []float64:
				values = itemValues(array, source, lessN[float64])
			case []immutable.Option[float64]:
				values = itemValues(array, source, lessO[float64])
			case []string:
				values = itemValues(array, source, func(a, b string) bool { return a < b })
			case []immutable.Option[string]:
				values = itemValues(array, source, func(a, b immutable.Option[string]) bool {
					return !a.HasValue() || (b.HasValue() && a.Value() < b.Value())
				})
			case []time.Time:
				values = itemValues(array, source, func(a, b time.Time) bool { return a.Before(b) })
			case []immutable.Option[time.Time]:
				values = itemValues(array, source, func(a, b immutable.Option[time.Time]) bool {
					return !a.HasValue() || (b.HasValue() && a.Value().Before(b.Value()))
				})
			case int, int64, uint64, float32, float64, bool:
				count++
				continue
			default:
				continue
			}
			arrayCount, err := semantics.Count(values)
			if err != nil {
				return false, err
			}
			count += arrayCount
		}

		n.currentValue.Fields[n.virtualFieldIndex] = count

		passes, err := mapper.RunFilter(n.currentValue, n.aggregateFilter)
		if err != nil {
			return false, err
		}
		if !passes {
			continue
		}
		return true, nil
	}
}

func (n *countNode) SetPlan(p planNode) { n.plan = p }
