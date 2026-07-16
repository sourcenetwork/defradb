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
	"fmt"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/internal/dataflow"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/views"
)

func TestOrderedViewBackfillIDsWrapAfterCursor(t *testing.T) {
	entries := map[uint32]viewCatalogEntry{
		30: {ViewShortID: 30},
		10: {ViewShortID: 10},
		20: {ViewShortID: 20},
	}
	require.Equal(t, []uint32{10, 20, 30}, orderedViewBackfillIDs(entries, 0))
	require.Equal(t, []uint32{30, 10, 20}, orderedViewBackfillIDs(entries, 20))
	require.Equal(t, []uint32{10, 20, 30}, orderedViewBackfillIDs(entries, 30))
	require.Equal(t, []uint32{30, 10, 20}, orderedViewBackfillIDs(entries, 25))
}

func TestBackfillSourceSelectsSmallestIncompletePhysicalSource(t *testing.T) {
	plan := &views.Plan{ByCollection: map[uint32][]dataflow.SourceID{
		9: nil,
		3: nil,
		7: nil,
	}}
	state := views.ViewState{ScanCursors: map[string][]byte{
		"3": {},
		"7": viewBackfillCursor(4),
		"9": nil,
	}}

	source, cursor, err := backfillSource(plan, state)
	require.NoError(t, err)
	require.Equal(t, uint32(7), source)
	require.Equal(t, viewBackfillCursor(4), cursor)

	state.ScanCursors["7"] = []byte{}
	source, cursor, err = backfillSource(plan, state)
	require.NoError(t, err)
	require.Equal(t, uint32(9), source)
	require.Nil(t, cursor)

	state.ScanCursors["9"] = []byte{}
	source, cursor, err = backfillSource(plan, state)
	require.NoError(t, err)
	require.Zero(t, source)
	require.Nil(t, cursor)

	delete(state.ScanCursors, "7")
	_, _, err = backfillSource(plan, state)
	require.ErrorContains(t, err, "source 7 has no cursor")
}

func TestCollectViewBackfillCandidatesOrderedDedupeAndBudget(t *testing.T) {
	ctx, db := newViewBackfillCandidateDB(t)
	const sourceShortID uint32 = 7
	putViewBackfillDatastoreKeys(t, ctx, db,
		keys.DataStoreKey{CollectionShortID: sourceShortID, InstanceType: keys.ValueKey, DocShortID: 3, FieldID: "2"},
		keys.DataStoreKey{CollectionShortID: sourceShortID, InstanceType: keys.ValueKey, DocShortID: 1, FieldID: "2"},
		keys.DataStoreKey{CollectionShortID: sourceShortID, InstanceType: keys.ValueKey, DocShortID: 2, FieldID: "1"},
		keys.DataStoreKey{CollectionShortID: sourceShortID, InstanceType: keys.ValueKey, DocShortID: 1, FieldID: "1"},
		keys.DataStoreKey{CollectionShortID: sourceShortID, InstanceType: keys.PriorityKey, DocShortID: 4, FieldID: "1"},
		keys.DataStoreKey{CollectionShortID: sourceShortID, InstanceType: keys.DeletedKey, DocShortID: 5},
	)

	snapshot := newViewStepSnapshot(db)
	candidates, atEOF, err := collectViewBackfillCandidates(ctx, snapshot, sourceShortID, nil, 2)
	snapshot.Discard()
	require.NoError(t, err)
	require.False(t, atEOF)
	require.Equal(t, []uint64{1, 2}, viewBackfillCandidateIDs(candidates))
	for _, candidate := range candidates {
		require.NotEqual(t, [16]byte{}, candidate.ContinuationGeneration)
	}

	snapshot = newViewStepSnapshot(db)
	candidates, atEOF, err = collectViewBackfillCandidates(ctx, snapshot, sourceShortID, viewBackfillCursor(2), 2)
	snapshot.Discard()
	require.NoError(t, err)
	require.True(t, atEOF)
	require.Equal(t, []uint64{3}, viewBackfillCandidateIDs(candidates))
	for _, candidate := range candidates {
		require.NotEqual(t, [16]byte{}, candidate.ContinuationGeneration)
	}
}

