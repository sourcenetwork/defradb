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
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/corekv"
	"github.com/sourcenetwork/immutable"
	"github.com/sourcenetwork/lens/host-go/config/model"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/internal/db/id"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/views"
)

func addCatalogTestView(t *testing.T, db *DB) (client.Collection, client.CollectionVersion, uint32, uint32) {
	t.Helper()
	ctx := context.Background()
	_, err := db.AddCollection(ctx, `type User { name: String age: Int }`)
	require.NoError(t, err)
	source, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)
	viewDefinitions, err := db.AddView(
		ctx,
		`User { name }`,
		`type UserView @materialized(if: true, incremental: true) { name: String }`,
	)
	require.NoError(t, err)
	require.Len(t, viewDefinitions, 1)

	txn, txnCtx := newCaptureTestTxn(t, db)
	defer txn.Discard()
	sourceShortID, err := id.GetCollectionShortID(txnCtx, source.Version().CollectionID)
	require.NoError(t, err)
	viewShortID, err := id.GetCollectionShortID(txnCtx, viewDefinitions[0].CollectionID)
	require.NoError(t, err)
	return source, viewDefinitions[0], sourceShortID, viewShortID
}

func readCatalogInvalidations(t *testing.T, db *DB, viewShortID uint32) []views.Invalidation {
	t.Helper()
	iter, err := db.Multistore().Systemstore().Iterator(context.Background(), corekv.IterOptions{
		Prefix: keys.NewViewInvalidationSubjectPrefix(viewShortID).Bytes(),
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, iter.Close()) }()
	var result []views.Invalidation
	for {
		hasNext, err := iter.Next()
		require.NoError(t, err)
		if !hasNext {
			return result
		}
		value, err := iter.Value()
		require.NoError(t, err)
		invalidation, err := views.DecodeInvalidation(value)
		require.NoError(t, err)
		result = append(result, invalidation)
	}
}

func TestViewCatalogPublishesNewViewAndTrackedSource(t *testing.T) {
	db := newCaptureDB(t)
	source, view, sourceShortID, viewShortID := addCatalogTestView(t, db)

	snapshot, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	require.Len(t, snapshot.Entries, 1)
	entry := snapshot.Entries[viewShortID]
	require.Equal(t, view.VersionID, entry.ViewVersionID)
	require.Equal(t, view, entry.Definition)
	require.NotNil(t, entry.Plan)
	require.NotEmpty(t, entry.Fingerprint)
	require.Equal(t, []uint32{sourceShortID}, entry.TrackedSourceShortIDs)
	require.Equal(t, source.Version(), entry.SourceDefinitions[sourceShortID])
	require.Equal(t, map[uint32]struct{}{sourceShortID: {}}, snapshot.Tracked)
	require.Equal(t, snapshot.Tracked, db.viewCapture.trackedCollections())
	require.Empty(t, readCatalogInvalidations(t, db, viewShortID))

	entry.Definition.Fields[0].Name = "mutated"
	entry.SourceShortIDs[view.CollectionID] = 999
	mutatedSource := entry.SourceDefinitions[sourceShortID]
	mutatedSource.Fields[0].Name = "mutated"
	entry.SourceDefinitions[sourceShortID] = mutatedSource
	fresh, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	require.Equal(t, view, fresh.Entries[viewShortID].Definition)
	require.NotContains(t, fresh.Entries[viewShortID].SourceShortIDs, view.CollectionID)
	require.Equal(t, source.Version(), fresh.Entries[viewShortID].SourceDefinitions[sourceShortID])
}

func TestViewCatalogSourceChangeStagesMarkerAndChangesFingerprint(t *testing.T) {
	db := newCaptureDB(t)
	_, _, _, viewShortID := addCatalogTestView(t, db)
	before, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	oldFingerprint := before.Entries[viewShortID].Fingerprint

	err = db.PatchCollection(
		context.Background(),
		`[{"op":"add","path":"/User/Fields/-","value":{"Name":"city","Kind":"String"}}]`,
		immutable.None[model.Lens](),
	)
	require.NoError(t, err)
	after, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	require.NotEqual(t, oldFingerprint, after.Entries[viewShortID].Fingerprint)
	invalidations := readCatalogInvalidations(t, db, viewShortID)
	require.Len(t, invalidations, 1)
	require.Equal(t, views.InvalidationReasonDefinition, invalidations[0].Reason)
	require.Equal(t, views.InvalidationPhaseReady, invalidations[0].Phase)
}

