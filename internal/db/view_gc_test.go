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
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/corekv"

	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/views"
)

func TestStepViewGCRebuildingIsBoundedAndPreservesCurrentEpoch(t *testing.T) {
	ctx, db, worker := newViewGCTestDB(t)
	const viewShortID uint32 = 7
	state := viewGCTestState(views.ViewLifecycleRebuilding, 3)
	state.StepCount = 10
	publishViewGCTestCatalog(db, viewShortID)

	oldTraceOne := keys.NewViewTraceKey(viewShortID, 1, []byte("root"), []byte("a"), 1).Bytes()
	oldTraceTwo := keys.NewViewTraceKey(viewShortID, 2, []byte("root"), []byte("b"), 2).Bytes()
	oldRow := keys.NewViewRowKey(viewShortID, 2, []byte("old-row")).Bytes()
	oldWork := keys.NewViewWorkKey(viewShortID, 1, keys.ViewWorkRow, []byte("old-work")).Bytes()
	currentTrace := keys.NewViewTraceKey(viewShortID, 3, []byte("root"), []byte("current"), 3).Bytes()
	currentRow := keys.NewViewRowKey(viewShortID, 3, []byte("current-row")).Bytes()
	currentWork := keys.NewViewWorkKey(viewShortID, 3, keys.ViewWorkContinuation, []byte("current-work")).Bytes()
	putViewGCTestStateAndKeys(t, ctx, db, state, viewShortID,
		oldTraceOne, oldTraceTwo, oldRow, oldWork, currentTrace, currentRow, currentWork)
	snapshot := worker.newViewReadTxn()
	hasOld, err := hasOldViewEpochWork(ctx, newViewStepReader(db, snapshot, nil), viewShortID, 3)
	snapshot.Discard()
	require.NoError(t, err)
	require.True(t, hasOld)

	worker.config.MaxEntries = 2
	worker.config.MaxBytes = 0
	progressed, err := db.stepViewGC(ctx, worker)
	require.NoError(t, err)
	require.True(t, progressed)
	requireViewGCTestAbsent(t, ctx, db, oldTraceOne, oldTraceTwo)
	requireViewGCTestPresent(t, ctx, db, oldRow, oldWork, currentTrace, currentRow, currentWork)
	require.Equal(t, uint64(11), readViewGCTestState(t, ctx, db, viewShortID).StepCount)

	progressed, err = db.stepViewGC(ctx, worker)
	require.NoError(t, err)
	require.True(t, progressed)
	requireViewGCTestAbsent(t, ctx, db, oldTraceOne, oldTraceTwo, oldRow, oldWork)
	requireViewGCTestPresent(t, ctx, db, currentTrace, currentRow, currentWork)
	require.Equal(t, uint64(12), readViewGCTestState(t, ctx, db, viewShortID).StepCount)

	progressed, err = db.stepViewGC(ctx, worker)
	require.NoError(t, err)
	require.False(t, progressed)
	require.Equal(t, uint64(12), readViewGCTestState(t, ctx, db, viewShortID).StepCount)

	snapshot = worker.newViewReadTxn()
	hasOld, err = hasOldViewEpochWork(ctx, newViewStepReader(db, snapshot, nil), viewShortID, 3)
	snapshot.Discard()
	require.NoError(t, err)
	require.False(t, hasOld)
}

func TestStepViewGCDeletesOldAffectedAndPreservesCurrentAffected(t *testing.T) {
	ctx, db, worker := newViewGCTestDB(t)
	const viewShortID uint32 = 17
	state := viewGCTestState(views.ViewLifecycleRebuilding, 3)
	publishViewGCTestCatalog(db, viewShortID)
	workID, workValue := viewAffectedTestContinuation(t)
	oldWork := keys.NewViewWorkKey(viewShortID, 2, keys.ViewWorkContinuation, workID).Bytes()
	currentWork := keys.NewViewWorkKey(viewShortID, 3, keys.ViewWorkContinuation, workID).Bytes()
	putViewGCTestStateAndKeys(t, ctx, db, state, viewShortID)
	require.NoError(t, db.commitViewMutations(ctx, []views.Mutation{
		{Key: oldWork, Value: workValue},
		{Key: currentWork, Value: workValue},
	}))

	progressed, err := db.stepViewGC(ctx, worker)
	require.NoError(t, err)
	require.True(t, progressed)
	requireViewGCTestAbsent(t, ctx, db, oldWork)
	requireViewGCTestPresent(t, ctx, db, currentWork)
}

