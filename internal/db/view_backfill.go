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
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/sourcenetwork/corekv"
	"github.com/sourcenetwork/corelog"

	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/views"
)

type viewBackfillSelection struct {
	entry      viewCatalogEntry
	generation uint64
}

// stepViewBackfill advances at most one view by one bounded source scan batch.
func (db *DB) stepViewBackfill(ctx context.Context, worker *viewWorker) (bool, error) {
	selection, found, err := db.discoverViewBackfill(ctx, worker, worker.nextBackfill)
	if err != nil || !found {
		return false, err
	}

	lockTxn, err := worker.lockViewCollections(ctx, selection.entry.TrackedSourceShortIDs)
	if err != nil {
		return false, err
	}
	defer lockTxn.Discard()

	worked, advance, err := db.runViewBackfill(ctx, worker, selection)
	if err == nil && advance {
		worker.nextBackfill = selection.entry.ViewShortID
	}
	return worked, err
}

// discoverViewBackfill uses a short snapshot to select the next durable build in
// round-robin order. The processing snapshot revalidates the result after locks.
func (db *DB) discoverViewBackfill(
	ctx context.Context,
	worker *viewWorker,
	after uint32,
) (viewBackfillSelection, bool, error) {
	catalog, err := db.viewCatalog.snapshot()
	if err != nil {
		return viewBackfillSelection{}, false, err
	}
	viewShortIDs := orderedViewBackfillIDs(catalog.Entries, after)
	if len(viewShortIDs) == 0 {
		return viewBackfillSelection{}, false, nil
	}

	snapshot := worker.newViewReadTxn()
	defer snapshot.Discard()
	reader := newViewStepReader(db, snapshot, nil)
	for _, viewShortID := range viewShortIDs {
		state, found, err := readViewBackfillState(ctx, reader, viewShortID)
		if err != nil {
			return viewBackfillSelection{}, false, err
		}
		if !found || (state.Lifecycle != views.ViewLifecycleBuilding &&
			state.Lifecycle != views.ViewLifecycleRebuilding) {
			continue
		}
		entry := catalog.Entries[viewShortID]
		if state.Fingerprint != entry.Fingerprint {
			continue
		}
		if state.Lifecycle == views.ViewLifecycleRebuilding {
			hasOldWork, err := hasOldViewEpochWork(ctx, reader, viewShortID, state.BuildEpoch)
			if err != nil {
				return viewBackfillSelection{}, false, err
			}
			if hasOldWork {
				continue
			}
		}
		return viewBackfillSelection{entry: entry, generation: catalog.Generation}, true, nil
	}
	return viewBackfillSelection{}, false, nil
}

