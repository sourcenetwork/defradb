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
	"sort"

	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/views"
)

type viewGCCandidate struct {
	viewShortID uint32
	state       views.ViewState
	dropping    bool
}

type viewGCFamily struct {
	name   string
	prefix func(uint32) []byte
	decode func([]byte) (uint32, uint64, error)
}

var viewGCFamilies = []viewGCFamily{
	{
		name:   "trace",
		prefix: func(viewShortID uint32) []byte { return keys.NewViewTraceViewPrefix(viewShortID).Bytes() },
		decode: func(data []byte) (uint32, uint64, error) {
			key, err := keys.DecodeViewTraceKey(data)
			return key.ViewShortID, key.Epoch, err
		},
	},
	{
		name:   "row",
		prefix: func(viewShortID uint32) []byte { return keys.NewViewRowViewPrefix(viewShortID).Bytes() },
		decode: func(data []byte) (uint32, uint64, error) {
			key, err := keys.DecodeViewRowKey(data)
			return key.ViewShortID, key.Epoch, err
		},
	},
	{
		name:   "work",
		prefix: func(viewShortID uint32) []byte { return keys.NewViewWorkViewPrefix(viewShortID).Bytes() },
		decode: func(data []byte) (uint32, uint64, error) {
			key, err := keys.DecodeViewWorkKey(data)
			return key.ViewShortID, key.Epoch, err
		},
	},
}

// stepViewGC cleans at most one view and commits at most one bounded batch.
func (db *DB) stepViewGC(ctx context.Context, worker *viewWorker) (bool, error) {
	catalog, err := db.viewCatalog.snapshot()
	if err != nil {
		return false, err
	}

	discoveryTxn := worker.newViewReadTxn()
	discoveryReader := newViewStepReader(db, discoveryTxn, nil)
	candidates, err := discoverViewGCCandidates(ctx, discoveryReader, catalog)
	if err != nil {
		discoveryTxn.Discard()
		return false, err
	}
	candidate, found := nextViewGCCandidate(candidates, worker.nextGC)
	discoveryTxn.Discard()
	if !found {
		return false, nil
	}
	selectedViewShortID := candidate.viewShortID

	var sourceShortIDs []uint32
	if entry, ok := catalog.Entries[candidate.viewShortID]; ok {
		sourceShortIDs = entry.TrackedSourceShortIDs
	}
	lockTxn, err := worker.lockViewCollections(ctx, sourceShortIDs)
	if err != nil {
		return false, err
	}
	defer lockTxn.Discard()

	processingTxn := worker.newViewReadTxn()
	currentCatalog, err := db.viewCatalog.snapshot()
	if err != nil {
		processingTxn.Discard()
		return false, err
	}
	if currentCatalog.Generation != catalog.Generation {
		processingTxn.Discard()
		worker.signal()
		return false, nil
	}
	reader := newViewStepReader(db, processingTxn, nil)
	candidate, found, err = readViewGCCandidate(ctx, reader, selectedViewShortID, currentCatalog)
	if err != nil {
		processingTxn.Discard()
		return false, err
	}
	if !found {
		processingTxn.Discard()
		worker.nextGC = selectedViewShortID
		return false, nil
	}
	confirmedCatalog, err := db.viewCatalog.snapshot()
	if err != nil {
		processingTxn.Discard()
		return false, err
	}
	if confirmedCatalog.Generation != catalog.Generation {
		processingTxn.Discard()
		worker.signal()
		return false, nil
	}

	mutations, err := buildViewGCMutations(
		ctx,
		reader,
		candidate,
		views.StepBudget{MaxEntries: worker.config.MaxEntries, MaxBytes: worker.config.MaxBytes},
	)
	processingTxn.Discard()
	if err != nil {
		return false, err
	}
	if len(mutations) != 0 {
		if err := db.commitViewMutations(ctx, mutations); err != nil {
			return false, err
		}
	}
	worker.nextGC = candidate.viewShortID
	return len(mutations) != 0, nil
}

