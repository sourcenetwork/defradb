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
	"sort"

	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/defradb/internal/db/id"
	"github.com/sourcenetwork/defradb/internal/planner/mapper"
	"github.com/sourcenetwork/defradb/internal/query/semantics"
	"github.com/sourcenetwork/immutable"
	"github.com/sourcenetwork/immutable/enumerable"
)

type number interface {
	int64 | float64 | float32
}

func lessN[T number](a T, b T) bool {
	return a < b
}

func lessO[T number](a immutable.Option[T], b immutable.Option[T]) bool {
	if !a.HasValue() {
		return true
	}
	if !b.HasValue() {
		return false
	}
	return a.Value() < b.Value()
}

// inverse returns the logical inverse of the given sort func.
func inverse[T any](original func(T, T) bool) func(T, T) bool {
	return func(t1, t2 T) bool {
		return !original(t1, t2)
	}
}

func emptyValues(func(any) bool) error {
	return nil
}

func singleValue(value any) semantics.Values {
	return func(yield func(any) bool) error {
		yield(value)
		return nil
	}
}

func itemValues[T any](
	source []T,
	aggregateTarget *mapper.AggregateTarget,
	less func(T, T) bool,
) semantics.Values {
	return func(yield func(any) bool) error {
		items := enumerable.New(source)
		if aggregateTarget.Filter != nil {
			items = enumerable.Where(items, func(item T) (bool, error) {
				return mapper.RunFilter(item, aggregateTarget.Filter)
			})
		}
		if aggregateTarget.OrderBy != nil && len(aggregateTarget.OrderBy.Conditions) > 0 {
			if aggregateTarget.OrderBy.Conditions[0].Direction == mapper.ASC {
				items = enumerable.Sort(items, less, len(source))
			} else {
				items = enumerable.Sort(items, inverse(less), len(source))
			}
		}
		if aggregateTarget.Limit != nil {
			items = enumerable.Skip(items, aggregateTarget.Limit.Offset)
			items = enumerable.Take(items, aggregateTarget.Limit.Limit)
		}

		keepGoing := true
		return enumerable.ForEach(items, func(item T) {
			if keepGoing {
				keepGoing = yield(item)
			}
		})
	}
}

func (p *Planner) docValues(
	docs []core.Doc,
	aggregateTarget *mapper.AggregateTarget,
	fieldIndex int,
) semantics.Values {
	return func(yield func(any) bool) error {
		orderedDocs, err := p.orderAggregateDocs(docs, aggregateTarget)
		if err != nil {
			return err
		}
		for _, doc := range orderedDocs {
			if !doc.Hidden && !yield(doc.Fields[fieldIndex]) {
				break
			}
		}
		return nil
	}
}

type aggregateDocOrder struct {
	index   int
	shortID uint64
	mapped  bool
}

// orderAggregateDocs pins the default fold order to local document short IDs.
// Explicit target ordering has already been applied by the child plan and wins.
func (p *Planner) orderAggregateDocs(
	docs []core.Doc,
	aggregateTarget *mapper.AggregateTarget,
) ([]core.Doc, error) {
	if len(docs) < 2 || (aggregateTarget.OrderBy != nil && len(aggregateTarget.OrderBy.Conditions) > 0) {
		return docs, nil
	}

	ordered := make([]aggregateDocOrder, len(docs))
	alreadyOrdered := true
	seenMissing := false
	var lastShortID uint64
	for index, doc := range docs {
		ordered[index].index = index
		if len(doc.Fields) <= core.DocIDFieldIndex {
			seenMissing = true
			continue
		}
		docID, hasDocID := doc.Fields[core.DocIDFieldIndex].(string)
		if !hasDocID || docID == "" {
			seenMissing = true
			continue
		}
		docRef, found, err := id.GetDocRef(p.ctx, docID)
		if err != nil {
			return nil, err
		}
		ordered[index].mapped = found
		if !found {
			seenMissing = true
			continue
		}
		ordered[index].shortID = docRef.DocShortID
		if seenMissing || (index > 0 && ordered[index-1].mapped && docRef.DocShortID < lastShortID) {
			alreadyOrdered = false
		}
		lastShortID = docRef.DocShortID
	}
	if alreadyOrdered {
		return docs, nil
	}

	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].mapped != ordered[j].mapped {
			return ordered[i].mapped
		}
		return ordered[i].mapped && ordered[i].shortID < ordered[j].shortID
	})
	result := make([]core.Doc, len(ordered))
	for index := range ordered {
		result[index] = docs[ordered[index].index]
	}
	return result, nil
}

func (p *Planner) extremeNumericSource(
	doc core.Doc,
	parent *mapper.Select,
	target *mapper.AggregateTarget,
) (semantics.NumericSource, bool, error) {
	source := semantics.NumericSource{Accumulator: semantics.AccumulatorFloat64}
	switch value := doc.Fields[target.Index].(type) {
	case float64, float32, int64, int:
		source.Values = singleValue(value)
		source.IntegerViaFloat64 = true
	case []core.Doc:
		source.Values = p.docValues(value, target, target.ChildTarget.Index)
	case []int64:
		source.Values = itemValues(value, target, lessN[int64])
	case []immutable.Option[int64]:
		source.Values = itemValues(value, target, lessO[int64])
	case []float64:
		source.Values = itemValues(value, target, lessN[float64])
	case []immutable.Option[float64]:
		source.Values = itemValues(value, target, lessO[float64])
	default:
		return source, false, nil
	}

	isFloat, err := p.isValueFloat(parent, target)
	if err != nil {
		return source, false, err
	}
	if isFloat {
		source.Result = semantics.ResultFloat64
	}
	return source, true, nil
}