func TestStepViewGCMaxBytesContinues(t *testing.T) {
	ctx, db, worker := newViewGCTestDB(t)
	const viewShortID uint32 = 8
	state := viewGCTestState(views.ViewLifecycleRebuilding, 2)
	publishViewGCTestCatalog(db, viewShortID)
	first := keys.NewViewRowKey(viewShortID, 1, []byte("a")).Bytes()
	second := keys.NewViewRowKey(viewShortID, 1, []byte("b")).Bytes()
	putViewGCTestStateAndKeys(t, ctx, db, state, viewShortID, first, second)

	updated := state
	updated.StepCount++
	updatedValue, err := views.EncodeViewState(updated)
	require.NoError(t, err)
	worker.config.MaxEntries = 10
	worker.config.MaxBytes = len(keys.NewViewStateKey(viewShortID).Bytes()) + len(updatedValue) + len(first)

	progressed, err := db.stepViewGC(ctx, worker)
	require.NoError(t, err)
	require.True(t, progressed)
	requireViewGCTestAbsent(t, ctx, db, first)
	requireViewGCTestPresent(t, ctx, db, second)
	require.Equal(t, uint64(1), readViewGCTestState(t, ctx, db, viewShortID).StepCount)

	progressed, err = db.stepViewGC(ctx, worker)
	require.NoError(t, err)
	require.True(t, progressed)
	requireViewGCTestAbsent(t, ctx, db, second)
	require.Equal(t, uint64(2), readViewGCTestState(t, ctx, db, viewShortID).StepCount)
}

func TestStepViewGCDroppingDeletesStateLastAndLeavesSharedRecords(t *testing.T) {
	ctx, db, worker := newViewGCTestDB(t)
	const viewShortID uint32 = 9
	state := viewGCTestState(views.ViewLifecycleDropping, 4)
	state.StepCount = 5
	publishViewGCTestCatalog(db, viewShortID)

	trace := keys.NewViewTraceKey(viewShortID, 4, []byte("root"), []byte("x"), 1).Bytes()
	row := keys.NewViewRowKey(viewShortID, 4, []byte("row")).Bytes()
	work := keys.NewViewWorkKey(viewShortID, 4, keys.ViewWorkRow, []byte("work")).Bytes()
	dirty := keys.NewViewDirtyKey(9, 1).Bytes()
	definitionKey, definitionValue := viewGCTestInvalidation(t, viewShortID, 1, views.InvalidationReasonDefinition)
	repairKey, repairValue := viewGCTestInvalidation(t, viewShortID, 2, views.InvalidationReasonRepair)
	truncateKey, truncateValue := viewGCTestInvalidation(t, viewShortID, 3, views.InvalidationReasonTruncate)
	putViewGCTestStateAndKeys(t, ctx, db, state, viewShortID, trace, row, work, dirty)
	require.NoError(t, db.commitViewMutations(ctx, []views.Mutation{
		{Key: definitionKey, Value: definitionValue},
		{Key: repairKey, Value: repairValue},
		{Key: truncateKey, Value: truncateValue},
	}))

	worker.config.MaxEntries = 100
	worker.config.MaxBytes = 0
	progressed, err := db.stepViewGC(ctx, worker)
	require.NoError(t, err)
	require.True(t, progressed)
	requireViewGCTestAbsent(t, ctx, db, trace, row, work, definitionKey, repairKey)
	requireViewGCTestPresent(t, ctx, db, dirty, truncateKey, keys.NewViewStateKey(viewShortID).Bytes())
	require.Equal(t, uint64(6), readViewGCTestState(t, ctx, db, viewShortID).StepCount)

	progressed, err = db.stepViewGC(ctx, worker)
	require.NoError(t, err)
	require.True(t, progressed)
	requireViewGCTestAbsent(t, ctx, db, keys.NewViewStateKey(viewShortID).Bytes())
	requireViewGCTestPresent(t, ctx, db, dirty, truncateKey)

	progressed, err = db.stepViewGC(ctx, worker)
	require.NoError(t, err)
	require.False(t, progressed)
	requireViewGCTestPresent(t, ctx, db, dirty, truncateKey)
}
func TestStepViewGCPreservesSharedCleanupCursor(t *testing.T) {
	ctx, db, worker := newViewGCTestDB(t)
	const viewShortID uint32 = 19
	state := viewGCTestState(views.ViewLifecycleDropping, 2)
	groupID := [16]byte{7}
	workKey := keys.NewViewWorkKey(
		viewShortID, 2, keys.ViewWorkContinuation, groupID[:],
	).Bytes()
	workValue, err := views.EncodeGroupWork(views.GroupWork{
		Sequence: 3, CaptureGroupID: groupID, GroupSize: 2,
		NextOrdinal: 1, Phase: views.GroupWorkCleanup,
	})
	require.NoError(t, err)
	workID, affectedValue := viewAffectedTestContinuation(t)
	affectedKey := keys.NewViewWorkKey(
		viewShortID, 2, keys.ViewWorkContinuation, workID,
	).Bytes()
	putViewGCTestStateAndKeys(t, ctx, db, state, viewShortID)
	require.NoError(t, db.commitViewMutations(ctx, []views.Mutation{
		{Key: workKey, Value: workValue},
		{Key: affectedKey, Value: affectedValue},
	}))

	progressed, err := db.stepViewGC(ctx, worker)
	require.NoError(t, err)
	require.True(t, progressed)
	requireViewGCTestAbsent(t, ctx, db, affectedKey)
	requireViewGCTestPresent(t, ctx, db, workKey, keys.NewViewStateKey(viewShortID).Bytes())
	progressed, err = db.stepViewGC(ctx, worker)
	require.NoError(t, err)
	require.False(t, progressed)
	require.NoError(t, db.commitViewMutations(ctx, []views.Mutation{{Key: workKey, Delete: true}}))
	progressed, err = db.stepViewGC(ctx, worker)
	require.NoError(t, err)
	require.True(t, progressed)
	requireViewGCTestAbsent(t, ctx, db, keys.NewViewStateKey(viewShortID).Bytes())
}