func discoverViewGCCandidates(
	ctx context.Context,
	reader views.StepReader,
	catalog viewCatalogSnapshot,
) ([]viewGCCandidate, error) {
	iterator, err := reader.Scan(ctx, keys.NewViewStatePrefix().Bytes())
	if err != nil {
		return nil, err
	}
	var candidates []viewGCCandidate
	for {
		hasNext, nextErr := iterator.Next()
		if nextErr != nil {
			err = nextErr
			break
		}
		if !hasNext {
			break
		}
		key, decodeErr := keys.DecodeViewStateKey(iterator.Key())
		if decodeErr != nil {
			err = corruptViewGCKey("state", iterator.Key(), decodeErr)
			break
		}
		state, decodeErr := views.DecodeViewState(iterator.Value())
		if decodeErr != nil {
			err = &views.CorruptViewStateError{Detail: fmt.Sprintf(
				"decode lifecycle state for view %d: %v",
				key.ViewShortID,
				decodeErr,
			)}
			break
		}
		_, live := catalog.Entries[key.ViewShortID]
		actionable := !live || state.Lifecycle == views.ViewLifecycleDropping
		if live && state.Lifecycle == views.ViewLifecycleRebuilding {
			actionable, decodeErr = hasOldViewEpochWork(ctx, reader, key.ViewShortID, state.BuildEpoch)
			if decodeErr != nil {
				err = decodeErr
				break
			}
		}
		if actionable {
			candidates = append(candidates, viewGCCandidate{
				viewShortID: key.ViewShortID,
				state:       state,
				dropping:    !live || state.Lifecycle == views.ViewLifecycleDropping,
			})
		}
	}
	if closeErr := iterator.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].viewShortID < candidates[j].viewShortID })
	return candidates, nil
}

func nextViewGCCandidate(candidates []viewGCCandidate, after uint32) (viewGCCandidate, bool) {
	if len(candidates) == 0 {
		return viewGCCandidate{}, false
	}
	index := sort.Search(len(candidates), func(i int) bool { return candidates[i].viewShortID > after })
	if index == len(candidates) {
		index = 0
	}
	return candidates[index], true
}

func readViewGCCandidate(
	ctx context.Context,
	reader views.StepReader,
	viewShortID uint32,
	catalog viewCatalogSnapshot,
) (viewGCCandidate, bool, error) {
	value, found, err := reader.Get(ctx, keys.NewViewStateKey(viewShortID).Bytes())
	if err != nil || !found {
		return viewGCCandidate{}, false, err
	}
	state, err := views.DecodeViewState(value)
	if err != nil {
		return viewGCCandidate{}, false, &views.CorruptViewStateError{Detail: fmt.Sprintf(
			"decode lifecycle state for view %d: %v",
			viewShortID,
			err,
		)}
	}
	_, live := catalog.Entries[viewShortID]
	if live && state.Lifecycle != views.ViewLifecycleDropping && state.Lifecycle != views.ViewLifecycleRebuilding {
		return viewGCCandidate{}, false, nil
	}
	return viewGCCandidate{
		viewShortID: viewShortID,
		state:       state,
		dropping:    !live || state.Lifecycle == views.ViewLifecycleDropping,
	}, true, nil
}

