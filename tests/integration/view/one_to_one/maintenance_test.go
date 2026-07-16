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

package one_to_one

import (
	"testing"

	"github.com/sourcenetwork/defradb/tests/action"
	testUtils "github.com/sourcenetwork/defradb/tests/integration"
)

func TestView_OneToOnePrimaryRootNilHealAndRepoint(t *testing.T) {
	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{
				SDL: `
					type Book {
						name: String
						author: Author
					}
					type Author {
						name: String
						published: Book @primary
					}
				`,
			},
			&action.AddView{
				Query: `
					Author {
						name
						published {
							name
						}
					}
				`,
				SDL: `
					type AuthorView @materialized(if: false) {
						name: String
						published: BookView
					}
					interface BookView {
						name: String
					}
				`,
			},
			&action.AddDoc{CollectionID: 0, Doc: `{"name": "First Book"}`},
			&action.AddDoc{CollectionID: 0, Doc: `{"name": "Second Book"}`},
			&action.AddDoc{CollectionID: 1, Doc: `{"name": "Author"}`},
			oneToOneSourceRequest(nil),
			oneToOneViewRequest(nil),
			&action.UpdateDoc{
				CollectionID: 1,
				DocID:        0,
				Doc:          `{"_publishedID": "{{.DocID0_0}}"}`,
			},
			oneToOneSourceRequest(map[string]any{"name": "First Book"}),
			oneToOneViewRequest(map[string]any{"name": "First Book"}),
			&action.UpdateDoc{
				CollectionID: 0,
				DocID:        0,
				Doc:          `{"name": "First Book Revised"}`,
			},
			oneToOneSourceRequest(map[string]any{"name": "First Book Revised"}),
			oneToOneViewRequest(map[string]any{"name": "First Book Revised"}),
			&action.UpdateDoc{
				CollectionID: 1,
				DocID:        0,
				Doc:          `{"_publishedID": "{{.DocID0_1}}"}`,
			},
			oneToOneSourceRequest(map[string]any{"name": "Second Book"}),
			oneToOneViewRequest(map[string]any{"name": "Second Book"}),
			&action.UpdateDoc{
				CollectionID: 1,
				DocID:        0,
				Doc:          `{"_publishedID": null}`,
			},
			oneToOneSourceRequest(nil),
			oneToOneViewRequest(nil),
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func oneToOneSourceRequest(published any) *action.Request {
	return relationOneToOneRequest("Author", published)
}

func oneToOneViewRequest(published any) *action.Request {
	return relationOneToOneRequest("AuthorView", published)
}

func relationOneToOneRequest(collection string, published any) *action.Request {
	return &action.Request{
		Request: `query {
			` + collection + `(filter: {name: {_eq: "Author"}}) {
				name
				published { name }
			}
		}`,
		Results: map[string]any{
			collection: []map[string]any{{
				"name":      "Author",
				"published": published,
			}},
		},
	}
}
