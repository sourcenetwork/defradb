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
	"encoding/binary"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/corekv"

	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/views"
)

func TestViewControlInitializesOnceAndTransitionsExactly(t *testing.T) {
	ctx := context.Background()
	db := newLifecycleTestDB(t)
	const (
		viewShortID   = uint32(17)
		sourceShortID = uint32(901)
	)
	entry := lifecycleTestEntry(viewShortID, "fingerprint-1", sourceShortID)
	publishLifecycleCatalog(t, db, entry)

	worked, err := db.stepViewControl(ctx)
	require.NoError(t, err)
	require.True(t, worked)
	state := requireLifecycleState(t, db, viewShortID)
	require.Equal(t, views.ViewLifecycleBuilding, state.Lifecycle)
	require.Equal(t, uint64(1), state.BuildEpoch)
	require.Equal(t, uint64(1), state.StepCount)
	require.Equal(t, map[string][]byte{"901": nil}, state.ScanCursors)

	worked, err = db.stepViewControl(ctx)
	require.NoError(t, err)
	require.False(t, worked)
	require.Equal(t, state, requireLifecycleState(t, db, viewShortID))

	state.ScanCursors["901"] = []byte{}
	putLifecycleState(t, db, viewShortID, state)
	worked, err = db.stepViewControl(ctx)
	require.NoError(t, err)
	require.True(t, worked)
	state = requireLifecycleState(t, db, viewShortID)
	require.Equal(t, views.ViewLifecycleActive, state.Lifecycle)
	require.Nil(t, state.ScanCursors)
	require.Equal(t, uint64(2), state.StepCount)

	updated := lifecycleTestEntry(viewShortID, "fingerprint-2", sourceShortID)
	publishLifecycleCatalog(t, db, updated)
	worked, err = db.stepViewControl(ctx)
	require.NoError(t, err)
	require.True(t, worked)
	require.Equal(t, uint64(2), requireLifecycleState(t, db, viewShortID).StepCount)
	marker := requireSingleLifecycleMarker(t, db)
	require.Equal(t, views.InvalidationReasonDefinition, marker.invalidation.Reason)
	require.Equal(t, viewShortID, marker.key.SubjectShortID)

	worked, err = db.stepViewControl(ctx)
	require.NoError(t, err)
	require.True(t, worked)
	state = requireLifecycleState(t, db, viewShortID)
	require.Equal(t, views.ViewLifecycleRebuilding, state.Lifecycle)
	require.Equal(t, "fingerprint-2", state.Fingerprint)
	require.Equal(t, uint64(2), state.BuildEpoch)
	require.Equal(t, uint64(1), state.AbandonedThrough)
	require.Equal(t, uint64(3), state.StepCount)
	require.Equal(t, map[string][]byte{"901": nil}, state.ScanCursors)
	requireNoLifecycleMarkers(t, db)
}

func TestViewControlMissingCatalogDropsAndDegradeIsIdempotent(t *testing.T) {
	ctx := context.Background()
	db := newLifecycleTestDB(t)
	const viewShortID = uint32(33)
	state := views.ViewState{
		Version:     views.ViewStateVersion,
		Lifecycle:   views.ViewLifecycleActive,
		Fingerprint: "old",
		BuildEpoch:  4,
		StepCount:   8,
	}
	putLifecycleState(t, db, viewShortID, state)

	worked, err := db.stepViewControl(ctx)
	require.NoError(t, err)
	require.True(t, worked)
	state = requireLifecycleState(t, db, viewShortID)
	require.Equal(t, views.ViewLifecycleDropping, state.Lifecycle)
	require.Equal(t, uint64(9), state.StepCount)

	entry := lifecycleTestEntry(viewShortID, "current", 5)
	publishLifecycleCatalog(t, db, entry)
	state.Lifecycle = views.ViewLifecycleBuilding
	state.Fingerprint = entry.Fingerprint
	state.ScanCursors = map[string][]byte{"5": nil}
	putLifecycleState(t, db, viewShortID, state)
	worked, err = db.degradeView(ctx, viewShortID, "oversized document")
	require.NoError(t, err)
	require.True(t, worked)
	state = requireLifecycleState(t, db, viewShortID)
	require.Equal(t, views.ViewLifecycleDegraded, state.Lifecycle)
	require.Equal(t, "oversized document", state.DegradedReason)
	require.Equal(t, uint64(4), state.BuildEpoch)
	require.Equal(t, uint64(4), state.AbandonedThrough)
	require.Nil(t, state.ScanCursors)
	require.Equal(t, uint64(10), state.StepCount)

	worked, err = db.degradeView(ctx, viewShortID, "oversized document")
	require.NoError(t, err)
	require.False(t, worked)
	require.Equal(t, uint64(10), requireLifecycleState(t, db, viewShortID).StepCount)
}

