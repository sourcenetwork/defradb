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
	"cmp"
	"context"
	"encoding/binary"
	"math"
	"slices"
	"strconv"
	"strings"

	badgerds "github.com/dgraph-io/badger/v4"
	"github.com/fxamacker/cbor/v2"
	"github.com/ipfs/go-cid"

	"github.com/sourcenetwork/corekv"

	acpTypes "github.com/sourcenetwork/defradb/acp/types"
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/errors"
	"github.com/sourcenetwork/defradb/internal/core"
	coreblock "github.com/sourcenetwork/defradb/internal/core/block"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/db/base"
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

// maxWitnessCacheEntries bounds the per-PurgeByDocIDs cache of surviving block-owner
// witness keys so large multi-chunk purges stay bounded in memory.
const maxWitnessCacheEntries = 65536

type unsafeDatastore interface {
	Unsafe() corekv.ReaderWriter
}

type purgePlan struct {
	deletedDocs           int64
	datastoreKeys         [][]byte
	headstoreKeys         [][]byte
	systemstoreKeys       [][]byte
	compositeBlockCIDs    []cid.Cid
	nonCompositeBlockCIDs []blockowner.SortedBlock
}

// resolvedPurgeDoc is one existing, deduplicated document in a purge chunk.
type resolvedPurgeDoc struct {
	docIDStr   string
	docShortID uint64
	isDeleted  bool
}

// chunkPurger holds shared per-chunk state for two-phase read-then-write purging.
type chunkPurger struct {
	c             *collection
	shortID       uint32
	pruneHistory  bool
	hasEncBlocks  bool
	writeCtx      context.Context
	planCtx       context.Context
	readCtx       context.Context
	rawDS         corekv.ReaderWriter
	headstore     corekv.ReaderWriter
	systemstore   corekv.ReaderWriter
	blockstore    datastore.Blockstore
	prunedOwners  map[string]struct{}
	witnessOwners map[cid.Cid][]byte
	nonComposites map[cid.Cid]string
	plan          purgePlan
}

// prefixCursor steps monotonically through sorted keys or prefixes on one corekv.Iterator.
type prefixCursor struct {
	iter corekv.Iterator
	key  []byte
	ok   bool
}

func newPrefixCursor(ctx context.Context, store corekv.Reader, opts corekv.IterOptions) (*prefixCursor, error) {
	iter, err := store.Iterator(ctx, opts)
	if err != nil {
		return nil, NewErrCreateTruncateIterator(err)
	}
	cur := &prefixCursor{iter: iter}
	if err := cur.next(); err != nil {
		return nil, errors.Join(err, iter.Close())
	}
	return cur, nil
}

func (c *prefixCursor) next() error {
	var err error
	c.ok, err = c.iter.Next()
	if err != nil {
		return err
	}
	if c.ok {
		c.key = c.iter.Key()
	}
	return nil
}

func (c *prefixCursor) seekTo(target []byte) error {
	if !c.ok || bytes.Compare(c.key, target) >= 0 {
		return nil
	}
	var err error
	c.ok, err = c.iter.Seek(target)
	if err != nil {
		return err
	}
	if c.ok {
		c.key = c.iter.Key()
	}
	return nil
}

func (c *prefixCursor) forEachWithPrefix(prefix []byte, fn func(key []byte) error) error {
	if err := c.seekTo(prefix); err != nil {
		return err
	}
	for c.ok && bytes.HasPrefix(c.key, prefix) {
		if err := fn(c.key); err != nil {
			return err
		}
		if err := c.next(); err != nil {
			return err
		}
	}
	return nil
}

