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

	"github.com/sourcenetwork/defradb/tests/action"
	testUtils "github.com/sourcenetwork/defradb/tests/integration"
)

func TestView_AggregateRelationMaintenance(t *testing.T) {
	actions := []any{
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
			Query: `
				Author {
					name
					books(filter: {name: {_like: "Visible%"}}) { name }
					bookCount: COUNT(books: {})
				}
			`,
			SDL: `
				type AuthorView @materialized(if: false) {
					name: String
					books: [BookView]
					bookCount: Int
				}
				interface BookView { name: String }
			`,
		},
		&action.AddDoc{CollectionID: 0, Doc: `{"name":"Author A"}`},
		&action.AddDoc{CollectionID: 0, Doc: `{"name":"Author B"}`},
		&action.AddDoc{CollectionID: 1, Doc: `{"name":"Visible One","_authorID":"{{.DocID0_0}}"}`},
		&action.AddDoc{CollectionID: 1, Doc: `{"name":"Hidden One","_authorID":"{{.DocID0_0}}"}`},
		&action.AddDoc{CollectionID: 1, Doc: `{"name":"Visible Two","_authorID":"{{.DocID0_1}}"}`},
		aggregateMaintenanceRequest(
			aggregateAuthorRow("Author A", 2, "Visible One"),
			aggregateAuthorRow("Author B", 1, "Visible Two"),
		),
		&action.UpdateDoc{CollectionID: 1, DocID: 1, Doc: `{"_authorID":"{{.DocID0_1}}"}`},
		aggregateMaintenanceRequest(
			aggregateAuthorRow("Author A", 1, "Visible One"),
			aggregateAuthorRow("Author B", 2, "Visible Two"),
		),
		&action.UpdateDoc{CollectionID: 1, DocID: 0, Doc: `{"name":"Hidden Now"}`},
		aggregateMaintenanceRequest(
			aggregateAuthorRow("Author A", 1),
			aggregateAuthorRow("Author B", 2, "Visible Two"),
		),
		testUtils.DeleteDoc{CollectionID: 1, DocID: 0},
		aggregateMaintenanceRequest(
			aggregateAuthorRow("Author A", 0),
			aggregateAuthorRow("Author B", 2, "Visible Two"),
		),
		&action.AddDoc{CollectionID: 1, Doc: `{"name":"Visible Three","_authorID":"{{.DocID0_0}}"}`},
		aggregateMaintenanceRequest(
			aggregateAuthorRow("Author A", 1, "Visible Three"),
			aggregateAuthorRow("Author B", 2, "Visible Two"),
		),
	}

	testUtils.ExecuteTestCase(t, testUtils.TestCase{Actions: actions})
}

func aggregateMaintenanceRequest(rows ...map[string]any) *action.Request {
	return &action.Request{
		Request: `query {
			AuthorView {
				name
				books { name }
				bookCount
			}
		}`,
		Results:           map[string]any{"AuthorView": rows},
		NonOrderedResults: true,
	}
}

func aggregateAuthorRow(name string, count int, books ...string) map[string]any {
	bookRows := make([]map[string]any, len(books))
	for i, book := range books {
		bookRows[i] = map[string]any{"name": book}
	}
	return map[string]any{"name": name, "books": bookRows, "bookCount": count}
}
