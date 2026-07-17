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
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/sourcenetwork/corelog"
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/event"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/views"
)

const (
	defaultViewWorkerMaxEntries = 100
	defaultViewWorkerMaxBytes   = 4 << 20
	defaultViewWorkerSlice      = 25 * time.Millisecond
	defaultViewWorkerPoll       = time.Second
	defaultViewWorkerMinRetry   = 10 * time.Millisecond
	defaultViewWorkerMaxRetry   = time.Second
)

type viewWorkerConfig struct {
	MaxEntries   int
	MaxBytes     int
	Slice        time.Duration
	PollInterval time.Duration
}

func defaultViewWorkerConfig() viewWorkerConfig {
	return viewWorkerConfig{
		MaxEntries:   defaultViewWorkerMaxEntries,
		MaxBytes:     defaultViewWorkerMaxBytes,
		Slice:        defaultViewWorkerSlice,
		PollInterval: defaultViewWorkerPoll,
	}
}

type viewWorkerCommand struct {
	result chan error
}

type viewStepFailure struct {
	viewShortID uint32
	err         error
}

func (e *viewStepFailure) Error() string {
	return fmt.Sprintf("incremental view %d step failed: %v", e.viewShortID, e.err)
}

func (e *viewStepFailure) Unwrap() error { return e.err }

type viewWorker struct {
	db     *DB
	config viewWorkerConfig

	wake     chan struct{}
	commands chan viewWorkerCommand
	progress chan struct{}

	subscription      event.Subscription
	nextContinuations uint32
	nextRows          uint32
	nextBackfill      uint32
	nextGC            uint32
	failureView       uint32
	failureText       string
	failureCount      int

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	ready  chan struct{}

	stopOnce sync.Once
}

func newViewWorker(db *DB, config viewWorkerConfig) (*viewWorker, error) {
	subscription, err := db.events.Subscribe(event.UpdateName)
	if err != nil {
		return nil, fmt.Errorf("subscribe view worker to database updates: %w", err)
	}
	ctx, cancel := context.WithCancel(db.ctx)
	return &viewWorker{
		db:           db,
		config:       config,
		wake:         make(chan struct{}, 1),
		commands:     make(chan viewWorkerCommand),
		progress:     make(chan struct{}, 1),
		subscription: subscription,
		ctx:          ctx,
		cancel:       cancel,
		done:         make(chan struct{}),
		ready:        make(chan struct{}),
	}, nil
}

func (w *viewWorker) start() {
	go w.loop()
	<-w.ready
}

func (w *viewWorker) stop() {
	w.stopOnce.Do(func() {
		w.cancel()
		<-w.done
	})
}

func (w *viewWorker) signal() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *viewWorker) barrier(ctx context.Context) error {
	command := viewWorkerCommand{result: make(chan error, 1)}
	select {
	case w.commands <- command:
	case <-ctx.Done():
		return ctx.Err()
	case <-w.ctx.Done():
		return w.ctx.Err()
	}
	select {
	case err := <-command.result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-w.ctx.Done():
		return w.ctx.Err()
	}
}

