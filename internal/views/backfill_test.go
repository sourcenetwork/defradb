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
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client/request"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/immutable"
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
			{CollectionShortID: 7, DocShortID: 1, ContinuationGeneration: [16]byte{1}},
			{CollectionShortID: 7, DocShortID: 2, ContinuationGeneration: [16]byte{2}},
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
		Candidates: []BackfillCandidate{{CollectionShortID: 7, DocShortID: 2, ContinuationGeneration: [16]byte{2}}},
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
func TestBackfillStepReportsSoftDeadline(t *testing.T) {
	runnable := engineRunnablePlan(t, 10)
	state := engineViewState(runnable, 0, 0)
	runnable.State = &state
	result, err := BackfillStep(context.Background(), BackfillRequest{
		Reader: newEngineMemoryReader(),
		Plan:   runnable,
		Budget: StepBudget{SoftDeadline: time.Now().Add(-time.Second)},
	})
	require.NoError(t, err)
	require.Empty(t, result.Mutations)
	require.True(t, result.SoftDeadlineExceeded)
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
		Candidates: []BackfillCandidate{{CollectionShortID: 7, DocShortID: 1, ContinuationGeneration: [16]byte{1}}},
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

	t.Run("missing continuation generation", func(t *testing.T) {
		reader := newEngineMemoryReader()
		runnable := engineRunnablePlan(t, 10)
		state := engineViewState(runnable, 0, 0)
		enginePutViewState(t, reader, runnable.ViewShortID, state)
		runnable.State = &state
		result, err := BackfillStep(context.Background(), BackfillRequest{
			Reader: reader, Plan: runnable,
			Candidates: []BackfillCandidate{{CollectionShortID: 7, DocShortID: 1}},
		})
		require.ErrorIs(t, err, ErrCorruptViewState)
		require.Empty(t, result.Mutations)
	})
}

func TestBackfillStepProcessesEachPhysicalSourceWithAtomicCursor(t *testing.T) {
	view, sources, parent, child, _ := relationCompilerFixture(true)
	plan, err := Compile(view, sources, nil)
	require.NoError(t, err)
	require.NoError(t, plan.BindSourceShortIDs(map[string]uint32{
		parent.CollectionID: 7,
		child.CollectionID:  8,
	}))
	runnable := RunnablePlan{ViewShortID: 10, Epoch: 1, Plan: plan}
	state := ViewState{
		Version: ViewStateVersion, Lifecycle: ViewLifecycleBuilding,
		Fingerprint: plan.Fingerprint, BuildEpoch: 1,
		ScanCursors: map[string][]byte{"7": nil, "8": nil},
	}
	reader := newEngineMemoryReader()
	enginePutViewState(t, reader, runnable.ViewShortID, state)
	runnable.State = &state
	reader.docs[engineDocRef{collection: 7, document: 1}] = core.Doc{
		Fields: core.DocFields{"parent", "name", nil}, CollectionVersionID: parent.VersionID,
	}

	first, err := BackfillStep(context.Background(), BackfillRequest{
		Reader: reader, Plan: runnable, AtEOF: true,
		Candidates: []BackfillCandidate{{
			CollectionShortID: 7, DocShortID: 1, ContinuationGeneration: [16]byte{1},
		}},
		Budget: StepBudget{MaxEntries: 1},
	})
	require.NoError(t, err)
	require.Equal(t, 1, first.CompletedEntries)
	reader.apply(first)
	state = engineReadViewState(t, reader, runnable.ViewShortID)
	require.Empty(t, state.ScanCursors["7"])
	require.Nil(t, state.ScanCursors["8"])

	runnable.State = &state
	reader.docs[engineDocRef{collection: 8, document: 2}] = core.Doc{
		Fields: core.DocFields{"child", nil, "title", "parent"}, CollectionVersionID: child.VersionID,
	}
	second, err := BackfillStep(context.Background(), BackfillRequest{
		Reader: reader, Plan: runnable, AtEOF: true,
		Candidates: []BackfillCandidate{{
			CollectionShortID: 8, DocShortID: 2, ContinuationGeneration: [16]byte{2},
		}},
		Budget: StepBudget{MaxEntries: 1},
	})
	require.NoError(t, err)
	require.Equal(t, 1, second.CompletedEntries)
	reader.apply(second)
	state = engineReadViewState(t, reader, runnable.ViewShortID)
	require.Empty(t, state.ScanCursors["7"])
	require.Empty(t, state.ScanCursors["8"])
}

func TestBackfillStepRunsEveryRoleForOnePhysicalDocument(t *testing.T) {
	view, sources, parent, child, relationField := relationCompilerFixture(true)
	query := view.Query.Value()
	require.IsType(t, &request.Select{}, query.Query.Fields[0])
	first, ok := query.Query.Fields[0].(*request.Select)
	require.True(t, ok)
	query.Query.Fields = append(query.Query.Fields, &request.Select{
		Field:       first.Field,
		ChildSelect: first.ChildSelect,
	})
	view.Query = immutable.Some(query)
	plan, err := Compile(view, sources, nil)
	require.NoError(t, err)
	require.NoError(t, plan.BindSourceShortIDs(map[string]uint32{
		parent.CollectionID: 7,
		child.CollectionID:  8,
	}))
	require.Len(t, plan.ByCollection[8], 2)
	runnable := RunnablePlan{ViewShortID: 10, Epoch: 1, Plan: plan}
	state := ViewState{
		Version: ViewStateVersion, Lifecycle: ViewLifecycleBuilding,
		Fingerprint: plan.Fingerprint, BuildEpoch: 1,
		ScanCursors: map[string][]byte{"7": {}, "8": nil},
	}
	reader := newEngineMemoryReader()
	enginePutViewState(t, reader, runnable.ViewShortID, state)
	runnable.State = &state
	reader.docs[engineDocRef{collection: 8, document: 2}] = core.Doc{
		Fields: core.DocFields{"child", nil, "title", "parent"}, CollectionVersionID: child.VersionID,
	}

	result, err := BackfillStep(context.Background(), BackfillRequest{
		Reader: reader, Plan: runnable,
		Candidates: []BackfillCandidate{{
			CollectionShortID: 8, DocShortID: 2, ContinuationGeneration: [16]byte{3},
		}},
		Budget: StepBudget{MaxEntries: 1},
	})
	require.NoError(t, err)
	for ordinal := range 2 {
		roleID := selectedRoleID(rootSourceID, ordinal, relationField)
		traceKey := keys.NewViewTraceKey(
			10, 1, []byte(plan.Roles[roleID].baseID), []byte("child"), 2,
		).Bytes()
		require.True(t, engineHasPut(result, traceKey))
	}
	require.True(t, engineHasPut(result, keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, []byte("parent")).Bytes()))
}
