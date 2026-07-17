// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package views

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"time"

	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/defradb/internal/dataflow"
	"github.com/sourcenetwork/defradb/internal/keys"
)

// StepIterator walks raw engine keys from one snapshot. Key and Value may be
// reused by the implementation after the next call to Next.
type StepIterator interface {
	Next() (bool, error)
	Key() []byte
	Value() []byte
	Close() error
}

// StepReader is the complete read side of one snapshot-consistent drain step.
// ReadDocument returns a normalized document aligned to the source schema.
type StepReader interface {
	Get(ctx context.Context, key []byte) (value []byte, found bool, err error)
	Scan(ctx context.Context, prefix []byte) (StepIterator, error)
	ReadDocument(
		ctx context.Context,
		collectionShortID uint32,
		docShortID uint64,
	) (doc core.Doc, found bool, err error)
}

type stepRangeReader interface {
	ScanRange(ctx context.Context, start, end []byte) (StepIterator, error)
}

// RunnablePlan binds a compiled plan to its persistent view namespace. State
// optionally enables lifecycle accounting; Epoch remains available to callers
// that do not yet have a lifecycle record.
type RunnablePlan struct {
	ViewShortID uint32
	Epoch       uint64
	State       *ViewState
	Plan        *Plan
}

// StepBudget bounds a returned mutation batch. Zero hard caps are unlimited.
type StepBudget struct {
	MaxEntries   int
	MaxBytes     int
	SoftDeadline time.Time
}

// StepMode selects which durable work families a drain step may process.
type StepMode uint8

const (
	// StepModeAll preserves the default dirty-then-continuation-then-row drain behavior.
	StepModeAll StepMode = iota
	// StepModeTransitionsOnly processes dirty transitions and their cleanup only.
	StepModeTransitionsOnly
	// StepModeContinuationsOnly processes affected-row continuations only.
	StepModeContinuationsOnly
	// StepModeRowsOnly processes queued rows for the supplied plans only.
	StepModeRowsOnly
)

// StepRequest contains all state needed by one pure drain step.
type StepRequest struct {
	Reader             StepReader
	Mode               StepMode
	Plans              []RunnablePlan
	CleanupPlans       []RunnablePlan
	AllowOrphanCleanup bool
	Budget             StepBudget
}

// Mutation is one blind engine-state put or delete. Delete distinguishes an
// empty put from a deletion.
type Mutation struct {
	Key    []byte
	Value  []byte
	Delete bool
}

// StepResult is an atomic commit proposal. Mutations are unique and sorted by
// key; MutationBytes is their exact encoded key-plus-value cost.
type StepResult struct {
	Mutations            []Mutation
	CompletedEntries     int
	MutationBytes        int
	SoftDeadlineExceeded bool
}

// ErrCorruptViewState classifies malformed or inconsistent durable engine state.
var ErrCorruptViewState = errors.New("corrupt view state")

// CorruptViewStateError identifies durable state that cannot be replayed safely.
type CorruptViewStateError struct {
	Detail string
}

func (e *CorruptViewStateError) Error() string {
	return "corrupt view state: " + e.Detail
}

func (e *CorruptViewStateError) Unwrap() error {
	return ErrCorruptViewState
}

// ViewStepError attributes a replay-safe failure to one materialized view.
type ViewStepError struct {
	ViewShortID uint32
	Err         error
}

func (e *ViewStepError) Error() string {
	return fmt.Sprintf("view %d step failed: %v", e.ViewShortID, e.Err)
}

func (e *ViewStepError) Unwrap() error { return e.Err }

func attributeViewCorruption(viewShortID uint32, err error) error {
	var attributed *ViewStepError
	if errors.As(err, &attributed) || !errors.Is(err, ErrCorruptViewState) {
		return err
	}
	return &ViewStepError{ViewShortID: viewShortID, Err: err}
}

// StepUnitTooLargeError reports a first indivisible unit that cannot fit a hard
// byte budget. No mutations accompany this error.
type StepUnitTooLargeError struct {
	Kind          string
	ViewShortID   uint32
	Epoch         uint64
	Sequence      uint64
	DocShortID    uint64
	RowKey        []byte
	RequiredBytes int
	MaxBytes      int
}

func (e *StepUnitTooLargeError) Error() string {
	return fmt.Sprintf(
		"view drain %s unit requires %d bytes, maximum is %d",
		e.Kind,
		e.RequiredBytes,
		e.MaxBytes,
	)
}

func corruptf(format string, args ...any) error {
	return &CorruptViewStateError{Detail: fmt.Sprintf(format, args...)}
}

// DrainStep transforms one snapshot into a bounded atomic mutation batch. It
// never closes the reader or commits; the caller must discard the snapshot and
// blindly commit every returned mutation together.
func DrainStep(ctx context.Context, request StepRequest) (StepResult, error) {
	plans, err := validateStepRequest(request)
	if err != nil {
		return StepResult{}, err
	}
	cleanupPlans, err := validateCleanupPlans(request.CleanupPlans)
	if err != nil {
		return StepResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return StepResult{}, err
	}
	if deadlineReached(request.Budget.SoftDeadline) {
		return StepResult{SoftDeadlineExceeded: true}, nil
	}

	managedViews, err := validateLifecycleStates(ctx, request.Reader, plans)
	if err != nil {
		return StepResult{}, err
	}
	overlay := newStagedOverlay(request.Reader)
	runner := unitRunner{
		ctx:          ctx,
		overlay:      overlay,
		budget:       request.Budget,
		managedViews: managedViews,
		countedViews: make(map[uint32]struct{}),
	}

	assemblyEligible := request.Mode == StepModeRowsOnly
	if request.Mode == StepModeAll || request.Mode == StepModeTransitionsOnly {
		group, err := discoverDirtyGroup(ctx, overlay)
		if err != nil {
			return StepResult{}, err
		}
		assemblyEligible = true
		if group != nil {
			assemblyEligible, err = processDirtyGroup(
				ctx,
				&runner,
				plans,
				cleanupPlans,
				*group,
				request.AllowOrphanCleanup,
			)
			if err != nil {
				return StepResult{}, err
			}
		}
	}
	if request.Mode == StepModeAll || request.Mode == StepModeContinuationsOnly {
		if err := processAffectedWork(ctx, &runner, plans); err != nil {
			return StepResult{}, err
		}
	}
	if (request.Mode == StepModeAll && assemblyEligible) || request.Mode == StepModeRowsOnly {
		if err := processRowWork(ctx, &runner, plans); err != nil {
			return StepResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return StepResult{}, err
	}

	mutations, mutationBytes := overlay.export()
	return StepResult{
		Mutations:            mutations,
		CompletedEntries:     runner.completed,
		MutationBytes:        mutationBytes,
		SoftDeadlineExceeded: deadlineReached(request.Budget.SoftDeadline),
	}, nil
}

func validateStepRequest(request StepRequest) ([]RunnablePlan, error) {
	if request.Reader == nil {
		return nil, fmt.Errorf("view drain: nil reader")
	}
	if request.Budget.MaxEntries < 0 || request.Budget.MaxBytes < 0 {
		return nil, fmt.Errorf("view drain: hard budgets must not be negative")
	}
	if request.Mode > StepModeRowsOnly {
		return nil, fmt.Errorf("view drain: invalid step mode %d", request.Mode)
	}

	plans := append([]RunnablePlan(nil), request.Plans...)
	sort.Slice(plans, func(i, j int) bool {
		if plans[i].ViewShortID != plans[j].ViewShortID {
			return plans[i].ViewShortID < plans[j].ViewShortID
		}
		return plans[i].Epoch < plans[j].Epoch
	})
	for index, runnable := range plans {
		if runnable.ViewShortID == 0 || runnable.Epoch == 0 || runnable.Plan == nil {
			return nil, fmt.Errorf("view drain: invalid runnable plan at index %d", index)
		}
		if index > 0 && plans[index-1].ViewShortID == runnable.ViewShortID && plans[index-1].Epoch == runnable.Epoch {
			return nil, fmt.Errorf(
				"view drain: duplicate runnable plan (%d, %d)",
				runnable.ViewShortID,
				runnable.Epoch,
			)
		}
		if runnable.Plan.Circuit == nil || len(runnable.Plan.Roles) == 0 || len(runnable.Plan.ByCollection) == 0 {
			return nil, fmt.Errorf("view drain: plan %d is incomplete or unbound", runnable.ViewShortID)
		}
		for collectionShortID, roleIDs := range runnable.Plan.ByCollection {
			if collectionShortID == 0 || len(roleIDs) == 0 {
				return nil, fmt.Errorf("view drain: plan %d has an invalid source binding", runnable.ViewShortID)
			}
			for _, roleID := range roleIDs {
				if _, ok := runnable.Plan.Roles[roleID]; !ok {
					return nil, fmt.Errorf("view drain: plan %d references missing role %q", runnable.ViewShortID, roleID)
				}
			}
		}
	}
	return plans, nil
}
func validateCleanupPlans(plans []RunnablePlan) ([]RunnablePlan, error) {
	result := append([]RunnablePlan(nil), plans...)
	sort.Slice(result, func(i, j int) bool {
		if result[i].ViewShortID != result[j].ViewShortID {
			return result[i].ViewShortID < result[j].ViewShortID
		}
		return result[i].Epoch < result[j].Epoch
	})
	for index, runnable := range result {
		if runnable.ViewShortID == 0 || runnable.Epoch == 0 {
			return nil, fmt.Errorf("view drain: invalid cleanup plan at index %d", index)
		}
		if runnable.State != nil && runnable.State.BuildEpoch != runnable.Epoch {
			return nil, fmt.Errorf("view drain: cleanup plan %d state epoch does not match", runnable.ViewShortID)
		}
		if index > 0 && result[index-1].ViewShortID == runnable.ViewShortID &&
			result[index-1].Epoch == runnable.Epoch {
			return nil, fmt.Errorf(
				"view drain: duplicate cleanup plan (%d, %d)",
				runnable.ViewShortID,
				runnable.Epoch,
			)
		}
	}
	return result, nil
}

func validateLifecycleStates(
	ctx context.Context,
	reader StepReader,
	plans []RunnablePlan,
) (map[uint32]struct{}, error) {
	managed := make(map[uint32]struct{})
	for _, runnable := range plans {
		if runnable.State == nil {
			continue
		}
		if runnable.State.BuildEpoch != runnable.Epoch {
			return nil, corruptf(
				"view %d lifecycle build epoch %d does not match runnable epoch %d",
				runnable.ViewShortID,
				runnable.State.BuildEpoch,
				runnable.Epoch,
			)
		}
		if _, duplicate := managed[runnable.ViewShortID]; duplicate {
			return nil, fmt.Errorf("view drain: multiple lifecycle plans for view %d", runnable.ViewShortID)
		}
		expected, err := EncodeViewState(*runnable.State)
		if err != nil {
			return nil, fmt.Errorf("view drain: invalid lifecycle state for view %d: %w", runnable.ViewShortID, err)
		}
		key := keys.NewViewStateKey(runnable.ViewShortID).Bytes()
		stored, found, err := reader.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, corruptf("view %d lifecycle state is missing", runnable.ViewShortID)
		}
		decoded, err := DecodeViewState(stored)
		if err != nil {
			return nil, corruptf("decode lifecycle state for view %d: %v", runnable.ViewShortID, err)
		}
		if decoded.BuildEpoch != runnable.Epoch || !bytes.Equal(stored, expected) {
			return nil, corruptf("view %d lifecycle state does not match runnable plan", runnable.ViewShortID)
		}
		managed[runnable.ViewShortID] = struct{}{}
	}
	return managed, nil
}