func TestViewCatalogIndexOnlyCommitDoesNotRebuild(t *testing.T) {
	db := newCaptureDB(t)
	source, _, _, viewShortID := addCatalogTestView(t, db)
	before, err := db.viewCatalog.snapshot()
	require.NoError(t, err)

	_, err = source.NewIndex(context.Background(), client.NewIndexRequest{
		Fields: []client.IndexedFieldDescription{{Name: "age"}},
	})
	require.NoError(t, err)
	after, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	require.Equal(t, before.Entries[viewShortID].Fingerprint, after.Entries[viewShortID].Fingerprint)
	require.Same(t, before.Entries[viewShortID].Plan, after.Entries[viewShortID].Plan)
	require.Empty(t, readCatalogInvalidations(t, db, viewShortID))
}

func TestViewCatalogDeletionRemovesEntryAndTrackingAndMarksOldView(t *testing.T) {
	db := newCaptureDB(t)
	_, _, sourceShortID, viewShortID := addCatalogTestView(t, db)
	require.Contains(t, db.viewCapture.trackedCollections(), sourceShortID)

	require.NoError(t, db.DeleteCollection(context.Background(), []string{"UserView"}))
	snapshot, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	require.NotContains(t, snapshot.Entries, viewShortID)
	require.NotContains(t, snapshot.Tracked, sourceShortID)
	require.NotContains(t, db.viewCapture.trackedCollections(), sourceShortID)
	require.Len(t, readCatalogInvalidations(t, db, viewShortID), 1)
}

func TestViewCatalogFailedDefinitionCommitPublishesNothing(t *testing.T) {
	db := newCaptureDB(t)
	_, _, sourceShortID, viewShortID := addCatalogTestView(t, db)
	before, err := db.viewCatalog.snapshot()
	require.NoError(t, err)

	failedTxn, failedCtx := newCaptureTestTxn(t, db)
	winningTxn, winningCtx := newCaptureTestTxn(t, db)
	conflictKey := []byte("/view-catalog-conflict")
	_, err = failedTxn.Systemstore().Get(failedCtx, conflictKey)
	require.Error(t, err)
	require.NoError(t, failedTxn.Systemstore().Set(failedCtx, conflictKey, []byte("failed")))
	require.NoError(t, winningTxn.Systemstore().Set(winningCtx, conflictKey, []byte("winner")))
	err = failedTxn.PatchCollection(
		failedCtx,
		`[{"op":"add","path":"/User/Fields/-","value":{"Name":"city","Kind":"String"}}]`,
		immutable.None[model.Lens](),
	)
	require.NoError(t, err)
	require.NoError(t, winningTxn.Commit())
	require.Error(t, failedTxn.Commit())

	after, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	require.Equal(t, before.Entries[viewShortID].Fingerprint, after.Entries[viewShortID].Fingerprint)
	require.Equal(t, map[uint32]struct{}{sourceShortID: {}}, db.viewCapture.trackedCollections())
	require.Empty(t, readCatalogInvalidations(t, db, viewShortID))
}

func TestViewCatalogRejectsStaleDefinitionTransaction(t *testing.T) {
	db := newCaptureDB(t)
	first, firstCtx := newCaptureTestTxn(t, db)
	second, secondCtx := newCaptureTestTxn(t, db)
	defer second.Discard()
	recordViewCompilationChange(firstCtx)
	recordViewCompilationChange(secondCtx)

	before, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	require.NoError(t, first.Commit())
	after, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	require.Equal(t, before.Generation+1, after.Generation)

	err = second.Commit()
	require.ErrorContains(t, err, "stale view catalog generation")
	unchanged, snapshotErr := db.viewCatalog.snapshot()
	require.NoError(t, snapshotErr)
	require.Equal(t, after.Generation, unchanged.Generation)
}

