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
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	badgerds "github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/corekv"
	"github.com/sourcenetwork/corekv/badger"
	"github.com/sourcenetwork/immutable"
	"github.com/sourcenetwork/lens/host-go/config/model"

	"github.com/sourcenetwork/defradb/client"
	acpDB "github.com/sourcenetwork/defradb/internal/db/acp"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/views"
)

const (
	viewWorkerSourceQuery = `User(filter: {active: {_eq: true}}) { display: name score: rank payload }`
	viewWorkerViewQuery   = `UserView { display score payload }`
)

func TestSelectRunnableContinuationViewRoundRobinsAndSurvivesNewSnapshot(t *testing.T) {
	ctx, db, worker := newViewGCTestDB(t)
	workID, workValue := viewAffectedTestContinuation(t)
	groupID := [16]byte{9}
	groupValue, err := views.EncodeGroupWork(views.GroupWork{
		Sequence: 1, CaptureGroupID: groupID, GroupSize: 1, Phase: views.GroupWorkIngest,
	})
	require.NoError(t, err)
	require.NoError(t, db.commitViewMutations(ctx, []views.Mutation{
		{Key: keys.NewViewWorkKey(2, 1, keys.ViewWorkContinuation, workID).Bytes(), Value: workValue},
		{Key: keys.NewViewWorkKey(5, 1, keys.ViewWorkContinuation, workID).Bytes(), Value: workValue},
		{Key: keys.NewViewWorkKey(7, 1, keys.ViewWorkContinuation, groupID[:]).Bytes(), Value: groupValue},
	}))
	plans := []views.RunnablePlan{{ViewShortID: 2, Epoch: 1}, {ViewShortID: 5, Epoch: 1}, {ViewShortID: 7, Epoch: 1}}

	for _, test := range []struct {
		after    uint32
		expected uint32
	}{{0, 2}, {2, 5}, {5, 2}} {
		snapshot := worker.newViewReadTxn()
		selected, err := selectRunnableContinuationView(ctx, snapshot, plans, test.after)
		snapshot.Discard()
		require.NoError(t, err)
		require.Equal(t, test.expected, selected)
	}

	restartedSnapshot := worker.newViewReadTxn()
	selected, err := selectRunnableContinuationView(ctx, restartedSnapshot, plans, 2)
	restartedSnapshot.Discard()
	require.NoError(t, err)
	require.Equal(t, uint32(5), selected)
}

func TestSelectRunnableContinuationViewDiscoversPersistedWorkAfterRestart(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir()
	db := openStoppedViewWorkerDB(t, ctx, path)
	workID, workValue := viewAffectedTestContinuation(t)
	key := keys.NewViewWorkKey(4, 2, keys.ViewWorkContinuation, workID).Bytes()
	require.NoError(t, db.commitViewMutations(ctx, []views.Mutation{{Key: key, Value: workValue}}))
	db.Close()

	db = openStoppedViewWorkerDB(t, ctx, path)
	defer func() { db.Close() }()
	snapshot := db.viewWorker.newViewReadTxn()
	selected, err := selectRunnableContinuationView(
		ctx, snapshot, []views.RunnablePlan{{ViewShortID: 4, Epoch: 2}}, 0,
	)
	snapshot.Discard()
	require.NoError(t, err)
	require.Equal(t, uint32(4), selected)
}

func TestSelectRunnableContinuationViewRejectsMalformedContinuation(t *testing.T) {
	ctx, db, worker := newViewGCTestDB(t)
	key := keys.NewViewWorkKey(3, 1, keys.ViewWorkContinuation, []byte("malformed")).Bytes()
	require.NoError(t, db.commitViewMutations(ctx, []views.Mutation{{Key: key, Value: []byte{1}}}))
	snapshot := worker.newViewReadTxn()
	selected, err := selectRunnableContinuationView(
		ctx, snapshot, []views.RunnablePlan{{ViewShortID: 3, Epoch: 1}}, 0,
	)
	snapshot.Discard()
	require.Zero(t, selected)
	require.ErrorIs(t, err, views.ErrCorruptViewState)
	var failure *viewStepFailure
	require.ErrorAs(t, err, &failure)
	require.Equal(t, uint32(3), failure.viewShortID)
	require.ErrorIs(t, failure.err, views.ErrCorruptViewState)
}

