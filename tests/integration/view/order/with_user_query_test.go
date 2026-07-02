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

package order

import (
	"testing"

	"github.com/sourcenetwork/defradb/tests/action"
	testUtils "github.com/sourcenetwork/defradb/tests/integration"
)

func TestView_OrderWithLimitAndUserFilter(t *testing.T) {
	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{
				SDL: `
					type User {
						name: String
						age: Int
					}
				`,
			},
			&action.AddView{
				Query: `
					User(order: {age: ASC}, limit: 3) {
						name
						age
					}
				`,
				SDL: `
					type UserView @materialized(if: false) {
						name: String
						age: Int
					}
				`,
			},
			&action.AddDoc{
				Doc: `{
					"name": "John",
					"age": 21
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"name": "Bob",
					"age": 32
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"name": "Carlo",
					"age": 55
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"name": "Alice",
					"age": 19
				}`,
			},
			&action.Request{
				// The view definition limits results to the youngest three users (Alice, John, Bob),
				// the user-level filter then applies over those view results only.
				Request: `query {
							UserView(filter: {age: {_gt: 20}}) {
								name
								age
							}
						}`,
				Results: map[string]any{
					"UserView": []map[string]any{
						{
							"name": "John",
							"age":  int64(21),
						},
						{
							"name": "Bob",
							"age":  int64(32),
						},
					},
				},
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_OrderWithUserLevelOrder(t *testing.T) {
	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{
				SDL: `
					type User {
						name: String
						age: Int
					}
				`,
			},
			&action.AddView{
				Query: `
					User(order: {age: ASC}) {
						name
						age
					}
				`,
				SDL: `
					type UserView @materialized(if: false) {
						name: String
						age: Int
					}
				`,
			},
			&action.AddDoc{
				Doc: `{
					"name": "John",
					"age": 21
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"name": "Bob",
					"age": 32
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"name": "Carlo",
					"age": 55
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"name": "Alice",
					"age": 19
				}`,
			},
			&action.Request{
				// The user-level order overrides the view's definitional (age ASC) ordering
				// of the results returned to the user.
				Request: `query {
							UserView(order: {name: DESC}) {
								name
								age
							}
						}`,
				Results: map[string]any{
					"UserView": []map[string]any{
						{
							"name": "John",
							"age":  int64(21),
						},
						{
							"name": "Carlo",
							"age":  int64(55),
						},
						{
							"name": "Bob",
							"age":  int64(32),
						},
						{
							"name": "Alice",
							"age":  int64(19),
						},
					},
				},
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_OrderWithUserLevelLimit(t *testing.T) {
	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{
				SDL: `
					type User {
						name: String
						age: Int
					}
				`,
			},
			&action.AddView{
				Query: `
					User(order: {age: DESC}) {
						name
						age
					}
				`,
				SDL: `
					type UserView @materialized(if: false) {
						name: String
						age: Int
					}
				`,
			},
			&action.AddDoc{
				Doc: `{
					"name": "John",
					"age": 21
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"name": "Bob",
					"age": 32
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"name": "Carlo",
					"age": 55
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"name": "Alice",
					"age": 19
				}`,
			},
			&action.Request{
				// The user-level limit applies over the view results, which are already
				// ordered by the view definition (age DESC).
				Request: `query {
							UserView(limit: 2) {
								name
								age
							}
						}`,
				Results: map[string]any{
					"UserView": []map[string]any{
						{
							"name": "Carlo",
							"age":  int64(55),
						},
						{
							"name": "Bob",
							"age":  int64(32),
						},
					},
				},
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}
