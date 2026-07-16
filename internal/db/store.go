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
	"errors"
	"fmt"
	"strings"

	"github.com/sourcenetwork/lens/host-go/config/model"

	"github.com/sourcenetwork/corekv"
	"github.com/sourcenetwork/immutable"

	acpTypes "github.com/sourcenetwork/defradb/acp/types"
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/db/description"
	"github.com/sourcenetwork/defradb/internal/db/id"
	"github.com/sourcenetwork/defradb/internal/identity"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/utils"
	"github.com/sourcenetwork/defradb/internal/views"
)

// ErrViewInactive is returned when a lifecycle operation explicitly selects an inactive incremental view.
var ErrViewInactive = errors.New("incremental view is inactive")

// ExecRequest executes a request against the database.
func (db *DB) ExecRequest(
	ctx context.Context,
	request string, opts ...options.Enumerable[options.ExecRequestOptions],
) *client.RequestResult {
	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)
	if opt.Identity.HasValue() {
		ctx = identity.WithContext(ctx, opt.Identity)
	}

	ctx, txn, err := ensureContextTxn(ctx, db, false)
	if err != nil {
		res := &client.RequestResult{}
		res.GQL.Errors = append(res.GQL.Errors, err)
		return res
	}

	defer txn.Discard()

	gqlOpts := &client.GQLOptions{}
	if opt.OperationName.HasValue() {
		gqlOpts.OperationName = opt.OperationName.Value()
	}
	gqlOpts.Variables = opt.Variables

	res := db.execRequest(ctx, request, gqlOpts)
	if len(res.GQL.Errors) > 0 {
		return res
	}

	if err := txn.Commit(); err != nil {
		res.GQL.Errors = append(res.GQL.Errors, err)
		return res
	}

	return res
}

// GetCollectionByName returns an existing collection within the database.
func (db *DB) GetCollectionByName(
	ctx context.Context,
	name string,
	opts ...options.Enumerable[options.GetCollectionByNameOptions],
) (client.Collection, error) {
	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)

	if err := db.checkNodeAccess(ctx, opt.Identity, acpTypes.NodeGetCollectionPerm); err != nil {
		return nil, err
	}

	ctx, txn, err := ensureContextTxn(ctx, db, true)
	if err != nil {
		return nil, err
	}

	defer txn.Discard()

	return db.getCollectionByName(ctx, name)
}

// GetCollections gets all the currently defined collections.
func (db *DB) GetCollections(
	ctx context.Context,
	opts ...options.Enumerable[options.GetCollectionsOptions],
) ([]client.Collection, error) {
	_, hadTxn := datastore.CtxTryGetTxn(ctx)

	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)

	if err := db.checkNodeAccess(ctx, opt.Identity, acpTypes.NodeGetCollectionPerm); err != nil {
		return nil, err
	}

	var err error
	ctx, txn, err := ensureContextTxn(ctx, db, false)
	if err != nil {
		return nil, err
	}

	defer txn.Discard()

	return db.getCollections(ctx, opt, !hadTxn)
}

// ListIndexes gets all the indexes in the database.
func (db *DB) ListIndexes(
	ctx context.Context,
	opts ...options.Enumerable[options.ListIndexesOptions],
) (map[client.CollectionName][]client.ListIndexesResult, error) {
	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)

	if err := db.checkNodeAccess(ctx, opt.Identity, acpTypes.NodeListIndexPerm); err != nil {
		return nil, err
	}

	ctx, txn, err := ensureContextTxn(ctx, db, true)
	if err != nil {
		return nil, err
	}

	defer txn.Discard()

	return db.listIndexDescriptions(ctx)
}

// ListAllEncryptedIndexes gets all the encrypted indexes in the database.
func (db *DB) ListAllEncryptedIndexes(
	ctx context.Context,
	opts ...options.Enumerable[options.ListAllEncryptedIndexesOptions],
) (map[client.CollectionName][]client.EncryptedIndexDescription, error) {
	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)
	ident := opt.GetIdentity()
	if err := db.checkNodeAccess(ctx, ident, acpTypes.NodeListAllEncryptedIndexPerm); err != nil {
		return nil, err
	}

	ctx, txn, err := ensureContextTxn(ctx, db, true)
	if err != nil {
		return nil, err
	}

	defer txn.Discard()

	return db.listAllEncryptedIndexDescriptions(ctx)
}