func (w *viewWorker) loop() {
	defer close(w.done)
	defer w.db.events.Unsubscribe(w.subscription)
	close(w.ready)

	ticker := time.NewTicker(w.config.PollInterval)
	defer ticker.Stop()
	pending := make([]viewWorkerCommand, 0)
	run := true
	var retry <-chan time.Time
	var retryDelay time.Duration
	for {
		if run {
			select {
			case command := <-w.commands:
				pending = append(pending, command)
			default:
			}

			progressed, err := w.step(w.ctx)
			w.notifyProgress()
			if err != nil {
				if w.ctx.Err() != nil {
					completeViewWorkerCommands(pending, w.ctx.Err())
					return
				}
				handled, handleErr := w.degradeRepeatableFailure(w.ctx, err)
				if handleErr != nil {
					err = errors.Join(err, handleErr)
				} else if handled {
					retryDelay = 0
					continue
				}
				log.ErrorE("incremental view worker step failed", err)
				completeViewWorkerCommands(pending, err)
				pending = pending[:0]
				if retryDelay == 0 {
					retryDelay = defaultViewWorkerMinRetry
				} else {
					retryDelay = min(retryDelay*2, defaultViewWorkerMaxRetry)
				}
				retry = time.After(retryDelay)
				run = false
			} else if progressed {
				w.resetFailure()
				retryDelay = 0
				continue
			} else {
				w.resetFailure()
				retryDelay = 0
				completeViewWorkerCommands(pending, nil)
				pending = pending[:0]
				run = false
			}
		}

		select {
		case <-w.ctx.Done():
			completeViewWorkerCommands(pending, w.ctx.Err())
			return
		case command := <-w.commands:
			pending = append(pending, command)
			run = retry == nil
		case <-w.wake:
			run = retry == nil
		case _, ok := <-w.subscription.Message():
			if !ok {
				err := errors.New("view worker event subscription closed")
				completeViewWorkerCommands(pending, err)
				return
			}
			run = retry == nil
		case <-ticker.C:
			run = retry == nil
		case <-retry:
			retry = nil
			run = true
		}
	}
}

func completeViewWorkerCommands(commands []viewWorkerCommand, err error) {
	for _, command := range commands {
		command.result <- err
	}
}

func (w *viewWorker) notifyProgress() {
	select {
	case w.progress <- struct{}{}:
	default:
	}
}
func (w *viewWorker) resetFailure() {
	w.failureView = 0
	w.failureText = ""
	w.failureCount = 0
}

func (w *viewWorker) degradeRepeatableFailure(ctx context.Context, stepErr error) (bool, error) {
	var failure *viewStepFailure
	if !errors.As(stepErr, &failure) || failure.viewShortID == 0 || failure.err == nil {
		w.resetFailure()
		return false, nil
	}
	text := failure.err.Error()
	if w.failureView != failure.viewShortID || w.failureText != text {
		w.failureView = failure.viewShortID
		w.failureText = text
		w.failureCount = 1
	} else {
		w.failureCount++
	}
	if w.failureCount < 3 {
		return false, nil
	}
	w.resetFailure()
	_, err := w.db.degradeView(ctx, failure.viewShortID, failure.Error())
	return err == nil, err
}

func (w *viewWorker) step(ctx context.Context) (bool, error) {
	progressed := false
	var stepErr error

	if laneProgressed, err := w.db.stepViewControl(ctx); err != nil {
		stepErr = errors.Join(stepErr, err)
	} else if laneProgressed {
		progressed = true
	}
	if laneProgressed, err := w.db.stepViewDrain(ctx, w, views.StepModeTransitionsOnly); err != nil {
		stepErr = errors.Join(stepErr, err)
	} else if laneProgressed {
		progressed = true
	}
	if laneProgressed, err := w.db.stepViewDrain(ctx, w, views.StepModeContinuationsOnly); err != nil {
		stepErr = errors.Join(stepErr, err)
	} else if laneProgressed {
		progressed = true
	}
	if laneProgressed, err := w.db.stepViewDrain(ctx, w, views.StepModeRowsOnly); err != nil {
		stepErr = errors.Join(stepErr, err)
	} else if laneProgressed {
		progressed = true
	}
	if laneProgressed, err := w.db.stepViewBackfill(ctx, w); err != nil {
		stepErr = errors.Join(stepErr, err)
	} else if laneProgressed {
		progressed = true
	}
	if laneProgressed, err := w.db.stepViewGC(ctx, w); err != nil {
		stepErr = errors.Join(stepErr, err)
	} else if laneProgressed {
		progressed = true
	}
	return progressed, stepErr
}

func (w *viewWorker) newViewReadTxn() *datastore.BasicTxn {
	return datastore.NewTxnFrom(
		w.db.rootstore,
		w.db.lockSet,
		w.db.previousTxnID.Add(1),
		true,
		w.db.blockStoreChunkSize,
	)
}

type viewStepLocks struct {
	db      *DB
	txn     *datastore.TxnShim
	release sync.Once
}