func viewAffectedTestContinuation(t *testing.T) ([]byte, []byte) {
	t.Helper()
	generation := [16]byte{1}
	workID := make([]byte, 21)
	workID[0] = 'b'
	copy(workID[1:17], generation[:])
	value, err := views.EncodeAffectedWork(views.AffectedWork{
		OriginDocShortID: 1,
		Tasks:            []views.AffectedTask{{RuleID: 1, Seed: []byte("seed")}},
	})
	require.NoError(t, err)
	return workID, value
}

func TestViewWorkerCreateWriteFlush(t *testing.T) {
	ctx := context.Background()
	db := openStoppedViewWorkerDB(t, ctx, t.TempDir())
	defer func() { db.Close() }()

	source := addViewWorkerSource(t, ctx, db)
	addViewWorkerDocument(t, ctx, source, "preexisting", true, 1, "before")
	entry := addViewWorkerView(t, ctx, db, "UserView")
	addViewWorkerDocument(t, ctx, source, "matching", true, 2, "after")
	addViewWorkerDocument(t, ctx, source, "filtered", false, 3, "ignored")

	startViewWorker(t, db, defaultViewWorkerConfig())
	flushViewWorker(t, ctx, db, entry.ViewShortID)

	state := requireViewWorkerState(t, ctx, db, entry.ViewShortID)
	require.Equal(t, views.ViewLifecycleActive, state.Lifecycle)
	require.Equal(t, uint64(1), state.BuildEpoch)
	require.Equal(t, entry.Fingerprint, state.Fingerprint)
	require.Len(t, entry.TrackedSourceShortIDs, 1)
	require.Empty(t, state.ScanCursors)
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db, keys.NewViewDirtyPrefix().Bytes()))
	requireStoredViewWorkerOracle(t, ctx, db, entry.ViewShortID, viewWorkerViewQuery)
}

func TestViewWorkerRestartMidBackfill(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir()
	db := openStoppedViewWorkerDB(t, ctx, path)
	defer func() { db.Close() }()

	source := addViewWorkerSource(t, ctx, db)
	addViewWorkerDocument(t, ctx, source, "one", true, 1, "one")
	addViewWorkerDocument(t, ctx, source, "two", true, 2, "two")
	addViewWorkerDocument(t, ctx, source, "three", true, 3, "three")
	entry := addViewWorkerView(t, ctx, db, "UserView")
	db.viewWorker.config.MaxEntries = 1

	progressed, err := db.viewWorker.step(ctx)
	require.NoError(t, err)
	require.True(t, progressed)
	state := requireViewWorkerState(t, ctx, db, entry.ViewShortID)
	require.Equal(t, views.ViewLifecycleBuilding, state.Lifecycle)
	require.Equal(t, uint64(1), state.BuildEpoch)
	require.Len(t, state.ScanCursors, 1)
	for _, cursor := range state.ScanCursors {
		require.Len(t, cursor, 8)
		require.Equal(t, uint64(1), binary.BigEndian.Uint64(cursor))
	}
	require.Len(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewWorkKindPrefix(entry.ViewShortID, state.BuildEpoch, keys.ViewWorkRow).Bytes()), 1)

	oldDB := db
	oldCatalog := oldDB.viewCatalog
	oldWorker := oldDB.viewWorker
	oldDB.Close()
	db = openRunningViewWorkerDB(t, ctx, path)
	require.NotSame(t, oldDB, db)
	require.NotSame(t, oldCatalog, db.viewCatalog)
	require.NotSame(t, oldWorker, db.viewWorker)
	flushViewWorker(t, ctx, db, entry.ViewShortID)

	requireStoredViewWorkerOracle(t, ctx, db, entry.ViewShortID, viewWorkerViewQuery)
}