func TestCollectViewBackfillCandidatesNilWatermarkAndEOF(t *testing.T) {
	ctx, db := newViewBackfillCandidateDB(t)
	const sourceShortID uint32 = 9
	putViewBackfillDatastoreKeys(t, ctx, db,
		keys.DataStoreKey{CollectionShortID: sourceShortID, InstanceType: keys.ValueKey, DocShortID: 4, FieldID: "1"},
		keys.DataStoreKey{CollectionShortID: sourceShortID, InstanceType: keys.ValueKey, DocShortID: 8, FieldID: "1"},
	)

	tests := []struct {
		name        string
		cursor      []byte
		expected    []uint64
		expectedEOF bool
	}{
		{name: "nil starts at first document", expected: []uint64{4, 8}, expectedEOF: true},
		{name: "watermark is exclusive", cursor: viewBackfillCursor(4), expected: []uint64{8}, expectedEOF: true},
		{name: "watermark past last document", cursor: viewBackfillCursor(8), expectedEOF: true},
		{name: "maximum watermark is EOF", cursor: viewBackfillCursor(^uint64(0)), expectedEOF: true},
		{name: "empty cursor is durable EOF", cursor: []byte{}, expectedEOF: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			snapshot := newViewStepSnapshot(db)
			candidates, atEOF, err := collectViewBackfillCandidates(
				ctx,
				snapshot,
				sourceShortID,
				test.cursor,
				8,
			)
			snapshot.Discard()
			require.NoError(t, err)
			require.Equal(t, test.expectedEOF, atEOF)
			require.Equal(t, test.expected, viewBackfillCandidateIDs(candidates))
		})
	}
}

func TestCollectViewBackfillCandidatesRejectsInvalidCursorAndBudget(t *testing.T) {
	ctx, db := newViewBackfillCandidateDB(t)
	for _, test := range []struct {
		name   string
		cursor []byte
		limit  int
	}{
		{name: "short cursor", cursor: []byte{1}, limit: 1},
		{name: "zero watermark", cursor: make([]byte, 8), limit: 1},
		{name: "zero limit", limit: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			snapshot := newViewStepSnapshot(db)
			_, _, err := collectViewBackfillCandidates(ctx, snapshot, 1, test.cursor, test.limit)
			snapshot.Discard()
			require.Error(t, err)
		})
	}
}

func TestStepViewBackfillLiveWriteDuringBuildIsCaptured(t *testing.T) {
	fixture := newViewBackfillFixture(t, viewStepStoreFactories()[0], []string{"Ada"}, 1)
	fixture.db.viewWorker.config.MaxEntries = 100

	worked, err := fixture.db.stepViewBackfill(fixture.ctx, fixture.db.viewWorker)
	require.NoError(t, err)
	require.True(t, worked)
	state := readDurableViewBackfillState(t, fixture.ctx, fixture.db, fixture.entries[0].ViewShortID)
	require.NotNil(t, state.ScanCursors[fmt.Sprint(fixture.sourceShortID)])
	require.Empty(t, state.ScanCursors[fmt.Sprint(fixture.sourceShortID)])

	doc := addViewBackfillDocument(t, fixture.ctx, fixture.source, "Grace")
	_, docShortID := viewStepDocumentRef(t, fixture.ctx, fixture.db, fixture.source, doc)
	dirty := readCapturedDirty(t, fixture.db)
	require.Len(t, dirty, 1)
	require.Equal(t, fixture.sourceShortID, dirty[0].entry.CollectionShortID)
	require.Equal(t, docShortID, dirty[0].entry.DocShortID)
}