func TestViewCatalogManualCompilationIsDeterministic(t *testing.T) {
	db := newCaptureDB(t)
	_, _, _, viewShortID := addCatalogTestView(t, db)
	txn, txnCtx := newCaptureTestTxn(t, db)
	defer txn.Discard()

	first, err := db.compileViewCatalog(txnCtx)
	require.NoError(t, err)
	second, err := db.compileViewCatalog(txnCtx)
	require.NoError(t, err)
	require.Equal(t, first.Entries[viewShortID].Fingerprint, second.Entries[viewShortID].Fingerprint)
	require.Equal(t, first.Tracked, second.Tracked)

	require.NoError(t, db.reloadViewCatalog(context.Background()))
	published, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	require.Equal(t, first.Entries[viewShortID].Fingerprint, published.Entries[viewShortID].Fingerprint)
}

func catalogIncrementalDefinition(t *testing.T, definitions []client.CollectionVersion) client.CollectionVersion {
	t.Helper()
	for _, definition := range definitions {
		if definition.IsIncremental {
			return definition
		}
	}
	require.FailNow(t, "incremental view definition not returned")
	return client.CollectionVersion{}
}

func TestViewCatalogTracksRelationSourceClosure(t *testing.T) {
	db := newCaptureDB(t)
	ctx := context.Background()
	_, err := db.AddCollection(ctx, `
		type Author { name: String books: [Book] }
		type Book { name: String author: Author }
	`)
	require.NoError(t, err)
	author, err := db.GetCollectionByName(ctx, "Author")
	require.NoError(t, err)
	book, err := db.GetCollectionByName(ctx, "Book")
	require.NoError(t, err)
	viewsAdded, err := db.AddView(ctx, `Author { name books { name } }`, `
		type AuthorRelationView @materialized(if: true, incremental: true) {
			name: String
			books: [BookRelationView]
		}
		interface BookRelationView { name: String }
	`)
	require.NoError(t, err)
	require.NotEmpty(t, viewsAdded)
	txn, txnCtx := newCaptureTestTxn(t, db)
	defer txn.Discard()
	authorShortID, err := id.GetCollectionShortID(txnCtx, author.Version().CollectionID)
	require.NoError(t, err)
	bookShortID, err := id.GetCollectionShortID(txnCtx, book.Version().CollectionID)
	require.NoError(t, err)
	viewShortID, err := id.GetCollectionShortID(txnCtx, catalogIncrementalDefinition(t, viewsAdded).CollectionID)
	require.NoError(t, err)
	snapshot, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	entry := snapshot.Entries[viewShortID]
	require.ElementsMatch(t, []uint32{authorShortID, bookShortID}, entry.TrackedSourceShortIDs)
	require.Equal(t, author.Version(), entry.SourceDefinitions[authorShortID])
	require.Equal(t, book.Version(), entry.SourceDefinitions[bookShortID])
	require.ElementsMatch(t, []string{author.Version().CollectionID, book.Version().CollectionID}, entry.Plan.SourceCollectionIDs())
	require.Contains(t, snapshot.Tracked, authorShortID)
	require.Contains(t, snapshot.Tracked, bookShortID)
}