// AddCollection takes the provided GQL SDL and applies it to the database,
// creating the necessary collections, request types, etc.
//
// All collection types provided must not exist prior to calling this, and they may not
// reference existing types previously defined.
func (db *DB) AddCollection(
	ctx context.Context,
	sdl string,
	opts ...options.Enumerable[options.AddCollectionOptions],
) ([]client.CollectionVersion, error) {
	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)

	if err := db.checkNodeAccess(ctx, opt.Identity, acpTypes.NodePatchCollectionPerm); err != nil {
		return nil, err
	}

	// Propagate the identity so that collection-level acp registration (for branchable
	// permissioned collections) can record the creating identity as the object owner.
	ctx = identity.WithContext(ctx, opt.Identity)

	ctx, txn, err := ensureContextTxn(ctx, db, false)
	if err != nil {
		return nil, err
	}

	defer txn.Discard()

	cols, err := db.addCollection(ctx, sdl)
	if err != nil {
		return nil, err
	}

	if err := txn.Commit(); err != nil {
		return nil, err
	}
	return cols, nil
}

// PatchCollection takes the given JSON patch string and applies it to the set of CollectionVersions
// present in the database.
//
// It will also update the GQL types used by the query system. It will error and not apply any of the
// requested, valid updates should the net result of the patch result in an invalid state.  The
// individual operations defined in the patch do not need to result in a valid state, only the net result
// of the full patch.
//
// The collections (including the collection version ID) will only be updated if any changes have actually
// been made, if the net result of the patch matches the current persisted description then no changes
// will be applied.
func (db *DB) PatchCollection(
	ctx context.Context,
	patchString string,
	migration immutable.Option[model.Lens],
	opts ...options.Enumerable[options.PatchCollectionOptions],
) error {
	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)

	if err := db.checkNodeAccess(ctx, opt.Identity, acpTypes.NodePatchCollectionPerm); err != nil {
		return err
	}

	ctx, txn, err := ensureContextTxn(ctx, db, false)
	if err != nil {
		return err
	}

	defer txn.Discard()

	backfills, err := db.patchCollection(ctx, patchString, migration)
	if err != nil {
		return err
	}

	return commitAndRunDeferred(ctx, txn, backfills)
}

// commitAndRunDeferred commits the transaction and then runs each deferred function
// sequentially. If the transaction is explicit (caller-provided), the functions are
// instead registered as OnSuccess callbacks so they run when the caller commits.
//
// On the explicit-transaction path the deferred functions run after the caller's commit, so an
// error cannot be returned and is only logged. A failed index backfill/rebuild still records a
// failed index state, so the failure shows up in the index status; callers should check it there.
func commitAndRunDeferred(ctx context.Context, txn *Txn, deferred []func(context.Context) error) error {
	if txn.explicit {
		for _, fn := range deferred {
			fn := fn
			txn.OnSuccess(func() {
				if err := fn(ctx); err != nil {
					log.ErrorE("deferred operation after commit failed; check index status", err)
				}
			})
		}
		return nil
	}

	if err := txn.Commit(); err != nil {
		return err
	}

	for _, fn := range deferred {
		if err := fn(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) DeleteCollection(
	ctx context.Context,
	names []string,
	opts ...options.Enumerable[options.DeleteCollectionOptions],
) error {
	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)

	if err := db.checkNodeAccess(ctx, opt.Identity, acpTypes.NodePatchCollectionPerm); err != nil {
		return err
	}

	ctx, txn, err := ensureContextTxn(ctx, db, false)
	if err != nil {
		return err
	}

	defer txn.Discard()

	backfills, err := db.deleteCollection(ctx, names, opt.ActiveOnly)
	if err != nil {
		return err
	}

	return commitAndRunDeferred(ctx, txn, backfills)
}

func (db *DB) deleteCollection(
	ctx context.Context,
	names []string,
	activeOnly bool,
) ([]func(context.Context) error, error) {
	if len(names) == 0 {
		return nil, client.ErrCollectionNameRequired
	}

	seen := make(map[string]struct{}, len(names))
	ops := make([]string, 0, len(names))
	for _, name := range names {
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}

		col, err := db.getCollectionByName(ctx, name)
		if err != nil {
			return nil, err
		}

		if activeOnly {
			ops = append(ops, fmt.Sprintf(`{"op": "remove", "path": "/%s"}`, col.Version().VersionID))
			continue
		}

		allVersions, err := description.GetCollectionsByCollectionID(
			ctx, db.collectionRepository, col.Version().CollectionID,
		)
		if err != nil {
			return nil, err
		}
		for _, v := range allVersions {
			ops = append(ops, fmt.Sprintf(`{"op": "remove", "path": "/%s"}`, v.VersionID))
		}
	}

	patch := "[" + strings.Join(ops, ",") + "]"
	return db.patchCollection(ctx, patch, immutable.None[model.Lens]())
}

