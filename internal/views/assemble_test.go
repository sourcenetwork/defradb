// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package views_test

import (
	"context"
	"fmt"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/request"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/defradb/internal/dataflow"
	"github.com/sourcenetwork/defradb/internal/planner/mapper"
	"github.com/sourcenetwork/defradb/internal/views"
	"github.com/sourcenetwork/immutable"
)

func TestAssembleRootTraceCardinality(t *testing.T) {
	plan := assemblyPlan(t, nil, []request.Selection{&request.Field{Name: "name"}}, []string{
		request.DocIDFieldName, "name",
	})

	t.Run("no trace", func(t *testing.T) {
		outcome, err := plan.Assemble(context.Background(), []byte("root"), newAssemblyStateStore())
		require.NoError(t, err)
		require.Nil(t, outcome)
	})

	t.Run("one trace", func(t *testing.T) {
		state := newAssemblyStateStore()
		stepAssemblyRows(t, plan, state, assemblyEntry(7, "root", "author", int64(42), "Ada", "other", "keep", nil, "unused"))

		outcome, err := plan.Assemble(context.Background(), []byte("root"), state)
		require.NoError(t, err)
		require.Equal(t, uint64(7), outcome.DocShortID)
		require.Equal(t, core.DocFields{"root", "Ada"}, outcome.Row.Fields)
		require.Equal(t, "view-v1", outcome.Row.CollectionVersionID)
	})

	t.Run("trace identity mismatch", func(t *testing.T) {
		var trace dataflow.TraceID
		for _, node := range plan.Circuit.Nodes {
			if arrange, ok := node.(dataflow.Arrange); ok {
				trace = arrange.Trace
				break
			}
		}
		require.NotEmpty(t, trace)
		state := newAssemblyStateStore()
		entry := assemblyEntry(7, "other", "author", int64(42), "Ada", "other", "keep", nil, "unused")
		entry.Key = []byte("root")
		require.NoError(t, state.Apply(trace, entry))

		outcome, err := plan.Assemble(context.Background(), []byte("root"), state)
		require.Nil(t, outcome)
		require.ErrorIs(t, err, views.ErrCorruptViewState)
	})

	t.Run("duplicate corruption", func(t *testing.T) {
		state := newAssemblyStateStore()
		stepAssemblyRows(t, plan, state,
			assemblyEntry(7, "root", "author", int64(42), "Ada", "other", "keep", nil, "unused"),
			assemblyEntry(8, "root", "author", int64(42), "Grace", "other", "keep", nil, "unused"),
		)

		outcome, err := plan.Assemble(context.Background(), []byte("root"), state)
		require.Nil(t, outcome)
		require.ErrorContains(t, err, "root trace contains multiple rows")
		require.ErrorIs(t, err, views.ErrCorruptViewState)
	})

	t.Run("canonically encoded short trace", func(t *testing.T) {
		encoded, err := views.EncodeTraceRecord(views.TraceRecord{
			DocID: []byte("short"),
			Row: core.Doc{
				Fields:              core.DocFields{"short"},
				CollectionVersionID: "root-v1",
			},
		})
		require.NoError(t, err)
		decoded, err := views.DecodeTraceRecord(encoded)
		require.NoError(t, err)

		var trace dataflow.TraceID
		for _, node := range plan.Circuit.Nodes {
			if arrange, ok := node.(dataflow.Arrange); ok {
				trace = arrange.Trace
				break
			}
		}
		require.NotEmpty(t, trace)
		state := newAssemblyStateStore()
		require.NoError(t, state.Apply(trace, dataflow.Entry{
			Key:        decoded.DocID,
			DocID:      decoded.DocID,
			DocShortID: 9,
			Row:        decoded.Row,
			Sign:       dataflow.Add,
		}))

		outcome, err := plan.Assemble(context.Background(), decoded.DocID, state)
		require.Nil(t, outcome)
		require.ErrorContains(t, err, "root trace row has 1 fields, source schema requires 8")
	})
}

func TestAssembleRequiresViewDocIDAtInternalSlot(t *testing.T) {
	plan := assemblyPlan(t, nil, []request.Selection{&request.Field{Name: "name"}}, []string{
		"name", request.DocIDFieldName,
	})
	state := newAssemblyStateStore()
	stepAssemblyRows(t, plan, state, assemblyEntry(
		7, "root", "author", int64(42), "Ada", "other", "keep", nil, "unused",
	))

	outcome, err := plan.Assemble(context.Background(), []byte("root"), state)
	require.Nil(t, outcome)
	require.ErrorContains(t, err, "view schema must have \"_docID\" at position 0")
}

func TestAssembleFiltersBeforeProjectingInViewSchemaOrder(t *testing.T) {
	filter := request.Filter{Conditions: map[string]any{
		request.FilterOpAnd: []any{
			map[string]any{request.AliasFieldName: map[string]any{
				"display": map[string]any{connorEqual: "Ada"},
			}},
			map[string]any{request.FilterOpOr: []any{
				map[string]any{"guard": map[string]any{connorEqual: "keep"}},
				map[string]any{request.FilterOpNot: map[string]any{
					request.ToFieldID("author"): map[string]any{connorEqual: "blocked"},
				}},
			}},
			map[string]any{request.DocIDFieldName: map[string]any{"_neq": "blocked-id"}},
			map[string]any{"payload": map[string]any{
				"status": map[string]any{connorEqual: "ready"},
			}},
		},
	}}
	selections := []request.Selection{
		&request.Field{Name: "name", Alias: immutable.Some("display")},
		&request.Field{Name: request.DocIDFieldName, Alias: immutable.Some("identifier")},
		&request.Field{Name: "age", Alias: immutable.Some("ageOut")},
		&request.Field{Name: request.ToFieldID("author"), Alias: immutable.Some("authorID")},
		&request.Field{Name: "other", Alias: immutable.Some("queryOnly")},
	}
	plan := assemblyPlan(t, &filter, selections, []string{
		request.DocIDFieldName, "ageOut", "authorID", "display", "identifier", "sdlOnly",
	})
	state := newAssemblyStateStore()
	stepAssemblyRows(t, plan, state, assemblyEntry(
		9,
		"root",
		"blocked",
		int64(42),
		"Ada",
		"dropped",
		"keep",
		map[string]any{"status": "ready"},
		"not projected",
	))

	outcome, err := plan.Assemble(context.Background(), []byte("root"), state)
	require.NoError(t, err)
	require.NotNil(t, outcome)
	require.Equal(t, uint64(9), outcome.DocShortID)
	require.Equal(t, core.DocFields{"root", int64(42), "blocked", "Ada", "root", nil}, outcome.Row.Fields,
		"output uses the root identity at the internal slot, assigns aliases, and leaves SDL-only fields nil")
	require.Equal(t, "view-v1", outcome.Row.CollectionVersionID)

	state = newAssemblyStateStore()
	stepAssemblyRows(t, plan, state, assemblyEntry(
		10,
		"filtered",
		"blocked",
		int64(42),
		"Ada",
		"dropped",
		"drop",
		map[string]any{"status": "ready"},
		"not projected",
	))
	outcome, err = plan.Assemble(context.Background(), []byte("filtered"), state)
	require.NoError(t, err)
	require.Nil(t, outcome, "a filter-only dependency must decide inclusion before output projection")
}

