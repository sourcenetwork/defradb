// Copyright 2024 Democratized Data Foundation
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

	"github.com/sourcenetwork/immutable"
	"github.com/sourcenetwork/lens/host-go/config/model"
	"github.com/sourcenetwork/lens/host-go/store"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/errors"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/db/description"
)

func (db *DB) getLensStore(ctx context.Context) store.Store {
	txn, ok := datastore.CtxTryGetTxn(ctx)
	if ok {
		return db.lensNode.Store.WithTxn(wrappedTxn{
			Txn:          txn,
			ReaderWriter: db.rootstore,
		})
	}

	return db.lensNode.Store
}

func (db *DB) addLens(ctx context.Context, lens model.Lens) (string, error) {
	cid, err := db.getLensStore(ctx).Add(ctx, lens)
	if err != nil {
		return "", err
	}
	return cid, nil
}

func (db *DB) listLenses(ctx context.Context) (map[string]model.Lens, error) {
	lenses, err := db.getLensStore(ctx).List(ctx)
	if err != nil {
		return nil, err
	}

	result := make(map[string]model.Lens, len(lenses))
	for cid, lens := range lenses {
		result[cid] = lens
	}
	return result, nil
}

// setMigration registers the migration and stages any resulting index rebuild on the transaction
// bound to ctx. The returned function runs the rebuilds after that commit; it is a no-op when no
// reindex is needed.
func (db *DB) setMigration(ctx context.Context, cfg client.LensConfig) (string, func(context.Context) error, error) {
	noRebuild := func(context.Context) error { return nil }

	dstFound := true
	dstCol, err := description.GetCollectionByID(ctx, db.collectionRepository, cfg.DestinationCollectionVersionID)
	if err != nil {
		if errors.Is(err, client.ErrCollectionNotFound) {
			dstFound = false
		} else {
			return "", noRebuild, err
		}
	}

	srcFound := true
	sourceCol, err := description.GetCollectionByID(ctx, db.collectionRepository, cfg.SourceCollectionVersionID)
	if err != nil {
		if errors.Is(err, client.ErrCollectionNotFound) {
			srcFound = false
		} else {
			return "", noRebuild, err
		}
	}

	if !srcFound {
		sourceCol = client.CollectionVersion{
			VersionID:      cfg.SourceCollectionVersionID,
			CollectionID:   client.OrphanCollectionID,
			IsMaterialized: true,
			IsPlaceholder:  true,
		}
	}

	if !dstFound {
		dstCol = client.CollectionVersion{
			Name:           sourceCol.Name,
			VersionID:      cfg.DestinationCollectionVersionID,
			IsMaterialized: true,
			IsPlaceholder:  true,
			CollectionID:   sourceCol.CollectionID,
		}
	}

	if dstCol.PreviousVersion.HasValue() && dstCol.PreviousVersion.Value().SourceCollectionID != sourceCol.VersionID {
		return "", noRebuild, NewErrMigrationBetweenNonAdjacentVersions(cfg.SourceCollectionVersionID,
			cfg.DestinationCollectionVersionID)
	}

	id, err := db.getLensStore(ctx).Add(ctx, cfg.Lens)
	if err != nil {
		return "", noRebuild, err
	}
	if srcFound && dstFound && dstCol.PreviousVersion.HasValue() {
		previous := dstCol.PreviousVersion.Value()
		if previous.SourceCollectionID == sourceCol.VersionID &&
			previous.Transform.HasValue() && previous.Transform.Value() == id {
			return id, noRebuild, nil
		}
	}

	recordViewCompilationChange(ctx)
	if !srcFound {
		err = description.SaveCollection(ctx, db.collectionRepository, sourceCol)
		if err != nil {
			return "", noRebuild, err
		}
	}

	dstCol.PreviousVersion = immutable.Some(client.CollectionSource{
		SourceCollectionID: sourceCol.VersionID,
		Transform:          immutable.Some(id),
	})

	err = description.SaveCollection(ctx, db.collectionRepository, dstCol)
	if err != nil {
		return "", noRebuild, err
	}

	shouldReindex, activeCol, err := db.shouldReindexAfterMigration(ctx, dstCol)
	if err != nil {
		return "", noRebuild, err
	}

	if shouldReindex {
		runRebuild, err := db.reindexNewActiveVersion(ctx, activeCol)
		if err != nil {
			return "", noRebuild, err
		}
		return id, runRebuild, nil
	}

	return id, noRebuild, nil
}

// shouldReindexAfterMigration determines if reindexing is needed after adding a migration.
// Reindexing is needed if:
// 1. The destination collection is currently active, OR
// 2. The destination collection is in the history chain of any currently active collection
// Returns: (shouldReindex bool, activeCollection, error)
func (db *DB) shouldReindexAfterMigration(
	ctx context.Context,
	dstCol client.CollectionVersion,
) (bool, client.CollectionVersion, error) {
	if dstCol.IsActive {
		return true, dstCol, nil
	}

	activeCol, err := description.GetActiveCollectionByCollectionID(ctx, db.collectionRepository, dstCol.CollectionID)
	if err != nil {
		if errors.Is(err, client.ErrCollectionNotFound) {
			return false, client.CollectionVersion{}, nil
		}
		return false, client.CollectionVersion{}, err
	}

	history, err := description.GetTargetedCollectionHistory(
		ctx,
		db.collectionRepository,
		activeCol.CollectionID,
		activeCol.VersionID,
	)
	if err != nil {
		return false, client.CollectionVersion{}, err
	}

	if history == nil {
		return false, activeCol, nil
	}

	_, found := history[dstCol.VersionID]
	return found, activeCol, nil
}
