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
	"bytes"
	"context"
	"testing"
	"time"

	badgerds "github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/corekv"
	"github.com/sourcenetwork/corekv/badger"
	"github.com/sourcenetwork/corekv/leveldb"
	"github.com/sourcenetwork/corekv/memory"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/internal/datastore"
	acpDB "github.com/sourcenetwork/defradb/internal/db/acp"
	"github.com/sourcenetwork/defradb/internal/db/id"
	"github.com/sourcenetwork/defradb/internal/views"
)

const viewStepTestSchema = `
	type User {
		name: String
		age: Int
	}`

type viewStepStoreFactory struct {
	name string
	open func(*testing.T, context.Context) corekv.TxnStore
}

func viewStepStoreFactories() []viewStepStoreFactory {
	return []viewStepStoreFactory{
		{
			name: "memory",
			open: func(_ *testing.T, ctx context.Context) corekv.TxnStore {
				return memory.NewDatastore(ctx)
			},
		},
		{
			name: "badger",
			open: func(t *testing.T, _ context.Context) corekv.TxnStore {
				store, err := badger.NewDatastore("", badgerds.DefaultOptions("").WithInMemory(true))
				require.NoError(t, err)
				return store
			},
		},
		{
			name: "leveldb",
			open: func(t *testing.T, _ context.Context) corekv.TxnStore {
				store, err := leveldb.NewDatastore(t.TempDir(), nil)
				require.NoError(t, err)
				return store
			},
		},
	}
}

func TestViewStepReader_ReadsExactNormalizedDocument(t *testing.T) {
	forEachViewStepStore(t, func(t *testing.T, ctx context.Context, db *DB) {
		versions, err := db.AddCollection(ctx, viewStepTestSchema)
		require.NoError(t, err)
		require.Len(t, versions, 1)
		collection, err := db.GetCollectionByName(ctx, "User")
		require.NoError(t, err)

		document, err := client.NewDocFromJSON(
			ctx,
			[]byte(`{"name":"Alice","age":41}`),
			collection.Version(),
		)
		require.NoError(t, err)
		require.NoError(t, collection.AddDocument(ctx, document))

		collectionShortID, docShortID := viewStepDocumentRef(t, ctx, db, collection, document)
		snapshot := newViewStepSnapshot(db)
		defer snapshot.Discard()
		reader := newViewStepReader(db, snapshot, map[uint32]client.CollectionVersion{
			collectionShortID: collection.Version(),
		})

		got, found, err := reader.ReadDocument(ctx, collectionShortID, docShortID)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, document.ID().String(), got.GetID())
		require.Equal(t, collection.Version().VersionID, got.CollectionVersionID)
		require.Equal(t, "Alice", got.Fields[viewStepFieldIndex(t, collection.Version(), "name")])
		require.Equal(t, int64(41), got.Fields[viewStepFieldIndex(t, collection.Version(), "age")])
		require.IsType(t, int64(0), got.Fields[viewStepFieldIndex(t, collection.Version(), "age")])

		missing, found, err := reader.ReadDocument(ctx, collectionShortID, docShortID+1)
		require.NoError(t, err)
		require.False(t, found)
		require.Empty(t, missing.Fields)
		require.Len(t, reader.cache, 1)

		snapshot.Discard()
		deleted, err := collection.DeleteDocument(ctx, document.ID())
		require.NoError(t, err)
		require.True(t, deleted)
		deletedSnapshot := newViewStepSnapshot(db)
		defer deletedSnapshot.Discard()
		deletedReader := newViewStepReader(db, deletedSnapshot, map[uint32]client.CollectionVersion{
			collectionShortID: collection.Version(),
		})
		deletedDoc, found, err := deletedReader.ReadDocument(ctx, collectionShortID, docShortID)
		require.NoError(t, err)
		require.False(t, found)
		require.Empty(t, deletedDoc.Fields)
	})
}