func TestStepViewGCRemovesStateMissingFromCatalog(t *testing.T) {
	ctx, db, worker := newViewGCTestDB(t)
	const viewShortID uint32 = 10
	state := viewGCTestState(views.ViewLifecycleActive, 1)
	row := keys.NewViewRowKey(viewShortID, 1, []byte("orphan")).Bytes()
	putViewGCTestStateAndKeys(t, ctx, db, state, viewShortID, row)

	progressed, err := db.stepViewGC(ctx, worker)
	require.NoError(t, err)
	require.True(t, progressed)
	requireViewGCTestAbsent(t, ctx, db, row)
	requireViewGCTestPresent(t, ctx, db, keys.NewViewStateKey(viewShortID).Bytes())

	progressed, err = db.stepViewGC(ctx, worker)
	require.NoError(t, err)
	require.True(t, progressed)
	requireViewGCTestAbsent(t, ctx, db, keys.NewViewStateKey(viewShortID).Bytes())
}

func TestStepViewGCRoundRobinsOneViewPerCall(t *testing.T) {
	ctx, db, worker := newViewGCTestDB(t)
	firstState := viewGCTestState(views.ViewLifecycleDropping, 1)
	secondState := viewGCTestState(views.ViewLifecycleDropping, 1)
	publishViewGCTestCatalog(db, 11, 12)
	first := keys.NewViewRowKey(11, 1, []byte("first")).Bytes()
	second := keys.NewViewRowKey(12, 1, []byte("second")).Bytes()
	putViewGCTestStateAndKeys(t, ctx, db, firstState, 11, first)
	putViewGCTestStateAndKeys(t, ctx, db, secondState, 12, second)

	progressed, err := db.stepViewGC(ctx, worker)
	require.NoError(t, err)
	require.True(t, progressed)
	requireViewGCTestAbsent(t, ctx, db, first)
	requireViewGCTestPresent(t, ctx, db, second)

	progressed, err = db.stepViewGC(ctx, worker)
	require.NoError(t, err)
	require.True(t, progressed)
	requireViewGCTestAbsent(t, ctx, db, second)
	requireViewGCTestPresent(t, ctx, db, keys.NewViewStateKey(11).Bytes(), keys.NewViewStateKey(12).Bytes())
}

func TestStepViewGCCorruptKeyRejectsWholeBatch(t *testing.T) {
	ctx, db, worker := newViewGCTestDB(t)
	const viewShortID uint32 = 13
	state := viewGCTestState(views.ViewLifecycleDropping, 2)
	publishViewGCTestCatalog(db, viewShortID)
	validTrace := keys.NewViewTraceKey(viewShortID, 1, []byte("root"), []byte("valid"), 1).Bytes()
	laterRow := keys.NewViewRowKey(viewShortID, 1, []byte("row")).Bytes()
	corruptTrace := append(keys.NewViewTraceViewPrefix(viewShortID).Bytes(), 0xff)
	putViewGCTestStateAndKeys(t, ctx, db, state, viewShortID, validTrace, corruptTrace, laterRow)

	progressed, err := db.stepViewGC(ctx, worker)
	require.ErrorIs(t, err, views.ErrCorruptViewState)
	require.False(t, progressed)
	requireViewGCTestPresent(t, ctx, db, validTrace, corruptTrace, laterRow)
	require.Equal(t, uint64(0), readViewGCTestState(t, ctx, db, viewShortID).StepCount)
}