func TestAssembleFilterResolutionAndNilSemantics(t *testing.T) {
	t.Run("schema name beats colliding alias", func(t *testing.T) {
		filter := request.Filter{Conditions: map[string]any{
			"name": map[string]any{connorEqual: "real name"},
		}}
		plan := assemblyPlan(t, &filter, []request.Selection{
			&request.Field{Name: "other", Alias: immutable.Some("name")},
		}, []string{request.DocIDFieldName, "name"})
		state := newAssemblyStateStore()
		stepAssemblyRows(t, plan, state, assemblyEntry(
			11, "root", "author", int64(1), "real name", "aliased value", "guard", nil, "unused",
		))

		outcome, err := plan.Assemble(context.Background(), []byte("root"), state)
		require.NoError(t, err)
		require.Equal(t, core.DocFields{"root", "aliased value"}, outcome.Row.Fields)
	})

	t.Run("JSON explicit nil differs from missing", func(t *testing.T) {
		filter := request.Filter{Conditions: map[string]any{
			"payload": map[string]any{
				"member": map[string]any{"_neq": "blocked"},
			},
		}}
		plan := assemblyPlan(t, &filter, []request.Selection{&request.Field{Name: "name"}}, []string{
			request.DocIDFieldName, "name",
		})
		state := newAssemblyStateStore()
		stepAssemblyRows(t, plan, state,
			assemblyEntry(12, "explicit", "author", int64(1), "explicit", "other", "guard", map[string]any{"member": nil}, "unused"),
			assemblyEntry(13, "missing", "author", int64(1), "missing", "other", "guard", map[string]any{}, "unused"),
		)

		explicit, err := plan.Assemble(context.Background(), []byte("explicit"), state)
		require.NoError(t, err)
		require.Equal(t, "explicit", explicit.Row.Fields[1])
		missing, err := plan.Assemble(context.Background(), []byte("missing"), state)
		require.NoError(t, err)
		require.Nil(t, missing)
	})

	t.Run("typed JSON nested explicit nil differs from missing", func(t *testing.T) {
		filter := request.Filter{Conditions: map[string]any{
			"payload": map[string]any{
				"outer": map[string]any{
					"member": map[string]any{"_neq": "blocked"},
				},
			},
		}}
		plan := assemblyPlan(t, &filter, []request.Selection{&request.Field{Name: "name"}}, []string{
			request.DocIDFieldName, "name",
		})
		explicitJSON, err := client.NewJSON(map[string]any{
			"outer": map[string]any{"member": nil},
		})
		require.NoError(t, err)
		missingJSON, err := client.NewJSON(map[string]any{
			"outer": map[string]any{},
		})
		require.NoError(t, err)
		state := newAssemblyStateStore()
		stepAssemblyRows(t, plan, state,
			assemblyEntry(15, "typed-explicit", "author", int64(1), "explicit", "other", "guard", explicitJSON, "unused"),
			assemblyEntry(16, "typed-missing", "author", int64(1), "missing", "other", "guard", missingJSON, "unused"),
		)

		explicit, err := plan.Assemble(context.Background(), []byte("typed-explicit"), state)
		require.NoError(t, err)
		require.Equal(t, "explicit", explicit.Row.Fields[1])
		missing, err := plan.Assemble(context.Background(), []byte("typed-missing"), state)
		require.NoError(t, err)
		require.Nil(t, missing)
	})

	t.Run("JSON property stays dynamic on schema-name collision", func(t *testing.T) {
		filter := request.Filter{Conditions: map[string]any{
			"payload": map[string]any{
				"name": map[string]any{connorEqual: "JSON name"},
			},
		}}
		plan := assemblyPlan(t, &filter, []request.Selection{&request.Field{Name: "name"}}, []string{
			request.DocIDFieldName, "name",
		})
		state := newAssemblyStateStore()
		stepAssemblyRows(t, plan, state, assemblyEntry(
			14, "root", "author", int64(1), "root name", "other", "guard",
			map[string]any{"name": "JSON name"}, "unused",
		))

		outcome, err := plan.Assemble(context.Background(), []byte("root"), state)
		require.NoError(t, err)
		require.Equal(t, "root name", outcome.Row.Fields[1])
	})

	t.Run("filter error is recoverable", func(t *testing.T) {
		filter := request.Filter{Conditions: map[string]any{
			request.AliasFieldName: map[string]any{
				"unknown": map[string]any{connorEqual: "value"},
			},
		}}
		plan := assemblyPlan(t, &filter, []request.Selection{&request.Field{Name: "name"}}, []string{
			request.DocIDFieldName, "name",
		})
		state := newAssemblyStateStore()
		stepAssemblyRows(t, plan, state, assemblyEntry(
			14, "root", "author", int64(1), "Ada", "other", "guard", nil, "unused",
		))

		outcome, err := plan.Assemble(context.Background(), []byte("root"), state)
		require.NoError(t, err)
		require.Nil(t, outcome.Row)
		require.Equal(t, uint64(14), outcome.DocShortID)
		require.Equal(t, &views.EvaluationError{
			Code:    "filter_evaluation_failed",
			Path:    []string{request.FilterClause},
			Details: map[string]any{"error": "field or alias not found. Name: unknown"},
		}, outcome.EvaluationError)
	})
}