func (l *viewStepLocks) Discard() {
	l.txn.Discard()
	l.release.Do(l.db.viewTxnGate.Unlock)
}

// lockViewCollections acquires collection read locks in stable order.
func (w *viewWorker) lockViewCollections(
	ctx context.Context,
	collectionShortIDs []uint32,
) (*viewStepLocks, error) {
	return w.db.lockViewStepCollections(ctx, collectionShortIDs)
}

func (db *DB) lockViewStepCollections(
	ctx context.Context,
	collectionShortIDs []uint32,
) (*viewStepLocks, error) {
	acquired := db.viewTxnGate.TryLock()
	if !acquired {
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for !acquired {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-ticker.C:
				acquired = db.viewTxnGate.TryLock()
			}
		}
	}
	ids := append([]uint32(nil), collectionShortIDs...)
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	shim := datastore.NewTxnShim(db.previousTxnID.Add(1))
	var previous uint32
	for index, collectionShortID := range ids {
		if collectionShortID == 0 || (index != 0 && collectionShortID == previous) {
			continue
		}
		db.lockSet.CollectionRLock(shim, collectionShortID)
		previous = collectionShortID
	}
	return &viewStepLocks{db: db, txn: shim}, nil
}

func (db *DB) stepViewDrain(ctx context.Context, worker *viewWorker, mode views.StepMode) (bool, error) {
	catalog, err := db.viewCatalog.snapshot()
	if err != nil {
		return false, err
	}

	discoveryTxn := worker.newViewReadTxn()
	runnable, err := readRunnableViewPlans(ctx, discoveryTxn, catalog)
	if err != nil {
		discoveryTxn.Discard()
		return false, err
	}

	var selectedView uint32
	var collectionShortIDs []uint32
	var dirtyCollections []uint32
	var found bool
	switch mode {
	case views.StepModeTransitionsOnly:
		dirtyCollections, found, err = discoverOldestDirtyGroupCollections(ctx, discoveryTxn)
		if err != nil {
			discoveryTxn.Discard()
			return false, err
		}
		if !found {
			discoveryTxn.Discard()
			return false, nil
		}
		collectionShortIDs = append(collectionShortIDs, dirtyCollections...)
	case views.StepModeContinuationsOnly:
		selectedView, err = selectRunnableContinuationView(
			ctx, discoveryTxn, runnable, worker.nextContinuations,
		)
		if err != nil {
			discoveryTxn.Discard()
			return false, err
		}
		if selectedView == 0 {
			discoveryTxn.Discard()
			return false, nil
		}
		for collectionShortID := range catalog.Entries[selectedView].SourceDefinitions {
			collectionShortIDs = append(collectionShortIDs, collectionShortID)
		}
	case views.StepModeRowsOnly:
		selectedView, err = selectRunnableRowView(ctx, discoveryTxn, runnable, worker.nextRows)
		if err != nil {
			discoveryTxn.Discard()
			return false, err
		}
		if selectedView == 0 {
			discoveryTxn.Discard()
			return false, nil
		}
		for collectionShortID := range catalog.Entries[selectedView].SourceDefinitions {
			collectionShortIDs = append(collectionShortIDs, collectionShortID)
		}
	default:
		discoveryTxn.Discard()
		return false, fmt.Errorf("unsupported production view drain mode %d", mode)
	}
	discoveryTxn.Discard()

	lockTxn, err := worker.lockViewCollections(ctx, collectionShortIDs)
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
	currentRunnable, err := readRunnableViewPlans(ctx, processingTxn, currentCatalog)
	if err != nil {
		processingTxn.Discard()
		return false, err
	}
	var cleanupPlans []views.RunnablePlan
	if mode == views.StepModeTransitionsOnly {
		cleanupPlans, err = readCleanupViewPlans(ctx, processingTxn)
		if err != nil {
			processingTxn.Discard()
			return false, err
		}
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

	allowOrphanCleanup := false
	plans := currentRunnable
	if mode == views.StepModeRowsOnly || mode == views.StepModeContinuationsOnly {
		plan, ok := runnablePlanByID(currentRunnable, selectedView)
		if !ok {
			processingTxn.Discard()
			worker.signal()
			return false, nil
		}
		plans = []views.RunnablePlan{plan}
	} else {
		allowOrphanCleanup = !hasRunnableDependency(currentCatalog, currentRunnable, dirtyCollections)
	}

	sources := sourceDefinitionsForPlans(currentCatalog, plans)
	reader := newViewStepReader(db, processingTxn, sources)
	result, err := views.DrainStep(ctx, views.StepRequest{
		Reader:             reader,
		Mode:               mode,
		Plans:              plans,
		CleanupPlans:       cleanupPlans,
		AllowOrphanCleanup: allowOrphanCleanup,
		Budget: views.StepBudget{
			MaxEntries:   worker.config.MaxEntries,
			MaxBytes:     worker.config.MaxBytes,
			SoftDeadline: time.Now().Add(worker.config.Slice),
		},
	})
	processingTxn.Discard()
	if err != nil {
		var oversized *views.StepUnitTooLargeError
		if errors.As(err, &oversized) && oversized.ViewShortID != 0 {
			return db.degradeViewLocked(ctx, oversized.ViewShortID, oversized.Error())
		}
		var attributed *views.ViewStepError
		if errors.As(err, &attributed) && attributed.ViewShortID != 0 {
			return false, &viewStepFailure{viewShortID: attributed.ViewShortID, err: attributed.Err}
		}
		if (mode == views.StepModeRowsOnly || mode == views.StepModeContinuationsOnly) &&
			selectedView != 0 && errors.Is(err, views.ErrCorruptViewState) {
			return false, &viewStepFailure{viewShortID: selectedView, err: err}
		}
		return false, err
	}
	if result.SoftDeadlineExceeded && result.CompletedEntries == 0 {
		log.Info(
			"incremental view worker exceeded soft slice",
			corelog.Any("Mode", mode),
			corelog.Any("CompletedEntries", result.CompletedEntries),
		)
	}
	if len(result.Mutations) == 0 {
		return false, nil
	}
	if err := db.commitViewMutations(ctx, result.Mutations); err != nil {
		return false, err
	}
	if mode == views.StepModeRowsOnly {
		worker.nextRows = selectedView
	}
	if mode == views.StepModeContinuationsOnly {
		worker.nextContinuations = selectedView
	}
	return true, nil
}

func readCleanupViewPlans(
	ctx context.Context,
	txn *datastore.BasicTxn,
) ([]views.RunnablePlan, error) {
	iter, err := newViewStepReader(nil, txn, nil).Scan(ctx, keys.NewViewStatePrefix().Bytes())
	if err != nil {
		return nil, err
	}
	var plans []views.RunnablePlan
	for {
		hasNext, nextErr := iter.Next()
		if nextErr != nil {
			return nil, errors.Join(nextErr, iter.Close())
		}
		if !hasNext {
			if closeErr := iter.Close(); closeErr != nil {
				return nil, closeErr
			}
			break
		}
		stateKey, err := keys.DecodeViewStateKey(iter.Key())
		if err != nil {
			return nil, errors.Join(fmt.Errorf("decode cleanup view state key: %w", err), iter.Close())
		}
		state, err := views.DecodeViewState(iter.Value())
		if err != nil {
			return nil, errors.Join(
				fmt.Errorf("decode cleanup view %d state: %w", stateKey.ViewShortID, err),
				iter.Close(),
			)
		}
		stateCopy := state
		plans = append(plans, views.RunnablePlan{
			ViewShortID: stateKey.ViewShortID,
			Epoch:       state.BuildEpoch,
			State:       &stateCopy,
		})
	}
	sort.Slice(plans, func(i, j int) bool { return plans[i].ViewShortID < plans[j].ViewShortID })
	return plans, nil
}

func readRunnableViewPlans(
	ctx context.Context,
	txn *datastore.BasicTxn,
	catalog viewCatalogSnapshot,
) ([]views.RunnablePlan, error) {
	iter, err := newViewStepReader(nil, txn, nil).Scan(ctx, keys.NewViewStatePrefix().Bytes())
	if err != nil {
		return nil, err
	}
	plans := make([]views.RunnablePlan, 0, len(catalog.Entries))
	for {
		hasNext, nextErr := iter.Next()
		if nextErr != nil {
			return nil, errors.Join(nextErr, iter.Close())
		}
		if !hasNext {
			if closeErr := iter.Close(); closeErr != nil {
				return nil, closeErr
			}
			break
		}
		stateKey, err := keys.DecodeViewStateKey(iter.Key())
		if err != nil {
			return nil, errors.Join(fmt.Errorf("decode view state key: %w", err), iter.Close())
		}
		encoded := iter.Value()
		state, err := views.DecodeViewState(encoded)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("decode view %d state: %w", stateKey.ViewShortID, err), iter.Close())
		}
		entry, ok := catalog.Entries[stateKey.ViewShortID]
		if !ok || state.Fingerprint != entry.Fingerprint {
			continue
		}
		switch state.Lifecycle {
		case views.ViewLifecycleBuilding, views.ViewLifecycleRebuilding, views.ViewLifecycleActive:
		default:
			continue
		}
		stateCopy := state
		plans = append(plans, views.RunnablePlan{
			ViewShortID: stateKey.ViewShortID,
			Epoch:       state.BuildEpoch,
			Plan:        entry.Plan,
			State:       &stateCopy,
		})
	}
	sort.Slice(plans, func(i, j int) bool { return plans[i].ViewShortID < plans[j].ViewShortID })
	return plans, nil
}