func TestStepViewGCMalformedContinuationRejectsWholeBatch(t *testing.T) {
	ctx, db, worker := newViewGCTestDB(t)
	const viewShortID uint32 = 23
	state := viewGCTestState(views.ViewLifecycleDropping, 2)
	validRow := keys.NewViewRowKey(viewShortID, 1, []byte("row")).Bytes()
	malformed := keys.NewViewWorkKey(
		viewShortID, 2, keys.ViewWorkContinuation, []byte("not-a-valid-work-id"),
	).Bytes()
	putViewGCTestStateAndKeys(t, ctx, db, state, viewShortID, validRow)
	require.NoError(t, db.commitViewMutations(ctx, []views.Mutation{{Key: malformed, Value: []byte{1}}}))

	progressed, err := db.stepViewGC(ctx, worker)
	require.ErrorIs(t, err, views.ErrCorruptViewState)
	require.False(t, progressed)
	requireViewGCTestPresent(t, ctx, db, validRow, malformed)
	require.Equal(t, uint64(0), readViewGCTestState(t, ctx, db, viewShortID).StepCount)
}

func newViewGCTestDB(t *testing.T) (context.Context, *DB, *viewWorker) {
	t.Helper()
	ctx := context.Background()
	db := newViewStepTestDB(t, ctx, viewStepStoreFactories()[0])
	db.viewWorker.stop()
	db.recoveryWG.Wait()
	worker := db.viewWorker
	worker.config.MaxEntries = 100
	worker.config.MaxBytes = 0
	worker.nextGC = 0
	return ctx, db, worker
}

func viewGCTestState(lifecycle views.ViewLifecycle, epoch uint64) views.ViewState {
	return views.ViewState{
		Version:     views.ViewStateVersion,
		Lifecycle:   lifecycle,
		Fingerprint: "gc-test",
		BuildEpoch:  epoch,
	}
}

func publishViewGCTestCatalog(db *DB, viewShortIDs ...uint32) {
	db.viewCatalog.mu.Lock()
	defer db.viewCatalog.mu.Unlock()
	db.viewCatalog.entries = make(map[uint32]viewCatalogEntry, len(viewShortIDs))
	for _, viewShortID := range viewShortIDs {
		db.viewCatalog.entries[viewShortID] = viewCatalogEntry{ViewShortID: viewShortID}
	}
	db.viewCatalog.generation++
}

func putViewGCTestStateAndKeys(
	t *testing.T,
	ctx context.Context,
	db *DB,
	state views.ViewState,
	viewShortID uint32,
	dataKeys ...[]byte,
) {
	t.Helper()
	stateValue, err := views.EncodeViewState(state)
	require.NoError(t, err)
	mutations := []views.Mutation{{Key: keys.NewViewStateKey(viewShortID).Bytes(), Value: stateValue}}
	for _, key := range dataKeys {
		mutations = append(mutations, views.Mutation{Key: key, Value: []byte("value")})
	}
	require.NoError(t, db.commitViewMutations(ctx, mutations))
}

func viewGCTestInvalidation(
	t *testing.T,
	viewShortID uint32,
	controlByte byte,
	reason views.InvalidationReason,
) ([]byte, []byte) {
	t.Helper()
	var controlID [16]byte
	controlID[0] = controlByte
	value, err := views.EncodeInvalidation(views.Invalidation{
		Reason: reason,
		Phase:  views.InvalidationPhaseReady,
	})
	require.NoError(t, err)
	return keys.NewViewInvalidationKey(viewShortID, controlID).Bytes(), value
}

func readViewGCTestState(t *testing.T, ctx context.Context, db *DB, viewShortID uint32) views.ViewState {
	t.Helper()
	value := readViewGCTestValue(t, ctx, db, keys.NewViewStateKey(viewShortID).Bytes())
	state, err := views.DecodeViewState(value)
	require.NoError(t, err)
	return state
}

func readViewGCTestValue(t *testing.T, ctx context.Context, db *DB, key []byte) []byte {
	t.Helper()
	snapshot := newViewStepSnapshot(db)
	defer snapshot.Discard()
	value, err := snapshot.Systemstore().Get(ctx, key)
	require.NoError(t, err)
	return value
}

func requireViewGCTestPresent(t *testing.T, ctx context.Context, db *DB, dataKeys ...[]byte) {
	t.Helper()
	for _, key := range dataKeys {
		value := readViewGCTestValue(t, ctx, db, key)
		require.NotNil(t, value)
	}
}

func requireViewGCTestAbsent(t *testing.T, ctx context.Context, db *DB, dataKeys ...[]byte) {
	t.Helper()
	for _, key := range dataKeys {
		snapshot := newViewStepSnapshot(db)
		_, err := snapshot.Systemstore().Get(ctx, key)
		snapshot.Discard()
		require.True(t, errors.Is(err, corekv.ErrNotFound), "key %x remains: %v", key, err)
	}
}