func TestCompiledFilterMatchesPlannerMapper(t *testing.T) {
	indexes := assemblyIndexes()
	mapping := core.NewDocumentMapping()
	for name, index := range indexes {
		mapping.Add(index, name)
	}
	mapping.RenderKeys = append(mapping.RenderKeys, core.RenderKey{Index: indexes["name"], Key: "display"})

	entry := assemblyEntry(
		1, "root", "author", int64(42), "Ada", "other", "keep", map[string]any{"member": nil}, "unused",
	)
	cases := map[string]request.Filter{
		"pass": {Conditions: map[string]any{
			request.FilterOpAnd: []any{
				map[string]any{request.AliasFieldName: map[string]any{"display": map[string]any{connorEqual: "Ada"}}},
				map[string]any{"age": map[string]any{"_gt": int64(40)}},
			},
		}},
		"fail": {Conditions: map[string]any{"age": map[string]any{connorEqual: int64(0)}}},
		"JSON nil": {Conditions: map[string]any{
			"payload": map[string]any{"member": map[string]any{"_neq": "blocked"}},
		}},
		"error": {Conditions: map[string]any{
			request.AliasFieldName: map[string]any{"unknown": map[string]any{connorEqual: "value"}},
		}},
	}

	for name, filter := range cases {
		t.Run(name, func(t *testing.T) {
			expectedMatch, expectedErr := mapper.RunFilter(entry.Row, mapper.ToFilter(filter, mapping))
			plan := assemblyPlan(t, &filter, []request.Selection{
				&request.Field{Name: "name", Alias: immutable.Some("display")},
			}, []string{request.DocIDFieldName, "display"})
			state := newAssemblyStateStore()
			stepAssemblyRows(t, plan, state, entry)
			outcome, actualErr := plan.Assemble(context.Background(), entry.DocID, state)
			require.NoError(t, actualErr)

			if expectedErr != nil {
				require.NotNil(t, outcome)
				require.NotNil(t, outcome.EvaluationError)
				require.Equal(t, expectedErr.Error(), outcome.EvaluationError.Details["error"])
				return
			}
			require.Equal(t, expectedMatch, outcome != nil)
			if outcome != nil {
				require.NotNil(t, outcome.Row)
				require.Nil(t, outcome.EvaluationError)
			}
		})
	}
}

func TestAssembleDeepMixedRelationsInShortIDOrderAndHealing(t *testing.T) {
	author, book, publisher, bookOutput, publisherOutput := relationAssemblyCollections()
	query := request.Select{
		Field: request.Field{Name: author.Name},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Select{Field: request.Field{Name: "books"}, ChildSelect: request.ChildSelect{Fields: []request.Selection{
				&request.Field{Name: "title"},
				&request.Select{Field: request.Field{Name: "publisher"}, ChildSelect: request.ChildSelect{Fields: []request.Selection{
					&request.Field{Name: "name"},
				}}},
			}}},
		}},
	}
	view := relationAssemblyView(query, []client.CollectionFieldDescription{
		{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
		{Name: "books", Kind: client.NewCollectionKind(bookOutput.CollectionID, true)},
	})
	plan := compileRelationAssemblyPlan(t, view, author, book, publisher, bookOutput, publisherOutput)
	state := newAssemblyStateStore()
	stepAssemblyRole(t, plan, state, "root", versionedAssemblyEntry(10, author.VersionID,
		"author", "Ada", nil,
	))

	empty, err := plan.Assemble(context.Background(), []byte("author"), state)
	require.NoError(t, err)
	require.Equal(t, []core.Doc{}, empty.Row.Fields[1], "a missing to-many relation must be a non-nil empty slice")

	booksRole := "root/s0:5:books"
	stepAssemblyRole(t, plan, state, booksRole,
		versionedAssemblyEntry(30, book.VersionID, "book-2", nil, "author", "second", nil, "publisher-2"),
		versionedAssemblyEntry(20, book.VersionID, "book-1", nil, "author", "first", nil, "publisher-1"),
	)
	publisherRole := booksRole + "/s1:9:publisher"
	stepAssemblyRole(t, plan, state, publisherRole,
		versionedAssemblyEntry(50, publisher.VersionID, "publisher-1", "First House"),
	)

	dangling, err := plan.Assemble(context.Background(), []byte("author"), state)
	require.NoError(t, err)
	require.Equal(t, []core.Doc{
		{Fields: core.DocFields{"book-1", "first", core.Doc{Fields: core.DocFields{"publisher-1", "First House"}, CollectionVersionID: publisherOutput.VersionID}}, CollectionVersionID: bookOutput.VersionID},
		{Fields: core.DocFields{"book-2", "second", nil}, CollectionVersionID: bookOutput.VersionID},
	}, dangling.Row.Fields[1], "children must be ordered by document short ID and dangling to-one targets must be nil")

	stepAssemblyRole(t, plan, state, publisherRole,
		versionedAssemblyEntry(40, publisher.VersionID, "publisher-2", "Second House"),
	)
	healed, err := plan.Assemble(context.Background(), []byte("author"), state)
	require.NoError(t, err)
	require.IsType(t, []core.Doc{}, healed.Row.Fields[1])
	books, ok := healed.Row.Fields[1].([]core.Doc)
	require.True(t, ok)
	require.IsType(t, core.Doc{}, books[0].Fields[2])
	firstPublisher, ok := books[0].Fields[2].(core.Doc)
	require.True(t, ok)
	require.Equal(t, "First House", firstPublisher.Fields[1])
	require.IsType(t, core.Doc{}, books[1].Fields[2])
	secondPublisher, ok := books[1].Fields[2].(core.Doc)
	require.True(t, ok)
	require.Equal(t, "Second House", secondPublisher.Fields[1], "later target insertion must heal")
}

func TestAssembleHiddenRelationFilterIsIndependentOfRepeatedSelectedChildren(t *testing.T) {
	author, book, publisher, bookOutput, publisherOutput := relationAssemblyCollections()
	visibleFilter := request.Filter{Conditions: map[string]any{
		"title": map[string]any{connorEqual: "other"},
	}}
	query := request.Select{
		Field: request.Field{Name: author.Name},
		ChildSelect: request.ChildSelect{
			Fields: []request.Selection{
				&request.Select{
					Field:       request.Field{Name: "books", Alias: immutable.Some("visible")},
					ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Field{Name: "title"}}},
					Filterable:  request.Filterable{Filter: immutable.Some(visibleFilter)},
				},
				&request.Select{
					Field:       request.Field{Name: "books", Alias: immutable.Some("all")},
					ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Field{Name: "title"}}},
				},
			},
		},
		Filterable: request.Filterable{Filter: immutable.Some(request.Filter{Conditions: map[string]any{
			"books": map[string]any{"title": map[string]any{connorEqual: "wanted"}},
		}})},
	}
	view := relationAssemblyView(query, []client.CollectionFieldDescription{
		{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
		{Name: "visible", Kind: client.NewCollectionKind(bookOutput.CollectionID, true)},
		{Name: "all", Kind: client.NewCollectionKind(bookOutput.CollectionID, true)},
	})
	plan := compileRelationAssemblyPlan(t, view, author, book, publisher, bookOutput, publisherOutput)
	state := newAssemblyStateStore()
	stepAssemblyRole(t, plan, state, "root", versionedAssemblyEntry(1, author.VersionID, "author", "Ada", nil))
	children := []dataflow.Entry{
		versionedAssemblyEntry(20, book.VersionID, "wanted", nil, "author", "wanted", nil, nil),
		versionedAssemblyEntry(10, book.VersionID, "other", nil, "author", "other", nil, nil),
	}
	stepAssemblyRole(t, plan, state, "root/s0:5:books", children...)
	stepAssemblyRole(t, plan, state, "root/s1:5:books", children...)
	stepAssemblyRole(t, plan, state, "root/f5:books", children...)

	outcome, err := plan.Assemble(context.Background(), []byte("author"), state)
	require.NoError(t, err)
	require.NotNil(t, outcome, "the hidden unfiltered role must satisfy the ancestor filter")
	require.Equal(t, []core.Doc{
		{Fields: core.DocFields{"other", "other", nil}, CollectionVersionID: bookOutput.VersionID},
	}, outcome.Row.Fields[1], "a selected child's filter must prune only that occurrence")
	require.Equal(t, []core.Doc{
		{Fields: core.DocFields{"other", "other", nil}, CollectionVersionID: bookOutput.VersionID},
		{Fields: core.DocFields{"wanted", "wanted", nil}, CollectionVersionID: bookOutput.VersionID},
	}, outcome.Row.Fields[2], "repeated aliases must retain independent roles and filters")
}