func TestStepViewBackfillAbsentCandidateStillAdvances(t *testing.T) {
	ctx := context.Background()
	db := newViewStepTestDB(t, ctx, viewStepStoreFactories()[0])
	db.viewWorker.stop()
	source := addViewBackfillSource(t, ctx, db)
	doc := addViewBackfillDocument(t, ctx, source, "gone")
	_, docShortID := viewStepDocumentRef(t, ctx, db, source, doc)
	entries, sourceShortID := addViewBackfillViews(t, ctx, db, source, 1)
	seedViewBackfillState(t, ctx, db, entries[0], sourceShortID, 1, views.ViewLifecycleBuilding)

	snapshot := newViewStepSnapshot(db)
	candidates, _, err := collectViewBackfillCandidates(ctx, snapshot, sourceShortID, nil, 10)
	snapshot.Discard()
	require.NoError(t, err)
	require.Equal(t, []uint64{docShortID}, viewBackfillCandidateIDs(candidates))

	deleted, err := source.DeleteDocument(ctx, doc.ID())
	require.NoError(t, err)
	require.True(t, deleted)
	snapshot = newViewStepSnapshot(db)
	_, found, err := newViewStepReader(db, snapshot, entries[0].SourceDefinitions).
		ReadDocument(ctx, sourceShortID, docShortID)
	snapshot.Discard()
	require.NoError(t, err)
	require.False(t, found)

	worked, err := db.stepViewBackfill(ctx, db.viewWorker)
	require.NoError(t, err)
	require.True(t, worked)
	state := readDurableViewBackfillState(t, ctx, db, entries[0].ViewShortID)
	require.NotNil(t, state.ScanCursors[fmt.Sprint(sourceShortID)])
	require.Empty(t, state.ScanCursors[fmt.Sprint(sourceShortID)])
	require.Empty(t, readViewBackfillPrefix(t, ctx, db, keys.NewViewTraceEpochPrefix(entries[0].ViewShortID, 1).Bytes()))
}

func TestStepViewBackfillRoundRobinAcrossBatches(t *testing.T) {
	fixture := newViewBackfillFixture(t, viewStepStoreFactories()[0], []string{"one", "two", "three"}, 2)
	fixture.db.viewWorker.config.MaxEntries = 1

	worked, err := fixture.db.stepViewBackfill(fixture.ctx, fixture.db.viewWorker)
	require.NoError(t, err)
	require.True(t, worked)
	require.Equal(t, fixture.entries[0].ViewShortID, fixture.db.viewWorker.nextBackfill)
	firstState := readDurableViewBackfillState(t, fixture.ctx, fixture.db, fixture.entries[0].ViewShortID)
	require.Equal(t, uint64(1), binary.BigEndian.Uint64(firstState.ScanCursors[fmt.Sprint(fixture.sourceShortID)]))
	require.Equal(t, uint64(2), firstState.StepCount)

	worked, err = fixture.db.stepViewBackfill(fixture.ctx, fixture.db.viewWorker)
	require.NoError(t, err)
	require.True(t, worked)
	require.Equal(t, fixture.entries[1].ViewShortID, fixture.db.viewWorker.nextBackfill)
	secondState := readDurableViewBackfillState(t, fixture.ctx, fixture.db, fixture.entries[1].ViewShortID)
	require.Equal(t, uint64(1), binary.BigEndian.Uint64(secondState.ScanCursors[fmt.Sprint(fixture.sourceShortID)]))
	require.Equal(t, uint64(2), secondState.StepCount)

	worked, err = fixture.db.stepViewBackfill(fixture.ctx, fixture.db.viewWorker)
	require.NoError(t, err)
	require.True(t, worked)
	require.Equal(t, fixture.entries[0].ViewShortID, fixture.db.viewWorker.nextBackfill)
	firstState = readDurableViewBackfillState(t, fixture.ctx, fixture.db, fixture.entries[0].ViewShortID)
	require.Equal(t, uint64(2), binary.BigEndian.Uint64(firstState.ScanCursors[fmt.Sprint(fixture.sourceShortID)]))
	require.Equal(t, uint64(3), firstState.StepCount)
}

func TestStepViewBackfillOversizedUnitDegradesDeterministically(t *testing.T) {
	fixture := newViewBackfillFixture(t, viewStepStoreFactories()[0], []string{"Ada"}, 1)
	fixture.db.viewWorker.config.MaxBytes = 1

	worked, err := fixture.db.stepViewBackfill(fixture.ctx, fixture.db.viewWorker)
	require.NoError(t, err)
	require.True(t, worked)
	state := readDurableViewBackfillState(t, fixture.ctx, fixture.db, fixture.entries[0].ViewShortID)
	require.Equal(t, views.ViewLifecycleDegraded, state.Lifecycle)
	require.Equal(t, state.BuildEpoch, state.AbandonedThrough)
	require.Contains(t, state.DegradedReason, "maximum is 1")
	require.Nil(t, state.ScanCursors)
	require.Equal(t, uint64(2), state.StepCount)
}