func deadlineReached(deadline time.Time) bool {
	return !deadline.IsZero() && !time.Now().Before(deadline)
}

type snapshotValue struct {
	value []byte
	found bool
}

type stagedValue struct {
	value  []byte
	delete bool
}

type rawPair struct {
	key   []byte
	value []byte
}

type stagedOverlay struct {
	reader StepReader
	base   map[string]snapshotValue
	staged map[string]stagedValue
}

func newStagedOverlay(reader StepReader) *stagedOverlay {
	return &stagedOverlay{
		reader: reader,
		base:   make(map[string]snapshotValue),
		staged: make(map[string]stagedValue),
	}
}

func (o *stagedOverlay) fork() *stagedOverlay {
	staged := make(map[string]stagedValue, len(o.staged))
	for key, value := range o.staged {
		staged[key] = stagedValue{value: bytes.Clone(value.value), delete: value.delete}
	}
	return &stagedOverlay{reader: o.reader, base: o.base, staged: staged}
}

func (o *stagedOverlay) get(ctx context.Context, key []byte) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if value, ok := o.staged[string(key)]; ok {
		if value.delete {
			return nil, false, nil
		}
		return bytes.Clone(value.value), true, nil
	}
	value, err := o.snapshotGet(ctx, key)
	return bytes.Clone(value.value), value.found, err
}

func (o *stagedOverlay) snapshotGet(ctx context.Context, key []byte) (snapshotValue, error) {
	if value, ok := o.base[string(key)]; ok {
		return value, nil
	}
	value, found, err := o.reader.Get(ctx, bytes.Clone(key))
	if err != nil {
		return snapshotValue{}, err
	}
	result := snapshotValue{value: bytes.Clone(value), found: found}
	o.base[string(key)] = result
	return result, nil
}

func (o *stagedOverlay) put(ctx context.Context, key, value []byte) error {
	base, err := o.snapshotGet(ctx, key)
	if err != nil {
		return err
	}
	name := string(key)
	if base.found && bytes.Equal(base.value, value) {
		delete(o.staged, name)
		return nil
	}
	o.staged[name] = stagedValue{value: bytes.Clone(value)}
	return nil
}

func (o *stagedOverlay) delete(ctx context.Context, key []byte) error {
	base, err := o.snapshotGet(ctx, key)
	if err != nil {
		return err
	}
	name := string(key)
	if !base.found {
		delete(o.staged, name)
		return nil
	}
	o.staged[name] = stagedValue{delete: true}
	return nil
}

func (o *stagedOverlay) scan(ctx context.Context, prefix []byte) ([]rawPair, error) {
	pairs := make([]rawPair, 0)
	err := o.scanPrefix(ctx, prefix, time.Time{}, func(pair rawPair) (bool, error) {
		pairs = append(pairs, pair)
		return true, nil
	})
	return pairs, err
}

// scanPrefix merges the ordered snapshot and staged state without reading past
// the first pair rejected by visit. Iterator close errors always win over a
// successful partial scan.
func (o *stagedOverlay) scanPrefix(
	ctx context.Context,
	prefix []byte,
	deadline time.Time,
	visit func(rawPair) (bool, error),
) error {
	_, err := o.scanPrefixAfter(ctx, prefix, nil, deadline, visit)
	return err
}

