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
	"github.com/sourcenetwork/corekv/memory"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/db/id"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/views"
)

func TestCollectionTruncateRemovesDocIDMappings(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, userDocIDTestSchema)
	require.NoError(t, err)
	col, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)

	doc, err := client.NewDocFromJSON(ctx, []byte(`{"name":"Alice","age":40}`), col.Version())
	require.NoError(t, err)
	err = col.AddDocument(ctx, doc)
	require.NoError(t, err)

	docID := doc.ID().String()
	compositeBlock := loadTestBlock(t, ctx, db, doc.Head())
	require.NotEmpty(t, compositeBlock.Links)
	genesisFieldCID := compositeBlock.Links[0].Cid

	txn, err := db.NewTxn(true)
	require.NoError(t, err)
	dbTxn, ok := txn.(*Txn)
	require.True(t, ok)
	txnCtx := InitContext(ctx, dbTxn)

	collectionShortID, err := id.GetCollectionShortID(txnCtx, col.CollectionID())
	require.NoError(t, err)
	docShortID, found, err := id.GetDocShortID(txnCtx, collectionShortID, docID)
	require.NoError(t, err)
	require.True(t, found)

	blockDocIDs, err := id.GetDocIDsForBlockFromStore(
		txnCtx,
		dbTxn.Systemstore(),
		genesisFieldCID,
	)
	require.NoError(t, err)
	require.Equal(t, []string{docID}, blockDocIDs)
	txn.Discard()

	err = col.Truncate(ctx)
	require.NoError(t, err)

	invalidations := readTruncateInvalidations(t, ctx, db.Multistore().Systemstore(), collectionShortID)
	require.Len(t, invalidations, 1)
	require.Equal(t, views.InvalidationReasonTruncate, invalidations[0].value.Reason)
	require.Equal(t, views.InvalidationPhaseReady, invalidations[0].value.Phase)
	require.Nil(t, invalidations[0].value.DependencyCursor)
	require.NotZero(t, invalidations[0].value.Timestamp)
	require.Empty(t, readStoreKeys(t, ctx, db.Multistore().Systemstore(), keys.NewViewDirtyPrefix().Bytes()))

	txn, err = db.NewTxn(true)
	require.NoError(t, err)
	defer txn.Discard()
	dbTxn, ok = txn.(*Txn)
	require.True(t, ok)
	txnCtx = InitContext(ctx, dbTxn)

	_, found, err = id.GetDocShortID(txnCtx, collectionShortID, docID)
	require.NoError(t, err)
	require.False(t, found)

	_, found, err = id.GetDocID(txnCtx, docShortID)
	require.NoError(t, err)
	require.False(t, found)

	_, found, err = id.GetDocRef(txnCtx, docID)
	require.NoError(t, err)
	require.False(t, found)

	blockDocIDs, err = id.GetDocIDsForBlockFromStore(
		txnCtx,
		dbTxn.Systemstore(),
		genesisFieldCID,
	)
	require.NoError(t, err)
	require.Empty(t, blockDocIDs)
}
func TestCollectionTruncateWaitsForUserTransactionOnEveryBackend(t *testing.T) {
	for _, factory := range viewStepStoreFactories() {
		factory := factory
		t.Run(factory.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			db := newViewStepTestDB(t, ctx, factory)
			_, err := db.AddCollection(ctx, userDocIDTestSchema)
			require.NoError(t, err)
			collection, err := db.GetCollectionByName(ctx, "User")
			require.NoError(t, err)
			collectionShortID, err := id.GetUncachedCollectionShortID(
				ctx,
				collection.CollectionID(),
				db.Multistore().Systemstore(),
			)
			require.NoError(t, err)

			userTxn, err := db.NewTxn(true)
			require.NoError(t, err)
			concrete, ok := userTxn.(*Txn)
			require.True(t, ok)
			db.lockSet.CollectionRLock(concrete, collectionShortID)

			truncated := make(chan error, 1)
			go func() { truncated <- collection.Truncate(ctx) }()
			select {
			case err := <-truncated:
				t.Fatalf("truncate returned before user transaction closed: %v", err)
			case <-time.After(25 * time.Millisecond):
			}

			userTxn.Discard()
			select {
			case err := <-truncated:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal("truncate deadlocked after user transaction closed")
			}
		})
	}
}

