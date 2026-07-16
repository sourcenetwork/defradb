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
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/sourcenetwork/corekv"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/db/description"
	"github.com/sourcenetwork/defradb/internal/db/id"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/views"
)

// viewCatalogEntry is immutable after publication. Plan is shared between
// snapshots because compiled plans are immutable too.
type viewCatalogEntry struct {
	ViewShortID           uint32
	ViewVersionID         string
	Definition            client.CollectionVersion
	Plan                  *views.Plan
	Fingerprint           string
	SourceShortIDs        map[string]uint32
	SourceDefinitions     map[uint32]client.CollectionVersion
	TrackedSourceShortIDs []uint32
}

type viewCatalogSnapshot struct {
	Generation uint64
	Entries    map[uint32]viewCatalogEntry
	Tracked    map[uint32]struct{}
}

type viewPlanCatalog struct {
	mu         sync.RWMutex
	entries    map[uint32]viewCatalogEntry
	generation uint64
	txnBases   map[uint64]uint64
}

func newViewPlanCatalog() *viewPlanCatalog {
	return &viewPlanCatalog{
		entries:  make(map[uint32]viewCatalogEntry),
		txnBases: make(map[uint64]uint64),
	}
}

func (c *viewPlanCatalog) preparePublish(snapshot viewCatalogSnapshot) (func(), error) {
	clone, err := cloneViewCatalogSnapshot(snapshot)
	if err != nil {
		return nil, err
	}
	return func() {
		c.mu.Lock()
		c.entries = clone.Entries
		c.generation = clone.Generation
		c.mu.Unlock()
	}, nil
}

func (c *viewPlanCatalog) snapshot() (viewCatalogSnapshot, error) {
	c.mu.RLock()
	snapshot := viewCatalogSnapshot{
		Generation: c.generation,
		Entries:    make(map[uint32]viewCatalogEntry, len(c.entries)),
	}
	for viewShortID, entry := range c.entries {
		snapshot.Entries[viewShortID] = entry
	}
	c.mu.RUnlock()
	return cloneViewCatalogSnapshot(snapshot)
}

func (c *viewPlanCatalog) fingerprints() map[uint32]string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	result := make(map[uint32]string, len(c.entries))
	for viewShortID, entry := range c.entries {
		result[viewShortID] = entry.Fingerprint
	}
	return result
}

func (c *viewPlanCatalog) generationForTxn(txnID uint64) (base, current uint64, ok bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	base, ok = c.txnBases[txnID]
	return base, c.generation, ok
}

func (c *viewPlanCatalog) registerTxn(txnID uint64) {
	c.mu.Lock()
	c.txnBases[txnID] = c.generation
	c.mu.Unlock()
}

func (c *viewPlanCatalog) forgetTxn(txnID uint64) {
	c.mu.Lock()
	delete(c.txnBases, txnID)
	c.mu.Unlock()
}

func (c *viewPlanCatalog) servingMetadata(viewShortID uint32) (string, []uint32, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, ok := c.entries[viewShortID]
	return entry.Fingerprint, append([]uint32(nil), entry.TrackedSourceShortIDs...), ok
}

func cloneViewCatalogSnapshot(snapshot viewCatalogSnapshot) (viewCatalogSnapshot, error) {
	clone := viewCatalogSnapshot{
		Generation: snapshot.Generation,
		Entries:    make(map[uint32]viewCatalogEntry, len(snapshot.Entries)),
		Tracked:    cloneTrackedSet(snapshot.Tracked),
	}
	if clone.Tracked == nil {
		clone.Tracked = make(map[uint32]struct{})
	}
	for viewShortID, entry := range snapshot.Entries {
		definition, err := cloneCollectionVersion(entry.Definition)
		if err != nil {
			return viewCatalogSnapshot{}, fmt.Errorf("clone view %d definition: %w", viewShortID, err)
		}
		entry.Definition = definition
		entry.SourceShortIDs = cloneSourceShortIDs(entry.SourceShortIDs)
		entry.SourceDefinitions, err = cloneSourceDefinitions(entry.SourceDefinitions)
		if err != nil {
			return viewCatalogSnapshot{}, fmt.Errorf("clone view %d source definitions: %w", viewShortID, err)
		}
		entry.TrackedSourceShortIDs = append([]uint32(nil), entry.TrackedSourceShortIDs...)
		clone.Entries[viewShortID] = entry
		for _, sourceShortID := range entry.TrackedSourceShortIDs {
			clone.Tracked[sourceShortID] = struct{}{}
		}
	}
	return clone, nil
}

func cloneCollectionVersion(definition client.CollectionVersion) (client.CollectionVersion, error) {
	data, err := json.Marshal(definition)
	if err != nil {
		return client.CollectionVersion{}, err
	}
	var clone client.CollectionVersion
	if err := json.Unmarshal(data, &clone); err != nil {
		return client.CollectionVersion{}, err
	}
	return clone, nil
}

