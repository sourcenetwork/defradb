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

import (
	"github.com/sourcenetwork/immutable"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/client/request"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/planner/mapper"
	"github.com/sourcenetwork/defradb/internal/query/semantics"
)

type sumNode struct {
	documentIterator
	docMapper

	p    *Planner
	plan planNode

	isFloat           bool
	virtualFieldIndex int
	aggregateMapping  []mapper.AggregateTarget
	aggregateFilter   *mapper.Filter

	execInfo sumExecInfo
}

type sumExecInfo struct {
	// Total number of times sumNode was executed.
	iterations uint64
}

func (p *Planner) Sum(
	field *mapper.Aggregate,
	parent *mapper.Select,
	filter *mapper.Filter,
) (*sumNode, error) {
	isFloat := false
	for _, target := range field.AggregateTargets {
		isTargetFloat, err := p.isValueFloat(parent, &target)
		if err != nil {
			return nil, err
		}
		// If one source property is a float, the result will be a float - no need to check the rest
		if isTargetFloat {
			isFloat = true
			break
		}
	}

	return &sumNode{
		p:                 p,
		isFloat:           isFloat,
		aggregateMapping:  field.AggregateTargets,
		aggregateFilter:   filter,
		virtualFieldIndex: field.Index,
		docMapper:         docMapper{field.DocumentMapping},
	}, nil
}

// Returns true if the value to be summed is a float, otherwise false.
func (p *Planner) isValueFloat(
	parent *mapper.Select,
	source *mapper.AggregateTarget,
) (bool, error) {
	// It is important that averages are floats even if their underlying values are ints
	// else sum will round them down to the nearest whole number
	if source.ChildTarget.Name == request.AverageFieldName {
		return true, nil
	}

	if !source.ChildTarget.HasValue {
		parentCol, err := p.db.GetCollectionByName(
			p.ctx,
			parent.CollectionName,
			options.WithIdentity(options.GetCollectionByName(), p.identity),
		)
		if err != nil {
			return false, err
		}

		fieldDescription, fieldDescriptionFound := parentCol.Version().GetFieldByName(source.Name)
		if !fieldDescriptionFound {
			return false, client.NewErrFieldNotExist(source.Name)
		}
		return fieldDescription.Kind == client.FieldKind_FLOAT32 ||
			fieldDescription.Kind == client.FieldKind_FLOAT32_ARRAY ||
			fieldDescription.Kind == client.FieldKind_NILLABLE_FLOAT32 ||
			fieldDescription.Kind == client.FieldKind_NILLABLE_FLOAT32_ARRAY ||
			fieldDescription.Kind == client.FieldKind_FLOAT64 ||
			fieldDescription.Kind == client.FieldKind_FLOAT64_ARRAY ||
			fieldDescription.Kind == client.FieldKind_NILLABLE_FLOAT64 ||
			fieldDescription.Kind == client.FieldKind_NILLABLE_FLOAT64_ARRAY, nil
	}

	// If path length is two, we are summing a group or a child relationship
	if source.ChildTarget.Name == request.CountFieldName {
		// If we are summing a count, we know it is an int and can return false early
		return false, nil
	}

	child, isChildSelect := parent.FieldAt(source.Index).AsSelect()
	if !isChildSelect {
		return false, ErrMissingChildSelect
	}

	if _, isAggregate := request.Aggregates[source.ChildTarget.Name]; isAggregate {
		// If we are aggregating an aggregate, we need to traverse the aggregation chain down to
		// the root field in order to determine the value type.  This is recursive to allow handling
		// of N-depth aggregations (e.g. sum of sum of sum of...)
		sourceField := child.FieldAt(source.ChildTarget.Index).(*mapper.Aggregate)

		for _, aggregateTarget := range sourceField.AggregateTargets {
			isFloat, err := p.isValueFloat(
				child,
				&aggregateTarget,
			)
			if err != nil {
				return false, err
			}

			// If one source property is a float, the result will be a float - no need to check the rest
			if isFloat {
				return true, nil
			}
		}
		return false, nil
	}

	childCol, err := p.db.GetCollectionByName(
		p.ctx,
		child.CollectionName,
		options.WithIdentity(options.GetCollectionByName(), p.identity),
	)
	if err != nil {
		return false, err
	}

	fieldDescription, fieldDescriptionFound := childCol.Version().GetFieldByName(source.ChildTarget.Name)
	if !fieldDescriptionFound {
		return false, client.NewErrFieldNotExist(source.ChildTarget.Name)
	}

	return fieldDescription.Kind == client.FieldKind_FLOAT32 ||
		fieldDescription.Kind == client.FieldKind_FLOAT32_ARRAY ||
		fieldDescription.Kind == client.FieldKind_NILLABLE_FLOAT32 ||
		fieldDescription.Kind == client.FieldKind_NILLABLE_FLOAT32_ARRAY ||
		fieldDescription.Kind == client.FieldKind_FLOAT64 ||
		fieldDescription.Kind == client.FieldKind_FLOAT64_ARRAY ||
		fieldDescription.Kind == client.FieldKind_NILLABLE_FLOAT64 ||
		fieldDescription.Kind == client.FieldKind_NILLABLE_FLOAT64_ARRAY, nil
}

