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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/corekv"

	"github.com/sourcenetwork/defradb/internal/keys"
	internalViews "github.com/sourcenetwork/defradb/internal/views"
)

type capturedDirty struct {
	key   keys.ViewDirtyKey
	entry internalViews.DirtyEntry
}

func newCaptureDB(t *testing.T) *DB {
	t.Helper()
	db, err := newBadgerDB(context.Background())
	require.NoError(t, err)
	db.viewWorker.stop()
	t.Cleanup(db.Close)
	return db
}

func newCaptureTestTxn(t *testing.T, db *DB) (*Txn, context.Context) {
	t.Helper()
	clientTxn, err := db.NewTxn(false)
	require.NoError(t, err)
	txn, ok := clientTxn.(*Txn)
	require.True(t, ok)
	return txn, InitContext(context.Background(), txn)
}

func readCapturedDirty(t *testing.T, db *DB) []capturedDirty {
	t.Helper()
	iter, err := db.Multistore().Systemstore().Iterator(context.Background(), corekv.IterOptions{
		Prefix: keys.NewViewDirtyPrefix().Bytes(),
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, iter.Close()) }()

	var result []capturedDirty
	for {
		hasNext, err := iter.Next()
		require.NoError(t, err)
		if !hasNext {
			return result
		}
		key, err := keys.DecodeViewDirtyKey(iter.Key())
		require.NoError(t, err)
		value, err := iter.Value()
		require.NoError(t, err)
		entry, err := internalViews.DecodeDirtyEntry(value)
		require.NoError(t, err)
		result = append(result, capturedDirty{key: key, entry: entry})
	}
}

func TestCaptureStateConcurrentDedupe(t *testing.T) {
	capture := newCaptureState()
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(docShortID uint64) {
			defer wg.Done()
			capture.recordDocument(capturedDocument{1, docShortID % 5, "same"})
		}(uint64(i))
	}
	wg.Wait()

	documents := capture.documents()
	require.Len(t, documents, 5)
	for i, document := range documents {
		require.Equal(t, uint64(i), document.docShortID)
	}
}

func TestCaptureCommitDirtyGroupFieldsOrderAndDedupe(t *testing.T) {
	db := newCaptureDB(t)
	db.viewCapture.publishTracked(map[uint32]struct{}{1: {}, 2: {}})
	txn, ctx := newCaptureTestTxn(t, db)

	recordDocumentWrite(ctx, 2, 9, "z")
	recordDocumentWrite(ctx, 1, 8, "b")
	recordDocumentWrite(ctx, 1, 7, "a")
	recordDocumentWrite(ctx, 1, 7, "a")

	db.viewCapture.gate.RLock() // document-only capture must select the shared side
	require.NoError(t, txn.Commit())
	db.viewCapture.gate.RUnlock()

	dirty := readCapturedDirty(t, db)
	require.Len(t, dirty, 3)
	expected := []capturedDocument{{1, 7, "a"}, {1, 8, "b"}, {2, 9, "z"}}
	groupID := dirty[0].entry.CaptureGroupID
	require.NotEqual(t, [16]byte{}, groupID)
	for i, item := range dirty {
		require.Equal(t, dirty[0].key.Sequence, item.key.Sequence)
		require.Equal(t, uint64(i), item.key.Ordinal)
		require.Equal(t, groupID, item.entry.CaptureGroupID)
		require.Equal(t, uint32(3), item.entry.GroupSize)
		require.Positive(t, item.entry.Timestamp)
		require.Equal(t, expected[i].collectionShortID, item.entry.CollectionShortID)
		require.Equal(t, expected[i].docShortID, item.entry.DocShortID)
		require.Equal(t, expected[i].docID, string(item.entry.DocID))
	}
}

func TestCaptureNoGateBypassAndProductionEmptyTracking(t *testing.T) {
	db := newCaptureDB(t)

	noWorkTxn, _ := newCaptureTestTxn(t, db)
	db.viewCapture.gate.Lock()
	commitResult := make(chan error, 1)
	go func() { commitResult <- noWorkTxn.Commit() }()
	var commitErr error
	select {
	case commitErr = <-commitResult:
	case <-time.After(time.Second):
		db.viewCapture.gate.Unlock()
		t.Fatal("commit without capture work attempted to take the gate")
	}
	db.viewCapture.gate.Unlock()
	require.NoError(t, commitErr)

	writeTxn, ctx := newCaptureTestTxn(t, db)
	recordDocumentWrite(ctx, 1, 1, "untracked")
	require.NoError(t, writeTxn.Commit())
	require.Empty(t, readCapturedDirty(t, db))
}

