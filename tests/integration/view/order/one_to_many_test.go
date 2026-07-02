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

package order

import (
	"testing"

	"github.com/sourcenetwork/defradb/tests/action"
	testUtils "github.com/sourcenetwork/defradb/tests/integration"
)

func TestView_OrderOneToManyChildOrder(t *testing.T) {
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
						author: Author
					}
				`,
			},
			&action.AddView{
				Query: `
					Author {
						name
						books(order: {rating: ASC}) {
							name
							rating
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
						rating: Float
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
				CollectionID: 1,
				DocMap: map[string]any{
					"name":      "Painted House",
					"rating":    4.9,
					"_authorID": testUtils.NewDocIndex(0, 0),
				},
			},
			&action.AddDoc{
				CollectionID: 1,
				DocMap: map[string]any{
					"name":      "A Time for Mercy",
					"rating":    4.5,
					"_authorID": testUtils.NewDocIndex(0, 0),
				},
			},
			&action.AddDoc{
				CollectionID: 1,
				DocMap: map[string]any{
					"name":      "The Client",
					"rating":    4.7,
					"_authorID": testUtils.NewDocIndex(0, 0),
				},
			},
			&action.Request{
				Request: `query {
							AuthorView {
								name
								books {
									name
									rating
								}
							}
						}`,
				Results: map[string]any{
					"AuthorView": []map[string]any{
						{
							"name": "John Grisham",
							"books": []map[string]any{
								{
									"name":   "A Time for Mercy",
									"rating": 4.5,
								},
								{
									"name":   "The Client",
									"rating": 4.7,
								},
								{
									"name":   "Painted House",
									"rating": 4.9,
								},
							},
						},
					},
				},
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_OrderOneToManyParentAndChildOrder(t *testing.T) {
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
						author: Author
					}
				`,
			},
			&action.AddView{
				Query: `
					Author(order: {name: ASC}) {
						name
						books(order: {rating: DESC}) {
							name
							rating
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
						rating: Float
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
					"_authorID": testUtils.NewDocIndex(0, 0),
				},
			},
			&action.AddDoc{
				CollectionID: 1,
				DocMap: map[string]any{
					"name":      "A Time for Mercy",
					"rating":    4.5,
					"_authorID": testUtils.NewDocIndex(0, 0),
				},
			},
			&action.AddDoc{
				CollectionID: 1,
				DocMap: map[string]any{
					"name":      "Theif Lord",
					"rating":    4.8,
					"_authorID": testUtils.NewDocIndex(0, 1),
				},
			},
			&action.Request{
				Request: `query {
							AuthorView {
								name
								books {
									name
									rating
								}
							}
						}`,
				Results: map[string]any{
					"AuthorView": []map[string]any{
						{
							"name": "Cornelia Funke",
							"books": []map[string]any{
								{
									"name":   "Theif Lord",
									"rating": 4.8,
								},
							},
						},
						{
							"name": "John Grisham",
							"books": []map[string]any{
								{
									"name":   "Painted House",
									"rating": 4.9,
								},
								{
									"name":   "A Time for Mercy",
									"rating": 4.5,
								},
							},
						},
					},
				},
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}
