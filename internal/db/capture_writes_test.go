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

	blocks "github.com/ipfs/go-block-format"
	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/event"
	"github.com/sourcenetwork/defradb/internal/db/id"
	"github.com/sourcenetwork/defradb/internal/keys"
)

const captureWritesSchema = `
	type CaptureUser {
		name: String
		age: Int
	}

	type CaptureProject {
		title: String
	}
`

const captureBranchableSchema = `
	type CaptureUser @branchable {
		name: String
	}
`

func TestDocumentWriteCaptureRecordsSaveAndDeleteOnce(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, captureWritesSchema)
	require.NoError(t, err)
	col, err := db.GetCollectionByName(ctx, "CaptureUser")
	require.NoError(t, err)

	txn, err := db.NewTxn(false)
	require.NoError(t, err)
	defer txn.Discard()
	dbTxn, ok := txn.(*Txn)
	require.True(t, ok)
	txnCtx := InitContext(ctx, dbTxn)

	doc, err := client.NewDocFromJSON(txnCtx, []byte(`{"name":"Alice","age":40}`), col.Version())
	require.NoError(t, err)
	require.NoError(t, col.AddDocument(txnCtx, doc))

	collectionShortID, err := id.GetCollectionShortID(txnCtx, col.CollectionID())
	require.NoError(t, err)
	docShortID, found, err := id.GetDocShortID(txnCtx, collectionShortID, doc.ID().String())
	require.NoError(t, err)
	require.True(t, found)
	expected := []capturedDocument{{
		collectionShortID: collectionShortID,
		docShortID:        docShortID,
		docID:             doc.ID().String(),
	}}
	require.Equal(t, expected, dbTxn.capture.documents())

	require.NoError(t, doc.Set(txnCtx, "age", 41))
	require.NoError(t, col.UpdateDocument(txnCtx, doc))
	require.Equal(t, expected, dbTxn.capture.documents())

	deleted, err := col.DeleteDocument(txnCtx, doc.ID())
	require.NoError(t, err)
	require.True(t, deleted)
	require.Equal(t, expected, dbTxn.capture.documents())
}

func TestDocumentWriteCaptureCanonicalizesAliases(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, captureWritesSchema)
	require.NoError(t, err)
	col, err := db.GetCollectionByName(ctx, "CaptureUser")
	require.NoError(t, err)
	doc, err := client.NewDocFromJSON(ctx, []byte(`{"name":"Alice","age":40}`), col.Version())
	require.NoError(t, err)
	require.NoError(t, col.AddDocument(ctx, doc))

	mappingTxn, err := db.NewTxn(false)
	require.NoError(t, err)
	mappingCtx := InitContext(ctx, mappingTxn)
	collectionShortID, err := id.GetCollectionShortID(mappingCtx, col.CollectionID())
	require.NoError(t, err)
	docShortID, found, err := id.GetDocShortID(mappingCtx, collectionShortID, doc.ID().String())
	require.NoError(t, err)
	require.True(t, found)
	aliasID := client.NewDocIDV0(blocks.NewBlock([]byte("capture alias")).Cid())
	require.NoError(t, id.SetDocIDToDocRefMapping(
		mappingCtx,
		collectionShortID,
		docShortID,
		aliasID.String(),
	))
	require.NoError(t, mappingTxn.Commit())

	updateTxn, err := db.NewTxn(false)
	require.NoError(t, err)
	defer updateTxn.Discard()
	dbTxn, ok := updateTxn.(*Txn)
	require.True(t, ok)
	updateCtx := InitContext(ctx, dbTxn)
	aliasDoc, err := client.NewDocWithID(updateCtx, aliasID, col.Version())
	require.NoError(t, err)
	require.NoError(t, aliasDoc.Set(updateCtx, "name", "Alice"))
	require.NoError(t, aliasDoc.Set(updateCtx, "age", 41))
	dbCollection, ok := col.(*collection)
	require.True(t, ok)
	require.NoError(t, dbCollection.save(updateCtx, aliasDoc, false))
	require.Equal(t, []capturedDocument{{
		collectionShortID: collectionShortID,
		docShortID:        docShortID,
		docID:             doc.ID().String(),
	}}, dbTxn.capture.documents())
}

