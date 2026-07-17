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

package crash

import (
	"testing"

	"github.com/sourcenetwork/immutable"

	"github.com/sourcenetwork/defradb/tests/action"
	testUtils "github.com/sourcenetwork/defradb/tests/integration"
	"github.com/sourcenetwork/defradb/tests/state"
)

func TestView_IncrementalRestartRecovery(t *testing.T) {
	testUtils.ExecuteTestCase(t, testUtils.TestCase{
		SupportedMutationTypes: immutable.Some([]state.MutationType{state.CollectionSaveMutationType}),
		SupportedClientTypes:   immutable.Some([]state.ClientType{state.GoClientType}),
		SupportedViewTypes:     immutable.Some([]testUtils.ViewType{testUtils.IncrementalViewType}),
		SkipChangeDetector:     true,
		Actions: []any{
			&action.AddCollection{SDL: `
				type Author {
					name: String
					books: [Book]
				}
				type Book {
					title: String
					rating: Int
					author: Author
				}
			`},
			&action.AddView{
				Query: `Author { identifier: _docID name books { title rating } bookCount: COUNT(books: {}) }`,
				SDL: `
					type IncrementalCrashView @materialized(if: true) @materialized(incremental: true) {
						identifier: ID
						name: String
						books: [IncrementalCrashBook]
						bookCount: Int
					}
					interface IncrementalCrashBook { title: String rating: Int }
				`,
			},
			&action.AddShadowView{
				Query: `Author { identifier: _docID name books { title rating } bookCount: COUNT(books: {}) }`,
				SDL: `
					type ShadowCrashView @materialized(if: false) {
						identifier: ID
						name: String
						books: [ShadowCrashBook]
						bookCount: Int
					}
					interface ShadowCrashBook { title: String rating: Int }
				`,
				Name: "ShadowCrashView",
			},
			testUtils.Restart{},
			&action.AddDoc{CollectionID: 0, Doc: `{"name":"Ada"}`},
			&action.AddDoc{CollectionID: 0, Doc: `{"name":"Grace"}`},
			&action.AddDoc{CollectionID: 1, Doc: `{"title":"Notes","rating":3,"_authorID":"{{.DocID0_0}}"}`},
			&action.AddDoc{CollectionID: 1, Doc: `{"title":"Compiler","rating":5,"_authorID":"{{.DocID0_1}}"}`},
			testUtils.Restart{},
			&action.CompareViewResults{
				IncrementalRequest: `query { IncrementalCrashView { identifier name bookCount books { title rating } } }`,
				ShadowRequest:      `query { ShadowCrashView { identifier name bookCount books { title rating } } }`,
				IncrementalRoot:    "IncrementalCrashView",
				ShadowRoot:         "ShadowCrashView",
			},
			&action.UpdateDoc{
				CollectionID: 1,
				DocID:        0,
				Doc:          `{"_authorID":"{{.DocID0_1}}","rating":8}`,
			},
			testUtils.Restart{},
			&action.CompareViewResults{
				IncrementalRequest: `query { IncrementalCrashView { identifier name bookCount books { title rating } } }`,
				ShadowRequest:      `query { ShadowCrashView { identifier name bookCount books { title rating } } }`,
				IncrementalRoot:    "IncrementalCrashView",
				ShadowRoot:         "ShadowCrashView",
			},
			&action.RepairViews{},
			testUtils.Restart{},
			&action.CompareViewResults{
				IncrementalRequest: `query { IncrementalCrashView { identifier name bookCount books { title rating } } }`,
				ShadowRequest:      `query { ShadowCrashView { identifier name bookCount books { title rating } } }`,
				IncrementalRoot:    "IncrementalCrashView",
				ShadowRoot:         "ShadowCrashView",
			},
			&action.Truncate{CollectionIndex: 1},
			testUtils.Restart{},
			&action.CompareViewResults{
				IncrementalRequest: `query { IncrementalCrashView { identifier name bookCount books { title rating } } }`,
				ShadowRequest:      `query { ShadowCrashView { identifier name bookCount books { title rating } } }`,
				IncrementalRoot:    "IncrementalCrashView",
				ShadowRoot:         "ShadowCrashView",
			},
		},
	})
}
