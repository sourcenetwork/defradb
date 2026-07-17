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
	"bytes"
	"context"
	"errors"
	"testing"

	badgerds "github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/corekv"
	"github.com/sourcenetwork/corekv/badger"
	"github.com/sourcenetwork/corekv/leveldb"
	"github.com/sourcenetwork/corekv/memory"
	"github.com/sourcenetwork/immutable"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/request"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/keys"
)

type engineStoreSource map[engineDocRef]core.Doc

type engineStoreHarness struct {
	t                testing.TB
	root             corekv.TxnStore
	source           engineStoreSource
	snapshotOpen     bool
	writesAfterClose int
	committedBatches int
}

type engineStoreReader struct {
	owner     *engineStoreHarness
	txn       corekv.Txn
	store     corekv.ReaderWriter
	source    engineStoreSource
	iterators []*engineStoreIterator
	closed    bool
}

type engineStoreIterator struct {
	inner  corekv.Iterator
	key    []byte
	value  []byte
	closed bool
}

type engineStoreState struct {
	traces map[string][]byte
	rows   map[string][]byte
	work   map[string][]byte
	dirty  map[string][]byte
}

func TestDrainStepRealStoresConvergeAddUpdateFilterReplayDelete(t *testing.T) {
	forEachEngineStore(t, func(t *testing.T, harness *engineStoreHarness) {
		runnable := engineStoreFilteredPlan(t, 10)
		request := StepRequest{Plans: []RunnablePlan{runnable}}
		ref := engineDocRef{collection: 7, document: 1}
		traceKey := keys.NewViewTraceKey(10, 1, []byte(rootBaseTraceID), []byte("doc-1"), 1).Bytes()
		rowKey := keys.NewViewRowKey(10, 1, []byte("doc-1")).Bytes()

		harness.source[ref] = engineStoreDocument("doc-1", 20, "first", "ignored-1")
		harness.seedDirty(1, 0, engineStoreDirty(1, 1, 1, "doc-1"))
		harness.drainToQuiescence(request)
		assertEngineStoreState(t, harness, engineStoreState{
			traces: map[string][]byte{string(traceKey): mustEncodeTrace(t, engineStoreTrace("doc-1", 20, "first"))},
			rows:   map[string][]byte{string(rowKey): mustEncodeRow(t, engineStoreRow(1, "doc-1", "first"))},
		})

		harness.source[ref] = engineStoreDocument("doc-1", 20, "second", "ignored-1")
		harness.seedDirty(2, 0, engineStoreDirty(2, 1, 1, "doc-1"))
		harness.drainToQuiescence(request)
		selectedState := engineStoreState{
			traces: map[string][]byte{string(traceKey): mustEncodeTrace(t, engineStoreTrace("doc-1", 20, "second"))},
			rows:   map[string][]byte{string(rowKey): mustEncodeRow(t, engineStoreRow(1, "doc-1", "second"))},
		}
		assertEngineStoreState(t, harness, selectedState)

		harness.source[ref] = engineStoreDocument("doc-1", 20, "second", "ignored-2")
		harness.seedDirty(3, 0, engineStoreDirty(3, 1, 1, "doc-1"))
		harness.drainToQuiescence(request)
		assertEngineStoreState(t, harness, selectedState)

		harness.seedDirty(4, 0, engineStoreDirty(4, 1, 1, "doc-1"))
		harness.drainToQuiescence(request)
		assertEngineStoreState(t, harness, selectedState)

		harness.source[ref] = engineStoreDocument("doc-1", 5, "second", "ignored-2")
		harness.seedDirty(5, 0, engineStoreDirty(5, 1, 1, "doc-1"))
		harness.drainToQuiescence(request)
		assertEngineStoreState(t, harness, engineStoreState{
			traces: map[string][]byte{string(traceKey): mustEncodeTrace(t, engineStoreTrace("doc-1", 5, "second"))},
		})

		harness.source[ref] = engineStoreDocument("doc-1", 30, "third", "ignored-2")
		harness.seedDirty(6, 0, engineStoreDirty(6, 1, 1, "doc-1"))
		harness.drainToQuiescence(request)
		assertEngineStoreState(t, harness, engineStoreState{
			traces: map[string][]byte{string(traceKey): mustEncodeTrace(t, engineStoreTrace("doc-1", 30, "third"))},
			rows:   map[string][]byte{string(rowKey): mustEncodeRow(t, engineStoreRow(1, "doc-1", "third"))},
		})

		delete(harness.source, ref)
		harness.seedDirty(7, 0, engineStoreDirty(7, 1, 1, "doc-1"))
		harness.drainToQuiescence(request)
		assertEngineStoreState(t, harness, engineStoreState{})
		require.Positive(t, harness.committedBatches)
		require.Equal(t, harness.committedBatches, harness.writesAfterClose,
			"every atomic write must start after its read snapshot was discarded")
	})
}