func (db *DB) SetActiveCollectionVersion(
	ctx context.Context,
	collectionVersionID string,
	opts ...options.Enumerable[options.SetActiveCollectionVersionOptions],
) error {
	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)

	if err := db.checkNodeAccess(ctx, opt.Identity, acpTypes.NodePatchCollectionPerm); err != nil {
		return err
	}

	ctx, txn, err := ensureContextTxn(ctx, db, false)
	if err != nil {
		return err
	}

	defer txn.Discard()

	runRebuild, err := db.setActiveCollectionVersion(ctx, collectionVersionID)
	if err != nil {
		return err
	}

	// The rebuild drives its own batched transactions, so it must run after the transaction that
	// recorded the builds commits. commitAndRunDeferred handles both paths: it runs the rebuild
	// after committing an implicit transaction, or registers it as an OnSuccess callback of an
	// explicit one so it never runs before the caller's commit.
	return commitAndRunDeferred(ctx, txn, []func(context.Context) error{runRebuild})
}

func (db *DB) SetMigration(
	ctx context.Context,
	cfg client.LensConfig,
	opts ...options.Enumerable[options.SetMigrationOptions],
) (string, error) {
	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)
	ident := opt.GetIdentity()

	if err := db.checkNodeAccess(ctx, ident, acpTypes.NodeSetMigrationPerm); err != nil {
		return "", err
	}

	ctx, txn, err := ensureContextTxn(ctx, db, false)
	if err != nil {
		return "", err
	}
	defer txn.Discard()

	lensID, runRebuild, err := db.setMigration(ctx, cfg)
	if err != nil {
		return "", err
	}

	// The rebuild drives its own batched transactions, so it must run after the transaction that
	// recorded the builds commits. commitAndRunDeferred handles both paths: it runs the rebuild
	// after committing an implicit transaction, or registers it as an OnSuccess callback of an
	// explicit one so it never runs before the caller's commit.
	if err := commitAndRunDeferred(ctx, txn, []func(context.Context) error{runRebuild}); err != nil {
		return "", err
	}

	return lensID, nil
}

func (db *DB) AddLens(
	ctx context.Context,
	lens model.Lens,
	opts ...options.Enumerable[options.AddLensOptions],
) (string, error) {
	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)
	ident := opt.GetIdentity()

	if err := db.checkNodeAccess(ctx, ident, acpTypes.NodeAddLensPerm); err != nil {
		return "", err
	}

	ctx, txn, err := ensureContextTxn(ctx, db, false)
	if err != nil {
		return "", err
	}

	defer txn.Discard()

	lensID, err := db.addLens(ctx, lens)
	if err != nil {
		return "", err
	}

	err = txn.Commit()
	if err != nil {
		return "", err
	}

	return lensID, nil
}

func (db *DB) ListLenses(
	ctx context.Context,
	opts ...options.Enumerable[options.ListLensesOptions],
) (map[string]model.Lens, error) {
	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)
	ident := opt.GetIdentity()

	if err := db.checkNodeAccess(ctx, ident, acpTypes.NodeListLensPerm); err != nil {
		return nil, err
	}

	ctx, txn, err := ensureContextTxn(ctx, db, false)
	if err != nil {
		return nil, err
	}

	defer txn.Discard()

	lenses, err := db.listLenses(ctx)
	if err != nil {
		return nil, err
	}

	return lenses, nil
}