func TestAssembleToOneBothFKDirectionsAndDuplicateReverseTrace(t *testing.T) {
	left := client.CollectionVersion{
		Name: "Left", VersionID: "left-v1", CollectionID: "left", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "name", Kind: client.FieldKind_STRING},
			{Name: request.ToFieldID("right"), Kind: client.FieldKind_DocID, IsPrimary: true, RelationName: immutable.Some("pair")},
			{Name: "right", Kind: client.NewCollectionKind("right", false), IsPrimary: true, RelationName: immutable.Some("pair")},
		},
	}
	right := client.CollectionVersion{
		Name: "Right", VersionID: "right-v1", CollectionID: "right", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "name", Kind: client.FieldKind_STRING},
			{Name: "left", Kind: client.NewCollectionKind(left.CollectionID, false), RelationName: immutable.Some("pair")},
		},
	}
	output := client.CollectionVersion{
		Name: "PairOutput", VersionID: "pair-output-v1", CollectionID: "pair-output", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "name", Kind: client.FieldKind_STRING},
		},
	}

	tests := []struct {
		name         string
		root         client.CollectionVersion
		child        client.CollectionVersion
		relation     string
		rootEntry    dataflow.Entry
		childEntries []dataflow.Entry
	}{
		{
			name: "parent carries FK", root: left, child: right, relation: "right",
			rootEntry:    versionedAssemblyEntry(1, left.VersionID, "left", "Left", "right", nil),
			childEntries: []dataflow.Entry{versionedAssemblyEntry(2, right.VersionID, "right", "Right", nil)},
		},
		{
			name: "child carries FK", root: right, child: left, relation: "left",
			rootEntry:    versionedAssemblyEntry(1, right.VersionID, "right", "Right", nil),
			childEntries: []dataflow.Entry{versionedAssemblyEntry(2, left.VersionID, "left", "Left", "right", nil)},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			query := request.Select{
				Field: request.Field{Name: test.root.Name},
				ChildSelect: request.ChildSelect{Fields: []request.Selection{
					&request.Select{Field: request.Field{Name: test.relation}, ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Field{Name: "name"}}}},
				}},
			}
			view := relationAssemblyView(query, []client.CollectionFieldDescription{
				{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
				{Name: test.relation, Kind: client.NewCollectionKind(output.CollectionID, false)},
			})
			plan := compileRelationAssemblyPlan(t, view, test.root, test.child, output)
			state := newAssemblyStateStore()
			stepAssemblyRole(t, plan, state, "root", test.rootEntry)

			missing, err := plan.Assemble(context.Background(), test.rootEntry.DocID, state)
			require.NoError(t, err)
			require.Nil(t, missing.Row.Fields[1])

			childRole := "root/s0:" + fmt.Sprint(len(test.relation)) + ":" + test.relation
			stepAssemblyRole(t, plan, state, childRole, test.childEntries[0])
			healed, err := plan.Assemble(context.Background(), test.rootEntry.DocID, state)
			require.NoError(t, err)
			require.IsType(t, core.Doc{}, healed.Row.Fields[1])
			childDoc, ok := healed.Row.Fields[1].(core.Doc)
			require.True(t, ok)
			require.Equal(t, test.child.Name, childDoc.Fields[1])
			if test.name == "child carries FK" {
				stepAssemblyRole(t, plan, state, childRole,
					versionedAssemblyEntry(3, left.VersionID, "other-left", "Other", "right", nil),
				)
				corrupt, err := plan.Assemble(context.Background(), test.rootEntry.DocID, state)
				require.Nil(t, corrupt)
				require.ErrorIs(t, err, views.ErrCorruptViewState)
			}
		})
	}
}

func TestAssembleReverseToOneIntoSameOutputSchema(t *testing.T) {
	left := client.CollectionVersion{
		Name: "LeftHand", VersionID: "left-v1", CollectionID: "left", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: request.ToFieldID("holding"), Kind: client.FieldKind_DocID, IsPrimary: true, RelationName: immutable.Some("left-right")},
			{Name: "name", Kind: client.FieldKind_STRING},
			{Name: "holding", Kind: client.NewCollectionKind("right", false), IsPrimary: true, RelationName: immutable.Some("left-right")},
			{Name: "heldBy", Kind: client.NewCollectionKind("right", false), RelationName: immutable.Some("right-left")},
		},
	}
	right := client.CollectionVersion{
		Name: "RightHand", VersionID: "right-v1", CollectionID: "right", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: request.ToFieldID("holding"), Kind: client.FieldKind_DocID, IsPrimary: true, RelationName: immutable.Some("right-left")},
			{Name: "name", Kind: client.FieldKind_STRING},
			{Name: "holding", Kind: client.NewCollectionKind("left", false), IsPrimary: true, RelationName: immutable.Some("right-left")},
			{Name: "heldBy", Kind: client.NewCollectionKind("left", false), RelationName: immutable.Some("left-right")},
		},
	}
	query := request.Select{
		Field: request.Field{Name: left.Name},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Field{Name: "name"},
			&request.Select{Field: request.Field{Name: "heldBy"}, ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Field{Name: "name"}}}},
		}},
	}
	view := relationAssemblyView(query, []client.CollectionFieldDescription{
		{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
		{Name: request.ToFieldID("holding"), Kind: client.FieldKind_DocID},
		{Name: "name", Kind: client.FieldKind_STRING},
		{Name: "holding", Kind: client.NewSelfKind("", false), IsPrimary: true, RelationName: immutable.Some("hand")},
		{Name: "heldBy", Kind: client.NewSelfKind("", false), RelationName: immutable.Some("hand")},
	})
	view.Name = "HandView"
	view.IsActive = true
	plan := compileRelationAssemblyPlan(t, view, left, right)
	state := newAssemblyStateStore()
	stepAssemblyRole(t, plan, state, "root",
		versionedAssemblyEntry(1, left.VersionID, "left", nil, "Left hand", nil, nil),
	)
	stepAssemblyRole(t, plan, state, "root/s1:6:heldBy",
		versionedAssemblyEntry(2, right.VersionID, "right", "left", "Right hand", nil, nil),
	)

	outcome, err := plan.Assemble(context.Background(), []byte("left"), state)
	require.NoError(t, err)
	require.Equal(t, core.DocFields{
		"left", nil, "Left hand", nil,
		core.Doc{Fields: core.DocFields{"right", nil, "Right hand", nil, nil}, CollectionVersionID: view.VersionID},
	}, outcome.Row.Fields)
}

