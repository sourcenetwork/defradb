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
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/sourcenetwork/corekv"

	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/views"
)

type viewControlInvalidation struct {
	key          keys.ViewInvalidationKey
	invalidation views.Invalidation
}

// stepViewControl reconciles at most one bounded durable lifecycle action.
func (db *DB) stepViewControl(ctx context.Context) (bool, error) {
	catalog, err := db.viewCatalog.snapshot()
	if err != nil {
		return false, err
	}

	// Discover a truncate subject before taking locks. The processing snapshot
	// below revalidates both the marker and catalog generation.
	discovery := db.newViewLifecycleSnapshot()
	marker, markerFound, err := firstViewControlInvalidation(ctx, discovery.Systemstore())
	discovery.Discard()
	if err != nil {
		return false, err
	}

	sourceShortIDs := make([]uint32, 0, len(catalog.Tracked)+1)
	for sourceShortID := range catalog.Tracked {
		sourceShortIDs = append(sourceShortIDs, sourceShortID)
	}
	if markerFound && marker.invalidation.Reason == views.InvalidationReasonTruncate {
		sourceShortIDs = append(sourceShortIDs, marker.key.SubjectShortID)
	}
	lockTxn, err := db.lockViewLifecycleSources(ctx, sourceShortIDs)
	if err != nil {
		return false, err
	}
	defer lockTxn.Discard()

	snapshot := db.newViewLifecycleSnapshot()
	states, err := readAllViewStates(ctx, snapshot.Systemstore())
	if err != nil {
		snapshot.Discard()
		return false, err
	}
	marker, markerFound, err = firstViewControlInvalidation(ctx, snapshot.Systemstore())
	if err != nil {
		snapshot.Discard()
		return false, err
	}
	currentCatalog, err := db.viewCatalog.snapshot()
	if err != nil {
		snapshot.Discard()
		return false, err
	}
	if currentCatalog.Generation != catalog.Generation {
		snapshot.Discard()
		return false, nil
	}

	reader := newViewStepReader(db, snapshot, nil)
	var mutations []views.Mutation
	if markerFound {
		mutations, err = reconcileViewInvalidation(
			ctx,
			reader,
			currentCatalog,
			states,
			marker,
			defaultViewWorkerMaxEntries,
			defaultViewWorkerMaxBytes,
		)
	} else {
		mutations, err = reconcileViewStates(
			ctx, reader, snapshot.Systemstore(), currentCatalog, states,
		)
	}
	if err != nil {
		snapshot.Discard()
		return false, err
	}
	confirmedCatalog, err := db.viewCatalog.snapshot()
	if err != nil {
		snapshot.Discard()
		return false, err
	}
	if confirmedCatalog.Generation != catalog.Generation {
		snapshot.Discard()
		return false, nil
	}
	snapshot.Discard()
	if len(mutations) == 0 {
		return false, nil
	}
	sortViewMutations(mutations)
	if err := db.commitViewMutations(ctx, mutations); err != nil {
		return false, err
	}
	return true, nil
}

func (db *DB) degradeView(
	ctx context.Context,
	viewShortID uint32,
	reason string,
) (bool, error) {
	catalog, err := db.viewCatalog.snapshot()
	if err != nil {
		return false, err
	}
	var sourceShortIDs []uint32
	if entry, ok := catalog.Entries[viewShortID]; ok {
		sourceShortIDs = entry.TrackedSourceShortIDs
	}
	locks, err := db.lockViewLifecycleSources(ctx, sourceShortIDs)
	if err != nil {
		return false, err
	}
	defer locks.Discard()
	return db.degradeViewLocked(ctx, viewShortID, reason)
}

