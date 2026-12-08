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
	"fmt"
	"sync"
	"testing"
	"time"

	badgerds "github.com/dgraph-io/badger/v4"
	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/corekv"
	"github.com/sourcenetwork/corekv/badger"
	"github.com/sourcenetwork/immutable"

	"github.com/sourcenetwork/defradb/acp/identity"
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/crypto"
	"github.com/sourcenetwork/defradb/errors"
	"github.com/sourcenetwork/defradb/event"
	coreblock "github.com/sourcenetwork/defradb/internal/core/block"
	"github.com/sourcenetwork/defradb/internal/datastore"
	acpDB "github.com/sourcenetwork/defradb/internal/db/acp"
	"github.com/sourcenetwork/defradb/internal/db/blockowner"
	"github.com/sourcenetwork/defradb/internal/db/id"
	acpIdentity "github.com/sourcenetwork/defradb/internal/identity"
	"github.com/sourcenetwork/defradb/internal/keys"
)

// newBadgerDBWithMemTableSize builds an in-memory test DB with a reduced memtable. Badger's
// per-transaction size limit is a fixed fraction of the memtable, so shrinking it lets a
// purge exceed one transaction with a modest number of documents.
func newBadgerDBWithMemTableSize(ctx context.Context, memTableSize int64) (*DB, error) {
	// The value threshold must sit below the memtable-derived max batch size (badger
	// validates this on open) yet above the largest value the store holds inline, since an
	// in-memory badger has no value log to offload larger values to.
	rootstore, err := badger.NewDatastore(
		"",
		badgerds.DefaultOptions("").
			WithInMemory(true).
			WithMemTableSize(memTableSize).
			WithValueThreshold(1<<17),
	)
	if err != nil {
		return nil, err
	}

	adminInfo, err := acpDB.NewNACInfo(ctx, "", false)
	if err != nil {
		return nil, err
	}

	return newDB(ctx, rootstore, adminInfo)
}

// TestPurgeByDocIDsChunksPurgeOverTransactionLimit verifies that a purge too large for a
// single transaction succeeds by committing in chunks. The guard first confirms the set
// really does exceed one transaction, so the success below is meaningful rather than a set
// that would have fit anyway.
func TestPurgeByDocIDsChunksPurgeOverTransactionLimit(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDBWithMemTableSize(ctx, 1<<21)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, userDocIDTestSchema)
	require.NoError(t, err)
	col, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)

	const docCount = 500
	docIDs := make([]client.DocID, 0, docCount)
	for i := range docCount {
		doc, err := client.NewDocFromJSON(
			ctx,
			fmt.Appendf(nil, `{"name":"user-%d","age":%d}`, i, i),
			col.Version(),
		)
		require.NoError(t, err)
		require.NoError(t, col.AddDocument(ctx, doc))
		docIDs = append(docIDs, doc.ID())
	}

	// Guard: run the purge inside a caller transaction, which cannot chunk, to confirm the
	// document set really does exceed badger's per-transaction limit at this memtable size.
	txn, err := db.NewTxn(false)
	require.NoError(t, err)
	dbTxn, ok := txn.(*Txn)
	require.True(t, ok)
	guardErr := col.PurgeByDocIDs(InitContext(ctx, dbTxn), docIDs, false)
	require.ErrorContains(t, guardErr, "Txn is too big")
	txn.Discard()

	// Without a caller transaction the purge commits per chunk and completes.
	require.NoError(t, col.PurgeByDocIDs(ctx, docIDs, false))

	readTxn, err := db.NewTxn(true)
	require.NoError(t, err)
	defer readTxn.Discard()
	readDBTxn, ok := readTxn.(*Txn)
	require.True(t, ok)
	readCtx := InitContext(ctx, readDBTxn)

	shortID, err := id.GetCollectionShortID(readCtx, col.CollectionID())
	require.NoError(t, err)
	for _, docID := range docIDs {
		_, found, err := id.GetDocShortID(readCtx, shortID, docID.String())
		require.NoError(t, err)
		require.False(t, found)
	}
}

// TestPurgeByDocIDsRemovesIndexEntries verifies a purge removes the pruned document's
// secondary-index entries, so re-indexing the same document later does not collide with a
// stale unique entry.
func TestPurgeByDocIDsRemovesIndexEntries(t *testing.T) {
	ctx := context.Background()
	db, col := setupUserCollection(t, ctx)

	desc, err := col.NewIndex(ctx, client.NewIndexRequest{
		Fields: []client.IndexedFieldDescription{{Name: "name"}},
		Unique: true,
	})
	require.NoError(t, err)

	doc := addUserDoc(t, ctx, col, "alice")

	shortID := getCollectionShortID(t, ctx, db, col.Version().CollectionID)
	require.Equal(t, 1, countIndexEntries(t, ctx, db, shortID, desc.ID))

	require.NoError(t, col.PurgeByDocIDs(ctx, []client.DocID{doc.ID()}, false))

	require.Equal(t, 0, countIndexEntries(t, ctx, db, shortID, desc.ID),
		"purge must delete the document's index entries")
}

// addSharedFieldDocs adds two User documents with the same name, so they share the name field
// block, and different ages, so their age field and composite blocks differ.
func addSharedFieldDocs(t *testing.T, ctx context.Context, col client.Collection) (*client.Document, *client.Document) {
	t.Helper()

	docA, err := client.NewDocFromJSON(ctx, []byte(`{"name":"shared","age":1}`), col.Version())
	require.NoError(t, err)
	require.NoError(t, col.AddDocument(ctx, docA))

	docB, err := client.NewDocFromJSON(ctx, []byte(`{"name":"shared","age":2}`), col.Version())
	require.NoError(t, err)
	require.NoError(t, col.AddDocument(ctx, docB))

	return docA, docB
}

// sharedFieldBlock returns the one field block that the documents with composite heads headA and
// headB have in common, failing if they do not share exactly one. Field blocks are
// content-addressed and carry no document identity, so an identical field value yields a shared
// block owned by both documents.
func sharedFieldBlock(t *testing.T, ctx context.Context, db *DB, headA, headB cid.Cid) cid.Cid {
	t.Helper()

	inB := make(map[cid.Cid]struct{})
	for _, link := range loadTestBlock(t, ctx, db, headB).Links {
		inB[link.Cid] = struct{}{}
	}

	var shared []cid.Cid
	for _, link := range loadTestBlock(t, ctx, db, headA).Links {
		if _, ok := inB[link.Cid]; ok {
			shared = append(shared, link.Cid)
		}
	}
	require.Len(t, shared, 1, "documents must share exactly one field block")
	return shared[0]
}

func requireBlockPresent(t *testing.T, ctx context.Context, bs datastore.Blockstore, blockCID cid.Cid, want bool) {
	t.Helper()
	_, found, err := getBlock(ctx, bs, blockCID)
	require.NoError(t, err)
	require.Equal(t, want, found)
}