func (db *DB) AddView(
	ctx context.Context,
	query string,
	sdl string,
	opts ...options.Enumerable[options.AddViewOptions],
) ([]client.CollectionVersion, error) {
	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)

	if err := db.checkNodeAccess(ctx, opt.GetIdentity(), acpTypes.NodeAddViewPerm); err != nil {
		return nil, err
	}

	ctx = identity.WithContext(ctx, opt.GetIdentity())

	ctx, txn, err := ensureContextTxn(ctx, db, false)
	if err != nil {
		return nil, err
	}
	defer txn.Discard()

	defs, err := db.addView(ctx, query, sdl, opt.TransformCID)
	if err != nil {
		return nil, err
	}

	err = txn.Commit()
	if err != nil {
		return nil, err
	}

	return defs, nil
}

func (db *DB) RefreshViews(ctx context.Context, opts ...options.Enumerable[options.RefreshViewsOptions]) error {
	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)

	if err := db.checkNodeAccess(ctx, opt.GetIdentity(), acpTypes.NodeRefreshViewPerm); err != nil {
		return err
	}

	ctx = identity.WithContext(ctx, opt.GetIdentity())

	ctx, txn, err := ensureContextTxn(ctx, db, false)
	if err != nil {
		return err
	}

	defer txn.Discard()

	err = db.refreshViews(ctx, opt)
	if err != nil {
		return err
	}

	err = txn.Commit()
	if err != nil {
		return err
	}

	return nil
}

// ListViewStatus returns the lifecycle status of the selected stored views.
func (db *DB) ListViewStatus(
	ctx context.Context,
	opts ...options.Enumerable[options.ViewOptions],
) ([]client.ViewStatus, error) {
	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)
	if err := db.checkNodeAccess(ctx, opt.GetIdentity(), acpTypes.NodeRefreshViewPerm); err != nil {
		return nil, err
	}
	ctx = identity.WithContext(ctx, opt.GetIdentity())

	ctx, txn, err := ensureContextTxn(ctx, db, true)
	if err != nil {
		return nil, err
	}
	defer txn.Discard()

	selected, err := db.getViews(ctx, opt)
	if err != nil {
		return nil, err
	}
	definitions, err := description.GetCollections(ctx, db.collectionRepository)
	if err != nil {
		return nil, err
	}
	definitionState := newDefinitionState(definitions)
	catalog, err := db.viewCatalog.snapshot()
	if err != nil {
		return nil, err
	}

	result := make([]client.ViewStatus, 0, len(selected))
	for _, definition := range selected {
		status := client.ViewStatus{
			Name:          definition.Name,
			CollectionID:  definition.CollectionID,
			VersionID:     definition.VersionID,
			IsIncremental: definition.IsIncremental,
		}
		if !definition.IsIncremental {
			status.Lifecycle = "manual"
			status.ClassifierReason, err = classifyViewDefinition(definition, definitionState)
			if err != nil {
				return nil, err
			}
			result = append(result, status)
			continue
		}

		viewShortID, err := id.GetCollectionShortID(ctx, definition.CollectionID)
		if err != nil {
			return nil, err
		}
		entry, found := catalog.Entries[viewShortID]
		if !found || entry.ViewVersionID != definition.VersionID {
			status.Lifecycle = "inactive"
			result = append(result, status)
			continue
		}

		status.Fingerprint = entry.Fingerprint
		status.Build.SourcesTotal = uint64(len(entry.TrackedSourceShortIDs))
		state, found, err := readViewState(ctx, txn.Systemstore(), viewShortID)
		if err != nil {
			return nil, err
		}
		if !found {
			status.Lifecycle = string(views.ViewLifecycleBuilding)
			status.Pending, err = viewPendingWork(ctx, txn.Systemstore(), entry)
			if err != nil {
				return nil, err
			}
			status.Pending.Scans = status.Build.SourcesTotal
			result = append(result, status)
			continue
		}
		status.Lifecycle = string(state.Lifecycle)
		status.Reason = state.DegradedReason
		status.Fingerprint = state.Fingerprint
		status.EvaluationErrors = state.EvaluationErrors
		status.StepCount = state.StepCount
		switch state.Lifecycle {
		case views.ViewLifecycleActive:
			status.Build.SourcesDone = status.Build.SourcesTotal
		case views.ViewLifecycleBuilding, views.ViewLifecycleRebuilding:
			for _, cursor := range state.ScanCursors {
				if cursor != nil && len(cursor) == 0 {
					status.Build.SourcesDone++
				}
			}
			if status.Build.SourcesDone < status.Build.SourcesTotal {
				status.Pending.Scans = status.Build.SourcesTotal - status.Build.SourcesDone
			}
		}
		pending, err := viewPendingWork(ctx, txn.Systemstore(), entry)
		if err != nil {
			return nil, err
		}
		pending.Scans = status.Pending.Scans
		status.Pending = pending
		result = append(result, status)
	}
	return result, nil
}

