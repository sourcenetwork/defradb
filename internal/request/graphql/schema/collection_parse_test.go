// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package schema

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseSDL_WithNestedListField_ReturnsError(t *testing.T) {
	schemaManager, err := NewSchemaManager(false)
	require.NoError(t, err)

	_, err = schemaManager.ParseSDL(`
		type User {
			name: [[String]]
		}
	`)
	require.ErrorContains(t, err, errNestedListTypeNotSupported)
	require.ErrorContains(t, err, "User")
	require.ErrorContains(t, err, "name")
}

func TestParseSDL_MaterializedIncremental(t *testing.T) {
	testCases := []struct {
		name                  string
		directives            string
		expectedMaterialized  bool
		expectedIsIncremental bool
	}{
		{
			name:                 "no directive defaults",
			expectedMaterialized: true,
		},
		{
			name:                 "directive defaults",
			directives:           "@materialized",
			expectedMaterialized: true,
		},
		{
			name:                  "single incremental true",
			directives:            "@materialized(incremental: true)",
			expectedMaterialized:  true,
			expectedIsIncremental: true,
		},
		{
			name:                  "materialized then incremental",
			directives:            "@materialized(if: true) @materialized(incremental: true)",
			expectedMaterialized:  true,
			expectedIsIncremental: true,
		},
		{
			name:                  "incremental then materialized",
			directives:            "@materialized(incremental: true) @materialized(if: true)",
			expectedMaterialized:  true,
			expectedIsIncremental: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			schemaManager, err := NewSchemaManager(false)
			require.NoError(t, err)

			collections, err := schemaManager.ParseSDL("type User " + testCase.directives + " { name: String }")
			require.NoError(t, err)
			require.Len(t, collections, 1)
			require.Equal(t, testCase.expectedMaterialized, collections[0].Definition.IsMaterialized)
			require.Equal(t, testCase.expectedIsIncremental, collections[0].Definition.IsIncremental)
		})
	}
}
