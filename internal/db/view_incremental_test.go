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

	"github.com/sourcenetwork/immutable"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/request"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/db/id"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/views"
)

func TestIncrementalViewDoesNotBuildLegacyCache(t *testing.T) {
	ctx := context.Background()
	db, err := newBadgerDB(ctx)
	require.NoError(t, err)
	defer db.Close()

	_, err = db.AddCollection(ctx, `type User { name: String }`)
	require.NoError(t, err)
	users, err := db.GetCollectionByName(ctx, "User")
	require.NoError(t, err)
	doc, err := client.NewDocFromJSON(ctx, []byte(`{"name":"Alice"}`), users.Version())
	require.NoError(t, err)
	require.NoError(t, users.AddDocument(ctx, doc))

	views, err := db.AddView(
		ctx,
		`User { name }`,
		`type UserView @materialized(if: true, incremental: true) { name: String }`,
	)
	require.NoError(t, err)
	require.Len(t, views, 1)
	requireNoLegacyViewCache(t, ctx, db, views[0])

	require.NoError(t, db.RefreshViews(ctx))
	requireNoLegacyViewCache(t, ctx, db, views[0])
}

func TestIncrementalViewValidationUsesFinalSourceHistory(t *testing.T) {
	root := client.CollectionVersion{
		Name:         "User",
		VersionID:    "user-v1",
		CollectionID: "user",
		IsActive:     true,
	}
	branch := client.CollectionVersion{
		Name:         "User",
		VersionID:    "user-v2",
		CollectionID: "user",
		PreviousVersion: immutable.Some(client.CollectionSource{
			SourceCollectionID: root.VersionID,
			Transform:          immutable.Some("lens-id"),
		}),
	}
	view := client.CollectionVersion{
		Name:           "UserView",
		VersionID:      "view-v1",
		CollectionID:   "view",
		IsActive:       true,
		IsMaterialized: true,
		IsIncremental:  true,
		Query: immutable.Some(client.QuerySource{Query: request.Select{
			Field: request.Field{Name: root.Name},
			ChildSelect: request.ChildSelect{Fields: []request.Selection{
				&request.Field{Name: "name"},
			}},
		}}),
	}

	state := newDefinitionState([]client.CollectionVersion{root, branch, view})
	err := validateIncrementalView(context.Background(), nil, state, newDefinitionState(nil))
	require.ErrorContains(t, err, string(views.ReasonViewLens))
}

func requireNoLegacyViewCache(t *testing.T, ctx context.Context, db *DB, view client.CollectionVersion) {
	t.Helper()

	txn, err := db.NewTxn(true)
	require.NoError(t, err)
	defer txn.Discard()
	txnCtx := InitContext(ctx, txn)

	shortID, err := id.GetCollectionShortID(txnCtx, view.CollectionID)
	require.NoError(t, err)
	dbTxn, ok := txn.(*Txn)
	require.True(t, ok)
	iter, err := dbTxn.Datastore().Iterator(txnCtx, datastore.IterOptions{
		Prefix:   keys.NewViewCacheColPrefix(shortID),
		KeysOnly: true,
	})
	require.NoError(t, err)

	hasItem, err := iter.Next()
	require.NoError(t, err)
	require.False(t, hasItem)
	require.NoError(t, iter.Close())
}