func (c *prefixCursor) close() error {
	return c.iter.Close()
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

	var witnessOwners map[cid.Cid][]byte
	if pruneHistory {
		witnessOwners = make(map[cid.Cid][]byte)
	}

	if hasCallerTxn {
		return c.purgeChunkWithWitnesses(ctx, docIDs, pruneHistory, witnessOwners)
	}

	for i := 0; i < len(docIDs); i += purgeChunkSize {
		end := min(i+purgeChunkSize, len(docIDs))
		if err := c.purgeSlice(ctx, docIDs[i:end], pruneHistory, witnessOwners); err != nil {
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

// purgeSlice purges docIDs in one transaction, retrying on transient transaction conflicts
// and recursively halving on ErrTxnTooBig or exhausted conflicts.
func (c *collection) purgeSlice(
	ctx context.Context,
	docIDs []client.DocID,
	pruneHistory bool,
	witnessOwners map[cid.Cid][]byte,
) error {
	var err error
	for attempt := 0; attempt < c.db.txnAttempts(); attempt++ {
		err = c.purgeChunkWithWitnesses(ctx, docIDs, pruneHistory, witnessOwners)
		if err == nil {
			return nil
		}
		if errors.Is(err, corekv.ErrTxnConflict) {
			c.db.stats.txnConflicts.Add(1)
			continue
		}
		break
	}
	if err != nil && (isTxnTooBig(err) || errors.Is(err, corekv.ErrTxnConflict)) && len(docIDs) > 1 {
		mid := len(docIDs) / 2
		if err := c.purgeSlice(ctx, docIDs[:mid], pruneHistory, witnessOwners); err != nil {
			return err
		}
		return c.purgeSlice(ctx, docIDs[mid:], pruneHistory, witnessOwners)
	}
	return err
}

func (c *collection) lockPurgeDocIDs(docIDs []client.DocID) func() {
	if len(docIDs) == 0 {
		return func() {}
	}
	docKeys := make([]string, len(docIDs))
	for i, d := range docIDs {
		docKeys[i] = d.String()
	}
	slices.Sort(docKeys)
	docKeys = slices.Compact(docKeys)
	for _, k := range docKeys {
		c.db.docMergeQueue.addNoSem(k)
	}
	return func() {
		for _, k := range docKeys {
			c.db.docMergeQueue.doneNoSem(k)
		}
	}
}

// purgeChunk purges docIDs within a single transaction using two phases:
// Phase 1 collects all keys and block CIDs to delete using sorted range-bounded iterators
// over a shared read snapshot, then Phase 2 applies pure writes with zero iterators opened.
func (c *collection) purgeChunk(ctx context.Context, docIDs []client.DocID, pruneHistory bool) error {
	return c.purgeChunkWithWitnesses(ctx, docIDs, pruneHistory, nil)
}

func (c *collection) purgeChunkWithWitnesses(
	ctx context.Context,
	docIDs []client.DocID,
	pruneHistory bool,
	witnessOwners map[cid.Cid][]byte,
) error {
	_, hasCallerTxn := datastore.CtxTryGetTxn(ctx)
	useCollectionLock := hasCallerTxn || c.def.IsBranchable
	if !useCollectionLock {
		unlockDocs := c.lockPurgeDocIDs(docIDs)
		defer unlockDocs()
	}

	ctx, txn, err := ensureContextTxn(ctx, c.db, false)
	if err != nil {
		return err
	}
	defer txn.Discard()

	shortID, err := id.GetCollectionShortID(ctx, c.def.CollectionID)
	if err != nil {
		return err
	}

	if useCollectionLock {
		c.db.lockSet.CollectionLock(txn, shortID)
	} else {
		c.db.lockSet.CollectionRLock(txn, shortID)
	}

	var ownerAddSnap uint64
	if pruneHistory && !useCollectionLock {
		ownerAddSnap = c.db.blockOwnerLocks.ownerAddSeq.Load()
	}

	readTxn, err := c.db.NewTxn(true)
	if err != nil {
		return err
	}
	defer readTxn.Discard()
	readCtx := InitContext(ctx, readTxn)

	planCtx := readCtx
	if txn.explicit || !useCollectionLock {
		planCtx = ctx
	}

	stores := datastore.NewMultistore(c.db.rootstore, c.db.lockSet, c.db.blockStoreChunkSize)
	rawDSStore, ok := stores.Datastore().(unsafeDatastore)
	if !ok {
		return NewErrTruncateDatastoreKey(errors.New("datastore does not expose unsafe writer"), c.def.CollectionID)
	}

	p := chunkPurger{
		c:             c,
		shortID:       shortID,
		pruneHistory:  pruneHistory,
		writeCtx:      ctx,
		planCtx:       planCtx,
		readCtx:       readCtx,
		rawDS:         rawDSStore.Unsafe(),
		headstore:     stores.Headstore(),
		systemstore:   stores.Systemstore(),
		blockstore:    stores.Blockstore(),
		witnessOwners: witnessOwners,
	}

	docs, err := p.resolveSortedDocs(docIDs)
	if err != nil {
		return err
	}
	if len(docs) == 0 {
		return txn.Commit()
	}

	p.plan = purgePlan{
		deletedDocs:     int64(len(docs)),
		datastoreKeys:   make([][]byte, 0, len(docs)*16),
		headstoreKeys:   make([][]byte, 0, len(docs)*4),
		systemstoreKeys: make([][]byte, 0, len(docs)*6),
	}
	if pruneHistory {
		p.prunedOwners = make(map[string]struct{})
		p.nonComposites = make(map[cid.Cid]string, len(docs)*4)
		p.plan.compositeBlockCIDs = make([]cid.Cid, 0, len(docs))
		p.plan.nonCompositeBlockCIDs = make([]blockowner.SortedBlock, 0, len(docs)*3)
		p.hasEncBlocks, err = datastore.HasEncryptionBlocks(readCtx, c.db.rootstore)
		if err != nil {
			return err
		}
	}

	hasDeleted, err := p.scanPrimaryKeys(docs)
	if err != nil {
		return err
	}
	if err := p.scanValueAndIndexKeys(docs); err != nil {
		return err
	}
	if err := p.scanDatastorePrefix(keys.PriorityKey, docs, false); err != nil {
		return err
	}
	if hasDeleted {
		if err := p.scanDatastorePrefix(keys.DeletedKey, docs, true); err != nil {
			return err
		}
	}
	if err := p.planHeadstoreAndBlocks(docs); err != nil {
		return err
	}

	docShortIDs := make([]uint64, len(docs))
	for i, d := range docs {
		docShortIDs[i] = d.docShortID
		p.plan.systemstoreKeys = append(p.plan.systemstoreKeys, keys.NewDocShortIDToDocIDKey(d.docShortID).Bytes())
	}
	if err := id.CollectDocRefMappingKeysForSorted(
		p.planCtx, p.systemstore, docShortIDs, &p.plan.systemstoreKeys,
	); err != nil {
		return err
	}

	return p.applyAndCommit(txn, useCollectionLock, ownerAddSnap)
}

func (p *chunkPurger) applyAndCommit(txn *Txn, useCollectionLock bool, ownerAddSnap uint64) error {
	deleted := p.plan.deletedDocs
	txn.OnSuccess(func() { p.c.db.stats.deleted.Add(deleted) })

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
	for _, blockCID := range p.plan.compositeBlockCIDs {
		if err := p.blockstore.DeleteBlock(p.writeCtx, blockCID); err != nil {
			return NewErrTruncateDeleteBlocks(err, blockCID.String())
		}
	}
	for _, k := range p.plan.headstoreKeys {
		if err := p.headstore.Delete(p.writeCtx, k); err != nil {
			return NewErrTruncateHeadstoreKey(err, string(k))
		}
	}

	if p.pruneHistory && len(p.plan.nonCompositeBlockCIDs) > 0 {
		if !useCollectionLock {
			return p.commitNonCompositeBlockDeletes(txn, ownerAddSnap)
		}
		for _, b := range p.plan.nonCompositeBlockCIDs {
			if err := p.blockstore.DeleteBlock(p.writeCtx, b.CID); err != nil {
				return NewErrTruncateDeleteBlocks(err, b.CIDStr)
			}
		}
	}

	return txn.Commit()
}

func (p *chunkPurger) commitNonCompositeBlockDeletes(txn *Txn, ownerAddSnap uint64) error {
	locks := p.c.db.blockOwnerLocks
	locks.mu.Lock()
	defer locks.mu.Unlock()

	candidates := make([]blockowner.SortedBlock, 0, len(p.plan.nonCompositeBlockCIDs))
	for _, b := range p.plan.nonCompositeBlockCIDs {
		if locks.inFlight[b.CID] == 0 {
			candidates = append(candidates, b)
		}
	}

	var liveWitnesses map[cid.Cid][]byte
	if len(candidates) > 0 && locks.ownerAddSeq.Load() != ownerAddSnap {
		verifyTxn, err := p.c.db.NewTxn(true)
		if err != nil {
			return err
		}
		verifyCtx := InitContext(p.writeCtx, verifyTxn)
		liveWitnesses, err = blockowner.FindOwnersExceptSorted(verifyCtx, p.systemstore, candidates, p.prunedOwners)
		verifyTxn.Discard()
		if err != nil {
			return NewErrTruncateDeleteBlocks(err, candidates[0].CIDStr)
		}
	}

	for _, b := range candidates {
		if witnessKey, hasOwner := liveWitnesses[b.CID]; hasOwner {
			if p.witnessOwners != nil && len(p.witnessOwners) < maxWitnessCacheEntries {
				p.witnessOwners[b.CID] = witnessKey
			}
			continue
		}
		if err := p.blockstore.DeleteBlock(p.writeCtx, b.CID); err != nil {
			return NewErrTruncateDeleteBlocks(err, b.CIDStr)
		}
	}

	return txn.Commit()
}

func (p *chunkPurger) resolveSortedDocs(docIDs []client.DocID) ([]resolvedPurgeDoc, error) {
	seen := make(map[uint64]struct{}, len(docIDs))
	docs := make([]resolvedPurgeDoc, 0, len(docIDs))
	for _, docID := range docIDs {
		docIDStr := docID.String()
		docShortID, found, err := id.GetDocShortIDFromStore(p.planCtx, p.systemstore, p.shortID, docIDStr)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		if _, dup := seen[docShortID]; dup {
			continue
		}
		seen[docShortID] = struct{}{}
		docs = append(docs, resolvedPurgeDoc{
			docIDStr:   docIDStr,
			docShortID: docShortID,
		})
	}
	slices.SortFunc(docs, func(a, b resolvedPurgeDoc) int {
		return cmp.Compare(a.docShortID, b.docShortID)
	})
	return docs, nil
}

func (p *chunkPurger) scanPrimaryKeys(docs []resolvedPurgeDoc) (bool, error) {
	start := keys.PrimaryDataStoreKey{CollectionShortID: p.shortID, DocShortID: docs[0].docShortID}.Bytes()
	var end []byte
	if last := docs[len(docs)-1].docShortID; last < math.MaxUint64 {
		end = keys.PrimaryDataStoreKey{CollectionShortID: p.shortID, DocShortID: last + 1}.Bytes()
	} else {
		end = append(keys.PrimaryDataStoreKey{CollectionShortID: p.shortID, DocShortID: last}.Bytes(), 0x00)
	}

	cur, err := newPrefixCursor(p.planCtx, p.rawDS, corekv.IterOptions{Start: start, End: end})
	if err != nil {
		return false, err
	}

	hasDeleted := false
	for i := range docs {
		pkBytes := keys.PrimaryDataStoreKey{CollectionShortID: p.shortID, DocShortID: docs[i].docShortID}.Bytes()
		p.plan.datastoreKeys = append(p.plan.datastoreKeys, pkBytes)

		if err := cur.seekTo(pkBytes); err != nil {
			return false, errors.Join(err, cur.close())
		}
		if cur.ok && bytes.Equal(cur.key, pkBytes) {
			val, err := cur.iter.Value()
			if err != nil {
				return false, errors.Join(err, cur.close())
			}
			if bytes.Equal(val, []byte{base.DeletedObjectMarker}) {
				docs[i].isDeleted = true
				hasDeleted = true
			}
			if err := cur.next(); err != nil {
				return false, errors.Join(err, cur.close())
			}
		}
	}
	return hasDeleted, cur.close()
}

func (p *chunkPurger) buildIndexedFieldMap() (map[string]client.CollectionFieldDescription, bool, error) {
	if len(p.c.indexes) == 0 {
		return nil, false, nil
	}
	byShortID := make(map[string]client.CollectionFieldDescription, len(p.c.indexes))
	seen := make(map[string]struct{}, len(p.c.indexes))
	for _, idx := range p.c.indexes {
		if _, ok := idx.(purgeableIndex); !ok {
			return nil, true, nil
		}
		for _, idxField := range idx.Description().Fields {
			if _, ok := seen[idxField.Name]; ok {
				continue
			}
			seen[idxField.Name] = struct{}{}
			fd, found := p.c.Version().GetFieldByName(idxField.Name)
			// Fall back to getInternal for objects, blobs, and JSON (core.NormalizeFieldValue
			// returns plain Go scalars for top-level JSON scalars rather than client.JSON).
			if !found || fd.FieldID == "" || fd.Kind.IsObject() ||
				fd.Kind == client.FieldKind_BLOB || fd.Kind == client.FieldKind_NILLABLE_BLOB ||
				fd.Kind == client.FieldKind_JSON || fd.Kind == client.FieldKind_NILLABLE_JSON {
				return nil, true, nil
			}
			fShortID, err := id.GetShortFieldID(p.writeCtx, p.shortID, fd.FieldID)
			if err != nil {
				return nil, false, err
			}
			if fShortID == 0 {
				return nil, true, nil
			}
			byShortID[strconv.FormatUint(uint64(fShortID), 10)] = fd
		}
	}
	return byShortID, false, nil
}

func decodeIndexedFieldValue(fd client.CollectionFieldDescription, raw []byte) (client.NormalValue, error) {
	if len(raw) == 0 || bytes.Equal(raw, client.CborNil) {
		return client.NewNormalNil(fd.Kind)
	}
	var rawVal any
	if err := cbor.Unmarshal(raw, &rawVal); err != nil {
		return nil, err
	}
	norm, err := core.NormalizeFieldValue(fd, rawVal)
	if err != nil {
		return nil, err
	}
	if norm == nil {
		return client.NewNormalNil(fd.Kind)
	}
	return client.NewNormalValue(norm)
}

func (p *chunkPurger) datastoreRangeBounds(itype keys.InstanceType, docs []resolvedPurgeDoc) ([]byte, []byte) {
	start := append(keys.DataStoreKey{
		CollectionShortID: p.shortID,
		InstanceType:      itype,
		DocShortID:        docs[0].docShortID,
	}.Bytes(), '/')
	if last := docs[len(docs)-1].docShortID; last < math.MaxUint64 {
		end := keys.DataStoreKey{
			CollectionShortID: p.shortID,
			InstanceType:      itype,
			DocShortID:        last + 1,
		}.Bytes()
		return start, end
	}
	end := keys.DataStoreKey{CollectionShortID: p.shortID, InstanceType: itype}.PrefixEnd().Bytes()
	return start, end
}

func (p *chunkPurger) scanValueAndIndexKeys(docs []resolvedPurgeDoc) error {
	indexedByShortID, forceSlowIndex, err := p.buildIndexedFieldMap()
	if err != nil {
		return err
	}
	hasIndexes := len(p.c.indexes) > 0
	needValues := hasIndexes && !forceSlowIndex

	start, end := p.datastoreRangeBounds(keys.ValueKey, docs)
	cur, err := newPrefixCursor(p.planCtx, p.rawDS, corekv.IterOptions{
		Start:    start,
		End:      end,
		KeysOnly: !needValues,
	})
	if err != nil {
		return err
	}

	currentVersionBytes := []byte(p.c.Version().VersionID)
	indexedVals := make(map[string]client.NormalValue, len(indexedByShortID))
	var slowFallbackDocs []resolvedPurgeDoc

	for _, doc := range docs {
		prefix := append(keys.DataStoreKey{
			CollectionShortID: p.shortID,
			InstanceType:      keys.ValueKey,
			DocShortID:        doc.docShortID,
		}.Bytes(), '/')

		collectIndex := needValues && !doc.isDeleted
		if collectIndex {
			clear(indexedVals)
		}
		sawVersion, versionMismatch := false, false

		err := cur.forEachWithPrefix(prefix, func(key []byte) error {
			p.plan.datastoreKeys = append(p.plan.datastoreKeys, bytes.Clone(key))
			if !collectIndex || versionMismatch {
				return nil
			}
			fieldID := string(key[len(prefix):])
			if fieldID == keys.DATASTORE_DOC_VERSION_FIELD_ID {
				val, err := cur.iter.Value()
				if err != nil {
					return err
				}
				sawVersion = true
				if !bytes.Equal(val, currentVersionBytes) {
					versionMismatch = true
				}
				return nil
			}
			fd, isIndexed := indexedByShortID[fieldID]
			if !isIndexed {
				return nil
			}
			val, err := cur.iter.Value()
			if err != nil {
				return err
			}
			if bytes.Equal(val, []byte{base.ObjectMarker}) || bytes.Equal(val, []byte{base.DeletedObjectMarker}) {
				return nil
			}
			nv, err := decodeIndexedFieldValue(fd, val)
			if err != nil {
				versionMismatch = true
				return nil
			}
			indexedVals[fd.Name] = nv
			return nil
		})
		if err != nil {
			return errors.Join(err, cur.close())
		}

		if !hasIndexes || doc.isDeleted {
			continue
		}
		if forceSlowIndex || versionMismatch || !sawVersion {
			slowFallbackDocs = append(slowFallbackDocs, doc)
			continue
		}
		for _, idx := range p.c.indexes {
			pIdx, ok := idx.(purgeableIndex)
			if !ok {
				slowFallbackDocs = append(slowFallbackDocs, doc)
				break
			}
			if err := pIdx.collectPurgeKeys(p.shortID, doc.docShortID, indexedVals, &p.plan.datastoreKeys); err != nil {
				return errors.Join(NewErrDeleteIndexedDoc(err, idx.Description().Name), cur.close())
			}
		}
	}

	if err := cur.close(); err != nil {
		return err
	}
	for _, doc := range slowFallbackDocs {
		if err := p.planIndexedDocWithID(doc.docShortID); err != nil {
			return err
		}
	}
	return nil
}

func (p *chunkPurger) scanDatastorePrefix(
	itype keys.InstanceType,
	docs []resolvedPurgeDoc,
	onlyDeleted bool,
) error {
	start, end := p.datastoreRangeBounds(itype, docs)
	cur, err := newPrefixCursor(p.planCtx, p.rawDS, corekv.IterOptions{
		Start:    start,
		End:      end,
		KeysOnly: true,
	})
	if err != nil {
		return err
	}

	for _, doc := range docs {
		if onlyDeleted && !doc.isDeleted {
			continue
		}
		prefix := append(keys.DataStoreKey{
			CollectionShortID: p.shortID,
			InstanceType:      itype,
			DocShortID:        doc.docShortID,
		}.Bytes(), '/')
		err := cur.forEachWithPrefix(prefix, func(key []byte) error {
			p.plan.datastoreKeys = append(p.plan.datastoreKeys, bytes.Clone(key))
			return nil
		})
		if err != nil {
			return errors.Join(err, cur.close())
		}
	}
	return cur.close()
}

func (p *chunkPurger) planHeadstoreAndBlocks(docs []resolvedPurgeDoc) error {
	start := append(keys.HeadstoreDocKey{DocShortID: docs[0].docShortID}.Bytes(), '/')
	var end []byte
	if last := docs[len(docs)-1].docShortID; last < math.MaxUint64 {
		end = keys.HeadstoreDocKey{DocShortID: last + 1}.Bytes()
	} else {
		end = append([]byte(keys.HEADSTORE_DOC), '/'+1)
	}

	cur, err := newPrefixCursor(p.planCtx, p.headstore, corekv.IterOptions{
		Start:    start,
		End:      end,
		KeysOnly: !p.pruneHistory,
	})
	if err != nil {
		return err
	}

	type docHeads struct {
		docID       string
		headKeys    []keys.HeadstoreDocKey
		writtenOnce bool
	}
	var toPlan []docHeads
	if p.pruneHistory {
		toPlan = make([]docHeads, 0, len(docs))
	}

	for _, doc := range docs {
		prefix := append(keys.HeadstoreDocKey{DocShortID: doc.docShortID}.Bytes(), '/')
		var headKeys []keys.HeadstoreDocKey
		writtenOnce := true
		err := cur.forEachWithPrefix(prefix, func(key []byte) error {
			p.plan.headstoreKeys = append(p.plan.headstoreKeys, bytes.Clone(key))
			if !p.pruneHistory {
				return nil
			}
			hk, err := keys.NewHeadstoreDocKey(string(key))
			if err != nil {
				return err
			}
			if writtenOnce {
				val, err := cur.iter.Value()
				if err != nil {
					return err
				}
				height, n := binary.Uvarint(val)
				writtenOnce = n > 0 && height == 1
			}
			headKeys = append(headKeys, hk)
			return nil
		})
		if err != nil {
			return errors.Join(err, cur.close())
		}
		if p.pruneHistory && len(headKeys) > 0 {
			toPlan = append(toPlan, docHeads{docID: doc.docIDStr, headKeys: headKeys, writtenOnce: writtenOnce})
		}
	}
	if err := cur.close(); err != nil {
		return err
	}

	for _, dh := range toPlan {
		skipWalk := false
		var prefetchedCID cid.Cid
		var prefetchedLinks *coreblock.BlockLinks
		if !p.hasEncBlocks && dh.writtenOnce {
			skipWalk, prefetchedCID, prefetchedLinks, err = checkFastDeleteBlocksWithStore(
				p.readCtx, p.blockstore, dh.headKeys,
			)
			if err != nil {
				return NewErrTruncateDeleteBlocks(err, prefetchedCID.String())
			}
		}

		visited := make(map[cid.Cid]struct{}, len(dh.headKeys))
		for _, key := range dh.headKeys {
			var pre *coreblock.BlockLinks
			if !skipWalk && prefetchedLinks != nil && key.Cid.Equals(prefetchedCID) {
				pre = prefetchedLinks
			}
			if err := p.planDeleteBlocks(
				dh.docID, key.Cid, key.FieldID == core.COMPOSITE_NAMESPACE, visited, skipWalk, pre,
			); err != nil {
				return NewErrTruncateDeleteBlocks(err, key.Cid.String())
			}
		}
	}
	return p.resolveNonCompositeBlockDeletes()
}

// resolveNonCompositeBlockDeletes checks chunk-deduplicated non-composite candidates for
// surviving owners. Cached cross-chunk witness owners are verified via O(1) point Has
// lookups; remaining candidates are sorted by CID and checked in one KeysOnly iterator pass.
func (p *chunkPurger) resolveNonCompositeBlockDeletes() error {
	if len(p.nonComposites) == 0 {
		return nil
	}

	toScan := make([]blockowner.SortedBlock, 0, len(p.nonComposites))
	for blockCID, cidStr := range p.nonComposites {
		if p.witnessOwners != nil {
			if witnessKey, cached := p.witnessOwners[blockCID]; cached {
				if _, pruned := p.prunedOwners[string(witnessKey)]; !pruned {
					hasWitness, err := p.systemstore.Has(p.readCtx, witnessKey)
					if err != nil {
						return NewErrTruncateDeleteBlocks(err, cidStr)
					}
					if hasWitness {
						continue
					}
				}
				delete(p.witnessOwners, blockCID)
			}
		}
		toScan = append(toScan, blockowner.SortedBlock{CID: blockCID, CIDStr: cidStr})
	}
	if len(toScan) == 0 {
		return nil
	}

	slices.SortFunc(toScan, func(a, b blockowner.SortedBlock) int {
		return cmp.Compare(a.CIDStr, b.CIDStr)
	})
	witnesses, err := blockowner.FindOwnersExceptSorted(p.readCtx, p.systemstore, toScan, p.prunedOwners)
	if err != nil {
		return NewErrTruncateDeleteBlocks(err, toScan[0].CIDStr)
	}
	for _, b := range toScan {
		if witnessKey, hasOwner := witnesses[b.CID]; hasOwner {
			if p.witnessOwners != nil && len(p.witnessOwners) < maxWitnessCacheEntries {
				p.witnessOwners[b.CID] = witnessKey
			}
			continue
		}
		p.plan.nonCompositeBlockCIDs = append(p.plan.nonCompositeBlockCIDs, b)
	}
	return nil
}

// planIndexedDocWithID is the fallback path used when a document was written under an older
// schema version (requiring lens migration) or uses an index type not handled directly.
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

// planDeleteBlocks records owner-edge deletions, direct composite-block deletions (unique
// per document since genesis CID is the DocID), and deduplicated non-composite candidates.
func (p *chunkPurger) planDeleteBlocks(
	docID string,
	currentCid cid.Cid,
	isCompositeHead bool,
	visited map[cid.Cid]struct{},
	skipWalk bool,
	prefetched *coreblock.BlockLinks,
) error {
	if _, seen := visited[currentCid]; seen {
		return nil
	}
	visited[currentCid] = struct{}{}

	planBlock := func(blockCID cid.Cid, isComposite bool) {
		if !blockCID.Defined() {
			return
		}
		var cidStr string
		if docID != "" {
			cidStr = blockCID.String()
			ownerKey := keys.NewBlockCIDToDocIDKey(cidStr, docID).Bytes()
			p.plan.systemstoreKeys = append(p.plan.systemstoreKeys, ownerKey)
			p.prunedOwners[string(ownerKey)] = struct{}{}
		}
		if isComposite || docID == "" {
			p.plan.compositeBlockCIDs = append(p.plan.compositeBlockCIDs, blockCID)
			return
		}
		p.nonComposites[blockCID] = cidStr
	}

	if skipWalk {
		planBlock(currentCid, isCompositeHead)
		return nil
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
			planBlock(cur.links.Encryption, false)
		}
		if cur.links.Signature.Defined() {
			planBlock(cur.links.Signature, false)
		}
		planBlock(cur.id, !cur.links.IsField)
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