func TestDrainStepRealStoresHardBudgetCrashResume(t *testing.T) {
	forEachEngineStore(t, func(t *testing.T, harness *engineStoreHarness) {
		runnable := engineStoreFilteredPlan(t, 10)
		request := StepRequest{Plans: []RunnablePlan{runnable}, Budget: StepBudget{MaxEntries: 1}}
		groupID := [16]byte{9}
		firstDirty := engineStoreDirtyWithGroup(groupID, 2, 1, "doc-1")
		secondDirty := engineStoreDirtyWithGroup(groupID, 2, 2, "doc-2")
		harness.source[engineDocRef{collection: 7, document: 1}] = engineStoreDocument("doc-1", 20, "one", "x")
		harness.source[engineDocRef{collection: 7, document: 2}] = engineStoreDocument("doc-2", 30, "two", "x")
		harness.seedDirty(100, 0, firstDirty)
		harness.seedDirty(100, 1, secondDirty)

		first, committed := harness.drainOnce(request)
		require.True(t, committed)
		require.Equal(t, 1, first.CompletedEntries)
		cursorKey := groupWorkKey(runnable, groupID)
		firstRowWorkKey := keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, []byte("doc-1")).Bytes()
		firstTraceKey := keys.NewViewTraceKey(10, 1, []byte(rootBaseTraceID), []byte("doc-1"), 1).Bytes()
		assertEngineStoreState(t, harness, engineStoreState{
			traces: map[string][]byte{
				string(firstTraceKey): mustEncodeTrace(t, engineStoreTrace("doc-1", 20, "one")),
			},
			work: map[string][]byte{
				string(cursorKey): mustEncodeGroupWork(t, GroupWork{
					Sequence: 100, CaptureGroupID: groupID, GroupSize: 2, NextOrdinal: 1, Phase: GroupWorkIngest,
				}),
				string(firstRowWorkKey): {},
			},
			dirty: map[string][]byte{
				string(keys.NewViewDirtyKey(100, 0).Bytes()): mustEncodeDirty(t, firstDirty),
				string(keys.NewViewDirtyKey(100, 1).Bytes()): mustEncodeDirty(t, secondDirty),
			},
		})

		second, committed := harness.drainOnce(request)
		require.True(t, committed)
		require.Equal(t, 1, second.CompletedEntries)
		work := decodeStoredGroupWork(t, harness, cursorKey)
		require.Equal(t, GroupWorkIngest, work.Phase)
		require.Equal(t, uint32(2), work.NextOrdinal)
		require.Len(t, harness.readPrefix(keys.NewViewWorkKindPrefix(10, 1, keys.ViewWorkRow).Bytes()), 2)

		third, committed := harness.drainOnce(request)
		require.True(t, committed)
		require.Equal(t, 1, third.CompletedEntries)
		work = decodeStoredGroupWork(t, harness, cursorKey)
		require.Equal(t, GroupWorkCleanup, work.Phase)
		require.Zero(t, work.NextOrdinal)

		harness.drainToQuiescence(request)
		secondTraceKey := keys.NewViewTraceKey(10, 1, []byte(rootBaseTraceID), []byte("doc-2"), 2).Bytes()
		firstRowKey := keys.NewViewRowKey(10, 1, []byte("doc-1")).Bytes()
		secondRowKey := keys.NewViewRowKey(10, 1, []byte("doc-2")).Bytes()
		assertEngineStoreState(t, harness, engineStoreState{
			traces: map[string][]byte{
				string(firstTraceKey):  mustEncodeTrace(t, engineStoreTrace("doc-1", 20, "one")),
				string(secondTraceKey): mustEncodeTrace(t, engineStoreTrace("doc-2", 30, "two")),
			},
			rows: map[string][]byte{
				string(firstRowKey):  mustEncodeRow(t, engineStoreRow(1, "doc-1", "one")),
				string(secondRowKey): mustEncodeRow(t, engineStoreRow(2, "doc-2", "two")),
			},
		})
		require.Greater(t, harness.committedBatches, 3)
		require.Equal(t, harness.committedBatches, harness.writesAfterClose,
			"every crash-resume batch must use a reconstructed snapshot closed before commit")
	})
}