// TestPurgeByDocIDsPruneHistoryKeepsBlockOwnedByAnotherDoc checks that pruning one document's
// history keeps a field block a second document still owns, and removes it once the second
// document is pruned too. The two purges run in separate transactions, so the second reads the
// first's edge deletion from committed state.
func TestPurgeByDocIDsPruneHistoryKeepsBlockOwnedByAnotherDoc(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, userDocIDTestSchema)
	require.NoError(t, err)
	col, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)

	docA, docB := addSharedFieldDocs(t, ctx, col)
	shared := sharedFieldBlock(t, ctx, db, docA.Head(), docB.Head())

	bs := datastore.BlockstoreFrom(db.rootstore, db.blockStoreChunkSize)
	requireBlockPresent(t, ctx, bs, shared, true)

	require.NoError(t, col.PurgeByDocIDs(ctx, []client.DocID{docA.ID()}, true))
	requireBlockPresent(t, ctx, bs, shared, true)

	require.NoError(t, col.PurgeByDocIDs(ctx, []client.DocID{docB.ID()}, true))
	requireBlockPresent(t, ctx, bs, shared, false)
}

// TestPurgeByDocIDsPruneHistoryRemovesBlockWhenAllOwnersPurgedTogether checks the same block is
// removed when both owners are purged in one chunk. Here the first document's edge deletion is
// still uncommitted when the second is checked, so the per-chunk owner tracking is what lets the
// shared block be recognised as unowned rather than leaked.
func TestPurgeByDocIDsPruneHistoryRemovesBlockWhenAllOwnersPurgedTogether(t *testing.T) {
	for _, tc := range []struct {
		name      string
		supersede bool
	}{
		{name: "shared block is a head"},
		{name: "shared block is reached through a link", supersede: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db, err := newBadgerDB(ctx)
			require.NoError(t, err)
			defer db.Close()

			_, err = db.AddCollection(ctx, userDocIDTestSchema)
			require.NoError(t, err)
			col, err := db.GetCollectionByName(ctx, "User")
			require.NoError(t, err)

			docA, docB := addSharedFieldDocs(t, ctx, col)
			shared := sharedFieldBlock(t, ctx, db, docA.Head(), docB.Head())

			if tc.supersede {
				for _, doc := range []*client.Document{docA, docB} {
					require.NoError(t, doc.Set(ctx, "name", doc.ID().String()))
					require.NoError(t, col.UpdateDocument(ctx, doc))
				}
			}

			bs := datastore.BlockstoreFrom(db.rootstore, db.blockStoreChunkSize)
			requireBlockPresent(t, ctx, bs, shared, true)

			require.NoError(t, col.PurgeByDocIDs(ctx, []client.DocID{docA.ID(), docB.ID()}, true))
			requireBlockPresent(t, ctx, bs, shared, false)
		})
	}
}

// rootstoreRecorder records the keys read with Get/Has and the iterators opened, including
// those issued through a transaction on the context.
type rootstoreRecorder struct {
	corekv.TxnStore

	mu        sync.Mutex
	reads     [][]byte
	hasChecks [][]byte
	prefixes  [][]byte
	starts    [][]byte
}

func (s *rootstoreRecorder) Get(ctx context.Context, key []byte) ([]byte, error) {
	s.mu.Lock()
	s.reads = append(s.reads, bytes.Clone(key))
	s.mu.Unlock()
	return s.TxnStore.Get(ctx, key)
}

func (s *rootstoreRecorder) Has(ctx context.Context, key []byte) (bool, error) {
	s.mu.Lock()
	s.hasChecks = append(s.hasChecks, bytes.Clone(key))
	s.mu.Unlock()
	return s.TxnStore.Has(ctx, key)
}

func (s *rootstoreRecorder) Iterator(ctx context.Context, opts corekv.IterOptions) (corekv.Iterator, error) {
	s.mu.Lock()
	s.prefixes = append(s.prefixes, bytes.Clone(opts.Prefix))
	s.starts = append(s.starts, bytes.Clone(opts.Start))
	s.mu.Unlock()
	return s.TxnStore.Iterator(ctx, opts)
}

func (s *rootstoreRecorder) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads = nil
	s.hasChecks = nil
	s.prefixes = nil
	s.starts = nil
}

// blockReads counts Gets of blockCID's content.
func (s *rootstoreRecorder) blockReads(blockCID cid.Cid) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	for _, key := range s.reads {
		if bytes.HasSuffix(key, blockCID.Bytes()) {
			n++
		}
	}
	return n
}

// blockOwnerIterators counts iterators opened over the systemstore block-owner namespace.
func (s *rootstoreRecorder) blockOwnerIterators() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	ownerNS := append([]byte(keys.DOC_ID_INDEX+"/"+keys.BLOCK_CID_TO_DOC_ID), '/')
	var n int
	for i := range s.prefixes {
		if bytes.Contains(s.prefixes[i], ownerNS) || bytes.Contains(s.starts[i], ownerNS) {
			n++
		}
	}
	return n
}

// hasCount counts Has lookups whose key contains sub.
func (s *rootstoreRecorder) hasCount(sub []byte) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	for _, key := range s.hasChecks {
		if bytes.Contains(key, sub) {
			n++
		}
	}
	return n
}

// TestPurgeByDocIDsPruneHistoryVisitsEachBlockOnce checks that purging a two-version document
// reads each of its blocks once, batches non-composite ownership checks into one iterator
// (skipping composites), and deletes all blocks.
func TestPurgeByDocIDsPruneHistoryVisitsEachBlockOnce(t *testing.T) {
	ctx := context.Background()
	rootstore, err := badger.NewDatastore("", badgerds.DefaultOptions("").WithInMemory(true))
	require.NoError(t, err)
	recorder := &rootstoreRecorder{TxnStore: rootstore}
	adminInfo, err := acpDB.NewNACInfo(ctx, "", false)
	require.NoError(t, err)
	db, err := newDB(ctx, recorder, adminInfo)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, userDocIDTestSchema)
	require.NoError(t, err)
	col, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)

	doc, err := client.NewDocFromJSON(ctx, []byte(`{"name":"Alice","age":40}`), col.Version())
	require.NoError(t, err)
	require.NoError(t, col.AddDocument(ctx, doc))
	require.NoError(t, doc.Set(ctx, "age", int64(41)))
	require.NoError(t, col.UpdateDocument(ctx, doc))

	second := loadTestBlock(t, ctx, db, doc.Head())
	require.Len(t, second.Heads, 1)
	first := loadTestBlock(t, ctx, db, second.Heads[0].Cid)
	blockCIDs := []cid.Cid{doc.Head(), second.Heads[0].Cid}
	for _, link := range second.Links {
		blockCIDs = append(blockCIDs, link.Cid)
	}
	for _, link := range first.Links {
		blockCIDs = append(blockCIDs, link.Cid)
	}
	require.Len(t, blockCIDs, 5, "two composites, two first-version fields, one updated field")

	recorder.reset()
	require.NoError(t, col.PurgeByDocIDs(ctx, []client.DocID{doc.ID()}, true))

	for _, blockCID := range blockCIDs {
		require.Equal(t, 1, recorder.blockReads(blockCID), "reads of %s", blockCID)
	}
	require.Equal(t, 1, recorder.blockOwnerIterators(), "all non-composite owner checks must share one iterator")

	bs := datastore.BlockstoreFrom(db.rootstore, db.blockStoreChunkSize)
	for _, blockCID := range blockCIDs {
		requireBlockPresent(t, ctx, bs, blockCID, false)
	}
}

