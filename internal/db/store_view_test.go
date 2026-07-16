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
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
	acpDB "github.com/sourcenetwork/defradb/internal/db/acp"
	"github.com/sourcenetwork/defradb/internal/db/description"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/views"
)

func TestViewLifecycleAPIsSelectionAndManualHandling(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	t.Cleanup(db.Close)

	_, err = db.AddCollection(ctx, `type User { name: String age: Int }`)
	require.NoError(t, err)
	incremental, err := db.AddView(
		ctx,
		`User { name }`,
		`type IncrementalUser @materialized(if: true, incremental: true) { name: String }`,
	)
	require.NoError(t, err)
	manual, err := db.AddView(
		ctx,
		`User { age }`,
		`type ManualUser @materialized(if: true) { age: Int }`,
	)
	require.NoError(t, err)

	// A broad/default operation filters manual views and operates on incremental views only.
	require.NoError(t, db.FlushViews(ctx))
	statuses, err := db.ListViewStatus(ctx)
	require.NoError(t, err)
	require.Len(t, statuses, 2)
	incrementalStatus := requireViewStatusNamed(t, statuses, "IncrementalUser")
	require.True(t, incrementalStatus.IsIncremental)
	require.Equal(t, string(views.ViewLifecycleActive), incrementalStatus.Lifecycle)
	require.NotEmpty(t, incrementalStatus.Fingerprint)
	require.Equal(t, uint64(1), incrementalStatus.Build.SourcesDone)
	require.Equal(t, uint64(1), incrementalStatus.Build.SourcesTotal)
	manualStatus := requireViewStatusNamed(t, statuses, "ManualUser")
	require.False(t, manualStatus.IsIncremental)
	require.Equal(t, "manual", manualStatus.Lifecycle)

	require.NotEmpty(t, incremental[0].CollectionID)
	byCollectionID := options.Views().SetCollectionID(incremental[0].CollectionID)
	require.NoError(t, db.FlushViews(ctx, byCollectionID))
	statuses, err = db.ListViewStatus(ctx, byCollectionID)
	require.NoError(t, err)
	require.Len(t, statuses, 1)
	require.Equal(t, "IncrementalUser", statuses[0].Name)

	byCollectionSetID := options.Views().SetCollectionSetID("missing-set")
	require.NoError(t, db.RepairViews(ctx, byCollectionSetID))
	require.NoError(t, db.FlushViews(ctx, byCollectionSetID))
	statuses, err = db.ListViewStatus(ctx, byCollectionSetID)
	require.NoError(t, err)
	require.Empty(t, statuses)

	manualSelection := options.Views().SetCollectionName("ManualUser")
	require.ErrorIs(t, db.FlushViews(ctx, manualSelection), client.ErrViewNotIncremental)
	require.ErrorIs(t, db.RepairViews(ctx, manualSelection), client.ErrViewNotIncremental)

	incrementalSelection := options.Views().SetVersionID(incremental[0].VersionID)
	before := incrementalStatus.StepCount
	require.NoError(t, db.RepairViews(ctx, incrementalSelection))
	statuses, err = db.ListViewStatus(ctx, incrementalSelection)
	require.NoError(t, err)
	require.Greater(t, statuses[0].StepCount, before)
	require.NoError(t, db.FlushViews(ctx, incrementalSelection))

	catalog, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	var viewShortID uint32
	for id, entry := range catalog.Entries {
		if entry.ViewVersionID == incremental[0].VersionID {
			viewShortID = id
			break
		}
	}
	require.NotZero(t, viewShortID)
	stateValue, err := db.Multistore().Systemstore().Get(ctx, keys.NewViewStateKey(viewShortID).Bytes())
	require.NoError(t, err)
	state, err := views.DecodeViewState(stateValue)
	require.NoError(t, err)
	state.Lifecycle = views.ViewLifecycleDegraded
	state.DegradedReason = "forced test degradation"
	stateValue, err = views.EncodeViewState(state)
	require.NoError(t, err)
	require.NoError(t, db.commitViewMutations(ctx, []views.Mutation{{
		Key: keys.NewViewStateKey(viewShortID).Bytes(), Value: stateValue,
	}}))
	require.ErrorIs(t, db.FlushViews(ctx, incrementalSelection), client.ErrViewDegraded)

	// An inactive manual version is excluded by default, included by GetInactive,
	// and selected by VersionID even without GetInactive.
	txnClient, err := db.NewTxn(false)
	require.NoError(t, err)
	txn, ok := txnClient.(*Txn)
	require.True(t, ok)
	txnCtx := InitContext(ctx, txn)
	inactiveManual := manual[0]
	inactiveManual.IsActive = false
	require.NoError(t, description.SaveCollection(txnCtx, db.collectionRepository, inactiveManual))
	require.NoError(t, txn.Commit())

	statuses, err = db.ListViewStatus(ctx)
	require.NoError(t, err)
	require.Len(t, statuses, 1)
	statuses, err = db.ListViewStatus(ctx, options.Views().SetGetInactive(true))
	require.NoError(t, err)
	require.Len(t, statuses, 2)
	statuses, err = db.ListViewStatus(ctx, options.Views().SetVersionID(inactiveManual.VersionID))
	require.NoError(t, err)
	require.Len(t, statuses, 1)
	require.Equal(t, "manual", statuses[0].Lifecycle)
	require.ErrorIs(
		t,
		db.FlushViews(ctx, options.Views().SetVersionID(inactiveManual.VersionID)),
		client.ErrViewNotIncremental,
	)

	txnClient, err = db.NewTxn(false)
	require.NoError(t, err)
	txn, ok = txnClient.(*Txn)
	require.True(t, ok)
	txnCtx = InitContext(ctx, txn)
	inactiveIncremental := incremental[0]
	inactiveIncremental.IsActive = false
	require.NoError(t, description.SaveCollection(txnCtx, db.collectionRepository, inactiveIncremental))
	require.NoError(t, txn.Commit())
	require.NoError(t, db.reloadViewCatalog(ctx))

	inactiveSelection := options.Views().SetVersionID(inactiveIncremental.VersionID)
	statuses, err = db.ListViewStatus(ctx, inactiveSelection)
	require.NoError(t, err)
	require.Len(t, statuses, 1)
	require.Equal(t, "inactive", statuses[0].Lifecycle)
	require.ErrorIs(t, db.FlushViews(ctx, inactiveSelection), ErrViewInactive)
	require.ErrorIs(t, db.RepairViews(ctx, inactiveSelection), ErrViewInactive)
	inactiveByName := options.Views().SetCollectionName("IncrementalUser").SetGetInactive(true)
	require.ErrorIs(t, db.FlushViews(ctx, inactiveByName), ErrViewInactive)
	require.ErrorIs(t, db.RepairViews(ctx, inactiveByName), ErrViewInactive)
	require.ErrorIs(t, db.FlushViews(ctx, options.Views().SetGetInactive(true)), ErrViewInactive)
}