func (db *DB) degradeViewLocked(
	ctx context.Context,
	viewShortID uint32,
	reason string,
) (bool, error) {
	if reason == "" {
		return false, fmt.Errorf("degrade incremental view %d: reason must not be empty", viewShortID)
	}
	snapshot := db.newViewLifecycleSnapshot()
	state, found, err := readViewState(ctx, snapshot.Systemstore(), viewShortID)
	if err != nil {
		snapshot.Discard()
		return false, err
	}
	if !found {
		snapshot.Discard()
		return false, fmt.Errorf("degrade incremental view %d: state is missing", viewShortID)
	}
	if state.Lifecycle == views.ViewLifecycleDegraded &&
		state.DegradedReason == reason && state.AbandonedThrough == state.BuildEpoch {
		snapshot.Discard()
		return false, nil
	}
	state.Lifecycle = views.ViewLifecycleDegraded
	state.DegradedReason = reason
	state.AbandonedThrough = state.BuildEpoch
	state.ScanCursors = nil
	if err := incrementViewStepCount(&state, viewShortID); err != nil {
		snapshot.Discard()
		return false, err
	}
	mutation, err := encodeViewStateMutation(viewShortID, state)
	snapshot.Discard()
	if err != nil {
		return false, err
	}
	if err := db.commitViewMutations(ctx, []views.Mutation{mutation}); err != nil {
		return false, err
	}
	return true, nil
}

func reconcileViewStates(
	ctx context.Context,
	reader views.StepReader,
	markerReader corekv.Reader,
	catalog viewCatalogSnapshot,
	states map[uint32]views.ViewState,
) ([]views.Mutation, error) {
	stateIDs := sortedViewStateIDs(states)
	for _, viewShortID := range stateIDs {
		if _, live := catalog.Entries[viewShortID]; live {
			continue
		}
		state := states[viewShortID]
		if state.Lifecycle == views.ViewLifecycleDropping {
			continue
		}
		state.Lifecycle = views.ViewLifecycleDropping
		state.DegradedReason = ""
		state.ScanCursors = nil
		if err := incrementViewStepCount(&state, viewShortID); err != nil {
			return nil, err
		}
		mutation, err := encodeViewStateMutation(viewShortID, state)
		if err != nil {
			return nil, err
		}
		return []views.Mutation{mutation}, nil
	}

	viewShortIDs := sortedViewCatalogIDs(catalog.Entries)
	for _, viewShortID := range viewShortIDs {
		entry := catalog.Entries[viewShortID]
		state, found := states[viewShortID]
		if !found {
			mutation, err := encodeViewStateMutation(viewShortID, initialViewState(entry))
			if err != nil {
				return nil, err
			}
			return []views.Mutation{mutation}, nil
		}
		if state.Fingerprint != entry.Fingerprint {
			controlID, err := newViewControlID()
			if err != nil {
				return nil, err
			}
			invalidation := views.Invalidation{
				Reason:    views.InvalidationReasonDefinition,
				Timestamp: time.Now().UnixMilli(),
				Phase:     views.InvalidationPhaseReady,
			}
			value, err := views.EncodeInvalidation(invalidation)
			if err != nil {
				return nil, err
			}
			return []views.Mutation{{
				Key:   keys.NewViewInvalidationKey(viewShortID, controlID).Bytes(),
				Value: value,
			}}, nil
		}
		if state.Lifecycle != views.ViewLifecycleBuilding &&
			state.Lifecycle != views.ViewLifecycleRebuilding {
			continue
		}
		complete, err := viewBackfillComplete(state, entry)
		if err != nil {
			return nil, fmt.Errorf("activate incremental view %d: %w", viewShortID, err)
		}
		if !complete {
			continue
		}
		blocked, err := viewActivationBlocked(ctx, reader, markerReader, entry, state)
		if err != nil {
			return nil, err
		}
		if blocked {
			continue
		}
		state.Lifecycle = views.ViewLifecycleActive
		state.ScanCursors = nil
		if err := incrementViewStepCount(&state, viewShortID); err != nil {
			return nil, err
		}
		mutation, err := encodeViewStateMutation(viewShortID, state)
		if err != nil {
			return nil, err
		}
		return []views.Mutation{mutation}, nil
	}
	return nil, nil
}

