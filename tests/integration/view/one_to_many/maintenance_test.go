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

package one_to_many

import (
	"fmt"
	"testing"

	"github.com/sourcenetwork/defradb/tests/action"
	testUtils "github.com/sourcenetwork/defradb/tests/integration"
)

func TestView_OneToManyRelationMaintenance(t *testing.T) {
	const harperLeeDocID = "bae-7b3b386d-a2ed-5e97-8e81-e89fd8703cdf"

	actions := []any{
		&action.AddCollection{
			SDL: `
				type Author {
					name: String
					books: [Book]
				}
				type Book {
					name: String
					author: Author
				}
			`,
		},
		&action.AddView{
			Query: `
				Author {
					name
					books(filter: {name: {_like: "Visible%"}}) {
						name
					}
				}
			`,
			SDL: `
				type AuthorView @materialized(if: false) {
					name: String
					books: [BookView]
				}
				interface BookView {
					name: String
				}
			`,
		},
		&action.AddDoc{
			CollectionID: 0,
			Doc:          `{"name": "Octavia Butler"}`,
		},
		&action.AddDoc{
			CollectionID: 1,
			DocMap: map[string]any{
				"name":      "Visible One",
				"_authorID": testUtils.NewDocIndex(0, 0),
			},
		},
		&action.AddDoc{
			CollectionID: 1,
			DocMap: map[string]any{
				"name":      "Hidden Two",
				"_authorID": testUtils.NewDocIndex(0, 0),
			},
		},
	}

	actions = append(actions, oneToManyParityRequests("Octavia Butler", "Visible One")...)
	actions = append(actions,
		&action.UpdateDoc{
			CollectionID: 1,
			DocID:        1,
			Doc:          `{"name": "Visible Two"}`,
		},
	)
	// Child arrays remain in document-short-ID order after a child starts matching.
	actions = append(actions, oneToManyParityRequests("Octavia Butler", "Visible One", "Visible Two")...)
	actions = append(actions,
		&action.AddDoc{CollectionID: 0, Doc: `{"name": "Ursula Le Guin"}`},
		&action.UpdateDoc{
			CollectionID: 1,
			DocID:        0,
			Doc:          `{"_authorID": "{{.DocID0_1}}"}`,
		},
	)
	actions = append(actions, oneToManyParityRequests("Octavia Butler", "Visible Two")...)
	actions = append(actions, oneToManyParityRequests("Ursula Le Guin", "Visible One")...)

	// Point to a never-existing target. The old parent loses the child immediately;
	// adding the deterministic target later heals the relation without another child write.
	actions = append(actions,
		&action.UpdateDoc{
			CollectionID: 1,
			DocID:        0,
			Doc:          fmt.Sprintf(`{"_authorID": %q}`, harperLeeDocID),
		},
	)
	actions = append(actions, oneToManyParityRequests("Octavia Butler", "Visible Two")...)
	actions = append(actions, oneToManyParityRequestsForExistence("Ursula Le Guin", true)...)
	actions = append(actions, oneToManyParityRequests("Harper Lee")...)
	actions = append(actions,
		&action.AddDoc{CollectionID: 0, Doc: `{"name": "Harper Lee"}`},
	)
	actions = append(actions, oneToManyParityRequests("Harper Lee", "Visible One")...)

	// Root sets are compared without ordering; the earlier single-root assertion
	// above is what pins child order.
	actions = append(actions, &action.Request{
		Request: `query {
			AuthorView {
				name
				books { name }
			}
		}`,
		Results: map[string]any{
			"AuthorView": []map[string]any{
				{
					"name":  "Octavia Butler",
					"books": []map[string]any{{"name": "Visible Two"}},
				},
				{
					"name":  "Ursula Le Guin",
					"books": []map[string]any{},
				},
				{
					"name":  "Harper Lee",
					"books": []map[string]any{{"name": "Visible One"}},
				},
			},
		},
		NonOrderedResults: true,
	})

	// Deleting the healed parent removes its root. A replacement becomes visible
	// after the child is repointed through a harness-resolved ID.
	actions = append(actions,
		testUtils.DeleteDoc{CollectionID: 0, DocID: 2},
	)
	actions = append(actions, oneToManyParityRequests("Harper Lee")...)
	actions = append(actions,
		&action.AddDoc{CollectionID: 0, Doc: `{"name": "Harper Lee Recreated"}`},
		&action.UpdateDoc{
			CollectionID: 1,
			DocID:        0,
			Doc:          `{"_authorID": "{{.DocID0_3}}"}`,
		},
	)
	actions = append(actions, oneToManyParityRequests("Harper Lee Recreated", "Visible One")...)

	testUtils.ExecuteTestCase(t, testUtils.TestCase{Actions: actions})
}

func oneToManyParityRequests(authorName string, bookNames ...string) []any {
	return oneToManyParityRequestsForExistence(authorName, len(bookNames) > 0, bookNames...)
}

func oneToManyParityRequestsForExistence(authorName string, exists bool, bookNames ...string) []any {
	books := make([]map[string]any, len(bookNames))
	for i, name := range bookNames {
		books[i] = map[string]any{"name": name}
	}

	row := []map[string]any{}
	if exists {
		row = []map[string]any{{"name": authorName, "books": books}}
	}

	return []any{
		&action.Request{
			Request: fmt.Sprintf(`query {
				Author(filter: {name: {_eq: %q}}) {
					name
					books(filter: {name: {_like: "Visible%%"}}) { name }
				}
			}`, authorName),
			Results: map[string]any{"Author": row},
		},
		&action.Request{
			Request: fmt.Sprintf(`query {
				AuthorView(filter: {name: {_eq: %q}}) {
					name
					books { name }
				}
			}`, authorName),
			Results: map[string]any{"AuthorView": row},
		},
	}
}