func TestCollectionDeleteDocIDMappingsRemovesDocAliases(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, userDocIDTestSchema)
	require.NoError(t, err)
	col, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)

	doc, err := client.NewDocFromJSON(ctx, []byte(`{"name":"Alice","age":40}`), col.Version())
	require.NoError(t, err)
	require.NoError(t, col.AddDocument(ctx, doc))

	docID := doc.ID().String()
	compositeBlock := loadTestBlock(t, ctx, db, doc.Head())
	require.NotEmpty(t, compositeBlock.Links)
	genesisFieldCID := compositeBlock.Links[0].Cid

	txn, err := db.NewTxn(false)
	require.NoError(t, err)
	dbTxn, ok := txn.(*Txn)
	require.True(t, ok)
	txnCtx := InitContext(ctx, dbTxn)

	collectionShortID, err := id.GetCollectionShortID(txnCtx, col.CollectionID())
	require.NoError(t, err)
	docShortID, found, err := id.GetDocShortID(txnCtx, collectionShortID, docID)
	require.NoError(t, err)
	require.True(t, found)

	const legacyDocID = "bae-legacy-doc"
	require.NoError(t, id.SetDocIDToDocRefMapping(txnCtx, collectionShortID, docShortID, legacyDocID))

	require.NoError(t, id.DeleteDocIDMappings(txnCtx, dbTxn.Systemstore(), docShortID))

	_, found, err = id.GetDocShortID(txnCtx, collectionShortID, docID)
	require.NoError(t, err)
	require.False(t, found)
	_, found, err = id.GetDocID(txnCtx, docShortID)
	require.NoError(t, err)
	require.False(t, found)
	_, found, err = id.GetDocRef(txnCtx, docID)
	require.NoError(t, err)
	require.False(t, found)
	_, found, err = id.GetDocRef(txnCtx, legacyDocID)
	require.NoError(t, err)
	require.False(t, found)

	blockDocIDs, err := id.GetDocIDsForBlockFromStore(
		txnCtx,
		dbTxn.Systemstore(),
		genesisFieldCID,
	)
	require.NoError(t, err)
	require.Equal(t, []string{docID}, blockDocIDs)
}

func TestCollectionTruncateDeletesUnmappedStorageDoc(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, userDocIDTestSchema)
	require.NoError(t, err)
	col, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)
	c, ok := col.(*collection)
	require.True(t, ok)

	txn, err := db.NewTxn(false)
	require.NoError(t, err)
	defer txn.Discard()
	dbTxn, ok := txn.(*Txn)
	require.True(t, ok)
	txnCtx := InitContext(ctx, dbTxn)

	collectionShortID, err := id.GetCollectionShortID(txnCtx, col.CollectionID())
	require.NoError(t, err)

	key := keys.DataStoreKey{
		CollectionShortID: collectionShortID,
		InstanceType:      keys.ValueKey,
		DocShortID:        99,
		FieldID:           "1",
	}
	require.NoError(t, dbTxn.Datastore().Set(txnCtx, key, []byte("value")))
	require.NoError(t, txn.Commit())

	txn, err = db.NewTxn(false)
	require.NoError(t, err)
	dbTxn, ok = txn.(*Txn)
	require.True(t, ok)
	txnCtx = InitContext(ctx, dbTxn)
	require.NoError(t, c.hardDeleteDocKeysAndHeadstore(txnCtx, collectionShortID))
	require.NoError(t, txn.Commit())

	txn, err = db.NewTxn(true)
	require.NoError(t, err)
	defer txn.Discard()
	dbTxn, ok = txn.(*Txn)
	require.True(t, ok)
	txnCtx = InitContext(ctx, dbTxn)
	hasValue, err := dbTxn.Datastore().Has(txnCtx, key)
	require.NoError(t, err)
	require.False(t, hasValue)
}

