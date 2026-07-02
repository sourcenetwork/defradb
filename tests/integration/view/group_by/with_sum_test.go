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

func TestView_GroupByWithAliasedSum(t *testing.T) {
	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{
				SDL: userCollectionGQLSchema,
			},
			&action.AddView{
				Query: `
					Users(groupBy: [Name]) {
						Name
						totalAge: SUM(GROUP: {field: Age})
					}
				`,
				SDL: `
					type UsersView @materialized(if: false) {
						Name: String
						totalAge: Int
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
					"Name": "John",
					"Age": 38
				}`,
			},
			&action.AddDoc{
				// It is important to test negative values here, due to the auto-typing of numbers
				Doc: `{
					"Name": "Alice",
					"Age": -19
				}`,
			},
			&action.Request{
				Request: `query {
							UsersView {
								Name
								totalAge
							}
						}`,
				Results: map[string]any{
					"UsersView": []map[string]any{
						{
							"Name":     "John",
							"totalAge": int64(70),
						},
						{
							"Name":     "Alice",
							"totalAge": int64(-19),
						},
					},
				},
				NonOrderedResults: true,
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}