func reconcileViewInvalidation(
	ctx context.Context,
	reader views.StepReader,
	catalog viewCatalogSnapshot,
	states map[uint32]views.ViewState,
	marker viewControlInvalidation,
	maxEntries int,
	maxBytes int,
) ([]views.Mutation, error) {
	if err := validateViewInvalidationCursor(marker.invalidation); err != nil {
		return nil, fmt.Errorf("incremental view invalidation %x: %w", marker.key.ControlID, err)
	}
	switch marker.invalidation.Reason {
	case views.InvalidationReasonTruncate:
		if marker.invalidation.Phase == views.InvalidationPhaseDeleting {
			marker.invalidation.Phase = views.InvalidationPhaseReady
			value, err := views.EncodeInvalidation(marker.invalidation)
			if err != nil {
				return nil, err
			}
			return []views.Mutation{{Key: marker.key.Bytes(), Value: value}}, nil
		}
		return reconcileTruncateInvalidation(
			ctx, reader, catalog, states, marker, maxEntries, maxBytes,
		)
	case views.InvalidationReasonDefinition, views.InvalidationReasonRepair:
		if marker.invalidation.Phase != views.InvalidationPhaseReady {
			return nil, fmt.Errorf("non-truncate invalidation has phase %q", marker.invalidation.Phase)
		}
		return reconcileViewScopedInvalidation(ctx, reader, catalog, states, marker)
	default:
		return nil, fmt.Errorf("unsupported invalidation reason %q", marker.invalidation.Reason)
	}
}

func reconcileViewScopedInvalidation(
	ctx context.Context,
	reader views.StepReader,
	catalog viewCatalogSnapshot,
	states map[uint32]views.ViewState,
	marker viewControlInvalidation,
) ([]views.Mutation, error) {
	viewShortID := marker.key.SubjectShortID
	entry, live := catalog.Entries[viewShortID]
	state, found := states[viewShortID]
	markerDelete := views.Mutation{Key: marker.key.Bytes(), Delete: true}
	if !live {
		if !found || state.Lifecycle == views.ViewLifecycleDropping {
			return []views.Mutation{markerDelete}, nil
		}
		state.Lifecycle = views.ViewLifecycleDropping
		state.DegradedReason = ""
		state.ScanCursors = nil
		if err := incrementViewStepCount(&state, viewShortID); err != nil {
			return nil, err
		}
		mutation, err := encodeViewStateMutation(viewShortID, state)
		if err != nil {
			return nil, err
		}
		return []views.Mutation{mutation, markerDelete}, nil
	}
	if !found {
		mutation, err := encodeViewStateMutation(viewShortID, initialViewState(entry))
		if err != nil {
			return nil, err
		}
		return []views.Mutation{mutation, markerDelete}, nil
	}
	hasCleanupWork, err := hasViewCleanupPhaseWork(ctx, reader, viewShortID, state.BuildEpoch)
	if err != nil || hasCleanupWork {
		return nil, err
	}
	hasOldWork, err := hasOldViewEpochWork(ctx, reader, viewShortID, state.BuildEpoch)
	if err != nil || hasOldWork {
		return nil, err
	}
	state, err = rebuildViewState(state, entry)
	if err != nil {
		return nil, err
	}
	mutation, err := encodeViewStateMutation(viewShortID, state)
	if err != nil {
		return nil, err
	}
	return []views.Mutation{mutation, markerDelete}, nil
}