// countPrimaryKeys returns how many primary keys the collection holds. A primary key marks
// that a document exists, so one left behind after a purge is a document that no longer
// does.
func countPrimaryKeys(t *testing.T, ctx context.Context, db *DB, shortID uint32) int {
	t.Helper()
	rawTxn, err := db.NewTxn(true)
	require.NoError(t, err)
	defer rawTxn.Discard()
	txnCtx := InitContext(ctx, rawTxn)
	txn := datastore.CtxMustGetTxn(txnCtx)

	iter, err := txn.Datastore().Iterator(txnCtx, datastore.IterOptions{
		Prefix:   &keys.PrimaryDataStoreKey{CollectionShortID: shortID},
		KeysOnly: true,
	})
	require.NoError(t, err)

	var count int
	for {
		hasNext, err := iter.Next()
		if err != nil {
			require.NoError(t, errors.Join(err, iter.Close()))
		}
		if !hasNext {
			break
		}
		count++
	}
	require.NoError(t, iter.Close())
	return count
}

func TestPurgeByDocIDsRemovesPrimaryKey(t *testing.T) {
	ctx := context.Background()
	db, col := setupUserCollection(t, ctx)

	doc := addUserDoc(t, ctx, col, "alice")
	shortID := getCollectionShortID(t, ctx, db, col.Version().CollectionID)
	require.Equal(t, 1, countPrimaryKeys(t, ctx, db, shortID))

	require.NoError(t, col.PurgeByDocIDs(ctx, []client.DocID{doc.ID()}, false))

	require.Equal(t, 0, countPrimaryKeys(t, ctx, db, shortID),
		"purge must delete the document's primary key")
}

func TestPurgeByDocIDsCountsOnlyDocumentsThatExisted(t *testing.T) {
	ctx := context.Background()
	db, col := setupUserCollection(t, ctx)

	alice := addUserDoc(t, ctx, col, "alice")
	bob := addUserDoc(t, ctx, col, "bob")

	// The second alice finds nothing left to delete.
	require.NoError(t, col.PurgeByDocIDs(ctx, []client.DocID{alice.ID(), bob.ID(), alice.ID()}, false))

	require.Equal(t, int64(2), db.stats.deleted.Load())
}

func TestPurgeByDocIDsCountsOnlyCommittedDeletions(t *testing.T) {
	ctx := context.Background()
	db, col := setupUserCollection(t, ctx)
	doc := addUserDoc(t, ctx, col, "alice")

	discarded, err := db.NewTxn(false)
	require.NoError(t, err)
	discardedTxn, ok := discarded.(*Txn)
	require.True(t, ok)
	require.NoError(t, col.PurgeByDocIDs(InitContext(ctx, discardedTxn), []client.DocID{doc.ID()}, false))
	discarded.Discard()
	require.Equal(t, int64(0), db.stats.deleted.Load())

	committed, err := db.NewTxn(false)
	require.NoError(t, err)
	committedTxn, ok := committed.(*Txn)
	require.True(t, ok)
	require.NoError(t, col.PurgeByDocIDs(InitContext(ctx, committedTxn), []client.DocID{doc.ID()}, false))
	require.Equal(t, int64(0), db.stats.deleted.Load())
	require.NoError(t, committed.Commit())
	require.Equal(t, int64(1), db.stats.deleted.Load())
}

// TestPurgeByDocIDsPruneHistoryFastPathReadsOnlyComposite checks that pruning an unsigned,
// unencrypted height-1 document with all fields known reads only its composite block and skips
// reading its field blocks, while deleting all of them.
func TestPurgeByDocIDsPruneHistoryFastPathReadsOnlyComposite(t *testing.T) {
	ctx := context.Background()
	rootstore, err := badger.NewDatastore("", badgerds.DefaultOptions("").WithInMemory(true))
	require.NoError(t, err)
	recorder := &rootstoreRecorder{TxnStore: rootstore}
	adminInfo, err := acpDB.NewNACInfo(ctx, "", false)
	require.NoError(t, err)
	db, err := newDB(ctx, recorder, adminInfo)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, userDocIDTestSchema)
	require.NoError(t, err)
	col, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)

	doc, err := client.NewDocFromJSON(ctx, []byte(`{"name":"Alice","age":40}`), col.Version())
	require.NoError(t, err)
	require.NoError(t, col.AddDocument(ctx, doc))

	composite := loadTestBlock(t, ctx, db, doc.Head())
	require.Len(t, composite.Links, 2)

	recorder.reset()
	require.NoError(t, col.PurgeByDocIDs(ctx, []client.DocID{doc.ID()}, true))

	require.Equal(t, 1, recorder.blockReads(doc.Head()), "composite block should be read once")
	bs := datastore.BlockstoreFrom(db.rootstore, db.blockStoreChunkSize)
	requireBlockPresent(t, ctx, bs, doc.Head(), false)
	for _, link := range composite.Links {
		require.Equal(t, 0, recorder.blockReads(link.Cid), "field block %s should not be read on fast path", link.Cid)
		requireBlockPresent(t, ctx, bs, link.Cid, false)
	}
}

// TestPurgeByDocIDsPruneHistoryRemovesSignatureBlocks reproduces the signature-leak case on
// signed height-1 documents: every block and its signature block must be deleted from the
// blockstore and the block-owner index.
func TestPurgeByDocIDsPruneHistoryRemovesSignatureBlocks(t *testing.T) {
	ident, err := identity.Generate(crypto.KeyTypeSecp256k1)
	require.NoError(t, err)
	ctx := coreblock.ContextWithEnabledSigning(
		acpIdentity.WithContext(context.Background(), immutable.Some[identity.Identity](ident)),
	)

	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, userDocIDTestSchema)
	require.NoError(t, err)
	col, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)

	doc, err := client.NewDocFromJSON(ctx, []byte(`{"name":"John","age":30}`), col.Version())
	require.NoError(t, err)
	require.NoError(t, col.AddDocument(ctx, doc,
		options.WithIdentity(options.AddDocument(), immutable.Some[identity.Identity](ident))))

	composite := loadTestBlock(t, ctx, db, doc.Head())
	require.NotNil(t, composite.Signature)
	allCIDs := []cid.Cid{doc.Head(), composite.Signature.Cid}
	for _, link := range composite.Links {
		fieldBlock := loadTestBlock(t, ctx, db, link.Cid)
		require.NotNil(t, fieldBlock.Signature)
		allCIDs = append(allCIDs, link.Cid, fieldBlock.Signature.Cid)
	}
	require.Len(t, allCIDs, 6, "3 document blocks + 3 signature blocks")

	require.NoError(t, col.PurgeByDocIDs(ctx, []client.DocID{doc.ID()}, true))

	bs := datastore.BlockstoreFrom(db.rootstore, db.blockStoreChunkSize)
	sys := datastore.SystemstoreFrom(db.rootstore)
	for _, c := range allCIDs {
		requireBlockPresent(t, ctx, bs, c, false)
		owned, err := blockowner.HasOwners(ctx, sys, c)
		require.NoError(t, err)
		require.False(t, owned, "owner edge left for %s", c)
	}
}

