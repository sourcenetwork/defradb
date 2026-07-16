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
	"errors"
	"fmt"

	"github.com/sourcenetwork/corekv"
	"github.com/sourcenetwork/immutable"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/clock"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/db/id"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/views"
)

type viewStepSource struct {
	collection *collection
	mapping    *core.DocumentMapping
}

// viewStepReader borrows one processing snapshot. Its caller owns the transaction lifetime.
type viewStepReader struct {
	db      *DB
	txn     *datastore.BasicTxn
	sources map[uint32]client.CollectionVersion
	cache   map[uint32]viewStepSource
}

var _ views.StepReader = (*viewStepReader)(nil)

func newViewStepReader(
	db *DB,
	txn *datastore.BasicTxn,
	sources map[uint32]client.CollectionVersion,
) *viewStepReader {
	return &viewStepReader{
		db:      db,
		txn:     txn,
		sources: sources,
		cache:   make(map[uint32]viewStepSource),
	}
}

func (r *viewStepReader) Get(ctx context.Context, key []byte) ([]byte, bool, error) {
	value, err := r.txn.Systemstore().Get(ctx, key)
	if errors.Is(err, corekv.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return value, true, nil
}

func (r *viewStepReader) Scan(ctx context.Context, prefix []byte) (views.StepIterator, error) {
	iterator, err := r.txn.Systemstore().Iterator(ctx, corekv.IterOptions{Prefix: prefix})
	if err != nil {
		return nil, err
	}
	return &viewStepIterator{iterator: iterator}, nil
}

func (r *viewStepReader) ScanRange(ctx context.Context, start, end []byte) (views.StepIterator, error) {
	iterator, err := r.txn.Systemstore().Iterator(ctx, corekv.IterOptions{Start: start, End: end})
	if err != nil {
		return nil, err
	}
	return &viewStepIterator{iterator: iterator}, nil
}

func (r *viewStepReader) ReadDocument(
	ctx context.Context,
	collectionShortID uint32,
	docShortID uint64,
) (core.Doc, bool, error) {
	ctx = r.bind(ctx)
	source, err := r.source(ctx, collectionShortID)
	if err != nil {
		return core.Doc{}, false, err
	}

	_, found, err := id.GetDocID(ctx, docShortID)
	if err != nil {
		return core.Doc{}, false, err
	}
	if !found {
		return core.Doc{}, false, nil
	}

	document, err := source.collection.getInternal(
		ctx,
		keys.PrimaryDataStoreKey{CollectionShortID: collectionShortID, DocShortID: docShortID},
		source.collection.Version().Fields,
		false,
	)
	if err != nil {
		return core.Doc{}, false, err
	}
	if document == nil {
		return core.Doc{}, false, nil
	}

	doc, err := core.DocFromClient(document, source.mapping)
	if err != nil {
		return core.Doc{}, false, err
	}
	doc.CollectionVersionID = source.collection.Version().VersionID
	return doc, true, nil
}

func (r *viewStepReader) source(ctx context.Context, collectionShortID uint32) (viewStepSource, error) {
	if source, ok := r.cache[collectionShortID]; ok {
		return source, nil
	}
	definition, ok := r.sources[collectionShortID]
	if !ok {
		return viewStepSource{}, fmt.Errorf("view source collection %d is not defined", collectionShortID)
	}

	collection, err := r.db.newCollection(ctx, definition, immutable.Some[datastore.Txn](r.txn))
	if err != nil {
		return viewStepSource{}, err
	}
	mapping := core.NewDocumentMapping()
	for index, field := range definition.Fields {
		mapping.Add(index, field.Name)
	}

	source := viewStepSource{collection: collection, mapping: mapping}
	r.cache[collectionShortID] = source
	return source, nil
}

func (r *viewStepReader) bind(ctx context.Context) context.Context {
	ctx = datastore.CtxSetTxn(ctx, r.txn)
	ctx = corekv.SetCtxTxn(ctx, r.txn.Txn())
	ctx = id.InitCollectionShortIDCache(ctx)
	ctx = id.InitFieldShortIDCache(ctx)
	return clock.WithTime(ctx, r.txn.StartTS())
}

type viewStepIterator struct {
	iterator corekv.Iterator
	key      []byte
	value    []byte
	pendingK []byte
	pendingV []byte
	closed   bool
}

var _ views.StepIterator = (*viewStepIterator)(nil)

func (i *viewStepIterator) Next() (bool, error) {
	i.key = nil
	i.value = nil

	key, value, found, err := i.take()
	if err != nil || !found {
		return false, err
	}
	for {
		nextKey, nextValue, hasNext, nextErr := i.read()
		if nextErr != nil {
			return false, nextErr
		}
		if !hasNext {
			i.key, i.value = key, value
			return true, nil
		}
		switch bytes.Compare(nextKey, key) {
		case -1:
			return false, fmt.Errorf("view step scan returned unordered key %x after %x", nextKey, key)
		case 0:
			key, value = nextKey, nextValue
		default:
			i.pendingK, i.pendingV = nextKey, nextValue
			i.key, i.value = key, value
			return true, nil
		}
	}
}

func (i *viewStepIterator) take() ([]byte, []byte, bool, error) {
	if i.pendingK != nil {
		key, value := i.pendingK, i.pendingV
		i.pendingK, i.pendingV = nil, nil
		return key, value, true, nil
	}
	return i.read()
}

func (i *viewStepIterator) read() ([]byte, []byte, bool, error) {
	hasNext, err := i.iterator.Next()
	if err != nil || !hasNext {
		return nil, nil, hasNext, err
	}
	value, err := i.iterator.Value()
	if err != nil {
		return nil, nil, false, err
	}
	return bytes.Clone(i.iterator.Key()), bytes.Clone(value), true, nil
}

func (i *viewStepIterator) Key() []byte   { return i.key }
func (i *viewStepIterator) Value() []byte { return i.value }
func (i *viewStepIterator) Close() error {
	if i.closed {
		return nil
	}
	i.closed = true
	return i.iterator.Close()
}

// commitViewMutations atomically applies a sorted put/delete-only engine batch.
func (db *DB) commitViewMutations(ctx context.Context, mutations []views.Mutation) error {
	txn := datastore.NewTxnFrom(
		db.rootstore,
		db.lockSet,
		db.previousTxnID.Add(1),
		false,
		db.blockStoreChunkSize,
	)
	defer txn.Discard()

	systemstore := txn.Systemstore()
	for _, mutation := range mutations {
		var err error
		if mutation.Delete {
			err = systemstore.Delete(ctx, mutation.Key)
		} else {
			err = systemstore.Set(ctx, mutation.Key, mutation.Value)
		}
		if err != nil {
			return err
		}
	}
	return txn.Commit()
}