func TestListViewStatusReportsDurablePendingWork(t *testing.T) {
	db := newCaptureDB(t)
	_, view, sourceShortID, viewShortID := addCatalogTestView(t, db)
	store := db.Multistore().Systemstore()
	putViewFlushDirty(t, store, 1, sourceShortID)
	putViewFlushInvalidation(t, store, sourceShortID, [16]byte{1}, views.Invalidation{
		Reason: views.InvalidationReasonTruncate, Timestamp: 2, Phase: views.InvalidationPhaseReady,
	})
	require.NoError(t, store.Set(
		context.Background(),
		keys.NewViewWorkKey(viewShortID, 1, keys.ViewWorkContinuation, []byte("continuation")).Bytes(),
		[]byte("cursor"),
	))
	require.NoError(t, store.Set(
		context.Background(),
		keys.NewViewWorkKey(viewShortID, 1, keys.ViewWorkRow, []byte("row")).Bytes(),
		[]byte("row"),
	))

	statuses, err := db.ListViewStatus(
		context.Background(),
		options.Views().SetVersionID(view.VersionID),
	)
	require.NoError(t, err)
	require.Len(t, statuses, 1)
	require.Equal(t, string(views.ViewLifecycleBuilding), statuses[0].Lifecycle)
	require.Equal(t, uint64(1), statuses[0].Pending.Dirty)
	require.Equal(t, uint64(1), statuses[0].Pending.Invalidations)
	require.Equal(t, uint64(1), statuses[0].Pending.Continuations)
	require.Equal(t, uint64(1), statuses[0].Pending.Assemblies)
	require.Equal(t, uint64(1), statuses[0].Pending.Scans)
	require.Positive(t, statuses[0].Pending.Bytes)
	require.Equal(t, int64(1), statuses[0].Pending.OldestUnixMilli)
}

func TestViewLifecycleAPIsCheckRefreshPermission(t *testing.T) {
	db := &DB{nodeACP: acpDB.NACInfo{
		NodeACPDesc: acpDB.NodeACPDesc{Status: client.NACEnabled},
	}}
	ctx := context.Background()

	_, listErr := db.ListViewStatus(ctx)
	repairErr := db.RepairViews(ctx)
	flushErr := db.FlushViews(ctx)
	for _, err := range []error{listErr, repairErr, flushErr} {
		require.Error(t, err)
		require.True(t, errors.Is(err, client.ErrNACIsEnabledButInstanceIsNotAvailable))
	}
}

func requireViewStatusNamed(t *testing.T, statuses []client.ViewStatus, name string) client.ViewStatus {
	t.Helper()
	for _, status := range statuses {
		if status.Name == name {
			return status
		}
	}
	require.FailNow(t, "view status not found", name)
	return client.ViewStatus{}
}
