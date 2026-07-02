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

package similarity

import (
	"testing"

	"github.com/sourcenetwork/defradb/tests/action"
	testUtils "github.com/sourcenetwork/defradb/tests/integration"
)

// The skipped tests in this package document the intended (oracle) behaviour of SIMILARITY
// within view queries. The expected values are proven by the equivalent non-view tests in
// tests/integration/query/simple/with_similarity_test.go.
//
// They are currently skipped because any view whose query contains SIMILARITY panics with
// `index out of range [0] with length 0` when the stored query is re-mapped (cacheless query
// time, or materialized refresh time). The stored view query round-trips through JSON and
// ChildSelect.UnmarshalJSON (client/request/select.go) deserializes a Similarity selection
// as a plain Field, dropping its Vector and Target.

func TestView_SimilarityWithFloat32Source(t *testing.T) {
	t.Skip("SIMILARITY in view query panics on both view types: Similarity lost in stored-query deserialization")

	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{
				SDL: `
					type User {
						name: String
						pointsList: [Float32!]
					}
				`,
			},
			&action.AddView{
				Query: `
					User {
						name
						sim: SIMILARITY(pointsList: {vector: [1, 2, 0]})
					}
				`,
				SDL: `
					type UserView @materialized(if: false) {
						name: String
						sim: Float
					}
				`,
			},
			&action.AddDoc{
				DocMap: map[string]any{
					"name":       "John",
					"pointsList": []float32{2, 4, 1},
				},
			},
			&action.Request{
				Request: `
					query {
						UserView {
							name
							sim
						}
					}
				`,
				Results: map[string]any{
					"UserView": []map[string]any{
						{
							"name": "John",
							"sim":  float64(10),
						},
					},
				},
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_SimilarityWithIntSource(t *testing.T) {
	t.Skip("SIMILARITY in view query panics on both view types: Similarity lost in stored-query deserialization")

	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{
				SDL: `
					type User {
						name: String
						pointsList: [Int!]
					}
				`,
			},
			&action.AddView{
				Query: `
					User {
						name
						sim: SIMILARITY(pointsList: {vector: [1, 2, 0]})
					}
				`,
				SDL: `
					type UserView @materialized(if: false) {
						name: String
						sim: Float
					}
				`,
			},
			&action.AddDoc{
				DocMap: map[string]any{
					"name":       "John",
					"pointsList": []int64{2, 4, 1},
				},
			},
			&action.Request{
				Request: `
					query {
						UserView {
							name
							sim
						}
					}
				`,
				Results: map[string]any{
					"UserView": []map[string]any{
						{
							"name": "John",
							"sim":  float64(10),
						},
					},
				},
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_SimilarityWithFloat64Source(t *testing.T) {
	t.Skip("SIMILARITY in view query panics on both view types: Similarity lost in stored-query deserialization")

	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{
				SDL: `
					type User {
						name: String
						pointsList: [Float64!]
					}
				`,
			},
			&action.AddView{
				Query: `
					User {
						name
						sim: SIMILARITY(pointsList: {vector: [1, 2, 0]})
					}
				`,
				SDL: `
					type UserView @materialized(if: false) {
						name: String
						sim: Float
					}
				`,
			},
			&action.AddDoc{
				DocMap: map[string]any{
					"name":       "John",
					"pointsList": []float64{2, 4, 1},
				},
			},
			&action.Request{
				Request: `
					query {
						UserView {
							name
							sim
						}
					}
				`,
				Results: map[string]any{
					"UserView": []map[string]any{
						{
							"name": "John",
							"sim":  float64(10),
						},
					},
				},
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

func TestView_SimilarityMultipleDocs(t *testing.T) {
	t.Skip("SIMILARITY in view query panics on both view types: Similarity lost in stored-query deserialization")

	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{
				SDL: `
					type User {
						name: String
						pointsList: [Int!]
					}
				`,
			},
			&action.AddView{
				Query: `
					User {
						name
						sim: SIMILARITY(pointsList: {vector: [1, 2, 0]})
					}
				`,
				SDL: `
					type UserView @materialized(if: false) {
						name: String
						sim: Float
					}
				`,
			},
			&action.AddDoc{
				DocMap: map[string]any{
					"name":       "John",
					"pointsList": []int64{2, 4, 1},
				},
			},
			&action.AddDoc{
				DocMap: map[string]any{
					"name":       "Bob",
					"pointsList": []int64{1, 1, 1},
				},
			},
			&action.AddDoc{
				DocMap: map[string]any{
					"name":       "Alice",
					"pointsList": []int64{4, 5, 3},
				},
			},
			&action.Request{
				Request: `
					query {
						UserView {
							name
							sim
						}
					}
				`,
				Results: map[string]any{
					"UserView": []map[string]any{
						{
							"name": "John",
							"sim":  float64(10),
						},
						{
							"name": "Bob",
							"sim":  float64(3),
						},
						{
							"name": "Alice",
							"sim":  float64(14),
						},
					},
				},
				NonOrderedResults: true,
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}

// The expected error mirrors the unaliased-aggregate precedent
// (TestView_OneToManyWithCount_Errors), however it is unverified as the
// deserialization panic occurs before any aggregate-target validation.
func TestView_SimilarityUnaliased_Errors(t *testing.T) {
	t.Skip("SIMILARITY in view query panics on both view types: Similarity lost in stored-query deserialization")

	test := testUtils.TestCase{
		Actions: []any{
			&action.AddCollection{
				SDL: `
					type User {
						name: String
						pointsList: [Int!]
					}
				`,
			},
			&action.AddView{
				Query: `
					User {
						name
						SIMILARITY(pointsList: {vector: [1, 2, 0]})
					}
				`,
				SDL: `
					type UserView @materialized(if: false) {
						name: String
						SIMILARITY: Float
					}
				`,
			},
			&action.AddDoc{
				DocMap: map[string]any{
					"name":       "John",
					"pointsList": []int64{2, 4, 1},
				},
			},
			&action.Request{
				Request: `
					query {
						UserView {
							name
							SIMILARITY
						}
					}
				`,
				ExpectedError: "aggregate must be provided with a property to aggregate",
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}