func TestDrainStepRealStoresAffectedCursorCrashReplay(t *testing.T) {
	forEachEngineStore(t, func(t *testing.T, harness *engineStoreHarness) {
		runnable := engineAffectedRunnable()
		workID, err := dirtyAffectedWorkID([16]byte{9}, 0)
		require.NoError(t, err)
		workValue, err := EncodeAffectedWork(AffectedWork{
			OriginDocShortID: 77,
			Tasks:            []AffectedTask{{RuleID: 1, Hop: 0, Seed: []byte("leaf")}},
		})
		require.NoError(t, err)
		workKey := keys.NewViewWorkKey(10, 1, keys.ViewWorkContinuation, workID).Bytes()
		reverseKey := keys.NewViewTraceKey(10, 1, []byte("reverse"), []byte("leaf"), 11).Bytes()
		midKey := keys.NewViewTraceKey(10, 1, []byte("mid.base"), []byte("mid"), 11).Bytes()
		harness.apply(StepResult{Mutations: []Mutation{
			{Key: workKey, Value: workValue},
			{Key: reverseKey, Value: mustEncodeTrace(t, TraceRecord{DocID: []byte("mid"), Row: core.Doc{Fields: core.DocFields{"mid", "root"}}})},
			{Key: midKey, Value: mustEncodeTrace(t, TraceRecord{DocID: []byte("mid"), Row: core.Doc{Fields: core.DocFields{"mid", "root"}}})},
		}})
		request := StepRequest{
			Mode:   StepModeContinuationsOnly,
			Plans:  []RunnablePlan{runnable},
			Budget: StepBudget{MaxEntries: 1},
		}

		reader := harness.openReader()
		request.Reader = reader
		beforeCrash, err := DrainStep(context.Background(), request)
		require.NoError(t, err)
		require.NoError(t, reader.Close())
		require.NotEmpty(t, beforeCrash.Mutations)

		replayed, committed := harness.drainOnce(request)
		require.True(t, committed)
		require.Equal(t, beforeCrash.Mutations, replayed.Mutations)
		workRecords := harness.readPrefix(keys.NewViewWorkKindPrefix(10, 1, keys.ViewWorkContinuation).Bytes())
		continued, err := DecodeAffectedWork(workRecords[string(workKey)])
		require.NoError(t, err)
		require.Equal(t, uint64(11), continued.Frames[0].AfterDocShortID)
		require.Contains(t, harness.readPrefix(keys.NewViewWorkKindPrefix(10, 1, keys.ViewWorkRow).Bytes()),
			string(keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, []byte("root")).Bytes()))

		_, committed = harness.drainOnce(request)
		require.True(t, committed)
		require.Empty(t, harness.readPrefix(keys.NewViewWorkKindPrefix(10, 1, keys.ViewWorkContinuation).Bytes()))
	})
}

