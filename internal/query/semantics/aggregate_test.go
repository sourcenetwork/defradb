// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package semantics

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/immutable"
)

func values(items ...any) Values {
	return func(yield func(any) bool) error {
		for _, item := range items {
			if !yield(item) {
				break
			}
		}
		return nil
	}
}

func TestCountSemantics(t *testing.T) {
	require.Equal(t, 0, CountValue(nil))
	require.Equal(t, 0, CountValue(struct{}{}))
	require.Equal(t, 1, CountValue(int64(7)))
	require.Equal(t, 3, CountValue("abc"))
	require.Equal(t, 2, CountValue([]float64{1, 2}))
	require.Equal(t, 2, CountDocs([]core.Doc{{}, {Hidden: true}, {}}))

	count, err := Count(values(nil, immutable.None[int64](), int64(1)))
	require.NoError(t, err)
	require.Equal(t, 3, count)
	count, err = Count(values())
	require.NoError(t, err)
	require.Equal(t, 0, count)
	count, err = Count(nil)
	require.NoError(t, err)
	require.Equal(t, 0, count)
}

func TestSumPreservesAccumulatorAndResultKinds(t *testing.T) {
	fixture := values(float32(16_777_216), float32(1), float32(-16_777_216))
	float32Result, err := Sum(NumericSource{
		Values: fixture, Accumulator: AccumulatorFloat32, Result: ResultFloat64,
	})
	require.NoError(t, err)
	require.IsType(t, float64(0), float32Result)
	require.Equal(t, float64(0), float32Result)

	float64Result, err := Sum(NumericSource{
		Values: fixture, Accumulator: AccumulatorFloat64, Result: ResultFloat64,
	})
	require.NoError(t, err)
	require.Equal(t, float64(1), float64Result)

	integerResult, err := Sum(NumericSource{
		Values: values(
			int64(4), nil, immutable.None[int64](), immutable.Some(int64(5)), "unsupported",
		),
		Accumulator: AccumulatorFloat64,
		Result:      ResultInt64,
	})
	require.NoError(t, err)
	require.IsType(t, int64(0), integerResult)
	require.Equal(t, int64(9), integerResult)

	emptyInteger, err := Sum()
	require.NoError(t, err)
	require.Equal(t, int64(0), emptyInteger)
	emptyFloat, err := Sum(NumericSource{Values: values(), Result: ResultFloat64})
	require.NoError(t, err)
	require.IsType(t, float64(0), emptyFloat)
	require.Equal(t, float64(0), emptyFloat)
	emptyFloat, err = Sum(NumericSource{Result: ResultFloat64})
	require.NoError(t, err)
	require.Equal(t, float64(0), emptyFloat)
}

func TestSumKeepsSourceSubtotals(t *testing.T) {
	result, err := Sum(
		NumericSource{Values: values(1e16), Result: ResultFloat64},
		NumericSource{Values: values(-1e16, 1), Result: ResultFloat64},
	)
	require.NoError(t, err)
	// Each source is subtotaled before it is added to the aggregate total.
	require.Equal(t, float64(0), result)
}

func TestAverageSemantics(t *testing.T) {
	result, empty, err := Average(int64(9), 2)
	require.NoError(t, err)
	require.False(t, empty)
	require.Equal(t, float64(4.5), result)

	for _, test := range []struct {
		sum   any
		count any
	}{
		{int64(9), nil},
		{int64(9), 0},
		{nil, 2},
	} {
		result, empty, err = Average(test.sum, test.count)
		require.NoError(t, err)
		require.True(t, empty)
		require.Equal(t, float64(0), result)
	}

	_, _, err = Average(int64(1), float32(1))
	require.EqualError(t, err, client.NewErrUnexpectedType[float64]("count", float32(1)).Error())
	_, _, err = Average(float32(1), 1)
	require.EqualError(t, err, client.NewErrUnhandledType("sum", float32(1)).Error())
}

func TestMinMaxSemantics(t *testing.T) {
	minimum, err := Min(
		NumericSource{Values: values(nil, immutable.None[int64](), "unsupported")},
		NumericSource{Values: values(int64(7), int64(-2)), Result: ResultInt64},
	)
	require.NoError(t, err)
	require.IsType(t, int64(0), minimum)
	require.Equal(t, int64(-2), minimum)

	maximum, err := Max(NumericSource{
		Values: values(float64(1.5), float64(2.5)), Result: ResultFloat64,
	})
	require.NoError(t, err)
	require.IsType(t, float64(0), maximum)
	require.Equal(t, float64(2.5), maximum)

	empty, err := Min(NumericSource{Values: values(nil, immutable.None[float64]())})
	require.NoError(t, err)
	require.Nil(t, empty)
	empty, err = Min(NumericSource{})
	require.NoError(t, err)
	require.Nil(t, empty)
	empty, err = Max(NumericSource{})
	require.NoError(t, err)
	require.Nil(t, empty)
}

func TestMinMaxPreserveScalarIntegerConversion(t *testing.T) {
	const beyondExactFloat64 = int64(9_007_199_254_740_993)

	scalar, err := Max(NumericSource{
		Values:            values(beyondExactFloat64),
		Result:            ResultInt64,
		IntegerViaFloat64: true,
	})
	require.NoError(t, err)
	require.Equal(t, int64(9_007_199_254_740_992), scalar)

	documentDerived, err := Max(NumericSource{
		Values: values(beyondExactFloat64), Result: ResultInt64,
	})
	require.NoError(t, err)
	require.Equal(t, beyondExactFloat64, documentDerived)
}

func TestFoldPropagatesStreamErrors(t *testing.T) {
	expected := errors.New("stream failed")
	failing := func(func(any) bool) error { return expected }

	_, err := Sum(NumericSource{Values: failing})
	require.ErrorIs(t, err, expected)
	_, err = Min(NumericSource{Values: failing})
	require.ErrorIs(t, err, expected)
	_, err = Max(NumericSource{Values: failing})
	require.ErrorIs(t, err, expected)
	_, err = Count(failing)
	require.ErrorIs(t, err, expected)
}
