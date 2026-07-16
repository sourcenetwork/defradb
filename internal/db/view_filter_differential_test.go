// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package db

import (
	"context"
	"fmt"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/immutable"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/request"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/defradb/internal/dataflow"
	"github.com/sourcenetwork/defradb/internal/db/id"
	"github.com/sourcenetwork/defradb/internal/views"
)

func TestIncrementalRootFilterMatchesDirectPlannerQuery(t *testing.T) {
	ctx := context.Background()
	database, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer database.Close()

	_, err = database.AddCollection(ctx, `
		type FilterUser {
			name: String
			age: Int
			guard: String
			payload: JSON
		}
	`)
	require.NoError(t, err)
	collection, err := database.GetCollectionByName(ctx, "FilterUser")
	require.NoError(t, err)

	documents := make([]*client.Document, 4)
	for index, raw := range []string{
		`{"name":"Ada","age":42,"guard":"keep","payload":{"member":null}}`,
		`{"name":"Grace","age":30,"guard":"drop","payload":{}}`,
		`{"name":"Lin","age":50,"guard":"keep","payload":{"member":"blocked"}}`,
		`{"name":"Bob","age":41,"guard":"drop"}`,
	} {
		documents[index], err = client.NewDocFromJSON(ctx, []byte(raw), collection.Version())
		require.NoError(t, err)
		require.NoError(t, collection.AddDocument(ctx, documents[index]))
	}

	cases := []struct {
		name          string
		graphqlFilter string
		filter        request.Filter
	}{
		{
			name:          "selected scalar",
			graphqlFilter: `{name: {_eq: "Ada"}}`,
			filter: request.Filter{Conditions: map[string]any{
				"name": map[string]any{"_eq": "Ada"},
			}},
		},
		{
			name:          "filter-only scalar",
			graphqlFilter: `{age: {_gt: 40}}`,
			filter: request.Filter{Conditions: map[string]any{
				"age": map[string]any{"_gt": int64(40)},
			}},
		},
		{
			name: "alias and logical nesting",
			graphqlFilter: `{
				_and: [
					{_alias: {display: {_eq: "Ada"}}},
					{_or: [{guard: {_eq: "keep"}}, {_not: {age: {_lt: 40}}}]}
				]
			}`,
			filter: request.Filter{Conditions: map[string]any{
				request.FilterOpAnd: []any{
					map[string]any{request.AliasFieldName: map[string]any{
						"display": map[string]any{"_eq": "Ada"},
					}},
					map[string]any{request.FilterOpOr: []any{
						map[string]any{"guard": map[string]any{"_eq": "keep"}},
						map[string]any{request.FilterOpNot: map[string]any{
							"age": map[string]any{"_lt": int64(40)},
						}},
					}},
				},
			}},
		},
		{
			name:          "JSON explicit nil and missing",
			graphqlFilter: `{payload: {member: {_neq: "blocked"}}}`,
			filter: request.Filter{Conditions: map[string]any{
				"payload": map[string]any{
					"member": map[string]any{"_neq": "blocked"},
				},
			}},
		},
		{
			name:          "document ID",
			graphqlFilter: fmt.Sprintf(`{_docID: {_eq: %q}}`, documents[1].ID().String()),
			filter: request.Filter{Conditions: map[string]any{
				request.DocIDFieldName: map[string]any{"_eq": documents[1].ID().String()},
			}},
		},
	}

	entries := differentialEntries(t, ctx, database, collection, documents)
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			direct := directFilterRows(t, ctx, database, testCase.graphqlFilter)
			plan := differentialPlan(t, collection.Version(), testCase.filter)
			state := newDifferentialTraceState()
			require.Len(t, plan.Circuit.Inputs, 1)
			var sourceID dataflow.SourceID
			for id := range plan.Circuit.Inputs {
				sourceID = id
			}
			require.NoError(t, plan.Circuit.Step(ctx, map[dataflow.SourceID]dataflow.Delta{
				sourceID: {Entries: entries},
			}, state))

			incremental := make(map[string]string)
			for _, entry := range entries {
				outcome, err := plan.Assemble(ctx, entry.DocID, state)
				require.NoError(t, err)
				if outcome == nil {
					continue
				}
				require.Nil(t, outcome.EvaluationError)
				require.NotNil(t, outcome.Row)
				require.Len(t, outcome.Row.Fields, 2)
				docID, ok := outcome.Row.Fields[0].(string)
				require.True(t, ok)
				display, ok := outcome.Row.Fields[1].(string)
				require.True(t, ok)
				incremental[docID] = display
			}
			require.Equal(t, direct, incremental)
		})
	}
}

