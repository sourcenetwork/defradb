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
	"fmt"
	"strings"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/request"
	"github.com/sourcenetwork/defradb/internal/connor"
	"github.com/sourcenetwork/defradb/internal/core"
)

type compiledFilter map[connor.FilterKey]any

type filterProperty struct {
	index int
}

func (k *filterProperty) PropertyAndOperator(data any, defaultOp string) (connor.KeyResult, error) {
	if data == nil {
		return connor.KeyResult{Operator: defaultOp}, nil
	}
	document, ok := data.(core.Doc)
	if !ok || k.index < 0 || k.index >= len(document.Fields) {
		return connor.KeyResult{Operator: defaultOp}, fmt.Errorf("filter property index %d is unavailable", k.index)
	}
	return connor.KeyResult{Data: document.Fields[k.index], Operator: defaultOp}, nil
}

func (k *filterProperty) Equal(other connor.FilterKey) bool {
	otherKey, ok := other.(*filterProperty)
	return ok && *k == *otherKey
}

type filterOperator struct {
	operation string
}

func (k *filterOperator) PropertyAndOperator(data any, _ string) (connor.KeyResult, error) {
	return connor.KeyResult{Data: data, Operator: k.operation}, nil
}

func (k *filterOperator) Equal(other connor.FilterKey) bool {
	otherKey, ok := other.(*filterOperator)
	return ok && *k == *otherKey
}

type filterObjectProperty struct {
	name string
}

func (k *filterObjectProperty) PropertyAndOperator(data any, defaultOp string) (connor.KeyResult, error) {
	if data == nil {
		return connor.KeyResult{Operator: defaultOp}, nil
	}
	if jsonValue, ok := data.(client.JSON); ok {
		data = jsonValue.Unwrap()
	}
	object, ok := data.(map[string]any)
	if !ok {
		return connor.KeyResult{Operator: defaultOp}, fmt.Errorf("field or alias not found. Name: %s", k.name)
	}
	value, exists := object[k.name]
	return connor.KeyResult{Data: value, MissProp: !exists, Operator: defaultOp}, nil
}

func (k *filterObjectProperty) Equal(other connor.FilterKey) bool {
	otherKey, ok := other.(*filterObjectProperty)
	return ok && *k == *otherKey
}

func compileRequestFilter(
	filter request.Filter,
	indexes map[string]int,
	aliases map[string]string,
) compiledFilter {
	if len(filter.Conditions) == 0 {
		return nil
	}
	return compileFilterMap(filter.Conditions, indexes, aliases)
}

func compileFilterMap(
	conditions map[string]any,
	indexes map[string]int,
	aliases map[string]string,
) compiledFilter {
	if conditions == nil {
		return nil
	}
	compiled := make(compiledFilter, len(conditions))
	for name, clause := range conditions {
		key, value := compileFilterKeyValue(name, clause, indexes, aliases)
		compiled[key] = value
	}
	return compiled
}

func compileFilterKeyValue(
	name string,
	clause any,
	indexes map[string]int,
	aliases map[string]string,
) (connor.FilterKey, any) {
	var key connor.FilterKey
	if index, ok := resolveFilterIndex(name, indexes, aliases); ok {
		key = &filterProperty{index: index}
	} else if strings.HasPrefix(name, "_") {
		key = &filterOperator{operation: name}
		if connor.IsOpSimple(name) {
			return key, clause
		}
	} else {
		key = &filterObjectProperty{name: name}
	}

	switch typedClause := clause.(type) {
	case []any:
		result := make([]any, len(typedClause))
		for i, item := range typedClause {
			if itemMap, ok := item.(map[string]any); ok {
				result[i] = map[connor.FilterKey]any(compileFilterMap(itemMap, indexes, aliases))
			} else {
				result[i] = item
			}
		}
		return key, result
	case map[string]any:
		innerIndexes, innerAliases := indexes, aliases
		if _, ok := key.(*filterOperator); !ok {
			innerIndexes, innerAliases = nil, nil
		}
		return key, map[connor.FilterKey]any(compileFilterMap(typedClause, innerIndexes, innerAliases))
	default:
		return key, typedClause
	}
}

func resolveFilterIndex(name string, indexes map[string]int, aliases map[string]string) (int, bool) {
	if index, ok := indexes[name]; ok {
		return index, true
	}
	if fieldName, ok := aliases[name]; ok {
		index, exists := indexes[fieldName]
		return index, exists
	}
	return 0, false
}

func (f compiledFilter) Match(document core.Doc) (bool, error) {
	if f == nil {
		return true, nil
	}
	return connor.Match(map[connor.FilterKey]any(f), document)
}
