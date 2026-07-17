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

package differential

import (
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/sourcenetwork/immutable"

	"github.com/sourcenetwork/defradb/tests/action"
	testUtils "github.com/sourcenetwork/defradb/tests/integration"
	"github.com/sourcenetwork/defradb/tests/state"
)

const differentialSchema = `
	type Author {
		name: String
		age: Int
		scores: [Int]
		books: [Book]
	}
	type Book {
		title: String
		rating: Int
		author: Author
		publisher: Publisher
	}
	type Publisher {
		name: String
		books: [Book]
	}
`

var checkedInDifferentialSeeds = []int64{71, 72, 73, 74, 75, 76}

type differentialShape struct {
	name               string
	query              string
	incrementalSDL     string
	shadowSDL          string
	incrementalRequest string
	incrementalRoot    string
	shadowRequest      string
	shadowRoot         string
}

func TestView_DifferentialProperty(t *testing.T) {
	steps := propertySteps()
	for _, seed := range propertySeeds() {
		seed := seed
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			shape := differentialShapeForSeed(seed)
			actions := differentialActions(seed, steps, shape)
			testUtils.ExecuteTestCase(t, testUtils.TestCase{
				SupportedMutationTypes: immutable.Some([]state.MutationType{state.CollectionSaveMutationType}),
				SupportedClientTypes:   immutable.Some([]state.ClientType{state.GoClientType}),
				SupportedViewTypes:     immutable.Some([]testUtils.ViewType{testUtils.IncrementalViewType}),
				Actions:                actions,
				SkipChangeDetector:     true,
			})
		})
	}
}

func differentialActions(seed int64, steps int, shape differentialShape) []any {
	actions := []any{
		&action.AddCollection{SDL: differentialSchema},
		&action.AddView{Query: shape.query, SDL: shape.incrementalSDL},
		&action.AddShadowView{Name: shape.shadowRoot, Query: shape.query, SDL: shape.shadowSDL},
		&action.AddDoc{CollectionID: 0, Doc: `{"name":"Alpha","age":20,"scores":[1,2,3]}`, DoNotWaitForEvent: true},
		&action.AddDoc{CollectionID: 0, Doc: `{"name":"Beta","age":20,"scores":[4,5]}`, DoNotWaitForEvent: true},
		&action.AddDoc{CollectionID: 0, Doc: `{"name":"Amber","scores":[]}`, DoNotWaitForEvent: true},
		&action.AddDoc{CollectionID: 2, Doc: `{"name":"Press A"}`, DoNotWaitForEvent: true},
		&action.AddDoc{CollectionID: 2, Doc: `{"name":"Press B"}`, DoNotWaitForEvent: true},
		&action.AddDoc{CollectionID: 1, Doc: `{"title":"One","rating":1,"_authorID":"{{.DocID0_0}}","_publisherID":"{{.DocID2_0}}"}`, DoNotWaitForEvent: true},
		&action.AddDoc{CollectionID: 1, Doc: `{"title":"Two","rating":3,"_authorID":"{{.DocID0_0}}","_publisherID":"{{.DocID2_0}}"}`, DoNotWaitForEvent: true},
		&action.AddDoc{CollectionID: 1, Doc: `{"title":"Three","rating":5,"_authorID":"{{.DocID0_1}}","_publisherID":"{{.DocID2_1}}"}`, DoNotWaitForEvent: true},
	}
	// Checking every prefix makes the reported step the shortest failing mutation prefix.
	compare := func(step int) {
		actions = append(actions, &action.CompareViewResults{
			IncrementalRequest: shape.incrementalRequest,
			IncrementalRoot:    shape.incrementalRoot,
			ShadowRequest:      shape.shadowRequest,
			ShadowRoot:         shape.shadowRoot,
			Seed:               seed,
			Step:               step,
		})
	}
	compare(0)

	bookAlive := []bool{true, true, true}
	transactionID := 0
	random := rand.New(rand.NewSource(seed))
	for step := 1; step <= steps; step++ {
		operation := step - 1
		if operation >= 10 {
			operation = random.Intn(10)
		}
		switch operation {
		case 0:
			author := random.Intn(3)
			age := random.Intn(4) * 10
			actions = append(actions, &action.UpdateDoc{
				CollectionID:         0,
				DocID:                author,
				Doc:                  fmt.Sprintf(`{"age":%d,"scores":[%d,%d]}`, age, age-2, age+1),
				SkipLocalUpdateEvent: true,
			})
		case 1:
			book := firstLiveBook(bookAlive)
			if book >= 0 {
				author := random.Intn(3)
				actions = append(actions, &action.UpdateDoc{
					CollectionID:         1,
					DocID:                book,
					Doc:                  fmt.Sprintf(`{"_authorID":"{{.DocID0_%d}}"}`, author),
					SkipLocalUpdateEvent: true,
				})
			}
		case 2:
			book := firstLiveBook(bookAlive)
			if book >= 0 {
				actions = append(actions, &action.UpdateDoc{
					CollectionID:         1,
					DocID:                book,
					Doc:                  fmt.Sprintf(`{"rating":%d}`, random.Intn(7)-1),
					SkipLocalUpdateEvent: true,
				})
			}
		case 3:
			author := random.Intn(3)
			actions = append(actions,
				&action.UpdateDoc{
					NodeID:               immutable.Some(0),
					CollectionID:         0,
					DocID:                author,
					Doc:                  fmt.Sprintf(`{"name":"Txn-%d-%d"}`, seed, step),
					TransactionID:        immutable.Some(transactionID),
					SkipLocalUpdateEvent: true,
				},
				&action.CommitTransaction{TransactionID: transactionID},
			)
			transactionID++
		case 4:
			actions = append(actions, &action.ConcurrentRequests{Requests: []string{
				`mutation { update_Author(docID: "{{.DocID0_0}}", input: {age: 31}) { _docID } }`,
				`mutation { update_Author(docID: "{{.DocID0_1}}", input: {age: 41}) { _docID } }`,
			}})
		case 5:
			book := firstLiveBook(bookAlive)
			if book >= 0 {
				actions = append(actions,
					testUtils.DeleteDoc{
						CollectionID:  1,
						DocID:         book,
						TransactionID: immutable.Some(transactionID),
					},
					&action.CommitTransaction{TransactionID: transactionID},
				)
				transactionID++
				bookAlive[book] = false
			}
		case 6:
			author := random.Intn(3)
			actions = append(actions, &action.AddDoc{
				CollectionID:      1,
				DoNotWaitForEvent: true,
				Doc: fmt.Sprintf(
					`{"title":"Added-%d-%d","rating":%d,"_authorID":"{{.DocID0_%d}}","_publisherID":"{{.DocID2_%d}}"}`,
					seed,
					step,
					random.Intn(7)-1,
					author,
					random.Intn(2),
				),
			})
			bookAlive = append(bookAlive, true)
		case 7:
			actions = append(actions, &action.Truncate{CollectionIndex: 1})
			for index := range bookAlive {
				bookAlive[index] = false
			}
		case 8:
			actions = append(actions, &action.AddDoc{
				CollectionID:      1,
				DoNotWaitForEvent: true,
				Doc: fmt.Sprintf(
					`{"title":"After-truncate-%d-%d","rating":4,"_authorID":"{{.DocID0_2}}","_publisherID":"{{.DocID2_1}}"}`,
					seed,
					step,
				),
			})
			bookAlive = append(bookAlive, true)
		case 9:
			publisher := random.Intn(2)
			actions = append(actions, &action.UpdateDoc{
				CollectionID:         2,
				DocID:                publisher,
				Doc:                  fmt.Sprintf(`{"name":"Press-%d-%d"}`, seed, step),
				SkipLocalUpdateEvent: true,
			})
		}
		compare(step)
	}
	return actions
}