func TestCollectionTruncateDeletesStorageKeyWithoutDocID(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, userDocIDTestSchema)
	require.NoError(t, err)
	col, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)

	txn, err := db.NewTxn(false)
	require.NoError(t, err)
	dbTxn, ok := txn.(*Txn)
	require.True(t, ok)
	txnCtx := InitContext(ctx, dbTxn)

	collectionShortID, err := id.GetCollectionShortID(txnCtx, col.CollectionID())
	require.NoError(t, err)

	malformedKey := keys.DataStoreKey{
		CollectionShortID: collectionShortID,
		InstanceType:      keys.ValueKey,
	}
	require.NoError(t, dbTxn.Datastore().Set(txnCtx, malformedKey, []byte("value")))
	require.NoError(t, txn.Commit())

	err = col.Truncate(ctx)
	require.NoError(t, err)

	txn, err = db.NewTxn(true)
	require.NoError(t, err)
	defer txn.Discard()
	dbTxn, ok = txn.(*Txn)
	require.True(t, ok)
	txnCtx = InitContext(ctx, dbTxn)
	hasValue, err := dbTxn.Datastore().Has(txnCtx, malformedKey)
	require.NoError(t, err)
	require.False(t, hasValue)
}

func TestCollectionTruncateCrashLeavesDeletingInvalidation(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	db.viewWorker.stop()
	defer db.Close()

	_, err = db.AddCollection(ctx, userDocIDTestSchema)
	require.NoError(t, err)
	col, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)
	c, ok := col.(*collection)
	require.True(t, ok)
	doc, err := client.NewDocFromJSON(ctx, []byte(`{"name":"Alice","age":40}`), col.Version())
	require.NoError(t, err)
	require.NoError(t, col.AddDocument(ctx, doc))

	sysStore := db.Multistore().Systemstore()
	collectionShortID, err := id.GetUncachedCollectionShortID(ctx, col.CollectionID(), sysStore)
	require.NoError(t, err)
	docShortID, found, err := id.GetDocShortIDFromStore(ctx, sysStore, collectionShortID, doc.ID().String())
	require.NoError(t, err)
	require.True(t, found)

	lockedCtx, txn, err := ensureContextTxnShim(ctx, db)
	require.NoError(t, err)
	db.lockSet.CollectionLock(txn, collectionShortID)
	txnFreeCtx := corekv.SetCtxTxn(lockedCtx, nil)
	_, _, err = startTruncateInvalidation(txnFreeCtx, sysStore, collectionShortID)
	require.NoError(t, err)
	require.NoError(t, c.truncateCollectionData(txnFreeCtx, collectionShortID))
	require.NoError(t, txn.Commit())

	invalidations := readTruncateInvalidations(t, ctx, sysStore, collectionShortID)
	require.Len(t, invalidations, 1)
	require.Equal(t, views.InvalidationPhaseDeleting, invalidations[0].value.Phase)
	_, found, err = id.GetDocShortIDFromStore(ctx, sysStore, collectionShortID, doc.ID().String())
	require.NoError(t, err)
	require.False(t, found)
	_, found, err = id.GetDocIDFromStore(ctx, sysStore, docShortID)
	require.NoError(t, err)
	require.False(t, found)
}

func TestCollectionTruncateRetryCreatesNewInvalidation(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	db.viewWorker.stop()
	defer db.Close()

	_, err = db.AddCollection(ctx, userDocIDTestSchema)
	require.NoError(t, err)
	col, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)
	collectionShortID, err := id.GetUncachedCollectionShortID(ctx, col.CollectionID(), db.Multistore().Systemstore())
	require.NoError(t, err)

	require.NoError(t, col.Truncate(ctx))
	require.NoError(t, col.Truncate(ctx))

	invalidations := readTruncateInvalidations(t, ctx, db.Multistore().Systemstore(), collectionShortID)
	require.Len(t, invalidations, 2)
	require.NotEqual(t, invalidations[0].key.ControlID, invalidations[1].key.ControlID)
	for _, invalidation := range invalidations {
		require.Equal(t, views.InvalidationReasonTruncate, invalidation.value.Reason)
		require.Equal(t, views.InvalidationPhaseReady, invalidation.value.Phase)
	}
}

