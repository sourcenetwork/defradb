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

	"github.com/sourcenetwork/corekv"
	"github.com/sourcenetwork/corekv/leveldb"
	"github.com/sourcenetwork/corekv/memory"

	"github.com/sourcenetwork/defradb/internal/datastore"
	acpDB "github.com/sourcenetwork/defradb/internal/db/acp"
	"github.com/sourcenetwork/defradb/internal/db/lock"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/views"
)

func TestSelectViewCatalogEntriesEmptyMeansAll(t *testing.T) {
	catalog := viewCatalogSnapshot{Entries: map[uint32]viewCatalogEntry{
		30: {ViewShortID: 30},
		10: {ViewShortID: 10},
		20: {ViewShortID: 20},
	}}
	entries, err := selectViewCatalogEntries(catalog, nil)
	require.NoError(t, err)
	require.Equal(t, []uint32{10, 20, 30}, []uint32{
		entries[0].ViewShortID,
		entries[1].ViewShortID,
		entries[2].ViewShortID,
	})

	entries, err = selectViewCatalogEntries(catalog, []uint32{30, 10, 30})
	require.NoError(t, err)
	require.Equal(t, []uint32{10, 30}, []uint32{entries[0].ViewShortID, entries[1].ViewShortID})
}

func TestFlushViewsEmptyCatalogReturns(t *testing.T) {
	db := newViewFlushTestDB(t)
	require.NoError(t, db.flushViews(context.Background(), nil))
}

func TestViewCaughtUpActiveAndOldPrefixes(t *testing.T) {
	ctx := context.Background()
	store := newViewFlushTestStore(t)
	entry := viewCatalogEntry{
		ViewShortID:           10,
		Fingerprint:           "fingerprint",
		TrackedSourceShortIDs: []uint32{7},
	}
	putViewFlushState(t, store, entry.ViewShortID, views.ViewState{
		Version:     views.ViewStateVersion,
		Lifecycle:   views.ViewLifecycleActive,
		Fingerprint: entry.Fingerprint,
		BuildEpoch:  2,
	})

	caughtUp, err := selectedViewsCaughtUp(ctx, store, []viewCatalogEntry{entry})
	require.NoError(t, err)
	require.True(t, caughtUp)

	require.NoError(t, store.Set(ctx, keys.NewViewRowKey(entry.ViewShortID, 2, []byte("current")).Bytes(), []byte{}))
	caughtUp, err = selectedViewsCaughtUp(ctx, store, []viewCatalogEntry{entry})
	require.NoError(t, err)
	require.True(t, caughtUp)

	workKey := keys.NewViewWorkKey(entry.ViewShortID, 2, keys.ViewWorkRow, []byte("row")).Bytes()
	require.NoError(t, store.Set(ctx, workKey, []byte{}))
	caughtUp, err = selectedViewsCaughtUp(ctx, store, []viewCatalogEntry{entry})
	require.NoError(t, err)
	require.False(t, caughtUp)
	require.NoError(t, store.Delete(ctx, workKey))

	require.NoError(t, store.Set(ctx, keys.NewViewTraceKey(entry.ViewShortID, 1, []byte("trace"), nil, 1).Bytes(), []byte{}))
	caughtUp, err = selectedViewsCaughtUp(ctx, store, []viewCatalogEntry{entry})
	require.NoError(t, err)
	require.False(t, caughtUp)
}

func TestViewCaughtUpLifecycleErrors(t *testing.T) {
	ctx := context.Background()
	entry := viewCatalogEntry{ViewShortID: 10, Fingerprint: "fingerprint"}

	t.Run("degraded typed result", func(t *testing.T) {
		store := newViewFlushTestStore(t)
		putViewFlushState(t, store, entry.ViewShortID, views.ViewState{
			Version:        views.ViewStateVersion,
			Lifecycle:      views.ViewLifecycleDegraded,
			DegradedReason: "document is too large",
			Fingerprint:    entry.Fingerprint,
			BuildEpoch:     1,
		})
		_, err := selectedViewsCaughtUp(ctx, store, []viewCatalogEntry{entry})
		require.ErrorIs(t, err, errViewDegraded)
		var degraded *viewDegradedError
		require.ErrorAs(t, err, &degraded)
		require.Equal(t, entry.ViewShortID, degraded.ViewShortID)
		require.Equal(t, "document is too large", degraded.Reason)
	})

	t.Run("dropping", func(t *testing.T) {
		store := newViewFlushTestStore(t)
		putViewFlushState(t, store, entry.ViewShortID, views.ViewState{
			Version:     views.ViewStateVersion,
			Lifecycle:   views.ViewLifecycleDropping,
			Fingerprint: entry.Fingerprint,
			BuildEpoch:  1,
		})
		_, err := selectedViewsCaughtUp(ctx, store, []viewCatalogEntry{entry})
		require.ErrorContains(t, err, "dropping")
	})

	t.Run("missing and stale state wait", func(t *testing.T) {
		store := newViewFlushTestStore(t)
		caughtUp, err := selectedViewsCaughtUp(ctx, store, []viewCatalogEntry{entry})
		require.NoError(t, err)
		require.False(t, caughtUp)

		putViewFlushState(t, store, entry.ViewShortID, views.ViewState{
			Version: views.ViewStateVersion, Lifecycle: views.ViewLifecycleActive,
			Fingerprint: "stale", BuildEpoch: 1,
		})
		caughtUp, err = selectedViewsCaughtUp(ctx, store, []viewCatalogEntry{entry})
		require.NoError(t, err)
		require.False(t, caughtUp)
	})
}

