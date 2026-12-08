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
	"bytes"
	"context"
	"encoding/binary"
	"strings"

	badgerds "github.com/dgraph-io/badger/v4"
	"github.com/ipfs/go-cid"

	"github.com/sourcenetwork/corekv"

	acpTypes "github.com/sourcenetwork/defradb/acp/types"
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/errors"
	coreblock "github.com/sourcenetwork/defradb/internal/core/block"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/db/blockowner"
	"github.com/sourcenetwork/defradb/internal/db/id"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/utils"
)

// purgeChunkSize is the number of documents purged per transaction when no caller
// transaction is supplied. Because purgeChunk stages all reads before the first delete,
// Badger never sorts pendingWrites on iterator open, so larger chunks amortize commit
// and lock overhead. If a chunk still hits ErrTxnTooBig, purgeSlice splits it recursively.
const purgeChunkSize = 128

type unsafeDatastore interface {
	Unsafe() corekv.ReaderWriter
}

type purgePlan struct {
	deletedDocs     int64
	datastoreKeys   [][]byte
	headstoreKeys   [][]byte
	systemstoreKeys [][]byte
	blockCIDs       []cid.Cid
}

// chunkPurger holds shared per-chunk state for two-phase read-then-write purging.
type chunkPurger struct {
	c            *collection
	shortID      uint32
	pruneHistory bool
	hasEncBlocks bool
	writeCtx     context.Context
	planCtx      context.Context
	readCtx      context.Context
	rawDS        corekv.ReaderWriter
	headstore    corekv.ReaderWriter
	systemstore  corekv.ReaderWriter
	blockstore   datastore.Blockstore
	prunedOwners map[string]struct{}
	plan         purgePlan
}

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
		if err := c.purgeSlice(ctx, docIDs[i:end], pruneHistory); err != nil {
			return err
		}
	}

	return nil
}

// isTxnTooBig reports whether err is Badger's ErrTxnTooBig. The string fallback exists
// alongside errors.Is because older corekv wrappers can format ErrTxnTooBig as plain text.
func isTxnTooBig(err error) bool {
	return errors.Is(err, badgerds.ErrTxnTooBig) || strings.Contains(err.Error(), badgerds.ErrTxnTooBig.Error())
}

// purgeSlice purges docIDs in one transaction, recursively halving on ErrTxnTooBig.
func (c *collection) purgeSlice(ctx context.Context, docIDs []client.DocID, pruneHistory bool) error {
	err := c.purgeChunk(ctx, docIDs, pruneHistory)
	if err == nil {
		return nil
	}
	if isTxnTooBig(err) && len(docIDs) > 1 {
		mid := len(docIDs) / 2
		if err := c.purgeSlice(ctx, docIDs[:mid], pruneHistory); err != nil {
			return err
		}
		return c.purgeSlice(ctx, docIDs[mid:], pruneHistory)
	}
	return err
}