func TestTruncateInvalidationPromotionOverwritesSameMarker(t *testing.T) {
	ctx := context.Background()
	rootstore := memory.NewDatastore(ctx)
	t.Cleanup(func() { require.NoError(t, rootstore.Close()) })
	sysStore := datastore.SystemstoreFrom(rootstore)
	key, invalidation, err := startTruncateInvalidation(ctx, sysStore, 7)
	require.NoError(t, err)

	deletingBytes, err := sysStore.Get(ctx, key.Bytes())
	require.NoError(t, err)
	deleting, err := views.DecodeInvalidation(deletingBytes)
	require.NoError(t, err)
	require.Equal(t, views.InvalidationPhaseDeleting, deleting.Phase)

	invalidation.Phase = views.InvalidationPhaseReady
	require.NoError(t, setTruncateInvalidation(ctx, sysStore, key, invalidation))
	readyBytes, err := sysStore.Get(ctx, key.Bytes())
	require.NoError(t, err)
	ready, err := views.DecodeInvalidation(readyBytes)
	require.NoError(t, err)
	require.Equal(t, views.InvalidationPhaseReady, ready.Phase)
	require.Equal(t, deleting.Timestamp, ready.Timestamp)
	require.Len(t, readTruncateInvalidations(t, ctx, sysStore, 7), 1)
}

func TestCollectionTruncateFailedDeletingInvalidationDoesNotDelete(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, userDocIDTestSchema)
	require.NoError(t, err)
	col, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)
	c, ok := col.(*collection)
	require.True(t, ok)
	doc, err := client.NewDocFromJSON(ctx, []byte(`{"name":"Alice","age":40}`), col.Version())
	require.NoError(t, err)
	require.NoError(t, col.AddDocument(ctx, doc))
	collectionShortID, err := id.GetUncachedCollectionShortID(ctx, col.CollectionID(), db.Multistore().Systemstore())
	require.NoError(t, err)

	closedRootstore := memory.NewDatastore(ctx)
	closedSysStore := datastore.SystemstoreFrom(closedRootstore)
	require.NoError(t, closedRootstore.Close())
	err = c.truncateWithInvalidation(ctx, closedSysStore, collectionShortID)
	require.ErrorIs(t, err, corekv.ErrDBClosed)

	_, found, err := id.GetDocShortIDFromStore(
		ctx,
		db.Multistore().Systemstore(),
		collectionShortID,
		doc.ID().String(),
	)
	require.NoError(t, err)
	require.True(t, found)
}

func TestTruncateInvalidationReadyWriteFailsOnClosedBackend(t *testing.T) {
	ctx := context.Background()
	rootstore := memory.NewDatastore(ctx)
	sysStore := datastore.SystemstoreFrom(rootstore)
	key, invalidation, err := startTruncateInvalidation(ctx, sysStore, 1)
	require.NoError(t, err)
	require.NoError(t, rootstore.Close())

	invalidation.Phase = views.InvalidationPhaseReady
	err = setTruncateInvalidation(ctx, sysStore, key, invalidation)
	require.ErrorIs(t, err, corekv.ErrDBClosed)
}

type storedTruncateInvalidation struct {
	key   keys.ViewInvalidationKey
	value views.Invalidation
}

func readTruncateInvalidations(
	t *testing.T,
	ctx context.Context,
	store corekv.ReaderWriter,
	collectionShortID uint32,
) []storedTruncateInvalidation {
	t.Helper()
	iter, err := store.Iterator(ctx, corekv.IterOptions{
		Prefix: keys.NewViewInvalidationSubjectPrefix(collectionShortID).Bytes(),
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, iter.Close()) }()

	var result []storedTruncateInvalidation
	for {
		hasNext, err := iter.Next()
		require.NoError(t, err)
		if !hasNext {
			return result
		}
		key, err := keys.DecodeViewInvalidationKey(iter.Key())
		require.NoError(t, err)
		valueBytes, err := iter.Value()
		require.NoError(t, err)
		value, err := views.DecodeInvalidation(valueBytes)
		require.NoError(t, err)
		result = append(result, storedTruncateInvalidation{key: key, value: value})
	}
}

func readStoreKeys(t *testing.T, ctx context.Context, store corekv.Reader, prefix []byte) [][]byte {
	t.Helper()
	iter, err := store.Iterator(ctx, corekv.IterOptions{Prefix: prefix, KeysOnly: true})
	require.NoError(t, err)
	defer func() { require.NoError(t, iter.Close()) }()

	var result [][]byte
	for {
		hasNext, err := iter.Next()
		require.NoError(t, err)
		if !hasNext {
			return result
		}
		result = append(result, append([]byte(nil), iter.Key()...))
	}
}