func TestStepViewBackfillRebuildWaitsForOldEpochGC(t *testing.T) {
	fixture := newViewBackfillFixture(t, viewStepStoreFactories()[0], []string{"Ada"}, 1)
	entry := fixture.entries[0]
	seedViewBackfillState(t, fixture.ctx, fixture.db, entry, fixture.sourceShortID, 2, views.ViewLifecycleRebuilding)
	oldWorkKey := keys.NewViewWorkKey(entry.ViewShortID, 1, keys.ViewWorkRow, []byte("old")).Bytes()
	require.NoError(t, fixture.db.commitViewMutations(fixture.ctx, []views.Mutation{{Key: oldWorkKey, Value: []byte{}}}))

	worked, err := fixture.db.stepViewBackfill(fixture.ctx, fixture.db.viewWorker)
	require.NoError(t, err)
	require.False(t, worked)
	require.Zero(t, fixture.db.viewWorker.nextBackfill)

	require.NoError(t, fixture.db.commitViewMutations(fixture.ctx, []views.Mutation{{Key: oldWorkKey, Delete: true}}))
	worked, err = fixture.db.stepViewBackfill(fixture.ctx, fixture.db.viewWorker)
	require.NoError(t, err)
	require.True(t, worked)
	require.Equal(t, entry.ViewShortID, fixture.db.viewWorker.nextBackfill)
	require.NotEmpty(t, readViewBackfillPrefix(t, fixture.ctx, fixture.db,
		keys.NewViewTraceEpochPrefix(entry.ViewShortID, 2).Bytes()))
}

func TestStepViewBackfillDiscardsSnapshotBeforeBlindCommit(t *testing.T) {
	fixture := newViewBackfillFixture(t, viewStepStoreFactories()[2], []string{"Ada"}, 1)
	worked, err := fixture.db.stepViewBackfill(fixture.ctx, fixture.db.viewWorker)
	require.NoError(t, err)
	require.True(t, worked)
	require.NotEmpty(t, readViewBackfillPrefix(t, fixture.ctx, fixture.db,
		keys.NewViewTraceEpochPrefix(fixture.entries[0].ViewShortID, 1).Bytes()))
}

type viewBackfillFixture struct {
	ctx           context.Context
	db            *DB
	source        client.Collection
	sourceShortID uint32
	entries       []viewCatalogEntry
}

func newViewBackfillFixture(
	t *testing.T,
	factory viewStepStoreFactory,
	documentNames []string,
	viewCount int,
) viewBackfillFixture {
	t.Helper()
	ctx := context.Background()
	db := newViewStepTestDB(t, ctx, factory)
	db.viewWorker.stop()
	source := addViewBackfillSource(t, ctx, db)
	for _, name := range documentNames {
		addViewBackfillDocument(t, ctx, source, name)
	}
	entries, sourceShortID := addViewBackfillViews(t, ctx, db, source, viewCount)
	for _, entry := range entries {
		seedViewBackfillState(t, ctx, db, entry, sourceShortID, 1, views.ViewLifecycleBuilding)
	}
	return viewBackfillFixture{
		ctx: ctx, db: db, source: source, sourceShortID: sourceShortID, entries: entries,
	}
}

func addViewBackfillSource(t *testing.T, ctx context.Context, db *DB) client.Collection {
	t.Helper()
	_, err := db.AddCollection(ctx, `type User { name: String }`)
	require.NoError(t, err)
	source, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)
	return source
}

func addViewBackfillDocument(
	t *testing.T,
	ctx context.Context,
	source client.Collection,
	name string,
) *client.Document {
	t.Helper()
	document, err := client.NewDocFromJSON(ctx, fmt.Appendf(nil, `{"name":%q}`, name), source.Version())
	require.NoError(t, err)
	require.NoError(t, source.AddDocument(ctx, document))
	return document
}