// purgeChunk purges docIDs within a single transaction using two phases:
// Phase 1 collects all keys and block CIDs to delete using a shared read-only snapshot,
// then Phase 2 applies all deletes without opening any iterators on the write transaction.
func (c *collection) purgeChunk(ctx context.Context, docIDs []client.DocID, pruneHistory bool) error {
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

	readTxn, err := c.db.NewTxn(true)
	if err != nil {
		return err
	}
	defer readTxn.Discard()
	readCtx := InitContext(ctx, readTxn)

	planCtx := readCtx
	if txn.explicit {
		planCtx = ctx
	}

	stores := datastore.NewMultistore(c.db.rootstore, c.db.lockSet, c.db.blockStoreChunkSize)
	rawDSStore, ok := stores.Datastore().(unsafeDatastore)
	if !ok {
		return NewErrTruncateDatastoreKey(errors.New("datastore does not expose unsafe writer"), c.def.CollectionID)
	}

	p := chunkPurger{
		c:            c,
		shortID:      shortID,
		pruneHistory: pruneHistory,
		writeCtx:     ctx,
		planCtx:      planCtx,
		readCtx:      readCtx,
		rawDS:        rawDSStore.Unsafe(),
		headstore:    stores.Headstore(),
		systemstore:  stores.Systemstore(),
		blockstore:   stores.Blockstore(),
		plan: purgePlan{
			datastoreKeys:   make([][]byte, 0, len(docIDs)*16),
			headstoreKeys:   make([][]byte, 0, len(docIDs)*4),
			systemstoreKeys: make([][]byte, 0, len(docIDs)*6),
		},
	}
	if pruneHistory {
		p.prunedOwners = make(map[string]struct{})
		p.plan.blockCIDs = make([]cid.Cid, 0, len(docIDs)*4)
		p.hasEncBlocks, err = datastore.HasEncryptionBlocks(readCtx, c.db.rootstore)
		if err != nil {
			return err
		}
	}

	// Phase 1: read-only planning — zero writes to txn while scanning.
	seenDocs := make(map[uint64]struct{}, len(docIDs))
	for _, docID := range docIDs {
		if err := p.planOneDoc(docID, seenDocs); err != nil {
			return err
		}
	}

	// Phase 2: write-only execution — zero iterators opened after the first delete.
	return p.applyAndCommit(txn)
}

func (p *chunkPurger) applyAndCommit(txn *Txn) error {
	if p.plan.deletedDocs > 0 {
		deleted := p.plan.deletedDocs
		txn.OnSuccess(func() { p.c.db.stats.deleted.Add(deleted) })
	}

	for _, k := range p.plan.datastoreKeys {
		if err := p.rawDS.Delete(p.writeCtx, k); err != nil {
			return NewErrTruncateDatastoreKey(err, string(k))
		}
	}
	for _, k := range p.plan.systemstoreKeys {
		if err := p.systemstore.Delete(p.writeCtx, k); err != nil && !errors.Is(err, corekv.ErrNotFound) {
			return err
		}
	}
	for _, blockCID := range p.plan.blockCIDs {
		if err := p.blockstore.DeleteBlock(p.writeCtx, blockCID); err != nil {
			return NewErrTruncateDeleteBlocks(err, blockCID.String())
		}
	}
	for _, k := range p.plan.headstoreKeys {
		if err := p.headstore.Delete(p.writeCtx, k); err != nil {
			return NewErrTruncateHeadstoreKey(err, string(k))
		}
	}

	return txn.Commit()
}

func (p *chunkPurger) planOneDoc(docID client.DocID, seenDocs map[uint64]struct{}) error {
	docIDStr := docID.String()
	docShortID, found, err := id.GetDocShortIDFromStore(p.planCtx, p.systemstore, p.shortID, docIDStr)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	if _, dup := seenDocs[docShortID]; dup {
		return nil
	}
	seenDocs[docShortID] = struct{}{}
	p.plan.deletedDocs++

	if err := p.planIndexedDocWithID(docShortID); err != nil {
		return err
	}

	p.plan.datastoreKeys = append(p.plan.datastoreKeys, keys.PrimaryDataStoreKey{
		CollectionShortID: p.shortID,
		DocShortID:        docShortID,
	}.Bytes())
	for _, itype := range []keys.InstanceType{keys.ValueKey, keys.PriorityKey, keys.DeletedKey} {
		prefix := append(keys.DataStoreKey{
			CollectionShortID: p.shortID,
			InstanceType:      itype,
			DocShortID:        docShortID,
		}.Bytes(), '/')
		if err := collectKeysWithPrefix(p.planCtx, p.rawDS, prefix, &p.plan.datastoreKeys); err != nil {
			return err
		}
	}

	if err := p.planDocHeadstoreAndBlocks(docIDStr, docShortID); err != nil {
		return err
	}

	p.plan.systemstoreKeys = append(p.plan.systemstoreKeys, keys.NewDocShortIDToDocIDKey(docShortID).Bytes())
	return id.CollectDocRefMappingKeysForSorted(p.planCtx, p.systemstore, []uint64{docShortID}, &p.plan.systemstoreKeys)
}