// RepairViews schedules a rebuild of the selected incremental views.
func (db *DB) RepairViews(ctx context.Context, opts ...options.Enumerable[options.ViewOptions]) error {
	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)
	if err := db.checkNodeAccess(ctx, opt.GetIdentity(), acpTypes.NodeRefreshViewPerm); err != nil {
		return err
	}
	ctx = identity.WithContext(ctx, opt.GetIdentity())

	workerCtx := ctx
	ctx, txn, err := ensureContextTxn(ctx, db, true)
	if err != nil {
		return err
	}
	selected, err := db.getViews(ctx, opt)
	if err != nil {
		txn.Discard()
		return err
	}
	catalog, err := db.viewCatalog.snapshot()
	if err != nil {
		txn.Discard()
		return err
	}
	ids := make([]uint32, 0, len(selected))
	buildEpochs := make([]uint64, 0, len(selected))
	manualTargeted := viewSelectionTargetsDefinition(opt)
	inactiveSelected := manualTargeted || viewSelectionIncludesInactive(opt)
	for _, definition := range selected {
		if !definition.IsIncremental {
			if manualTargeted {
				txn.Discard()
				return fmt.Errorf("%w: view %q", client.ErrViewNotIncremental, definition.Name)
			}
			continue
		}
		viewShortID, err := id.GetCollectionShortID(ctx, definition.CollectionID)
		if err != nil {
			txn.Discard()
			return err
		}
		entry, found := catalog.Entries[viewShortID]
		if !found || entry.ViewVersionID != definition.VersionID {
			if inactiveSelected {
				txn.Discard()
				return fmt.Errorf("%w: view %q version %q", ErrViewInactive, definition.Name, definition.VersionID)
			}
			continue
		}
		state, found, err := readViewState(ctx, txn.Systemstore(), viewShortID)
		if err != nil {
			txn.Discard()
			return err
		}
		ids = append(ids, viewShortID)
		if found {
			buildEpochs = append(buildEpochs, state.BuildEpoch)
		} else {
			buildEpochs = append(buildEpochs, 0)
		}
	}
	// The selection transaction must be closed before repair markers are committed
	// and before waiting for the worker, particularly on single-transaction backends.
	txn.Discard()
	ctx = workerCtx
	if len(ids) == 0 {
		return nil
	}
	if db.viewWorker == nil {
		return fmt.Errorf("view worker is not running")
	}
	for _, viewShortID := range ids {
		if err := db.repairView(ctx, viewShortID); err != nil {
			return fmt.Errorf("schedule incremental view %d repair: %w", viewShortID, err)
		}
	}
	for index, viewShortID := range ids {
		if err := db.waitForViewRepair(ctx, viewShortID, buildEpochs[index]); err != nil {
			return fmt.Errorf("wait for incremental view %d repair: %w", viewShortID, err)
		}
	}
	return nil
}