func (db *DB) runViewBackfill(
	ctx context.Context,
	worker *viewWorker,
	selection viewBackfillSelection,
) (bool, bool, error) {
	entry := selection.entry
	snapshot := worker.newViewReadTxn()
	reader := newViewStepReader(db, snapshot, entry.SourceDefinitions)
	currentCatalog, err := db.viewCatalog.snapshot()
	if err != nil {
		snapshot.Discard()
		return false, false, err
	}
	if currentCatalog.Generation != selection.generation {
		snapshot.Discard()
		worker.signal()
		return false, false, nil
	}

	state, found, err := readViewBackfillState(ctx, reader, entry.ViewShortID)
	if err != nil {
		snapshot.Discard()
		return false, false, err
	}
	if !found || (state.Lifecycle != views.ViewLifecycleBuilding &&
		state.Lifecycle != views.ViewLifecycleRebuilding) || state.Fingerprint != entry.Fingerprint {
		snapshot.Discard()
		return false, true, nil
	}
	if state.Lifecycle == views.ViewLifecycleRebuilding {
		hasOldWork, err := hasOldViewEpochWork(ctx, reader, entry.ViewShortID, state.BuildEpoch)
		if err != nil {
			snapshot.Discard()
			return false, false, err
		}
		if hasOldWork {
			snapshot.Discard()
			return false, false, nil
		}
	}

	sourceShortID, cursor, err := backfillSource(entry.Plan, state)
	if err != nil {
		snapshot.Discard()
		return false, false, fmt.Errorf("view %d backfill: %w", entry.ViewShortID, err)
	}
	if sourceShortID == 0 {
		snapshot.Discard()
		return false, true, nil
	}
	candidates, atEOF, err := collectViewBackfillCandidates(
		ctx,
		snapshot,
		sourceShortID,
		cursor,
		worker.config.MaxEntries,
	)
	if err != nil {
		snapshot.Discard()
		return false, false, err
	}
	confirmedCatalog, err := db.viewCatalog.snapshot()
	if err != nil {
		snapshot.Discard()
		return false, false, err
	}
	if confirmedCatalog.Generation != selection.generation {
		snapshot.Discard()
		worker.signal()
		return false, false, nil
	}

	deadline := time.Time{}
	if worker.config.Slice > 0 {
		deadline = time.Now().Add(worker.config.Slice)
	}
	runnableState := state.Clone()
	result, err := views.BackfillStep(ctx, views.BackfillRequest{
		Reader: reader,
		Plan: views.RunnablePlan{
			ViewShortID: entry.ViewShortID,
			Epoch:       state.BuildEpoch,
			State:       &runnableState,
			Plan:        entry.Plan,
		},
		Candidates: candidates,
		AtEOF:      atEOF,
		Budget: views.StepBudget{
			MaxEntries:   worker.config.MaxEntries,
			MaxBytes:     worker.config.MaxBytes,
			SoftDeadline: deadline,
		},
	})
	snapshot.Discard()
	if err != nil {
		var oversized *views.StepUnitTooLargeError
		if errors.As(err, &oversized) {
			worked, err := db.degradeViewLocked(ctx, entry.ViewShortID, oversized.Error())
			return worked, err == nil, err
		}
		if errors.Is(err, views.ErrCorruptViewState) {
			return false, false, &viewStepFailure{viewShortID: entry.ViewShortID, err: err}
		}
		return false, false, err
	}
	if result.SoftDeadlineExceeded && result.CompletedEntries == 0 {
		log.Info(
			"incremental view backfill exceeded soft slice",
			corelog.Any("ViewShortID", entry.ViewShortID),
			corelog.Any("CompletedEntries", result.CompletedEntries),
		)
	}
	if len(result.Mutations) == 0 {
		return false, true, nil
	}
	if err := db.commitViewMutations(ctx, result.Mutations); err != nil {
		return false, false, err
	}
	return true, true, nil
}