func TestViewWorkerRestartMidDrain(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir()
	db := openStoppedViewWorkerDB(t, ctx, path)
	defer func() { db.Close() }()

	source := addViewWorkerSource(t, ctx, db)
	addViewWorkerDocument(t, ctx, source, "initial", true, 1, "initial")
	entry := addViewWorkerView(t, ctx, db, "UserView")
	startViewWorker(t, db, defaultViewWorkerConfig())
	flushViewWorker(t, ctx, db, entry.ViewShortID)
	db.viewWorker.stop()

	addViewWorkerDocumentsTxn(t, ctx, db, source,
		viewWorkerDocumentSpec{"first-txn-row", true, 2, "first"},
		viewWorkerDocumentSpec{"second-txn-row", true, 3, "second"},
	)

	db.viewWorker.config.MaxEntries = 1
	progressed, err := db.viewWorker.step(ctx)
	require.NoError(t, err)
	require.True(t, progressed)
	dirty := scanViewWorkerPrefix(t, ctx, db, keys.NewViewDirtyPrefix().Bytes())
	require.Len(t, dirty, 2)
	workPairs := scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewWorkKindPrefix(entry.ViewShortID, 1, keys.ViewWorkContinuation).Bytes())
	require.Len(t, workPairs, 1)
	work, err := views.DecodeGroupWork(workPairs[0].value)
	require.NoError(t, err)
	require.Equal(t, views.GroupWorkIngest, work.Phase)
	require.Equal(t, uint32(1), work.NextOrdinal)
	require.Equal(t, uint32(2), work.GroupSize)

	db.Close()
	db = openRunningViewWorkerDB(t, ctx, path)
	flushViewWorker(t, ctx, db, entry.ViewShortID)
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db, keys.NewViewDirtyPrefix().Bytes()))
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db, keys.NewViewWorkPrefix().Bytes()))

	requireStoredViewWorkerOracle(t, ctx, db, entry.ViewShortID, viewWorkerViewQuery)
}

func TestViewWorkerFingerprintRebuildAndIndexExclusion(t *testing.T) {
	ctx := context.Background()
	db := openStoppedViewWorkerDB(t, ctx, t.TempDir())
	defer func() { db.Close() }()

	source := addViewWorkerSource(t, ctx, db)
	addViewWorkerDocument(t, ctx, source, "initial", true, 1, "initial")
	entry := addViewWorkerView(t, ctx, db, "UserView")
	startViewWorker(t, db, defaultViewWorkerConfig())
	flushViewWorker(t, ctx, db, entry.ViewShortID)
	db.viewWorker.stop()
	before := requireViewWorkerState(t, ctx, db, entry.ViewShortID)
	beforeCatalog := requireViewWorkerCatalogEntry(t, db, entry.ViewShortID)

	_, err := source.NewIndex(ctx, client.NewIndexRequest{
		Fields: []client.IndexedFieldDescription{{Name: "name"}},
	})
	require.NoError(t, err)
	afterIndexCatalog := requireViewWorkerCatalogEntry(t, db, entry.ViewShortID)
	afterIndex := requireViewWorkerState(t, ctx, db, entry.ViewShortID)
	require.Equal(t, beforeCatalog.Fingerprint, afterIndexCatalog.Fingerprint)
	require.Equal(t, before.BuildEpoch, afterIndex.BuildEpoch)
	require.Equal(t, before.StepCount, afterIndex.StepCount)
	requireNoAffectingViewWorkerMarker(t, ctx, db, afterIndexCatalog)

	require.NoError(t, db.PatchCollection(
		ctx,
		`[{"op":"add","path":"/User/Fields/-","value":{"Name":"note","Kind":"String"}}]`,
		immutable.None[model.Lens](),
	))
	afterPatchCatalog := requireViewWorkerCatalogEntry(t, db, entry.ViewShortID)
	require.NotEqual(t, beforeCatalog.Fingerprint, afterPatchCatalog.Fingerprint)
	requireAffectingViewWorkerMarker(t, ctx, db, afterPatchCatalog)
	patchedSource, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)
	addViewWorkerDocument(t, ctx, patchedSource, "after-definition", true, 2, "new")
	require.Len(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewRowEpochPrefix(entry.ViewShortID, before.BuildEpoch).Bytes()), 1)
	requireViewWorkerQueryParity(t, ctx, db, viewWorkerViewQuery)

	startViewWorker(t, db, defaultViewWorkerConfig())
	flushViewWorker(t, ctx, db, entry.ViewShortID)
	afterRebuild := requireViewWorkerState(t, ctx, db, entry.ViewShortID)
	require.Greater(t, afterRebuild.BuildEpoch, before.BuildEpoch)
	require.Equal(t, afterPatchCatalog.Fingerprint, afterRebuild.Fingerprint)
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewTraceEpochPrefix(entry.ViewShortID, before.BuildEpoch).Bytes()))
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewRowEpochPrefix(entry.ViewShortID, before.BuildEpoch).Bytes()))
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewWorkEpochPrefix(entry.ViewShortID, before.BuildEpoch).Bytes()))

	requireStoredViewWorkerOracle(t, ctx, db, entry.ViewShortID, viewWorkerViewQuery)
}

