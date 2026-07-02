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

func TestView_GroupByWithCountAndGroupMembers(t *testing.T) {
	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{
				SDL: userCollectionGQLSchema,
			},
			&action.AddView{
				Query: `
					Users(groupBy: [Age]) {
						Age
						memberCount: COUNT(GROUP: {})
						members: GROUP {
							Name
						}
					}
				`,
				SDL: `
					type UsersView @materialized(if: false) {
						Age: Int
						memberCount: Int
						members: [UsersGroupView]
					}
					interface UsersGroupView {
						Name: String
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
					"Name": "Alice",
					"Age": 19
				}`,
			},
			&action.Request{
				Request: `query {
							UsersView {
								Age
								memberCount
								members {
									Name
								}
							}
						}`,
				Results: map[string]any{
					"UsersView": []map[string]any{
						{
							"Age":         int64(32),
							"memberCount": 2,
							"members": []map[string]any{
								{
									"Name": "Bob",
								},
								{
									"Name": "John",
								},
							},
						},
						{
							"Age":         int64(19),
							"memberCount": 1,
							"members": []map[string]any{
								{
									"Name": "Alice",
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