func directFilterRows(t *testing.T, ctx context.Context, database *DB, filter string) map[string]string {
	t.Helper()
	result := database.ExecRequest(ctx, fmt.Sprintf(
		`query { FilterUser(filter: %s) { _docID display: name } }`, filter,
	))
	require.Empty(t, result.GQL.Errors)
	data, ok := result.GQL.Data.(map[string]any)
	require.True(t, ok)
	rawRows, ok := data["FilterUser"].([]map[string]any)
	if !ok {
		rows, isSlice := data["FilterUser"].([]any)
		require.True(t, isSlice)
		rawRows = make([]map[string]any, len(rows))
		for index, row := range rows {
			rawRows[index], ok = row.(map[string]any)
			require.True(t, ok)
		}
	}

	mapped := make(map[string]string, len(rawRows))
	for _, row := range rawRows {
		docID, ok := row[request.DocIDFieldName].(string)
		require.True(t, ok)
		display, ok := row["display"].(string)
		require.True(t, ok)
		mapped[docID] = display
	}
	return mapped
}

func differentialPlan(t *testing.T, source client.CollectionVersion, filter request.Filter) *views.Plan {
	t.Helper()
	query := request.Select{
		Field: request.Field{Name: source.Name},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Field{Name: request.DocIDFieldName},
			&request.Field{Name: "name", Alias: immutable.Some("display")},
		}},
	}
	query.Filter = immutable.Some(filter)
	plan, err := views.Compile(client.CollectionVersion{
		Name:         "FilterUserView",
		VersionID:    "filter-user-view-v1",
		CollectionID: "filter-user-view",
		Query:        immutable.Some(client.QuerySource{Query: query}),
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "display", Kind: client.FieldKind_STRING},
		},
		IsMaterialized: true,
		IsIncremental:  true,
	}, map[string]client.CollectionVersion{source.Name: source}, nil)
	require.NoError(t, err)
	return plan
}

func differentialEntries(
	t *testing.T,
	ctx context.Context,
	database *DB,
	collection client.Collection,
	documents []*client.Document,
) []dataflow.Entry {
	t.Helper()
	txn, err := database.NewTxn(true)
	require.NoError(t, err)
	defer txn.Discard()
	txnCtx := InitContext(ctx, txn)
	collectionShortID, err := id.GetCollectionShortID(txnCtx, collection.CollectionID())
	require.NoError(t, err)

	mapping := core.NewDocumentMapping()
	for index, field := range collection.Version().Fields {
		mapping.Add(index, field.Name)
	}
	entries := make([]dataflow.Entry, len(documents))
	for index, document := range documents {
		docShortID, found, err := id.GetDocShortID(
			txnCtx,
			collectionShortID,
			document.ID().String(),
		)
		require.NoError(t, err)
		require.True(t, found)
		row, err := core.DocFromClient(document, mapping)
		require.NoError(t, err)
		row.CollectionVersionID = collection.Version().VersionID
		entries[index] = dataflow.Entry{
			DocID:      []byte(document.ID().String()),
			DocShortID: docShortID,
			Row:        row,
			Sign:       dataflow.Add,
		}
	}
	return entries
}

type differentialTraceKey struct {
	trace      dataflow.TraceID
	key        string
	docShortID uint64
}

type differentialTraceState struct {
	entries map[differentialTraceKey]dataflow.Entry
}

func newDifferentialTraceState() *differentialTraceState {
	return &differentialTraceState{entries: map[differentialTraceKey]dataflow.Entry{}}
}

func (s *differentialTraceState) Get(
	trace dataflow.TraceID,
	key []byte,
	docShortID uint64,
) (dataflow.Entry, bool, error) {
	entry, ok := s.entries[differentialTraceKey{trace: trace, key: string(key), docShortID: docShortID}]
	return entry, ok, nil
}

func (s *differentialTraceState) Scan(trace dataflow.TraceID, key []byte) dataflow.Iterator {
	entries := make([]dataflow.Entry, 0)
	for storedKey, entry := range s.entries {
		if storedKey.trace == trace && storedKey.key == string(key) {
			entries = append(entries, entry)
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].DocShortID < entries[j].DocShortID })
	return &differentialTraceIterator{entries: entries, index: -1}
}

func (s *differentialTraceState) Apply(trace dataflow.TraceID, entry dataflow.Entry) error {
	key := differentialTraceKey{trace: trace, key: string(entry.Key), docShortID: entry.DocShortID}
	if entry.Sign == dataflow.Remove {
		delete(s.entries, key)
	} else {
		s.entries[key] = entry
	}
	return nil
}

type differentialTraceIterator struct {
	entries []dataflow.Entry
	index   int
}

func (i *differentialTraceIterator) Next() (bool, error) {
	i.index++
	return i.index < len(i.entries), nil
}

func (i *differentialTraceIterator) Value() dataflow.Entry {
	return i.entries[i.index]
}

func (i *differentialTraceIterator) Close() error {
	return nil
}
