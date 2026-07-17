// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package planner

import (
	"context"
	"errors"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/corekv/memory"
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/request"
	"github.com/sourcenetwork/defradb/internal/connor"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/db/description"
	"github.com/sourcenetwork/defradb/internal/db/id"
	"github.com/sourcenetwork/defradb/internal/db/lock"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/planner/mapper"
	"github.com/sourcenetwork/defradb/internal/views"
	"github.com/sourcenetwork/immutable"
)

const (
	incrementalPlannerCollectionID = "view-collection-id"
	incrementalPlannerViewShortID  = uint32(7)
	incrementalPlannerEpoch        = uint64(3)
)

type incrementalPlannerProvider struct {
	client.TxnStore
	epoch       uint64
	serve       bool
	err         error
	calls       int
	viewShortID uint32
}

func (p *incrementalPlannerProvider) IncrementalViewRead(
	_ context.Context,
	viewShortID uint32,
) (uint64, bool, error) {
	p.calls++
	p.viewShortID = viewShortID
	return p.epoch, p.serve, p.err
}

type incrementalPlannerCollection struct {
	client.Collection
	version client.CollectionVersion
}

func (c incrementalPlannerCollection) Version() client.CollectionVersion {
	return c.version
}

func incrementalPlannerHarness(t *testing.T, store client.TxnStore) (*Planner, datastore.Txn) {
	t.Helper()
	ctx := context.Background()
	ctx = id.InitCollectionShortIDCache(ctx)
	ctx = id.InitFieldShortIDCache(ctx)
	rootstore := memory.NewDatastore(ctx)
	lockSet := lock.NewLockSet()
	txn := datastore.NewTxnFrom(rootstore, lockSet, 1, false, immutable.None[int]())
	t.Cleanup(txn.Discard)
	ctx = datastore.CtxSetTxn(ctx, txn)
	repository := description.NewColCache(lockSet, datastore.NewUnsafeDatastore(rootstore))
	require.NoError(t, txn.Systemstore().Set(
		ctx,
		keys.NewCollectionID(incrementalPlannerCollectionID).Bytes(),
		[]byte("7"),
	))
	return &Planner{ctx: ctx, db: store, collectionRepository: repository}, txn
}

func incrementalPlannerDefinition() client.CollectionVersion {
	return client.CollectionVersion{
		CollectionID:   incrementalPlannerCollectionID,
		VersionID:      "view-version-id",
		IsMaterialized: true,
		IsIncremental:  true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "title", Kind: client.FieldKind_NILLABLE_STRING},
			{Name: "score", Kind: client.FieldKind_NILLABLE_INT},
		},
	}
}

func incrementalPlannerGroupedDefinition(groupFields []string) client.CollectionVersion {
	definition := incrementalPlannerDefinition()
	definition.Query = immutable.Some(client.QuerySource{Query: request.Select{
		Groupable: request.Groupable{GroupBy: immutable.Some(request.GroupBy{Fields: groupFields})},
	}})
	return definition
}

func incrementalPlannerOutcome(t *testing.T, docShortID uint64, title string, score int64) []byte {
	t.Helper()
	row := core.Doc{
		Fields:              core.DocFields{nil, title, score},
		CollectionVersionID: "view-version-id",
	}
	value, err := views.EncodeRowOutcome(views.RowOutcome{DocShortID: docShortID, Row: &row})
	require.NoError(t, err)
	return value
}

func putIncrementalPlannerRawRow(
	t *testing.T,
	planner *Planner,
	txn datastore.Txn,
	rowKey []byte,
	value []byte,
) {
	t.Helper()
	require.NoError(t, txn.Systemstore().Set(
		planner.ctx,
		keys.NewViewRowKey(incrementalPlannerViewShortID, incrementalPlannerEpoch, rowKey).Bytes(),
		value,
	))
}

func putIncrementalPlannerRow(
	t *testing.T,
	planner *Planner,
	txn datastore.Txn,
	docID string,
	docShortID uint64,
	title string,
	score int64,
) {
	t.Helper()
	putIncrementalPlannerRawRow(
		t,
		planner,
		txn,
		[]byte(docID),
		incrementalPlannerOutcome(t, docShortID, title, score),
	)
}