func TestViewCatalogTracksHiddenRelationAndRelatedHistoryOnly(t *testing.T) {
	db := newCaptureDB(t)
	ctx := context.Background()
	_, err := db.AddCollection(ctx, `
		type Author { name: String books: [Book] }
		type Book { name: String author: Author }
	`)
	require.NoError(t, err)
	book, err := db.GetCollectionByName(ctx, "Book")
	require.NoError(t, err)
	viewsAdded, err := db.AddView(
		ctx,
		`Author(filter: {books: {name: {_eq: "wanted"}}}) { name }`,
		`type HiddenRelationView @materialized(if: true, incremental: true) { name: String }`,
	)
	require.NoError(t, err)
	txn, txnCtx := newCaptureTestTxn(t, db)
	defer txn.Discard()
	viewShortID, err := id.GetCollectionShortID(txnCtx, catalogIncrementalDefinition(t, viewsAdded).CollectionID)
	require.NoError(t, err)
	bookShortID, err := id.GetCollectionShortID(txnCtx, book.Version().CollectionID)
	require.NoError(t, err)
	before, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	require.Contains(t, before.Entries[viewShortID].TrackedSourceShortIDs, bookShortID)
	require.Len(t, before.Entries[viewShortID].Plan.SourceCollectionIDs(), 2)

	require.NoError(t, db.PatchCollection(
		ctx,
		`[{"op":"add","path":"/Book/Fields/-","value":{"Name":"isbn","Kind":"String"}}]`,
		immutable.None[model.Lens](),
	))
	related, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	require.NotEqual(t, before.Entries[viewShortID].Fingerprint, related.Entries[viewShortID].Fingerprint)
	relatedInvalidations := readCatalogInvalidations(t, db, viewShortID)
	require.Len(t, relatedInvalidations, 1)

	_, err = db.AddCollection(ctx, `type UnrelatedCatalogSource { value: String }`)
	require.NoError(t, err)
	unrelated, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	require.Equal(t, related.Entries[viewShortID].Fingerprint, unrelated.Entries[viewShortID].Fingerprint)
	require.Len(t, readCatalogInvalidations(t, db, viewShortID), len(relatedInvalidations))
}

func TestViewCatalogDeduplicatesSelfRelationPhysicalSource(t *testing.T) {
	db := newCaptureDB(t)
	ctx := context.Background()
	_, err := db.AddCollection(ctx, `
		type Employee {
			name: String
			manager: Employee @primary @relation(name: "org")
			reports: [Employee] @relation(name: "org")
		}
	`)
	require.NoError(t, err)
	employee, err := db.GetCollectionByName(ctx, "Employee")
	require.NoError(t, err)
	viewsAdded, err := db.AddView(ctx, `Employee { name manager { name } reports { name } }`, `
		type EmployeeRelationView @materialized(if: true, incremental: true) {
			name: String
			manager: EmployeeRelationNode
			reports: [EmployeeRelationNode]
		}
		interface EmployeeRelationNode { name: String }
	`)
	require.NoError(t, err)
	txn, txnCtx := newCaptureTestTxn(t, db)
	defer txn.Discard()
	employeeShortID, err := id.GetCollectionShortID(txnCtx, employee.Version().CollectionID)
	require.NoError(t, err)
	viewShortID, err := id.GetCollectionShortID(txnCtx, catalogIncrementalDefinition(t, viewsAdded).CollectionID)
	require.NoError(t, err)
	snapshot, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	entry := snapshot.Entries[viewShortID]
	require.Equal(t, []uint32{employeeShortID}, entry.TrackedSourceShortIDs)
	require.Equal(t, []string{employee.Version().CollectionID}, entry.Plan.SourceCollectionIDs())
	require.Len(t, entry.Plan.ByCollection[employeeShortID], 3)
}

func publishPlannerCatalog(t *testing.T, db *DB, viewShortID uint32, fingerprint string) {
	t.Helper()
	publish, err := db.viewCatalog.preparePublish(viewCatalogSnapshot{
		Entries: map[uint32]viewCatalogEntry{
			viewShortID: {
				ViewShortID:   viewShortID,
				ViewVersionID: "view-version",
				Definition:    client.CollectionVersion{Name: "View", VersionID: "view-version"},
				Fingerprint:   fingerprint,
			},
		},
	})
	require.NoError(t, err)
	publish()
}

func putPlannerViewState(t *testing.T, ctx context.Context, txn *Txn, viewShortID uint32, state views.ViewState) {
	t.Helper()
	data, err := views.EncodeViewState(state)
	require.NoError(t, err)
	require.NoError(t, txn.Systemstore().Set(ctx, keys.NewViewStateKey(viewShortID).Bytes(), data))
}