func TestViewWorkerTruncateFallbackAndRestart(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir()
	db := openStoppedViewWorkerDB(t, ctx, path)
	defer func() { db.Close() }()

	source := addViewWorkerSource(t, ctx, db)
	addViewWorkerDocument(t, ctx, source, "one", true, 1, "one")
	addViewWorkerDocument(t, ctx, source, "two", true, 2, "two")
	entry := addViewWorkerView(t, ctx, db, "UserView")
	startViewWorker(t, db, defaultViewWorkerConfig())
	flushViewWorker(t, ctx, db, entry.ViewShortID)
	before := requireViewWorkerState(t, ctx, db, entry.ViewShortID)
	oldRows := scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewRowEpochPrefix(entry.ViewShortID, before.BuildEpoch).Bytes())
	require.Len(t, oldRows, 2)
	db.viewWorker.stop()

	require.NoError(t, source.Truncate(ctx))
	catalogEntry := requireViewWorkerCatalogEntry(t, db, entry.ViewShortID)
	requireAffectingViewWorkerMarker(t, ctx, db, catalogEntry)
	markers := scanViewWorkerPrefix(t, ctx, db, keys.NewViewInvalidationPrefix().Bytes())
	require.NotEmpty(t, markers)
	foundReadyTruncate := false
	for _, marker := range markers {
		invalidation, err := views.DecodeInvalidation(marker.value)
		require.NoError(t, err)
		if invalidation.Reason == views.InvalidationReasonTruncate {
			require.Equal(t, views.InvalidationPhaseReady, invalidation.Phase)
			foundReadyTruncate = true
		}
	}
	require.True(t, foundReadyTruncate)
	require.Len(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewRowEpochPrefix(entry.ViewShortID, before.BuildEpoch).Bytes()), 2)
	requireViewWorkerQueryParity(t, ctx, db, viewWorkerViewQuery)

	db.Close()
	db = openRunningViewWorkerDB(t, ctx, path)
	flushViewWorker(t, ctx, db, entry.ViewShortID)
	after := requireViewWorkerState(t, ctx, db, entry.ViewShortID)
	require.Greater(t, after.BuildEpoch, before.BuildEpoch)
	requireNoAffectingViewWorkerMarker(t, ctx, db,
		requireViewWorkerCatalogEntry(t, db, entry.ViewShortID))
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewTraceEpochPrefix(entry.ViewShortID, before.BuildEpoch).Bytes()))
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewRowEpochPrefix(entry.ViewShortID, before.BuildEpoch).Bytes()))
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewWorkEpochPrefix(entry.ViewShortID, before.BuildEpoch).Bytes()))

	requireStoredViewWorkerOracle(t, ctx, db, entry.ViewShortID, viewWorkerViewQuery)
}