func TestIncrementalViewProviderFallbackAndError(t *testing.T) {
	definition := incrementalPlannerDefinition()

	t.Run("provider absent falls back", func(t *testing.T) {
		planner, _ := incrementalPlannerHarness(t, nil)
		fetcher, serve, err := planner.newIncrementalViewFetcher(definition)
		require.NoError(t, err)
		require.False(t, serve)
		require.Nil(t, fetcher)
	})

	t.Run("provider declines falls back", func(t *testing.T) {
		provider := &incrementalPlannerProvider{epoch: incrementalPlannerEpoch, serve: false}
		planner, _ := incrementalPlannerHarness(t, provider)
		fetcher, serve, err := planner.newIncrementalViewFetcher(definition)
		require.NoError(t, err)
		require.False(t, serve)
		require.Nil(t, fetcher)
		require.Equal(t, 1, provider.calls)
		require.Equal(t, incrementalPlannerViewShortID, provider.viewShortID)
	})

	t.Run("provider errors fail the query", func(t *testing.T) {
		providerErr := errors.New("view is dropping")
		provider := &incrementalPlannerProvider{err: providerErr}
		planner, _ := incrementalPlannerHarness(t, provider)
		mapping := core.NewDocumentMapping()
		node, err := planner.View(
			&mapper.Select{DocumentMapping: mapping},
			incrementalPlannerCollection{version: definition},
		)
		require.ErrorIs(t, err, providerErr)
		require.Nil(t, node)
	})
}

func TestIncrementalViewFetcherBuffersOrdersAndLeavesCallerOperationsAboveRows(t *testing.T) {
	provider := &incrementalPlannerProvider{epoch: incrementalPlannerEpoch, serve: true}
	planner, txn := incrementalPlannerHarness(t, provider)
	definition := incrementalPlannerDefinition()
	requestMapping := core.NewDocumentMapping()
	requestMapping.Add(0, request.DocIDFieldName)
	requestMapping.Add(1, "title")
	requestMapping.Add(2, "score")
	requestMapping.RenderKeys = []core.RenderKey{{Key: "headline", Index: 1}}

	planned, err := planner.View(
		&mapper.Select{DocumentMapping: requestMapping},
		incrementalPlannerCollection{version: definition},
	)
	require.NoError(t, err)
	view, ok := planned.(*viewNode)
	require.True(t, ok)
	fetcher, ok := view.Source().(*incrementalViewFetcher)
	require.True(t, ok, "an active provider must bypass direct stored-query evaluation")

	// Key order is a,m,z, deliberately different from document-short-ID order z,a,m.
	putIncrementalPlannerRow(t, planner, txn, "z", 10, "alpha", 2)
	putIncrementalPlannerRow(t, planner, txn, "a", 20, "gamma", 3)
	putIncrementalPlannerRow(t, planner, txn, "m", 30, "beta", 1)
	require.NoError(t, fetcher.Init())

	var ids []string
	for {
		next, nextErr := fetcher.Next()
		require.NoError(t, nextErr)
		if !next {
			break
		}
		value := fetcher.Value()
		ids = append(ids, value.GetID())
	}
	require.Equal(t, []string{"z", "a", "m"}, ids)

	// The stored source mapping is schema-positioned, independent of caller aliases.
	require.Empty(t, fetcher.DocumentMap().RenderKeys)
	require.Equal(t, []int{0}, fetcher.DocumentMap().IndexesByName[request.DocIDFieldName])
	require.Equal(t, []int{1}, fetcher.DocumentMap().IndexesByName["title"])
	require.Equal(t, []int{2}, fetcher.DocumentMap().IndexesByName["score"])

	// The caller mapping existed before planning, so its alias cannot leak into the stored source mapping.
	require.NoError(t, fetcher.Init())
	selection := &selectNode{
		planner: planner,
		source:  view,
		filter: &mapper.Filter{Conditions: map[connor.FilterKey]any{
			&mapper.PropertyIndex{Index: 2}: map[connor.FilterKey]any{
				&mapper.Operator{Operation: "_gt"}: int64(1),
			},
		}},
		docMapper: docMapper{requestMapping},
	}
	order := &orderNode{
		p:    planner,
		plan: selection,
		ordering: []mapper.OrderCondition{{
			FieldIndexes: []int{1},
			Direction:    mapper.DESC,
		}},
		needSort:  true,
		docMapper: docMapper{requestMapping},
	}
	limit := &limitNode{
		p:         planner,
		plan:      order,
		limit:     1,
		offset:    1,
		docMapper: docMapper{requestMapping},
	}

	require.Same(t, order, limit.Source())
	require.Same(t, selection, order.Source())
	require.Same(t, view, selection.Source())
	require.Same(t, fetcher, view.Source())
	next, err := limit.Next()
	require.NoError(t, err)
	require.True(t, next)
	require.Equal(t, map[string]any{"headline": "alpha"}, requestMapping.ToMap(limit.Value()))
	next, err = limit.Next()
	require.NoError(t, err)
	require.False(t, next)

	require.NoError(t, fetcher.Close())
	require.NoError(t, fetcher.Close())
}

