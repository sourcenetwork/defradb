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

func TestView_AggregateSumWithFilter(t *testing.T) {
	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{
				SDL: `
					type Author {
						name: String
						books: [Book]
					}
					type Book {
						name: String
						rating: Float
						pages: Int
						author: Author
					}
				`,
			},
			&action.AddView{
				Query: `
					Author {
						name
						totalHighRatedPages: SUM(books: {field: pages, filter: {rating: {_gt: 4.6}}})
					}
				`,
				SDL: `
					type AuthorView @materialized(if: false) {
						name: String
						totalHighRatedPages: Int
					}
				`,
			},
			&action.AddDoc{
				CollectionID: 0,
				Doc: `{
					"name":	"John Grisham"
				}`,
			},
			&action.AddDoc{
				CollectionID: 0,
				Doc: `{
					"name":	"Cornelia Funke"
				}`,
			},
			&action.AddDoc{
				CollectionID: 1,
				DocMap: map[string]any{
					"name":      "Painted House",
					"rating":    4.9,
					"pages":     400,
					"_authorID": testUtils.NewDocIndex(0, 0),
				},
			},
			&action.AddDoc{
				CollectionID: 1,
				DocMap: map[string]any{
					"name":      "A Time for Mercy",
					"rating":    4.5,
					"pages":     500,
					"_authorID": testUtils.NewDocIndex(0, 0),
				},
			},
			&action.AddDoc{
				CollectionID: 1,
				DocMap: map[string]any{
					"name":      "Theif Lord",
					"rating":    4.8,
					"pages":     300,
					"_authorID": testUtils.NewDocIndex(0, 1),
				},
			},
			&action.Request{
				Request: `query {
							AuthorView {
								name
								totalHighRatedPages
							}
						}`,
				Results: map[string]any{
					"AuthorView": []map[string]any{
						{
							"name":                "John Grisham",
							"totalHighRatedPages": int64(400),
						},
						{
							"name":                "Cornelia Funke",
							"totalHighRatedPages": int64(300),
						},
					},
				},
				NonOrderedResults: true,
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_AggregateCountWithFilter(t *testing.T) {
	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{
				SDL: `
					type Author {
						name: String
						books: [Book]
					}
					type Book {
						name: String
						rating: Float
						pages: Int
						author: Author
					}
				`,
			},
			&action.AddView{
				Query: `
					Author {
						name
						numberOfHighRatedBooks: COUNT(books: {filter: {rating: {_gt: 4.8}}})
					}
				`,
				SDL: `
					type AuthorView @materialized(if: false) {
						name: String
						numberOfHighRatedBooks: Int
					}
				`,
			},
			&action.AddDoc{
				CollectionID: 0,
				Doc: `{
					"name":	"John Grisham"
				}`,
			},
			&action.AddDoc{
				CollectionID: 0,
				Doc: `{
					"name":	"Cornelia Funke"
				}`,
			},
			&action.AddDoc{
				CollectionID: 1,
				DocMap: map[string]any{
					"name":      "Painted House",
					"rating":    4.9,
					"pages":     400,
					"_authorID": testUtils.NewDocIndex(0, 0),
				},
			},
			&action.AddDoc{
				CollectionID: 1,
				DocMap: map[string]any{
					"name":      "A Time for Mercy",
					"rating":    4.5,
					"pages":     500,
					"_authorID": testUtils.NewDocIndex(0, 0),
				},
			},
			&action.AddDoc{
				CollectionID: 1,
				DocMap: map[string]any{
					"name":      "Theif Lord",
					"rating":    4.8,
					"pages":     300,
					"_authorID": testUtils.NewDocIndex(0, 1),
				},
			},
			&action.Request{
				Request: `query {
							AuthorView {
								name
								numberOfHighRatedBooks
							}
						}`,
				Results: map[string]any{
					"AuthorView": []map[string]any{
						{
							"name":                   "John Grisham",
							"numberOfHighRatedBooks": 1,
						},
						{
							"name":                   "Cornelia Funke",
							"numberOfHighRatedBooks": 0,
						},
					},
				},
				NonOrderedResults: true,
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}