// scanPrefixAfter is scanPrefix with an exclusive full-key cursor. The bool is
// true only when the prefix was exhausted; deadline and visitor stops are false.
func (o *stagedOverlay) scanPrefixAfter(
	ctx context.Context,
	prefix []byte,
	after []byte,
	deadline time.Time,
	visit func(rawPair) (bool, error),
) (exhausted bool, scanErr error) {
	var iterator StepIterator
	var err error
	if len(after) != 0 {
		if ranged, ok := o.reader.(stepRangeReader); ok {
			iterator, err = ranged.ScanRange(ctx, bytes.Clone(after), prefixEnd(prefix))
		} else {
			iterator, err = o.reader.Scan(ctx, bytes.Clone(prefix))
		}
	} else {
		iterator, err = o.reader.Scan(ctx, bytes.Clone(prefix))
	}
	if err != nil {
		return false, err
	}
	defer func() {
		scanErr = errors.Join(scanErr, iterator.Close())
	}()

	staged := make([]rawPair, 0)
	deleted := make(map[string]struct{})
	for name, value := range o.staged {
		key := []byte(name)
		if !bytes.HasPrefix(key, prefix) || (len(after) != 0 && bytes.Compare(key, after) <= 0) {
			continue
		}
		if value.delete {
			deleted[name] = struct{}{}
		} else {
			staged = append(staged, rawPair{key: key, value: bytes.Clone(value.value)})
		}
	}
	sort.Slice(staged, func(i, j int) bool { return bytes.Compare(staged[i].key, staged[j].key) < 0 })

	var snapshot rawPair
	var pending rawPair
	hasPending := false
	hasSnapshot := false
	deadlineStopped := false
	readPair := func() (rawPair, bool, error) {
		if hasPending {
			hasPending = false
			return pending, true, nil
		}
		for {
			if err := ctx.Err(); err != nil {
				return rawPair{}, false, err
			}
			if deadlineReached(deadline) {
				deadlineStopped = true
				return rawPair{}, false, nil
			}
			hasNext, err := iterator.Next()
			if err != nil || !hasNext {
				return rawPair{}, hasNext, err
			}
			key := bytes.Clone(iterator.Key())
			if !bytes.HasPrefix(key, prefix) {
				return rawPair{}, false, fmt.Errorf("snapshot scan returned key outside prefix")
			}
			if len(after) != 0 && bytes.Compare(key, after) <= 0 {
				continue
			}
			return rawPair{key: key, value: bytes.Clone(iterator.Value())}, true, nil
		}
	}
	readSnapshot := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if deadlineReached(deadline) {
			deadlineStopped = true
			hasSnapshot = false
			return nil
		}
		current, found, err := readPair()
		if err != nil {
			return err
		}
		if !found {
			hasSnapshot = false
			return nil
		}
		for {
			next, found, err := readPair()
			if err != nil {
				return err
			}
			if !found {
				break
			}
			switch bytes.Compare(next.key, current.key) {
			case -1:
				return fmt.Errorf("snapshot scan returned unordered key %q after %q", next.key, current.key)
			case 0:
				current = next
			default:
				pending = next
				hasPending = true
			}
			if hasPending {
				break
			}
		}
		snapshot = current
		o.base[string(current.key)] = snapshotValue{value: bytes.Clone(current.value), found: true}
		hasSnapshot = true
		return nil
	}
	if err := readSnapshot(); err != nil {
		return false, err
	}
	if deadlineStopped {
		return false, nil
	}

	stagedIndex := 0
	for hasSnapshot || stagedIndex < len(staged) {
		var pair rawPair
		advanceSnapshot := false
		if !hasSnapshot || (stagedIndex < len(staged) && bytes.Compare(staged[stagedIndex].key, snapshot.key) < 0) {
			pair = staged[stagedIndex]
			stagedIndex++
		} else {
			name := string(snapshot.key)
			if stagedIndex < len(staged) && bytes.Equal(staged[stagedIndex].key, snapshot.key) {
				pair = staged[stagedIndex]
				stagedIndex++
			} else if _, removed := deleted[name]; !removed {
				pair = snapshot
			}
			advanceSnapshot = true
		}

		if pair.key != nil {
			keepGoing, err := visit(pair)
			if err != nil || !keepGoing {
				return false, err
			}
		}
		if advanceSnapshot {
			if err := readSnapshot(); err != nil {
				return false, err
			}
		}
		if deadlineStopped {
			return false, nil
		}
	}
	return true, nil
}

func prefixEnd(prefix []byte) []byte {
	end := bytes.Clone(prefix)
	for index := len(end) - 1; index >= 0; index-- {
		if end[index] != 0xff {
			end[index]++
			return end[:index+1]
		}
	}
	return nil
}

func (o *stagedOverlay) byteCost() int {
	cost := 0
	for key, value := range o.staged {
		cost += len(key)
		if !value.delete {
			cost += len(value.value)
		}
	}
	return cost
}

func (o *stagedOverlay) export() ([]Mutation, int) {
	mutations := make([]Mutation, 0, len(o.staged))
	for key, value := range o.staged {
		mutations = append(mutations, Mutation{
			Key:    []byte(key),
			Value:  bytes.Clone(value.value),
			Delete: value.delete,
		})
	}
	sort.Slice(mutations, func(i, j int) bool {
		return bytes.Compare(mutations[i].Key, mutations[j].Key) < 0
	})
	return mutations, o.byteCost()
}

type unitIdentity struct {
	kind        string
	viewShortID uint32
	epoch       uint64
	sequence    uint64
	docShortID  uint64
	rowKey      []byte
}

type unitRunner struct {
	ctx          context.Context
	overlay      *stagedOverlay
	budget       StepBudget
	completed    int
	managedViews map[uint32]struct{}
	countedViews map[uint32]struct{}
}

func (r *unitRunner) canStart() bool {
	return (r.budget.MaxEntries == 0 || r.completed < r.budget.MaxEntries) &&
		!deadlineReached(r.budget.SoftDeadline)
}

func (r *unitRunner) run(identity unitIdentity, apply func(*stagedOverlay) error) (bool, error) {
	if !r.canStart() {
		return false, nil
	}
	if err := r.ctx.Err(); err != nil {
		return false, err
	}
	child := r.overlay.fork()
	if err := apply(child); err != nil {
		return false, err
	}
	countedView := false
	if _, managed := r.managedViews[identity.viewShortID]; managed {
		if _, counted := r.countedViews[identity.viewShortID]; !counted {
			if err := r.mutateLifecycleState(child, identity.viewShortID, func(state *ViewState) error {
				if state.StepCount == ^uint64(0) {
					return corruptf("view %d step count overflows", identity.viewShortID)
				}
				state.StepCount++
				return nil
			}); err != nil {
				return false, err
			}
			countedView = true
		}
	}
	if err := r.ctx.Err(); err != nil {
		return false, err
	}
	required := child.byteCost()
	if r.budget.MaxBytes != 0 && required > r.budget.MaxBytes {
		if r.completed == 0 {
			return false, &StepUnitTooLargeError{
				Kind:          identity.kind,
				ViewShortID:   identity.viewShortID,
				Epoch:         identity.epoch,
				Sequence:      identity.sequence,
				DocShortID:    identity.docShortID,
				RowKey:        bytes.Clone(identity.rowKey),
				RequiredBytes: required,
				MaxBytes:      r.budget.MaxBytes,
			}
		}
		return false, nil
	}
	r.overlay.staged = child.staged
	if countedView {
		r.countedViews[identity.viewShortID] = struct{}{}
	}
	r.completed++
	return true, nil
}

func (r *unitRunner) mutateLifecycleState(
	overlay *stagedOverlay,
	viewShortID uint32,
	mutate func(*ViewState) error,
) error {
	if _, managed := r.managedViews[viewShortID]; !managed {
		return nil
	}
	key := keys.NewViewStateKey(viewShortID).Bytes()
	value, found, err := overlay.get(r.ctx, key)
	if err != nil {
		return err
	}
	if !found {
		return corruptf("view %d lifecycle state disappeared during step", viewShortID)
	}
	state, err := DecodeViewState(value)
	if err != nil {
		return corruptf("decode lifecycle state for view %d: %v", viewShortID, err)
	}
	if err := mutate(&state); err != nil {
		return err
	}
	encoded, err := EncodeViewState(state)
	if err != nil {
		return corruptf("encode lifecycle state for view %d: %v", viewShortID, err)
	}
	return overlay.put(r.ctx, key, encoded)
}

func (r *unitRunner) accountEvaluationTransition(
	overlay *stagedOverlay,
	viewShortID uint32,
	previous *RowOutcome,
	next *RowOutcome,
) error {
	previousError := previous != nil && previous.EvaluationError != nil
	nextError := next != nil && next.EvaluationError != nil
	if previousError == nextError {
		return nil
	}
	return r.mutateLifecycleState(overlay, viewShortID, func(state *ViewState) error {
		if nextError {
			if state.EvaluationErrors == ^uint64(0) {
				return corruptf("view %d evaluation error count overflows", viewShortID)
			}
			state.EvaluationErrors++
			return nil
		}
		if state.EvaluationErrors == 0 {
			return corruptf("view %d evaluation error count underflows", viewShortID)
		}
		state.EvaluationErrors--
		return nil
	})
}

type traceStore struct {
	ctx         context.Context
	viewShortID uint32
	epoch       uint64
	overlay     *stagedOverlay
}

func (s traceStore) Get(
	trace dataflow.TraceID,
	indexKey []byte,
	docShortID uint64,
) (dataflow.Entry, bool, error) {
	key := keys.NewViewTraceKey(s.viewShortID, s.epoch, []byte(trace), indexKey, docShortID).Bytes()
	value, found, err := s.overlay.get(s.ctx, key)
	if err != nil || !found {
		return dataflow.Entry{}, false, err
	}
	record, err := DecodeTraceRecord(value)
	if err != nil {
		return dataflow.Entry{}, false, corruptf("decode trace %q: %v", key, err)
	}
	return dataflow.Entry{
		Key:        bytes.Clone(indexKey),
		DocID:      bytes.Clone(record.DocID),
		DocShortID: docShortID,
		Row:        record.Row,
		Sign:       dataflow.Add,
	}, true, nil
}