func TestDocumentWriteCaptureRetainsSuccessfullyStagedBulkPrefix(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, captureWritesSchema)
	require.NoError(t, err)
	userCol, err := db.GetCollectionByName(ctx, "CaptureUser")
	require.NoError(t, err)
	projectCol, err := db.GetCollectionByName(ctx, "CaptureProject")
	require.NoError(t, err)

	txn, err := db.NewTxn(false)
	require.NoError(t, err)
	defer txn.Discard()
	dbTxn, ok := txn.(*Txn)
	require.True(t, ok)
	txnCtx := InitContext(ctx, dbTxn)

	user, err := client.NewDocFromJSON(txnCtx, []byte(`{"name":"Alice"}`), userCol.Version())
	require.NoError(t, err)
	wrongCollection, err := client.NewDocFromJSON(txnCtx, []byte(`{"title":"Not a user"}`), projectCol.Version())
	require.NoError(t, err)

	err = userCol.AddManyDocuments(txnCtx, []*client.Document{user, wrongCollection})
	require.Error(t, err)

	collectionShortID, err := id.GetCollectionShortID(txnCtx, userCol.CollectionID())
	require.NoError(t, err)
	docShortID, found, err := id.GetDocShortID(txnCtx, collectionShortID, user.ID().String())
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []capturedDocument{{
		collectionShortID: collectionShortID,
		docShortID:        docShortID,
		docID:             user.ID().String(),
	}}, dbTxn.capture.documents())
}

func TestMergeCaptureUsesResolvedMultiDocumentIdentitiesForEmptyEventDocID(t *testing.T) {
	ctx := context.Background()
	sourceDB, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer sourceDB.Close()
	targetDB, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer targetDB.Close()

	_, err = sourceDB.AddCollection(ctx, captureBranchableSchema)
	require.NoError(t, err)
	_, err = targetDB.AddCollection(ctx, captureBranchableSchema)
	require.NoError(t, err)
	sourceCol, err := sourceDB.GetCollectionByName(ctx, "CaptureUser")
	require.NoError(t, err)
	targetCol, err := targetDB.GetCollectionByName(ctx, "CaptureUser")
	require.NoError(t, err)

	docs := make([]*client.Document, 2)
	docs[0], err = client.NewDocFromJSON(ctx, []byte(`{"name":"Alice"}`), sourceCol.Version())
	require.NoError(t, err)
	docs[1], err = client.NewDocFromJSON(ctx, []byte(`{"name":"Bob"}`), sourceCol.Version())
	require.NoError(t, err)
	require.NoError(t, sourceCol.AddManyDocuments(ctx, docs))

	sourceTxn, err := sourceDB.NewTxn(true)
	require.NoError(t, err)
	sourceTxnCtx := InitContext(ctx, sourceTxn)
	sourceCollectionShortID, err := id.GetCollectionShortID(sourceTxnCtx, sourceCol.CollectionID())
	require.NoError(t, err)
	heads, err := getHeads(sourceTxnCtx, keys.NewHeadstoreColKey(sourceCollectionShortID))
	require.NoError(t, err)
	require.Len(t, heads, 1)
	sourceTxn.Discard()

	copyDAGBlocks(t, ctx, sourceDB, targetDB, heads[0])

	txn, err := targetDB.NewTxn(false)
	require.NoError(t, err)
	defer txn.Discard()
	dbTxn, ok := txn.(*Txn)
	require.True(t, ok)
	txnCtx := InitContext(ctx, dbTxn)
	targetCollection, ok := targetCol.(*collection)
	require.True(t, ok)
	require.NoError(t, targetDB.executeMerge(txnCtx, targetCollection, event.Merge{
		DocID:        "",
		Cid:          heads[0],
		CollectionID: targetCol.CollectionID(),
	}))

	collectionShortID, err := id.GetCollectionShortID(txnCtx, targetCol.CollectionID())
	require.NoError(t, err)
	expected := make([]capturedDocument, len(docs))
	for i, doc := range docs {
		docShortID, found, err := id.GetDocShortID(txnCtx, collectionShortID, doc.ID().String())
		require.NoError(t, err)
		require.True(t, found)
		expected[i] = capturedDocument{
			collectionShortID: collectionShortID,
			docShortID:        docShortID,
			docID:             doc.ID().String(),
		}
	}
	require.ElementsMatch(t, expected, dbTxn.capture.documents())

	targetDB.viewCapture.publishTracked(map[uint32]struct{}{collectionShortID: {}})
	require.NoError(t, txn.Commit())

	dirty := readCapturedDirty(t, targetDB)
	require.Len(t, dirty, len(expected))
	for i, captured := range dirty {
		require.Equal(t, uint64(i), captured.key.Ordinal)
		require.NotZero(t, captured.entry.Timestamp)
		require.NotEqual(t, [16]byte{}, captured.entry.CaptureGroupID)
		require.Equal(t, uint32(len(expected)), captured.entry.GroupSize)
		require.Equal(t, collectionShortID, captured.entry.CollectionShortID)

		var matching *capturedDocument
		for j := range expected {
			if expected[j].docShortID == captured.entry.DocShortID {
				matching = &expected[j]
				break
			}
		}
		require.NotNil(t, matching)
		require.Equal(t, []byte(matching.docID), captured.entry.DocID)

		if i > 0 {
			require.Equal(t, dirty[0].key.Sequence, captured.key.Sequence)
			require.Equal(t, dirty[0].entry.CaptureGroupID, captured.entry.CaptureGroupID)
			require.Less(t, dirty[i-1].entry.DocShortID, captured.entry.DocShortID)
		}
	}
}