func TestDrainStepRealStoresGroupedAffectedCursorCrashReplay(t *testing.T) {
	forEachEngineStore(t, func(t *testing.T, harness *engineStoreHarness) {
		runnable := engineGroupedAffectedRunnable()
		workID, err := dirtyAffectedWorkID([16]byte{10}, 0)
		require.NoError(t, err)
		workValue, err := EncodeAffectedWork(AffectedWork{
			OriginDocShortID: 77,
			Tasks:            []AffectedTask{{RuleID: 1, Hop: 0, Seed: []byte("leaf")}},
		})
		require.NoError(t, err)
		workKey := keys.NewViewWorkKey(10, 1, keys.ViewWorkContinuation, workID).Bytes()
		reverseKey := keys.NewViewTraceKey(10, 1, []byte("reverse"), []byte("leaf"), 11).Bytes()
		midKey := keys.NewViewTraceKey(10, 1, []byte("mid.base"), []byte("mid"), 11).Bytes()
		rootKey := keys.NewViewTraceKey(10, 1, []byte(rootBaseTraceID), []byte("root"), 1).Bytes()
		harness.apply(StepResult{Mutations: []Mutation{
			{Key: workKey, Value: workValue},
			{Key: reverseKey, Value: mustEncodeTrace(t, TraceRecord{DocID: []byte("mid"), Row: core.Doc{Fields: core.DocFields{"mid", "root"}}})},
			{Key: midKey, Value: mustEncodeTrace(t, TraceRecord{DocID: []byte("mid"), Row: core.Doc{Fields: core.DocFields{"mid", "root"}}})},
			{Key: rootKey, Value: mustEncodeTrace(t, TraceRecord{DocID: []byte("root"), Row: core.Doc{Fields: core.DocFields{"root", "group"}}})},
		}})
		groupKey, err := runnable.Plan.encodeGroupKey(core.Doc{Fields: core.DocFields{nil, "group"}})
		require.NoError(t, err)
		rowWorkKey := keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, groupKey).Bytes()
		request := StepRequest{
			Mode: StepModeContinuationsOnly, Plans: []RunnablePlan{runnable},
			Budget: StepBudget{MaxEntries: 1},
		}

		reader := harness.openReader()
		request.Reader = reader
		beforeCrash, err := DrainStep(context.Background(), request)
		require.NoError(t, err)
		require.NoError(t, reader.Close())
		require.True(t, engineHasPut(beforeCrash, workKey))
		require.True(t, engineHasPut(beforeCrash, rowWorkKey))

		replayed, committed := harness.drainOnce(request)
		require.True(t, committed)
		require.Equal(t, beforeCrash.Mutations, replayed.Mutations)
		workRecords := harness.readPrefix(keys.NewViewWorkKindPrefix(10, 1, keys.ViewWorkContinuation).Bytes())
		continued, err := DecodeAffectedWork(workRecords[string(workKey)])
		require.NoError(t, err)
		require.Equal(t, uint64(11), continued.Frames[0].AfterDocShortID)
		require.Contains(t, harness.readPrefix(keys.NewViewWorkKindPrefix(10, 1, keys.ViewWorkRow).Bytes()), string(rowWorkKey))

		_, committed = harness.drainOnce(request)
		require.True(t, committed)
		require.Empty(t, harness.readPrefix(keys.NewViewWorkKindPrefix(10, 1, keys.ViewWorkContinuation).Bytes()))
	})
}

