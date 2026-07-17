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
	"encoding/binary"
	"fmt"
	"sort"
	"strconv"
	"time"
)

// BackfillCandidate identifies one source document in scan order.
type BackfillCandidate struct {
	CollectionShortID      uint32
	DocShortID             uint64
	ContinuationGeneration [16]byte
}

// BackfillRequest contains one snapshot-consistent source scan batch.
type BackfillRequest struct {
	Reader     StepReader
	Plan       RunnablePlan
	Candidates []BackfillCandidate
	AtEOF      bool
	Budget     StepBudget
}

// BackfillStep ingests one bounded source scan batch without manufacturing
// dirty records. The returned mutations must be committed atomically.
func BackfillStep(ctx context.Context, request BackfillRequest) (StepResult, error) {
	plans, err := validateStepRequest(StepRequest{
		Reader: request.Reader,
		Plans:  []RunnablePlan{request.Plan},
		Budget: request.Budget,
	})
	if err != nil {
		return StepResult{}, fmt.Errorf("view backfill: %w", err)
	}
	if request.Plan.State == nil {
		return StepResult{}, fmt.Errorf("view backfill: lifecycle state is required")
	}
	if err := ctx.Err(); err != nil {
		return StepResult{}, err
	}
	if deadlineReached(request.Budget.SoftDeadline) {
		return StepResult{SoftDeadlineExceeded: true}, nil
	}
	runnable := plans[0]
	sourceShortID, source, err := nextBackfillSource(runnable)
	if err != nil {
		return StepResult{}, err
	}
	if sourceShortID == 0 {
		if len(request.Candidates) != 0 {
			return StepResult{}, corruptf("view %d has candidates after every source reached EOF", runnable.ViewShortID)
		}
		return StepResult{}, nil
	}
	cursor, found := runnable.State.ScanCursors[source]
	if !found {
		return StepResult{}, corruptf("view %d has no backfill cursor for source %s", runnable.ViewShortID, source)
	}
	last, atEOF, err := decodeBackfillCursor(cursor)
	if err != nil {
		return StepResult{}, corruptf("view %d source %s has malformed backfill cursor", runnable.ViewShortID, source)
	}
	if atEOF {
		if len(request.Candidates) != 0 {
			return StepResult{}, corruptf("view %d source %s has candidates after EOF", runnable.ViewShortID, source)
		}
		return StepResult{}, nil
	}
	for index, candidate := range request.Candidates {
		if candidate.CollectionShortID != sourceShortID {
			return StepResult{}, corruptf(
				"backfill candidate source %d does not match selected source %d",
				candidate.CollectionShortID,
				sourceShortID,
			)
		}
		if candidate.ContinuationGeneration == ([16]byte{}) {
			return StepResult{}, corruptf("backfill candidate %d has no continuation generation", candidate.DocShortID)
		}
		if candidate.DocShortID == 0 || candidate.DocShortID <= last {
			return StepResult{}, corruptf("backfill candidates are not strictly after the durable cursor")
		}
		if index > 0 && candidate.DocShortID <= request.Candidates[index-1].DocShortID {
			return StepResult{}, corruptf("backfill candidates are not strictly ordered")
		}
		last = candidate.DocShortID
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
	expectedCursor := bytes.Clone(cursor)
	if cursor != nil && len(cursor) == 0 {
		expectedCursor = []byte{}
	}

	for index, candidate := range request.Candidates {
		nextCursor := make([]byte, 8)
		binary.BigEndian.PutUint64(nextCursor, candidate.DocShortID)
		if request.AtEOF && index == len(request.Candidates)-1 {
			nextCursor = []byte{}
		}
		applied, err := runner.run(unitIdentity{
			kind:        "backfill",
			viewShortID: runnable.ViewShortID,
			epoch:       runnable.Epoch,
			docShortID:  candidate.DocShortID,
		}, func(child *stagedOverlay) error {
			document, found, err := request.Reader.ReadDocument(
				ctx,
				candidate.CollectionShortID,
				candidate.DocShortID,
			)
			if err != nil {
				return err
			}
			if found {
				if len(document.Fields) == 0 || document.GetID() == "" {
					return corruptf("backfill document %d has no logical ID", candidate.DocShortID)
				}
				affectedWorkID, err := backfillAffectedWorkID(candidate.ContinuationGeneration)
				if err != nil {
					return err
				}
				if err := ingestTransition(ctx, child, runnable, DirtyEntry{
					CollectionShortID: candidate.CollectionShortID,
					DocShortID:        candidate.DocShortID,
					DocID:             []byte(document.GetID()),
				}, affectedWorkID); err != nil {
					return err
				}
			}
			return setBackfillCursor(&runner, child, runnable.ViewShortID, source, expectedCursor, nextCursor)
		})
		if err != nil {
			return StepResult{}, err
		}
		if !applied {
			return exportStepResult(overlay, runner.completed, request.Budget.SoftDeadline), nil
		}
		expectedCursor = nextCursor
	}

	if len(request.Candidates) == 0 && request.AtEOF {
		nextCursor := []byte{}
		applied, err := runner.run(unitIdentity{
			kind:        "backfill-cursor",
			viewShortID: runnable.ViewShortID,
			epoch:       runnable.Epoch,
		}, func(child *stagedOverlay) error {
			return setBackfillCursor(&runner, child, runnable.ViewShortID, source, expectedCursor, nextCursor)
		})
		if err != nil {
			return StepResult{}, err
		}
		if !applied {
			return exportStepResult(overlay, runner.completed, request.Budget.SoftDeadline), nil
		}
	}

	if err := processAffectedWork(ctx, &runner, plans); err != nil {
		return StepResult{}, err
	}
	if err := processRowWork(ctx, &runner, plans); err != nil {
		return StepResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return StepResult{}, err
	}
	return exportStepResult(overlay, runner.completed, request.Budget.SoftDeadline), nil
}
func nextBackfillSource(runnable RunnablePlan) (uint32, string, error) {
	sourceShortIDs := make([]uint32, 0, len(runnable.Plan.ByCollection))
	for sourceShortID := range runnable.Plan.ByCollection {
		sourceShortIDs = append(sourceShortIDs, sourceShortID)
	}
	sort.Slice(sourceShortIDs, func(i, j int) bool { return sourceShortIDs[i] < sourceShortIDs[j] })
	for _, sourceShortID := range sourceShortIDs {
		source := strconv.FormatUint(uint64(sourceShortID), 10)
		cursor, found := runnable.State.ScanCursors[source]
		if !found {
			return 0, "", corruptf("view %d has no backfill cursor for source %s", runnable.ViewShortID, source)
		}
		_, atEOF, err := decodeBackfillCursor(cursor)
		if err != nil {
			return 0, "", corruptf("view %d source %s has malformed backfill cursor", runnable.ViewShortID, source)
		}
		if !atEOF {
			return sourceShortID, source, nil
		}
	}
	return 0, "", nil
}

func decodeBackfillCursor(cursor []byte) (uint64, bool, error) {
	if cursor == nil {
		return 0, false, nil
	}
	if len(cursor) == 0 {
		return 0, true, nil
	}
	if len(cursor) != 8 {
		return 0, false, fmt.Errorf("cursor must be nil, empty, or eight bytes")
	}
	value := binary.BigEndian.Uint64(cursor)
	if value == 0 {
		return 0, false, fmt.Errorf("cursor document short ID must be nonzero")
	}
	return value, false, nil
}

func setBackfillCursor(
	runner *unitRunner,
	overlay *stagedOverlay,
	viewShortID uint32,
	source string,
	expected []byte,
	next []byte,
) error {
	return runner.mutateLifecycleState(overlay, viewShortID, func(state *ViewState) error {
		current, found := state.ScanCursors[source]
		if !found || !sameBackfillCursor(current, expected) {
			return corruptf("view %d source %s backfill cursor changed during step", viewShortID, source)
		}
		state.ScanCursors[source] = next
		return nil
	})
}

func sameBackfillCursor(left, right []byte) bool {
	return (left == nil) == (right == nil) && bytes.Equal(left, right)
}

func exportStepResult(overlay *stagedOverlay, completed int, softDeadline time.Time) StepResult {
	mutations, mutationBytes := overlay.export()
	return StepResult{
		Mutations:            mutations,
		CompletedEntries:     completed,
		MutationBytes:        mutationBytes,
		SoftDeadlineExceeded: deadlineReached(softDeadline),
	}
}
