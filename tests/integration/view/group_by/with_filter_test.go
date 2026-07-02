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

func TestView_GroupByWithFilterOnSource(t *testing.T) {
	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{
				SDL: userCollectionGQLSchema,
			},
			&action.AddView{
				Query: `
					Users(groupBy: [Name], filter: {Age: {_gt: 26}}) {
						Name
					}
				`,
				SDL: `
					type UsersView @materialized(if: false) {
						Name: String
					}
				`,
			},
			&action.AddDoc{
				Doc: `{
					"Name": "John",
					"Age": 25
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"Name": "John",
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
								Name
							}
						}`,
				Results: map[string]any{
					"UsersView": []map[string]any{
						{
							"Name": "Carlo",
						},
						{
							"Name": "John",
						},
					},
				},
				NonOrderedResults: true,
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_GroupByWithFilterOnSourceAndGroupMembers(t *testing.T) {
	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{
				SDL: userCollectionGQLSchema,
			},
			&action.AddView{
				Query: `
					Users(groupBy: [Name], filter: {Age: {_gt: 26}}) {
						Name
						members: GROUP {
							Age
						}
					}
				`,
				SDL: `
					type UsersView @materialized(if: false) {
						Name: String
						members: [UsersGroupView]
					}
					interface UsersGroupView {
						Age: Int
					}
				`,
			},
			&action.AddDoc{
				Doc: `{
					"Name": "John",
					"Age": 25
				}`,
			},
			&action.AddDoc{
				Doc: `{
					"Name": "John",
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
								Name
								members {
									Age
								}
							}
						}`,
				Results: map[string]any{
					"UsersView": []map[string]any{
						{
							"Name": "Carlo",
							"members": []map[string]any{
								{
									"Age": int64(55),
								},
							},
						},
						{
							"Name": "John",
							"members": []map[string]any{
								{
									"Age": int64(32),
								},
							},
						},
					},
				},
				NonOrderedResults: true,
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}