func orderedViewBackfillIDs(entries map[uint32]viewCatalogEntry, after uint32) []uint32 {
	ids := make([]uint32, 0, len(entries))
	for viewShortID := range entries {
		ids = append(ids, viewShortID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	pivot := sort.Search(len(ids), func(i int) bool { return ids[i] > after })
	return append(ids[pivot:], ids[:pivot]...)
}

func readViewBackfillState(
	ctx context.Context,
	reader views.StepReader,
	viewShortID uint32,
) (views.ViewState, bool, error) {
	value, found, err := reader.Get(ctx, keys.NewViewStateKey(viewShortID).Bytes())
	if err != nil || !found {
		return views.ViewState{}, found, err
	}
	state, err := views.DecodeViewState(value)
	if err != nil {
		return views.ViewState{}, false, fmt.Errorf("decode incremental view %d state: %w", viewShortID, err)
	}
	return state, true, nil
}

func backfillSource(plan *views.Plan, state views.ViewState) (uint32, []byte, error) {
	if plan == nil || len(plan.ByCollection) == 0 {
		return 0, nil, fmt.Errorf("plan must have at least one source collection")
	}
	sourceShortIDs := make([]uint32, 0, len(plan.ByCollection))
	for sourceShortID := range plan.ByCollection {
		sourceShortIDs = append(sourceShortIDs, sourceShortID)
	}
	sort.Slice(sourceShortIDs, func(i, j int) bool { return sourceShortIDs[i] < sourceShortIDs[j] })
	for _, sourceShortID := range sourceShortIDs {
		cursor, found := state.ScanCursors[strconv.FormatUint(uint64(sourceShortID), 10)]
		if !found {
			return 0, nil, fmt.Errorf("source %d has no cursor", sourceShortID)
		}
		if cursor != nil && len(cursor) == 0 {
			continue
		}
		if cursor != nil && (len(cursor) != 8 || binary.BigEndian.Uint64(cursor) == 0) {
			return 0, nil, fmt.Errorf("source %d has malformed cursor", sourceShortID)
		}
		return sourceShortID, cursor, nil
	}
	return 0, nil, nil
}

// collectViewBackfillCandidates scans active value keys strictly after the
// durable cursor and returns at most limit distinct document IDs in key order.
func collectViewBackfillCandidates(
	ctx context.Context,
	txn *datastore.BasicTxn,
	collectionShortID uint32,
	cursor []byte,
	limit int,
) ([]views.BackfillCandidate, bool, error) {
	ctx = datastore.CtxSetTxn(ctx, txn)
	ctx = corekv.SetCtxTxn(ctx, txn.Txn())
	if cursor != nil && len(cursor) == 0 {
		return nil, true, nil
	}
	if limit <= 0 {
		return nil, false, fmt.Errorf("view backfill candidate limit must be positive")
	}

	var watermark uint64
	if cursor != nil {
		if len(cursor) != 8 {
			return nil, false, fmt.Errorf("view backfill cursor must be nil, empty, or eight bytes")
		}
		watermark = binary.BigEndian.Uint64(cursor)
		if watermark == 0 {
			return nil, false, fmt.Errorf("view backfill cursor document short ID must be nonzero")
		}
	}
	if watermark == math.MaxUint64 {
		return nil, true, nil
	}

	var start datastore.Key = keys.DataStoreKey{
		CollectionShortID: collectionShortID,
		InstanceType:      keys.ValueKey,
	}
	if watermark != 0 {
		start = keys.DataStoreKey{
			CollectionShortID: collectionShortID,
			InstanceType:      keys.ValueKey,
			DocShortID:        watermark,
		}.PrefixEnd()
	}
	end := keys.DataStoreKey{
		CollectionShortID: collectionShortID,
		InstanceType:      keys.ValueKey,
	}.PrefixEnd()
	iterator, err := txn.Datastore().Iterator(ctx, datastore.IterOptions{
		Start:    start,
		End:      end,
		KeysOnly: true,
	})
	if err != nil {
		return nil, false, err
	}

	candidates := make([]views.BackfillCandidate, 0, limit)
	last := watermark
	for {
		hasNext, err := iterator.Next()
		if err != nil {
			return nil, false, errors.Join(err, iterator.Close())
		}
		if !hasNext {
			return candidates, true, iterator.Close()
		}
		key, err := keys.DecodeDataStoreKey(iterator.Key())
		if err != nil {
			return nil, false, errors.Join(err, iterator.Close())
		}
		if key.DocShortID == 0 || key.DocShortID <= last {
			continue
		}
		if len(candidates) == limit {
			return candidates, false, iterator.Close()
		}
		last = key.DocShortID
		var generation [16]byte
		if _, err := rand.Read(generation[:]); err != nil {
			return nil, false, errors.Join(err, iterator.Close())
		}
		if generation == ([16]byte{}) {
			generation[0] = 1
		}
		candidates = append(candidates, views.BackfillCandidate{
			CollectionShortID:      collectionShortID,
			DocShortID:             key.DocShortID,
			ContinuationGeneration: generation,
		})
	}
}