func buildViewGCMutations(
	ctx context.Context,
	reader views.StepReader,
	candidate viewGCCandidate,
	budget views.StepBudget,
) ([]views.Mutation, error) {
	if budget.MaxEntries < 0 || budget.MaxBytes < 0 {
		return nil, fmt.Errorf("view GC: hard budgets must not be negative")
	}
	stateKey := keys.NewViewStateKey(candidate.viewShortID).Bytes()
	stepCountOverflow := candidate.state.StepCount == ^uint64(0)
	var stateValue []byte
	if !stepCountOverflow {
		updatedState := candidate.state.Clone()
		updatedState.StepCount++
		encodedState, err := views.EncodeViewState(updatedState)
		if err != nil {
			return nil, &views.CorruptViewStateError{Detail: fmt.Sprintf(
				"encode lifecycle state for view %d: %v",
				candidate.viewShortID,
				err,
			)}
		}
		stateValue = encodedState
	}
	collector := viewGCCollector{
		budget:             budget,
		stateCost:          len(stateKey) + len(stateValue),
		stateCountOverflow: stepCountOverflow,
		viewID:             candidate.viewShortID,
		epoch:              candidate.state.BuildEpoch,
	}

	for _, family := range viewGCFamilies {
		complete, err := collectViewGCFamily(ctx, reader, candidate, family, &collector)
		if err != nil {
			return nil, err
		}
		if !complete {
			return collector.withState(stateKey, stateValue), nil
		}
	}
	if candidate.dropping {
		complete, err := collectOwnedViewInvalidations(ctx, reader, candidate.viewShortID, &collector)
		if err != nil {
			return nil, err
		}
		if !complete || len(collector.mutations) != 0 {
			return collector.withState(stateKey, stateValue), nil
		}
		if collector.preservedCleanup {
			return nil, nil
		}
		if budget.MaxBytes != 0 && len(stateKey) > budget.MaxBytes {
			return nil, &views.StepUnitTooLargeError{
				Kind:          "view GC state",
				ViewShortID:   candidate.viewShortID,
				Epoch:         candidate.state.BuildEpoch,
				RequiredBytes: len(stateKey),
				MaxBytes:      budget.MaxBytes,
			}
		}
		return []views.Mutation{{Key: bytes.Clone(stateKey), Delete: true}}, nil
	}
	if len(collector.mutations) == 0 {
		return nil, nil
	}
	return collector.withState(stateKey, stateValue), nil
}

type viewGCCollector struct {
	budget             views.StepBudget
	stateCost          int
	stateCountOverflow bool
	viewID             uint32
	epoch              uint64
	bytes              int
	mutations          []views.Mutation
	preservedCleanup   bool
}

func (c *viewGCCollector) delete(key []byte) (bool, error) {
	if c.stateCountOverflow {
		return false, &views.CorruptViewStateError{Detail: fmt.Sprintf(
			"view %d step count overflows",
			c.viewID,
		)}
	}
	if c.budget.MaxEntries != 0 && len(c.mutations) >= c.budget.MaxEntries {
		return false, nil
	}
	required := c.stateCost + c.bytes + len(key)
	if c.budget.MaxBytes != 0 && required > c.budget.MaxBytes {
		if len(c.mutations) != 0 {
			return false, nil
		}
		return false, &views.StepUnitTooLargeError{
			Kind:          "view GC",
			ViewShortID:   c.viewID,
			Epoch:         c.epoch,
			RequiredBytes: required,
			MaxBytes:      c.budget.MaxBytes,
		}
	}
	c.bytes += len(key)
	c.mutations = append(c.mutations, views.Mutation{Key: bytes.Clone(key), Delete: true})
	return true, nil
}

func (c *viewGCCollector) withState(key, value []byte) []views.Mutation {
	if len(c.mutations) == 0 {
		return nil
	}
	result := append(c.mutations, views.Mutation{Key: bytes.Clone(key), Value: bytes.Clone(value)})
	sort.Slice(result, func(i, j int) bool { return bytes.Compare(result[i].Key, result[j].Key) < 0 })
	return result
}

func collectViewGCFamily(
	ctx context.Context,
	reader views.StepReader,
	candidate viewGCCandidate,
	family viewGCFamily,
	collector *viewGCCollector,
) (complete bool, err error) {
	iterator, err := reader.Scan(ctx, family.prefix(candidate.viewShortID))
	if err != nil {
		return false, err
	}
	complete = true
	for {
		hasNext, nextErr := iterator.Next()
		if nextErr != nil {
			err = nextErr
			break
		}
		if !hasNext {
			break
		}
		key := iterator.Key()
		viewShortID, epoch, decodeErr := family.decode(key)
		if decodeErr != nil {
			err = corruptViewGCKey(family.name, key, decodeErr)
			break
		}
		if viewShortID != candidate.viewShortID {
			err = &views.CorruptViewStateError{Detail: fmt.Sprintf(
				"%s key belongs to view %d under view %d prefix",
				family.name,
				viewShortID,
				candidate.viewShortID,
			)}
			break
		}
		if !candidate.dropping && epoch >= candidate.state.BuildEpoch {
			continue
		}
		if candidate.dropping && family.name == "work" {
			workKey, decodeErr := keys.DecodeViewWorkKey(key)
			if decodeErr != nil {
				err = corruptViewGCKey(family.name, key, decodeErr)
				break
			}
			if workKey.Kind == keys.ViewWorkContinuation {
				continuation, decodeErr := views.DecodeContinuation(workKey.WorkID, iterator.Value())
				if decodeErr != nil {
					err = &views.CorruptViewStateError{Detail: fmt.Sprintf(
						"decode continuation work %x: %v", key, decodeErr,
					)}
					break
				}
				if continuation.Kind == views.ContinuationGroup &&
					continuation.Group.Phase == views.GroupWorkCleanup {
					collector.preservedCleanup = true
					continue
				}
			}
		}
		added, addErr := collector.delete(key)
		if addErr != nil {
			err = addErr
			break
		}
		if !added {
			complete = false
			break
		}
	}
	if closeErr := iterator.Close(); err == nil {
		err = closeErr
	}
	return complete, err
}