func reconcileTruncateInvalidation(
	ctx context.Context,
	reader views.StepReader,
	catalog viewCatalogSnapshot,
	states map[uint32]views.ViewState,
	marker viewControlInvalidation,
	maxEntries int,
	maxBytes int,
) ([]views.Mutation, error) {
	if maxEntries <= 0 || maxBytes <= 0 {
		return nil, fmt.Errorf("view control limits must be positive")
	}
	dependencies := viewDependenciesForSource(catalog.Entries, marker.key.SubjectShortID)
	cursor := uint32(0)
	if marker.invalidation.DependencyCursor != nil {
		cursor = binary.BigEndian.Uint32(marker.invalidation.DependencyCursor)
	}
	first := sort.Search(len(dependencies), func(i int) bool { return dependencies[i] > cursor })
	dependencies = dependencies[first:]
	if len(dependencies) == 0 {
		return []views.Mutation{{Key: marker.key.Bytes(), Delete: true}}, nil
	}

	mutations := make([]views.Mutation, 0, min(len(dependencies)+1, maxEntries))
	for index, viewShortID := range dependencies {
		entry := catalog.Entries[viewShortID]
		state, found := states[viewShortID]
		var next views.ViewState
		var err error
		if !found {
			next = initialViewState(entry)
		} else {
			hasCleanupWork, workErr := hasViewCleanupPhaseWork(ctx, reader, viewShortID, state.BuildEpoch)
			if workErr != nil {
				return nil, workErr
			}
			if hasCleanupWork {
				break
			}
			hasOldWork, oldErr := hasOldViewEpochWork(ctx, reader, viewShortID, state.BuildEpoch)
			if oldErr != nil {
				return nil, oldErr
			}
			if hasOldWork {
				break
			}
			next, err = rebuildViewState(state, entry)
			if err != nil {
				return nil, err
			}
		}
		stateMutation, err := encodeViewStateMutation(viewShortID, next)
		if err != nil {
			return nil, err
		}

		last := index == len(dependencies)-1
		markerMutation, err := nextTruncateMarkerMutation(marker, viewShortID, last)
		if err != nil {
			return nil, err
		}
		tentative := append(append([]views.Mutation(nil), mutations...), stateMutation, markerMutation)
		if !viewControlFits(tentative, maxEntries, maxBytes) {
			if len(mutations) == 0 {
				return nil, fmt.Errorf("view %d invalidation transition exceeds control limits", viewShortID)
			}
			break
		}
		mutations = append(mutations, stateMutation)
	}
	if len(mutations) == 0 {
		return nil, nil
	}
	lastViewShortID := dependencies[len(mutations)-1]
	finished := len(mutations) == len(dependencies)
	markerMutation, err := nextTruncateMarkerMutation(marker, lastViewShortID, finished)
	if err != nil {
		return nil, err
	}
	return append(mutations, markerMutation), nil
}

func nextTruncateMarkerMutation(
	marker viewControlInvalidation,
	lastViewShortID uint32,
	finished bool,
) (views.Mutation, error) {
	if finished {
		return views.Mutation{Key: marker.key.Bytes(), Delete: true}, nil
	}
	marker.invalidation.DependencyCursor = make([]byte, 4)
	binary.BigEndian.PutUint32(marker.invalidation.DependencyCursor, lastViewShortID)
	value, err := views.EncodeInvalidation(marker.invalidation)
	if err != nil {
		return views.Mutation{}, err
	}
	return views.Mutation{Key: marker.key.Bytes(), Value: value}, nil
}

func rebuildViewState(state views.ViewState, entry viewCatalogEntry) (views.ViewState, error) {
	if state.BuildEpoch == ^uint64(0) {
		return views.ViewState{}, &views.CorruptViewStateError{
			Detail: fmt.Sprintf("view %d build epoch overflows", entry.ViewShortID),
		}
	}
	oldEpoch := state.BuildEpoch
	state.Lifecycle = views.ViewLifecycleRebuilding
	state.DegradedReason = ""
	state.Fingerprint = entry.Fingerprint
	state.BuildEpoch++
	state.AbandonedThrough = oldEpoch
	state.ScanCursors = initialViewScanCursors(entry)
	state.EvaluationErrors = 0
	if err := incrementViewStepCount(&state, entry.ViewShortID); err != nil {
		return views.ViewState{}, err
	}
	return state, nil
}