func TestFlushViewsRejectsMissingSelectionAndCancellation(t *testing.T) {
	db := newViewFlushTestDB(t)
	publishViewFlushCatalog(t, db, viewCatalogEntry{ViewShortID: 10, Fingerprint: "fingerprint"})

	require.ErrorContains(t, db.flushViews(context.Background(), []uint32{99}), "not in the catalog")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, db.flushViews(ctx, []uint32{10}), context.Canceled)
}

func TestAffectingViewInvalidationUsesReasonBeforeSubject(t *testing.T) {
	ctx := context.Background()
	store := newViewFlushTestStore(t)
	viewShortID := uint32(10)
	sourceShortIDs := []uint32{7}

	putViewFlushInvalidation(t, store, 7, [16]byte{1}, views.Invalidation{
		Reason: views.InvalidationReasonDefinition, Timestamp: 1, Phase: views.InvalidationPhaseReady,
	})
	putViewFlushInvalidation(t, store, 10, [16]byte{2}, views.Invalidation{
		Reason: views.InvalidationReasonTruncate, Timestamp: 1, Phase: views.InvalidationPhaseReady,
	})
	putViewFlushInvalidation(t, store, 11, [16]byte{3}, views.Invalidation{
		Reason: views.InvalidationReasonRepair, Timestamp: 1, Phase: views.InvalidationPhaseReady,
	})
	pending, err := hasAffectingViewInvalidation(ctx, store, viewShortID, sourceShortIDs)
	require.NoError(t, err)
	require.False(t, pending)

	putViewFlushInvalidation(t, store, 7, [16]byte{4}, views.Invalidation{
		Reason: views.InvalidationReasonTruncate, Timestamp: 1, Phase: views.InvalidationPhaseDeleting,
	})
	pending, err = hasAffectingViewInvalidation(ctx, store, viewShortID, sourceShortIDs)
	require.NoError(t, err)
	require.True(t, pending)
}

func TestSelectedViewsCaughtUpDirtyRelevance(t *testing.T) {
	ctx := context.Background()
	store := newViewFlushTestStore(t)
	entry := viewCatalogEntry{
		ViewShortID:           10,
		Fingerprint:           "fingerprint",
		TrackedSourceShortIDs: []uint32{7},
	}
	putViewFlushState(t, store, entry.ViewShortID, views.ViewState{
		Version:     views.ViewStateVersion,
		Lifecycle:   views.ViewLifecycleActive,
		Fingerprint: entry.Fingerprint,
		BuildEpoch:  1,
	})
	putViewFlushDirty(t, store, 1, 8)

	caughtUp, err := selectedViewsCaughtUp(ctx, store, []viewCatalogEntry{entry})
	require.NoError(t, err)
	require.True(t, caughtUp)

	putViewFlushDirty(t, store, 2, 7)
	caughtUp, err = selectedViewsCaughtUp(ctx, store, []viewCatalogEntry{entry})
	require.NoError(t, err)
	require.False(t, caughtUp)
}

func TestRepairViewDurableAndIdempotent(t *testing.T) {
	ctx := context.Background()
	db := newViewFlushTestDB(t)
	entry := viewCatalogEntry{ViewShortID: 10, Fingerprint: "unchanged"}
	publishViewFlushCatalog(t, db, entry)

	require.NoError(t, db.repairView(ctx, entry.ViewShortID))
	require.NoError(t, db.repairView(ctx, entry.ViewShortID))

	iterator, err := datastore.SystemstoreFrom(db.rootstore).Iterator(ctx, corekv.IterOptions{
		Prefix: keys.NewViewInvalidationSubjectPrefix(entry.ViewShortID).Bytes(),
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, iterator.Close()) }()
	requireNext := func() views.Invalidation {
		require.True(t, requireNextIterator(t, iterator))
		value, err := iterator.Value()
		require.NoError(t, err)
		invalidation, err := views.DecodeInvalidation(value)
		require.NoError(t, err)
		return invalidation
	}
	invalidation := requireNext()
	require.Equal(t, views.InvalidationReasonRepair, invalidation.Reason)
	require.Equal(t, views.InvalidationPhaseReady, invalidation.Phase)
	require.Nil(t, invalidation.DependencyCursor)
	require.False(t, requireNextIterator(t, iterator))
}