func TestAssembleFiniteSelfRolesAndHealing(t *testing.T) {
	employee := client.CollectionVersion{
		Name: "Employee", VersionID: "employee-v1", CollectionID: "employee", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: request.ToFieldID("manager"), Kind: client.FieldKind_DocID, IsPrimary: true, RelationName: immutable.Some("org")},
			{Name: "manager", Kind: client.NewSelfKind("", false), IsPrimary: true, RelationName: immutable.Some("org")},
			{Name: "reports", Kind: client.NewSelfKind("", true), RelationName: immutable.Some("org")},
			{Name: "name", Kind: client.FieldKind_STRING},
		},
	}
	query := request.Select{
		Field: request.Field{Name: employee.Name},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Field{Name: "name"},
			&request.Select{Field: request.Field{Name: "manager", Alias: immutable.Some("boss")}, ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Field{Name: "name"}}}},
			&request.Select{Field: request.Field{Name: "reports"}, ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Field{Name: "name"}}}},
		}},
	}
	view := relationAssemblyView(query, []client.CollectionFieldDescription{
		{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
		{Name: "name", Kind: client.FieldKind_STRING},
		{Name: "boss", Kind: client.NewCollectionKind("relation-view", false)},
		{Name: "reports", Kind: client.NewCollectionKind("relation-view", true)},
	})
	view.CollectionID = "relation-view"
	view.IsActive = true
	plan := compileRelationAssemblyPlan(t, view, employee, view)
	state := newAssemblyStateStore()
	stepAssemblyRole(t, plan, state, "root",
		versionedAssemblyEntry(1, employee.VersionID, "employee", "boss", nil, nil, "Employee"),
	)

	dangling, err := plan.Assemble(context.Background(), []byte("employee"), state)
	require.NoError(t, err)
	require.Nil(t, dangling.Row.Fields[2])
	require.Equal(t, []core.Doc{}, dangling.Row.Fields[3])

	stepAssemblyRole(t, plan, state, "root/s1:7:manager",
		versionedAssemblyEntry(2, employee.VersionID, "boss", nil, nil, nil, "Boss"),
	)
	stepAssemblyRole(t, plan, state, "root/s2:7:reports",
		versionedAssemblyEntry(3, employee.VersionID, "report", "employee", nil, nil, "Report"),
	)
	healed, err := plan.Assemble(context.Background(), []byte("employee"), state)
	require.NoError(t, err)
	require.IsType(t, core.Doc{}, healed.Row.Fields[2])
	boss, ok := healed.Row.Fields[2].(core.Doc)
	require.True(t, ok)
	require.Equal(t, "Boss", boss.Fields[1])
	require.IsType(t, []core.Doc{}, healed.Row.Fields[3])
	reports, ok := healed.Row.Fields[3].([]core.Doc)
	require.True(t, ok)
	require.Equal(t, "Report", reports[0].Fields[1])
}

func TestAssembleRelationTraceCorruption(t *testing.T) {
	author, book, publisher, bookOutput, publisherOutput := relationAssemblyCollections()
	query := request.Select{
		Field: request.Field{Name: author.Name},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Select{Field: request.Field{Name: "books"}, ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Field{Name: "title"}}}},
		}},
	}
	view := relationAssemblyView(query, []client.CollectionFieldDescription{
		{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
		{Name: "books", Kind: client.NewCollectionKind(bookOutput.CollectionID, true)},
	})
	plan := compileRelationAssemblyPlan(t, view, author, book, publisher, bookOutput, publisherOutput)
	arrange, ok := plan.Circuit.Nodes[dataflow.NodeID("e:root/s0:5:books.arrange")].(dataflow.Arrange)
	require.True(t, ok)

	tests := []struct {
		name    string
		entries []dataflow.Entry
	}{
		{
			name: "arrangement FK mismatch",
			entries: []dataflow.Entry{{
				Key: []byte("author"), DocID: []byte("book"), DocShortID: 2, Sign: dataflow.Add,
				Row: core.Doc{Fields: core.DocFields{nil, nil, "other", "title", nil, nil}, CollectionVersionID: book.VersionID},
			}},
		},
		{
			name: "non-string FK",
			entries: []dataflow.Entry{{
				Key: []byte("author"), DocID: []byte("book"), DocShortID: 2, Sign: dataflow.Add,
				Row: core.Doc{Fields: core.DocFields{nil, nil, []byte("author"), "title", nil, nil}, CollectionVersionID: book.VersionID},
			}},
		},
		{
			name: "schema version mismatch",
			entries: []dataflow.Entry{{
				Key: []byte("author"), DocID: []byte("book"), DocShortID: 2, Sign: dataflow.Add,
				Row: core.Doc{Fields: core.DocFields{nil, nil, "author", "title", nil, nil}, CollectionVersionID: "wrong-version"},
			}},
		},
		{
			name: "duplicate trace identity",
			entries: []dataflow.Entry{
				{Key: []byte("author"), DocID: []byte("book"), DocShortID: 2, Sign: dataflow.Add, Row: core.Doc{Fields: core.DocFields{nil, nil, "author", "title", nil, nil}, CollectionVersionID: book.VersionID}},
				{Key: []byte("author"), DocID: []byte("book"), DocShortID: 3, Sign: dataflow.Add, Row: core.Doc{Fields: core.DocFields{nil, nil, "author", "title", nil, nil}, CollectionVersionID: book.VersionID}},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state := newAssemblyStateStore()
			stepAssemblyRole(t, plan, state, "root", versionedAssemblyEntry(1, author.VersionID, "author", "Ada", nil))
			for _, entry := range test.entries {
				require.NoError(t, state.Apply(arrange.Trace, entry))
			}
			outcome, err := plan.Assemble(context.Background(), []byte("author"), state)
			require.Nil(t, outcome)
			require.ErrorIs(t, err, views.ErrCorruptViewState)
		})
	}
}

