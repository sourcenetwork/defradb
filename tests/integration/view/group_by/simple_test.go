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

package group_by

import (
	"testing"

	"github.com/sourcenetwork/defradb/tests/action"
	testUtils "github.com/sourcenetwork/defradb/tests/integration"
)

// userCollectionGQLSchema matches the schema used by the non-view groupBy tests in
// tests/integration/query/simple, allowing the seed documents and expected values
// proven there to be reused as the oracle for these view tests.
var userCollectionGQLSchema = (`
	type Users {
		Name: String
		Email: String
		Age: Int
		HeightM: Float
		Verified: Boolean
		CreatedAt: DateTime
	}
`)

func TestView_GroupBy(t *testing.T) {
	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{
				SDL: userCollectionGQLSchema,
			},
			&action.AddView{
				Query: `
					Users(groupBy: [Age]) {
						Age
					}
				`,
				SDL: `
					type UsersView @materialized(if: false) {
						Age: Int
					}
				`,
			},
			&action.AddDoc{
				Doc: `{
					"Name": "John",
					"Age": 32
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"Name": "Bob",
					"Age": 32
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"Name": "Carlo",
					"Age": 55
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"Name": "Alice",
					"Age": 19
				}`,
			},
			&action.Request{
				Request: `query {
							UsersView {
								Age
							}
						}`,
				Results: map[string]any{
					"UsersView": []map[string]any{
						{
							"Age": int64(32),
						},
						{
							"Age": int64(55),
						},
						{
							"Age": int64(19),
						},
					},
				},
				NonOrderedResults: true,
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_GroupByMultipleFields(t *testing.T) {
	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{
				SDL: userCollectionGQLSchema,
			},
			&action.AddView{
				Query: `
					Users(groupBy: [Name, Verified]) {
						Name
						Verified
					}
				`,
				SDL: `
					type UsersView @materialized(if: false) {
						Name: String
						Verified: Boolean
					}
				`,
			},
			&action.AddDoc{
				Doc: `{
					"Name": "John",
					"Age": 25,
					"Verified": true
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"Name": "John",
					"Age": 32,
					"Verified": true
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"Name": "John",
					"Age": 34,
					"Verified": false
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"Name": "Carlo",
					"Age": 55,
					"Verified": true
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"Name": "Alice",
					"Age": 19,
					"Verified": false
				}`,
			},
			&action.Request{
				Request: `query {
							UsersView {
								Name
								Verified
							}
						}`,
				Results: map[string]any{
					"UsersView": []map[string]any{
						{
							"Name":     "John",
							"Verified": true,
						},
						{
							"Name":     "John",
							"Verified": false,
						},
						{
							"Name":     "Carlo",
							"Verified": true,
						},
						{
							"Name":     "Alice",
							"Verified": false,
						},
					},
				},
				NonOrderedResults: true,
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}