func TestFlushViewsBarrierConvergesWithoutHoldingSnapshot(t *testing.T) {
	ctx := context.Background()
	rootstore, err := leveldb.NewDatastore(t.TempDir(), nil)
	require.NoError(t, err)
	adminInfo, err := acpDB.NewNACInfo(ctx, "", false)
	require.NoError(t, err)
	db, err := newDB(ctx, rootstore, adminInfo)
	require.NoError(t, err)
	t.Cleanup(db.Close)

	_, _, _, viewShortID := addCatalogTestView(t, db)
	flushCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	require.NoError(t, db.flushViews(flushCtx, nil))

	value, err := db.Multistore().Systemstore().Get(ctx, keys.NewViewStateKey(viewShortID).Bytes())
	require.NoError(t, err)
	state, err := views.DecodeViewState(value)
	require.NoError(t, err)
	require.Equal(t, views.ViewLifecycleActive, state.Lifecycle)
	firstEpoch := state.BuildEpoch
	require.NoError(t, db.repairView(flushCtx, viewShortID))
	require.NoError(t, db.flushViews(flushCtx, []uint32{viewShortID}))
	value, err = db.Multistore().Systemstore().Get(ctx, keys.NewViewStateKey(viewShortID).Bytes())
	require.NoError(t, err)
	state, err = views.DecodeViewState(value)
	require.NoError(t, err)
	require.Equal(t, views.ViewLifecycleActive, state.Lifecycle)
	require.Equal(t, firstEpoch+1, state.BuildEpoch)
	state.Lifecycle = views.ViewLifecycleDegraded
	state.DegradedReason = "still too large"
	value, err = views.EncodeViewState(state)
	require.NoError(t, err)
	require.NoError(t, db.commitViewMutations(flushCtx, []views.Mutation{{
		Key: keys.NewViewStateKey(viewShortID).Bytes(), Value: value,
	}}))
	err = db.flushViews(flushCtx, []uint32{viewShortID})
	require.ErrorIs(t, err, errViewDegraded)
}

func newViewFlushTestDB(t *testing.T) *DB {
	t.Helper()
	rootstore := memory.NewDatastore(context.Background())
	t.Cleanup(func() { require.NoError(t, rootstore.Close()) })
	return &DB{
		rootstore:   rootstore,
		lockSet:     lock.NewLockSet(),
		viewCatalog: newViewPlanCatalog(),
	}
}

func newViewFlushTestStore(t *testing.T) corekv.ReaderWriter {
	t.Helper()
	rootstore := memory.NewDatastore(context.Background())
	t.Cleanup(func() { require.NoError(t, rootstore.Close()) })
	return datastore.SystemstoreFrom(rootstore)
}

func publishViewFlushCatalog(t *testing.T, db *DB, entries ...viewCatalogEntry) {
	t.Helper()
	catalogEntries := make(map[uint32]viewCatalogEntry, len(entries))
	for _, entry := range entries {
		catalogEntries[entry.ViewShortID] = entry
	}
	publish, err := db.viewCatalog.preparePublish(viewCatalogSnapshot{Generation: 1, Entries: catalogEntries})
	require.NoError(t, err)
	publish()
}

func putViewFlushState(
	t *testing.T,
	store corekv.ReaderWriter,
	viewShortID uint32,
	state views.ViewState,
) {
	t.Helper()
	value, err := views.EncodeViewState(state)
	require.NoError(t, err)
	require.NoError(t, store.Set(context.Background(), keys.NewViewStateKey(viewShortID).Bytes(), value))
}

func putViewFlushInvalidation(
	t *testing.T,
	store corekv.ReaderWriter,
	subjectShortID uint32,
	controlID [16]byte,
	invalidation views.Invalidation,
) {
	t.Helper()
	value, err := views.EncodeInvalidation(invalidation)
	require.NoError(t, err)
	require.NoError(t, store.Set(
		context.Background(),
		keys.NewViewInvalidationKey(subjectShortID, controlID).Bytes(),
		value,
	))
}

func putViewFlushDirty(t *testing.T, store corekv.ReaderWriter, sequence uint64, sourceShortID uint32) {
	t.Helper()
	value, err := views.EncodeDirtyEntry(views.DirtyEntry{
		Timestamp:         1,
		CaptureGroupID:    [16]byte{byte(sequence)},
		GroupSize:         1,
		CollectionShortID: sourceShortID,
		DocShortID:        sequence,
		DocID:             []byte("doc"),
	})
	require.NoError(t, err)
	require.NoError(t, store.Set(
		context.Background(),
		keys.NewViewDirtyKey(sequence, 0).Bytes(),
		value,
	))
}

func requireNextIterator(t *testing.T, iterator corekv.Iterator) bool {
	t.Helper()
	hasNext, err := iterator.Next()
	require.NoError(t, err)
	return hasNext
}
