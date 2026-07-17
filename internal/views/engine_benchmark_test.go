// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package views

import (
	"context"
	"fmt"
	"testing"

	badgerds "github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/corekv"
	"github.com/sourcenetwork/corekv/badger"
	"github.com/sourcenetwork/corekv/leveldb"
	"github.com/sourcenetwork/corekv/memory"

	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/keys"
)

type viewBenchmarkBackend struct {
	name string
	open func(testing.TB) corekv.TxnStore
}

func viewBenchmarkBackends() []viewBenchmarkBackend {
	return []viewBenchmarkBackend{
		{
			name: "memory",
			open: func(testing.TB) corekv.TxnStore {
				return memory.NewDatastore(context.Background())
			},
		},
		{
			name: "badger",
			open: func(t testing.TB) corekv.TxnStore {
				store, err := badger.NewDatastore("", badgerds.DefaultOptions("").WithInMemory(true).WithLogger(nil))
				require.NoError(t, err)
				return store
			},
		},
		{
			name: "leveldb",
			open: func(t testing.TB) corekv.TxnStore {
				store, err := leveldb.NewDatastore(t.TempDir(), nil)
				require.NoError(t, err)
				return store
			},
		},
	}
}

func BenchmarkViewDirtyPutCommit(b *testing.B) {
	for _, backend := range viewBenchmarkBackends() {
		b.Run(backend.name, func(b *testing.B) {
			root := backend.open(b)
			defer func() { require.NoError(b, root.Close()) }()
			value := mustEncodeDirty(b, engineStoreDirty(1, 1, 1, "doc"))
			b.ReportAllocs()
			b.ResetTimer()
			for index := 0; index < b.N; index++ {
				txn := root.NewTxn(false)
				store := datastore.SystemstoreFrom(txn)
				require.NoError(b, store.Set(
					context.Background(),
					keys.NewViewDirtyKey(uint64(index+1), 0).Bytes(),
					value,
				))
				require.NoError(b, txn.Commit())
			}
		})
	}
}

func BenchmarkViewDrainAndAssembly(b *testing.B) {
	for _, backend := range viewBenchmarkBackends() {
		b.Run(backend.name, func(b *testing.B) {
			harness := newViewBenchmarkHarness(b, backend)
			runnable := engineStoreFilteredPlan(b, 10)
			harness.source[engineDocRef{collection: 7, document: 1}] =
				engineStoreDocument("doc-1", 20, "Ada", "ignored")
			harness.seedDirty(1, 0, engineStoreDirty(1, 1, 1, "doc-1"))
			request := StepRequest{Plans: []RunnablePlan{runnable}}
			b.ReportAllocs()
			b.ResetTimer()
			for index := 0; index < b.N; index++ {
				reader := harness.openReader()
				request.Reader = reader
				result, err := DrainStep(context.Background(), request)
				require.NoError(b, err)
				require.NoError(b, reader.Close())
				require.NotEmpty(b, result.Mutations)
			}
		})
	}
}

func BenchmarkViewContinuationFanout(b *testing.B) {
	for _, backend := range viewBenchmarkBackends() {
		b.Run(backend.name, func(b *testing.B) {
			harness := newViewBenchmarkHarness(b, backend)
			runnable := engineAffectedRunnable()
			seedViewBenchmarkFanout(b, harness, runnable, 64)
			request := StepRequest{
				Mode: StepModeContinuationsOnly, Plans: []RunnablePlan{runnable},
				Budget: StepBudget{MaxEntries: 64},
			}
			b.ReportMetric(64, "fanout-docs")
			b.ReportAllocs()
			b.ResetTimer()
			for index := 0; index < b.N; index++ {
				reader := harness.openReader()
				request.Reader = reader
				result, err := DrainStep(context.Background(), request)
				require.NoError(b, err)
				require.NoError(b, reader.Close())
				require.NotEmpty(b, result.Mutations)
			}
		})
	}
}

