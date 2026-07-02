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

// Restricted to cacheless: under materialized views this panics with
// `index out of range [6] with length 6` in core.expandViewItem (internal/core/view_item.go:82)
// when the user-level SIMILARITY targets a view's array field, which is also adjacent to the
// materialized array-handling issue https://github.com/sourcenetwork/defradb/issues/3428.
func TestView_SimilarityAtUserLevelOverViewArrayField(t *testing.T) {
	test := testUtils.TestCase{
		SupportedViewTypes: immutable.Some([]testUtils.ViewType{
			testUtils.CachelessViewType,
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
			&action.AddView{
				Query: `
					User {
						name
						pointsList
					}
				`,
				SDL: `
					type UserView @materialized(if: false) {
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
			&action.AddDoc{
				DocMap: map[string]any{
					"name":       "Bob",
					"pointsList": []int64{1, 1, 1},
				},
			},
			&action.Request{
				Request: `
					query {
						UserView {
							name
							sim: SIMILARITY(pointsList: {vector: [1, 2, 0]})
						}
					}
				`,
				Results: map[string]any{
					"UserView": []map[string]any{
						{
							"name": "John",
							"sim":  float64(10),
						},
						{
							"name": "Bob",
							"sim":  float64(3),
						},
					},
				},
				NonOrderedResults: true,
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}
