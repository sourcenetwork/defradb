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

	"github.com/sourcenetwork/immutable"

	"github.com/sourcenetwork/defradb/tests/action"
	testUtils "github.com/sourcenetwork/defradb/tests/integration"
)

// Root-level aggregates are valid DQL (e.g. `query { numUsers: COUNT(User: {}) }`), however they
// are not valid as view queries. The tests below document the current behaviour: view creation
// does not reject the definition upfront, instead a `collection not found` error surfaces later -
// at creation time for materialized views (which refresh on create), and at first query time for
// cacheless views. Ideally view creation would reject the definition with a clear error in both
// cases.

func TestView_AggregateRootLevel_CachelessAcceptedButErrorsOnQuery(t *testing.T) {
	test := testUtils.TestCase{
		// Materialized views surface the error during AddView instead, see
		// TestView_AggregateRootLevel_MaterializedErrorsOnCreate.
		SupportedViewTypes: immutable.Some([]testUtils.ViewType{
			testUtils.CachelessViewType,
		}),
		Actions: []any{
			&action.AddCollection{
				SDL: `
					type User {
						name: String
					}
				`,
			},
			&action.AddView{
				Query: `
					numUsers: COUNT(User: {})
				`,
				SDL: `
					type UserAggregateView @materialized(if: false) {
						numUsers: Int
					}
				`,
			},
			&action.AddDoc{
				Doc: `{
					"name": "John"
				}`,
			},
			&action.Request{
				Request: `query {
							UserAggregateView {
								numUsers
							}
						}`,
				ExpectedError: "collection not found",
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_AggregateRootLevel_MaterializedErrorsOnCreate(t *testing.T) {
	test := testUtils.TestCase{
		// Cacheless views do not error until the view is queried, see
		// TestView_AggregateRootLevel_CachelessAcceptedButErrorsOnQuery.
		SupportedViewTypes: immutable.Some([]testUtils.ViewType{
			testUtils.MaterializedViewType,
		}),
		Actions: []any{
			&action.AddCollection{
				SDL: `
					type User {
						name: String
					}
				`,
			},
			&action.AddView{
				Query: `
					numUsers: COUNT(User: {})
				`,
				SDL: `
					type UserAggregateView @materialized(if: false) {
						numUsers: Int
					}
				`,
				ExpectedError: "collection not found",
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}
