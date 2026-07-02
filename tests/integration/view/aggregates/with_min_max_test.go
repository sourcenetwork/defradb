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

func TestView_AggregateMinAndMaxOfChildFloatField(t *testing.T) {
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
						minRating: MIN(books: {field: rating})
						maxRating: MAX(books: {field: rating})
					}
				`,
				SDL: `
					type AuthorView @materialized(if: false) {
						name: String
						minRating: Float
						maxRating: Float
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
								minRating
								maxRating
							}
						}`,
				Results: map[string]any{
					"AuthorView": []map[string]any{
						{
							"name":      "John Grisham",
							"minRating": 4.5,
							"maxRating": 4.9,
						},
						{
							"name":      "Cornelia Funke",
							"minRating": 4.8,
							"maxRating": 4.8,
						},
					},
				},
				NonOrderedResults: true,
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_AggregateMinAndMaxOfChildIntField(t *testing.T) {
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
						minPages: MIN(books: {field: pages})
						maxPages: MAX(books: {field: pages})
					}
				`,
				SDL: `
					type AuthorView @materialized(if: false) {
						name: String
						minPages: Int
						maxPages: Int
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
								minPages
								maxPages
							}
						}`,
				Results: map[string]any{
					"AuthorView": []map[string]any{
						{
							"name":     "John Grisham",
							"minPages": int64(400),
							"maxPages": int64(500),
						},
						{
							"name":     "Cornelia Funke",
							"minPages": int64(300),
							"maxPages": int64(300),
						},
					},
				},
				NonOrderedResults: true,
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}