func firstLiveBook(live []bool) int {
	for index, isLive := range live {
		if isLive {
			return index
		}
	}
	return -1
}

func propertySteps() int {
	const boundedSteps = 12
	value := os.Getenv("DEFRA_VIEW_PROPERTY_STEPS")
	if value == "" {
		return boundedSteps
	}
	steps, err := strconv.Atoi(value)
	if err != nil || steps < 1 {
		return boundedSteps
	}
	return steps
}

func propertySeeds() []int64 {
	value := os.Getenv("DEFRA_VIEW_PROPERTY_SEEDS")
	if value == "" {
		return checkedInDifferentialSeeds
	}
	var seeds []int64
	for _, item := range strings.Split(value, ",") {
		seed, err := strconv.ParseInt(strings.TrimSpace(item), 10, 64)
		if err == nil {
			seeds = append(seeds, seed)
		}
	}
	if len(seeds) == 0 {
		return checkedInDifferentialSeeds
	}
	return seeds
}

func mustReplaceShapePart(source, old, replacement string) string {
	if strings.Count(source, old) != 1 {
		panic(fmt.Sprintf("view shape part occurs %d times: %q", strings.Count(source, old), old))
	}
	return strings.Replace(source, old, replacement, 1)
}

func differentialShapeForSeed(seed int64) differentialShape {
	shapes := differentialShapes()
	shapeIndex := seed % int64(len(shapes))
	if shapeIndex < 0 {
		shapeIndex += int64(len(shapes))
	}
	shape := shapes[shapeIndex]
	if (seed/3)%2 == 0 {
		return shape
	}
	switch shape.name {
	case "projection_relation":
		shape.query = mustReplaceShapePart(shape.query, "{ title rating }", "{ title rating publisher { name } }")
		shape.incrementalSDL = mustReplaceShapePart(shape.incrementalSDL, "interface DifferentialProjectionBook { title: String rating: Int }", "interface DifferentialProjectionBook { title: String rating: Int publisher: DifferentialProjectionPublisher }\n"+
			"interface DifferentialProjectionPublisher { name: String }")
		shape.shadowSDL = mustReplaceShapePart(shape.shadowSDL, "interface ShadowProjectionBook { title: String rating: Int }", "interface ShadowProjectionBook { title: String rating: Int publisher: ShadowProjectionPublisher }\n"+
			"interface ShadowProjectionPublisher { name: String }")
		shape.incrementalRequest = mustReplaceShapePart(shape.incrementalRequest, "books { title rating }", "books { title rating publisher { name } }")
		shape.shadowRequest = mustReplaceShapePart(shape.shadowRequest, "books { title rating }", "books { title rating publisher { name } }")
	case "aggregates":
		shape.query = mustReplaceShapePart(shape.query, "rating: {_gt: 1}", "rating: {_lt: 4}")
	case "grouped":
		shape.query = mustReplaceShapePart(shape.query, "groupBy: [age]", "groupBy: [age, name]")
		shape.query = mustReplaceShapePart(shape.query, "\n\t\t\t\tage\n", "\n\t\t\t\tage\n\t\t\t\tname\n")
		shape.incrementalSDL = mustReplaceShapePart(shape.incrementalSDL, "age: Int", "age: Int\n\t\t\t\t\tname: String")
		shape.shadowSDL = mustReplaceShapePart(shape.shadowSDL, "age: Int", "age: Int\n\t\t\t\t\tname: String")
		shape.incrementalRequest = mustReplaceShapePart(shape.incrementalRequest, "{ age ", "{ age name ")
		shape.shadowRequest = mustReplaceShapePart(shape.shadowRequest, "{ age ", "{ age name ")
	}
	return shape
}

