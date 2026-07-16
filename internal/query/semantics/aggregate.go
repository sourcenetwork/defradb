// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

// Package semantics contains query behavior shared by query executors.
package semantics

import (
	"math/big"
	"reflect"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/immutable"
)

// Values streams aggregate contributions without materializing them as []any.
type Values func(yield func(any) bool) error

func stream(values Values, yield func(any) bool) error {
	if values == nil {
		return nil
	}
	return values(yield)
}

// AccumulatorKind controls the rounding used while summing a source.
type AccumulatorKind uint8

const (
	AccumulatorFloat64 AccumulatorKind = iota
	AccumulatorFloat32
)

// ResultKind controls the dynamic type returned by a numeric fold.
type ResultKind uint8

const (
	ResultInt64 ResultKind = iota
	ResultFloat64
)

// NumericSource describes one independently rounded stream of numeric contributions.
type NumericSource struct {
	Values      Values
	Accumulator AccumulatorKind
	Result      ResultKind

	// IntegerViaFloat64 preserves the scalar MIN/MAX conversion path, which historically
	// converted integers to float64 before comparing them.
	IntegerViaFloat64 bool
}

// CountValue returns the contribution count of a scalar or collection value.
func CountValue(value any) int {
	if value == nil {
		return 0
	}

	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Array, reflect.Chan, reflect.Map, reflect.Slice, reflect.String:
		return v.Len()
	case reflect.Int, reflect.Int64, reflect.Uint64, reflect.Float32, reflect.Float64, reflect.Bool:
		return 1
	default:
		return 0
	}
}

// CountDocs counts visible documents.
func CountDocs(docs []core.Doc) int {
	count := 0
	for _, doc := range docs {
		if !doc.Hidden {
			count++
		}
	}
	return count
}

// Count counts streamed contributions.
func Count(values Values) (int, error) {
	count := 0
	err := stream(values, func(any) bool {
		count++
		return true
	})
	return count, err
}

// Sum folds numeric sources, preserving per-source float32 rounding.
func Sum(sources ...NumericSource) (any, error) {
	resultKind := ResultInt64
	total := float64(0)
	for _, source := range sources {
		if source.Result == ResultFloat64 {
			resultKind = ResultFloat64
		}

		if source.Accumulator == AccumulatorFloat32 {
			subtotal := float32(0)
			err := stream(source.Values, func(value any) bool {
				if number, ok := numberAsFloat64(value); ok {
					subtotal += float32(number)
				}
				return true
			})
			if err != nil {
				return nil, err
			}
			total += float64(subtotal)
			continue
		}
		subtotal := float64(0)
		err := stream(source.Values, func(value any) bool {
			if number, ok := numberAsFloat64(value); ok {
				subtotal += number
			}
			return true
		})
		if err != nil {
			return nil, err
		}
		total += subtotal
	}

	if resultKind == ResultFloat64 {
		return total, nil
	}
	return int64(total), nil
}

// Average divides sum by count. Empty reports the existing zero-valued fast paths.
func Average(sum any, count any) (value float64, empty bool, err error) {
	if count == nil {
		return float64(0), true, nil
	}

	var divisor float64
	switch typedCount := count.(type) {
	case int:
		divisor = float64(typedCount)
	case int64:
		divisor = float64(typedCount)
	case float64:
		divisor = typedCount
	default:
		return 0, false, client.NewErrUnexpectedType[float64]("count", count)
	}
	if divisor == 0 {
		return float64(0), true, nil
	}
	if sum == nil {
		return float64(0), true, nil
	}

	switch typedSum := sum.(type) {
	case float64:
		return typedSum / divisor, false, nil
	case int64:
		return float64(typedSum) / divisor, false, nil
	case int:
		return float64(typedSum) / divisor, false, nil
	default:
		return 0, false, client.NewErrUnhandledType("sum", sum)
	}
}

// Min returns the least supported contribution, or nil for an empty stream.
func Min(sources ...NumericSource) (any, error) {
	return extreme(false, sources)
}

// Max returns the greatest supported contribution, or nil for an empty stream.
func Max(sources ...NumericSource) (any, error) {
	return extreme(true, sources)
}

func extreme(wantMax bool, sources []NumericSource) (any, error) {
	var result *big.Float
	resultKind := ResultInt64
	for _, source := range sources {
		var sourceResult *big.Float
		err := stream(source.Values, func(value any) bool {
			number, ok := numberAsBigFloat(value, source.IntegerViaFloat64)
			if !ok {
				return true
			}
			if sourceResult == nil || (wantMax && number.Cmp(sourceResult) > 0) ||
				(!wantMax && number.Cmp(sourceResult) < 0) {
				sourceResult = number
			}
			return true
		})
		if err != nil {
			return nil, err
		}
		if sourceResult == nil || (result != nil && ((wantMax && sourceResult.Cmp(result) <= 0) ||
			(!wantMax && sourceResult.Cmp(result) >= 0))) {
			continue
		}
		result = sourceResult
		resultKind = source.Result
	}

	if result == nil {
		return nil, nil
	}
	if resultKind == ResultFloat64 {
		value, _ := result.Float64()
		return value, nil
	}
	value, _ := result.Int64()
	return value, nil
}

func numberAsFloat64(value any) (float64, bool) {
	switch typedValue := value.(type) {
	case int:
		return float64(typedValue), true
	case int64:
		return float64(typedValue), true
	case uint64:
		return float64(typedValue), true
	case float32:
		return float64(typedValue), true
	case float64:
		return typedValue, true
	case immutable.Option[int64]:
		if typedValue.HasValue() {
			return float64(typedValue.Value()), true
		}
	case immutable.Option[float32]:
		if typedValue.HasValue() {
			return float64(typedValue.Value()), true
		}
	case immutable.Option[float64]:
		if typedValue.HasValue() {
			return typedValue.Value(), true
		}
	}
	return 0, false
}

func numberAsBigFloat(value any, integerViaFloat64 bool) (*big.Float, bool) {
	switch typedValue := value.(type) {
	case int:
		if integerViaFloat64 {
			return big.NewFloat(float64(typedValue)), true
		}
		return new(big.Float).SetInt64(int64(typedValue)), true
	case int64:
		if integerViaFloat64 {
			return big.NewFloat(float64(typedValue)), true
		}
		return new(big.Float).SetInt64(typedValue), true
	case uint64:
		if integerViaFloat64 {
			return big.NewFloat(float64(typedValue)), true
		}
		return new(big.Float).SetUint64(typedValue), true
	case float32:
		return new(big.Float).SetFloat64(float64(typedValue)), true
	case float64:
		return big.NewFloat(typedValue), true
	case immutable.Option[int64]:
		if typedValue.HasValue() {
			return numberAsBigFloat(typedValue.Value(), integerViaFloat64)
		}
	case immutable.Option[float32]:
		if typedValue.HasValue() {
			return numberAsBigFloat(typedValue.Value(), integerViaFloat64)
		}
	case immutable.Option[float64]:
		if typedValue.HasValue() {
			return numberAsBigFloat(typedValue.Value(), integerViaFloat64)
		}
	}
	return nil, false
}