func initialViewState(entry viewCatalogEntry) views.ViewState {
	return views.ViewState{
		Version:     views.ViewStateVersion,
		Lifecycle:   views.ViewLifecycleBuilding,
		Fingerprint: entry.Fingerprint,
		BuildEpoch:  1,
		ScanCursors: initialViewScanCursors(entry),
		StepCount:   1,
	}
}

func initialViewScanCursors(entry viewCatalogEntry) map[string][]byte {
	cursors := make(map[string][]byte, len(entry.TrackedSourceShortIDs))
	for _, sourceShortID := range entry.TrackedSourceShortIDs {
		cursors[strconv.FormatUint(uint64(sourceShortID), 10)] = nil
	}
	return cursors
}

func viewBackfillComplete(state views.ViewState, entry viewCatalogEntry) (bool, error) {
	if len(state.ScanCursors) != len(entry.TrackedSourceShortIDs) {
		return false, fmt.Errorf("scan cursors do not match tracked sources")
	}
	for _, sourceShortID := range entry.TrackedSourceShortIDs {
		cursor, found := state.ScanCursors[strconv.FormatUint(uint64(sourceShortID), 10)]
		if !found {
			return false, fmt.Errorf("source %d scan cursor is missing", sourceShortID)
		}
		if cursor == nil || len(cursor) != 0 {
			return false, nil
		}
	}
	return true, nil
}

func viewActivationBlocked(
	ctx context.Context,
	reader views.StepReader,
	markerReader corekv.Reader,
	entry viewCatalogEntry,
	state views.ViewState,
) (bool, error) {
	currentWork, err := hasViewPrefix(ctx, reader, keys.NewViewWorkEpochPrefix(
		entry.ViewShortID, state.BuildEpoch,
	).Bytes())
	if err != nil || currentWork {
		return currentWork, err
	}
	dirty, err := hasDirtyForView(ctx, reader, entry.TrackedSourceShortIDs)
	if err != nil || dirty {
		return dirty, err
	}
	invalidation, err := hasAffectingViewInvalidation(
		ctx, markerReader, entry.ViewShortID, entry.TrackedSourceShortIDs,
	)
	if err != nil || invalidation {
		return invalidation, err
	}
	return hasOldViewEpochWork(ctx, reader, entry.ViewShortID, state.BuildEpoch)
}

func hasDirtyForView(
	ctx context.Context,
	reader views.StepReader,
	sourceShortIDs []uint32,
) (_ bool, err error) {
	sources := make(map[uint32]struct{}, len(sourceShortIDs))
	for _, sourceShortID := range sourceShortIDs {
		sources[sourceShortID] = struct{}{}
	}
	iterator, err := reader.Scan(ctx, keys.NewViewDirtyPrefix().Bytes())
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, iterator.Close()) }()
	for {
		hasNext, err := iterator.Next()
		if err != nil || !hasNext {
			return false, err
		}
		if _, err := keys.DecodeViewDirtyKey(iterator.Key()); err != nil {
			return false, err
		}
		entry, err := views.DecodeDirtyEntry(iterator.Value())
		if err != nil {
			return false, err
		}
		if _, affects := sources[entry.CollectionShortID]; affects {
			return true, nil
		}
	}
}

