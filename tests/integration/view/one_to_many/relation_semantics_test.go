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

const deepRelationSDL = `
	type Author {
		name: String
		books: [Book]
	}
	type Book {
		name: String
		author: Author
		publisher: Publisher @primary
	}
	type Publisher {
		name: String
		active: Boolean
		book: Book
	}
`

func TestView_TwoHopMixedDirectionSelectedTree(t *testing.T) {
	actions := []any{
		&action.AddCollection{SDL: deepRelationSDL},
		&action.AddView{
			Query: `
				Author {
					name
					books {
						name
						publisher {
							name
							active
						}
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
					publisher: PublisherView
				}
				interface PublisherView {
					name: String
					active: Boolean
				}
			`,
		},
		&action.AddDoc{CollectionID: 2, Doc: `{"name": "North Press", "active": true}`},
		&action.AddDoc{CollectionID: 2, Doc: `{"name": "South Press", "active": false}`},
		&action.AddDoc{CollectionID: 0, Doc: `{"name": "Author One"}`},
		&action.AddDoc{CollectionID: 0, Doc: `{"name": "Author Two"}`},
		&action.AddDoc{
			CollectionID: 1,
			DocMap: map[string]any{
				"name":         "Book One",
				"_authorID":    testUtils.NewDocIndex(0, 0),
				"_publisherID": testUtils.NewDocIndex(2, 0),
			},
		},
		&action.AddDoc{
			CollectionID: 1,
			DocMap: map[string]any{
				"name":         "Book Two",
				"_authorID":    testUtils.NewDocIndex(0, 0),
				"_publisherID": testUtils.NewDocIndex(2, 1),
			},
		},
	}

	actions = append(actions, deepSelectedParityRequests("Author One", []map[string]any{
		deepSelectedBook("Book One", "North Press", true),
		deepSelectedBook("Book Two", "South Press", false),
	})...)
	actions = append(actions,
		&action.UpdateDoc{
			CollectionID: 2,
			DocID:        1,
			Doc:          `{"name": "South Press Revised"}`,
		},
	)
	actions = append(actions, deepSelectedParityRequests("Author One", []map[string]any{
		deepSelectedBook("Book One", "North Press", true),
		deepSelectedBook("Book Two", "South Press Revised", false),
	})...)

	// Repointing the first-hop FK updates both old and new roots while retaining
	// each book's direct publisher attachment.
	actions = append(actions,
		&action.UpdateDoc{
			CollectionID: 1,
			DocID:        1,
			Doc:          `{"_authorID": "{{.DocID0_1}}"}`,
		},
	)
	actions = append(actions, deepSelectedParityRequests("Author One", []map[string]any{
		deepSelectedBook("Book One", "North Press", true),
	})...)
	actions = append(actions, deepSelectedParityRequests("Author Two", []map[string]any{
		deepSelectedBook("Book Two", "South Press Revised", false),
	})...)

	testUtils.ExecuteTestCase(t, testUtils.TestCase{Actions: actions})
}

func TestView_HiddenDeepRelationRootFilterTracksLeafChanges(t *testing.T) {
	actions := []any{
		&action.AddCollection{SDL: deepRelationSDL},
		&action.AddView{
			Query: `
				Author(filter: {books: {publisher: {active: {_eq: true}}}}) {
					name
				}
			`,
			SDL: `
				type FilteredAuthorView @materialized(if: false) {
					name: String
				}
			`,
		},
		&action.AddDoc{CollectionID: 2, Doc: `{"name": "Press", "active": false}`},
		&action.AddDoc{CollectionID: 0, Doc: `{"name": "Filtered Author"}`},
		&action.AddDoc{
			CollectionID: 1,
			DocMap: map[string]any{
				"name":         "Book",
				"_authorID":    testUtils.NewDocIndex(0, 0),
				"_publisherID": testUtils.NewDocIndex(2, 0),
			},
		},
	}

	actions = append(actions, hiddenDeepParityRequests(false)...)
	actions = append(actions,
		&action.UpdateDoc{CollectionID: 2, DocID: 0, Doc: `{"active": true}`},
	)
	actions = append(actions, hiddenDeepParityRequests(true)...)
	actions = append(actions,
		&action.UpdateDoc{CollectionID: 2, DocID: 0, Doc: `{"active": false}`},
	)
	actions = append(actions, hiddenDeepParityRequests(false)...)

	testUtils.ExecuteTestCase(t, testUtils.TestCase{Actions: actions})
}