func addViewBackfillViews(
	t *testing.T,
	ctx context.Context,
	db *DB,
	source client.Collection,
	count int,
) ([]viewCatalogEntry, uint32) {
	t.Helper()
	for index := 0; index < count; index++ {
		_, err := db.AddView(
			ctx,
			`User { name }`,
			fmt.Sprintf(`type UserView%d @materialized(if: true, incremental: true) { name: String }`, index),
		)
		require.NoError(t, err)
	}
	catalog, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	entries := make([]viewCatalogEntry, 0, len(catalog.Entries))
	for _, entry := range catalog.Entries {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ViewShortID < entries[j].ViewShortID })
	require.Len(t, entries, count)
	require.Len(t, entries[0].TrackedSourceShortIDs, 1)
	return entries, entries[0].TrackedSourceShortIDs[0]
}

func seedViewBackfillState(
	t *testing.T,
	ctx context.Context,
	db *DB,
	entry viewCatalogEntry,
	sourceShortID uint32,
	epoch uint64,
	lifecycle views.ViewLifecycle,
) {
	t.Helper()
	state := views.ViewState{
		Version:     views.ViewStateVersion,
		Lifecycle:   lifecycle,
		Fingerprint: entry.Fingerprint,
		BuildEpoch:  epoch,
		ScanCursors: map[string][]byte{fmt.Sprint(sourceShortID): nil},
		StepCount:   1,
	}
	if lifecycle == views.ViewLifecycleRebuilding {
		state.AbandonedThrough = epoch - 1
	}
	encoded, err := views.EncodeViewState(state)
	require.NoError(t, err)
	require.NoError(t, db.commitViewMutations(ctx, []views.Mutation{{
		Key: keys.NewViewStateKey(entry.ViewShortID).Bytes(), Value: encoded,
	}}))
}

func readDurableViewBackfillState(
	t *testing.T,
	ctx context.Context,
	db *DB,
	viewShortID uint32,
) views.ViewState {
	t.Helper()
	snapshot := newViewStepSnapshot(db)
	defer snapshot.Discard()
	state, found, err := readViewBackfillState(ctx, newViewStepReader(db, snapshot, nil), viewShortID)
	require.NoError(t, err)
	require.True(t, found)
	return state
}

func readViewBackfillPrefix(t *testing.T, ctx context.Context, db *DB, prefix []byte) [][]byte {
	t.Helper()
	snapshot := newViewStepSnapshot(db)
	defer snapshot.Discard()
	iterator, err := newViewStepReader(db, snapshot, nil).Scan(ctx, prefix)
	require.NoError(t, err)
	defer func() { require.NoError(t, iterator.Close()) }()
	var result [][]byte
	for {
		hasNext, err := iterator.Next()
		require.NoError(t, err)
		if !hasNext {
			return result
		}
		result = append(result, append([]byte(nil), iterator.Key()...))
	}
}

func newViewBackfillCandidateDB(t *testing.T) (context.Context, *DB) {
	t.Helper()
	ctx := context.Background()
	return ctx, newViewStepTestDB(t, ctx, viewStepStoreFactories()[0])
}

func putViewBackfillDatastoreKeys(
	t *testing.T,
	ctx context.Context,
	db *DB,
	dataKeys ...keys.DataStoreKey,
) {
	t.Helper()
	txn := datastore.NewTxnFrom(
		db.rootstore,
		db.lockSet,
		db.previousTxnID.Add(1),
		false,
		db.blockStoreChunkSize,
	)
	defer txn.Discard()
	ctx = datastore.CtxSetTxn(ctx, txn)
	for index := range dataKeys {
		require.NoError(t, txn.Datastore().Set(ctx, dataKeys[index], []byte{1}))
	}
	require.NoError(t, txn.Commit())
}

func viewBackfillCursor(docShortID uint64) []byte {
	cursor := make([]byte, 8)
	binary.BigEndian.PutUint64(cursor, docShortID)
	return cursor
}

func viewBackfillCandidateIDs(candidates []views.BackfillCandidate) []uint64 {
	if len(candidates) == 0 {
		return nil
	}
	ids := make([]uint64, len(candidates))
	for index, candidate := range candidates {
		ids[index] = candidate.DocShortID
	}
	return ids
}