func collectKeysWithPrefix(ctx context.Context, store corekv.Reader, prefix []byte, out *[][]byte) error {
	iter, err := store.Iterator(ctx, corekv.IterOptions{Prefix: prefix, KeysOnly: true})
	if err != nil {
		return NewErrCreateTruncateIterator(err)
	}
	for {
		hasNext, err := iter.Next()
		if err != nil {
			return errors.Join(err, iter.Close())
		}
		if !hasNext {
			break
		}
		*out = append(*out, bytes.Clone(iter.Key()))
	}
	return iter.Close()
}

func (p *chunkPurger) planIndexedDocWithID(docShortID uint64) error {
	if len(p.c.indexes) == 0 {
		return nil
	}
	primaryKey := keys.PrimaryDataStoreKey{
		CollectionShortID: p.shortID,
		DocShortID:        docShortID,
	}
	indexedFields := p.c.Version().CollectIndexedFields()
	doc, err := p.c.getInternal(p.writeCtx, primaryKey, indexedFields, false)
	if err != nil {
		return err
	}
	if doc == nil {
		return nil
	}

	fieldValues := make(map[string]client.NormalValue, len(indexedFields))
	for _, fd := range indexedFields {
		val, err := doc.TryGetValue(fd.Name)
		if err != nil {
			return err
		}
		if val != nil {
			fieldValues[fd.Name] = val.NormalValue()
		}
	}

	for _, idx := range p.c.indexes {
		pIdx, ok := idx.(purgeableIndex)
		if !ok {
			if err := idx.Delete(p.writeCtx, doc); err != nil {
				return NewErrDeleteIndexedDoc(err, idx.Description().Name)
			}
			continue
		}
		if err := pIdx.collectPurgeKeys(p.shortID, docShortID, fieldValues, &p.plan.datastoreKeys); err != nil {
			return NewErrDeleteIndexedDoc(err, idx.Description().Name)
		}
	}
	return nil
}

func (p *chunkPurger) planDocHeadstoreAndBlocks(docIDStr string, docShortID uint64) error {
	prefix := append(keys.HeadstoreDocKey{DocShortID: docShortID}.Bytes(), '/')
	iter, err := p.headstore.Iterator(p.planCtx, corekv.IterOptions{
		Prefix:   prefix,
		KeysOnly: !p.pruneHistory,
	})
	if err != nil {
		return NewErrCreateTruncateIterator(err)
	}

	var headKeys []keys.HeadstoreDocKey
	writtenOnce := true
	for {
		hasNext, err := iter.Next()
		if err != nil {
			return errors.Join(err, iter.Close())
		}
		if !hasNext {
			break
		}
		k := iter.Key()
		p.plan.headstoreKeys = append(p.plan.headstoreKeys, bytes.Clone(k))
		if p.pruneHistory {
			hk, err := keys.NewHeadstoreDocKey(string(k))
			if err != nil {
				return errors.Join(err, iter.Close())
			}
			if writtenOnce {
				val, err := iter.Value()
				if err != nil {
					return errors.Join(err, iter.Close())
				}
				height, n := binary.Uvarint(val)
				writtenOnce = n > 0 && height == 1
			}
			headKeys = append(headKeys, hk)
		}
	}
	if err := iter.Close(); err != nil {
		return err
	}
	if !p.pruneHistory || len(headKeys) == 0 {
		return nil
	}

	skipWalk := false
	var prefetchedCID cid.Cid
	var prefetchedLinks *coreblock.BlockLinks
	if !p.hasEncBlocks && writtenOnce {
		skipWalk, prefetchedCID, prefetchedLinks, err = checkFastDeleteBlocksWithStore(
			p.readCtx, p.blockstore, headKeys,
		)
		if err != nil {
			return NewErrTruncateDeleteBlocks(err, prefetchedCID.String())
		}
	}

	visited := make(map[cid.Cid]struct{}, len(headKeys))
	for _, key := range headKeys {
		var pre *coreblock.BlockLinks
		if !skipWalk && prefetchedLinks != nil && key.Cid.Equals(prefetchedCID) {
			pre = prefetchedLinks
		}
		if err := p.planDeleteBlocks(docIDStr, key.Cid, visited, skipWalk, pre); err != nil {
			return NewErrTruncateDeleteBlocks(err, key.Cid.String())
		}
	}
	return nil
}