func TestDrainStepRealStoresCommitLifecycleAccountingWithEffects(t *testing.T) {
	forEachEngineStore(t, func(t *testing.T, harness *engineStoreHarness) {
		runnable := engineStoreFilteredPlan(t, 10)
		state := engineViewState(runnable, 0, 0)
		encodedState, err := EncodeViewState(state)
		require.NoError(t, err)
		stateKey := keys.NewViewStateKey(runnable.ViewShortID).Bytes()
		harness.apply(StepResult{Mutations: []Mutation{{Key: stateKey, Value: encodedState}}})
		runnable.State = &state
		harness.source[engineDocRef{collection: 7, document: 1}] =
			engineStoreDocument("doc-1", 20, "Ada", "ignored")
		harness.seedDirty(1, 0, engineStoreDirty(1, 1, 1, "doc-1"))

		result, committed := harness.drainOnce(StepRequest{Plans: []RunnablePlan{runnable}})
		require.True(t, committed)
		require.True(t, engineHasPut(result, stateKey))
		require.True(t, engineHasPut(
			result,
			keys.NewViewTraceKey(10, 1, []byte(rootBaseTraceID), []byte("doc-1"), 1).Bytes(),
		))
		require.True(t, engineHasPut(result, keys.NewViewRowKey(10, 1, []byte("doc-1")).Bytes()))
		stored := harness.readPrefix(stateKey)
		updated, err := DecodeViewState(stored[string(stateKey)])
		require.NoError(t, err)
		require.Equal(t, uint64(1), updated.StepCount)
		require.Zero(t, updated.EvaluationErrors)
	})
}

func TestBackfillStepRealStoresCrashReplayConverges(t *testing.T) {
	forEachEngineStore(t, func(t *testing.T, harness *engineStoreHarness) {
		runnable := engineStoreFilteredPlan(t, 10)
		state := engineViewState(runnable, 0, 0)
		stateValue, err := EncodeViewState(state)
		require.NoError(t, err)
		stateKey := keys.NewViewStateKey(runnable.ViewShortID).Bytes()
		harness.apply(StepResult{Mutations: []Mutation{{Key: stateKey, Value: stateValue}}})
		runnable.State = &state
		harness.source[engineDocRef{collection: 7, document: 1}] =
			engineStoreDocument("doc-1", 20, "Ada", "ignored")
		request := BackfillRequest{
			Plan: runnable,
			Candidates: []BackfillCandidate{{
				CollectionShortID: 7, DocShortID: 1, ContinuationGeneration: [16]byte{1},
			}},
			Budget: StepBudget{MaxEntries: 1},
		}

		reader := harness.openReader()
		request.Reader = reader
		beforeCrash, err := BackfillStep(context.Background(), request)
		require.NoError(t, err)
		require.NoError(t, reader.Close())
		require.NotEmpty(t, beforeCrash.Mutations)

		reader = harness.openReader()
		request.Reader = reader
		replayed, err := BackfillStep(context.Background(), request)
		require.NoError(t, err)
		require.NoError(t, reader.Close())
		require.Equal(t, beforeCrash.Mutations, replayed.Mutations)
		harness.apply(replayed)

		storedState := harness.readPrefix(stateKey)[string(stateKey)]
		state, err = DecodeViewState(storedState)
		require.NoError(t, err)
		runnable.State = &state
		reader = harness.openReader()
		completed, err := BackfillStep(context.Background(), BackfillRequest{
			Reader: reader, Plan: runnable, AtEOF: true,
		})
		require.NoError(t, err)
		require.NoError(t, reader.Close())
		require.NotEmpty(t, completed.Mutations)
		harness.apply(completed)

		rowKey := keys.NewViewRowKey(runnable.ViewShortID, runnable.Epoch, []byte("doc-1")).Bytes()
		require.Contains(t, harness.readPrefix(rowKey), string(rowKey))
		require.Empty(t, harness.readPrefix(
			keys.NewViewWorkViewPrefix(runnable.ViewShortID).Bytes(),
		))
	})
}