func TestAssembleAggregateKeepsSelectedRelationFilterIndependent(t *testing.T) {
	author, book, publisher, bookOutput, publisherOutput := relationAssemblyCollections()
	author.Fields = append(author.Fields, client.CollectionFieldDescription{Name: "scores", Kind: client.FieldKind_INT_ARRAY})
	visibleFilter := request.Filter{Conditions: map[string]any{
		"title": map[string]any{connorEqual: "shown"},
	}}
	countFilter := request.Filter{Conditions: map[string]any{
		"title": map[string]any{connorEqual: "counted"},
	}}
	query := request.Select{
		Field: request.Field{Name: author.Name},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Select{
				Field:       request.Field{Name: "books", Alias: immutable.Some("visible")},
				ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Field{Name: "title"}}},
				Filterable:  request.Filterable{Filter: immutable.Some(visibleFilter)},
			},
			&request.Aggregate{
				Field: request.Field{Name: request.CountFieldName, Alias: immutable.Some("total")},
				Targets: []*request.AggregateTarget{
					{HostName: "books", Filterable: request.Filterable{Filter: immutable.Some(countFilter)}},
					{HostName: "scores"},
				},
			},
		}},
	}
	view := relationAssemblyView(query, []client.CollectionFieldDescription{
		{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
		{Name: "visible", Kind: client.NewCollectionKind(bookOutput.CollectionID, true)},
		{Name: "total", Kind: client.FieldKind_INT},
	})
	plan := compileRelationAssemblyPlan(t, view, author, book, publisher, bookOutput, publisherOutput)
	state := newAssemblyStateStore()
	stepAssemblyRole(t, plan, state, "root", versionedAssemblyEntry(
		1,
		author.VersionID,
		"author",
		"Ada",
		nil,
		[]int64{7, 8, 9},
	))
	children := []dataflow.Entry{
		versionedAssemblyEntry(30, book.VersionID, "shown-later", nil, "author", "shown", nil, nil),
		versionedAssemblyEntry(20, book.VersionID, "counted", nil, "author", "counted", nil, nil),
		versionedAssemblyEntry(10, book.VersionID, "shown-first", nil, "author", "shown", nil, nil),
	}
	stepAssemblyRole(t, plan, state, "root/s0:5:books", children...)
	stepAssemblyRole(t, plan, state, "root/a1:t0:5:books", children...)

	outcome, err := plan.Assemble(context.Background(), []byte("author"), state)
	require.NoError(t, err)
	require.Equal(t, uint64(1), outcome.DocShortID)
	require.Equal(t, int(4), outcome.Row.Fields[2], "one independently filtered child plus three inline values")
	visible, ok := outcome.Row.Fields[1].([]core.Doc)
	require.True(t, ok)
	firstVisibleID, ok := visible[0].Fields[core.DocIDFieldIndex].(string)
	require.True(t, ok)
	secondVisibleID, ok := visible[1].Fields[core.DocIDFieldIndex].(string)
	require.True(t, ok)
	require.Equal(
		t,
		[]string{"shown-first", "shown-later"},
		[]string{firstVisibleID, secondVisibleID},
		"the selected occurrence keeps its own filter and document-short-ID order",
	)
}

