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

func TestView_OrderIntFieldAscending(t *testing.T) {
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
				Request: `query {
							UserView {
								name
								age
							}
						}`,
				Results: map[string]any{
					"UserView": []map[string]any{
						{
							"name": "Alice",
							"age":  int64(19),
						},
						{
							"name": "John",
							"age":  int64(21),
						},
						{
							"name": "Bob",
							"age":  int64(32),
						},
						{
							"name": "Carlo",
							"age":  int64(55),
						},
					},
				},
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_OrderIntFieldDescending(t *testing.T) {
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
				Request: `query {
							UserView {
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
						{
							"name": "John",
							"age":  int64(21),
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

func TestView_OrderStringFieldAscending(t *testing.T) {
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
					User(order: {name: ASC}) {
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
				Request: `query {
							UserView {
								name
								age
							}
						}`,
				Results: map[string]any{
					"UserView": []map[string]any{
						{
							"name": "Alice",
							"age":  int64(19),
						},
						{
							"name": "Bob",
							"age":  int64(32),
						},
						{
							"name": "Carlo",
							"age":  int64(55),
						},
						{
							"name": "John",
							"age":  int64(21),
						},
					},
				},
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_OrderMultipleFieldsSecondarySortKey(t *testing.T) {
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
					User(order: [{name: ASC}, {age: DESC}]) {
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
					"name": "Alice",
					"age": 38
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"name": "Alice",
					"age": 22
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"name": "Bob",
					"age": 30
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"name": "Alice",
					"age": 24
				}`,
			},
			&action.Request{
				Request: `query {
							UserView {
								name
								age
							}
						}`,
				Results: map[string]any{
					"UserView": []map[string]any{
						{
							"name": "Alice",
							"age":  int64(38),
						},
						{
							"name": "Alice",
							"age":  int64(24),
						},
						{
							"name": "Alice",
							"age":  int64(22),
						},
						{
							"name": "Bob",
							"age":  int64(30),
						},
					},
				},
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}
