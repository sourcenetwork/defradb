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
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/corekv/memory"

	"github.com/sourcenetwork/defradb/event"
	acpDB "github.com/sourcenetwork/defradb/internal/db/acp"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/views"
)

func newViewWorkerRuntimeDB(t *testing.T) *DB {
	t.Helper()
	ctx := context.Background()
	adminInfo, err := acpDB.NewNACInfo(ctx, "", false)
	require.NoError(t, err)
	db, err := newDB(ctx, memory.NewDatastore(ctx), adminInfo)
	require.NoError(t, err)
	t.Cleanup(db.Close)
	return db
}

func replaceViewWorkerForRuntimeTest(t *testing.T, db *DB) *viewWorker {
	t.Helper()
	db.viewWorker.stop()
	config := defaultViewWorkerConfig()
	config.PollInterval = time.Hour
	worker, err := newViewWorker(db, config)
	require.NoError(t, err)
	db.viewWorker = worker
	worker.start()
	return worker
}

func awaitViewWorkerProgress(t *testing.T, worker *viewWorker) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	select {
	case <-worker.progress:
	case <-ctx.Done():
		require.NoError(t, ctx.Err())
	}
}

func drainViewWorkerProgress(worker *viewWorker) {
	select {
	case <-worker.progress:
	default:
	}
}

func TestViewWorkerStartsReadyAndBarrierObservesNoProgressSweep(t *testing.T) {
	db := newViewWorkerRuntimeDB(t)
	worker := db.viewWorker

	select {
	case <-worker.ready:
	default:
		t.Fatal("view worker did not report ready before database construction returned")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, worker.barrier(ctx))
}

func TestViewWorkerWakeIsCapacityOne(t *testing.T) {
	db := newViewWorkerRuntimeDB(t)
	db.viewWorker.stop()
	worker, err := newViewWorker(db, defaultViewWorkerConfig())
	require.NoError(t, err)
	db.viewWorker = worker

	worker.signal()
	worker.signal()
	worker.signal()
	require.Len(t, worker.wake, 1)
	worker.start()
}

func TestViewWorkerDatabaseEventWakesIdleLoop(t *testing.T) {
	db := newViewWorkerRuntimeDB(t)
	worker := replaceViewWorkerForRuntimeTest(t, db)
	awaitViewWorkerProgress(t, worker)
	drainViewWorkerProgress(worker)

	db.events.Publish(event.NewMessage(event.UpdateName, nil))
	awaitViewWorkerProgress(t, worker)
}

func TestViewWorkerDirectPublicationWakesIdleLoop(t *testing.T) {
	db := newViewWorkerRuntimeDB(t)
	worker := replaceViewWorkerForRuntimeTest(t, db)
	awaitViewWorkerProgress(t, worker)
	drainViewWorkerProgress(worker)

	db.signalViewWorker()
	awaitViewWorkerProgress(t, worker)
}

func TestViewWorkerCancelWhileIdle(t *testing.T) {
	db := newViewWorkerRuntimeDB(t)
	worker := replaceViewWorkerForRuntimeTest(t, db)
	awaitViewWorkerProgress(t, worker)

	worker.stop()
	select {
	case <-worker.done:
	default:
		t.Fatal("view worker stop returned before its goroutine exited")
	}
}

func TestViewWorkerDurableDiscoveryAndRowRoundRobin(t *testing.T) {
	db := newViewWorkerRuntimeDB(t)
	db.viewWorker.stop()

	firstState := views.ViewState{
		Version:     views.ViewStateVersion,
		Lifecycle:   views.ViewLifecycleActive,
		Fingerprint: "first",
		BuildEpoch:  3,
	}
	secondState := views.ViewState{
		Version:     views.ViewStateVersion,
		Lifecycle:   views.ViewLifecycleBuilding,
		Fingerprint: "second",
		BuildEpoch:  7,
	}
	firstEncoded, err := views.EncodeViewState(firstState)
	require.NoError(t, err)
	secondEncoded, err := views.EncodeViewState(secondState)
	require.NoError(t, err)
	require.NoError(t, db.commitViewMutations(context.Background(), []views.Mutation{
		{Key: keys.NewViewStateKey(2).Bytes(), Value: firstEncoded},
		{Key: keys.NewViewStateKey(5).Bytes(), Value: secondEncoded},
		{Key: keys.NewViewWorkKey(2, 3, keys.ViewWorkRow, []byte("a")).Bytes(), Value: []byte{}},
		{Key: keys.NewViewWorkKey(5, 7, keys.ViewWorkRow, []byte("b")).Bytes(), Value: []byte{}},
	}))

	catalog := viewCatalogSnapshot{Entries: map[uint32]viewCatalogEntry{
		2: {ViewShortID: 2, Fingerprint: "first"},
		5: {ViewShortID: 5, Fingerprint: "second"},
	}}
	snapshot := db.viewWorker.newViewReadTxn()
	plans, err := readRunnableViewPlans(context.Background(), snapshot, catalog)
	require.NoError(t, err)
	require.Len(t, plans, 2)
	selected, err := selectRunnableRowView(context.Background(), snapshot, plans, 0)
	require.NoError(t, err)
	require.Equal(t, uint32(2), selected)
	selected, err = selectRunnableRowView(context.Background(), snapshot, plans, selected)
	require.NoError(t, err)
	require.Equal(t, uint32(5), selected)
	selected, err = selectRunnableRowView(context.Background(), snapshot, plans, selected)
	require.NoError(t, err)
	require.Equal(t, uint32(2), selected)
	snapshot.Discard()
}