func cloneSourceShortIDs(sourceShortIDs map[string]uint32) map[string]uint32 {
	if sourceShortIDs == nil {
		return nil
	}
	clone := make(map[string]uint32, len(sourceShortIDs))
	for collectionID, shortID := range sourceShortIDs {
		clone[collectionID] = shortID
	}
	return clone
}

func cloneSourceDefinitions(
	definitions map[uint32]client.CollectionVersion,
) (map[uint32]client.CollectionVersion, error) {
	if definitions == nil {
		return nil, nil
	}
	clone := make(map[uint32]client.CollectionVersion, len(definitions))
	for sourceShortID, definition := range definitions {
		clonedDefinition, err := cloneCollectionVersion(definition)
		if err != nil {
			return nil, err
		}
		clone[sourceShortID] = clonedDefinition
	}
	return clone, nil
}

// compileViewCatalog compiles exactly the definitions visible to the caller's
// transaction. It never consults the currently published catalog.
func (db *DB) compileViewCatalog(ctx context.Context) (viewCatalogSnapshot, error) {
	definitions, err := description.GetCollections(ctx, db.collectionRepository)
	if err != nil {
		return viewCatalogSnapshot{}, err
	}
	for index := range definitions {
		definitions[index], err = cloneCollectionVersion(definitions[index])
		if err != nil {
			return viewCatalogSnapshot{}, fmt.Errorf("clone collection %q: %w", definitions[index].VersionID, err)
		}
	}
	sort.Slice(definitions, func(i, j int) bool { return definitions[i].VersionID < definitions[j].VersionID })
	state := newDefinitionState(definitions)
	snapshot := viewCatalogSnapshot{
		Entries: make(map[uint32]viewCatalogEntry),
		Tracked: make(map[uint32]struct{}),
	}

	for _, definition := range definitions {
		if !definition.IsActive || !definition.IsMaterialized || !definition.IsIncremental ||
			!definition.Query.HasValue() {
			continue
		}
		entry, err := db.compileViewCatalogEntry(ctx, state, definition)
		if err != nil {
			return viewCatalogSnapshot{}, err
		}
		snapshot.Entries[entry.ViewShortID] = entry
		for _, sourceShortID := range entry.TrackedSourceShortIDs {
			snapshot.Tracked[sourceShortID] = struct{}{}
		}
	}
	return snapshot, nil
}

func (db *DB) compileViewCatalogEntry(
	ctx context.Context,
	state *definitionState,
	definition client.CollectionVersion,
) (viewCatalogEntry, error) {
	sourceName := definition.Query.Value().Query.Name
	if _, err := catalogRootSource(state, sourceName); err != nil {
		return viewCatalogEntry{}, fmt.Errorf("compile view %q: %w", definition.Name, err)
	}

	sources := make(map[string]client.CollectionVersion, len(state.collections)*2)
	migrations := make([]views.MigrationIdentity, 0, len(state.collections))
	for _, source := range state.collections {
		key := source.VersionID
		if key == "" {
			key = "collection:" + source.CollectionID + ":" + source.Name
		}
		sources[key] = source
		if source.IsActive {
			sources["active-name:"+source.Name] = source
		}
		if source.PreviousVersion.HasValue() && source.PreviousVersion.Value().Transform.HasValue() {
			previous := source.PreviousVersion.Value()
			migrations = append(migrations, views.MigrationIdentity{
				SourceVersionID:      previous.SourceCollectionID,
				DestinationVersionID: source.VersionID,
				TransformID:          previous.Transform.Value(),
			})
		}
	}
	if root, ok := state.activeCollectionsByName[sourceName]; ok {
		sources[sourceName] = root
	} else if root, ok := state.activeCollectionsByColID[sourceName]; ok {
		sources[sourceName] = root
	}
	sort.Slice(migrations, func(i, j int) bool {
		if migrations[i].SourceVersionID != migrations[j].SourceVersionID {
			return migrations[i].SourceVersionID < migrations[j].SourceVersionID
		}
		if migrations[i].DestinationVersionID != migrations[j].DestinationVersionID {
			return migrations[i].DestinationVersionID < migrations[j].DestinationVersionID
		}
		return migrations[i].TransformID < migrations[j].TransformID
	})

	plan, err := views.Compile(definition, sources, migrations)
	if err != nil {
		return viewCatalogEntry{}, err
	}
	sourceCollectionIDs := plan.SourceCollectionIDs()
	sourceShortIDs := make(map[string]uint32, len(sourceCollectionIDs))
	sourceDefinitions := make(map[uint32]client.CollectionVersion, len(sourceCollectionIDs))
	tracked := make([]uint32, 0, len(sourceCollectionIDs))
	for _, collectionID := range sourceCollectionIDs {
		source, ok := state.activeCollectionsByColID[collectionID]
		if !ok {
			return viewCatalogEntry{}, fmt.Errorf(
				"compile view %q: source collection %q is not active",
				definition.Name,
				collectionID,
			)
		}
		shortID, err := id.GetCollectionShortID(ctx, collectionID)
		if err != nil {
			return viewCatalogEntry{}, fmt.Errorf("resolve source %q short ID: %w", collectionID, err)
		}
		sourceShortIDs[collectionID] = shortID
		sourceDefinitions[shortID] = source
		tracked = append(tracked, shortID)
	}
	if err := plan.BindSourceShortIDs(sourceShortIDs); err != nil {
		return viewCatalogEntry{}, err
	}
	viewShortID, err := id.GetCollectionShortID(ctx, definition.CollectionID)
	if err != nil {
		return viewCatalogEntry{}, fmt.Errorf("resolve view %q short ID: %w", definition.Name, err)
	}
	sort.Slice(tracked, func(i, j int) bool { return tracked[i] < tracked[j] })

	return viewCatalogEntry{
		ViewShortID:           viewShortID,
		ViewVersionID:         definition.VersionID,
		Definition:            definition,
		Plan:                  plan,
		Fingerprint:           plan.Fingerprint,
		SourceShortIDs:        sourceShortIDs,
		SourceDefinitions:     sourceDefinitions,
		TrackedSourceShortIDs: tracked,
	}, nil
}