func TestAssembleGroupedFoldsMembersAndDistinctNilKeys(t *testing.T) {
	source := client.CollectionVersion{
		Name: "Reading", VersionID: "reading-v1", CollectionID: "reading", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "category", Kind: client.FieldKind_NILLABLE_STRING},
			{Name: "include", Kind: client.FieldKind_BOOL},
			{Name: "score", Kind: client.FieldKind_INT},
			{Name: "bonus", Kind: client.FieldKind_INT},
			{Name: "label", Kind: client.FieldKind_STRING},
		},
	}
	memberOutput := client.CollectionVersion{
		Name: "ReadingMember", VersionID: "reading-member-v1", CollectionID: "reading-member", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "label", Kind: client.FieldKind_STRING},
		},
	}
	rootFilter := request.Filter{Conditions: map[string]any{
		request.FilterOpAnd: []any{
			map[string]any{"include": map[string]any{connorEqual: true}},
			map[string]any{request.AliasFieldName: map[string]any{
				"total": map[string]any{"_gt": int64(5)},
			}},
		},
	}}
	memberFilter := request.Filter{Conditions: map[string]any{
		"label": map[string]any{"_neq": "hidden"},
	}}
	countFilter := request.Filter{Conditions: map[string]any{
		"label": map[string]any{"_neq": "skipcount"},
	}}
	groupTarget := func(field string) *request.AggregateTarget {
		return &request.AggregateTarget{HostName: request.GroupFieldName, ChildName: immutable.Some(field)}
	}
	query := request.Select{
		Field:      request.Field{Name: source.Name},
		Groupable:  request.Groupable{GroupBy: immutable.Some(request.GroupBy{Fields: []string{"category"}})},
		Filterable: request.Filterable{Filter: immutable.Some(rootFilter)},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Select{
				Field:       request.Field{Name: request.GroupFieldName, Alias: immutable.Some("members")},
				ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Field{Name: "label"}}},
				Filterable:  request.Filterable{Filter: immutable.Some(memberFilter)},
			},
			&request.Aggregate{
				Field:   request.Field{Name: request.SumFieldName, Alias: immutable.Some("total")},
				Targets: []*request.AggregateTarget{groupTarget("score"), groupTarget("bonus")},
			},
			&request.Aggregate{
				Field:   request.Field{Name: request.AverageFieldName, Alias: immutable.Some("mean")},
				Targets: []*request.AggregateTarget{groupTarget("score")},
			},
			&request.Aggregate{
				Field:   request.Field{Name: request.MinFieldName, Alias: immutable.Some("minimum")},
				Targets: []*request.AggregateTarget{groupTarget("score")},
			},
			&request.Aggregate{
				Field:   request.Field{Name: request.MaxFieldName, Alias: immutable.Some("maximum")},
				Targets: []*request.AggregateTarget{groupTarget("score")},
			},
			&request.Aggregate{
				Field: request.Field{Name: request.CountFieldName, Alias: immutable.Some("counted")},
				Targets: []*request.AggregateTarget{{
					HostName:   request.GroupFieldName,
					Filterable: request.Filterable{Filter: immutable.Some(countFilter)},
				}},
			},
		}},
	}
	view := relationAssemblyView(query, []client.CollectionFieldDescription{
		{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
		{Name: "category", Kind: client.FieldKind_NILLABLE_STRING},
		{Name: "members", Kind: client.NewCollectionKind(memberOutput.CollectionID, true)},
		{Name: "total", Kind: client.FieldKind_INT},
		{Name: "mean", Kind: client.FieldKind_FLOAT64},
		{Name: "minimum", Kind: client.FieldKind_INT},
		{Name: "maximum", Kind: client.FieldKind_INT},
		{Name: "counted", Kind: client.FieldKind_INT},
	})
	plan := compileRelationAssemblyPlan(t, view, source, memberOutput)
	state := newAssemblyStateStore()
	stepAssemblyRole(t, plan, state, "root",
		versionedAssemblyEntry(30, source.VersionID, "nil-hidden", nil, true, int64(2), int64(1), "hidden"),
		versionedAssemblyEntry(20, source.VersionID, "nil-excluded", nil, false, int64(100), int64(100), "excluded"),
		versionedAssemblyEntry(25, source.VersionID, "nil-second", nil, true, int64(1), int64(0), "second"),
		versionedAssemblyEntry(10, source.VersionID, "nil-first", nil, true, int64(4), int64(2), "first"),
		versionedAssemblyEntry(40, source.VersionID, "empty", "", true, int64(6), int64(0), "hidden"),
	)

	groupKeys := map[string][]byte{}
	for storedKey, entry := range state.entries {
		if storedKey.trace == dataflow.TraceID("root.group") {
			groupKeys[string(entry.DocID)] = []byte(storedKey.key)
		}
	}
	nilKey := groupKeys["nil-first"]
	emptyKey := groupKeys["empty"]
	require.NotEqual(t, nilKey, emptyKey, "nil and empty-string group values must encode distinctly")

	nilOutcome, err := plan.Assemble(context.Background(), nilKey, state)
	require.NoError(t, err)
	require.Zero(t, nilOutcome.DocShortID)
	require.Nil(t, nilOutcome.Row.Fields[core.DocIDFieldIndex])
	require.Nil(t, nilOutcome.Row.Fields[1])
	require.Equal(t, int64(10), nilOutcome.Row.Fields[3])
	require.InDelta(t, float64(7)/3, nilOutcome.Row.Fields[4], 0)
	require.Equal(t, int64(1), nilOutcome.Row.Fields[5])
	require.Equal(t, int64(4), nilOutcome.Row.Fields[6])
	require.Equal(t, int(3), nilOutcome.Row.Fields[7])
	members, ok := nilOutcome.Row.Fields[2].([]core.Doc)
	require.True(t, ok)
	firstMemberID, ok := members[0].Fields[core.DocIDFieldIndex].(string)
	require.True(t, ok)
	secondMemberID, ok := members[1].Fields[core.DocIDFieldIndex].(string)
	require.True(t, ok)
	require.Equal(t, []string{"nil-first", "nil-second"}, []string{firstMemberID, secondMemberID})

	emptyOutcome, err := plan.Assemble(context.Background(), emptyKey, state)
	require.NoError(t, err)
	require.Equal(t, "", emptyOutcome.Row.Fields[1])
	require.Equal(t, int64(6), emptyOutcome.Row.Fields[3])
	require.Equal(t, float64(6), emptyOutcome.Row.Fields[4])
	require.Equal(t, int(1), emptyOutcome.Row.Fields[7])
	emptyMembers, ok := emptyOutcome.Row.Fields[2].([]core.Doc)
	require.True(t, ok)
	require.Empty(t, emptyMembers, "an independently filtered GROUP may be empty without deleting its group")
}

func TestAssembleGroupedEmptyFieldListUsesEmptyRowKey(t *testing.T) {
	source := client.CollectionVersion{
		Name: "Item", VersionID: "item-v1", CollectionID: "item", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "value", Kind: client.FieldKind_INT},
		},
	}
	query := request.Select{
		Field:     request.Field{Name: source.Name},
		Groupable: request.Groupable{GroupBy: immutable.Some(request.GroupBy{Fields: []string{}})},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{&request.Aggregate{
			Field:   request.Field{Name: request.CountFieldName, Alias: immutable.Some("counted")},
			Targets: []*request.AggregateTarget{{HostName: request.GroupFieldName}},
		}}},
	}
	view := relationAssemblyView(query, []client.CollectionFieldDescription{
		{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
		{Name: "counted", Kind: client.FieldKind_INT},
	})
	plan := compileRelationAssemblyPlan(t, view, source)
	state := newAssemblyStateStore()
	stepAssemblyRole(t, plan, state, "root",
		versionedAssemblyEntry(2, source.VersionID, "second", int64(2)),
		versionedAssemblyEntry(1, source.VersionID, "first", int64(1)),
	)

	outcome, err := plan.Assemble(context.Background(), []byte{}, state)
	require.NoError(t, err)
	require.Equal(t, int(2), outcome.Row.Fields[1])
}

func relationAssemblyCollections() (
	client.CollectionVersion,
	client.CollectionVersion,
	client.CollectionVersion,
	client.CollectionVersion,
	client.CollectionVersion,
) {
	author := client.CollectionVersion{
		Name: "Author", VersionID: "author-v1", CollectionID: "author", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "name", Kind: client.FieldKind_STRING},
			{Name: "books", Kind: client.NewCollectionKind("book", true), RelationName: immutable.Some("author-books")},
		},
	}
	book := client.CollectionVersion{
		Name: "Book", VersionID: "book-v1", CollectionID: "book", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "author", Kind: client.NewCollectionKind(author.CollectionID, false), IsPrimary: true, RelationName: immutable.Some("author-books")},
			{Name: request.ToFieldID("author"), Kind: client.FieldKind_DocID, IsPrimary: true, RelationName: immutable.Some("author-books")},
			{Name: "title", Kind: client.FieldKind_STRING},
			{Name: "publisher", Kind: client.NewCollectionKind("publisher", false), IsPrimary: true, RelationName: immutable.Some("book-publisher")},
			{Name: request.ToFieldID("publisher"), Kind: client.FieldKind_DocID, IsPrimary: true, RelationName: immutable.Some("book-publisher")},
		},
	}
	publisher := client.CollectionVersion{
		Name: "Publisher", VersionID: "publisher-v1", CollectionID: "publisher", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "name", Kind: client.FieldKind_STRING},
		},
	}
	publisherOutput := client.CollectionVersion{
		Name: "PublisherOutput", VersionID: "publisher-output-v1", CollectionID: "publisher-output", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "name", Kind: client.FieldKind_STRING},
		},
	}
	bookOutput := client.CollectionVersion{
		Name: "BookOutput", VersionID: "book-output-v1", CollectionID: "book-output", IsActive: true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "title", Kind: client.FieldKind_STRING},
			{Name: "publisher", Kind: client.NewCollectionKind(publisherOutput.CollectionID, false)},
		},
	}
	return author, book, publisher, bookOutput, publisherOutput
}