func TestCaptureDefinitionOnlyUsesExclusiveGate(t *testing.T) {
	db := newCaptureDB(t)
	txn, ctx := newCaptureTestTxn(t, db)
	recordViewCompilationChange(ctx)

	db.viewCapture.gate.RLock()
	commitResult := make(chan error, 1)
	go func() { commitResult <- txn.Commit() }()
	select {
	case err := <-commitResult:
		db.viewCapture.gate.RUnlock()
		require.Fail(t, "definition-only commit did not select exclusive gate", "commit error: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	db.viewCapture.gate.RUnlock()
	require.NoError(t, <-commitResult)
}

func TestCaptureGateIsPerDatabase(t *testing.T) {
	dbA := newCaptureDB(t)
	dbB := newCaptureDB(t)
	txn, ctx := newCaptureTestTxn(t, dbB)
	recordViewCompilationChange(ctx)

	dbA.viewCapture.gate.Lock()
	commitResult := make(chan error, 1)
	go func() { commitResult <- txn.Commit() }()
	var commitErr error
	select {
	case commitErr = <-commitResult:
	case <-time.After(time.Second):
		dbA.viewCapture.gate.Unlock()
		t.Fatal("one database capture gate blocked another database")
	}
	dbA.viewCapture.gate.Unlock()
	require.NoError(t, commitErr)
}

func TestCaptureMixedCommitUsesExclusivePrePostUnionAndCompletesFirst(t *testing.T) {
	db := newCaptureDB(t)
	db.viewCapture.publishTracked(map[uint32]struct{}{1: {}})
	txn, ctx := newCaptureTestTxn(t, db)
	recordDocumentWrite(ctx, 2, 2, "post")
	recordDocumentWrite(ctx, 1, 1, "pre")
	txn.capture.setPostTracked(map[uint32]struct{}{2: {}})
	controlID := [16]byte{1, 2, 3}
	txn.capture.addViewInvalidation(capturedViewInvalidation{
		subjectShortID: 77,
		controlID:      controlID,
		invalidation: internalViews.Invalidation{
			Reason:    internalViews.InvalidationReasonDefinition,
			Timestamp: 123,
			Phase:     internalViews.InvalidationPhaseReady,
		},
	})

	type completionObservation struct {
		gateReleased bool
		postTracked  bool
	}
	observed := make(chan completionObservation, 1)
	txn.OnSuccess(func() {
		gateReleased := db.viewCapture.gate.TryRLock()
		if gateReleased {
			db.viewCapture.gate.RUnlock()
		}
		_, postTracked := db.viewCapture.trackedCollections()[2]
		observed <- completionObservation{gateReleased, postTracked}
	})

	db.viewCapture.gate.RLock()
	commitResult := make(chan error, 1)
	go func() { commitResult <- txn.Commit() }()
	select {
	case err := <-commitResult:
		db.viewCapture.gate.RUnlock()
		require.Fail(t, "mixed commit did not select exclusive gate", "commit error: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	db.viewCapture.gate.RUnlock()
	require.NoError(t, <-commitResult)
	require.Equal(t, completionObservation{true, true}, <-observed)

	dirty := readCapturedDirty(t, db)
	require.Len(t, dirty, 2)
	require.Equal(t, uint32(1), dirty[0].entry.CollectionShortID)
	require.Equal(t, uint32(2), dirty[1].entry.CollectionShortID)
	require.Equal(t, map[uint32]struct{}{2: {}}, db.viewCapture.trackedCollections())
	value, err := db.Multistore().Systemstore().Get(
		context.Background(),
		keys.NewViewInvalidationKey(77, controlID).Bytes(),
	)
	require.NoError(t, err)
	invalidation, err := internalViews.DecodeInvalidation(value)
	require.NoError(t, err)
	require.Equal(t, internalViews.Invalidation{
		Reason:    internalViews.InvalidationReasonDefinition,
		Timestamp: 123,
		Phase:     internalViews.InvalidationPhaseReady,
	}, invalidation)
}

func TestCaptureGateOrderings(t *testing.T) {
	t.Run("writer first", func(t *testing.T) {
		db := newCaptureDB(t)
		writer, writerCtx := newCaptureTestTxn(t, db)
		recordDocumentWrite(writerCtx, 9, 1, "before-definition")
		require.NoError(t, writer.Commit())

		definition, _ := newCaptureTestTxn(t, db)
		definition.capture.setPostTracked(map[uint32]struct{}{9: {}})
		require.NoError(t, definition.Commit())
		require.Empty(t, readCapturedDirty(t, db))
	})

	t.Run("definition first", func(t *testing.T) {
		db := newCaptureDB(t)
		definition, _ := newCaptureTestTxn(t, db)
		definition.capture.setPostTracked(map[uint32]struct{}{9: {}})
		require.NoError(t, definition.Commit())

		writer, writerCtx := newCaptureTestTxn(t, db)
		recordDocumentWrite(writerCtx, 9, 1, "after-definition")
		require.NoError(t, writer.Commit())
		require.Len(t, readCapturedDirty(t, db), 1)
	})
}

func TestCaptureClonesShareStateAndOnlyOwnerCommits(t *testing.T) {
	db := newCaptureDB(t)
	db.viewCapture.publishTracked(map[uint32]struct{}{1: {}})
	owner, ownerCtx := newCaptureTestTxn(t, db)

	cloneCtx, clone, err := ensureContextTxn(ownerCtx, db, false)
	require.NoError(t, err)
	require.Same(t, owner.capture, clone.capture)
	recordDocumentWrite(cloneCtx, 1, 1, "clone")
	require.NoError(t, clone.Commit())
	require.Empty(t, readCapturedDirty(t, db))

	shimCtx, shimTxn, err := ensureContextTxnShim(ownerCtx, db)
	require.NoError(t, err)
	shimClone, ok := shimTxn.(*Txn)
	require.True(t, ok)
	require.Same(t, owner.capture, shimClone.capture)
	recordDocumentWrite(shimCtx, 1, 2, "shim-clone")

	require.NoError(t, owner.Commit())
	require.Len(t, readCapturedDirty(t, db), 2)
}

func TestCaptureBackendCommitFailurePublishesNothingAndReleasesFirst(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	t.Cleanup(db.Close)
	db.viewCapture.publishTracked(map[uint32]struct{}{1: {}})

	failedTxn, failedCtx := newCaptureTestTxn(t, db)
	winningTxn, winningCtx := newCaptureTestTxn(t, db)
	conflictKey := []byte("/capture-conflict")
	_, err = failedTxn.Systemstore().Get(failedCtx, conflictKey)
	require.Error(t, err)
	require.NoError(t, failedTxn.Systemstore().Set(failedCtx, conflictKey, []byte("failed")))
	require.NoError(t, winningTxn.Systemstore().Set(winningCtx, conflictKey, []byte("winner")))
	recordDocumentWrite(failedCtx, 1, 1, "not-committed")
	failedTxn.capture.setPostTracked(map[uint32]struct{}{2: {}})

	gateReleased := make(chan bool, 1)
	failedTxn.OnError(func() {
		acquired := db.viewCapture.gate.TryRLock()
		if acquired {
			db.viewCapture.gate.RUnlock()
		}
		gateReleased <- acquired
	})

	require.NoError(t, winningTxn.Commit())
	require.Error(t, failedTxn.Commit())
	require.True(t, <-gateReleased)
	require.Equal(t, map[uint32]struct{}{1: {}}, db.viewCapture.trackedCollections())
	require.Empty(t, readCapturedDirty(t, db))
}

func TestCaptureStartupSeedsMaximumPendingSequence(t *testing.T) {
	db := newCaptureDB(t)
	seedTxn, seedCtx := newCaptureTestTxn(t, db)
	seedValue, err := internalViews.EncodeDirtyEntry(internalViews.DirtyEntry{
		Timestamp:         1,
		CaptureGroupID:    [16]byte{1},
		GroupSize:         1,
		CollectionShortID: 99,
		DocShortID:        1,
		DocID:             []byte("pending"),
	})
	require.NoError(t, err)
	require.NoError(t, seedTxn.Systemstore().Set(
		seedCtx,
		keys.NewViewDirtyKey(41, 0).Bytes(),
		seedValue,
	))
	require.NoError(t, seedTxn.Commit())

	coordinator, err := newViewCaptureCoordinator(context.Background(), db.rootstore)
	require.NoError(t, err)
	require.Equal(t, uint64(41), coordinator.dirtySequence.Load())
	db.viewCapture = coordinator
	db.viewCapture.publishTracked(map[uint32]struct{}{1: {}})

	writer, writerCtx := newCaptureTestTxn(t, db)
	recordDocumentWrite(writerCtx, 1, 1, "next")
	require.NoError(t, writer.Commit())
	dirty := readCapturedDirty(t, db)
	require.Len(t, dirty, 2)
	require.Equal(t, uint64(41), dirty[0].key.Sequence)
	require.Equal(t, uint64(42), dirty[1].key.Sequence)
}