func collectOwnedViewInvalidations(
	ctx context.Context,
	reader views.StepReader,
	viewShortID uint32,
	collector *viewGCCollector,
) (complete bool, err error) {
	iterator, err := reader.Scan(ctx, keys.NewViewInvalidationSubjectPrefix(viewShortID).Bytes())
	if err != nil {
		return false, err
	}
	complete = true
	for {
		hasNext, nextErr := iterator.Next()
		if nextErr != nil {
			err = nextErr
			break
		}
		if !hasNext {
			break
		}
		key := iterator.Key()
		decodedKey, decodeErr := keys.DecodeViewInvalidationKey(key)
		if decodeErr != nil {
			err = corruptViewGCKey("invalidation", key, decodeErr)
			break
		}
		invalidation, decodeErr := views.DecodeInvalidation(iterator.Value())
		if decodeErr != nil {
			err = &views.CorruptViewStateError{Detail: fmt.Sprintf(
				"decode invalidation %x: %v",
				key,
				decodeErr,
			)}
			break
		}
		if invalidation.Reason != views.InvalidationReasonDefinition &&
			invalidation.Reason != views.InvalidationReasonRepair {
			continue
		}
		if decodedKey.SubjectShortID != viewShortID {
			err = &views.CorruptViewStateError{Detail: fmt.Sprintf(
				"view-owned invalidation belongs to subject %d under view %d prefix",
				decodedKey.SubjectShortID,
				viewShortID,
			)}
			break
		}
		added, addErr := collector.delete(key)
		if addErr != nil {
			err = addErr
			break
		}
		if !added {
			complete = false
			break
		}
	}
	if closeErr := iterator.Close(); err == nil {
		err = closeErr
	}
	return complete, err
}

// hasOldViewEpochWork reports whether any trace, row, or work key belongs to an
// epoch strictly below buildEpoch. Every observed key is decoded canonically.
func hasOldViewEpochWork(
	ctx context.Context,
	reader views.StepReader,
	viewShortID uint32,
	buildEpoch uint64,
) (bool, error) {
	for _, family := range viewGCFamilies {
		iterator, err := reader.Scan(ctx, family.prefix(viewShortID))
		if err != nil {
			return false, err
		}
		found := false
		for {
			hasNext, nextErr := iterator.Next()
			if nextErr != nil {
				err = nextErr
				break
			}
			if !hasNext {
				break
			}
			keyViewShortID, epoch, decodeErr := family.decode(iterator.Key())
			if decodeErr != nil {
				err = corruptViewGCKey(family.name, iterator.Key(), decodeErr)
				break
			}
			if keyViewShortID != viewShortID {
				err = &views.CorruptViewStateError{Detail: fmt.Sprintf(
					"%s key belongs to view %d under view %d prefix",
					family.name,
					keyViewShortID,
					viewShortID,
				)}
				break
			}
			if epoch < buildEpoch {
				found = true
				break
			}
		}
		if closeErr := iterator.Close(); err == nil {
			err = closeErr
		}
		if err != nil || found {
			return found, err
		}
	}
	return false, nil
}

func corruptViewGCKey(family string, key []byte, err error) error {
	return &views.CorruptViewStateError{Detail: fmt.Sprintf("decode %s key %x: %v", family, key, err)}
}
