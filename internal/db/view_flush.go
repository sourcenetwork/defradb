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
	"sort"
	"time"

	"github.com/sourcenetwork/corekv"

	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/views"
)

var errViewDegraded = errors.New("view degraded")

type viewDegradedError struct {
	ViewShortID uint32
	Reason      string
}

func (e *viewDegradedError) Error() string {
	return fmt.Sprintf("view %d is degraded: %s", e.ViewShortID, e.Reason)
}

func (e *viewDegradedError) Unwrap() error {
	return errViewDegraded
}

// flushViews waits for the worker to reconcile and exhaust every durable work
// family affecting the selected catalog entries. An empty selection means all
// entries present when the call begins.
func (db *DB) flushViews(ctx context.Context, ids []uint32) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	initial, err := db.viewCatalog.snapshot()
	if err != nil {
		return err
	}
	initialEntries, err := selectViewCatalogEntries(initial, ids)
	if err != nil {
		return err
	}
	if len(initialEntries) == 0 {
		return nil
	}
	selectedIDs := make([]uint32, len(initialEntries))
	for index, entry := range initialEntries {
		selectedIDs[index] = entry.ViewShortID
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		before, err := db.viewCatalog.snapshot()
		if err != nil {
			return err
		}
		_, err = selectViewCatalogEntries(before, selectedIDs)
		if err != nil {
			return err
		}
		if db.viewWorker == nil {
			return fmt.Errorf("view worker is not running")
		}
		if err := db.viewWorker.barrier(ctx); err != nil {
			return err
		}

		after, err := db.viewCatalog.snapshot()
		if err != nil {
			return err
		}
		if after.Generation != before.Generation {
			continue
		}
		entries, err := selectViewCatalogEntries(after, selectedIDs)
		if err != nil {
			return err
		}

		db.viewTxnGate.RLock()
		txn := datastore.NewTxnFrom(
			db.rootstore,
			db.lockSet,
			db.previousTxnID.Add(1),
			true,
			db.blockStoreChunkSize,
		)
		caughtUp, checkErr := selectedViewsCaughtUp(ctx, txn.Systemstore(), entries)
		txn.Discard()
		db.viewTxnGate.RUnlock()
		if checkErr != nil {
			return checkErr
		}

		latest, err := db.viewCatalog.snapshot()
		if err != nil {
			return err
		}
		if latest.Generation != after.Generation {
			continue
		}
		if caughtUp {
			return nil
		}
	}
}