// TestPurgeByDocIDsPruneHistoryRemovesUnknownFieldBlocks reproduces the schema-skew leak case:
// a document merged from a peer carrying a field the receiver's schema does not define stores
// that field block without a headstore entry; purging must still delete the block and its owner.
func TestPurgeByDocIDsPruneHistoryRemovesUnknownFieldBlocks(t *testing.T) {
	ctx := context.Background()

	sourceDB, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer sourceDB.Close()
	targetDB, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer targetDB.Close()

	_, err = sourceDB.AddCollection(ctx, userSchema)
	require.NoError(t, err)
	_, err = targetDB.AddCollection(ctx, userSchemaWithoutAge)
	require.NoError(t, err)

	sourceCol, err := sourceDB.GetCollectionByName(ctx, "User")
	require.NoError(t, err)
	targetCol, err := targetDB.GetCollectionByName(ctx, "User")
	require.NoError(t, err)

	sourceDoc, err := client.NewDocFromJSON(ctx, []byte(`{"name":"John","age":30}`), sourceCol.Version())
	require.NoError(t, err)
	require.NoError(t, sourceCol.AddDocument(ctx, sourceDoc))

	composite := loadTestBlock(t, ctx, sourceDB, sourceDoc.Head())
	allCIDs := []cid.Cid{sourceDoc.Head()}
	var ageCID cid.Cid
	for _, link := range composite.Links {
		allCIDs = append(allCIDs, link.Cid)
		if link.Name == "age" {
			ageCID = link.Cid
		}
	}
	require.True(t, ageCID.Defined())

	copyDAGBlocks(t, ctx, sourceDB, targetDB, sourceDoc.Head())
	targetConcrete, ok := targetCol.(*collection)
	require.True(t, ok)
	require.NoError(t, targetDB.executeMerge(ctx, targetConcrete, event.Merge{
		DocID:        sourceDoc.ID().String(),
		Cid:          sourceDoc.Head(),
		CollectionID: targetCol.CollectionID(),
	}))

	bs := datastore.BlockstoreFrom(targetDB.rootstore, targetDB.blockStoreChunkSize)
	sys := datastore.SystemstoreFrom(targetDB.rootstore)
	requireBlockPresent(t, ctx, bs, ageCID, true)

	require.NoError(t, targetCol.PurgeByDocIDs(ctx, []client.DocID{sourceDoc.ID()}, true))

	for _, c := range allCIDs {
		requireBlockPresent(t, ctx, bs, c, false)
		owned, err := blockowner.HasOwners(ctx, sys, c)
		require.NoError(t, err)
		require.False(t, owned, "owner edge left for %s", c)
	}
}

// TestPurgeByDocIDsPruneHistoryRemovesFieldEncryptedBlocks verifies that a height-1 document
// with field-level encryption (where only the field block links to the encryption block, not
// the composite) still cleans up the encryption block's owner edge on purge.
func TestPurgeByDocIDsPruneHistoryRemovesFieldEncryptedBlocks(t *testing.T) {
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
	require.NoError(t, col.AddDocument(ctx, doc, options.AddDocument().SetEncryptedFields([]string{"age"})))

	composite := loadTestBlock(t, ctx, db, doc.Head())
	require.Nil(t, composite.Encryption, "field-level encryption must not attach to the composite")
	allCIDs := []cid.Cid{doc.Head()}
	var encCID cid.Cid
	for _, link := range composite.Links {
		allCIDs = append(allCIDs, link.Cid)
		fb := loadTestBlock(t, ctx, db, link.Cid)
		if fb.Encryption != nil {
			encCID = fb.Encryption.Cid
		}
	}
	require.True(t, encCID.Defined(), "encrypted field block must link to encryption CID")

	require.NoError(t, col.PurgeByDocIDs(ctx, []client.DocID{doc.ID()}, true))

	bs := datastore.BlockstoreFrom(db.rootstore, db.blockStoreChunkSize)
	sys := datastore.SystemstoreFrom(db.rootstore)
	for _, c := range allCIDs {
		requireBlockPresent(t, ctx, bs, c, false)
		owned, err := blockowner.HasOwners(ctx, sys, c)
		require.NoError(t, err)
		require.False(t, owned, "owner edge left for %s", c)
	}
	owned, err := blockowner.HasOwners(ctx, sys, encCID)
	require.NoError(t, err)
	require.False(t, owned, "encryption block owner edge must be deleted")
}

// TestPurgeByDocIDsRemovesSoftDeletedDocuments verifies that purging a mix of soft-deleted
// and active documents removes DeletedKey entries for soft-deleted docs and cleans up indexes
// and mappings without error.
func TestPurgeByDocIDsRemovesSoftDeletedDocuments(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	const schema = `
		type Item {
			name: String @index
			score: Int
		}
	`
	_, err = db.AddCollection(ctx, schema)
	require.NoError(t, err)
	col, err := db.GetCollectionByName(ctx, "Item")
	require.NoError(t, err)

	doc1, err := client.NewDocFromJSON(ctx, []byte(`{"name":"gone","score":1}`), col.Version())
	require.NoError(t, err)
	doc2, err := client.NewDocFromJSON(ctx, []byte(`{"name":"live","score":2}`), col.Version())
	require.NoError(t, err)
	require.NoError(t, col.AddDocument(ctx, doc1))
	require.NoError(t, col.AddDocument(ctx, doc2))

	deleted, err := col.DeleteDocument(ctx, doc1.ID())
	require.NoError(t, err)
	require.True(t, deleted)

	require.NoError(t, col.PurgeByDocIDs(ctx, []client.DocID{doc2.ID(), doc1.ID()}, true))

	readTxn, err := db.NewTxn(true)
	require.NoError(t, err)
	defer readTxn.Discard()
	readCtx := InitContext(ctx, readTxn)
	shortID, err := id.GetCollectionShortID(readCtx, col.CollectionID())
	require.NoError(t, err)
	ds := datastore.CtxMustGetTxn(readCtx).Datastore()
	for _, itype := range []keys.InstanceType{keys.ValueKey, keys.PriorityKey, keys.DeletedKey} {
		prefix := keys.DataStoreKey{CollectionShortID: shortID, InstanceType: itype}
		iter, err := ds.Iterator(readCtx, datastore.IterOptions{Prefix: prefix, KeysOnly: true})
		require.NoError(t, err)
		hasNext, err := iter.Next()
		require.NoError(t, err)
		require.NoError(t, iter.Close())
		require.False(t, hasNext, "unexpected leftover key under instance type %q", itype)
	}
	require.Equal(t, int64(2), db.stats.deleted.Load())
}

