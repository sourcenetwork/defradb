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

	"github.com/sourcenetwork/defradb/tests/action"
	testUtils "github.com/sourcenetwork/defradb/tests/integration"
)

func TestView_SimilarityWithViewFilterOnRegularField(t *testing.T) {
	t.Skip("SIMILARITY in view query panics on both view types: Similarity lost in stored-query deserialization")

	test := testUtils.TestCase{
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
					User(filter: {name: {_ne: "Bob"}}) {
						name
						sim: SIMILARITY(pointsList: {vector: [1, 2, 0]})
					}
				`,
				SDL: `
					type UserView @materialized(if: false) {
						name: String
						sim: Float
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
			&action.AddDoc{
				DocMap: map[string]any{
					"name":       "Alice",
					"pointsList": []int64{4, 5, 3},
				},
			},
			&action.Request{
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
						{
							"name": "Alice",
							"sim":  float64(14),
						},
					},
				},
				NonOrderedResults: true,
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_SimilarityWithViewFilterOnSimilarityAlias(t *testing.T) {
	t.Skip("SIMILARITY in view query panics on both view types: Similarity lost in stored-query deserialization")

	test := testUtils.TestCase{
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
					User(filter: {_alias: {sim: {_lt: 11}}}) {
						name
						sim: SIMILARITY(pointsList: {vector: [1, 2, 0]})
					}
				`,
				SDL: `
					type UserView @materialized(if: false) {
						name: String
						sim: Float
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
			&action.AddDoc{
				DocMap: map[string]any{
					"name":       "Alice",
					"pointsList": []int64{4, 5, 3},
				},
			},
			&action.Request{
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

func TestView_SimilarityWithUserFilterOnViewSimilarityField(t *testing.T) {
	t.Skip("SIMILARITY in view query panics on both view types: Similarity lost in stored-query deserialization")

	test := testUtils.TestCase{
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
						sim: SIMILARITY(pointsList: {vector: [1, 2, 0]})
					}
				`,
				SDL: `
					type UserView @materialized(if: false) {
						name: String
						sim: Float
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
			&action.AddDoc{
				DocMap: map[string]any{
					"name":       "Alice",
					"pointsList": []int64{4, 5, 3},
				},
			},
			&action.Request{
				Request: `
					query {
						UserView(filter: {sim: {_gt: 5}}) {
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
						{
							"name": "Alice",
							"sim":  float64(14),
						},
					},
				},
				NonOrderedResults: true,
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}