func TestViewWorkerDropCleansOwnedStateAndRecreate(t *testing.T) {
	ctx := context.Background()
	db := openStoppedViewWorkerDB(t, ctx, t.TempDir())
	defer func() { db.Close() }()

	source := addViewWorkerSource(t, ctx, db)
	addViewWorkerDocument(t, ctx, source, "initial", true, 1, "initial")
	entry := addViewWorkerView(t, ctx, db, "UserView")
	sibling := addViewWorkerView(t, ctx, db, "UserViewSibling")
	startViewWorker(t, db, defaultViewWorkerConfig())
	flushViewWorker(t, ctx, db, entry.ViewShortID, sibling.ViewShortID)
	db.viewWorker.stop()

	addViewWorkerDocumentsTxn(t, ctx, db, source,
		viewWorkerDocumentSpec{"pending-one", true, 2, "one"},
		viewWorkerDocumentSpec{"pending-two", true, 3, "two"},
	)
	require.NoError(t, db.DeleteCollection(ctx, []string{"UserView"}))
	driveViewWorkerControl(t, ctx, db)
	driveViewWorkerGC(t, ctx, db)

	require.Empty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewTraceViewPrefix(entry.ViewShortID).Bytes()))
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewRowViewPrefix(entry.ViewShortID).Bytes()))
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewWorkViewPrefix(entry.ViewShortID).Bytes()))
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewStateKey(entry.ViewShortID).Bytes()))
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewInvalidationSubjectPrefix(entry.ViewShortID).Bytes()))
	require.Len(t, scanViewWorkerPrefix(t, ctx, db, keys.NewViewDirtyPrefix().Bytes()), 2)
	require.NotEmpty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewRowViewPrefix(sibling.ViewShortID).Bytes()))

	recreated := addViewWorkerView(t, ctx, db, "UserView")
	require.NotEqual(t, entry.ViewShortID, recreated.ViewShortID)
	startViewWorker(t, db, defaultViewWorkerConfig())
	flushViewWorker(t, ctx, db, sibling.ViewShortID, recreated.ViewShortID)
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewTraceViewPrefix(entry.ViewShortID).Bytes()))
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewRowViewPrefix(entry.ViewShortID).Bytes()))
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewWorkViewPrefix(entry.ViewShortID).Bytes()))
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewStateKey(entry.ViewShortID).Bytes()))
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewInvalidationSubjectPrefix(entry.ViewShortID).Bytes()))

	requireStoredViewWorkerOracle(t, ctx, db, recreated.ViewShortID, viewWorkerViewQuery)
}