func TestViewInvalidationClassificationUsesReasonBeforeNumericSubject(t *testing.T) {
	const (
		viewShortID       = uint32(7)
		trackedSourceID   = uint32(11)
		collidingOtherID  = uint32(7)
		collidingSourceID = uint32(11)
	)
	definitionAtSource := keys.NewViewInvalidationKey(trackedSourceID, [16]byte{1})
	truncateAtView := keys.NewViewInvalidationKey(viewShortID, [16]byte{2})
	repairAtView := keys.NewViewInvalidationKey(viewShortID, [16]byte{3})
	truncateAtSource := keys.NewViewInvalidationKey(collidingSourceID, [16]byte{4})

	require.False(t, viewInvalidationAffects(viewShortID, []uint32{trackedSourceID}, definitionAtSource,
		views.Invalidation{Reason: views.InvalidationReasonDefinition}))
	require.False(t, viewInvalidationAffects(viewShortID, []uint32{collidingOtherID + 1}, truncateAtView,
		views.Invalidation{Reason: views.InvalidationReasonTruncate}))
	require.True(t, viewInvalidationAffects(viewShortID, []uint32{trackedSourceID}, repairAtView,
		views.Invalidation{Reason: views.InvalidationReasonRepair}))
	require.True(t, viewInvalidationAffects(viewShortID, []uint32{trackedSourceID}, truncateAtSource,
		views.Invalidation{Reason: views.InvalidationReasonTruncate}))
}

func TestHasAffectingViewInvalidationFallbackClassifiesMixedMarkers(t *testing.T) {
	ctx := context.Background()
	db := newLifecycleTestDB(t)
	putLifecycleMarker(t, db, 30, [16]byte{1}, views.InvalidationReasonDefinition, views.InvalidationPhaseReady, nil)
	putLifecycleMarker(t, db, 40, [16]byte{2}, views.InvalidationReasonTruncate, views.InvalidationPhaseDeleting, nil)

	store := db.Multistore().Systemstore()
	affects, err := hasAffectingViewInvalidation(ctx, store, 30, []uint32{99})
	require.NoError(t, err)
	require.True(t, affects)
	affects, err = hasAffectingViewInvalidation(ctx, store, 31, []uint32{40})
	require.NoError(t, err)
	require.True(t, affects)
	affects, err = hasAffectingViewInvalidation(ctx, store, 40, []uint32{99})
	require.NoError(t, err)
	require.False(t, affects, "truncate subject 40 is a source, not view 40")
}