func (p *chunkPurger) planDeleteBlocks(
	docID string,
	currentCid cid.Cid,
	visited map[cid.Cid]struct{},
	skipWalk bool,
	prefetched *coreblock.BlockLinks,
) error {
	if _, seen := visited[currentCid]; seen {
		return nil
	}
	visited[currentCid] = struct{}{}

	planBlock := func(blockCID cid.Cid) error {
		if !blockCID.Defined() {
			return nil
		}
		if docID != "" {
			ownerKey := keys.NewBlockCIDToDocIDKey(blockCID.String(), docID).Bytes()
			p.plan.systemstoreKeys = append(p.plan.systemstoreKeys, ownerKey)
			p.prunedOwners[string(ownerKey)] = struct{}{}

			hasOwners, err := blockowner.HasOwnersExcept(p.readCtx, p.systemstore, blockCID, p.prunedOwners)
			if err != nil {
				return err
			}
			if hasOwners {
				return nil
			}
		}
		p.plan.blockCIDs = append(p.plan.blockCIDs, blockCID)
		return nil
	}

	if skipWalk {
		return planBlock(currentCid)
	}

	type walkBlock struct {
		id    cid.Cid
		links *coreblock.BlockLinks
	}

	var rootLinks coreblock.BlockLinks
	if prefetched != nil {
		rootLinks = *prefetched
	} else {
		var isFound bool
		var err error
		rootLinks, isFound, err = getBlockLinks(p.readCtx, p.blockstore, currentCid)
		if err != nil {
			return err
		}
		if !isFound {
			if docID != "" {
				ownerKey := keys.NewBlockCIDToDocIDKey(currentCid.String(), docID).Bytes()
				p.plan.systemstoreKeys = append(p.plan.systemstoreKeys, ownerKey)
				p.prunedOwners[string(ownerKey)] = struct{}{}
			}
			return nil
		}
	}

	queue := []*walkBlock{{id: currentCid, links: &rootLinks}}
	for i := 0; i < len(queue); i++ {
		cur := queue[i]
		if cur.links == nil {
			links, isFound, err := getBlockLinks(p.readCtx, p.blockstore, cur.id)
			if err != nil {
				return err
			}
			if !isFound {
				if docID != "" {
					ownerKey := keys.NewBlockCIDToDocIDKey(cur.id.String(), docID).Bytes()
					p.plan.systemstoreKeys = append(p.plan.systemstoreKeys, ownerKey)
					p.prunedOwners[string(ownerKey)] = struct{}{}
				}
				continue
			}
			cur.links = &links
		}

		if cur.links.Encryption.Defined() {
			if err := planBlock(cur.links.Encryption); err != nil {
				return err
			}
		}
		if cur.links.Signature.Defined() {
			if err := planBlock(cur.links.Signature); err != nil {
				return err
			}
		}
		if err := planBlock(cur.id); err != nil {
			return err
		}
		if !cur.links.IsField {
			for _, link := range cur.links.AllLinks() {
				if _, ok := visited[link]; ok {
					continue
				}
				visited[link] = struct{}{}
				queue = append(queue, &walkBlock{id: link})
			}
		}
	}
	return nil
}