func TestViewWorkerDegradeFallbackRepair(t *testing.T) {
	ctx := context.Background()
	db := openStoppedViewWorkerDB(t, ctx, t.TempDir())
	defer func() { db.Close() }()

	source := addViewWorkerSource(t, ctx, db)
	addViewWorkerDocument(t, ctx, source, "small", true, 1, "small")
	culprit := addViewWorkerDocument(t, ctx, source, "large", true, 2, strings.Repeat("x", 16<<10))
	entry := addViewWorkerView(t, ctx, db, "UserView")
	db.viewWorker.config.MaxEntries = 1
	db.viewWorker.config.MaxBytes = 2 << 10

	progressed, err := db.viewWorker.step(ctx)
	require.NoError(t, err)
	require.True(t, progressed)
	building := requireViewWorkerState(t, ctx, db, entry.ViewShortID)
	require.Equal(t, views.ViewLifecycleBuilding, building.Lifecycle)
	require.NotEmpty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewWorkKindPrefix(entry.ViewShortID, building.BuildEpoch, keys.ViewWorkRow).Bytes()))

	progressed, err = db.viewWorker.step(ctx)
	require.NoError(t, err)
	require.True(t, progressed)
	degraded := requireViewWorkerState(t, ctx, db, entry.ViewShortID)
	require.Equal(t, views.ViewLifecycleDegraded, degraded.Lifecycle)
	require.NotEmpty(t, degraded.DegradedReason)
	require.Equal(t, degraded.BuildEpoch, degraded.AbandonedThrough)
	require.Len(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewRowEpochPrefix(entry.ViewShortID, degraded.BuildEpoch).Bytes()), 1)
	requireViewWorkerQueryParity(t, ctx, db, viewWorkerViewQuery)

	startViewWorker(t, db, defaultViewWorkerConfig())
	flushCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err = db.flushViews(flushCtx, []uint32{entry.ViewShortID})
	var degradedErr *viewDegradedError
	require.ErrorAs(t, err, &degradedErr)
	require.ErrorIs(t, err, errViewDegraded)
	require.Equal(t, entry.ViewShortID, degradedErr.ViewShortID)

	require.NoError(t, culprit.Set(ctx, "payload", "repaired"))
	require.NoError(t, source.UpdateDocument(ctx, culprit))
	require.NoError(t, db.repairView(ctx, entry.ViewShortID))
	flushViewWorker(t, ctx, db, entry.ViewShortID)
	repaired := requireViewWorkerState(t, ctx, db, entry.ViewShortID)
	require.Equal(t, views.ViewLifecycleActive, repaired.Lifecycle)
	require.Greater(t, repaired.BuildEpoch, degraded.BuildEpoch)
	require.Empty(t, repaired.DegradedReason)
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewTraceEpochPrefix(entry.ViewShortID, degraded.BuildEpoch).Bytes()))
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewRowEpochPrefix(entry.ViewShortID, degraded.BuildEpoch).Bytes()))
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewWorkEpochPrefix(entry.ViewShortID, degraded.BuildEpoch).Bytes()))

	requireStoredViewWorkerOracle(t, ctx, db, entry.ViewShortID, viewWorkerViewQuery)
}

type viewWorkerDocumentSpec struct {
	name    string
	active  bool
	rank    int
	payload string
}

type viewWorkerKV struct {
	key   []byte
	value []byte
}

func openStoppedViewWorkerDB(t *testing.T, ctx context.Context, path string) *DB {
	t.Helper()
	db := openRunningViewWorkerDB(t, ctx, path)
	db.viewWorker.stop()
	return db
}

func openRunningViewWorkerDB(t *testing.T, ctx context.Context, path string) *DB {
	t.Helper()
	store, err := badger.NewDatastore(path, badgerds.DefaultOptions(path))
	require.NoError(t, err)
	adminInfo, err := acpDB.NewNACInfo(ctx, "", false)
	require.NoError(t, err)
	db, err := newDB(ctx, store, adminInfo)
	require.NoError(t, err)
	return db
}

func startViewWorker(t *testing.T, db *DB, config viewWorkerConfig) {
	t.Helper()
	config.PollInterval = time.Hour
	worker, err := newViewWorker(db, config)
	require.NoError(t, err)
	db.viewWorker = worker
	worker.start()
}

func addViewWorkerSource(t *testing.T, ctx context.Context, db *DB) client.Collection {
	t.Helper()
	_, err := db.AddCollection(ctx, `type User { name: String active: Boolean rank: Int payload: String }`)
	require.NoError(t, err)
	source, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)
	return source
}

func addViewWorkerDocument(
	t *testing.T,
	ctx context.Context,
	source client.Collection,
	name string,
	active bool,
	rank int,
	payload string,
) *client.Document {
	t.Helper()
	raw := fmt.Appendf(nil, `{"name":%q,"active":%t,"rank":%d,"payload":%q}`,
		name, active, rank, payload)
	document, err := client.NewDocFromJSON(ctx, raw, source.Version())
	require.NoError(t, err)
	require.NoError(t, source.AddDocument(ctx, document))
	return document
}

func addViewWorkerDocumentsTxn(
	t *testing.T,
	ctx context.Context,
	db *DB,
	source client.Collection,
	specs ...viewWorkerDocumentSpec,
) {
	t.Helper()
	documents := make([]*client.Document, len(specs))
	for index, spec := range specs {
		documents[index] = newViewWorkerDocument(t, ctx, source, spec)
	}

	txn, err := db.NewTxn(false)
	if err != nil {
		if txn != nil {
			txn.Discard()
		}
		require.NoError(t, err)
		return
	}
	dbTxn, ok := txn.(*Txn)
	if !ok {
		txn.Discard()
		require.FailNow(t, "unexpected transaction type", "%T", txn)
	}
	txnCtx := InitContext(ctx, dbTxn)
	for _, document := range documents {
		if err = source.AddDocument(txnCtx, document); err != nil {
			txn.Discard()
			require.NoError(t, err)
			return
		}
	}
	err = txn.Commit()
	txn.Discard()
	require.NoError(t, err)
}