// repairView durably installs one coalescing repair marker. Repeated repairs
// overwrite the same key until the worker consumes it.
func (db *DB) repairView(ctx context.Context, id uint32) error {
	catalog, err := db.viewCatalog.snapshot()
	if err != nil {
		return err
	}
	if _, ok := catalog.Entries[id]; !ok {
		return fmt.Errorf("incremental view %d is not in the catalog", id)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	marker, err := views.EncodeInvalidation(views.Invalidation{
		Reason:    views.InvalidationReasonRepair,
		Timestamp: time.Now().UnixMilli(),
		Phase:     views.InvalidationPhaseReady,
	})
	if err != nil {
		return err
	}
	db.viewTxnGate.RLock()
	defer db.viewTxnGate.RUnlock()

	txn := datastore.NewTxnFrom(
		db.rootstore,
		db.lockSet,
		db.previousTxnID.Add(1),
		false,
		db.blockStoreChunkSize,
	)
	defer txn.Discard()
	controlID := [16]byte{'r', 'e', 'p', 'a', 'i', 'r'}
	if err := txn.Systemstore().Set(ctx, keys.NewViewInvalidationKey(id, controlID).Bytes(), marker); err != nil {
		return err
	}
	if err := txn.Commit(); err != nil {
		return err
	}
	db.signalViewWorker()
	return nil
}

func selectViewCatalogEntries(
	catalog viewCatalogSnapshot,
	ids []uint32,
) ([]viewCatalogEntry, error) {
	selected := ids
	if len(selected) == 0 {
		selected = make([]uint32, 0, len(catalog.Entries))
		for id := range catalog.Entries {
			selected = append(selected, id)
		}
	} else {
		selected = append([]uint32(nil), selected...)
	}
	sort.Slice(selected, func(i, j int) bool { return selected[i] < selected[j] })

	entries := make([]viewCatalogEntry, 0, len(selected))
	var previous uint32
	for index, id := range selected {
		if index > 0 && id == previous {
			continue
		}
		entry, ok := catalog.Entries[id]
		if !ok {
			return nil, fmt.Errorf("incremental view %d is not in the catalog", id)
		}
		entries = append(entries, entry)
		previous = id
	}
	return entries, nil
}

func selectedViewsCaughtUp(
	ctx context.Context,
	reader corekv.ReaderWriter,
	entries []viewCatalogEntry,
) (bool, error) {
	caughtUp := true
	for _, entry := range entries {
		entryCaughtUp, err := viewCaughtUp(ctx, reader, entry)
		if err != nil {
			return false, err
		}
		caughtUp = caughtUp && entryCaughtUp
	}
	if !caughtUp {
		return false, nil
	}
	dirty, err := hasRelevantViewDirtyEntries(ctx, reader, entries)
	return !dirty, err
}

func viewCaughtUp(
	ctx context.Context,
	reader corekv.ReaderWriter,
	entry viewCatalogEntry,
) (bool, error) {
	stateBytes, err := reader.Get(ctx, keys.NewViewStateKey(entry.ViewShortID).Bytes())
	if errors.Is(err, corekv.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	state, err := views.DecodeViewState(stateBytes)
	if err != nil {
		return false, fmt.Errorf("decode incremental view %d state: %w", entry.ViewShortID, err)
	}
	switch state.Lifecycle {
	case views.ViewLifecycleDegraded:
		return false, &viewDegradedError{ViewShortID: entry.ViewShortID, Reason: state.DegradedReason}
	case views.ViewLifecycleDropping:
		return false, fmt.Errorf("incremental view %d is dropping", entry.ViewShortID)
	case views.ViewLifecycleActive:
	default:
		return false, nil
	}
	if state.Fingerprint != entry.Fingerprint || len(state.ScanCursors) != 0 {
		return false, nil
	}

	pending, err := hasAffectingViewInvalidation(
		ctx,
		reader,
		entry.ViewShortID,
		entry.TrackedSourceShortIDs,
	)
	if err != nil || pending {
		return false, err
	}
	pending, err = prefixHasAny(ctx, reader, keys.NewViewWorkViewPrefix(entry.ViewShortID).Bytes())
	if err != nil || pending {
		return false, err
	}
	pending, err = hasOldViewEpoch(
		ctx,
		reader,
		keys.NewViewTraceViewPrefix(entry.ViewShortID).Bytes(),
		state.BuildEpoch,
		func(key []byte) (uint64, error) {
			decoded, err := keys.DecodeViewTraceKey(key)
			return decoded.Epoch, err
		},
	)
	if err != nil || pending {
		return false, err
	}
	pending, err = hasOldViewEpoch(
		ctx,
		reader,
		keys.NewViewRowViewPrefix(entry.ViewShortID).Bytes(),
		state.BuildEpoch,
		func(key []byte) (uint64, error) {
			decoded, err := keys.DecodeViewRowKey(key)
			return decoded.Epoch, err
		},
	)
	return !pending, err
}

// hasAffectingViewInvalidation decodes every marker before interpreting its
// subject according to the decoded reason.
func hasAffectingViewInvalidation(
	ctx context.Context,
	reader corekv.Reader,
	viewShortID uint32,
	sourceShortIDs []uint32,
) (found bool, err error) {
	iterator, err := reader.Iterator(ctx, corekv.IterOptions{Prefix: keys.NewViewInvalidationPrefix().Bytes()})
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, iterator.Close()) }()
	for {
		hasNext, nextErr := iterator.Next()
		if nextErr != nil {
			return false, nextErr
		}
		if !hasNext {
			return false, nil
		}
		value, valueErr := iterator.Value()
		if valueErr != nil {
			return false, valueErr
		}
		invalidation, decodeErr := views.DecodeInvalidation(value)
		if decodeErr != nil {
			return false, decodeErr
		}
		key, decodeErr := keys.DecodeViewInvalidationKey(iterator.Key())
		if decodeErr != nil {
			return false, decodeErr
		}
		if viewInvalidationAffects(viewShortID, sourceShortIDs, key, invalidation) {
			return true, nil
		}
	}
}

func hasRelevantViewDirtyEntries(
	ctx context.Context,
	reader corekv.ReaderWriter,
	entries []viewCatalogEntry,
) (found bool, err error) {
	sources := make(map[uint32]struct{})
	for _, entry := range entries {
		for _, sourceShortID := range entry.TrackedSourceShortIDs {
			sources[sourceShortID] = struct{}{}
		}
	}
	iterator, err := reader.Iterator(ctx, corekv.IterOptions{Prefix: keys.NewViewDirtyPrefix().Bytes()})
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, iterator.Close()) }()
	for {
		hasNext, nextErr := iterator.Next()
		if nextErr != nil {
			return false, nextErr
		}
		if !hasNext {
			return false, nil
		}
		value, valueErr := iterator.Value()
		if valueErr != nil {
			return false, valueErr
		}
		dirty, decodeErr := views.DecodeDirtyEntry(value)
		if decodeErr != nil {
			return false, decodeErr
		}
		canonical, encodeErr := views.EncodeDirtyEntry(dirty)
		if encodeErr != nil {
			return false, encodeErr
		}
		if !bytes.Equal(value, canonical) {
			return false, fmt.Errorf("dirty entry is not canonically encoded")
		}
		if _, ok := sources[dirty.CollectionShortID]; ok {
			return true, nil
		}
	}
}

func prefixHasAny(ctx context.Context, reader corekv.ReaderWriter, prefix []byte) (found bool, err error) {
	iterator, err := reader.Iterator(ctx, corekv.IterOptions{Prefix: prefix, KeysOnly: true})
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, iterator.Close()) }()
	return iterator.Next()
}

func hasOldViewEpoch(
	ctx context.Context,
	reader corekv.ReaderWriter,
	prefix []byte,
	current uint64,
	decodeEpoch func([]byte) (uint64, error),
) (found bool, err error) {
	iterator, err := reader.Iterator(ctx, corekv.IterOptions{Prefix: prefix, KeysOnly: true})
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, iterator.Close()) }()
	for {
		hasNext, nextErr := iterator.Next()
		if nextErr != nil {
			return false, nextErr
		}
		if !hasNext {
			return false, nil
		}
		epoch, decodeErr := decodeEpoch(iterator.Key())
		if decodeErr != nil {
			return false, decodeErr
		}
		if epoch != current {
			return true, nil
		}
	}
}
