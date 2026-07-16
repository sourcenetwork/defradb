// Copyright 2026 Democratized Data Foundation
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
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/corekv/memory"
	"github.com/sourcenetwork/defradb/internal/connor"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/db/id"
	"github.com/sourcenetwork/defradb/internal/db/lock"
	"github.com/sourcenetwork/defradb/internal/planner/mapper"
	"github.com/sourcenetwork/defradb/internal/query/semantics"
	"github.com/sourcenetwork/immutable"
)

func aggregateTestPlanner(t *testing.T) (*Planner, context.Context) {
	ctx := context.Background()
	txn := datastore.NewTxnFrom(memory.NewDatastore(ctx), lock.NewLockSet(), 1, false, immutable.None[int]())
	t.Cleanup(txn.Discard)
	ctx = datastore.CtxSetTxn(ctx, txn)
	return &Planner{ctx: ctx}, ctx
}

func aggregateTestValues(items ...any) semantics.Values {
	return func(yield func(any) bool) error {
		for _, item := range items {
			if !yield(item) {
				break
			}
		}
		return nil
	}
}

func aggregateTestDoc(docID string, value float64) core.Doc {
	return core.Doc{Fields: core.DocFields{docID, value}}
}

func TestOrderAggregateDocsByDocShortID(t *testing.T) {
	planner, ctx := aggregateTestPlanner(t)
	const collectionShortID = uint32(1)
	require.NoError(t, id.SetDocIDMapping(ctx, collectionShortID, 30, "doc-30"))
	require.NoError(t, id.SetDocIDMapping(ctx, collectionShortID, 10, "doc-10"))
	require.NoError(t, id.SetDocIDMapping(ctx, collectionShortID, 20, "doc-20"))

	docs := []core.Doc{
		aggregateTestDoc("missing-a", 0),
		aggregateTestDoc("doc-30", 30),
		aggregateTestDoc("missing-b", 0),
		aggregateTestDoc("doc-10", 10),
		aggregateTestDoc("doc-20", 20),
	}
	ordered, err := planner.orderAggregateDocs(docs, &mapper.AggregateTarget{})
	require.NoError(t, err)
	require.Equal(t, []string{"doc-10", "doc-20", "doc-30", "missing-a", "missing-b"}, docIDs(ordered))
	require.Equal(t, []string{"missing-a", "doc-30", "missing-b", "doc-10", "doc-20"}, docIDs(docs))

	alreadyOrdered := []core.Doc{
		aggregateTestDoc("doc-10", 10),
		aggregateTestDoc("doc-20", 20),
		aggregateTestDoc("missing-a", 0),
	}
	unchanged, err := planner.orderAggregateDocs(alreadyOrdered, &mapper.AggregateTarget{})
	require.NoError(t, err)
	require.Same(t, &alreadyOrdered[0], &unchanged[0])

	explicitOrder := &mapper.AggregateTarget{Targetable: mapper.Targetable{
		OrderBy: &mapper.OrderBy{Conditions: []mapper.OrderCondition{{Direction: mapper.DESC}}},
	}}
	unchanged, err = planner.orderAggregateDocs(docs, explicitOrder)
	require.NoError(t, err)
	require.Same(t, &docs[0], &unchanged[0])
}

func TestDocumentAdapterMatchesDirectOrderSensitiveFold(t *testing.T) {
	planner, ctx := aggregateTestPlanner(t)
	const collectionShortID = uint32(1)
	require.NoError(t, id.SetDocIDMapping(ctx, collectionShortID, 1, "first"))
	require.NoError(t, id.SetDocIDMapping(ctx, collectionShortID, 2, "second"))
	require.NoError(t, id.SetDocIDMapping(ctx, collectionShortID, 3, "third"))

	docs := []core.Doc{
		aggregateTestDoc("first", 1e16),
		aggregateTestDoc("third", -1e16),
		aggregateTestDoc("second", 1),
	}
	target := &mapper.AggregateTarget{ChildTarget: mapper.OptionalChildTarget{Index: 1, HasValue: true}}
	plannerResult, err := semantics.Sum(semantics.NumericSource{
		Values: planner.docValues(docs, target, 1), Result: semantics.ResultFloat64,
	})
	require.NoError(t, err)
	directResult, err := semantics.Sum(semantics.NumericSource{
		Values: aggregateTestValues(float64(1e16), float64(1), float64(-1e16)),
		Result: semantics.ResultFloat64,
	})
	require.NoError(t, err)
	require.Equal(t, directResult, plannerResult)
	require.Equal(t, float64(0), plannerResult)
}

func TestItemAdapterRetainsMapperFilterOrderAndLimit(t *testing.T) {
	filtered := &mapper.AggregateTarget{Targetable: mapper.Targetable{Filter: &mapper.Filter{
		Conditions: map[connor.FilterKey]any{mapper.FilterEqOp: int64(2)},
	}}}
	plannerResult, err := semantics.Sum(semantics.NumericSource{
		Values: itemValues([]int64{1, 2, 3}, filtered, lessN[int64]),
		Result: semantics.ResultInt64,
	})
	require.NoError(t, err)
	directResult, err := semantics.Sum(semantics.NumericSource{
		Values: aggregateTestValues(int64(2)), Result: semantics.ResultInt64,
	})
	require.NoError(t, err)
	require.Equal(t, directResult, plannerResult)

	orderedWindow := &mapper.AggregateTarget{Targetable: mapper.Targetable{
		OrderBy: &mapper.OrderBy{Conditions: []mapper.OrderCondition{{Direction: mapper.DESC}}},
		Limit:   &mapper.Limit{Offset: 1, Limit: 2},
	}}
	plannerResult, err = semantics.Sum(semantics.NumericSource{
		Values: itemValues([]int64{1, 4, 2, 3}, orderedWindow, lessN[int64]),
		Result: semantics.ResultInt64,
	})
	require.NoError(t, err)
	require.Equal(t, int64(5), plannerResult)
}

func docIDs(docs []core.Doc) []string {
	result := make([]string, len(docs))
	for index := range docs {
		result[index] = docs[index].GetID()
	}
	return result
}
