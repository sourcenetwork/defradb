// Copyright 2025 Democratized Data Foundation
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

	"github.com/sourcenetwork/corekv"

	acpTypes "github.com/sourcenetwork/defradb/acp/types"
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/errors"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/db/id"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/utils"
)

// purgeChunkSize is the number of documents purged per transaction when no caller
// transaction is supplied. It keeps each commit well under the store's per-transaction
// size limit. Badger re-sorts the transaction's pending writes on every iterator open,
// and each document opens several, so a bigger chunk sorts a bigger set more times.
const purgeChunkSize = 8

// PurgeByDocIDs permanently removes all state for the given documents from this node:
// datastore values, headstore entries, and, when pruneHistory is true, every blockstore
// block reachable from each document's head CIDs. Unlike DeleteDocument, this is a hard,
// irreversible removal rather than a soft-delete CRDT operation.
//
// Without a caller-provided transaction the documents are purged in chunks, each committed
// in its own transaction, so no single transaction exceeds the store's size limit. The
// collection lock is therefore held per chunk, and other transactions on the collection can
// proceed between chunks. With a caller-provided transaction the whole purge runs inside it,
// so a set too large for one transaction must be purged without a caller transaction.
func (c *collection) PurgeByDocIDs(
	ctx context.Context,
	docIDs []client.DocID,
	pruneHistory bool,
	opts ...options.Enumerable[options.TruncateCollectionOptions],
) error {
	ctx, _, hasCallerTxn := getTxnAndSetCtxForCollection(ctx, c)

	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)

	if err := c.db.checkNodeAccess(ctx, opt.Identity, acpTypes.NodeTruncateCollectionPerm); err != nil {
		return err
	}

	if hasCallerTxn {
		return c.purgeChunk(ctx, docIDs, pruneHistory)
	}

	for i := 0; i < len(docIDs); i += purgeChunkSize {
		end := min(i+purgeChunkSize, len(docIDs))
		if err := c.purgeChunk(ctx, docIDs[i:end], pruneHistory); err != nil {
			return err
		}
	}

	return nil
}

// purgeChunk purges the given documents within a single transaction. When the context
// already carries a transaction it is reused and committing it is left to the owner.
func (c *collection) purgeChunk(
	ctx context.Context,
	docIDs []client.DocID,
	pruneHistory bool,
) error {
	ctx, txn, err := ensureContextTxn(ctx, c.db, false)
	if err != nil {
		return err
	}
	defer txn.Discard()

	shortID, err := id.GetCollectionShortID(ctx, c.def.CollectionID)
	if err != nil {
		return err
	}

	c.db.lockSet.CollectionLock(txn, shortID)

	// Tracks owner edges this chunk deletes but has not yet committed. deleteBlocks checks
	// ownership against a read-only snapshot that cannot see those uncommitted deletions, and a
	// block may be owned by several documents in the chunk, so the set is chunk-wide.
	var prunedOwners map[string]struct{}
	var hasEncBlocks bool
	if pruneHistory {
		prunedOwners = make(map[string]struct{})
		readTxn, err := c.db.NewTxn(true)
		if err != nil {
			return err
		}
		hasEncBlocks, err = datastore.HasEncryptionBlocks(InitContext(ctx, readTxn), c.db.rootstore)
		readTxn.Discard()
		if err != nil {
			return err
		}
	}

	var deleted int64
	txn.OnSuccess(func() { c.db.stats.deleted.Add(deleted) })

	for _, docID := range docIDs {
		found, err := c.purgeOneDoc(ctx, shortID, docID, pruneHistory, hasEncBlocks, prunedOwners)
		if err != nil {
			return err
		}
		if found {
			deleted++
		}
	}

	return txn.Commit()
}

// purgeOneDoc reports whether the document existed.
func (c *collection) purgeOneDoc(
	ctx context.Context,
	shortID uint32,
	docID client.DocID,
	pruneHistory bool,
	hasEncBlocks bool,
	prunedOwners map[string]struct{},
) (bool, error) {
	docShortID, found, err := id.GetDocShortID(ctx, shortID, docID.String())
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}

	// Index entries are keyed by the document's field values, so they must be deleted before
	// the datastore prefixes holding those values are removed.
	if len(c.indexes) > 0 {
		if err := c.deleteIndexedDocWithID(ctx, docID); err != nil {
			return false, err
		}
	}

	// InstanceType sits between CollectionShortID and DocShortID in the encoded key, so we
	// must include it in the prefix; a key without InstanceType matches nothing.
	for _, itype := range []keys.InstanceType{keys.ValueKey, keys.PriorityKey, keys.DeletedKey} {
		prefix := keys.DataStoreKey{
			CollectionShortID: shortID,
			InstanceType:      itype,
			DocShortID:        docShortID,
		}
		if err := c.hardDeleteDatastorePrefix(ctx, prefix); err != nil {
			return false, err
		}
	}

	stores := datastore.NewMultistore(c.db.rootstore, c.db.lockSet, c.db.blockStoreChunkSize)

	// The primary key is not a DataStoreKey, so the prefix deletes above do not reach it. Left
	// behind it is a document marker with no document, which anything iterating the primary
	// prefix then cannot resolve.
	primaryKey := keys.PrimaryDataStoreKey{CollectionShortID: shortID, DocShortID: docShortID}
	if err := stores.Datastore().Delete(ctx, primaryKey); err != nil {
		return false, err
	}

	systemstore := stores.Systemstore()
	if pruneHistory {
		if err := c.hardDeleteDocumentBlocks(ctx, systemstore, docShortID, hasEncBlocks, prunedOwners); err != nil {
			return false, err
		}
	} else {
		if err := c.hardDeleteHeadstoreForDoc(ctx, docShortID); err != nil {
			return false, err
		}
	}

	if err := id.DeleteDocIDMappings(ctx, systemstore, docShortID); err != nil {
		return false, err
	}
	return true, nil
}

// hardDeleteHeadstoreForDoc deletes all headstore entries for the given document
// without deleting the referenced blocks.
func (c *collection) hardDeleteHeadstoreForDoc(ctx context.Context, docShortID uint64) error {
	headstore := datastore.NewMultistore(c.db.rootstore, c.db.lockSet, c.db.blockStoreChunkSize).Headstore()

	hasMore := true
	keysToDelete := make([][]byte, 0)
	for hasMore {
		prefix := keys.HeadstoreDocKey{DocShortID: docShortID}

		iter, err := headstore.Iterator(ctx, corekv.IterOptions{
			Prefix:   prefix.Bytes(),
			KeysOnly: true,
		})
		if err != nil {
			return NewErrCreateTruncateIterator(err)
		}

		keysToDelete = keysToDelete[:0]

		for range hardDeleteChunkSize {
			hasNext, err := iter.Next()
			if err != nil {
				return errors.Join(err, iter.Close())
			}
			if !hasNext {
				hasMore = false
				break
			}
			rawKey := iter.Key()
			keyCopy := make([]byte, len(rawKey))
			copy(keyCopy, rawKey)
			keysToDelete = append(keysToDelete, keyCopy)
		}

		if err := iter.Close(); err != nil {
			return err
		}

		for _, key := range keysToDelete {
			if err := headstore.Delete(ctx, key); err != nil {
				return NewErrTruncateHeadstoreKey(err, string(key))
			}
		}
	}

	return nil
}
