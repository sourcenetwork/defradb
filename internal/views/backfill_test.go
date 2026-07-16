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
	"context"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/internal/keys"
)

func TestBackfillStepPresentAbsentWatermarkEOFAndBudgetContinuation(t *testing.T) {
	reader := newEngineMemoryReader()
	runnable := engineRunnablePlan(t, 10)
	state := engineViewState(runnable, 0, 0)
	enginePutViewState(t, reader, runnable.ViewShortID, state)
	runnable.State = &state
	reader.docs[engineDocRef{collection: 7, document: 1}] = engineDocument("doc-1", "Ada", "ignored")

	first, err := BackfillStep(context.Background(), BackfillRequest{
		Reader: reader,
		Plan:   runnable,
		Candidates: []BackfillCandidate{
			{CollectionShortID: 7, DocShortID: 1},
			{CollectionShortID: 7, DocShortID: 2},
		},
		Budget: StepBudget{MaxEntries: 1},
	})
	require.NoError(t, err)
	require.Equal(t, 1, first.CompletedEntries)
	traceKey := keys.NewViewTraceKey(10, 1, []byte(rootBaseTraceID), []byte("doc-1"), 1).Bytes()
	rowWorkKey := keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, []byte("doc-1")).Bytes()
	require.True(t, engineHasPut(first, traceKey))
	require.True(t, engineHasPut(first, rowWorkKey))
	require.False(t, engineHasPut(first, keys.NewViewRowKey(10, 1, []byte("doc-1")).Bytes()))
	reader.apply(first)
	state = engineReadViewState(t, reader, runnable.ViewShortID)
	require.Equal(t, uint64(1), state.StepCount)
	require.Equal(t, uint64(1), binary.BigEndian.Uint64(state.ScanCursors["7"]))

	runnable.State = &state
	absent, err := BackfillStep(context.Background(), BackfillRequest{
		Reader:     reader,
		Plan:       runnable,
		Candidates: []BackfillCandidate{{CollectionShortID: 7, DocShortID: 2}},
		Budget:     StepBudget{MaxEntries: 1},
	})
	require.NoError(t, err)
	require.Equal(t, 1, absent.CompletedEntries)
	require.Len(t, absent.Mutations, 1, "an absent candidate only advances lifecycle state")
	reader.apply(absent)
	state = engineReadViewState(t, reader, runnable.ViewShortID)
	require.Equal(t, uint64(2), state.StepCount)
	require.Equal(t, uint64(2), binary.BigEndian.Uint64(state.ScanCursors["7"]))

	runnable.State = &state
	eof, err := BackfillStep(context.Background(), BackfillRequest{
		Reader: reader,
		Plan:   runnable,
		AtEOF:  true,
	})
	require.NoError(t, err)
	require.Greater(t, eof.CompletedEntries, 1, "EOF cursor and queued row may share one atomic proposal")
	require.True(t, engineHasPut(eof, keys.NewViewRowKey(10, 1, []byte("doc-1")).Bytes()))
	require.True(t, engineMutationDeletes(eof, rowWorkKey))
	reader.apply(eof)
	state = engineReadViewState(t, reader, runnable.ViewShortID)
	require.Equal(t, uint64(3), state.StepCount)
	require.NotNil(t, state.ScanCursors["7"])
	require.Empty(t, state.ScanCursors["7"])
	engineRequireRowName(t, reader, runnable, "doc-1", "Ada")
}

func TestBackfillStepStateEffectsAndEvaluationErrorsAreAtomic(t *testing.T) {
	reader := newEngineMemoryReader()
	runnable := engineRunnablePlan(t, 10)
	state := engineViewState(runnable, 0, 0)
	enginePutViewState(t, reader, runnable.ViewShortID, state)
	runnable.State = &state
	engineSetFilterError(runnable)
	reader.docs[engineDocRef{collection: 7, document: 1}] = engineDocument("doc-1", "Ada", "ignored")

	result, err := BackfillStep(context.Background(), BackfillRequest{
		Reader:     reader,
		Plan:       runnable,
		Candidates: []BackfillCandidate{{CollectionShortID: 7, DocShortID: 1}},
	})
	require.NoError(t, err)
	require.Greater(t, result.CompletedEntries, 1)
	traceKey := keys.NewViewTraceKey(10, 1, []byte(rootBaseTraceID), []byte("doc-1"), 1).Bytes()
	rowKey := keys.NewViewRowKey(10, 1, []byte("doc-1")).Bytes()
	stateKey := keys.NewViewStateKey(10).Bytes()
	require.True(t, engineHasPut(result, traceKey))
	require.True(t, engineHasPut(result, rowKey))
	require.True(t, engineHasPut(result, stateKey))
	require.NotContains(t, reader.values, string(traceKey), "proposal must not mutate the snapshot before commit")
	require.NotContains(t, reader.values, string(rowKey), "proposal must not mutate the snapshot before commit")

	reader.apply(result)
	updated := engineReadViewState(t, reader, runnable.ViewShortID)
	require.Equal(t, uint64(1), updated.StepCount)
	require.Equal(t, uint64(1), updated.EvaluationErrors)
	require.Equal(t, uint64(1), binary.BigEndian.Uint64(updated.ScanCursors["7"]))
	outcome, err := DecodeRowOutcomeStrict(reader.values[string(rowKey)])
	require.NoError(t, err)
	require.NotNil(t, outcome.EvaluationError)
}

func TestBackfillStepRejectsMalformedCursorAndCandidateSourceMismatch(t *testing.T) {
	t.Run("malformed cursor", func(t *testing.T) {
		reader := newEngineMemoryReader()
		runnable := engineRunnablePlan(t, 10)
		state := engineViewState(runnable, 0, 0)
		state.ScanCursors["7"] = []byte{1}
		enginePutViewState(t, reader, runnable.ViewShortID, state)
		runnable.State = &state
		result, err := BackfillStep(context.Background(), BackfillRequest{Reader: reader, Plan: runnable})
		require.ErrorIs(t, err, ErrCorruptViewState)
		require.Empty(t, result.Mutations)
	})

	t.Run("candidate source mismatch", func(t *testing.T) {
		reader := newEngineMemoryReader()
		runnable := engineRunnablePlan(t, 10)
		state := engineViewState(runnable, 0, 0)
		enginePutViewState(t, reader, runnable.ViewShortID, state)
		runnable.State = &state

		result, err := BackfillStep(context.Background(), BackfillRequest{
			Reader:     reader,
			Plan:       runnable,
			Candidates: []BackfillCandidate{{CollectionShortID: 8, DocShortID: 1}},
		})
		require.ErrorIs(t, err, ErrCorruptViewState)
		require.Empty(t, result.Mutations)
	})
}