func TestIncrementalViewFetcherGroupedBinaryKeysPreserveIteratorOrder(t *testing.T) {
	provider := &incrementalPlannerProvider{epoch: incrementalPlannerEpoch, serve: true}
	planner, txn := incrementalPlannerHarness(t, provider)
	fetcher, serve, err := planner.newIncrementalViewFetcher(
		incrementalPlannerGroupedDefinition([]string{"title"}),
	)
	require.NoError(t, err)
	require.True(t, serve)
	require.True(t, fetcher.grouped)

	emptyKey := keys.EncodeViewGroupKey([]client.NormalValue{client.NewNormalString("")})
	alphaKey := keys.EncodeViewGroupKey([]client.NormalValue{client.NewNormalString("a")})
	binaryKey := keys.EncodeViewGroupKey([]client.NormalValue{client.NewNormalString("b\xff")})
	require.False(t, utf8.Valid(binaryKey))

	// Insert in reverse order. The fetcher must retain the datastore's encoded-key order.
	putIncrementalPlannerRawRow(
		t, planner, txn, binaryKey, incrementalPlannerOutcome(t, 0, "binary", 3),
	)
	putIncrementalPlannerRawRow(
		t, planner, txn, alphaKey, incrementalPlannerOutcome(t, 0, "alpha", 2),
	)
	putIncrementalPlannerRawRow(
		t, planner, txn, emptyKey, incrementalPlannerOutcome(t, 0, "empty", 1),
	)
	require.NoError(t, fetcher.Init())

	var titles []any
	var ids []string
	for {
		next, nextErr := fetcher.Next()
		require.NoError(t, nextErr)
		if !next {
			break
		}
		value := fetcher.Value()
		titles = append(titles, value.Fields[1])
		ids = append(ids, value.GetID())
	}
	require.Equal(t, []any{"empty", "alpha", "binary"}, titles)
	require.Equal(t, []string{"", "", ""}, ids)
}

func TestIncrementalViewFetcherGroupedCorruptionExposesNoPartialRows(t *testing.T) {
	provider := &incrementalPlannerProvider{epoch: incrementalPlannerEpoch, serve: true}
	planner, txn := incrementalPlannerHarness(t, provider)
	fetcher, serve, err := planner.newIncrementalViewFetcher(
		incrementalPlannerGroupedDefinition([]string{"title"}),
	)
	require.NoError(t, err)
	require.True(t, serve)

	firstKey := keys.EncodeViewGroupKey([]client.NormalValue{client.NewNormalString("a")})
	corruptKey := keys.EncodeViewGroupKey([]client.NormalValue{client.NewNormalString("b")})
	putIncrementalPlannerRawRow(
		t, planner, txn, firstKey, incrementalPlannerOutcome(t, 0, "valid", 1),
	)
	putIncrementalPlannerRawRow(
		t, planner, txn, corruptKey, incrementalPlannerOutcome(t, 9, "corrupt", 2),
	)

	require.ErrorContains(t, fetcher.Init(), "has a document short ID")
	next, nextErr := fetcher.Next()
	require.NoError(t, nextErr)
	require.False(t, next)
}