func TestViewInvalidationWaitsForCleanupPhaseWork(t *testing.T) {
	ctx := context.Background()
	db := newLifecycleTestDB(t)
	const viewShortID = uint32(51)
	entry := lifecycleTestEntry(viewShortID, "current", 6)
	publishLifecycleCatalog(t, db, entry)
	state := views.ViewState{
		Version:          views.ViewStateVersion,
		Lifecycle:        views.ViewLifecycleRebuilding,
		Fingerprint:      entry.Fingerprint,
		BuildEpoch:       2,
		AbandonedThrough: 1,
		ScanCursors:      map[string][]byte{"6": nil},
		StepCount:        4,
	}
	putLifecycleState(t, db, viewShortID, state)
	groupID := [16]byte{1}
	cleanupKey := keys.NewViewWorkKey(
		viewShortID, 2, keys.ViewWorkContinuation, groupID[:],
	).Bytes()
	cleanupValue, err := views.EncodeGroupWork(views.GroupWork{
		Sequence: 1, CaptureGroupID: groupID, GroupSize: 1, Phase: views.GroupWorkCleanup,
	})
	require.NoError(t, err)
	putLifecycleRaw(t, db, cleanupKey, cleanupValue)
	affectedID, affectedValue := viewAffectedTestContinuation(t)
	affectedKey := keys.NewViewWorkKey(
		viewShortID, 2, keys.ViewWorkContinuation, affectedID,
	).Bytes()
	putLifecycleRaw(t, db, affectedKey, affectedValue)
	putLifecycleMarker(t, db, viewShortID, [16]byte{1}, views.InvalidationReasonRepair,
		views.InvalidationPhaseReady, nil)

	worked, err := db.stepViewControl(ctx)
	require.NoError(t, err)
	require.False(t, worked)
	require.Equal(t, state, requireLifecycleState(t, db, viewShortID))
	requireSingleLifecycleMarker(t, db)

	deleteLifecycleRaw(t, db, cleanupKey)
	worked, err = db.stepViewControl(ctx)
	require.NoError(t, err)
	require.True(t, worked)
	state = requireLifecycleState(t, db, viewShortID)
	require.Equal(t, views.ViewLifecycleRebuilding, state.Lifecycle)
	require.Equal(t, uint64(3), state.BuildEpoch)
	require.Equal(t, uint64(2), state.AbandonedThrough)
	require.Equal(t, uint64(5), state.StepCount)
	requireNoLifecycleMarkers(t, db)
	storedAffected, err := db.Multistore().Systemstore().Get(ctx, affectedKey)
	require.NoError(t, err)
	require.Equal(t, affectedValue, storedAffected)
}

func TestViewInvalidationRejectsMalformedContinuationWithoutMutation(t *testing.T) {
	ctx := context.Background()
	db := newLifecycleTestDB(t)
	const viewShortID = uint32(52)
	entry := lifecycleTestEntry(viewShortID, "current", 6)
	publishLifecycleCatalog(t, db, entry)
	state := views.ViewState{
		Version: views.ViewStateVersion, Lifecycle: views.ViewLifecycleRebuilding,
		Fingerprint: entry.Fingerprint, BuildEpoch: 2, AbandonedThrough: 1,
		ScanCursors: map[string][]byte{"6": nil}, StepCount: 4,
	}
	putLifecycleState(t, db, viewShortID, state)
	malformedKey := keys.NewViewWorkKey(
		viewShortID, 2, keys.ViewWorkContinuation, []byte("malformed"),
	).Bytes()
	putLifecycleRaw(t, db, malformedKey, []byte{1})
	putLifecycleMarker(t, db, viewShortID, [16]byte{1}, views.InvalidationReasonRepair,
		views.InvalidationPhaseReady, nil)

	worked, err := db.stepViewControl(ctx)
	require.ErrorIs(t, err, views.ErrCorruptViewState)
	require.False(t, worked)
	require.Equal(t, state, requireLifecycleState(t, db, viewShortID))
	requireSingleLifecycleMarker(t, db)
}