func forEachEngineStore(t *testing.T, test func(*testing.T, *engineStoreHarness)) {
	t.Helper()
	backends := []struct {
		name string
		open func(*testing.T) corekv.TxnStore
	}{
		{
			name: "memory",
			open: func(t *testing.T) corekv.TxnStore {
				return memory.NewDatastore(context.Background())
			},
		},
		{
			name: "badger",
			open: func(t *testing.T) corekv.TxnStore {
				store, err := badger.NewDatastore("", badgerds.DefaultOptions("").WithInMemory(true).WithLogger(nil))
				require.NoError(t, err)
				return store
			},
		},
		{
			name: "leveldb",
			open: func(t *testing.T) corekv.TxnStore {
				store, err := leveldb.NewDatastore(t.TempDir(), nil)
				require.NoError(t, err)
				return store
			},
		},
	}
	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			root := backend.open(t)
			t.Cleanup(func() { require.NoError(t, root.Close()) })
			test(t, &engineStoreHarness{t: t, root: root, source: engineStoreSource{}})
		})
	}
}

func (h *engineStoreHarness) openReader() *engineStoreReader {
	h.t.Helper()
	require.False(h.t, h.snapshotOpen)
	txn := h.root.NewTxn(true)
	h.snapshotOpen = true
	return &engineStoreReader{
		owner:  h,
		txn:    txn,
		store:  datastore.SystemstoreFrom(txn),
		source: h.source,
	}
}

func (h *engineStoreHarness) drainOnce(request StepRequest) (StepResult, bool) {
	h.t.Helper()
	reader := h.openReader()
	request.Reader = reader
	result, err := DrainStep(context.Background(), request)
	if err != nil {
		h.t.Fatalf("drain step failed: %T: %q", err, err.Error())
	}
	require.NoError(h.t, reader.Close())
	require.False(h.t, h.snapshotOpen, "read snapshot must be discarded before opening a write transaction")
	assertSortedMutations(h.t, result.Mutations)
	if len(result.Mutations) == 0 {
		require.Zero(h.t, result.CompletedEntries)
		return result, false
	}
	h.apply(result)
	return result, true
}

func (h *engineStoreHarness) drainToQuiescence(request StepRequest) {
	h.t.Helper()
	for range 100 {
		_, committed := h.drainOnce(request)
		if !committed {
			return
		}
	}
	h.t.Fatal("drain did not converge")
}

func (h *engineStoreHarness) apply(result StepResult) {
	h.t.Helper()
	require.False(h.t, h.snapshotOpen, "write transaction opened while its source snapshot was live")
	h.writesAfterClose++
	txn := h.root.NewTxn(false)
	store := datastore.SystemstoreFrom(txn)
	for _, mutation := range result.Mutations {
		var err error
		if mutation.Delete {
			err = store.Delete(context.Background(), mutation.Key)
		} else {
			err = store.Set(context.Background(), mutation.Key, mutation.Value)
		}
		require.NoError(h.t, err)
	}
	require.NoError(h.t, txn.Commit())
	h.committedBatches++
}

func (h *engineStoreHarness) seedDirty(sequence, ordinal uint64, entry DirtyEntry) {
	h.t.Helper()
	value := mustEncodeDirty(h.t, entry)
	txn := h.root.NewTxn(false)
	store := datastore.SystemstoreFrom(txn)
	require.NoError(h.t, store.Set(
		context.Background(),
		keys.NewViewDirtyKey(sequence, ordinal).Bytes(),
		value,
	))
	require.NoError(h.t, txn.Commit())
}