func (s traceStore) Scan(trace dataflow.TraceID, indexKey []byte) dataflow.Iterator {
	prefix := keys.NewViewTraceIndexPrefix(s.viewShortID, s.epoch, []byte(trace), indexKey).Bytes()
	pairs, err := s.overlay.scan(s.ctx, prefix)
	if err != nil {
		return &traceIterator{err: err}
	}
	entries := make([]dataflow.Entry, 0, len(pairs))
	var previous uint64
	for index, pair := range pairs {
		decodedKey, err := keys.DecodeViewTraceKey(pair.key)
		if err != nil || decodedKey.ViewShortID != s.viewShortID || decodedKey.Epoch != s.epoch ||
			!bytes.Equal(decodedKey.TraceID, []byte(trace)) || !bytes.Equal(decodedKey.IndexKey, indexKey) {
			return &traceIterator{err: corruptf("invalid trace key %q", pair.key)}
		}
		if index > 0 && decodedKey.DocShortID <= previous {
			return &traceIterator{err: corruptf("trace %q is not ordered by document short ID", prefix)}
		}
		previous = decodedKey.DocShortID
		record, err := DecodeTraceRecord(pair.value)
		if err != nil {
			return &traceIterator{err: corruptf("decode trace %q: %v", pair.key, err)}
		}
		entries = append(entries, dataflow.Entry{
			Key:        bytes.Clone(indexKey),
			DocID:      bytes.Clone(record.DocID),
			DocShortID: decodedKey.DocShortID,
			Row:        record.Row,
			Sign:       dataflow.Add,
		})
	}
	return &traceIterator{entries: entries}
}

func (s traceStore) Apply(trace dataflow.TraceID, entry dataflow.Entry) error {
	key := keys.NewViewTraceKey(
		s.viewShortID,
		s.epoch,
		[]byte(trace),
		entry.Key,
		entry.DocShortID,
	).Bytes()
	switch entry.Sign {
	case dataflow.Add:
		value, err := EncodeTraceRecord(TraceRecord{DocID: entry.DocID, Row: entry.Row})
		if err != nil {
			return err
		}
		return s.overlay.put(s.ctx, key, value)
	case dataflow.Remove:
		return s.overlay.delete(s.ctx, key)
	default:
		return fmt.Errorf("trace apply has invalid sign %d", entry.Sign)
	}
}

type traceIterator struct {
	entries []dataflow.Entry
	index   int
	current dataflow.Entry
	err     error
	closed  bool
}

func (i *traceIterator) Next() (bool, error) {
	if i.closed {
		return false, fmt.Errorf("trace iterator is closed")
	}
	if i.err != nil {
		err := i.err
		i.err = nil
		return false, err
	}
	if i.index == len(i.entries) {
		return false, nil
	}
	i.current = i.entries[i.index]
	i.index++
	return true, nil
}

func (i *traceIterator) Value() dataflow.Entry { return i.current }
func (i *traceIterator) Close() error {
	i.closed = true
	return nil
}

type dirtyGroup struct {
	sequence uint64
	id       [16]byte
	size     uint32
	entries  map[uint32]DirtyEntry
	keys     map[uint32][]byte
}