func TestTruncateInvalidationCursorIsStrictAndSchedulingIsBounded(t *testing.T) {
	valid := views.Invalidation{Reason: views.InvalidationReasonTruncate, Phase: views.InvalidationPhaseReady}
	require.NoError(t, validateViewInvalidationCursor(valid))
	valid.DependencyCursor = []byte{0, 0, 0, 9}
	require.NoError(t, validateViewInvalidationCursor(valid))
	for _, cursor := range [][]byte{{}, {1, 2, 3}, {0, 0, 0, 0}, {0, 0, 0, 1, 2}} {
		invalid := valid
		invalid.DependencyCursor = cursor
		require.Error(t, validateViewInvalidationCursor(invalid))
	}
	require.Error(t, validateViewInvalidationCursor(views.Invalidation{
		Reason: views.InvalidationReasonDefinition, Phase: views.InvalidationPhaseReady,
		DependencyCursor: []byte{0, 0, 0, 1},
	}))

	ctx := context.Background()
	db := newLifecycleTestDB(t)
	const sourceShortID = uint32(77)
	lowID, highID := uint32(2), uint32(math.MaxUint32)
	catalog := lifecycleTestCatalog(
		lifecycleTestEntry(highID, "high", sourceShortID),
		lifecycleTestEntry(lowID, "low", sourceShortID),
	)
	markerKey := keys.NewViewInvalidationKey(sourceShortID, [16]byte{9})
	marker := viewControlInvalidation{key: markerKey, invalidation: views.Invalidation{
		Reason: views.InvalidationReasonTruncate, Phase: views.InvalidationPhaseReady,
	}}

	snapshot := db.newViewLifecycleSnapshot()
	reader := newViewStepReader(db, snapshot, nil)
	mutations, err := reconcileTruncateInvalidation(ctx, reader, catalog, nil, marker, 2, defaultViewWorkerMaxBytes)
	snapshot.Discard()
	require.NoError(t, err)
	require.Len(t, mutations, 2, "one state transition plus cursor update")
	require.NoError(t, db.commitViewMutations(ctx, mutations))
	require.Equal(t, uint64(1), requireLifecycleState(t, db, lowID).StepCount)
	storedMarker := requireSingleLifecycleMarker(t, db)
	require.Equal(t, []byte{0, 0, 0, 2}, storedMarker.invalidation.DependencyCursor)

	snapshot = db.newViewLifecycleSnapshot()
	states, err := readAllViewStates(ctx, snapshot.Systemstore())
	require.NoError(t, err)
	reader = newViewStepReader(db, snapshot, nil)
	mutations, err = reconcileTruncateInvalidation(ctx, reader, catalog, states, storedMarker, 2,
		defaultViewWorkerMaxBytes)
	snapshot.Discard()
	require.NoError(t, err)
	require.Len(t, mutations, 2)
	require.NoError(t, db.commitViewMutations(ctx, mutations))
	require.Equal(t, uint64(1), requireLifecycleState(t, db, highID).StepCount)
	requireNoLifecycleMarkers(t, db)

	snapshot = db.newViewLifecycleSnapshot()
	reader = newViewStepReader(db, snapshot, nil)
	_, err = reconcileTruncateInvalidation(ctx, reader, catalog, nil, marker, 2, 1)
	snapshot.Discard()
	require.ErrorContains(t, err, "exceeds control limits")
}

func TestDeletingTruncatePromotionAndRebuildAreSeparateCommits(t *testing.T) {
	ctx := context.Background()
	db := newLifecycleTestDB(t)
	const (
		viewShortID   = uint32(88)
		sourceShortID = uint32(89)
	)
	entry := lifecycleTestEntry(viewShortID, "fp", sourceShortID)
	publishLifecycleCatalog(t, db, entry)
	putLifecycleState(t, db, viewShortID, views.ViewState{
		Version: views.ViewStateVersion, Lifecycle: views.ViewLifecycleActive,
		Fingerprint: entry.Fingerprint, BuildEpoch: 1, StepCount: 3,
	})
	putLifecycleMarker(t, db, sourceShortID, [16]byte{1}, views.InvalidationReasonTruncate,
		views.InvalidationPhaseDeleting, nil)

	worked, err := db.stepViewControl(ctx)
	require.NoError(t, err)
	require.True(t, worked)
	marker := requireSingleLifecycleMarker(t, db)
	require.Equal(t, views.InvalidationPhaseReady, marker.invalidation.Phase)
	require.Equal(t, uint64(3), requireLifecycleState(t, db, viewShortID).StepCount)

	worked, err = db.stepViewControl(ctx)
	require.NoError(t, err)
	require.True(t, worked)
	state := requireLifecycleState(t, db, viewShortID)
	require.Equal(t, views.ViewLifecycleRebuilding, state.Lifecycle)
	require.Equal(t, uint64(2), state.BuildEpoch)
	require.Equal(t, uint64(4), state.StepCount)
	requireNoLifecycleMarkers(t, db)
}