func TestViewWorkerDirtyDiscoveryLocksWholeCaptureGroup(t *testing.T) {
	db := newViewWorkerRuntimeDB(t)
	db.viewWorker.stop()
	groupID := [16]byte{1, 2, 3}
	first, err := views.EncodeDirtyEntry(views.DirtyEntry{
		CaptureGroupID: groupID, GroupSize: 2, CollectionShortID: 9, DocShortID: 1, DocID: []byte("one"),
	})
	require.NoError(t, err)
	second, err := views.EncodeDirtyEntry(views.DirtyEntry{
		CaptureGroupID: groupID, GroupSize: 2, CollectionShortID: 4, DocShortID: 2, DocID: []byte("two"),
	})
	require.NoError(t, err)
	require.NoError(t, db.commitViewMutations(context.Background(), []views.Mutation{
		{Key: keys.NewViewDirtyKey(11, 0).Bytes(), Value: first},
		{Key: keys.NewViewDirtyKey(11, 1).Bytes(), Value: second},
	}))

	snapshot := db.viewWorker.newViewReadTxn()
	collections, found, err := discoverOldestDirtyGroupCollections(context.Background(), snapshot)
	snapshot.Discard()
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []uint32{9, 4}, collections)
}

func TestViewWorkerWaitsForCallerTransactionBeforeCollectionLocks(t *testing.T) {
	ctx := context.Background()
	var factory viewStepStoreFactory
	for _, candidate := range viewStepStoreFactories() {
		if candidate.name == "leveldb" {
			factory = candidate
			break
		}
	}
	require.NotEmpty(t, factory.name)
	db := newViewStepTestDB(t, ctx, factory)
	db.viewWorker.stop()

	clientTxn, err := db.NewTxn(false)
	require.NoError(t, err)
	txn, ok := clientTxn.(*Txn)
	require.True(t, ok)
	db.lockSet.CollectionLock(txn, 1)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	locks, err := db.viewWorker.lockViewCollections(canceled, []uint32{1})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, locks)
	txn.Discard()
}

func TestViewWorkerDegradesThirdIdenticalViewFailure(t *testing.T) {
	ctx := context.Background()
	db := newViewWorkerRuntimeDB(t)
	db.viewWorker.stop()
	db.recoveryWG.Wait()
	const viewShortID uint32 = 27
	publishViewGCTestCatalog(db, viewShortID)
	putViewGCTestStateAndKeys(
		t,
		ctx,
		db,
		viewGCTestState(views.ViewLifecycleActive, 1),
		viewShortID,
	)
	failure := &viewStepFailure{
		viewShortID: viewShortID,
		err:         &views.CorruptViewStateError{Detail: "invalid stored row"},
	}

	for range 2 {
		handled, err := db.viewWorker.degradeRepeatableFailure(ctx, failure)
		require.NoError(t, err)
		require.False(t, handled)
	}
	handled, err := db.viewWorker.degradeRepeatableFailure(ctx, failure)
	require.NoError(t, err)
	require.True(t, handled)
	state := readViewGCTestState(t, ctx, db, viewShortID)
	require.Equal(t, views.ViewLifecycleDegraded, state.Lifecycle)
	require.Equal(t, state.BuildEpoch, state.AbandonedThrough)
	require.Contains(t, state.DegradedReason, "invalid stored row")
}