func TestIncrementalViewReadDecisionTable(t *testing.T) {
	const (
		viewShortID = uint32(41)
		fingerprint = "current-fingerprint"
	)
	baseState := views.ViewState{
		Version:     views.ViewStateVersion,
		Lifecycle:   views.ViewLifecycleActive,
		Fingerprint: fingerprint,
		BuildEpoch:  7,
	}
	tests := []struct {
		name          string
		state         *views.ViewState
		catalog       bool
		marker        bool
		corrupt       bool
		expectedEpoch uint64
		expectedServe bool
		expectedError bool
	}{
		{name: "missing state", catalog: true},
		{name: "missing catalog", state: &baseState, expectedEpoch: 7},
		{name: "building", state: func() *views.ViewState {
			value := baseState
			value.Lifecycle = views.ViewLifecycleBuilding
			return &value
		}(), catalog: true, expectedEpoch: 7},
		{name: "rebuilding", state: func() *views.ViewState {
			value := baseState
			value.Lifecycle = views.ViewLifecycleRebuilding
			return &value
		}(), catalog: true, expectedEpoch: 7},
		{name: "degraded", state: func() *views.ViewState {
			value := baseState
			value.Lifecycle = views.ViewLifecycleDegraded
			value.DegradedReason = "failed"
			return &value
		}(), catalog: true, expectedEpoch: 7},
		{name: "active", state: &baseState, catalog: true, expectedEpoch: 7, expectedServe: true},
		{name: "evaluation errors", state: func() *views.ViewState { value := baseState; value.EvaluationErrors = 1; return &value }(), catalog: true, expectedEpoch: 7},
		{name: "fingerprint mismatch", state: func() *views.ViewState { value := baseState; value.Fingerprint = "stale"; return &value }(), catalog: true, expectedEpoch: 7},
		{name: "pending marker", state: &baseState, catalog: true, marker: true, expectedEpoch: 7},
		{name: "dropping", state: func() *views.ViewState {
			value := baseState
			value.Lifecycle = views.ViewLifecycleDropping
			return &value
		}(), catalog: true, expectedEpoch: 7, expectedError: true},
		{name: "corrupt state", catalog: true, corrupt: true, expectedError: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db := newCaptureDB(t)
			if test.catalog {
				publishPlannerCatalog(t, db, viewShortID, fingerprint)
			}
			txn, txnCtx := newCaptureTestTxn(t, db)
			defer txn.Discard()
			switch {
			case test.corrupt:
				require.NoError(t, txn.Systemstore().Set(txnCtx, keys.NewViewStateKey(viewShortID).Bytes(), []byte{1, 2, 3}))
			case test.state != nil:
				putPlannerViewState(t, txnCtx, txn, viewShortID, *test.state)
			}
			if test.marker {
				marker, err := views.EncodeInvalidation(views.Invalidation{
					Reason: views.InvalidationReasonDefinition, Timestamp: 1, Phase: views.InvalidationPhaseReady,
				})
				require.NoError(t, err)
				require.NoError(t, txn.Systemstore().Set(
					txnCtx,
					keys.NewViewInvalidationKey(viewShortID, [16]byte{1}).Bytes(),
					marker,
				))
			}

			epoch, serve, err := db.IncrementalViewRead(txnCtx, viewShortID)
			if test.expectedError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, test.expectedEpoch, epoch)
			require.Equal(t, test.expectedServe, serve)
		})
	}
}
func TestIncrementalViewReadClassifiesTruncateSubjectsAsSources(t *testing.T) {
	const (
		viewShortID   = uint32(41)
		sourceShortID = uint32(99)
		fingerprint   = "current-fingerprint"
	)
	for _, test := range []struct {
		name          string
		subject       uint32
		expectedServe bool
	}{
		{name: "source marker affects view", subject: sourceShortID},
		{name: "numeric view collision is irrelevant", subject: viewShortID, expectedServe: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := newCaptureDB(t)
			publish, err := db.viewCatalog.preparePublish(viewCatalogSnapshot{Entries: map[uint32]viewCatalogEntry{
				viewShortID: {
					ViewShortID:           viewShortID,
					Fingerprint:           fingerprint,
					TrackedSourceShortIDs: []uint32{sourceShortID},
				},
			}})
			require.NoError(t, err)
			publish()

			txn, txnCtx := newCaptureTestTxn(t, db)
			defer txn.Discard()
			putPlannerViewState(t, txnCtx, txn, viewShortID, views.ViewState{
				Version: views.ViewStateVersion, Lifecycle: views.ViewLifecycleActive,
				Fingerprint: fingerprint, BuildEpoch: 1,
			})
			marker, err := views.EncodeInvalidation(views.Invalidation{
				Reason: views.InvalidationReasonTruncate, Phase: views.InvalidationPhaseReady,
			})
			require.NoError(t, err)
			require.NoError(t, txn.Systemstore().Set(
				txnCtx,
				keys.NewViewInvalidationKey(test.subject, [16]byte{1}).Bytes(),
				marker,
			))

			_, serve, err := db.IncrementalViewRead(txnCtx, viewShortID)
			require.NoError(t, err)
			require.Equal(t, test.expectedServe, serve)
		})
	}
}