func discoverOldestDirtyGroupCollections(
	ctx context.Context,
	txn *datastore.BasicTxn,
) ([]uint32, bool, error) {
	iter, err := newViewStepReader(nil, txn, nil).Scan(ctx, keys.NewViewDirtyPrefix().Bytes())
	if err != nil {
		return nil, false, err
	}
	var sequence uint64
	var captureGroupID [16]byte
	var groupSize uint32
	collections := make([]uint32, 0)
	for {
		hasNext, nextErr := iter.Next()
		if nextErr != nil {
			return nil, false, errors.Join(nextErr, iter.Close())
		}
		if !hasNext {
			if closeErr := iter.Close(); closeErr != nil {
				return nil, false, closeErr
			}
			return collections, len(collections) != 0, nil
		}
		dirtyKey, err := keys.DecodeViewDirtyKey(iter.Key())
		if err != nil {
			return nil, false, errors.Join(fmt.Errorf("decode oldest dirty group key: %w", err), iter.Close())
		}
		if len(collections) != 0 && dirtyKey.Sequence != sequence {
			return collections, true, iter.Close()
		}
		encoded := iter.Value()
		dirty, err := views.DecodeDirtyEntry(encoded)
		if err != nil {
			return nil, false, errors.Join(err, iter.Close())
		}
		if len(collections) == 0 {
			sequence = dirtyKey.Sequence
			captureGroupID = dirty.CaptureGroupID
			groupSize = dirty.GroupSize
		} else if dirty.CaptureGroupID != captureGroupID || dirty.GroupSize != groupSize {
			return nil, false, errors.Join(
				fmt.Errorf("dirty sequence %d contains inconsistent capture groups", sequence),
				iter.Close(),
			)
		}
		collections = append(collections, dirty.CollectionShortID)
	}
}