func newViewWorkerDocument(
	t *testing.T,
	ctx context.Context,
	source client.Collection,
	spec viewWorkerDocumentSpec,
) *client.Document {
	t.Helper()
	raw := fmt.Appendf(nil, `{"name":%q,"active":%t,"rank":%d,"payload":%q}`,
		spec.name, spec.active, spec.rank, spec.payload)
	document, err := client.NewDocFromJSON(ctx, raw, source.Version())
	require.NoError(t, err)
	return document
}

func addViewWorkerView(t *testing.T, ctx context.Context, db *DB, name string) viewCatalogEntry {
	t.Helper()
	definitions, err := db.AddView(
		ctx,
		viewWorkerSourceQuery,
		fmt.Sprintf(`type %s @materialized(if: true, incremental: true) { display: String score: Int payload: String }`, name),
	)
	require.NoError(t, err)
	require.Len(t, definitions, 1)
	catalog, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	for _, entry := range catalog.Entries {
		if entry.Definition.Name == name {
			return entry
		}
	}
	require.FailNow(t, "new incremental view missing from catalog", name)
	return viewCatalogEntry{}
}

func flushViewWorker(t *testing.T, ctx context.Context, db *DB, ids ...uint32) {
	t.Helper()
	flushCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	require.NoError(t, db.flushViews(flushCtx, ids))
}

func requireViewWorkerState(t *testing.T, ctx context.Context, db *DB, viewShortID uint32) views.ViewState {
	t.Helper()
	value, err := db.Multistore().Systemstore().Get(ctx, keys.NewViewStateKey(viewShortID).Bytes())
	require.NoError(t, err)
	state, err := views.DecodeViewState(value)
	require.NoError(t, err)
	return state
}

func requireViewWorkerCatalogEntry(t *testing.T, db *DB, viewShortID uint32) viewCatalogEntry {
	t.Helper()
	catalog, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	entry, ok := catalog.Entries[viewShortID]
	require.True(t, ok)
	return entry
}

func requireAffectingViewWorkerMarker(t *testing.T, ctx context.Context, db *DB, entry viewCatalogEntry) {
	t.Helper()
	found, err := hasAffectingViewInvalidation(
		ctx, db.Multistore().Systemstore(), entry.ViewShortID, entry.TrackedSourceShortIDs,
	)
	require.NoError(t, err)
	require.True(t, found)
}

func requireNoAffectingViewWorkerMarker(t *testing.T, ctx context.Context, db *DB, entry viewCatalogEntry) {
	t.Helper()
	found, err := hasAffectingViewInvalidation(
		ctx, db.Multistore().Systemstore(), entry.ViewShortID, entry.TrackedSourceShortIDs,
	)
	require.NoError(t, err)
	require.False(t, found)
}