func TestViewActivationRequiresEveryQuiescenceCondition(t *testing.T) {
	ctx := context.Background()
	const (
		viewShortID   = uint32(101)
		sourceShortID = uint32(102)
	)
	entry := lifecycleTestEntry(viewShortID, "fp", sourceShortID)
	state := views.ViewState{
		Version: views.ViewStateVersion, Lifecycle: views.ViewLifecycleBuilding,
		Fingerprint: entry.Fingerprint, BuildEpoch: 2,
		ScanCursors: map[string][]byte{"102": {}}, StepCount: 1,
	}
	tests := []struct {
		name string
		put  func(*testing.T, *DB)
	}{
		{name: "current affected work", put: func(t *testing.T, db *DB) {
			workID, value := viewAffectedTestContinuation(t)
			putLifecycleRaw(t, db, keys.NewViewWorkKey(
				viewShortID, 2, keys.ViewWorkContinuation, workID,
			).Bytes(), value)
		}},
		{name: "dirty source", put: func(t *testing.T, db *DB) {
			value, err := views.EncodeDirtyEntry(views.DirtyEntry{
				Timestamp: 1, CaptureGroupID: [16]byte{1}, GroupSize: 1,
				CollectionShortID: sourceShortID, DocShortID: 1, DocID: []byte("doc"),
			})
			require.NoError(t, err)
			putLifecycleRaw(t, db, keys.NewViewDirtyKey(1, 0).Bytes(), value)
		}},
		{name: "affecting marker", put: func(t *testing.T, db *DB) {
			putLifecycleMarker(t, db, sourceShortID, [16]byte{1}, views.InvalidationReasonTruncate,
				views.InvalidationPhaseReady, nil)
		}},
		{name: "old epoch", put: func(t *testing.T, db *DB) {
			putLifecycleRaw(t, db, keys.NewViewTraceKey(viewShortID, 1, []byte("trace"), []byte("index"), 1).Bytes(), []byte("trace"))
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db := newLifecycleTestDB(t)
			test.put(t, db)
			snapshot := db.newViewLifecycleSnapshot()
			reader := newViewStepReader(db, snapshot, nil)
			blocked, err := viewActivationBlocked(ctx, reader, snapshot.Systemstore(), entry, state)
			snapshot.Discard()
			require.NoError(t, err)
			require.True(t, blocked)
		})
	}
}

func TestViewControlCorruptStateDoesNotOverwriteAnything(t *testing.T) {
	ctx := context.Background()
	db := newLifecycleTestDB(t)
	const (
		liveView    = uint32(120)
		corruptView = uint32(121)
	)
	publishLifecycleCatalog(t, db, lifecycleTestEntry(liveView, "fp", 1))
	corrupt := []byte{1, 2, 3}
	putLifecycleRaw(t, db, keys.NewViewStateKey(corruptView).Bytes(), corrupt)

	worked, err := db.stepViewControl(ctx)
	require.Error(t, err)
	require.False(t, worked)
	_, err = db.Multistore().Systemstore().Get(ctx, keys.NewViewStateKey(liveView).Bytes())
	require.ErrorIs(t, err, corekv.ErrNotFound)
	stored, err := db.Multistore().Systemstore().Get(ctx, keys.NewViewStateKey(corruptView).Bytes())
	require.NoError(t, err)
	require.Equal(t, corrupt, stored)
}