func (h *engineStoreHarness) readPrefix(prefix []byte) map[string][]byte {
	h.t.Helper()
	txn := h.root.NewTxn(true)
	store := datastore.SystemstoreFrom(txn)
	iterator, err := store.Iterator(context.Background(), corekv.IterOptions{Prefix: prefix})
	require.NoError(h.t, err)
	result := map[string][]byte{}
	for {
		hasNext, err := iterator.Next()
		require.NoError(h.t, err)
		if !hasNext {
			break
		}
		value, err := iterator.Value()
		require.NoError(h.t, err)
		if value == nil {
			value = []byte{}
		}
		result[string(bytes.Clone(iterator.Key()))] = bytes.Clone(value)
	}
	require.NoError(h.t, iterator.Close())
	txn.Discard()
	return result
}

func (r *engineStoreReader) Get(ctx context.Context, key []byte) ([]byte, bool, error) {
	value, err := r.store.Get(ctx, key)
	if errors.Is(err, corekv.ErrNotFound) {
		return nil, false, nil
	}
	return bytes.Clone(value), err == nil, err
}

func (r *engineStoreReader) Scan(ctx context.Context, prefix []byte) (StepIterator, error) {
	iterator, err := r.store.Iterator(ctx, corekv.IterOptions{Prefix: prefix})
	if err != nil {
		return nil, err
	}
	wrapped := &engineStoreIterator{inner: iterator}
	r.iterators = append(r.iterators, wrapped)
	return wrapped, nil
}

func (r *engineStoreReader) ScanRange(ctx context.Context, start, end []byte) (StepIterator, error) {
	iterator, err := r.store.Iterator(ctx, corekv.IterOptions{Start: start, End: end})
	if err != nil {
		return nil, err
	}
	wrapped := &engineStoreIterator{inner: iterator}
	r.iterators = append(r.iterators, wrapped)
	return wrapped, nil
}

func (r *engineStoreReader) ReadDocument(
	_ context.Context,
	collectionShortID uint32,
	docShortID uint64,
) (core.Doc, bool, error) {
	document, found := r.source[engineDocRef{collection: collectionShortID, document: docShortID}]
	if !found {
		return core.Doc{}, false, nil
	}
	return document.Clone(), true, nil
}

func (r *engineStoreReader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	var err error
	for _, iterator := range r.iterators {
		if !iterator.closed {
			err = errors.Join(err, iterator.Close())
		}
	}
	r.txn.Discard()
	r.owner.snapshotOpen = false
	return err
}

func (i *engineStoreIterator) Next() (bool, error) {
	hasNext, err := i.inner.Next()
	if err != nil || !hasNext {
		return hasNext, err
	}
	value, err := i.inner.Value()
	if err != nil {
		return false, err
	}
	i.key = bytes.Clone(i.inner.Key())
	i.value = bytes.Clone(value)
	return true, nil
}

func (i *engineStoreIterator) Key() []byte   { return i.key }
func (i *engineStoreIterator) Value() []byte { return i.value }

func (i *engineStoreIterator) Close() error {
	if i.closed {
		return nil
	}
	i.closed = true
	return i.inner.Close()
}

func engineStoreFilteredPlan(t testing.TB, viewShortID uint32) RunnablePlan {
	t.Helper()
	source := compilerSource()
	query := compilerQuery()
	query.Filter = immutable.Some(request.Filter{Conditions: map[string]any{
		"age": map[string]any{"_gt": int64(10)},
	}})
	plan, err := Compile(
		compilerView(query),
		map[string]client.CollectionVersion{source.Name: source},
		nil,
	)
	require.NoError(t, err)
	require.NoError(t, plan.BindSourceShortIDs(map[string]uint32{source.CollectionID: 7}))
	return RunnablePlan{ViewShortID: viewShortID, Epoch: 1, Plan: plan}
}

func engineStoreDocument(docID string, age int64, name, untouched string) core.Doc {
	return core.Doc{
		Fields:              core.DocFields{docID, nil, age, name, nil, untouched},
		CollectionVersionID: "root-v1",
	}
}