func TestIncrementalViewFetcherGroupedEmptyKeyRules(t *testing.T) {
	t.Run("zero group fields accept the encoded empty key", func(t *testing.T) {
		provider := &incrementalPlannerProvider{epoch: incrementalPlannerEpoch, serve: true}
		planner, txn := incrementalPlannerHarness(t, provider)
		fetcher, serve, err := planner.newIncrementalViewFetcher(
			incrementalPlannerGroupedDefinition([]string{}),
		)
		require.NoError(t, err)
		require.True(t, serve)
		putIncrementalPlannerRawRow(
			t, planner, txn, []byte{}, incrementalPlannerOutcome(t, 0, "all", 1),
		)

		require.NoError(t, fetcher.Init())
		next, nextErr := fetcher.Next()
		require.NoError(t, nextErr)
		require.True(t, next)
		value := fetcher.Value()
		require.Equal(t, "all", value.Fields[1])
		require.Empty(t, value.GetID())
	})

	t.Run("nonempty group fields reject an empty key", func(t *testing.T) {
		provider := &incrementalPlannerProvider{epoch: incrementalPlannerEpoch, serve: true}
		planner, txn := incrementalPlannerHarness(t, provider)
		fetcher, serve, err := planner.newIncrementalViewFetcher(
			incrementalPlannerGroupedDefinition([]string{"title"}),
		)
		require.NoError(t, err)
		require.True(t, serve)
		putIncrementalPlannerRawRow(
			t, planner, txn, []byte{}, incrementalPlannerOutcome(t, 0, "invalid", 1),
		)

		require.Error(t, fetcher.Init())
		next, nextErr := fetcher.Next()
		require.NoError(t, nextErr)
		require.False(t, next)
	})
}

func TestIncrementalViewFetcherMapsNestedRepeatedAndSelfReferentialRows(t *testing.T) {
	provider := &incrementalPlannerProvider{epoch: incrementalPlannerEpoch, serve: true}
	planner, txn := incrementalPlannerHarness(t, provider)

	grand := client.CollectionVersion{
		Name:         "GrandOutput",
		CollectionID: "grand-output-id",
		VersionID:    "grand-output-version",
		IsActive:     true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "label", Kind: client.FieldKind_NILLABLE_STRING},
			{Name: "code", Kind: client.FieldKind_NILLABLE_STRING},
		},
	}
	child := client.CollectionVersion{
		Name:         "ChildOutput",
		CollectionID: "child-output-id",
		VersionID:    "child-output-version",
		IsActive:     true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "name", Kind: client.FieldKind_NILLABLE_STRING},
			{Name: "grand", Kind: client.NewCollectionKind(grand.CollectionID, false)},
			{Name: "rank", Kind: client.FieldKind_NILLABLE_INT},
		},
	}
	root := client.CollectionVersion{
		CollectionID:   incrementalPlannerCollectionID,
		VersionID:      "nested-view-version",
		IsMaterialized: true,
		IsIncremental:  true,
		Fields: []client.CollectionFieldDescription{
			{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
			{Name: "title", Kind: client.FieldKind_NILLABLE_STRING},
			{Name: "primary", Kind: client.NewCollectionKind(child.CollectionID, false)},
			{Name: "secondary", Kind: client.NewCollectionKind(child.CollectionID, true)},
			{Name: "self", Kind: client.NewSelfKind("", false)},
		},
	}
	require.NoError(t, description.SaveCollection(planner.ctx, planner.collectionRepository, grand))
	require.NoError(t, description.SaveCollection(planner.ctx, planner.collectionRepository, child))

	grandMapping := core.NewDocumentMapping()
	grandMapping.Add(0, request.DocIDFieldName)
	grandMapping.Add(1, "label")
	grandMapping.Add(2, "code")
	grandMapping.RenderKeys = []core.RenderKey{{Key: "caption", Index: 1}, {Key: "tag", Index: 2}}
	childMapping := core.NewDocumentMapping()
	childMapping.Add(0, request.DocIDFieldName)
	childMapping.Add(1, "name")
	childMapping.Add(2, "grand")
	childMapping.Add(3, "rank")
	childMapping.SetChildAt(2, grandMapping)
	childMapping.RenderKeys = []core.RenderKey{
		{Key: "display", Index: 1},
		{Key: "detail", Index: 2},
		{Key: "position", Index: 3},
	}
	selfMapping := core.NewDocumentMapping()
	selfMapping.Add(0, request.DocIDFieldName)
	selfMapping.Add(1, "title")
	selfMapping.RenderKeys = []core.RenderKey{{Key: "copyTitle", Index: 1}}
	requestMapping := core.NewDocumentMapping()
	for index, field := range root.Fields {
		requestMapping.Add(index, field.Name)
	}
	requestMapping.SetChildAt(2, childMapping)
	requestMapping.SetChildAt(3, childMapping)
	requestMapping.SetChildAt(4, selfMapping)
	requestMapping.RenderKeys = []core.RenderKey{
		{Key: "headline", Index: 1},
		{Key: "one", Index: 2},
		{Key: "many", Index: 3},
		{Key: "recursive", Index: 4},
	}

	planned, err := planner.View(
		&mapper.Select{DocumentMapping: requestMapping},
		incrementalPlannerCollection{version: root},
	)
	require.NoError(t, err)
	view, ok := planned.(*viewNode)
	require.True(t, ok, "expected planned node to be *viewNode, got %T", planned)
	source := view.Source()
	fetcher, ok := source.(*incrementalViewFetcher)
	require.True(t, ok, "expected view source to be *incrementalViewFetcher, got %T", source)
	sourceMapping := fetcher.DocumentMap()
	require.Equal(t, len(root.Fields), sourceMapping.GetNextIndex())
	require.Same(t, sourceMapping.ChildMappings[2], sourceMapping.ChildMappings[3])
	require.Same(t, sourceMapping, sourceMapping.ChildMappings[4])
	require.Equal(t, len(child.Fields), sourceMapping.ChildMappings[2].GetNextIndex())
	require.Equal(t, len(grand.Fields), sourceMapping.ChildMappings[2].ChildMappings[2].GetNextIndex())

	grandDoc := core.Doc{
		Fields:              core.DocFields{"grand-1", "deep", "G"},
		CollectionVersionID: grand.VersionID,
	}
	firstChild := core.Doc{
		Fields:              core.DocFields{"child-1", "first", grandDoc, int64(1)},
		CollectionVersionID: child.VersionID,
	}
	secondChild := core.Doc{
		Fields:              core.DocFields{"child-2", "second", grandDoc, int64(2)},
		CollectionVersionID: child.VersionID,
	}
	selfDoc := core.Doc{
		Fields:              core.DocFields{"self-1", "copy", nil, nil, nil},
		CollectionVersionID: root.VersionID,
	}
	row := core.Doc{
		Fields:              core.DocFields{nil, "root", firstChild, []core.Doc{secondChild}, selfDoc},
		CollectionVersionID: root.VersionID,
	}
	value, err := views.EncodeRowOutcome(views.RowOutcome{DocShortID: 1, Row: &row})
	require.NoError(t, err)
	require.NoError(t, txn.Systemstore().Set(
		planner.ctx,
		keys.NewViewRowKey(incrementalPlannerViewShortID, incrementalPlannerEpoch, []byte("root-id")).Bytes(),
		value,
	))
	require.NoError(t, view.Init())
	next, err := view.Next()
	require.NoError(t, err)
	require.True(t, next)
	require.Equal(t, map[string]any{
		"headline": "root",
		"one": map[string]any{
			"display":  "first",
			"detail":   map[string]any{"caption": "deep", "tag": "G"},
			"position": int64(1),
		},
		"many": []map[string]any{{
			"display":  "second",
			"detail":   map[string]any{"caption": "deep", "tag": "G"},
			"position": int64(2),
		}},
		"recursive": map[string]any{"copyTitle": "copy"},
	}, requestMapping.ToMap(view.Value()))
	next, err = view.Next()
	require.NoError(t, err)
	require.False(t, next)
}