func newLifecycleTestDB(t *testing.T) *DB {
	t.Helper()
	db := newCaptureDB(t)
	if db.viewWorker != nil {
		db.viewWorker.stop()
	}
	return db
}

func lifecycleTestEntry(viewShortID uint32, fingerprint string, sourceShortIDs ...uint32) viewCatalogEntry {
	tracked := append([]uint32(nil), sourceShortIDs...)
	return viewCatalogEntry{
		ViewShortID: viewShortID, Fingerprint: fingerprint,
		TrackedSourceShortIDs: tracked,
	}
}

func lifecycleTestCatalog(entries ...viewCatalogEntry) viewCatalogSnapshot {
	catalog := viewCatalogSnapshot{Entries: make(map[uint32]viewCatalogEntry), Tracked: make(map[uint32]struct{})}
	for _, entry := range entries {
		catalog.Entries[entry.ViewShortID] = entry
		for _, sourceShortID := range entry.TrackedSourceShortIDs {
			catalog.Tracked[sourceShortID] = struct{}{}
		}
	}
	return catalog
}

func publishLifecycleCatalog(t *testing.T, db *DB, entries ...viewCatalogEntry) {
	t.Helper()
	catalog := lifecycleTestCatalog(entries...)
	current, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	catalog.Generation = current.Generation + 1
	publish, err := db.viewCatalog.preparePublish(catalog)
	require.NoError(t, err)
	publish()
}

func putLifecycleState(t *testing.T, db *DB, viewShortID uint32, state views.ViewState) {
	t.Helper()
	value, err := views.EncodeViewState(state)
	require.NoError(t, err)
	putLifecycleRaw(t, db, keys.NewViewStateKey(viewShortID).Bytes(), value)
}

func requireLifecycleState(t *testing.T, db *DB, viewShortID uint32) views.ViewState {
	t.Helper()
	value, err := db.Multistore().Systemstore().Get(context.Background(), keys.NewViewStateKey(viewShortID).Bytes())
	require.NoError(t, err)
	state, err := views.DecodeViewState(value)
	require.NoError(t, err)
	return state
}

func putLifecycleMarker(
	t *testing.T,
	db *DB,
	subjectShortID uint32,
	controlID [16]byte,
	reason views.InvalidationReason,
	phase views.InvalidationPhase,
	cursor []byte,
) {
	t.Helper()
	value, err := views.EncodeInvalidation(views.Invalidation{
		Reason: reason, Phase: phase, DependencyCursor: cursor,
	})
	require.NoError(t, err)
	putLifecycleRaw(t, db, keys.NewViewInvalidationKey(subjectShortID, controlID).Bytes(), value)
}

func requireSingleLifecycleMarker(t *testing.T, db *DB) viewControlInvalidation {
	t.Helper()
	marker, found, err := firstViewControlInvalidation(context.Background(), db.Multistore().Systemstore())
	require.NoError(t, err)
	require.True(t, found)
	return marker
}

func requireNoLifecycleMarkers(t *testing.T, db *DB) {
	t.Helper()
	_, found, err := firstViewControlInvalidation(context.Background(), db.Multistore().Systemstore())
	require.NoError(t, err)
	require.False(t, found)
}

func putLifecycleRaw(t *testing.T, db *DB, key []byte, value []byte) {
	t.Helper()
	require.NoError(t, db.commitViewMutations(context.Background(), []views.Mutation{{Key: key, Value: value}}))
}

func deleteLifecycleRaw(t *testing.T, db *DB, key []byte) {
	t.Helper()
	require.NoError(t, db.commitViewMutations(context.Background(), []views.Mutation{{Key: key, Delete: true}}))
}

func TestTruncateCursorUsesBigEndianViewID(t *testing.T) {
	cursor := make([]byte, 4)
	binary.BigEndian.PutUint32(cursor, 0x01020304)
	require.Equal(t, []byte{1, 2, 3, 4}, cursor)
}