func selectRunnableContinuationView(
	ctx context.Context,
	txn *datastore.BasicTxn,
	plans []views.RunnablePlan,
	after uint32,
) (uint32, error) {
	candidates := make([]uint32, 0, len(plans))
	reader := newViewStepReader(nil, txn, nil)
	for _, plan := range plans {
		iterator, err := reader.Scan(
			ctx,
			keys.NewViewWorkKindPrefix(
				plan.ViewShortID, plan.Epoch, keys.ViewWorkContinuation,
			).Bytes(),
		)
		if err != nil {
			return 0, err
		}
		hasAffected := false
		for {
			hasNext, nextErr := iterator.Next()
			if nextErr != nil || !hasNext {
				closeErr := iterator.Close()
				if nextErr != nil || closeErr != nil {
					return 0, errors.Join(nextErr, closeErr)
				}
				break
			}
			key, decodeErr := keys.DecodeViewWorkKey(iterator.Key())
			if decodeErr == nil && (key.ViewShortID != plan.ViewShortID || key.Epoch != plan.Epoch ||
				key.Kind != keys.ViewWorkContinuation) {
				decodeErr = fmt.Errorf("unexpected continuation key namespace")
			}
			if decodeErr != nil {
				closeErr := iterator.Close()
				return 0, &viewStepFailure{viewShortID: plan.ViewShortID, err: errors.Join(
					&views.CorruptViewStateError{Detail: fmt.Sprintf(
						"decode continuation key %x: %v", iterator.Key(), decodeErr,
					)},
					closeErr,
				)}
			}
			continuation, decodeErr := views.DecodeContinuation(key.WorkID, iterator.Value())
			if decodeErr != nil {
				closeErr := iterator.Close()
				return 0, &viewStepFailure{viewShortID: plan.ViewShortID, err: errors.Join(
					&views.CorruptViewStateError{Detail: fmt.Sprintf(
						"decode continuation %x: %v", iterator.Key(), decodeErr,
					)},
					closeErr,
				)}
			}
			if continuation.Kind == views.ContinuationAffected {
				hasAffected = true
			}
		}
		if hasAffected {
			candidates = append(candidates, plan.ViewShortID)
		}
	}
	if len(candidates) == 0 {
		return 0, nil
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i] < candidates[j] })
	index := sort.Search(len(candidates), func(index int) bool { return candidates[index] > after })
	if index == len(candidates) {
		index = 0
	}
	return candidates[index], nil
}