func TestView_FiniteSelfManagerAndReportsRoles(t *testing.T) {
	actions := []any{
		&action.AddCollection{
			SDL: `
				type Employee {
					name: String
					manager: Employee @primary @relation(name: "management")
					reports: [Employee] @relation(name: "management")
				}
			`,
		},
		&action.AddView{
			Query: `
				Employee(filter: {name: {_eq: "Lead"}}) {
					name
					manager { name }
					reports {
						name
						manager { name }
					}
				}
			`,
			SDL: `
				type EmployeeView @materialized(if: false) {
					name: String
					manager: EmployeeManagerView
					reports: [EmployeeReportView]
				}
				interface EmployeeManagerView {
					name: String
				}
				interface EmployeeReportView {
					name: String
					manager: EmployeeReportManagerView
				}
				interface EmployeeReportManagerView {
					name: String
				}
			`,
		},
		&action.AddDoc{Doc: `{"name": "CEO"}`},
		&action.AddDoc{
			DocMap: map[string]any{
				"name":       "Lead",
				"_managerID": testUtils.NewDocIndex(0, 0),
			},
		},
		&action.AddDoc{
			DocMap: map[string]any{
				"name":       "Developer One",
				"_managerID": testUtils.NewDocIndex(0, 1),
			},
		},
		&action.AddDoc{
			DocMap: map[string]any{
				"name":       "Developer Two",
				"_managerID": testUtils.NewDocIndex(0, 1),
			},
		},
	}

	actions = append(actions, selfRelationParityRequests(
		map[string]any{"name": "CEO"},
		[]map[string]any{
			selfReport("Developer One"),
			selfReport("Developer Two"),
		},
	)...)
	actions = append(actions,
		&action.UpdateDoc{DocID: 2, Doc: `{"_managerID": "{{.DocID0_0}}"}`},
	)
	actions = append(actions, selfRelationParityRequests(
		map[string]any{"name": "CEO"},
		[]map[string]any{selfReport("Developer Two")},
	)...)
	actions = append(actions,
		&action.UpdateDoc{DocID: 2, Doc: `{"_managerID": "{{.DocID0_1}}"}`},
	)
	// Repointing an older document back into the array restores short-ID order.
	actions = append(actions, selfRelationParityRequests(
		map[string]any{"name": "CEO"},
		[]map[string]any{
			selfReport("Developer One"),
			selfReport("Developer Two"),
		},
	)...)
	actions = append(actions,
		&action.UpdateDoc{DocID: 1, Doc: `{"_managerID": null}`},
	)
	actions = append(actions, selfRelationParityRequests(
		nil,
		[]map[string]any{
			selfReport("Developer One"),
			selfReport("Developer Two"),
		},
	)...)

	testUtils.ExecuteTestCase(t, testUtils.TestCase{Actions: actions})
}

func deepSelectedBook(name string, publisher string, active bool) map[string]any {
	return map[string]any{
		"name": name,
		"publisher": map[string]any{
			"name":   publisher,
			"active": active,
		},
	}
}

func deepSelectedParityRequests(authorName string, books []map[string]any) []any {
	row := []map[string]any{{"name": authorName, "books": books}}
	selection := ` {
		name
		books {
			name
			publisher { name active }
		}
	}`

	return []any{
		&action.Request{
			Request: fmt.Sprintf(`query { Author(filter: {name: {_eq: %q}})%s }`, authorName, selection),
			Results: map[string]any{"Author": row},
		},
		&action.Request{
			Request: fmt.Sprintf(`query { AuthorView(filter: {name: {_eq: %q}})%s }`, authorName, selection),
			Results: map[string]any{"AuthorView": row},
		},
	}
}

func hiddenDeepParityRequests(matches bool) []any {
	rows := []map[string]any{}
	if matches {
		rows = []map[string]any{{"name": "Filtered Author"}}
	}

	return []any{
		&action.Request{
			Request: `query {
				Author(filter: {books: {publisher: {active: {_eq: true}}}}) { name }
			}`,
			Results: map[string]any{"Author": rows},
		},
		&action.Request{
			Request: `query { FilteredAuthorView { name } }`,
			Results: map[string]any{"FilteredAuthorView": rows},
		},
	}
}

func selfReport(name string) map[string]any {
	return map[string]any{
		"name":    name,
		"manager": map[string]any{"name": "Lead"},
	}
}

func selfRelationParityRequests(manager any, reports []map[string]any) []any {
	row := []map[string]any{{
		"name":    "Lead",
		"manager": manager,
		"reports": reports,
	}}
	selection := ` {
		name
		manager { name }
		reports {
			name
			manager { name }
		}
	}`

	return []any{
		&action.Request{
			Request: `query { Employee(filter: {name: {_eq: "Lead"}})` + selection + ` }`,
			Results: map[string]any{"Employee": row},
		},
		&action.Request{
			Request: `query { EmployeeView` + selection + ` }`,
			Results: map[string]any{"EmployeeView": row},
		},
	}
}