func relationAssemblyView(query request.Select, fields []client.CollectionFieldDescription) client.CollectionVersion {
	return client.CollectionVersion{
		Name: "RelationView", VersionID: "relation-view-v1", CollectionID: "relation-view",
		Query: immutable.Some(client.QuerySource{Query: query}), Fields: fields,
		IsMaterialized: true, IsIncremental: true,
	}
}

func compileRelationAssemblyPlan(
	t *testing.T,
	view client.CollectionVersion,
	collections ...client.CollectionVersion,
) *views.Plan {
	t.Helper()
	sources := make(map[string]client.CollectionVersion, len(collections))
	for _, collection := range collections {
		sources[collection.VersionID] = collection
	}
	plan, err := views.Compile(view, sources, nil)
	require.NoError(t, err)
	return plan
}

func versionedAssemblyEntry(shortID uint64, version string, values ...any) dataflow.Entry {
	entry := assemblyEntry(shortID, values...)
	entry.Row.CollectionVersionID = version
	return entry
}

func stepAssemblyRole(
	t *testing.T,
	plan *views.Plan,
	state *assemblyStateStore,
	role string,
	entries ...dataflow.Entry,
) {
	t.Helper()
	sourceID := dataflow.SourceID(role)
	require.Contains(t, plan.Circuit.Inputs, sourceID)
	require.NoError(t, plan.Circuit.Step(context.Background(), map[dataflow.SourceID]dataflow.Delta{
		sourceID: {Entries: entries},
	}, state))
}

const connorEqual = "_eq"

func assemblyPlan(
	t *testing.T,
	filter *request.Filter,
	selections []request.Selection,
	viewFieldNames []string,
) *views.Plan {
	t.Helper()
	query := request.Select{
		Field:       request.Field{Name: "Root"},
		ChildSelect: request.ChildSelect{Fields: selections},
	}
	if filter != nil {
		query.Filter = immutable.Some(*filter)
	}
	viewFields := make([]client.CollectionFieldDescription, len(viewFieldNames))
	for i, name := range viewFieldNames {
		viewFields[i] = client.CollectionFieldDescription{Name: name, Kind: client.FieldKind_NILLABLE_STRING}
	}
	viewFields[0].Kind = client.FieldKind_DocID
	view := client.CollectionVersion{
		Name: "RootView", VersionID: "view-v1", CollectionID: "view-collection",
		Query: immutable.Some(client.QuerySource{Query: query}), Fields: viewFields,
		IsMaterialized: true, IsIncremental: true,
	}
	source := client.CollectionVersion{
		Name: "Root", VersionID: "root-v1", CollectionID: "root-collection",
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: request.ToFieldID("author"), Kind: client.FieldKind_DocID},
			{Name: "age", Kind: client.FieldKind_INT},
			{Name: "name", Kind: client.FieldKind_STRING},
			{Name: "other", Kind: client.FieldKind_STRING},
			{Name: "guard", Kind: client.FieldKind_STRING},
			{Name: "payload", Kind: client.FieldKind_NILLABLE_JSON},
			{Name: "untouched", Kind: client.FieldKind_STRING},
		},
	}
	plan, err := views.Compile(view, map[string]client.CollectionVersion{source.Name: source}, nil)
	require.NoError(t, err)
	return plan
}

func assemblyIndexes() map[string]int {
	return map[string]int{
		request.DocIDFieldName:      0,
		request.ToFieldID("author"): 1,
		"age":                       2,
		"name":                      3,
		"other":                     4,
		"guard":                     5,
		"payload":                   6,
		"untouched":                 7,
	}
}

func assemblyEntry(shortID uint64, values ...any) dataflow.Entry {
	docID, ok := values[0].(string)
	if !ok {
		panic("assembly entry document ID is not a string")
	}
	return dataflow.Entry{
		DocID:      []byte(docID),
		DocShortID: shortID,
		Row: core.Doc{
			Fields:              core.DocFields(values),
			CollectionVersionID: "root-v1",
		},
		Sign: dataflow.Add,
	}
}

func stepAssemblyRows(t *testing.T, plan *views.Plan, state *assemblyStateStore, entries ...dataflow.Entry) {
	t.Helper()
	require.Len(t, plan.Circuit.Inputs, 1)
	var sourceID dataflow.SourceID
	for id := range plan.Circuit.Inputs {
		sourceID = id
	}
	err := plan.Circuit.Step(context.Background(), map[dataflow.SourceID]dataflow.Delta{
		sourceID: {Entries: entries},
	}, state)
	require.NoError(t, err)
}

type assemblyTraceKey struct {
	trace      dataflow.TraceID
	key        string
	shortDocID uint64
}

type assemblyStateStore struct {
	entries map[assemblyTraceKey]dataflow.Entry
}

func newAssemblyStateStore() *assemblyStateStore {
	return &assemblyStateStore{entries: map[assemblyTraceKey]dataflow.Entry{}}
}

func (s *assemblyStateStore) Get(
	trace dataflow.TraceID,
	key []byte,
	shortDocID uint64,
) (dataflow.Entry, bool, error) {
	entry, ok := s.entries[assemblyTraceKey{trace: trace, key: string(key), shortDocID: shortDocID}]
	return entry, ok, nil
}

func (s *assemblyStateStore) Scan(trace dataflow.TraceID, key []byte) dataflow.Iterator {
	entries := make([]dataflow.Entry, 0)
	for storedKey, entry := range s.entries {
		if storedKey.trace == trace && storedKey.key == string(key) {
			entries = append(entries, entry)
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].DocShortID < entries[j].DocShortID })
	return &assemblyIterator{entries: entries, index: -1}
}

func (s *assemblyStateStore) Apply(trace dataflow.TraceID, entry dataflow.Entry) error {
	key := assemblyTraceKey{trace: trace, key: string(entry.Key), shortDocID: entry.DocShortID}
	if entry.Sign == dataflow.Remove {
		delete(s.entries, key)
	} else {
		s.entries[key] = entry
	}
	return nil
}

type assemblyIterator struct {
	entries []dataflow.Entry
	index   int
}

func (i *assemblyIterator) Next() (bool, error) {
	i.index++
	return i.index < len(i.entries), nil
}

func (i *assemblyIterator) Value() dataflow.Entry {
	return i.entries[i.index]
}

func (i *assemblyIterator) Close() error {
	return nil
}
