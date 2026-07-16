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

package simple

import (
	"testing"

	"github.com/sourcenetwork/immutable"
	"github.com/sourcenetwork/lens/host-go/config/model"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/tests/action"
	testUtils "github.com/sourcenetwork/defradb/tests/integration"
	"github.com/sourcenetwork/defradb/tests/lenses"
)

func TestView_IncrementalDirectFallback(t *testing.T) {
	test := testUtils.TestCase{
		SupportedViewTypes: immutable.Some([]testUtils.ViewType{testUtils.CachelessViewType}),
		Actions: []any{
			&action.AddCollection{SDL: `
				type User {
					name: String
					age: Int
				}
			`},
			&action.AddDoc{Doc: `{"name":"Alice","age":30}`},
			&action.AddView{
				Query: `eligible: User(filter: {age: {_gt: 17}}) {
					identifier: _docID
					displayName: name
					age
				}`,
				SDL: `
					type EligibleUser @materialized(if: true) @materialized(incremental: true) {
						identifier: ID
						displayName: String
						age: Int
					}
				`,
			},
			incrementalFallbackRequest([]map[string]any{
				{"identifier": "{{.DocID0_0}}", "displayName": "Alice", "age": int64(30)},
			}),
			&action.AddDoc{Doc: `{"name":"Bob","age":40}`},
			&action.AddDoc{Doc: `{"name":"Charlie","age":12}`},
			incrementalFallbackRequest([]map[string]any{
				{"identifier": "{{.DocID0_0}}", "displayName": "Alice", "age": int64(30)},
				{"identifier": "{{.DocID0_1}}", "displayName": "Bob", "age": int64(40)},
			}),
			&action.RefreshViews{},
			incrementalFallbackRequest([]map[string]any{
				{"identifier": "{{.DocID0_0}}", "displayName": "Alice", "age": int64(30)},
				{"identifier": "{{.DocID0_1}}", "displayName": "Bob", "age": int64(40)},
			}),
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_IncrementalPatchEnableAndDisable(t *testing.T) {
	test := testUtils.TestCase{
		SupportedViewTypes: immutable.Some([]testUtils.ViewType{testUtils.MaterializedViewType}),
		Actions: []any{
			&action.AddCollection{SDL: `type User { name: String }`},
			&action.AddView{
				Query: `User { name }`,
				SDL:   `type UserView @materialized(if: true) { name: String }`,
			},
			&action.AddDoc{Doc: `{"name":"Alice"}`},
			&action.PatchCollection{Patch: `[
				{"op":"replace", "path":"/UserView/IsIncremental", "value":true}
			]`},
			&action.Request{
				DoNotRefreshViews: true,
				Request:           `query { UserView { name } }`,
				Results: map[string]any{
					"UserView": []map[string]any{{"name": "Alice"}},
				},
			},
			&action.PatchCollection{
				Patch: `[
					{"op":"replace", "path":"/UserView/IsIncremental", "value":false}
				]`,
				ExpectedError: "incremental views cannot be disabled",
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_IncrementalFinalStateValidation(t *testing.T) {
	tests := []struct {
		name    string
		actions []any
	}{
		{
			name: "requires view query",
			actions: []any{
				&action.AddCollection{SDL: `type User { name: String }`},
				&action.PatchCollection{
					Patch:         `[{"op":"replace", "path":"/User/IsIncremental", "value":true}]`,
					ExpectedError: "incremental materialization requires a view query",
				},
			},
		},
		{
			name: "requires materialized view",
			actions: []any{
				&action.AddCollection{SDL: `type User { name: String }`},
				&action.AddView{
					Query: `User { name }`,
					SDL:   `type UserView @materialized(if: false) { name: String }`,
				},
				&action.PatchCollection{
					Patch:         `[{"op":"replace", "path":"/UserView/IsIncremental", "value":true}]`,
					ExpectedError: "incremental views must be materialized",
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			testUtils.ExecuteTestCase(t, testUtils.TestCase{
				SupportedViewTypes: immutable.Some([]testUtils.ViewType{testUtils.CachelessViewType}),
				Actions:            test.actions,
			})
		})
	}
}

func TestView_IncrementalPatchEnableRejectsProspectiveLens(t *testing.T) {
	test := testUtils.TestCase{
		SupportedViewTypes: immutable.Some([]testUtils.ViewType{testUtils.MaterializedViewType}),
		Actions: []any{
			&action.AddCollection{SDL: `type User { name: String }`},
			&action.AddView{
				Query: `User { name }`,
				SDL:   `type UserView @materialized(if: true) { name: String }`,
			},
			&action.PatchCollection{
				TransactionID: immutable.Some(0),
				Patch: `[
					{"op":"add", "path":"/User/Fields/-", "value":{"Name":"fullName", "Kind":"String"}},
					{"op":"replace", "path":"/UserView/IsIncremental", "value":true}
				]`,
				Lens: immutable.Some(model.Lens{Lenses: []model.LensModule{{
					Path: lenses.CopyModulePath,
					Arguments: map[string]any{
						"src": "name",
						"dst": "fullName",
					},
				}}}),
				ExpectedError: "view_lens",
			},
			&action.CommitTransaction{TransactionID: 0},
			&action.GetCollections{
				FilterOptions: options.GetCollections().SetCollectionName("UserView"),
				ExpectedResults: []client.CollectionVersion{{
					Name:           "UserView",
					IsActive:       true,
					IsMaterialized: true,
					IsIncremental:  false,
				}},
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_IncrementalClassifierReason(t *testing.T) {
	test := testUtils.TestCase{
		SupportedViewTypes: immutable.Some([]testUtils.ViewType{testUtils.MaterializedViewType}),
		Actions: []any{
			&action.AddCollection{SDL: `type User { name: String }`},
			&action.AddView{
				Query: `User(order: {name: ASC}) { name }`,
				SDL: `
					type UserView @materialized(if: true) @materialized(incremental: true) {
						name: String
					}
				`,
				ExpectedError: "view_definition_order",
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_IncrementalClassifierAcceptsSelectedRelation(t *testing.T) {
	test := testUtils.TestCase{
		SupportedViewTypes: immutable.Some([]testUtils.ViewType{testUtils.MaterializedViewType}),
		Actions: []any{
			&action.AddCollection{SDL: `
				type Author {
					name: String
					books: [Book]
				}
				type Book {
					name: String
					author: Author
				}
			`},
			&action.AddView{
				Query: `Author { books { name } }`,
				SDL: `
					type AuthorView @materialized(if: true) @materialized(incremental: true) {
						books: [BookView]
					}
					interface BookView { name: String }
				`,
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_IncrementalClassifierReasons(t *testing.T) {
	tests := []struct {
		name   string
		setup  []any
		query  string
		sdl    string
		reason string
	}{
		{
			name:  "definition limit",
			setup: []any{&action.AddCollection{SDL: `type User { name: String }`}},
			query: `User(limit: 1) { name }`,
			sdl: `
				type UserView @materialized(if: true) @materialized(incremental: true) {
					name: String
				}
			`,
			reason: "view_definition_limit",
		},
		{
			name:  "definition offset",
			setup: []any{&action.AddCollection{SDL: `type User { name: String }`}},
			query: `User(offset: 1) { name }`,
			sdl: `
				type UserView @materialized(if: true) @materialized(incremental: true) {
					name: String
				}
			`,
			reason: "view_definition_offset",
		},
		{
			name: "grouped relation",
			setup: []any{&action.AddCollection{SDL: `
				type Author {
					name: String
					books: [Book]
				}
				type Book {
					name: String
					author: Author
				}
			`}},
			query: `Author(groupBy: [name]) {
				name
				books { name }
			}`,
			sdl: `
				type AuthorView @materialized(if: true) @materialized(incremental: true) {
					name: String
					books: [BookView]
				}
				interface BookView { name: String }
			`,
			reason: "view_grouped_relation",
		},
		{
			name: "aggregate relation filter",
			setup: []any{&action.AddCollection{SDL: `
				type Author {
					books: [Book]
				}
				type Book {
					pages: Int
					author: Author
					publisher: Publisher
				}
				type Publisher {
					name: String
					book: Book @primary
				}
			`}},
			query: `Author {
				totalPages: SUM(books: {
					field: pages,
					filter: {publisher: {name: {_eq: "Acme"}}}
				})
			}`,
			sdl: `
				type AuthorView @materialized(if: true) @materialized(incremental: true) {
					totalPages: Int
				}
			`,
			reason: "view_aggregate_relation_filter",
		},
		{
			name: "aggregate target order",
			setup: []any{&action.AddCollection{SDL: `
				type Author { books: [Book] }
				type Book { pages: Int author: Author }
			`}},
			query: `Author { totalPages: SUM(books: {field: pages, order: {pages: ASC}}) }`,
			sdl: `
				type AuthorView @materialized(if: true) @materialized(incremental: true) {
					totalPages: Int
				}
			`,
			reason: "view_aggregate_target_order",
		},
		{
			name: "aggregate target limit",
			setup: []any{&action.AddCollection{SDL: `
				type Author { books: [Book] }
				type Book { pages: Int author: Author }
			`}},
			query: `Author { totalPages: SUM(books: {field: pages, limit: 1}) }`,
			sdl: `
				type AuthorView @materialized(if: true) @materialized(incremental: true) {
					totalPages: Int
				}
			`,
			reason: "view_aggregate_target_limit",
		},
		{
			name: "aggregate target offset",
			setup: []any{&action.AddCollection{SDL: `
				type Author { books: [Book] }
				type Book { pages: Int author: Author }
			`}},
			query: `Author { totalPages: SUM(books: {field: pages, offset: 1}) }`,
			sdl: `
				type AuthorView @materialized(if: true) @materialized(incremental: true) {
					totalPages: Int
				}
			`,
			reason: "view_aggregate_target_offset",
		},
		{
			name: "view source",
			setup: []any{
				&action.AddCollection{SDL: `type User { name: String }`},
				&action.AddView{
					Query: `User { name }`,
					SDL:   `type ManualUserView @materialized(if: true) { name: String }`,
				},
			},
			query: `ManualUserView { name }`,
			sdl: `
				type UserView @materialized(if: true) @materialized(incremental: true) {
					name: String
				}
			`,
			reason: "view_source",
		},
		{
			name:  "version selection",
			setup: []any{&action.AddCollection{SDL: `type User { name: String }`}},
			query: `User {
				versions: _version { cid }
			}`,
			sdl: `
				type UserView @materialized(if: true) @materialized(incremental: true) {
					versions: [VersionView]
				}
				interface VersionView { cid: String }
			`,
			reason: "view_version",
		},
		{
			name:  "CID target",
			setup: []any{&action.AddCollection{SDL: `type User { name: String }`}},
			query: `User(cid: "bafybeigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi") { name }`,
			sdl: `
				type UserView @materialized(if: true) @materialized(incremental: true) {
					name: String
				}
			`,
			reason: "view_cid_target",
		},
		{
			name:  "document ID target",
			setup: []any{&action.AddCollection{SDL: `type User { name: String }`}},
			query: `User(docID: "bae-9e70648f-c722-5875-97f5-574ec6f703e9") { name }`,
			sdl: `
				type UserView @materialized(if: true) @materialized(incremental: true) {
					name: String
				}
			`,
			reason: "view_doc_id_target",
		},
		{
			name:  "show deleted",
			setup: []any{&action.AddCollection{SDL: `type User { name: String }`}},
			query: `User(showDeleted: true) { name }`,
			sdl: `
				type UserView @materialized(if: true) @materialized(incremental: true) {
					name: String
				}
			`,
			reason: "view_show_deleted",
		},
		{
			name: "Lens transform in source history",
			setup: []any{
				&action.AddCollection{SDL: `type User { name: String }`},
				&action.PatchCollection{
					Patch: `[{"op":"add","path":"/User/Fields/-","value":{"Name":"fullName","Kind":"String"}}]`,
					Lens: immutable.Some(model.Lens{Lenses: []model.LensModule{{
						Path: lenses.CopyModulePath,
						Arguments: map[string]any{
							"src": "name",
							"dst": "fullName",
						},
					}}}),
				},
				&action.PatchCollection{
					Patch: `[{"op":"add","path":"/User/Fields/-","value":{"Name":"age","Kind":"Int"}}]`,
				},
			},
			query: `User { name }`,
			sdl: `
				type UserView @materialized(if: true) @materialized(incremental: true) {
					name: String
				}
			`,
			reason: "view_lens",
		},
		{
			name:  "similarity",
			setup: []any{&action.AddCollection{SDL: `type User { points: [Float32!] }`}},
			query: `User {
				similarity: SIMILARITY(points: {vector: [1, 2, 0]})
			}`,
			sdl: `
				type UserView @materialized(if: true) @materialized(incremental: true) {
					similarity: Float
				}
			`,
			reason: "view_similarity",
		},
		{
			name: "source policy",
			setup: []any{
				testUtils.AddDACPolicy{
					Identity: testUtils.ClientIdentity(1),
					Policy: `
description: incremental source policy
name: incremental-source
resources:
- name: users
  permissions:
  - name: delete
  - expr: reader
    name: read
  - name: update
  relations:
  - name: reader
    types:
    - actor
`,
				},
				&action.AddCollection{
					SDL: `
						type User @policy(id: "{{.Policy0}}", resource: "users") {
							name: String
						}
					`,
				},
			},
			query: `User { name }`,
			sdl: `
				type UserView @materialized(if: true) @materialized(incremental: true) {
					name: String
				}
			`,
			reason: "view_source_policy",
		},
		{
			name:  "group by",
			setup: []any{&action.AddCollection{SDL: `type User { age: Int }`}},
			query: `User(groupBy: [age]) { age }`,
			sdl: `
				type UserView @materialized(if: true) @materialized(incremental: true) {
					age: Int
				}
			`,
			reason: "view_group_by_phase3",
		},
		{
			name:  "aggregate",
			setup: []any{&action.AddCollection{SDL: `type User { scores: [Int!] }`}},
			query: `User { total: SUM(scores: {}) }`,
			sdl: `
				type UserView @materialized(if: true) @materialized(incremental: true) {
					total: Int
				}
			`,
			reason: "view_aggregate_phase3",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			actions := append([]any(nil), test.setup...)
			actions = append(actions, &action.AddView{
				Query:         test.query,
				SDL:           test.sdl,
				ExpectedError: test.reason,
			})
			testUtils.ExecuteTestCase(t, testUtils.TestCase{
				SupportedViewTypes: immutable.Some([]testUtils.ViewType{testUtils.MaterializedViewType}),
				Actions:            actions,
			})
		})
	}
}

func incrementalFallbackRequest(results []map[string]any) *action.Request {
	return &action.Request{
		DoNotRefreshViews: true,
		NonOrderedResults: true,
		Request: `query {
			EligibleUser {
				identifier
				displayName
				age
			}
		}`,
		Results: map[string]any{"EligibleUser": results},
	}
}
