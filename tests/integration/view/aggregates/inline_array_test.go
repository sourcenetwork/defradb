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

package aggregates

import (
	"testing"

	"github.com/sourcenetwork/defradb/tests/action"
	testUtils "github.com/sourcenetwork/defradb/tests/integration"
)

func TestView_AggregateCountAndSumOverInlineArray(t *testing.T) {
	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{
				SDL: `
					type User {
						name: String
						favouriteNumbers: [Int!]
					}
				`,
			},
			&action.AddView{
				Query: `
					User {
						name
						numbersCount: COUNT(favouriteNumbers: {})
						numbersSum: SUM(favouriteNumbers: {})
					}
				`,
				SDL: `
					type UserView @materialized(if: false) {
						name: String
						numbersCount: Int
						numbersSum: Int
					}
				`,
			},
			&action.AddDoc{
				Doc: `{
					"name": "John",
					"favouriteNumbers": [1, 2, 3]
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"name": "Fred",
					"favouriteNumbers": [10, -2]
				}`,
			},
			&action.Request{
				Request: `query {
							UserView {
								name
								numbersCount
								numbersSum
							}
						}`,
				Results: map[string]any{
					"UserView": []map[string]any{
						{
							"name":         "John",
							"numbersCount": 3,
							"numbersSum":   int64(6),
						},
						{
							"name":         "Fred",
							"numbersCount": 2,
							"numbersSum":   int64(8),
						},
					},
				},
				NonOrderedResults: true,
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_AggregateCountOverInlineArrayWithFilter(t *testing.T) {
	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{
				SDL: `
					type User {
						name: String
						favouriteNumbers: [Int!]
					}
				`,
			},
			&action.AddView{
				Query: `
					User {
						name
						positiveCount: COUNT(favouriteNumbers: {filter: {_gt: 0}})
					}
				`,
				SDL: `
					type UserView @materialized(if: false) {
						name: String
						positiveCount: Int
					}
				`,
			},
			&action.AddDoc{
				Doc: `{
					"name": "John",
					"favouriteNumbers": [-1, 2, 1, 0]
				}`,
			},
			&action.Request{
				Request: `query {
							UserView {
								name
								positiveCount
							}
						}`,
				Results: map[string]any{
					"UserView": []map[string]any{
						{
							"name":          "John",
							"positiveCount": 2,
						},
					},
				},
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}