func requireStoredViewWorkerOracle(
	t *testing.T,
	ctx context.Context,
	db *DB,
	viewShortID uint32,
	viewSelection string,
) {
	t.Helper()
	entry := requireViewWorkerCatalogEntry(t, db, viewShortID)
	state := requireViewWorkerState(t, ctx, db, viewShortID)
	require.Equal(t, views.ViewLifecycleActive, state.Lifecycle)
	require.Equal(t, entry.Fingerprint, state.Fingerprint)
	require.Zero(t, state.EvaluationErrors)
	requireNoAffectingViewWorkerMarker(t, ctx, db, entry)

	expected := viewWorkerRequestRows(t, ctx, db, viewWorkerSourceQuery, "User")
	stored := scanViewWorkerPrefix(t, ctx, db,
		keys.NewViewRowEpochPrefix(viewShortID, state.BuildEpoch).Bytes())
	require.Len(t, stored, len(expected))
	for _, pair := range stored {
		key, err := keys.DecodeViewRowKey(pair.key)
		require.NoError(t, err)
		require.Equal(t, viewShortID, key.ViewShortID)
		require.Equal(t, state.BuildEpoch, key.Epoch)
		outcome, err := views.DecodeRowOutcomeStrict(pair.value)
		require.NoError(t, err)
		require.NotNil(t, outcome.Row)
		require.Nil(t, outcome.EvaluationError)
	}
	require.Empty(t, scanViewWorkerPrefix(t, ctx, db, keys.NewViewDirtyPrefix().Bytes()))
	actual := viewWorkerRequestRows(t, ctx, db, viewSelection, viewWorkerRoot(viewSelection))
	require.ElementsMatch(t, expected, actual)
}

func requireViewWorkerQueryParity(t *testing.T, ctx context.Context, db *DB, viewSelection string) {
	t.Helper()
	expected := viewWorkerRequestRows(t, ctx, db, viewWorkerSourceQuery, "User")
	actual := viewWorkerRequestRows(t, ctx, db, viewSelection, viewWorkerRoot(viewSelection))
	require.ElementsMatch(t, expected, actual)
}

func viewWorkerRoot(selection string) string {
	if strings.HasPrefix(selection, "UserViewSibling") {
		return "UserViewSibling"
	}
	return "UserView"
}

func viewWorkerRequestRows(
	t *testing.T,
	ctx context.Context,
	db *DB,
	selection string,
	root string,
) []map[string]any {
	t.Helper()
	result := db.ExecRequest(ctx, "query { "+selection+" }")
	require.Empty(t, result.GQL.Errors)
	data, ok := result.GQL.Data.(map[string]any)
	require.True(t, ok)
	raw, ok := data[root]
	require.True(t, ok)
	switch rows := raw.(type) {
	case []map[string]any:
		return rows
	case []any:
		normalized := make([]map[string]any, len(rows))
		for index, row := range rows {
			normalized[index], ok = row.(map[string]any)
			require.True(t, ok)
		}
		return normalized
	default:
		require.FailNow(t, "unexpected GraphQL row representation", "%T", raw)
		return nil
	}
}

func scanViewWorkerPrefix(
	t *testing.T,
	ctx context.Context,
	db *DB,
	prefix []byte,
) []viewWorkerKV {
	t.Helper()
	iterator, err := db.Multistore().Systemstore().Iterator(ctx, corekv.IterOptions{Prefix: prefix})
	require.NoError(t, err)
	var pairs []viewWorkerKV
	for {
		hasNext, nextErr := iterator.Next()
		if nextErr != nil {
			closeErr := iterator.Close()
			require.NoError(t, errors.Join(nextErr, closeErr))
			return nil
		}
		if !hasNext {
			break
		}
		value, valueErr := iterator.Value()
		if valueErr != nil {
			closeErr := iterator.Close()
			require.NoError(t, errors.Join(valueErr, closeErr))
			return nil
		}
		pairs = append(pairs, viewWorkerKV{
			key: append([]byte(nil), iterator.Key()...), value: append([]byte(nil), value...),
		})
	}
	require.NoError(t, iterator.Close())
	return pairs
}

func driveViewWorkerControl(t *testing.T, ctx context.Context, db *DB) {
	t.Helper()
	for steps := 0; steps < 100; steps++ {
		progressed, err := db.stepViewControl(ctx)
		require.NoError(t, err)
		if !progressed {
			return
		}
	}
	require.FailNow(t, "view control did not quiesce")
}

func driveViewWorkerGC(t *testing.T, ctx context.Context, db *DB) {
	t.Helper()
	for steps := 0; steps < 100; steps++ {
		progressed, err := db.stepViewGC(ctx, db.viewWorker)
		require.NoError(t, err)
		if !progressed {
			return
		}
	}
	require.FailNow(t, "view GC did not quiesce")
}