func TestIncrementalViewReadRequiresCallerTransaction(t *testing.T) {
	db := newCaptureDB(t)
	_, _, err := db.IncrementalViewRead(context.Background(), 1)
	require.EqualError(t, err, "incremental view read requires a transaction")
}

func TestViewCatalogMixedDefinitionAndDocumentUsesPrePostUnion(t *testing.T) {
	db := newCaptureDB(t)
	_, _, oldSourceShortID, _ := addCatalogTestView(t, db)
	_, err := db.AddCollection(context.Background(), `type Project { name: String }`)
	require.NoError(t, err)
	project, err := db.GetCollectionByName(context.Background(), "Project")
	require.NoError(t, err)

	txn, txnCtx := newCaptureTestTxn(t, db)
	projectShortID, err := id.GetCollectionShortID(txnCtx, project.Version().CollectionID)
	require.NoError(t, err)
	recordDocumentWrite(txnCtx, oldSourceShortID, 1, "old")
	recordDocumentWrite(txnCtx, projectShortID, 2, "new")
	_, err = txn.AddView(
		txnCtx,
		`Project { name }`,
		`type ProjectView @materialized(if: true, incremental: true) { name: String }`,
	)
	require.NoError(t, err)
	require.NoError(t, txn.Commit())

	dirty := readCapturedDirty(t, db)
	require.Len(t, dirty, 2)
	require.Equal(t, oldSourceShortID, dirty[0].entry.CollectionShortID)
	require.Equal(t, projectShortID, dirty[1].entry.CollectionShortID)
	require.Equal(t, uint32(2), dirty[0].entry.GroupSize)
	require.Equal(t, dirty[0].entry.CaptureGroupID, dirty[1].entry.CaptureGroupID)
}

func TestCatalogSourceHistoryFingerprintIncludesInactiveVersions(t *testing.T) {
	db := newCaptureDB(t)
	_, _, _, viewShortID := addCatalogTestView(t, db)
	require.NoError(t, db.PatchCollection(
		context.Background(),
		`[{"op":"add","path":"/User/Fields/-","value":{"Name":"fieldTwo","Kind":"String"}}]`,
		immutable.None[model.Lens](),
	))

	catalog, err := db.viewCatalog.snapshot()
	require.NoError(t, err)
	activeSource, err := db.GetCollectionByName(context.Background(), "User")
	require.NoError(t, err)
	activeOnly, err := views.Compile(
		catalog.Entries[viewShortID].Definition,
		map[string]client.CollectionVersion{"User": activeSource.Version()},
		nil,
	)
	require.NoError(t, err)
	require.NotEqual(t, activeOnly.Fingerprint, catalog.Entries[viewShortID].Fingerprint)
}