func discoverDirtyGroup(ctx context.Context, overlay *stagedOverlay) (*dirtyGroup, error) {
	var group *dirtyGroup
	prefix := keys.NewViewDirtyPrefix().Bytes()
	err := overlay.scanPrefix(ctx, prefix, time.Time{}, func(pair rawPair) (bool, error) {
		key, err := keys.DecodeViewDirtyKey(pair.key)
		if err != nil || key.Sequence == 0 || key.Ordinal > uint64(^uint32(0)) {
			return false, corruptf("invalid dirty key %q", pair.key)
		}
		if group == nil {
			group = &dirtyGroup{
				sequence: key.Sequence,
				entries:  make(map[uint32]DirtyEntry),
				keys:     make(map[uint32][]byte),
			}
		} else if key.Sequence != group.sequence {
			return false, nil
		}

		if group.size != 0 && uint32(len(group.entries)) == group.size {
			return false, corruptf(
				"dirty sequence %d has an unexpected ordinal beyond declared group size %d",
				group.sequence,
				group.size,
			)
		}
		entry, err := decodeDirtyEntryStrict(pair.value)
		if err != nil {
			return false, corruptf("decode dirty key %q: %v", pair.key, err)
		}
		ordinal := uint32(key.Ordinal)
		if entry.GroupSize == 0 || ordinal >= entry.GroupSize || entry.CaptureGroupID == ([16]byte{}) ||
			entry.CollectionShortID == 0 || entry.DocShortID == 0 || len(entry.DocID) == 0 {
			return false, corruptf("dirty key %q has invalid value", pair.key)
		}
		if len(group.entries) == 0 {
			group.id = entry.CaptureGroupID
			group.size = entry.GroupSize
		} else if group.id != entry.CaptureGroupID || group.size != entry.GroupSize {
			return false, corruptf("dirty sequence %d has inconsistent group metadata", group.sequence)
		}
		if _, duplicate := group.entries[ordinal]; duplicate {
			return false, corruptf("dirty sequence %d repeats ordinal %d", group.sequence, ordinal)
		}
		group.entries[ordinal] = entry
		group.keys[ordinal] = bytes.Clone(pair.key)
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return group, nil
}

func decodeDirtyEntryStrict(value []byte) (DirtyEntry, error) {
	entry, err := DecodeDirtyEntry(value)
	if err != nil {
		return DirtyEntry{}, err
	}
	canonical, err := EncodeDirtyEntry(entry)
	if err != nil {
		return DirtyEntry{}, err
	}
	if !bytes.Equal(value, canonical) {
		return DirtyEntry{}, fmt.Errorf("dirty entry is not canonically encoded")
	}
	return entry, nil
}

func processDirtyGroup(
	ctx context.Context,
	runner *unitRunner,
	plans []RunnablePlan,
	cleanupPlans []RunnablePlan,
	group dirtyGroup,
	allowOrphanCleanup bool,
) (bool, error) {
	allCleanupPlans := append(append([]RunnablePlan(nil), plans...), cleanupPlans...)
	owner, ownerKey, err := findCleanupOwner(ctx, runner.overlay, allCleanupPlans, group)
	if err != nil {
		return false, err
	}
	if owner != nil {
		err := resumeCleanup(ctx, runner, allCleanupPlans, group, *owner, ownerKey)
		return true, attributeViewCorruption(owner.ViewShortID, err)
	}

	dependent := dependentPlans(plans, group)
	if len(dependent) == 0 {
		if !allowOrphanCleanup {
			return false, corruptf("dirty sequence %d has no dependent runnable plan", group.sequence)
		}
		return false, cleanupOrphanGroup(ctx, runner, group)
	}
	if err := requireWholeDirtyGroup(group); err != nil {
		return false, err
	}

	works := make([]GroupWork, len(dependent))
	for index, runnable := range dependent {
		work, found, err := readGroupWork(ctx, runner.overlay, runnable, group.id)
		if err != nil {
			return false, attributeViewCorruption(runnable.ViewShortID, err)
		}
		if !found {
			work = GroupWork{
				Sequence:       group.sequence,
				CaptureGroupID: group.id,
				GroupSize:      group.size,
				Phase:          GroupWorkIngest,
			}
		}
		if err := validateGroupWorkFor(work, runnable, group, GroupWorkIngest); err != nil {
			return false, attributeViewCorruption(runnable.ViewShortID, err)
		}
		works[index] = work
	}

	for index, runnable := range dependent {
		for works[index].NextOrdinal < group.size {
			ordinal := works[index].NextOrdinal
			dirty := group.entries[ordinal]
			nextWork := works[index]
			nextWork.NextOrdinal++
			affectedWorkID, err := dirtyAffectedWorkID(group.id, ordinal)
			if err != nil {
				return false, err
			}
			identity := unitIdentity{
				kind:        "transition",
				viewShortID: runnable.ViewShortID,
				epoch:       runnable.Epoch,
				sequence:    group.sequence,
				docShortID:  dirty.DocShortID,
			}
			applied, err := runner.run(identity, func(child *stagedOverlay) error {
				if err := ingestTransition(ctx, child, runnable, dirty, affectedWorkID); err != nil {
					return err
				}
				encoded, err := EncodeGroupWork(nextWork)
				if err != nil {
					return err
				}
				return child.put(ctx, groupWorkKey(runnable, group.id), encoded)
			})
			if err != nil {
				return false, attributeViewCorruption(runnable.ViewShortID, err)
			}
			if !applied {
				return false, nil
			}
			works[index] = nextWork
		}
	}

	ownerRunnable := dependent[0]
	cleanup := works[0]
	cleanup.Phase = GroupWorkCleanup
	cleanup.NextOrdinal = 0
	_, err = runner.run(unitIdentity{
		kind:        "cursor",
		viewShortID: ownerRunnable.ViewShortID,
		epoch:       ownerRunnable.Epoch,
		sequence:    group.sequence,
	}, func(child *stagedOverlay) error {
		encoded, err := EncodeGroupWork(cleanup)
		if err != nil {
			return err
		}
		return child.put(ctx, groupWorkKey(ownerRunnable, group.id), encoded)
	})
	return true, err
}

func cleanupOrphanGroup(ctx context.Context, runner *unitRunner, group dirtyGroup) error {
	if uint32(len(group.entries)) > group.size {
		return corruptf("orphan dirty sequence %d exceeds declared group size", group.sequence)
	}
	for ordinal := uint32(0); ordinal < uint32(len(group.entries)); ordinal++ {
		if _, ok := group.entries[ordinal]; !ok {
			return corruptf("orphan dirty sequence %d has a non-contiguous remainder", group.sequence)
		}
	}
	for len(group.entries) != 0 {
		ordinal := uint32(len(group.entries) - 1)
		applied, err := runner.run(unitIdentity{
			kind:     "orphan-cleanup",
			sequence: group.sequence,
		}, func(child *stagedOverlay) error {
			return child.delete(ctx, group.keys[ordinal])
		})
		if err != nil {
			return err
		}
		if !applied {
			return nil
		}
		delete(group.entries, ordinal)
		delete(group.keys, ordinal)
	}
	return nil
}

func requireWholeDirtyGroup(group dirtyGroup) error {
	if uint32(len(group.entries)) != group.size {
		return corruptf("dirty sequence %d is missing an ordinal before ingest", group.sequence)
	}
	for ordinal := uint32(0); ordinal < group.size; ordinal++ {
		if _, ok := group.entries[ordinal]; !ok {
			return corruptf("dirty sequence %d is missing ordinal %d", group.sequence, ordinal)
		}
	}
	return nil
}

func dependentPlans(plans []RunnablePlan, group dirtyGroup) []RunnablePlan {
	collections := make(map[uint32]struct{}, len(group.entries))
	for _, entry := range group.entries {
		collections[entry.CollectionShortID] = struct{}{}
	}
	dependent := make([]RunnablePlan, 0, len(plans))
	for _, runnable := range plans {
		for collectionShortID := range collections {
			if len(runnable.Plan.ByCollection[collectionShortID]) != 0 {
				dependent = append(dependent, runnable)
				break
			}
		}
	}
	return dependent
}

func groupWorkKey(runnable RunnablePlan, groupID [16]byte) []byte {
	return keys.NewViewWorkKey(
		runnable.ViewShortID,
		runnable.Epoch,
		keys.ViewWorkContinuation,
		groupID[:],
	).Bytes()
}

func readGroupWork(
	ctx context.Context,
	overlay *stagedOverlay,
	runnable RunnablePlan,
	groupID [16]byte,
) (GroupWork, bool, error) {
	key := groupWorkKey(runnable, groupID)
	value, found, err := overlay.get(ctx, key)
	if err != nil || !found {
		return GroupWork{}, found, err
	}
	work, err := DecodeGroupWork(value)
	if err != nil {
		return GroupWork{}, false, corruptf("decode group work %q: %v", key, err)
	}
	if work.CaptureGroupID != groupID {
		return GroupWork{}, false, corruptf("group work %q capture ID does not match key", key)
	}
	return work, true, nil
}

func validateGroupWorkFor(
	work GroupWork,
	runnable RunnablePlan,
	group dirtyGroup,
	phase GroupWorkPhase,
) error {
	if work.Sequence != group.sequence || work.CaptureGroupID != group.id || work.GroupSize != group.size ||
		work.Phase != phase {
		return corruptf(
			"group work for view %d epoch %d does not match dirty sequence %d",
			runnable.ViewShortID,
			runnable.Epoch,
			group.sequence,
		)
	}
	return nil
}

type locatedGroupWork struct {
	runnable RunnablePlan
	key      []byte
	work     GroupWork
}

func findGroupWorks(
	ctx context.Context,
	overlay *stagedOverlay,
	plans []RunnablePlan,
	groupID [16]byte,
) ([]locatedGroupWork, error) {
	type identity struct {
		viewID uint32
		epoch  uint64
	}
	byIdentity := make(map[identity]RunnablePlan, len(plans)*2)
	add := func(item identity, runnable RunnablePlan) {
		existing, found := byIdentity[item]
		if !found || existing.Plan == nil || runnable.Plan != nil {
			byIdentity[item] = runnable
		}
	}
	for _, runnable := range plans {
		add(identity{viewID: runnable.ViewShortID, epoch: runnable.Epoch}, runnable)
		if runnable.State != nil && runnable.State.AbandonedThrough != 0 &&
			runnable.State.AbandonedThrough != runnable.Epoch {
			abandoned := runnable
			abandoned.Epoch = runnable.State.AbandonedThrough
			add(identity{viewID: abandoned.ViewShortID, epoch: abandoned.Epoch}, abandoned)
		}
	}
	identities := make([]identity, 0, len(byIdentity))
	for item := range byIdentity {
		identities = append(identities, item)
	}
	sort.Slice(identities, func(i, j int) bool {
		if identities[i].viewID != identities[j].viewID {
			return identities[i].viewID < identities[j].viewID
		}
		return identities[i].epoch < identities[j].epoch
	})

	result := make([]locatedGroupWork, 0)
	for _, item := range identities {
		runnable := byIdentity[item]
		key := groupWorkKey(runnable, groupID)
		value, found, err := overlay.get(ctx, key)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		work, err := DecodeGroupWork(value)
		if err != nil {
			return nil, attributeViewCorruption(
				runnable.ViewShortID,
				corruptf("decode group work %q: %v", key, err),
			)
		}
		if work.CaptureGroupID != groupID {
			return nil, attributeViewCorruption(
				runnable.ViewShortID,
				corruptf("group work %q capture ID does not match key", key),
			)
		}
		result = append(result, locatedGroupWork{
			runnable: runnable,
			key:      bytes.Clone(key),
			work:     work,
		})
	}
	return result, nil
}

func findCleanupOwner(
	ctx context.Context,
	overlay *stagedOverlay,
	plans []RunnablePlan,
	group dirtyGroup,
) (*RunnablePlan, []byte, error) {
	works, err := findGroupWorks(ctx, overlay, plans, group.id)
	if err != nil {
		return nil, nil, err
	}
	var owner *RunnablePlan
	var ownerKey []byte
	for _, located := range works {
		if located.work.Phase != GroupWorkCleanup {
			continue
		}
		if err := validateGroupWorkFor(located.work, located.runnable, group, GroupWorkCleanup); err != nil {
			return nil, nil, attributeViewCorruption(located.runnable.ViewShortID, err)
		}
		if owner != nil {
			return nil, nil, attributeViewCorruption(
				located.runnable.ViewShortID,
				corruptf("dirty sequence %d has multiple cleanup owners", group.sequence),
			)
		}
		copy := located.runnable
		owner = &copy
		ownerKey = bytes.Clone(located.key)
	}
	return owner, ownerKey, nil
}

func resumeCleanup(
	ctx context.Context,
	runner *unitRunner,
	plans []RunnablePlan,
	group dirtyGroup,
	owner RunnablePlan,
	ownerKey []byte,
) error {
	work, found, err := readGroupWork(ctx, runner.overlay, owner, group.id)
	if err != nil || !found {
		if err != nil {
			return err
		}
		return corruptf("dirty sequence %d cleanup owner is missing", group.sequence)
	}
	if work.NextOrdinal >= group.size {
		return corruptf("dirty sequence %d cleanup cursor is past final ordinal", group.sequence)
	}
	for ordinal := work.NextOrdinal; ordinal < group.size; ordinal++ {
		if _, ok := group.entries[ordinal]; !ok {
			return corruptf("dirty sequence %d cleanup is missing ordinal %d", group.sequence, ordinal)
		}
	}
	for ordinal := range group.entries {
		if ordinal < work.NextOrdinal {
			return corruptf("dirty sequence %d retained already-cleaned ordinal %d", group.sequence, ordinal)
		}
	}

	for work.NextOrdinal+1 < group.size {
		ordinal := work.NextOrdinal
		next := work
		next.NextOrdinal++
		applied, err := runner.run(unitIdentity{
			kind:        "cleanup",
			viewShortID: owner.ViewShortID,
			epoch:       owner.Epoch,
			sequence:    group.sequence,
		}, func(child *stagedOverlay) error {
			if err := child.delete(ctx, group.keys[ordinal]); err != nil {
				return err
			}
			encoded, err := EncodeGroupWork(next)
			if err != nil {
				return err
			}
			return child.put(ctx, ownerKey, encoded)
		})
		if err != nil {
			return err
		}
		if !applied {
			return nil
		}
		delete(group.entries, ordinal)
		delete(group.keys, ordinal)
		work = next
	}

	others, err := findGroupWorks(ctx, runner.overlay, plans, group.id)
	if err != nil {
		return err
	}
	for _, located := range others {
		if bytes.Equal(located.key, ownerKey) {
			continue
		}
		if err := validateGroupWorkFor(located.work, located.runnable, group, GroupWorkIngest); err != nil {
			return attributeViewCorruption(located.runnable.ViewShortID, err)
		}
		if located.work.NextOrdinal != located.work.GroupSize &&
			located.runnable.Plan != nil &&
			(located.runnable.State == nil || located.runnable.Epoch > located.runnable.State.AbandonedThrough) {
			return attributeViewCorruption(
				located.runnable.ViewShortID,
				corruptf("cleanup found incomplete cursor for view %d", located.runnable.ViewShortID),
			)
		}
		applied, err := runner.run(unitIdentity{
			kind:        "cleanup",
			viewShortID: located.runnable.ViewShortID,
			epoch:       located.runnable.Epoch,
			sequence:    group.sequence,
		}, func(child *stagedOverlay) error {
			return child.delete(ctx, located.key)
		})
		if err != nil {
			return err
		}
		if !applied {
			return nil
		}
	}

	finalOrdinal := group.size - 1
	_, err = runner.run(unitIdentity{
		kind:        "cleanup",
		viewShortID: owner.ViewShortID,
		epoch:       owner.Epoch,
		sequence:    group.sequence,
	}, func(child *stagedOverlay) error {
		if err := child.delete(ctx, group.keys[finalOrdinal]); err != nil {
			return err
		}
		return child.delete(ctx, ownerKey)
	})
	return err
}

func ingestTransition(
	ctx context.Context,
	overlay *stagedOverlay,
	runnable RunnablePlan,
	dirty DirtyEntry,
	affectedWorkID []byte,
) error {
	roleIDs := append([]dataflow.SourceID(nil), runnable.Plan.ByCollection[dirty.CollectionShortID]...)
	if len(roleIDs) == 0 {
		return nil
	}
	sort.Slice(roleIDs, func(i, j int) bool { return roleIDs[i] < roleIDs[j] })

	current, currentFound, err := overlay.reader.ReadDocument(ctx, dirty.CollectionShortID, dirty.DocShortID)
	if err != nil {
		return err
	}
	if currentFound && (len(current.Fields) == 0 || current.GetID() == "") {
		return corruptf("current document %d has no logical ID", dirty.DocShortID)
	}

	state := traceStore{ctx: ctx, viewShortID: runnable.ViewShortID, epoch: runnable.Epoch, overlay: overlay}
	inputs := make(map[dataflow.SourceID]dataflow.Delta)
	direct := make(map[string][]byte)
	tasks := make(map[affectedTaskKey]AffectedTask)
	for _, roleID := range roleIDs {
		role := runnable.Plan.Roles[roleID]
		rule, ok := affectedRuleForSource(runnable.Plan, roleID)
		if !ok {
			return corruptf("plan has no affected rule for source role %q", roleID)
		}
		old, oldFound, err := state.Get(role.baseID, dirty.DocID, dirty.DocShortID)
		if err != nil {
			return err
		}
		if oldFound && (!bytes.Equal(old.DocID, dirty.DocID) || old.DocShortID != dirty.DocShortID) {
			return corruptf("trace document identity does not match dirty document %d", dirty.DocShortID)
		}
		if currentFound && len(current.Fields) < len(role.source.Fields) {
			return corruptf(
				"current document %d has %d fields, source role %q requires %d",
				dirty.DocShortID,
				len(current.Fields),
				roleID,
				len(role.source.Fields),
			)
		}

		var projected core.Doc
		var currentDocID []byte
		if currentFound {
			projected = role.project(current)
			currentDocID = []byte(current.GetID())
		}
		if oldFound && currentFound && bytes.Equal(old.DocID, currentDocID) && reflect.DeepEqual(old.Row, projected) {
			continue
		}

		delta := inputs[role.input]
		if oldFound {
			if err := collectAffected(ctx, runnable.Plan, state, rule, old, direct, tasks); err != nil {
				return err
			}
			old.Sign = dataflow.Remove
			delta.Entries = append(delta.Entries, old)
		}
		if currentFound {
			projectedEntry := dataflow.Entry{
				DocID:      bytes.Clone(currentDocID),
				DocShortID: dirty.DocShortID,
				Row:        projected,
				Sign:       dataflow.Add,
			}
			if err := collectAffected(ctx, runnable.Plan, state, rule, projectedEntry, direct, tasks); err != nil {
				return err
			}
			added := projectedEntry
			added.Row = current
			delta.Entries = append(delta.Entries, added)
		}
		inputs[role.input] = delta
	}

	if len(inputs) == 0 {
		return nil
	}
	if err := runnable.Plan.Circuit.Step(ctx, inputs, state); err != nil {
		return err
	}
	rowKeys := make([][]byte, 0, len(direct))
	for _, rowKey := range direct {
		rowKeys = append(rowKeys, rowKey)
	}
	sort.Slice(rowKeys, func(i, j int) bool { return bytes.Compare(rowKeys[i], rowKeys[j]) < 0 })
	for _, rowKey := range rowKeys {
		if err := putRowWork(ctx, overlay, runnable, rowKey); err != nil {
			return err
		}
	}
	if len(tasks) == 0 {
		return nil
	}
	orderedTasks := make([]AffectedTask, 0, len(tasks))
	for _, task := range tasks {
		orderedTasks = append(orderedTasks, task)
	}
	sort.Slice(orderedTasks, func(i, j int) bool { return compareAffectedTasks(orderedTasks[i], orderedTasks[j]) < 0 })
	return putAffectedWork(ctx, overlay, runnable, affectedWorkID, AffectedWork{
		OriginDocShortID: dirty.DocShortID,
		Tasks:            orderedTasks,
	})
}

type affectedTaskKey struct {
	rule uint32
	hop  uint16
	seed string
}

func affectedRuleForSource(plan *Plan, source dataflow.SourceID) (affectedRule, bool) {
	for _, rule := range plan.rules {
		if rule.source == source {
			return rule, true
		}
	}
	return affectedRule{}, false
}

func collectAffected(
	ctx context.Context,
	plan *Plan,
	state dataflow.StateStore,
	rule affectedRule,
	entry dataflow.Entry,
	direct map[string][]byte,
	tasks map[affectedTaskKey]AffectedTask,
) error {
	if len(rule.hops) == 0 {
		rowKey := entry.DocID
		if plan.Grouped {
			var err error
			rowKey, err = plan.encodeGroupKey(entry.Row)
			if err != nil {
				return err
			}
		}
		direct[string(rowKey)] = bytes.Clone(rowKey)
		return nil
	}
	hop := uint16(0)
	seed := entry.DocID
	if rule.hops[0].mode == affectedHopDirectFK {
		var found bool
		var err error
		seed, found, err = affectedFK(entry.Row, rule.hops[0].fkIndex)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}
		hop = 1
	}
	if int(hop) == len(rule.hops) {
		rowKey, found, err := currentRootRowKey(ctx, state, plan, seed)
		if err != nil {
			return err
		}
		if found {
			direct[string(rowKey)] = rowKey
		}
		return nil
	}
	task := AffectedTask{RuleID: uint32(rule.id), Hop: hop, Seed: bytes.Clone(seed)}
	tasks[affectedTaskKey{rule: task.RuleID, hop: task.Hop, seed: string(task.Seed)}] = task
	return nil
}

func currentRootRowKey(
	ctx context.Context,
	state dataflow.StateStore,
	plan *Plan,
	rootDocID []byte,
) ([]byte, bool, error) {
	if !plan.Grouped {
		return bytes.Clone(rootDocID), true, nil
	}
	root, ok := plan.Roles[rootSourceID]
	if !ok {
		return nil, false, corruptf("plan has no root source role")
	}
	entry, found, err := scanSingleton(ctx, state, root.baseID, rootDocID, "root trace")
	if err != nil || !found {
		return nil, found, err
	}
	if !bytes.Equal(entry.DocID, rootDocID) {
		return nil, false, corruptf("root trace row identity %q does not match key %q", entry.DocID, rootDocID)
	}
	rowKey, err := plan.encodeGroupKey(entry.Row)
	if err != nil {
		return nil, false, err
	}
	return rowKey, true, nil
}

func queueCurrentRoot(
	ctx context.Context,
	overlay *stagedOverlay,
	runnable RunnablePlan,
	rootDocID []byte,
) error {
	state := traceStore{
		ctx: ctx, viewShortID: runnable.ViewShortID, epoch: runnable.Epoch, overlay: overlay,
	}
	rowKey, found, err := currentRootRowKey(ctx, state, runnable.Plan, rootDocID)
	if err != nil || !found {
		return err
	}
	return putRowWork(ctx, overlay, runnable, rowKey)
}

func affectedFK(row core.Doc, index int) ([]byte, bool, error) {
	if index < 0 || index >= len(row.Fields) {
		return nil, false, corruptf("affected FK index %d is outside projected row width %d", index, len(row.Fields))
	}
	if row.Fields[index] == nil {
		return nil, false, nil
	}
	switch value := row.Fields[index].(type) {
	case string:
		if value == "" {
			return nil, false, corruptf("affected FK at index %d is empty", index)
		}
		return []byte(value), true, nil
	case []byte:
		if len(value) == 0 {
			return nil, false, corruptf("affected FK at index %d is empty", index)
		}
		return bytes.Clone(value), true, nil
	default:
		return nil, false, corruptf("affected FK at index %d has type %T", index, row.Fields[index])
	}
}

func putRowWork(ctx context.Context, overlay *stagedOverlay, runnable RunnablePlan, rowKey []byte) error {
	if !validRowWorkID(runnable.Plan, rowKey) {
		return corruptf("invalid empty row work ID")
	}
	key := keys.NewViewWorkKey(runnable.ViewShortID, runnable.Epoch, keys.ViewWorkRow, rowKey).Bytes()
	return overlay.put(ctx, key, []byte{})
}

func validRowWorkID(plan *Plan, rowKey []byte) bool {
	return len(rowKey) != 0 || plan.Grouped && len(plan.GroupFields) == 0
}

func putAffectedWork(
	ctx context.Context,
	overlay *stagedOverlay,
	runnable RunnablePlan,
	workID []byte,
	work AffectedWork,
) error {
	if err := validateAffectedWorkID(workID); err != nil {
		return corruptf("invalid affected work ID: %v", err)
	}
	encoded, err := EncodeAffectedWork(work)
	if err != nil {
		return err
	}
	key := keys.NewViewWorkKey(
		runnable.ViewShortID,
		runnable.Epoch,
		keys.ViewWorkContinuation,
		workID,
	).Bytes()
	existing, found, err := overlay.get(ctx, key)
	if err != nil {
		return err
	}
	if found {
		continuation, err := DecodeContinuation(workID, existing)
		if err != nil || continuation.Kind != ContinuationAffected || !bytes.Equal(existing, encoded) {
			return corruptf("affected work key %q collides with different durable work", key)
		}
		return nil
	}
	return overlay.put(ctx, key, encoded)
}

var errAffectedDeadline = errors.New("affected continuation soft deadline")

func processAffectedWork(ctx context.Context, runner *unitRunner, plans []RunnablePlan) error {
	if !runner.canStart() {
		return nil
	}
	for _, runnable := range plans {
		if !runner.canStart() {
			return nil
		}
		prefix := keys.NewViewWorkKindPrefix(
			runnable.ViewShortID,
			runnable.Epoch,
			keys.ViewWorkContinuation,
		).Bytes()
		remaining := 0
		if runner.budget.MaxEntries != 0 {
			remaining = runner.budget.MaxEntries - runner.completed
		}
		pairs := make([]rawPair, 0, remaining)
		err := runner.overlay.scanPrefix(ctx, prefix, runner.budget.SoftDeadline, func(pair rawPair) (bool, error) {
			key, err := keys.DecodeViewWorkKey(pair.key)
			if err != nil || key.ViewShortID != runnable.ViewShortID || key.Epoch != runnable.Epoch ||
				key.Kind != keys.ViewWorkContinuation {
				return false, corruptf("invalid continuation work key %q", pair.key)
			}
			continuation, err := DecodeContinuation(key.WorkID, pair.value)
			if err != nil {
				return false, corruptf("decode continuation work %q: %v", pair.key, err)
			}
			if continuation.Kind == ContinuationGroup {
				return true, nil
			}
			pairs = append(pairs, pair)
			return remaining == 0 || len(pairs) < remaining, nil
		})
		if err != nil {
			return attributeViewCorruption(runnable.ViewShortID, err)
		}
		for _, pair := range pairs {
			workKey, _ := keys.DecodeViewWorkKey(pair.key)
			continuation, _ := DecodeContinuation(workKey.WorkID, pair.value)
			work := continuation.Affected
			applied, err := runner.run(unitIdentity{
				kind:        "continuation",
				viewShortID: runnable.ViewShortID,
				epoch:       runnable.Epoch,
				docShortID:  work.OriginDocShortID,
			}, func(child *stagedOverlay) error {
				return advanceAffectedWork(ctx, runner, child, runnable, pair.key, work)
			})
			if errors.Is(err, errAffectedDeadline) {
				return nil
			}
			if err != nil {
				return attributeViewCorruption(runnable.ViewShortID, err)
			}
			if !applied {
				return nil
			}
		}
	}
	return nil
}

func advanceAffectedWork(
	ctx context.Context,
	runner *unitRunner,
	overlay *stagedOverlay,
	runnable RunnablePlan,
	workKey []byte,
	work AffectedWork,
) error {
	if uint64(work.TaskIndex) >= uint64(len(work.Tasks)) {
		return corruptf("affected work has invalid task index %d", work.TaskIndex)
	}
	task := work.Tasks[work.TaskIndex]
	rule, ok := runnable.Plan.rules[affectedRuleID(task.RuleID)]
	if !ok || rule.id == 0 || uint32(rule.id) != task.RuleID {
		return corruptf("affected work references unknown rule %d", task.RuleID)
	}
	if int(task.Hop) >= len(rule.hops) {
		return corruptf("affected work rule %d starts at invalid hop %d", task.RuleID, task.Hop)
	}
	expectedHop := int(task.Hop)
	for _, frame := range work.Frames {
		if int(frame.Hop) >= len(rule.hops) || int(frame.Hop) < expectedHop {
			return corruptf("affected work rule %d has invalid frame hop %d", task.RuleID, frame.Hop)
		}
		for expectedHop < int(frame.Hop) {
			if rule.hops[expectedHop].mode != affectedHopDirectFK {
				return corruptf("affected work rule %d frame skips reverse hop %d", task.RuleID, expectedHop)
			}
			expectedHop++
		}
		if rule.hops[frame.Hop].mode != affectedHopReverseScan {
			return corruptf("affected work rule %d has non-reverse frame hop %d", task.RuleID, frame.Hop)
		}
		expectedHop = int(frame.Hop) + 1
	}

	if len(work.Frames) == 0 {
		return descendAffected(ctx, runner, overlay, runnable, workKey, &work, rule, task.Seed, int(task.Hop), false)
	}
	return scanAffectedFrame(ctx, runner, overlay, runnable, workKey, &work, rule)
}

func descendAffected(
	ctx context.Context,
	runner *unitRunner,
	overlay *stagedOverlay,
	runnable RunnablePlan,
	workKey []byte,
	work *AffectedWork,
	rule affectedRule,
	seed []byte,
	hopIndex int,
	reverseRead bool,
) error {
	for hopIndex < len(rule.hops) {
		hop := rule.hops[hopIndex]
		switch hop.mode {
		case affectedHopDirectFK:
			currentRoleID := rule.source
			if hopIndex > 0 {
				currentRoleID = rule.hops[hopIndex-1].parent
			}
			role, ok := runnable.Plan.Roles[currentRoleID]
			if !ok {
				return corruptf("affected rule %d references missing role %q", rule.id, currentRoleID)
			}
			entry, found, err := scanTraceSingleton(ctx, overlay, runnable, role.baseID, seed)
			if err != nil {
				return err
			}
			if !found {
				return finishAffectedBranch(ctx, overlay, workKey, work)
			}
			seed, found, err = affectedFK(entry.Row, hop.fkIndex)
			if err != nil {
				return err
			}
			if !found {
				return finishAffectedBranch(ctx, overlay, workKey, work)
			}
			hopIndex++
		case affectedHopReverseScan:
			if hopIndex > int(^uint16(0)) {
				return corruptf("affected rule %d exceeds persisted hop width", rule.id)
			}
			work.Frames = append(work.Frames, AffectedFrame{
				Hop:      uint16(hopIndex),
				IndexKey: bytes.Clone(seed),
			})
			if reverseRead {
				return storeAffectedCursor(ctx, overlay, workKey, *work)
			}
			return scanAffectedFrame(ctx, runner, overlay, runnable, workKey, work, rule)
		default:
			return corruptf("affected rule %d has invalid hop mode %d", rule.id, hop.mode)
		}
	}
	if err := queueCurrentRoot(ctx, overlay, runnable, seed); err != nil {
		return err
	}
	return finishAffectedBranch(ctx, overlay, workKey, work)
}

func scanAffectedFrame(
	ctx context.Context,
	runner *unitRunner,
	overlay *stagedOverlay,
	runnable RunnablePlan,
	workKey []byte,
	work *AffectedWork,
	rule affectedRule,
) error {
	frameIndex := len(work.Frames) - 1
	frame := &work.Frames[frameIndex]
	hop := rule.hops[frame.Hop]
	entry, found, exhausted, err := scanTraceAfter(
		ctx,
		overlay,
		runnable,
		hop.arrangementID,
		frame.IndexKey,
		frame.AfterDocShortID,
		runner.budget.SoftDeadline,
	)
	if err != nil {
		return err
	}
	if !found {
		if !exhausted {
			return errAffectedDeadline
		}
		work.Frames = work.Frames[:frameIndex]
		return finishAffectedBranch(ctx, overlay, workKey, work)
	}
	frame.AfterDocShortID = entry.DocShortID
	return descendAffected(ctx, runner, overlay, runnable, workKey, work, rule, entry.DocID, int(frame.Hop)+1, true)
}

func finishAffectedBranch(ctx context.Context, overlay *stagedOverlay, workKey []byte, work *AffectedWork) error {
	if len(work.Frames) != 0 {
		return storeAffectedCursor(ctx, overlay, workKey, *work)
	}
	if int(work.TaskIndex)+1 == len(work.Tasks) {
		return overlay.delete(ctx, workKey)
	}
	work.TaskIndex++
	return storeAffectedCursor(ctx, overlay, workKey, *work)
}

func storeAffectedCursor(ctx context.Context, overlay *stagedOverlay, workKey []byte, work AffectedWork) error {
	encoded, err := EncodeAffectedWork(work)
	if err != nil {
		return err
	}
	return overlay.put(ctx, workKey, encoded)
}

func scanTraceSingleton(
	ctx context.Context,
	overlay *stagedOverlay,
	runnable RunnablePlan,
	trace dataflow.TraceID,
	indexKey []byte,
) (dataflow.Entry, bool, error) {
	prefix := keys.NewViewTraceIndexPrefix(runnable.ViewShortID, runnable.Epoch, []byte(trace), indexKey).Bytes()
	var result dataflow.Entry
	count := 0
	err := overlay.scanPrefix(ctx, prefix, time.Time{}, func(pair rawPair) (bool, error) {
		entry, err := decodeTracePair(pair, runnable, trace, indexKey, 0)
		if err != nil {
			return false, err
		}
		if !bytes.Equal(entry.DocID, indexKey) {
			return false, corruptf("base trace %q document ID does not match its index key", pair.key)
		}
		count++
		if count > 1 {
			return false, corruptf("trace %q has duplicate singleton rows", prefix)
		}
		result = entry
		return true, nil
	})
	return result, count == 1, err
}

func scanTraceAfter(
	ctx context.Context,
	overlay *stagedOverlay,
	runnable RunnablePlan,
	trace dataflow.TraceID,
	indexKey []byte,
	afterDocShortID uint64,
	deadline time.Time,
) (dataflow.Entry, bool, bool, error) {
	prefix := keys.NewViewTraceIndexPrefix(runnable.ViewShortID, runnable.Epoch, []byte(trace), indexKey).Bytes()
	var after []byte
	if afterDocShortID != 0 {
		after = keys.NewViewTraceKey(
			runnable.ViewShortID,
			runnable.Epoch,
			[]byte(trace),
			indexKey,
			afterDocShortID,
		).Bytes()
	}
	var result dataflow.Entry
	found := false
	exhausted, err := overlay.scanPrefixAfter(ctx, prefix, after, deadline, func(pair rawPair) (bool, error) {
		entry, err := decodeTracePair(pair, runnable, trace, indexKey, afterDocShortID)
		if err != nil {
			return false, err
		}
		result = entry
		found = true
		return false, nil
	})
	return result, found, exhausted, err
}

func decodeTracePair(
	pair rawPair,
	runnable RunnablePlan,
	trace dataflow.TraceID,
	indexKey []byte,
	afterDocShortID uint64,
) (dataflow.Entry, error) {
	decoded, err := keys.DecodeViewTraceKey(pair.key)
	if err != nil || decoded.ViewShortID != runnable.ViewShortID || decoded.Epoch != runnable.Epoch ||
		!bytes.Equal(decoded.TraceID, []byte(trace)) || !bytes.Equal(decoded.IndexKey, indexKey) ||
		decoded.DocShortID == 0 || decoded.DocShortID <= afterDocShortID {
		return dataflow.Entry{}, corruptf("invalid or unordered trace key %q", pair.key)
	}
	record, err := DecodeTraceRecord(pair.value)
	if err != nil {
		return dataflow.Entry{}, corruptf("decode trace %q: %v", pair.key, err)
	}
	if len(record.DocID) == 0 {
		return dataflow.Entry{}, corruptf("trace %q has an empty document ID", pair.key)
	}
	return dataflow.Entry{
		Key:        bytes.Clone(indexKey),
		DocID:      bytes.Clone(record.DocID),
		DocShortID: decoded.DocShortID,
		Row:        record.Row,
		Sign:       dataflow.Add,
	}, nil
}

func processRowWork(ctx context.Context, runner *unitRunner, plans []RunnablePlan) error {
	if !runner.canStart() {
		return nil
	}
	for _, runnable := range plans {
		if !runner.canStart() {
			return nil
		}
		prefix := keys.NewViewWorkKindPrefix(
			runnable.ViewShortID,
			runnable.Epoch,
			keys.ViewWorkRow,
		).Bytes()
		remaining := 0
		if runner.budget.MaxEntries != 0 {
			remaining = runner.budget.MaxEntries - runner.completed
		}
		pairs := make([]rawPair, 0, remaining)
		err := runner.overlay.scanPrefix(ctx, prefix, runner.budget.SoftDeadline, func(pair rawPair) (bool, error) {
			pairs = append(pairs, pair)
			return remaining == 0 || len(pairs) < remaining, nil
		})
		if err != nil {
			return err
		}
		for _, pair := range pairs {
			workKey, err := keys.DecodeViewWorkKey(pair.key)
			if err != nil || workKey.ViewShortID != runnable.ViewShortID || workKey.Epoch != runnable.Epoch ||
				workKey.Kind != keys.ViewWorkRow || !validRowWorkID(runnable.Plan, workKey.WorkID) {
				return corruptf("invalid row work key %q", pair.key)
			}
			if len(pair.value) != 0 {
				return corruptf("row work %q has a nonempty value", pair.key)
			}
			rowKey := bytes.Clone(workKey.WorkID)
			applied, err := runner.run(unitIdentity{
				kind:        "assembly",
				viewShortID: runnable.ViewShortID,
				epoch:       runnable.Epoch,
				rowKey:      rowKey,
			}, func(child *stagedOverlay) error {
				state := traceStore{ctx: ctx, viewShortID: runnable.ViewShortID, epoch: runnable.Epoch, overlay: child}
				outcome, err := runnable.Plan.Assemble(ctx, rowKey, state)
				if err != nil {
					return err
				}
				storedKey := keys.NewViewRowKey(runnable.ViewShortID, runnable.Epoch, rowKey).Bytes()
				existing, found, err := child.get(ctx, storedKey)
				if err != nil {
					return err
				}
				var previous *RowOutcome
				if found {
					decoded, err := DecodeRowOutcomeStrict(existing)
					if err != nil {
						return corruptf("decode row outcome %q: %v", storedKey, err)
					}
					previous = &decoded
				}
				if err := runner.accountEvaluationTransition(
					child,
					runnable.ViewShortID,
					previous,
					outcome,
				); err != nil {
					return err
				}
				if outcome == nil {
					if err := child.delete(ctx, storedKey); err != nil {
						return err
					}
				} else {
					encoded, err := EncodeRowOutcome(*outcome)
					if err != nil {
						return err
					}
					if err := child.put(ctx, storedKey, encoded); err != nil {
						return err
					}
				}
				return child.delete(ctx, pair.key)
			})
			if err != nil {
				return err
			}
			if !applied {
				return nil
			}
		}
	}
	return nil
}
