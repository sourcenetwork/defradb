// Copyright 2024 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package planner

import (
	"github.com/sourcenetwork/defradb/client/request"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/planner/mapper"
	"github.com/sourcenetwork/defradb/internal/query/semantics"
)

type minNode struct {
	documentIterator
	docMapper

	p      *Planner
	plan   planNode
	parent *mapper.Select

	// virtualFieldIndex is the index of the field
	// that contains the result of the aggregate.
	virtualFieldIndex int
	aggregateMapping  []mapper.AggregateTarget
	aggregateFilter   *mapper.Filter

	execInfo minExecInfo
}

type minExecInfo struct {
	// Total number of times minNode was executed.
	iterations uint64
}

func (p *Planner) Min(
	field *mapper.Aggregate,
	parent *mapper.Select,
	filter *mapper.Filter,
) (*minNode, error) {
	return &minNode{
		p:                 p,
		parent:            parent,
		aggregateMapping:  field.AggregateTargets,
		aggregateFilter:   filter,
		virtualFieldIndex: field.Index,
		docMapper:         docMapper{field.DocumentMapping},
	}, nil
}

func (n *minNode) Kind() string                      { return "minNode" }
func (n *minNode) Init() error                       { return n.plan.Init() }
func (n *minNode) Start() error                      { return n.plan.Start() }
func (n *minNode) Prefixes(prefixes []keys.Walkable) { n.plan.Prefixes(prefixes) }
func (n *minNode) Close() error                      { return n.plan.Close() }
func (n *minNode) Source() planNode                  { return n.plan }
func (n *minNode) SetPlan(p planNode)                { n.plan = p }

func (n *minNode) simpleExplain() (map[string]any, error) {
	sourceExplanations := make([]map[string]any, len(n.aggregateMapping))

	for i, source := range n.aggregateMapping {
		simpleExplainMap := map[string]any{}

		// Add the filter attribute if it exists.
		if source.Filter == nil {
			simpleExplainMap[filterLabel] = nil
		} else {
			// get the target aggregate document mapping. Since the filters
			// are relative to the target aggregate collection (and doc mapper).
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

		// Add the child field name if it exists.
		if source.ChildTarget.HasValue {
			simpleExplainMap[childFieldNameLabel] = source.ChildTarget.Name
		} else {
			simpleExplainMap[childFieldNameLabel] = nil
		}

		sourceExplanations[i] = simpleExplainMap
	}

	return map[string]any{
		sourcesLabel: sourceExplanations,
	}, nil
}

// Explain method returns a map containing all attributes of this node that
// are to be explained, subscribes / opts-in this node to be an explainablePlanNode.
func (n *minNode) Explain(explainType request.ExplainType) (map[string]any, error) {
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

func (n *minNode) Next() (bool, error) {
	for {
		n.execInfo.iterations++

		hasNext, err := n.plan.Next()
		if err != nil || !hasNext {
			return hasNext, err
		}
		n.currentValue = n.plan.Value()

		sources := make([]semantics.NumericSource, 0, len(n.aggregateMapping))
		for index := range n.aggregateMapping {
			source, supported, err := n.p.extremeNumericSource(
				n.currentValue,
				n.parent,
				&n.aggregateMapping[index],
			)
			if err != nil {
				return false, err
			}
			if supported {
				sources = append(sources, source)
			}
		}
		minimum, err := semantics.Min(sources...)
		if err != nil {
			return false, err
		}
		n.currentValue.Fields[n.virtualFieldIndex] = minimum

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