func TestViewStepReader_GetScanAndSnapshotIsolation(t *testing.T) {
	forEachViewStepStore(t, func(t *testing.T, ctx context.Context, db *DB) {
		prefix := []byte("/view-step/")
		firstKey := append(bytes.Clone(prefix), 'a')
		secondKey := append(bytes.Clone(prefix), 'b')
		require.NoError(t, db.commitViewMutations(ctx, []views.Mutation{
			{Key: firstKey, Value: []byte("first")},
			{Key: secondKey, Value: []byte("second")},
		}))

		snapshot := newViewStepSnapshot(db)
		reader := newViewStepReader(db, snapshot, nil)
		value, found, err := reader.Get(ctx, firstKey)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, []byte("first"), value)
		value, found, err = reader.Get(ctx, []byte("/view-step/missing"))
		require.NoError(t, err)
		require.False(t, found)
		require.Nil(t, value)

		iterator, err := reader.Scan(ctx, prefix)
		require.NoError(t, err)
		require.True(t, viewStepNext(t, iterator))
		firstScannedKey := iterator.Key()
		firstScannedValue := iterator.Value()
		require.True(t, viewStepNext(t, iterator))
		require.Equal(t, firstKey, firstScannedKey)
		require.Equal(t, []byte("first"), firstScannedValue)
		require.Equal(t, secondKey, iterator.Key())
		require.Equal(t, []byte("second"), iterator.Value())
		require.False(t, viewStepNext(t, iterator))
		require.NoError(t, iterator.Close())

		snapshot.Discard()
		require.NoError(t, commitViewStepWithDeadline(t, ctx, db, []views.Mutation{
			{Key: firstKey, Value: []byte("updated")},
		}))
		newSnapshot := newViewStepSnapshot(db)
		defer newSnapshot.Discard()
		newReader := newViewStepReader(db, newSnapshot, nil)
		value, found, err = newReader.Get(ctx, firstKey)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, []byte("updated"), value)
	})
}

func TestViewStepReader_ScanRangeUsesInclusiveStartExclusiveEnd(t *testing.T) {
	forEachViewStepStore(t, func(t *testing.T, ctx context.Context, db *DB) {
		keys := [][]byte{
			[]byte("/view-step/range/a"),
			[]byte("/view-step/range/b"),
			[]byte("/view-step/range/c"),
			[]byte("/view-step/range/d"),
		}
		mutations := make([]views.Mutation, len(keys))
		for index, key := range keys {
			mutations[index] = views.Mutation{Key: key, Value: []byte{byte(index)}}
		}
		require.NoError(t, db.commitViewMutations(ctx, mutations))

		snapshot := newViewStepSnapshot(db)
		defer snapshot.Discard()
		iterator, err := newViewStepReader(db, snapshot, nil).ScanRange(ctx, keys[1], keys[3])
		require.NoError(t, err)
		require.True(t, viewStepNext(t, iterator))
		require.Equal(t, keys[1], iterator.Key())
		require.Equal(t, []byte{1}, iterator.Value())
		require.True(t, viewStepNext(t, iterator))
		require.Equal(t, keys[2], iterator.Key())
		require.Equal(t, []byte{2}, iterator.Value())
		require.False(t, viewStepNext(t, iterator))
		require.NoError(t, iterator.Close())
		require.NoError(t, iterator.Close())
	})
}

func TestViewStepReader_SnapshotDoesNotObserveLaterCommit(t *testing.T) {
	for _, factory := range viewStepStoreFactories()[:2] {
		factory := factory
		t.Run(factory.name, func(t *testing.T) {
			ctx := context.Background()
			db := newViewStepTestDB(t, ctx, factory)
			db.viewWorker.stop()
			key := []byte("/view-step/snapshot")
			require.NoError(t, db.commitViewMutations(ctx, []views.Mutation{{Key: key, Value: []byte("old")}}))

			snapshot := newViewStepSnapshot(db)
			defer snapshot.Discard()
			reader := newViewStepReader(db, snapshot, nil)
			require.NoError(t, db.commitViewMutations(ctx, []views.Mutation{{Key: key, Value: []byte("new")}}))

			value, found, err := reader.Get(ctx, key)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, []byte("old"), value)
		})
	}
}

