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

	"github.com/sourcenetwork/immutable"

	"github.com/sourcenetwork/defradb/tests/action"
	testUtils "github.com/sourcenetwork/defradb/tests/integration"
)

func TestView_GroupByWithGroupMembers(t *testing.T) {
	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{
				SDL: userCollectionGQLSchema,
			},
			&action.AddView{
				Query: `
					Users(groupBy: [Name]) {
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
							"Name": "John",
							"members": []map[string]any{
								{
									"Age": int64(25),
								},
								{
									"Age": int64(32),
								},
							},
						},
						{
							"Name": "Carlo",
							"members": []map[string]any{
								{
									"Age": int64(55),
								},
							},
						},
						{
							"Name": "Alice",
							"members": []map[string]any{
								{
									"Age": int64(19),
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

// Note: Like unaliased aggregates (see TestView_OneToManyWithCount_Errors and
// https://github.com/sourcenetwork/defradb/issues/2113), an unaliased GROUP field
// cannot be selected from a cacheless view. The auto-generated `GROUP: [UsersView]`
// group field on the view type shadows the SDL-declared `GROUP` field, so the child
// selections are validated against the view type itself.
func TestView_GroupByWithUnaliasedGroupMembers_ErrorsWhenQueried(t *testing.T) {
	test := testUtils.TestCase{
		// Materialized views fail earlier, on view creation - see
		// TestView_GroupByWithUnaliasedGroupMembersMaterialized_ErrorsOnCreate.
		SupportedViewTypes: immutable.Some([]testUtils.ViewType{
			testUtils.CachelessViewType,
		}),
		Actions: []any{
			&action.AddCollection{
				SDL: userCollectionGQLSchema,
			},
			&action.AddView{
				Query: `
					Users(groupBy: [Name]) {
						Name
						GROUP {
							Age
						}
					}
				`,
				SDL: `
					type UsersView @materialized(if: false) {
						Name: String
						GROUP: [UsersGroupView]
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
			&action.Request{
				Request: `query {
							UsersView {
								Name
								GROUP {
									Age
								}
							}
						}`,
				ExpectedError: `Cannot query field "Age" on type "UsersView".`,
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

// Note: The initial refresh performed when adding a materialized view fails if the
// view SDL declares an unaliased `GROUP` field, as the field name collides with the
// reserved group keyword when reading from the view's cache collection.
func TestView_GroupByWithUnaliasedGroupMembersMaterialized_ErrorsOnCreate(t *testing.T) {
	test := testUtils.TestCase{
		// Cacheless views accept this view definition and instead error when queried - see
		// TestView_GroupByWithUnaliasedGroupMembers_ErrorsWhenQueried.
		SupportedViewTypes: immutable.Some([]testUtils.ViewType{
			testUtils.MaterializedViewType,
		}),
		Actions: []any{
			&action.AddCollection{
				SDL: userCollectionGQLSchema,
			},
			&action.AddView{
				Query: `
					Users(groupBy: [Name]) {
						Name
						GROUP {
							Age
						}
					}
				`,
				SDL: `
					type UsersView @materialized(if: true) {
						Name: String
						GROUP: [UsersGroupView]
					}
					interface UsersGroupView {
						Age: Int
					}
				`,
				ExpectedError: "group may only be referenced when within a groupBy request",
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}