func TestIncrementalViewFetcherRejectsMissingRelatedDefinition(t *testing.T) {
	provider := &incrementalPlannerProvider{epoch: incrementalPlannerEpoch, serve: true}
	planner, _ := incrementalPlannerHarness(t, provider)
	definition := incrementalPlannerDefinition()
	definition.Fields = append(definition.Fields, client.CollectionFieldDescription{
		Name: "lost",
		Kind: client.NewCollectionKind("missing-output-id", false),
	})

	fetcher, serve, err := planner.newIncrementalViewFetcher(definition)
	require.ErrorContains(t, err, `incremental view field "lost"`)
	require.ErrorContains(t, err, "missing-output-id")
	require.False(t, serve)
	require.Nil(t, fetcher)
}

func TestIncrementalViewFetcherRejectsInvalidStoredRows(t *testing.T) {
	tests := []struct {
		name string
		seed func(t *testing.T, planner *Planner, txn datastore.Txn)
	}{
		{
			name: "invalid key",
			seed: func(t *testing.T, planner *Planner, txn datastore.Txn) {
				prefix := keys.NewViewRowEpochPrefix(incrementalPlannerViewShortID, incrementalPlannerEpoch).Bytes()
				invalid := append(append([]byte(nil), prefix...), 0xff)
				require.NoError(t, txn.Systemstore().Set(
					planner.ctx,
					invalid,
					incrementalPlannerOutcome(t, 1, "stored", 1),
				))
			},
		},
		{
			name: "non-UTF8 document row key",
			seed: func(t *testing.T, planner *Planner, txn datastore.Txn) {
				putIncrementalPlannerRawRow(
					t,
					planner,
					txn,
					[]byte{0xff},
					incrementalPlannerOutcome(t, 1, "stored", 1),
				)
			},
		},
		{
			name: "zero document short ID",
			seed: func(t *testing.T, planner *Planner, txn datastore.Txn) {
				putIncrementalPlannerRawRow(
					t,
					planner,
					txn,
					[]byte("doc"),
					incrementalPlannerOutcome(t, 0, "stored", 1),
				)
			},
		},
		{
			name: "duplicate document short ID",
			seed: func(t *testing.T, planner *Planner, txn datastore.Txn) {
				putIncrementalPlannerRow(t, planner, txn, "a", 1, "first", 1)
				putIncrementalPlannerRow(t, planner, txn, "b", 1, "second", 2)
			},
		},
		{
			name: "corrupt outcome",
			seed: func(t *testing.T, planner *Planner, txn datastore.Txn) {
				require.NoError(t, txn.Systemstore().Set(
					planner.ctx,
					keys.NewViewRowKey(incrementalPlannerViewShortID, incrementalPlannerEpoch, []byte("doc")).Bytes(),
					[]byte{1},
				))
			},
		},
		{
			name: "noncanonical outcome",
			seed: func(t *testing.T, planner *Planner, txn datastore.Txn) {
				canonical := incrementalPlannerOutcome(t, 1, "stored", 1)
				noncanonical := append([]byte(nil), canonical[:2]...)
				noncanonical = append(noncanonical, 0x18, 0x01)
				noncanonical = append(noncanonical, canonical[3:]...)
				require.NoError(t, txn.Systemstore().Set(
					planner.ctx,
					keys.NewViewRowKey(incrementalPlannerViewShortID, incrementalPlannerEpoch, []byte("doc")).Bytes(),
					noncanonical,
				))
			},
		},
		{
			name: "evaluation error outcome",
			seed: func(t *testing.T, planner *Planner, txn datastore.Txn) {
				value, err := views.EncodeRowOutcome(views.RowOutcome{
					DocShortID:      1,
					EvaluationError: &views.EvaluationError{Code: "evaluation_failed"},
				})
				require.NoError(t, err)
				require.NoError(t, txn.Systemstore().Set(
					planner.ctx,
					keys.NewViewRowKey(incrementalPlannerViewShortID, incrementalPlannerEpoch, []byte("doc")).Bytes(),
					value,
				))
			},
		},
		{
			name: "schema width mismatch",
			seed: func(t *testing.T, planner *Planner, txn datastore.Txn) {
				row := core.Doc{Fields: core.DocFields{nil, "stored"}}
				value, err := views.EncodeRowOutcome(views.RowOutcome{DocShortID: 1, Row: &row})
				require.NoError(t, err)
				require.NoError(t, txn.Systemstore().Set(
					planner.ctx,
					keys.NewViewRowKey(incrementalPlannerViewShortID, incrementalPlannerEpoch, []byte("doc")).Bytes(),
					value,
				))
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			provider := &incrementalPlannerProvider{epoch: incrementalPlannerEpoch, serve: true}
			planner, txn := incrementalPlannerHarness(t, provider)
			fetcher, serve, err := planner.newIncrementalViewFetcher(incrementalPlannerDefinition())
			require.NoError(t, err)
			require.True(t, serve)
			test.seed(t, planner, txn)
			require.Error(t, fetcher.Init())
			next, nextErr := fetcher.Next()
			require.NoError(t, nextErr)
			require.False(t, next, "an init failure must not expose a partial buffer")
			require.NoError(t, fetcher.Close())
			require.NoError(t, fetcher.Close())
		})
	}
}

func TestManualMaterializedViewStillUsesLegacyCacheFetcher(t *testing.T) {
	mapping := core.NewDocumentMapping()
	mapping.Add(0, request.DocIDFieldName)
	planner := &Planner{}
	collection := incrementalPlannerCollection{version: client.CollectionVersion{
		IsMaterialized: true,
		IsIncremental:  false,
	}}

	node, err := planner.View(&mapper.Select{DocumentMapping: mapping}, collection)
	require.NoError(t, err)
	view, ok := node.(*viewNode)
	require.True(t, ok)
	_, ok = view.Source().(*cachedViewFetcher)
	require.True(t, ok)
}
