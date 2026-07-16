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