func hasViewCleanupPhaseWork(
	ctx context.Context,
	reader views.StepReader,
	viewShortID uint32,
	epoch uint64,
) (_ bool, err error) {
	iterator, err := reader.Scan(ctx, keys.NewViewWorkKindPrefix(
		viewShortID, epoch, keys.ViewWorkContinuation,
	).Bytes())
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, iterator.Close()) }()
	for {
		hasNext, err := iterator.Next()
		if err != nil || !hasNext {
			return false, err
		}
		key, err := keys.DecodeViewWorkKey(iterator.Key())
		if err != nil || key.ViewShortID != viewShortID || key.Epoch != epoch ||
			key.Kind != keys.ViewWorkContinuation {
			if err == nil {
				err = fmt.Errorf("unexpected incremental view continuation key")
			}
			return false, err
		}
		continuation, err := views.DecodeContinuation(key.WorkID, iterator.Value())
		if err != nil {
			return false, &views.CorruptViewStateError{Detail: fmt.Sprintf(
				"decode continuation work %x: %v", iterator.Key(), err,
			)}
		}
		if continuation.Kind == views.ContinuationGroup &&
			continuation.Group.Phase == views.GroupWorkCleanup {
			return true, nil
		}
	}
}

func viewInvalidationAffects(
	viewShortID uint32,
	sourceShortIDs []uint32,
	key keys.ViewInvalidationKey,
	invalidation views.Invalidation,
) bool {
	switch invalidation.Reason {
	case views.InvalidationReasonDefinition, views.InvalidationReasonRepair:
		return key.SubjectShortID == viewShortID
	case views.InvalidationReasonTruncate:
		for _, sourceShortID := range sourceShortIDs {
			if key.SubjectShortID == sourceShortID {
				return true
			}
		}
	}
	return false
}

func firstViewControlInvalidation(
	ctx context.Context,
	reader corekv.Reader,
) (viewControlInvalidation, bool, error) {
	iterator, err := reader.Iterator(ctx, corekv.IterOptions{Prefix: keys.NewViewInvalidationPrefix().Bytes()})
	if err != nil {
		return viewControlInvalidation{}, false, err
	}
	hasNext, nextErr := iterator.Next()
	if nextErr != nil || !hasNext {
		return viewControlInvalidation{}, false, errors.Join(nextErr, iterator.Close())
	}
	value, err := iterator.Value()
	if err != nil {
		return viewControlInvalidation{}, false, errors.Join(err, iterator.Close())
	}
	invalidation, err := views.DecodeInvalidation(value)
	if err != nil {
		return viewControlInvalidation{}, false, errors.Join(err, iterator.Close())
	}
	key, err := keys.DecodeViewInvalidationKey(iterator.Key())
	return viewControlInvalidation{key: key, invalidation: invalidation}, true, errors.Join(err, iterator.Close())
}

func validateViewInvalidationCursor(invalidation views.Invalidation) error {
	if invalidation.Reason != views.InvalidationReasonTruncate {
		if invalidation.DependencyCursor != nil {
			return fmt.Errorf("non-truncate dependency cursor must be nil")
		}
		return nil
	}
	if invalidation.Phase == views.InvalidationPhaseDeleting && invalidation.DependencyCursor != nil {
		return fmt.Errorf("deleting truncate dependency cursor must be nil")
	}
	if invalidation.DependencyCursor == nil {
		return nil
	}
	if len(invalidation.DependencyCursor) != 4 {
		return fmt.Errorf("truncate dependency cursor must be nil or exactly four bytes")
	}
	if binary.BigEndian.Uint32(invalidation.DependencyCursor) == 0 {
		return fmt.Errorf("truncate dependency cursor view ID must be nonzero")
	}
	return nil
}

func readAllViewStates(
	ctx context.Context,
	reader corekv.Reader,
) (states map[uint32]views.ViewState, err error) {
	iterator, err := reader.Iterator(ctx, corekv.IterOptions{Prefix: keys.NewViewStatePrefix().Bytes()})
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, iterator.Close()) }()
	states = make(map[uint32]views.ViewState)
	for {
		hasNext, err := iterator.Next()
		if err != nil || !hasNext {
			return states, err
		}
		key, err := keys.DecodeViewStateKey(iterator.Key())
		if err != nil {
			return nil, err
		}
		value, err := iterator.Value()
		if err != nil {
			return nil, err
		}
		state, err := views.DecodeViewState(value)
		if err != nil {
			return nil, fmt.Errorf("decode incremental view %d state: %w", key.ViewShortID, err)
		}
		states[key.ViewShortID] = state
	}
}