// TestPurgeByDocIDsRemovesCompositeUniqueAndArrayIndexEntries verifies that direct
// single-pass index key extraction removes simple, composite, descending, unique, nil, and
// array index entries accurately while preserving unpurged documents.
func TestPurgeByDocIDsRemovesCompositeUniqueAndArrayIndexEntries(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	const schema = `
		type Record {
			code: String @index(unique: true)
			group: String
			rank: Int
			tags: [String!] @index
		}
	`
	_, err = db.AddCollection(ctx, schema)
	require.NoError(t, err)
	col, err := db.GetCollectionByName(ctx, "Record")
	require.NoError(t, err)
	_, err = col.NewIndex(ctx, client.NewIndexRequest{
		Name: "group_rank_desc",
		Fields: []client.IndexedFieldDescription{
			{Name: "group"},
			{Name: "rank", Descending: true},
		},
	})
	require.NoError(t, err)
	// Refresh col so it carries the newly added index.
	col, err = db.GetCollectionByName(ctx, "Record")
	require.NoError(t, err)

	d1, err := client.NewDocFromJSON(ctx, []byte(`{"code":"A","group":"g1","rank":10,"tags":["x","y"]}`), col.Version())
	require.NoError(t, err)
	d2, err := client.NewDocFromJSON(ctx, []byte(`{"code":null,"group":"g1","rank":20,"tags":["y","z"]}`), col.Version())
	require.NoError(t, err)
	d3, err := client.NewDocFromJSON(ctx, []byte(`{"code":"C","group":"g2","rank":30,"tags":["z"]}`), col.Version())
	require.NoError(t, err)
	require.NoError(t, col.AddDocument(ctx, d1))
	require.NoError(t, col.AddDocument(ctx, d2))
	require.NoError(t, col.AddDocument(ctx, d3))

	// Purge d2 and d1 out of order with a duplicate entry; keep d3.
	require.NoError(t, col.PurgeByDocIDs(ctx, []client.DocID{d2.ID(), d1.ID(), d2.ID()}, true))

	// Every index should now contain only d3's single entry (1 entry per index = 3 total).
	readTxn, err := db.NewTxn(true)
	require.NoError(t, err)
	defer readTxn.Discard()
	readCtx := InitContext(ctx, readTxn)
	shortID, err := id.GetCollectionShortID(readCtx, col.CollectionID())
	require.NoError(t, err)
	remainingIdxKeys := 0
	for _, idxDesc := range col.Version().Indexes {
		idxIter, err := datastore.CtxMustGetTxn(readCtx).Datastore().Iterator(readCtx, datastore.IterOptions{
			Prefix:   &keys.IndexDataStoreKey{CollectionShortID: shortID, IndexID: idxDesc.ID},
			KeysOnly: true,
		})
		require.NoError(t, err)
		for {
			hasNext, err := idxIter.Next()
			require.NoError(t, err)
			if !hasNext {
				break
			}
			remainingIdxKeys++
		}
		require.NoError(t, idxIter.Close())
	}
	require.Equal(t, 3, remainingIdxKeys, "only d3's 3 index entries should remain")

	// Re-inserting code="A" must succeed if the unique index entry was cleanly removed.
	d1Again, err := client.NewDocFromJSON(
		ctx, []byte(`{"code":"A","group":"g1","rank":10,"tags":["x"]}`), col.Version(),
	)
	require.NoError(t, err)
	require.NoError(t, col.AddDocument(ctx, d1Again))

	// Verify d3 is still present and queryable.
	got, err := col.GetDocument(ctx, d3.ID())
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, int64(2), db.stats.deleted.Load())
}

// TestPurgeByDocIDsIndexFallbackOnVersionMismatch verifies that if a document's stored
// schema version differs from the collection's current version, index deletion falls back to
// planIndexedDocWithID and removes the document's index entries cleanly.
func TestPurgeByDocIDsIndexFallbackOnVersionMismatch(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	const schema = `
		type Metric {
			key: String @index(unique: true)
		}
	`
	_, err = db.AddCollection(ctx, schema)
	require.NoError(t, err)
	col, err := db.GetCollectionByName(ctx, "Metric")
	require.NoError(t, err)

	doc, err := client.NewDocFromJSON(ctx, []byte(`{"key":"k1"}`), col.Version())
	require.NoError(t, err)
	require.NoError(t, col.AddDocument(ctx, doc))

	// Overwrite the stored doc-version field so the fast ValueKey scan detects a mismatch.
	txn, err := db.NewTxn(false)
	require.NoError(t, err)
	txnCtx := InitContext(ctx, txn)
	shortID, err := id.GetCollectionShortID(txnCtx, col.CollectionID())
	require.NoError(t, err)
	docShortID, found, err := id.GetDocShortID(txnCtx, shortID, doc.ID().String())
	require.NoError(t, err)
	require.True(t, found)
	verKey := keys.DataStoreKey{
		CollectionShortID: shortID,
		InstanceType:      keys.ValueKey,
		DocShortID:        docShortID,
		FieldID:           keys.DATASTORE_DOC_VERSION_FIELD_ID,
	}
	require.NoError(t, datastore.CtxMustGetTxn(txnCtx).Datastore().Set(txnCtx, verKey, []byte("stale-version")))
	require.NoError(t, txn.Commit())

	require.NoError(t, col.PurgeByDocIDs(ctx, []client.DocID{doc.ID()}, true))

	// Re-inserting key="k1" proves the unique index entry was removed by the fallback path.
	doc2, err := client.NewDocFromJSON(ctx, []byte(`{"key":"k1"}`), col.Version())
	require.NoError(t, err)
	require.NoError(t, col.AddDocument(ctx, doc2))
}

