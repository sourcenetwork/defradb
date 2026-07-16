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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/immutable"
	"github.com/sourcenetwork/lens/host-go/config/model"

	"github.com/sourcenetwork/defradb/client"
)

func TestDefinitionCapture_AddViewRecordsOnOwner(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, `type User { name: String }`)
	require.NoError(t, err)

	clientTxn, err := db.NewTxn(false)
	require.NoError(t, err)
	txn, ok := clientTxn.(*Txn)
	require.True(t, ok)
	defer txn.Discard()

	_, err = txn.AddView(
		ctx,
		`User { name }`,
		`type UserView @materialized(if: true, incremental: true) { name: String }`,
	)
	require.NoError(t, err)
	require.True(t, txn.capture.snapshot().changesCompilation)

	db.viewCapture.gate.RLock()
	commitResult := make(chan error, 1)
	go func() { commitResult <- txn.Commit() }()
	select {
	case err := <-commitResult:
		db.viewCapture.gate.RUnlock()
		require.Fail(t, "definition commit did not select exclusive gate", "commit error: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	db.viewCapture.gate.RUnlock()
	require.NoError(t, <-commitResult)
}

func TestDefinitionCapture_NoOpPatchDoesNotRecord(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, `type User { name: String }`)
	require.NoError(t, err)

	clientTxn, err := db.NewTxn(false)
	require.NoError(t, err)
	txn, ok := clientTxn.(*Txn)
	require.True(t, ok)
	defer txn.Discard()

	err = txn.PatchCollection(ctx, `[]`, immutable.None[model.Lens]())
	require.NoError(t, err)
	require.False(t, txn.capture.snapshot().changesCompilation)

	db.viewCapture.gate.Lock()
	commitResult := make(chan error, 1)
	go func() { commitResult <- txn.Commit() }()
	var commitErr error
	select {
	case commitErr = <-commitResult:
	case <-time.After(time.Second):
		db.viewCapture.gate.Unlock()
		t.Fatal("no-op definition commit attempted to take the gate")
	}
	db.viewCapture.gate.Unlock()
	require.NoError(t, commitErr)
}

func TestDefinitionCapture_FailedValidationDoesNotRecord(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	collections, err := db.AddCollection(ctx, `type User { name: String }`)
	require.NoError(t, err)
	require.Len(t, collections, 1)

	clientTxn, err := db.NewTxn(false)
	require.NoError(t, err)
	txn, ok := clientTxn.(*Txn)
	require.True(t, ok)
	defer txn.Discard()

	patch := fmt.Sprintf(
		`[{"op":"replace","path":"/%s/IsIncremental","value":true}]`,
		collections[0].VersionID,
	)
	err = txn.PatchCollection(ctx, patch, immutable.None[model.Lens]())
	require.Error(t, err)
	require.False(t, txn.capture.snapshot().changesCompilation)
}

func TestCollectionDefinitionsChangeViewCompilation_IgnoresIndexes(t *testing.T) {
	oldCollection := client.CollectionVersion{VersionID: "v1", Name: "User"}
	newCollection := oldCollection
	newCollection.Indexes = []client.IndexDescription{{}}
	newCollection.EncryptedIndexes = []client.EncryptedIndexDescription{{}}

	require.False(t, collectionDefinitionsChangeViewCompilation(
		[]client.CollectionVersion{oldCollection},
		[]client.CollectionVersion{newCollection},
	))

	newCollection.Fields = []client.CollectionFieldDescription{{Name: "name"}}
	require.True(t, collectionDefinitionsChangeViewCompilation(
		[]client.CollectionVersion{oldCollection},
		[]client.CollectionVersion{newCollection},
	))
}

func TestDefinitionCapture_DeleteCollectionRecords(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, `type User { name: String }`)
	require.NoError(t, err)

	clientTxn, err := db.NewTxn(false)
	require.NoError(t, err)
	txn, ok := clientTxn.(*Txn)
	require.True(t, ok)
	defer txn.Discard()
	require.False(t, txn.capture.snapshot().changesCompilation)

	require.NoError(t, txn.DeleteCollection(ctx, []string{"User"}))
	require.True(t, txn.capture.snapshot().changesCompilation)
}

func TestDefinitionCapture_ActiveVersionSwitchRecordsButAlreadyActiveDoesNot(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	versions, err := db.AddCollection(ctx, `type User { name: String }`)
	require.NoError(t, err)
	require.Len(t, versions, 1)
	require.NoError(t, db.PatchCollection(
		ctx,
		`[{"op":"add","path":"/User/Fields/-","value":{"Name":"age","Kind":"Int"}}]`,
		immutable.None[model.Lens](),
	))
	active, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)

	clientTxn, err := db.NewTxn(false)
	require.NoError(t, err)
	noOpTxn, ok := clientTxn.(*Txn)
	require.True(t, ok)
	require.False(t, noOpTxn.capture.snapshot().changesCompilation)
	require.NoError(t, noOpTxn.SetActiveCollectionVersion(ctx, active.Version().VersionID))
	require.False(t, noOpTxn.capture.snapshot().changesCompilation)
	noOpTxn.Discard()

	clientTxn, err = db.NewTxn(false)
	require.NoError(t, err)
	switchTxn, ok := clientTxn.(*Txn)
	require.True(t, ok)
	defer switchTxn.Discard()
	require.False(t, switchTxn.capture.snapshot().changesCompilation)
	require.NoError(t, switchTxn.SetActiveCollectionVersion(ctx, versions[0].VersionID))
	require.True(t, switchTxn.capture.snapshot().changesCompilation)
}

func TestDefinitionCapture_SetMigrationRecordsButIdenticalMigrationDoesNot(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	versions, err := db.AddCollection(ctx, `type User { name: String }`)
	require.NoError(t, err)
	require.Len(t, versions, 1)
	require.NoError(t, db.PatchCollection(
		ctx,
		`[{"op":"add","path":"/User/Fields/-","value":{"Name":"age","Kind":"Int"}}]`,
		immutable.None[model.Lens](),
	))
	active, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)
	cfg := client.LensConfig{
		SourceCollectionVersionID:      versions[0].VersionID,
		DestinationCollectionVersionID: active.Version().VersionID,
		Lens:                           model.Lens{},
	}

	clientTxn, err := db.NewTxn(false)
	require.NoError(t, err)
	migrationTxn, ok := clientTxn.(*Txn)
	require.True(t, ok)
	require.False(t, migrationTxn.capture.snapshot().changesCompilation)
	_, err = migrationTxn.SetMigration(ctx, cfg)
	require.NoError(t, err)
	require.True(t, migrationTxn.capture.snapshot().changesCompilation)
	require.NoError(t, migrationTxn.Commit())

	clientTxn, err = db.NewTxn(false)
	require.NoError(t, err)
	noOpTxn, ok := clientTxn.(*Txn)
	require.True(t, ok)
	defer noOpTxn.Discard()
	require.False(t, noOpTxn.capture.snapshot().changesCompilation)
	_, err = noOpTxn.SetMigration(ctx, cfg)
	require.NoError(t, err)
	require.False(t, noOpTxn.capture.snapshot().changesCompilation)
}