func BenchmarkViewBackfill(b *testing.B) {
	for _, backend := range viewBenchmarkBackends() {
		b.Run(backend.name, func(b *testing.B) {
			harness := newViewBenchmarkHarness(b, backend)
			runnable := engineStoreFilteredPlan(b, 10)
			state := engineViewState(runnable, 0, 0)
			stateValue, err := EncodeViewState(state)
			require.NoError(b, err)
			harness.apply(StepResult{Mutations: []Mutation{{
				Key: keys.NewViewStateKey(runnable.ViewShortID).Bytes(), Value: stateValue,
			}}})
			runnable.State = &state
			harness.source[engineDocRef{collection: 7, document: 1}] =
				engineStoreDocument("doc-1", 20, "Ada", "ignored")
			request := BackfillRequest{
				Plan: runnable,
				Candidates: []BackfillCandidate{{
					CollectionShortID: 7, DocShortID: 1, ContinuationGeneration: [16]byte{1},
				}},
			}
			b.ReportAllocs()
			b.ResetTimer()
			for index := 0; index < b.N; index++ {
				reader := harness.openReader()
				request.Reader = reader
				result, err := BackfillStep(context.Background(), request)
				require.NoError(b, err)
				require.NoError(b, reader.Close())
				require.NotEmpty(b, result.Mutations)
			}
		})
	}
}

func BenchmarkViewServeRow(b *testing.B) {
	for _, backend := range viewBenchmarkBackends() {
		b.Run(backend.name, func(b *testing.B) {
			root := backend.open(b)
			defer func() { require.NoError(b, root.Close()) }()
			rowKey := keys.NewViewRowKey(10, 1, []byte("doc-1")).Bytes()
			value, err := EncodeRowOutcome(RowOutcome{
				DocShortID: 1,
				Row: &core.Doc{
					Fields: core.DocFields{"doc-1", "Ada"}, CollectionVersionID: "view-v1",
				},
			})
			require.NoError(b, err)
			txn := root.NewTxn(false)
			require.NoError(b, datastore.SystemstoreFrom(txn).Set(context.Background(), rowKey, value))
			require.NoError(b, txn.Commit())
			b.ReportAllocs()
			b.ResetTimer()
			for index := 0; index < b.N; index++ {
				txn := root.NewTxn(true)
				stored, err := datastore.SystemstoreFrom(txn).Get(context.Background(), rowKey)
				require.NoError(b, err)
				_, err = DecodeRowOutcomeStrict(stored)
				require.NoError(b, err)
				txn.Discard()
			}
		})
	}
}

func newViewBenchmarkHarness(b *testing.B, backend viewBenchmarkBackend) *engineStoreHarness {
	root := backend.open(b)
	b.Cleanup(func() { require.NoError(b, root.Close()) })
	return &engineStoreHarness{t: b, root: root, source: engineStoreSource{}}
}

func seedViewBenchmarkFanout(
	b *testing.B,
	harness *engineStoreHarness,
	runnable RunnablePlan,
	fanout int,
) {
	workID, err := dirtyAffectedWorkID([16]byte{9}, 0)
	require.NoError(b, err)
	workValue, err := EncodeAffectedWork(AffectedWork{
		OriginDocShortID: 1,
		Tasks:            []AffectedTask{{RuleID: 1, Hop: 0, Seed: []byte("leaf")}},
	})
	require.NoError(b, err)
	mutations := []Mutation{{
		Key:   keys.NewViewWorkKey(runnable.ViewShortID, runnable.Epoch, keys.ViewWorkContinuation, workID).Bytes(),
		Value: workValue,
	}}
	for index := 1; index <= fanout; index++ {
		docID := fmt.Sprintf("mid-%d", index)
		record, err := EncodeTraceRecord(TraceRecord{
			DocID: []byte(docID), Row: core.Doc{Fields: core.DocFields{docID, "root"}},
		})
		require.NoError(b, err)
		mutations = append(mutations,
			Mutation{
				Key: keys.NewViewTraceKey(
					runnable.ViewShortID, runnable.Epoch, []byte("reverse"), []byte("leaf"), uint64(index),
				).Bytes(),
				Value: record,
			},
			Mutation{
				Key: keys.NewViewTraceKey(
					runnable.ViewShortID, runnable.Epoch, []byte("mid.base"), []byte(docID), uint64(index),
				).Bytes(),
				Value: record,
			},
		)
	}
	harness.apply(StepResult{Mutations: mutations})
}