func engineStoreTrace(docID string, age int64, name string) TraceRecord {
	return TraceRecord{
		DocID: []byte(docID),
		Row: core.Doc{
			Fields:              core.DocFields{nil, nil, age, name, nil, nil},
			CollectionVersionID: "root-v1",
		},
	}
}

func engineStoreRow(docShortID uint64, docID, name string) RowOutcome {
	return RowOutcome{
		DocShortID: docShortID,
		Row: &core.Doc{
			Fields:              core.DocFields{docID, name},
			CollectionVersionID: "view-v1",
		},
	}
}

func engineStoreDirty(sequence byte, groupSize uint32, docShortID uint64, docID string) DirtyEntry {
	return engineStoreDirtyWithGroup([16]byte{sequence}, groupSize, docShortID, docID)
}

func engineStoreDirtyWithGroup(groupID [16]byte, groupSize uint32, docShortID uint64, docID string) DirtyEntry {
	return DirtyEntry{
		CaptureGroupID:    groupID,
		GroupSize:         groupSize,
		CollectionShortID: 7,
		DocShortID:        docShortID,
		DocID:             []byte(docID),
	}
}

func assertSortedMutations(t testing.TB, mutations []Mutation) {
	t.Helper()
	for index := 1; index < len(mutations); index++ {
		require.Negative(t, bytes.Compare(mutations[index-1].Key, mutations[index].Key))
	}
}

func assertEngineStoreState(t *testing.T, harness *engineStoreHarness, expected engineStoreState) {
	t.Helper()
	families := []struct {
		name     string
		prefix   []byte
		expected map[string][]byte
		decode   func([]byte) error
	}{
		{"/vt", keys.NewViewTracePrefix().Bytes(), expected.traces, func(value []byte) error {
			_, err := DecodeTraceRecord(value)
			return err
		}},
		{"/vr", keys.NewViewRowPrefix().Bytes(), expected.rows, func(value []byte) error {
			_, err := DecodeRowOutcome(value)
			return err
		}},
		{"/vw", keys.NewViewWorkPrefix().Bytes(), expected.work, func(value []byte) error {
			if len(value) == 0 {
				return nil
			}
			_, err := DecodeGroupWork(value)
			return err
		}},
		{"/vd", keys.NewViewDirtyPrefix().Bytes(), expected.dirty, func(value []byte) error {
			_, err := DecodeDirtyEntry(value)
			return err
		}},
	}
	for _, family := range families {
		actual := harness.readPrefix(family.prefix)
		if family.expected == nil {
			family.expected = map[string][]byte{}
		}
		require.Equal(t, family.expected, actual, family.name)
		for _, value := range actual {
			require.NoError(t, family.decode(value), family.name)
		}
	}
}

func decodeStoredGroupWork(t *testing.T, harness *engineStoreHarness, key []byte) GroupWork {
	t.Helper()
	values := harness.readPrefix(keys.NewViewWorkPrefix().Bytes())
	value, found := values[string(key)]
	require.True(t, found)
	work, err := DecodeGroupWork(value)
	require.NoError(t, err)
	return work
}

func mustEncodeTrace(t *testing.T, record TraceRecord) []byte {
	t.Helper()
	value, err := EncodeTraceRecord(record)
	require.NoError(t, err)
	return value
}

func mustEncodeRow(t *testing.T, outcome RowOutcome) []byte {
	t.Helper()
	value, err := EncodeRowOutcome(outcome)
	require.NoError(t, err)
	return value
}

func mustEncodeDirty(t testing.TB, entry DirtyEntry) []byte {
	t.Helper()
	value, err := EncodeDirtyEntry(entry)
	require.NoError(t, err)
	return value
}

func mustEncodeGroupWork(t *testing.T, work GroupWork) []byte {
	t.Helper()
	value, err := EncodeGroupWork(work)
	require.NoError(t, err)
	return value
}

var _ StepReader = (*engineStoreReader)(nil)
var _ StepIterator = (*engineStoreIterator)(nil)