// TestPurgeByDocIDsRemovesAllIndexedFieldKinds is a regression test covering every indexed
// field kind across both the fast ValueKey decode path and the JSON fallback path, ensuring
// PurgeByDocIDs leaves zero stranded index entries (including for top-level scalar JSON values).
func TestPurgeByDocIDsRemovesAllIndexedFieldKinds(t *testing.T) {
	countIndexEntries := func(t *testing.T, ctx context.Context, db *DB, col client.Collection) int {
		t.Helper()
		readTxn, err := db.NewTxn(true)
		require.NoError(t, err)
		defer readTxn.Discard()
		readCtx := InitContext(ctx, readTxn)
		shortID, err := id.GetCollectionShortID(readCtx, col.CollectionID())
		require.NoError(t, err)
		n := 0
		for _, idxDesc := range col.Version().Indexes {
			it, err := datastore.CtxMustGetTxn(readCtx).Datastore().Iterator(readCtx, datastore.IterOptions{
				Prefix:   &keys.IndexDataStoreKey{CollectionShortID: shortID, IndexID: idxDesc.ID},
				KeysOnly: true,
			})
			require.NoError(t, err)
			for {
				ok, err := it.Next()
				require.NoError(t, err)
				if !ok {
					break
				}
				n++
			}
			require.NoError(t, it.Close())
		}
		return n
	}

	t.Run("fast_path_non_json_kinds", func(t *testing.T) {
		ctx := context.Background()
		db, err := newBadgerDB(ctx)
		require.NoError(t, err)
		defer db.Close()

		const schema = `
			type Rec {
				i: Int @index
				f: Float @index
				f32: Float32 @index
				s: String @index
				b: Boolean @index
				d: DateTime @index
				ia: [Int!] @index
				nia: [Int] @index
				sa: [String] @index
				fa: [Float!] @index
				ui: Int @index(unique: true)
				ud: DateTime @index(unique: true)
				uf: Float @index(unique: true)
			}
		`
		_, err = db.AddCollection(ctx, schema)
		require.NoError(t, err)
		col, err := db.GetCollectionByName(ctx, "Rec")
		require.NoError(t, err)
		_, err = col.NewIndex(ctx, client.NewIndexRequest{
			Name: "comp",
			Fields: []client.IndexedFieldDescription{
				{Name: "d", Descending: true},
				{Name: "f"},
				{Name: "ia"},
			},
		})
		require.NoError(t, err)
		col, err = db.GetCollectionByName(ctx, "Rec")
		require.NoError(t, err)

		docs := []string{
			`{"i":1,"f":1.5,"f32":2.25,"s":"a","b":true,"d":"2024-01-02T03:04:05Z",` +
				`"ia":[1,2,2],"nia":[1,null,3],"sa":["x",null],"fa":[1.0,2.5],` +
				`"ui":1,"ud":"2024-01-02T03:04:05.123456789Z","uf":3.0}`,
			`{"i":-5,"f":2,"f32":0.1,"s":"","b":false,"d":"1969-12-31T23:59:59+02:00",` +
				`"ia":[],"nia":[],"sa":[],"fa":[],"ui":-7,"ud":"2030-05-05T00:00:00Z","uf":0}`,
			`{"i":null,"f":null,"f32":null,"s":null,"b":null,"d":null,` +
				`"ia":null,"nia":null,"sa":null,"fa":null,"ui":null,"ud":null,"uf":null}`,
			`{"s":"only"}`,
			`{"i":9007199254740993,"f":1e300,"f32":3.4e38,"s":"żółć/\u0000x",` +
				`"ui":9223372036854775807,"uf":-2.5}`,
			`{"f":3,"ui":0,"uf":1e-9}`,
		}
		var ids []client.DocID
		for _, d := range docs {
			doc, err := client.NewDocFromJSON(ctx, []byte(d), col.Version())
			require.NoError(t, err, d)
			require.NoError(t, col.AddDocument(ctx, doc), d)
			ids = append(ids, doc.ID())
		}
		// Update one doc so it reaches height 2.
		doc, err := col.GetDocument(ctx, ids[0])
		require.NoError(t, err)
		require.NoError(t, doc.Set(ctx, "i", int64(77)))
		require.NoError(t, doc.Set(ctx, "f", nil))
		require.NoError(t, doc.Set(ctx, "ia", []int64{5}))
		require.NoError(t, col.UpdateDocument(ctx, doc))

		// Confirm this collection actually takes the fast decodeIndexedFieldValue path.
		rawCol, ok := col.(*collection)
		require.True(t, ok)
		readTxn, err := db.NewTxn(true)
		require.NoError(t, err)
		readCtx := InitContext(ctx, readTxn)
		shortID, err := id.GetCollectionShortID(readCtx, col.CollectionID())
		require.NoError(t, err)
		p := chunkPurger{c: rawCol, shortID: shortID, writeCtx: readCtx}
		_, forceSlow, err := p.buildIndexedFieldMap()
		readTxn.Discard()
		require.NoError(t, err)
		require.False(t, forceSlow, "non-JSON indexed fields should use the fast ValueKey decode path")

		before := countIndexEntries(t, ctx, db, col)
		require.Greater(t, before, 20)
		require.NoError(t, col.PurgeByDocIDs(ctx, ids, true))
		require.Equal(t, 0, countIndexEntries(t, ctx, db, col), "stranded index entries")
	})

	t.Run("json_index_fallback", func(t *testing.T) {
		ctx := context.Background()
		db, err := newBadgerDB(ctx)
		require.NoError(t, err)
		defer db.Close()

		const schema = `
			type RecJSON {
				j: JSON @index
				f: Float @index
				ui: Int @index(unique: true)
				uf: Float @index(unique: true)
			}
		`
		_, err = db.AddCollection(ctx, schema)
		require.NoError(t, err)
		col, err := db.GetCollectionByName(ctx, "RecJSON")
		require.NoError(t, err)

		docs := []string{
			`{"j":{"a":{"b":[1,"x",null,true]},"c":1.5},"f":1.5,"ui":1,"uf":3.0}`,
			`{"j":[1,2,{"z":null}],"f":2,"ui":-7,"uf":0}`,
			`{"j":null,"f":null,"ui":null,"uf":null}`,
			`{"f":4.5}`,
			`{"j":"str","ui":9223372036854775807,"uf":-2.5}`,
			`{"j":42,"f":3,"ui":0,"uf":1e-9}`,
			`{"j":true,"f":5}`,
		}
		var ids []client.DocID
		for _, d := range docs {
			doc, err := client.NewDocFromJSON(ctx, []byte(d), col.Version())
			require.NoError(t, err, d)
			require.NoError(t, col.AddDocument(ctx, doc), d)
			ids = append(ids, doc.ID())
		}
		// Update a JSON scalar doc so height > 1 is also exercised.
		doc, err := col.GetDocument(ctx, ids[4])
		require.NoError(t, err)
		require.NoError(t, doc.Set(ctx, "j", "updated-str"))
		require.NoError(t, col.UpdateDocument(ctx, doc))

		before := countIndexEntries(t, ctx, db, col)
		require.Greater(t, before, 10)
		require.NoError(t, col.PurgeByDocIDs(ctx, ids, true))
		require.Equal(t, 0, countIndexEntries(t, ctx, db, col), "stranded JSON index entries")
	})
}