func catalogRootSource(state *definitionState, sourceName string) (client.CollectionVersion, error) {
	if source, ok := state.activeCollectionsByName[sourceName]; ok {
		return source, nil
	}
	if source, ok := state.activeCollectionsByColID[sourceName]; ok {
		return source, nil
	}
	if source, ok := state.collectionsByID[sourceName]; ok && source.IsActive {
		return source, nil
	}
	return client.CollectionVersion{}, fmt.Errorf("root source %q is not active", sourceName)
}

func (db *DB) reloadViewCatalog(ctx context.Context) error {
	clientTxn, err := db.NewTxn(true)
	if err != nil {
		return err
	}
	txn, ok := clientTxn.(*Txn)
	if !ok {
		clientTxn.Discard()
		return NewErrUnsupportedTxnType(clientTxn)
	}
	defer txn.Discard()
	snapshot, err := db.compileViewCatalog(InitContext(ctx, txn))
	if err != nil {
		return err
	}
	_, currentGeneration, ok := db.viewCatalog.generationForTxn(txn.ID())
	if !ok {
		return fmt.Errorf("view catalog generation missing for transaction %d", txn.ID())
	}
	snapshot.Generation = currentGeneration + 1
	publish, err := db.viewCatalog.preparePublish(snapshot)
	if err != nil {
		return err
	}
	publish()
	db.viewCapture.publishTracked(snapshot.Tracked)
	db.signalViewWorker()
	return nil
}

// signalViewWorker is the nil-safe publication hook.
func (db *DB) signalViewWorker() {
	if db.viewWorker != nil {
		db.viewWorker.signal()
	}
}

// IncrementalViewRead decides whether the caller's transaction may serve the
// current stored epoch. Durable state and invalidations are authoritative;
// the in-memory catalog supplies only the expected fingerprint.
func (db *DB) IncrementalViewRead(
	ctx context.Context,
	viewShortID uint32,
) (epoch uint64, serve bool, err error) {
	txn, ok := datastore.CtxTryGetTxn(ctx)
	if !ok {
		return 0, false, fmt.Errorf("incremental view read requires a transaction")
	}
	stateBytes, err := txn.Systemstore().Get(ctx, keys.NewViewStateKey(viewShortID).Bytes())
	if err != nil {
		if errors.Is(err, corekv.ErrNotFound) {
			return 0, false, nil
		}
		return 0, false, err
	}
	state, err := views.DecodeViewState(stateBytes)
	if err != nil {
		return 0, false, fmt.Errorf("decode incremental view %d state: %w", viewShortID, err)
	}
	if state.Lifecycle == views.ViewLifecycleDropping {
		return state.BuildEpoch, false, fmt.Errorf("incremental view %d is dropping", viewShortID)
	}
	fingerprint, sourceShortIDs, ok := db.viewCatalog.servingMetadata(viewShortID)
	if !ok {
		return state.BuildEpoch, false, nil
	}
	pending, err := hasAffectingViewInvalidation(ctx, txn.Systemstore(), viewShortID, sourceShortIDs)
	if err != nil {
		return state.BuildEpoch, false, err
	}
	return state.BuildEpoch, !pending && state.CanServe(fingerprint), nil
}
