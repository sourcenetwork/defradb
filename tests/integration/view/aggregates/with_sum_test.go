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

func TestView_AggregateSumOfChildFloatField(t *testing.T) {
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
						totalRating: SUM(books: {field: rating})
					}
				`,
				SDL: `
					type AuthorView @materialized(if: false) {
						name: String
						totalRating: Float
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
								totalRating
							}
						}`,
				Results: map[string]any{
					"AuthorView": []map[string]any{
						{
							"name":        "John Grisham",
							"totalRating": 9.4,
						},
						{
							"name":        "Cornelia Funke",
							"totalRating": 4.8,
						},
					},
				},
				NonOrderedResults: true,
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_AggregateSumOfChildIntField(t *testing.T) {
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
						totalPages: SUM(books: {field: pages})
					}
				`,
				SDL: `
					type AuthorView @materialized(if: false) {
						name: String
						totalPages: Int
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
								totalPages
							}
						}`,
				Results: map[string]any{
					"AuthorView": []map[string]any{
						{
							"name":       "John Grisham",
							"totalPages": int64(900),
						},
						{
							"name":       "Cornelia Funke",
							"totalPages": int64(300),
						},
					},
				},
				NonOrderedResults: true,
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}