// FlushViews waits until the selected incremental views are caught up.
func (db *DB) FlushViews(ctx context.Context, opts ...options.Enumerable[options.ViewOptions]) error {
	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)
	if err := db.checkNodeAccess(ctx, opt.GetIdentity(), acpTypes.NodeRefreshViewPerm); err != nil {
		return err
	}
	ctx = identity.WithContext(ctx, opt.GetIdentity())

	workerCtx := ctx
	ctx, txn, err := ensureContextTxn(ctx, db, true)
	if err != nil {
		return err
	}
	selected, err := db.getViews(ctx, opt)
	if err != nil {
		txn.Discard()
		return err
	}
	catalog, err := db.viewCatalog.snapshot()
	if err != nil {
		txn.Discard()
		return err
	}
	ids := make([]uint32, 0, len(selected))
	manualTargeted := viewSelectionTargetsDefinition(opt)
	inactiveSelected := manualTargeted || viewSelectionIncludesInactive(opt)
	for _, definition := range selected {
		if !definition.IsIncremental {
			if manualTargeted {
				txn.Discard()
				return fmt.Errorf("%w: view %q", client.ErrViewNotIncremental, definition.Name)
			}
			continue
		}
		viewShortID, err := id.GetCollectionShortID(ctx, definition.CollectionID)
		if err != nil {
			txn.Discard()
			return err
		}
		entry, found := catalog.Entries[viewShortID]
		if !found || entry.ViewVersionID != definition.VersionID {
			if inactiveSelected {
				txn.Discard()
				return fmt.Errorf("%w: view %q version %q", ErrViewInactive, definition.Name, definition.VersionID)
			}
			continue
		}
		ids = append(ids, viewShortID)
	}
	txn.Discard()
	ctx = workerCtx
	if len(ids) == 0 {
		return nil
	}
	if err := db.flushViews(ctx, ids); err != nil {
		if errors.Is(err, errViewDegraded) {
			return fmt.Errorf("%w: %w", client.ErrViewDegraded, err)
		}
		return err
	}
	return nil
}
func viewSelectionTargetsDefinition(opt *options.ViewOptions) bool {
	return opt.CollectionName.HasValue() || opt.CollectionID.HasValue() ||
		opt.CollectionSetID.HasValue() || opt.VersionID.HasValue()
}

func viewSelectionIncludesInactive(opt *options.ViewOptions) bool {
	return opt.GetInactive.HasValue() && opt.GetInactive.Value()
}

func classifyViewDefinition(definition client.CollectionVersion, state *definitionState) (string, error) {
	source := definition.Query.Value()
	root, found := state.activeCollectionsByName[source.Query.Name]
	if !found {
		return "", client.NewErrCollectionNotFoundForName(source.Query.Name)
	}
	err := views.Classify(
		source,
		root,
		func(host client.CollectionVersion, kind client.FieldKind) (client.CollectionVersion, bool, error) {
			related, found := state.getCollection(host, kind)
			return related, found, nil
		},
		state.collectionHistory,
	)
	if reason, found := views.Reason(err); found {
		return string(reason), nil
	}
	return "", err
}

func (db *DB) waitForViewRepair(ctx context.Context, viewShortID uint32, previousEpoch uint64) error {
	controlID := [16]byte{'r', 'e', 'p', 'a', 'i', 'r'}
	markerKey := keys.NewViewInvalidationKey(viewShortID, controlID).Bytes()
	for {
		systemstore := datastore.SystemstoreFrom(db.rootstore)
		state, found, err := readViewState(ctx, systemstore, viewShortID)
		if err != nil {
			return err
		}
		markerPending, err := systemstore.Has(ctx, markerKey)
		if err != nil {
			return err
		}
		if found && state.BuildEpoch > previousEpoch && !markerPending {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-db.viewWorker.ctx.Done():
			return db.viewWorker.ctx.Err()
		case <-db.viewWorker.progress:
		}
	}
}

