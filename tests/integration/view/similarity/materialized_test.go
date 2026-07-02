// Copyright 2026 Democratized Data Foundation
//
// This file is part of the DefraDB test suite.
//
// The DefraDB test suite is licensed under either:
//
//   (1) GNU Affero General Public License v3
//   (2) Business Source License 1.1
//
// See tests/LICENSE for details.

package similarity

import (
	"testing"

	"github.com/sourcenetwork/immutable"

	"github.com/sourcenetwork/defradb/tests/action"
	testUtils "github.com/sourcenetwork/defradb/tests/integration"
)

// The creation-time refresh executes the in-memory view query, which still carries the
// Similarity typing, so the cached results are correct. Any later RefreshViews re-reads
// the stored (serialized) query and panics - see the skipped tests in this package.
func TestView_SimilarityMaterialized_CreationTimeRefreshComputesSimilarity(t *testing.T) {
	test := testUtils.TestCase{
		SupportedViewTypes: immutable.Some([]testUtils.ViewType{
			testUtils.MaterializedViewType,
		}),
		Actions: []any{
			&action.AddCollection{
				SDL: `
					type User {
						name: String
						pointsList: [Int!]
					}
				`,
			},
			&action.AddDoc{
				DocMap: map[string]any{
					"name":       "John",
					"pointsList": []int64{2, 4, 1},
				},
			},
			&action.AddView{
				Query: `
					User {
						name
						sim: SIMILARITY(pointsList: {vector: [1, 2, 0]})
					}
				`,
				SDL: `
					type UserView {
						name: String
						sim: Float
					}
				`,
			},
			&action.Request{
				// The test framework's auto-refresh (and any explicit RefreshViews) panics
				// for view queries containing SIMILARITY, so only the refresh performed on
				// view creation is exercised here.
				DoNotRefreshViews: true,
				Request: `
					query {
						UserView {
							name
							sim
						}
					}
				`,
				Results: map[string]any{
					"UserView": []map[string]any{
						{
							"name": "John",
							"sim":  float64(10),
						},
					},
				},
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}