func readViewState(
	ctx context.Context,
	reader corekv.Reader,
	viewShortID uint32,
) (views.ViewState, bool, error) {
	value, err := reader.Get(ctx, keys.NewViewStateKey(viewShortID).Bytes())
	if errors.Is(err, corekv.ErrNotFound) {
		return views.ViewState{}, false, nil
	}
	if err != nil {
		return views.ViewState{}, false, err
	}
	state, err := views.DecodeViewState(value)
	if err != nil {
		return views.ViewState{}, false, fmt.Errorf("decode incremental view %d state: %w", viewShortID, err)
	}
	return state, true, nil
}

func encodeViewStateMutation(viewShortID uint32, state views.ViewState) (views.Mutation, error) {
	value, err := views.EncodeViewState(state)
	if err != nil {
		return views.Mutation{}, fmt.Errorf("encode incremental view %d state: %w", viewShortID, err)
	}
	return views.Mutation{Key: keys.NewViewStateKey(viewShortID).Bytes(), Value: value}, nil
}

func incrementViewStepCount(state *views.ViewState, viewShortID uint32) error {
	if state.StepCount == ^uint64(0) {
		return &views.CorruptViewStateError{
			Detail: fmt.Sprintf("view %d step count overflows", viewShortID),
		}
	}
	state.StepCount++
	return nil
}

func viewDependenciesForSource(entries map[uint32]viewCatalogEntry, sourceShortID uint32) []uint32 {
	dependencies := make([]uint32, 0)
	for viewShortID, entry := range entries {
		for _, trackedSourceShortID := range entry.TrackedSourceShortIDs {
			if trackedSourceShortID == sourceShortID {
				dependencies = append(dependencies, viewShortID)
				break
			}
		}
	}
	sort.Slice(dependencies, func(i, j int) bool { return dependencies[i] < dependencies[j] })
	return dependencies
}

func sortedViewCatalogIDs(entries map[uint32]viewCatalogEntry) []uint32 {
	ids := make([]uint32, 0, len(entries))
	for viewShortID := range entries {
		ids = append(ids, viewShortID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func sortedViewStateIDs(states map[uint32]views.ViewState) []uint32 {
	ids := make([]uint32, 0, len(states))
	for viewShortID := range states {
		ids = append(ids, viewShortID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func viewControlFits(mutations []views.Mutation, maxEntries int, maxBytes int) bool {
	if len(mutations) > maxEntries {
		return false
	}
	bytes := 0
	for _, mutation := range mutations {
		bytes += len(mutation.Key) + len(mutation.Value)
		if bytes > maxBytes {
			return false
		}
	}
	return true
}

func sortViewMutations(mutations []views.Mutation) {
	sort.Slice(mutations, func(i, j int) bool {
		return string(mutations[i].Key) < string(mutations[j].Key)
	})
}

func hasViewPrefix(ctx context.Context, reader views.StepReader, prefix []byte) (bool, error) {
	iterator, err := reader.Scan(ctx, prefix)
	if err != nil {
		return false, err
	}
	hasNext, nextErr := iterator.Next()
	return hasNext, errors.Join(nextErr, iterator.Close())
}

func (db *DB) newViewLifecycleSnapshot() *datastore.BasicTxn {
	return datastore.NewTxnFrom(
		db.rootstore,
		db.lockSet,
		db.previousTxnID.Add(1),
		true,
		db.blockStoreChunkSize,
	)
}

func (db *DB) lockViewLifecycleSources(
	ctx context.Context,
	sourceShortIDs []uint32,
) (*viewStepLocks, error) {
	return db.lockViewStepCollections(ctx, sourceShortIDs)
}