func TestCommitViewMutations_BlindPutDelete(t *testing.T) {
	forEachViewStepStore(t, func(t *testing.T, ctx context.Context, db *DB) {
		deleteKey := []byte("/view-step/delete")
		putKey := []byte("/view-step/put")
		require.NoError(t, db.commitViewMutations(ctx, []views.Mutation{
			{Key: deleteKey, Value: []byte("remove-me")},
		}))

		snapshot := newViewStepSnapshot(db)
		reader := newViewStepReader(db, snapshot, nil)
		_, found, err := reader.Get(ctx, deleteKey)
		require.NoError(t, err)
		require.True(t, found)
		snapshot.Discard()

		require.NoError(t, commitViewStepWithDeadline(t, ctx, db, []views.Mutation{
			{Key: deleteKey, Delete: true},
			{Key: putKey, Value: []byte{}},
		}))
		requireViewStepValue(t, ctx, db, deleteKey, nil, false)
		requireViewStepValue(t, ctx, db, putKey, []byte{}, true)
	})
}

func TestCommitViewMutations_WriteFailurePublishesNothing(t *testing.T) {
	forEachViewStepStore(t, func(t *testing.T, ctx context.Context, db *DB) {
		partialKey := []byte("/view-step/partial")
		err := db.commitViewMutations(ctx, []views.Mutation{
			{Key: partialKey, Value: []byte("must-not-publish")},
			{Key: nil, Value: []byte("invalid-key")},
		})
		require.ErrorIs(t, err, corekv.ErrEmptyKey)
		requireViewStepValue(t, ctx, db, partialKey, nil, false)
	})
}

func forEachViewStepStore(
	t *testing.T,
	test func(*testing.T, context.Context, *DB),
) {
	t.Helper()
	for _, factory := range viewStepStoreFactories() {
		factory := factory
		t.Run(factory.name, func(t *testing.T) {
			ctx := context.Background()
			test(t, ctx, newViewStepTestDB(t, ctx, factory))
		})
	}
}

func newViewStepTestDB(
	t *testing.T,
	ctx context.Context,
	factory viewStepStoreFactory,
) *DB {
	t.Helper()
	adminInfo, err := acpDB.NewNACInfo(ctx, "", false)
	require.NoError(t, err)
	db, err := newDB(ctx, factory.open(t, ctx), adminInfo)
	require.NoError(t, err)
	t.Cleanup(db.Close)
	return db
}

func newViewStepSnapshot(db *DB) *datastore.BasicTxn {
	return datastore.NewTxnFrom(
		db.rootstore,
		db.lockSet,
		db.previousTxnID.Add(1),
		true,
		db.blockStoreChunkSize,
	)
}

func viewStepDocumentRef(
	t *testing.T,
	ctx context.Context,
	db *DB,
	sourceCollection client.Collection,
	document *client.Document,
) (uint32, uint64) {
	t.Helper()
	txn, err := db.NewTxn(true)
	require.NoError(t, err)
	defer txn.Discard()
	txnCtx := InitContext(ctx, txn)
	collectionShortID, err := id.GetCollectionShortID(txnCtx, sourceCollection.Version().CollectionID)
	require.NoError(t, err)
	concrete, ok := sourceCollection.(*collection)
	require.True(t, ok)
	primaryKey, err := concrete.getPrimaryKeyFromDocID(txnCtx, document.ID())
	require.NoError(t, err)
	return collectionShortID, primaryKey.DocShortID
}

func viewStepFieldIndex(t *testing.T, definition client.CollectionVersion, name string) int {
	t.Helper()
	for index, field := range definition.Fields {
		if field.Name == name {
			return index
		}
	}
	t.Fatalf("field %q not found", name)
	return -1
}

func viewStepNext(t *testing.T, iterator views.StepIterator) bool {
	t.Helper()
	hasNext, err := iterator.Next()
	require.NoError(t, err)
	return hasNext
}

func commitViewStepWithDeadline(
	t *testing.T,
	ctx context.Context,
	db *DB,
	mutations []views.Mutation,
) error {
	t.Helper()
	result := make(chan error, 1)
	go func() { result <- db.commitViewMutations(ctx, mutations) }()
	select {
	case err := <-result:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("blind view commit blocked after the processing snapshot was discarded")
		return nil
	}
}

func requireViewStepValue(
	t *testing.T,
	ctx context.Context,
	db *DB,
	key []byte,
	expected []byte,
	expectedFound bool,
) {
	t.Helper()
	snapshot := newViewStepSnapshot(db)
	defer snapshot.Discard()
	value, found, err := newViewStepReader(db, snapshot, nil).Get(ctx, key)
	require.NoError(t, err)
	require.Equal(t, expectedFound, found)
	require.True(t, bytes.Equal(expected, value))
}