func selectRunnableRowView(
	ctx context.Context,
	txn *datastore.BasicTxn,
	plans []views.RunnablePlan,
	after uint32,
) (uint32, error) {
	candidates := make([]uint32, 0, len(plans))
	for _, plan := range plans {
		iter, err := newViewStepReader(nil, txn, nil).Scan(
			ctx,
			keys.NewViewWorkKindPrefix(plan.ViewShortID, plan.Epoch, keys.ViewWorkRow).Bytes(),
		)
		if err != nil {
			return 0, err
		}
		hasNext, nextErr := iter.Next()
		closeErr := iter.Close()
		if nextErr != nil || closeErr != nil {
			return 0, errors.Join(nextErr, closeErr)
		}
		if hasNext {
			candidates = append(candidates, plan.ViewShortID)
		}
	}
	if len(candidates) == 0 {
		return 0, nil
	}
	index := sort.Search(len(candidates), func(index int) bool { return candidates[index] > after })
	if index == len(candidates) {
		index = 0
	}
	return candidates[index], nil
}

func runnablePlanByID(plans []views.RunnablePlan, viewShortID uint32) (views.RunnablePlan, bool) {
	index := sort.Search(len(plans), func(index int) bool { return plans[index].ViewShortID >= viewShortID })
	if index == len(plans) || plans[index].ViewShortID != viewShortID {
		return views.RunnablePlan{}, false
	}
	return plans[index], true
}

func hasRunnableDependency(
	catalog viewCatalogSnapshot,
	plans []views.RunnablePlan,
	collectionShortIDs []uint32,
) bool {
	for _, plan := range plans {
		entry := catalog.Entries[plan.ViewShortID]
		for _, tracked := range entry.TrackedSourceShortIDs {
			for _, collectionShortID := range collectionShortIDs {
				if tracked == collectionShortID {
					return true
				}
			}
		}
	}
	return false
}

func sourceDefinitionsForPlans(
	catalog viewCatalogSnapshot,
	plans []views.RunnablePlan,
) map[uint32]client.CollectionVersion {
	sources := make(map[uint32]client.CollectionVersion)
	for _, plan := range plans {
		for collectionShortID, definition := range catalog.Entries[plan.ViewShortID].SourceDefinitions {
			sources[collectionShortID] = definition
		}
	}
	return sources
}