// TestPurgeByDocIDsPruneHistoryWitnessCacheAndInvalidation verifies that the cross-chunk
// witness-owner cache uses point Has lookups for shared blocks across chunks, invalidates
// cleanly when the cached witness is itself purged, and deletes the block once the final
// owner is removed.
func TestPurgeByDocIDsPruneHistoryWitnessCacheAndInvalidation(t *testing.T) {
	ctx := context.Background()
	rootstore, err := badger.NewDatastore("", badgerds.DefaultOptions("").WithInMemory(true))
	require.NoError(t, err)
	recorder := &rootstoreRecorder{TxnStore: rootstore}
	adminInfo, err := acpDB.NewNACInfo(ctx, "", false)
	require.NoError(t, err)
	db, err := newDB(ctx, recorder, adminInfo)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, userDocIDTestSchema)
	require.NoError(t, err)
	col, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)
	concrete, ok := col.(*collection)
	require.True(t, ok)

	// Four documents all share the same "name":"Shared" field block and distinct ages.
	docs := make([]*client.Document, 4)
	for i := range docs {
		doc, err := client.NewDocFromJSON(
			ctx, fmt.Appendf(nil, `{"name":"Shared","age":%d}`, 10+i), col.Version(),
		)
		require.NoError(t, err)
		require.NoError(t, col.AddDocument(ctx, doc))
		docs[i] = doc
	}
	shared := sharedFieldBlock(t, ctx, db, docs[0].Head(), docs[1].Head())
	bs := datastore.BlockstoreFrom(db.rootstore, db.blockStoreChunkSize)

	witnesses := make(map[cid.Cid][]byte)

	// Chunk 1: purge docs[0] -> populates witnessOwners[shared] with one of docs[1..3].
	require.NoError(t, concrete.purgeChunkWithWitnesses(ctx, []client.DocID{docs[0].ID()}, true, witnesses))
	requireBlockPresent(t, ctx, bs, shared, true)
	cachedWitness, ok := witnesses[shared]
	require.True(t, ok, "shared block must be cached after chunk 1")

	// Pick one surviving doc that is NOT the cached witness for chunk 2 so the cache hits via Has.
	var nonWitnessIdx, witnessIdx int
	for i := 1; i < len(docs); i++ {
		if bytes.HasSuffix(cachedWitness, []byte(docs[i].ID().String())) {
			witnessIdx = i
		} else {
			nonWitnessIdx = i
		}
	}
	require.NotZero(t, witnessIdx)
	require.NotZero(t, nonWitnessIdx)

	recorder.reset()
	require.NoError(t, concrete.purgeChunkWithWitnesses(ctx, []client.DocID{docs[nonWitnessIdx].ID()}, true, witnesses))
	requireBlockPresent(t, ctx, bs, shared, true)
	require.Equal(t, 1, recorder.hasCount([]byte(shared.String())), "chunk 2 must verify witness via point Has")

	// Chunk 3: purge the cached witness itself -> cache invalidates and discovers the remaining doc.
	require.NoError(t, concrete.purgeChunkWithWitnesses(ctx, []client.DocID{docs[witnessIdx].ID()}, true, witnesses))
	requireBlockPresent(t, ctx, bs, shared, true)
	require.NotEqual(t, cachedWitness, witnesses[shared], "witness must update after old witness was purged")

	// Chunk 4: purge the last remaining owner -> shared block must be deleted.
	var lastIdx int
	for i := 1; i < len(docs); i++ {
		if i != witnessIdx && i != nonWitnessIdx {
			lastIdx = i
		}
	}
	require.NoError(t, concrete.purgeChunkWithWitnesses(ctx, []client.DocID{docs[lastIdx].ID()}, true, witnesses))
	requireBlockPresent(t, ctx, bs, shared, false)
}

// TestPurgeByDocIDsDoesNotHoldExclusiveCollectionLock verifies that purging a non-branchable
// collection uses CollectionRLock rather than CollectionLock, so concurrent transactions on
// the same collection (such as readers and disjoint-doc writers/merges) are not blocked.
func TestPurgeByDocIDsDoesNotHoldExclusiveCollectionLock(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, userDocIDTestSchema)
	require.NoError(t, err)
	col, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)

	docA, err := client.NewDocFromJSON(ctx, []byte(`{"name":"Alice","age":30}`), col.Version())
	require.NoError(t, err)
	docB, err := client.NewDocFromJSON(ctx, []byte(`{"name":"Bob","age":40}`), col.Version())
	require.NoError(t, err)
	require.NoError(t, col.AddDocument(ctx, docA))
	require.NoError(t, col.AddDocument(ctx, docB))

	// Hold CollectionRLock on User inside an open read transaction. An exclusive
	// CollectionLock in PurgeByDocIDs would block forever waiting for this txn to close.
	readTxn, err := db.NewTxn(true)
	require.NoError(t, err)
	defer readTxn.Discard()
	gotB, err := col.GetDocument(InitContext(ctx, readTxn), docB.ID())
	require.NoError(t, err)
	require.NotNil(t, gotB)

	done := make(chan error, 1)
	go func() {
		done <- col.PurgeByDocIDs(ctx, []client.DocID{docA.ID()}, true)
	}()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("PurgeByDocIDs blocked while another transaction held CollectionRLock")
	}

	gotA, err := col.GetDocument(ctx, docA.ID())
	require.ErrorIs(t, err, client.ErrDocumentNotFoundOrNotAuthorized)
	require.Nil(t, gotA)
}

