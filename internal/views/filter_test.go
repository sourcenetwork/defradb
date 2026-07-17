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
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/internal/connor"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/defradb/internal/dataflow"
	"github.com/sourcenetwork/defradb/internal/query/semantics"
	"github.com/sourcenetwork/immutable"
)

func TestCompiledFilterMatchValue(t *testing.T) {
	filter := compiledFilter{
		&filterOperator{operation: "_gt"}: int64(2),
	}

	matches, err := filter.MatchValue(int64(3))
	require.NoError(t, err)
	require.True(t, matches)
	matches, err = filter.MatchValue(int64(2))
	require.NoError(t, err)
	require.False(t, matches)

	invalid := compiledFilter{
		&filterObjectProperty{name: "missing"}: map[connor.FilterKey]any{
			&filterOperator{operation: "_eq"}: "value",
		},
	}
	_, err = invalid.MatchValue(int64(3))
	require.ErrorContains(t, err, "field or alias not found")
}

func TestFoldAggregateKindsAndTargetOrder(t *testing.T) {
	sources := []semantics.NumericSource{
		{Values: testAggregateValues(float64(1e16)), Result: semantics.ResultFloat64},
		{Values: testAggregateValues(float64(-1e16), float64(1)), Result: semantics.ResultFloat64},
	}

	count, empty, err := foldAggregate(aggregateCount, sources)
	require.NoError(t, err)
	require.False(t, empty)
	require.Equal(t, int(3), count)

	sum, empty, err := foldAggregate(aggregateSum, sources)
	require.NoError(t, err)
	require.False(t, empty)
	require.Equal(t, float64(0), sum, "each request-ordered target keeps its own subtotal")

	average, empty, err := foldAggregate(aggregateAverage, sources)
	require.NoError(t, err)
	require.False(t, empty)
	require.Equal(t, float64(0), average)

	minimum, empty, err := foldAggregate(aggregateMin, sources)
	require.NoError(t, err)
	require.False(t, empty)
	require.Equal(t, float64(-1e16), minimum)
	maximum, empty, err := foldAggregate(aggregateMax, sources)
	require.NoError(t, err)
	require.False(t, empty)
	require.Equal(t, float64(1e16), maximum)

	minimum, empty, err = foldAggregate(aggregateMin, []semantics.NumericSource{{Values: testAggregateValues(nil)}})
	require.NoError(t, err)
	require.True(t, empty)
	require.Nil(t, minimum)
}

func TestApplyAggregatesAverageOmitsEmptyOptions(t *testing.T) {
	plan := &Plan{fold: foldAggregate}
	projection := aggregateProjection{
		kind:         aggregateAverage,
		responseName: "mean",
		evalIndex:    2,
		targets: []aggregateTarget{{
			mode:       aggregateTargetGroup,
			valueIndex: 1,
			result:     semantics.ResultInt64,
		}},
	}
	destination := core.Doc{Fields: make(core.DocFields, 3)}
	contributors := []core.Doc{
		{Fields: core.DocFields{"one", immutable.Some(int64(2))}},
		{Fields: core.DocFields{"empty", immutable.None[int64]()}},
		{Fields: core.DocFields{"two", immutable.Some(int64(4))}},
	}

	present, evaluationError := plan.applyAggregates(&destination, contributors, []aggregateProjection{projection}, nil)
	require.True(t, present)
	require.Nil(t, evaluationError)
	require.Equal(t, float64(3), destination.Fields[2])

	projection.matcher = compiledFilter{&filterProperty{index: 2}: map[connor.FilterKey]any{
		&filterOperator{operation: "_gt"}: float64(1),
	}}
	destination.Fields[2] = nil
	present, evaluationError = plan.applyAggregates(
		&destination,
		[]core.Doc{{Fields: core.DocFields{"empty", immutable.None[int64]()}}},
		[]aggregateProjection{projection},
		nil,
	)
	require.True(t, present, "empty AVG skips only its own HAVING matcher")
	require.Nil(t, evaluationError)
	require.Equal(t, float64(0), destination.Fields[2])
}

func TestApplyAggregatesAllKindsAcrossAllTargetModes(t *testing.T) {
	edgeID := relationEdgeID("children")
	plan := &Plan{
		fold: foldAggregate,
		edges: map[relationEdgeID]relationEdge{
			edgeID: {responseName: "children"},
		},
		Roles: map[dataflow.SourceID]sourcePlan{
			rootSourceID: {source: client.CollectionVersion{
				VersionID: "root-v1",
				Fields: []client.CollectionFieldDescription{
					{Name: "_docID", Kind: client.FieldKind_DocID},
					{Name: "inline", Kind: client.FieldKind_INT_ARRAY},
				},
			}},
		},
	}
	contributors := []core.Doc{{
		CollectionVersionID: "root-v1",
		Fields: core.DocFields{
			"root",
			[]int64{1, 2},
			[]core.Doc{{Fields: core.DocFields{"child", int64(3)}}},
			int64(4),
		},
	}}
	targets := []aggregateTarget{
		{mode: aggregateTargetField, hostIndex: 1, result: semantics.ResultInt64},
		{mode: aggregateTargetRelation, edge: edgeID, hostIndex: 2, valueIndex: 1, result: semantics.ResultInt64},
		{mode: aggregateTargetGroup, valueIndex: 3, result: semantics.ResultInt64},
	}
	tests := []struct {
		kind     aggregateKind
		expected any
	}{
		{kind: aggregateCount, expected: int(4)},
		{kind: aggregateSum, expected: int64(10)},
		{kind: aggregateAverage, expected: float64(2.5)},
		{kind: aggregateMin, expected: int64(1)},
		{kind: aggregateMax, expected: int64(4)},
	}
	for _, test := range tests {
		destination := core.Doc{CollectionVersionID: "root-v1", Fields: make(core.DocFields, 5)}
		projection := aggregateProjection{
			kind:         test.kind,
			responseName: "result",
			evalIndex:    4,
			targets:      targets,
		}
		present, evaluationError := plan.applyAggregates(
			&destination,
			contributors,
			[]aggregateProjection{projection},
			nil,
		)
		require.True(t, present)
		require.Nil(t, evaluationError)
		require.Equal(t, test.expected, destination.Fields[4])
	}
}

func TestApplyAggregatesInjectedFoldErrorIsTyped(t *testing.T) {
	expected := errors.New("injected fold failure")
	plan := &Plan{fold: func(aggregateKind, []semantics.NumericSource) (any, bool, error) {
		return nil, false, expected
	}}
	destination := core.Doc{Fields: make(core.DocFields, 2)}
	projection := aggregateProjection{
		kind:         aggregateSum,
		responseName: "total",
		evalIndex:    1,
	}

	present, evaluationError := plan.applyAggregates(
		&destination,
		nil,
		[]aggregateProjection{projection},
		[]string{"relation"},
	)
	require.False(t, present)
	require.Equal(t, &EvaluationError{
		Code:    aggregateEvaluationErrorCode,
		Path:    []string{"relation", "total"},
		Details: map[string]any{"error": expected.Error()},
	}, evaluationError)
	require.Nil(t, destination.Fields[1], "a failed fold must not publish a partial value")
}

func testAggregateValues(values ...any) semantics.Values {
	return func(yield func(any) bool) error {
		for _, value := range values {
			if !yield(value) {
				break
			}
		}
		return nil
	}
}