func differentialShapes() []differentialShape {
	return []differentialShape{
		{
			name:  "projection_relation",
			query: `Author(filter: {age: {_gt: -1}}) { identifier: _docID displayName: name age books(filter: {rating: {_gt: 1}}) { title rating } }`,
			incrementalSDL: `
				type DifferentialProjection @materialized(if: false) {
					identifier: ID
					displayName: String
					age: Int
					books: [DifferentialProjectionBook]
				}
				interface DifferentialProjectionBook { title: String rating: Int }
			`,
			shadowSDL: `
				type ShadowProjection @materialized(if: false) {
					identifier: ID
					displayName: String
					age: Int
					books: [ShadowProjectionBook]
				}
				interface ShadowProjectionBook { title: String rating: Int }
			`,
			incrementalRequest: `query { DifferentialProjection { identifier displayName age books { title rating } } }`,
			incrementalRoot:    "DifferentialProjection",
			shadowRequest:      `query { ShadowProjection { identifier displayName age books { title rating } } }`,
			shadowRoot:         "ShadowProjection",
		},
		{
			name: "aggregates",
			query: `Author {
				identifier: _docID
				displayName: name
				scoreCount: COUNT(scores: {})
				scoreSum: SUM(scores: {})
				scoreAverage: AVG(scores: {})
				scoreMinimum: MIN(scores: {})
				scoreMaximum: MAX(scores: {})
				bookCount: COUNT(books: {filter: {rating: {_gt: 1}}})
			}`,
			incrementalSDL: `
				type DifferentialAggregate @materialized(if: false) {
					identifier: ID
					displayName: String
					scoreCount: Int
					scoreSum: Int
					scoreAverage: Float
					scoreMinimum: Int
					scoreMaximum: Int
					bookCount: Int
				}
			`,
			shadowSDL: `
				type ShadowAggregate @materialized(if: false) {
					identifier: ID
					displayName: String
					scoreCount: Int
					scoreSum: Int
					scoreAverage: Float
					scoreMinimum: Int
					scoreMaximum: Int
					bookCount: Int
				}
			`,
			incrementalRequest: `query { DifferentialAggregate { identifier displayName scoreCount scoreSum scoreAverage scoreMinimum scoreMaximum bookCount } }`,
			incrementalRoot:    "DifferentialAggregate",
			shadowRequest:      `query { ShadowAggregate { identifier displayName scoreCount scoreSum scoreAverage scoreMinimum scoreMaximum bookCount } }`,
			shadowRoot:         "ShadowAggregate",
		},
		{
			name: "grouped",
			query: `Author(groupBy: [age]) {
				age
				memberCount: COUNT(GROUP: {})
				ageSum: SUM(GROUP: {field: age})
				members: GROUP(filter: {name: {_like: "A%"}}) { identifier: _docID displayName: name }
			}`,
			incrementalSDL: `
				type DifferentialGroup @materialized(if: false) {
					age: Int
					memberCount: Int
					ageSum: Int
					members: [DifferentialGroupMember]
				}
				interface DifferentialGroupMember { identifier: ID displayName: String }
			`,
			shadowSDL: `
				type ShadowGroup @materialized(if: false) {
					age: Int
					memberCount: Int
					ageSum: Int
					members: [ShadowGroupMember]
				}
				interface ShadowGroupMember { identifier: ID displayName: String }
			`,
			incrementalRequest: `query { DifferentialGroup { age memberCount ageSum members { identifier displayName } } }`,
			incrementalRoot:    "DifferentialGroup",
			shadowRequest:      `query { ShadowGroup { age memberCount ageSum members { identifier displayName } } }`,
			shadowRoot:         "ShadowGroup",
		},
	}
}