// TestPurgeByDocIDsConcurrentMergeAndSharedBlocks stresses concurrent history pruning
// alongside concurrent MergeBatchWithTxn, AddDocument, and GetDocument calls that share
// content-addressed field blocks with the documents being purged. Under -race it verifies
// zero deadlocks, zero data races, zero dangling/lost blocks for surviving documents, and
// complete removal of purged composites.
func TestPurgeByDocIDsConcurrentMergeAndSharedBlocks(t *testing.T) {
	ctx := context.Background()
	sourceDB, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer sourceDB.Close()
	targetDB, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer targetDB.Close()

	_, err = sourceDB.AddCollection(ctx, userDocIDTestSchema)
	require.NoError(t, err)
	_, err = targetDB.AddCollection(ctx, userDocIDTestSchema)
	require.NoError(t, err)

	sourceCol, err := sourceDB.GetCollectionByName(ctx, "User")
	require.NoError(t, err)
	targetCol, err := targetDB.GetCollectionByName(ctx, "User")
	require.NoError(t, err)

	const (
		oldCount   = 60
		mergeCount = 60
		localCount = 30
	)

	oldDocIDs := make([]client.DocID, 0, oldCount)
	oldComposites := make([]cid.Cid, 0, oldCount)
	for i := range oldCount {
		doc, err := client.NewDocFromJSON(
			ctx,
			fmt.Appendf(nil, `{"name":"shared-%d","age":%d}`, i%5, i),
			targetCol.Version(),
		)
		require.NoError(t, err)
		require.NoError(t, targetCol.AddDocument(ctx, doc))
		oldDocIDs = append(oldDocIDs, doc.ID())
		oldComposites = append(oldComposites, doc.Head())
	}

	// Pre-build source documents and copy their blocks into targetDB before concurrent merge+purge.
	// Every source doc shares the exact same "name":"shared-k" field block with old docs while
	// having a distinct age (and thus a distinct DocID).
	mergeEvents := make([]event.Merge, 0, mergeCount)
	mergedHeads := make([]cid.Cid, 0, mergeCount)
	mergedDocIDs := make([]client.DocID, 0, mergeCount)
	for i := range mergeCount {
		doc, err := client.NewDocFromJSON(
			ctx,
			fmt.Appendf(nil, `{"name":"shared-%d","age":%d}`, i%5, 1000+i),
			sourceCol.Version(),
		)
		require.NoError(t, err)
		require.NoError(t, sourceCol.AddDocument(ctx, doc))
		copyDAGBlocks(t, ctx, sourceDB, targetDB, doc.Head())
		mergeEvents = append(mergeEvents, event.Merge{
			DocID:        doc.ID().String(),
			Cid:          doc.Head(),
			CollectionID: targetCol.CollectionID(),
		})
		mergedHeads = append(mergedHeads, doc.Head())
		mergedDocIDs = append(mergedDocIDs, doc.ID())
	}

	var (
		wg          sync.WaitGroup
		errMu       sync.Mutex
		errs        []error
		localDocs   = make([]*client.Document, 0, localCount)
		localDocsMu sync.Mutex
	)
	recordErr := func(err error) {
		if err != nil {
			errMu.Lock()
			errs = append(errs, err)
			errMu.Unlock()
		}
	}

	// Worker 1: purge old docs in small slices to maximize interleaving with merges and adds.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < len(oldDocIDs); i += 5 {
			end := min(i+5, len(oldDocIDs))
			recordErr(targetCol.PurgeByDocIDs(ctx, oldDocIDs[i:end], true))
		}
	}()

	// Worker 2: concurrently merge new docs sharing field blocks with purged docs.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < len(mergeEvents); i += 6 {
			end := min(i+6, len(mergeEvents))
			outcomes, err := targetDB.MergeBatchWithTxn(ctx, mergeEvents[i:end])
			recordErr(err)
			for _, o := range outcomes {
				if o != event.MergeCommitted {
					recordErr(fmt.Errorf("unexpected merge outcome: %v", o))
				}
			}
		}
	}()

	// Worker 3: concurrently add local docs sharing field blocks with purged docs.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range localCount {
			for range targetDB.txnAttempts() {
				doc, err := client.NewDocFromJSON(
					ctx,
					fmt.Appendf(nil, `{"name":"shared-%d","age":%d}`, i%5, 2000+i),
					targetCol.Version(),
				)
				if err != nil {
					recordErr(err)
					break
				}
				err = targetCol.AddDocument(ctx, doc)
				if errors.Is(err, corekv.ErrTxnConflict) {
					continue
				}
				if err != nil {
					recordErr(err)
				} else {
					localDocsMu.Lock()
					localDocs = append(localDocs, doc)
					localDocsMu.Unlock()
				}
				break
			}
		}
	}()

	// Worker 4: concurrent reads against the collection.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 40 {
			_, err := targetCol.GetDocument(ctx, oldDocIDs[i%len(oldDocIDs)])
			if err != nil && !errors.Is(err, client.ErrDocumentNotFoundOrNotAuthorized) {
				recordErr(err)
			}
		}
	}()

	wg.Wait()
	require.Empty(t, errs)

	bs := datastore.BlockstoreFrom(targetDB.rootstore, targetDB.blockStoreChunkSize)

	// Every purged old doc and its unique composite block must be gone.
	for i, docID := range oldDocIDs {
		got, err := targetCol.GetDocument(ctx, docID)
		require.ErrorIs(t, err, client.ErrDocumentNotFoundOrNotAuthorized, "purged doc %s must not exist", docID)
		require.Nil(t, got, "purged doc %s must not exist", docID)
		requireBlockPresent(t, ctx, bs, oldComposites[i], false)
	}

	// Every merged doc and every block reachable from its composite head must exist.
	for i, docID := range mergedDocIDs {
		got, err := targetCol.GetDocument(ctx, docID)
		require.NoError(t, err)
		require.NotNil(t, got, "merged doc %s must exist", docID)
		comp := loadTestBlock(t, ctx, targetDB, mergedHeads[i])
		for _, link := range comp.Links {
			requireBlockPresent(t, ctx, bs, link.Cid, true)
		}
	}

	// Every locally added doc and every block reachable from its composite head must exist.
	require.Len(t, localDocs, localCount)
	for _, doc := range localDocs {
		got, err := targetCol.GetDocument(ctx, doc.ID())
		require.NoError(t, err)
		require.NotNil(t, got, "local doc %s must exist", doc.ID())
		comp := loadTestBlock(t, ctx, targetDB, doc.Head())
		for _, link := range comp.Links {
			requireBlockPresent(t, ctx, bs, link.Cid, true)
		}
	}
}

// TestPurgeByDocIDsConcurrentUpdateRetriesCleanly verifies that if a concurrent local
// UpdateDocument modifies a document being purged, Badger SSI causes PurgeByDocIDs to
// retry on a fresh snapshot and remove all versions cleanly without leaving orphaned heads.
func TestPurgeByDocIDsConcurrentUpdateRetriesCleanly(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, userDocIDTestSchema)
	require.NoError(t, err)
	col, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)

	const count = 20
	docs := make([]*client.Document, count)
	docIDs := make([]client.DocID, count)
	for i := range count {
		doc, err := client.NewDocFromJSON(
			ctx, fmt.Appendf(nil, `{"name":"u-%d","age":%d}`, i, i), col.Version(),
		)
		require.NoError(t, err)
		require.NoError(t, col.AddDocument(ctx, doc))
		docs[i] = doc
		docIDs[i] = doc.ID()
	}

	var wg sync.WaitGroup
	var purgeErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i, doc := range docs {
			_ = doc.Set(ctx, "age", int64(1000+i))
			_ = col.UpdateDocument(ctx, doc)
		}
	}()
	go func() {
		defer wg.Done()
		purgeErr = col.PurgeByDocIDs(ctx, docIDs, true)
	}()
	wg.Wait()
	require.NoError(t, purgeErr)

	// Re-purge any doc whose update landed strictly after the first purge completed.
	require.NoError(t, col.PurgeByDocIDs(ctx, docIDs, true))

	for _, docID := range docIDs {
		got, err := col.GetDocument(ctx, docID)
		require.ErrorIs(t, err, client.ErrDocumentNotFoundOrNotAuthorized)
		require.Nil(t, got)
	}
	readTxn, err := db.NewTxn(true)
	require.NoError(t, err)
	defer readTxn.Discard()
	readCtx := InitContext(ctx, readTxn)
	hs := datastore.CtxMustGetTxn(readCtx).Headstore()
	iter, err := hs.Iterator(readCtx, corekv.IterOptions{
		Prefix:   keys.HeadstoreDocKey{}.Bytes(),
		KeysOnly: true,
	})
	require.NoError(t, err)
	hasNext, err := iter.Next()
	require.NoError(t, err)
	require.NoError(t, iter.Close())
	require.False(t, hasNext, "no headstore entries should remain after purging all docs")
}