func (n *sumNode) Kind() string {
	return "sumNode"
}

func (n *sumNode) Init() error {
	return n.plan.Init()
}

func (n *sumNode) Start() error { return n.plan.Start() }

func (n *sumNode) Prefixes(prefixes []keys.Walkable) { n.plan.Prefixes(prefixes) }

func (n *sumNode) Close() error { return n.plan.Close() }

func (n *sumNode) Source() planNode { return n.plan }

func (n *sumNode) simpleExplain() (map[string]any, error) {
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
func (n *sumNode) Explain(explainType request.ExplainType) (map[string]any, error) {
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

func (n *sumNode) Next() (bool, error) {
	for {
		n.execInfo.iterations++

		hasNext, err := n.plan.Next()
		if err != nil || !hasNext {
			return hasNext, err
		}

		n.currentValue = n.plan.Value()

		resultKind := semantics.ResultInt64
		if n.isFloat {
			resultKind = semantics.ResultFloat64
		}
		sources := make([]semantics.NumericSource, 0, len(n.aggregateMapping))
		for index := range n.aggregateMapping {
			source := &n.aggregateMapping[index]
			numericSource := semantics.NumericSource{
				Values:      emptyValues,
				Accumulator: semantics.AccumulatorFloat64,
				Result:      resultKind,
			}
			switch childCollection := n.currentValue.Fields[source.Index].(type) {
			case float64, float32, int64, int:
				numericSource.Values = singleValue(childCollection)
			case []core.Doc:
				numericSource.Values = n.p.docValues(childCollection, source, source.ChildTarget.Index)
			case []int64:
				numericSource.Values = itemValues(childCollection, source, lessN[int64])
			case []immutable.Option[int64]:
				numericSource.Values = itemValues(childCollection, source, lessO[int64])
			case []float32:
				numericSource.Accumulator = semantics.AccumulatorFloat32
				numericSource.Values = itemValues(childCollection, source, lessN[float32])
			case []immutable.Option[float32]:
				numericSource.Accumulator = semantics.AccumulatorFloat32
				numericSource.Values = itemValues(childCollection, source, lessO[float32])
			case []float64:
				numericSource.Values = itemValues(childCollection, source, lessN[float64])
			case []immutable.Option[float64]:
				numericSource.Values = itemValues(childCollection, source, lessO[float64])
			}
			sources = append(sources, numericSource)
		}

		sum, err := semantics.Sum(sources...)
		if err != nil {
			return false, err
		}
		n.currentValue.Fields[n.virtualFieldIndex] = sum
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

func (n *sumNode) SetPlan(p planNode) { n.plan = p }