func viewPendingWork(
	ctx context.Context,
	reader corekv.ReaderWriter,
	entry viewCatalogEntry,
) (pending client.ViewPendingWork, err error) {
	sources := make(map[uint32]struct{}, len(entry.TrackedSourceShortIDs))
	for _, sourceShortID := range entry.TrackedSourceShortIDs {
		sources[sourceShortID] = struct{}{}
	}

	dirtyIterator, err := reader.Iterator(ctx, corekv.IterOptions{Prefix: keys.NewViewDirtyPrefix().Bytes()})
	if err != nil {
		return pending, err
	}
	for {
		hasNext, nextErr := dirtyIterator.Next()
		if nextErr != nil {
			err = nextErr
			break
		}
		if !hasNext {
			break
		}
		value, valueErr := dirtyIterator.Value()
		if valueErr != nil {
			err = valueErr
			break
		}
		dirty, decodeErr := views.DecodeDirtyEntry(value)
		if decodeErr != nil {
			err = decodeErr
			break
		}
		if _, found := sources[dirty.CollectionShortID]; !found {
			continue
		}
		pending.Dirty++
		pending.Bytes += uint64(len(dirtyIterator.Key()) + len(value))
		setOldestViewWork(&pending, dirty.Timestamp)
	}
	err = errors.Join(err, dirtyIterator.Close())
	if err != nil {
		return pending, err
	}

	invalidationIterator, err := reader.Iterator(ctx, corekv.IterOptions{
		Prefix: keys.NewViewInvalidationPrefix().Bytes(),
	})
	if err != nil {
		return pending, err
	}
	for {
		hasNext, nextErr := invalidationIterator.Next()
		if nextErr != nil {
			err = nextErr
			break
		}
		if !hasNext {
			break
		}
		value, valueErr := invalidationIterator.Value()
		if valueErr != nil {
			err = valueErr
			break
		}
		invalidation, decodeErr := views.DecodeInvalidation(value)
		if decodeErr != nil {
			err = decodeErr
			break
		}
		key, decodeErr := keys.DecodeViewInvalidationKey(invalidationIterator.Key())
		if decodeErr != nil {
			err = decodeErr
			break
		}
		if !viewInvalidationAffects(entry.ViewShortID, entry.TrackedSourceShortIDs, key, invalidation) {
			continue
		}
		pending.Invalidations++
		pending.Bytes += uint64(len(invalidationIterator.Key()) + len(value))
		setOldestViewWork(&pending, invalidation.Timestamp)
	}
	err = errors.Join(err, invalidationIterator.Close())
	if err != nil {
		return pending, err
	}

	workIterator, err := reader.Iterator(ctx, corekv.IterOptions{
		Prefix: keys.NewViewWorkViewPrefix(entry.ViewShortID).Bytes(),
	})
	if err != nil {
		return pending, err
	}
	for {
		hasNext, nextErr := workIterator.Next()
		if nextErr != nil {
			err = nextErr
			break
		}
		if !hasNext {
			break
		}
		value, valueErr := workIterator.Value()
		if valueErr != nil {
			err = valueErr
			break
		}
		key, decodeErr := keys.DecodeViewWorkKey(workIterator.Key())
		if decodeErr != nil {
			err = decodeErr
			break
		}
		switch key.Kind {
		case keys.ViewWorkContinuation:
			pending.Continuations++
		case keys.ViewWorkRow:
			pending.Assemblies++
		}
		pending.Bytes += uint64(len(workIterator.Key()) + len(value))
	}
	err = errors.Join(err, workIterator.Close())
	return pending, err
}

func setOldestViewWork(pending *client.ViewPendingWork, timestamp int64) {
	if timestamp > 0 && (pending.OldestUnixMilli == 0 || timestamp < pending.OldestUnixMilli) {
		pending.OldestUnixMilli = timestamp
	}
}

// BasicImport imports a json dataset.
// filepath must be accessible to the node.
func (db *DB) BasicImport(ctx context.Context, filepath string) error {
	ctx, span := tracer.Start(ctx)
	defer span.End()

	ctx, txn, err := ensureContextTxn(ctx, db, false)
	if err != nil {
		return err
	}
	defer txn.Discard()

	err = db.basicImport(ctx, filepath)
	if err != nil {
		return err
	}

	return txn.Commit()
}

// BasicExport exports the current data or subset of data to file in json format.
func (db *DB) BasicExport(
	ctx context.Context,
	filepath string,
	opts ...options.Enumerable[options.BasicExportOptions],
) error {
	ctx, span := tracer.Start(ctx)
	defer span.End()

	opt := utils.NewOptions(opts...)

	ctx, txn, err := ensureContextTxn(ctx, db, true)
	if err != nil {
		return err
	}
	defer txn.Discard()

	config := &client.BackupConfig{
		Filepath:    filepath,
		Format:      opt.Format,
		Pretty:      opt.Pretty,
		Collections: opt.Collections,
	}

	err = db.basicExport(ctx, config)
	if err != nil {
		return err
	}

	return txn.Commit()
}
