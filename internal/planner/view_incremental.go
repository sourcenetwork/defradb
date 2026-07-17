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
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"unicode/utf8"

	"github.com/sourcenetwork/corekv"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/db/description"
	"github.com/sourcenetwork/defradb/internal/db/id"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/views"
)

// incrementalViewReadProvider is optionally implemented by the store that owns
// incremental-view lifecycle. It alone decides whether an epoch is safe to serve.
type incrementalViewReadProvider interface {
	IncrementalViewRead(ctx context.Context, viewShortID uint32) (epoch uint64, serve bool, err error)
}

type incrementalViewRow struct {
	docShortID uint64
	doc        core.Doc
}

// incrementalViewFetcher buffers a complete stored root view before yielding.
// The buffer prevents a corrupt or evaluation-error outcome from leaking a
// partial result. Document rows are restored to document-short-ID order;
// grouped rows retain datastore key order.
type incrementalViewFetcher struct {
	docMapper
	documentIterator

	p           *Planner
	def         client.CollectionVersion
	viewShortID uint32
	epoch       uint64
	grouped     bool
	rows        []incrementalViewRow
	next        int
}

var _ planNode = (*incrementalViewFetcher)(nil)

func (p *Planner) incrementalViewMapping(def client.CollectionVersion) (*core.DocumentMapping, error) {
	type collectionVersion struct {
		collectionID string
		versionID    string
	}

	mappings := map[collectionVersion]*core.DocumentMapping{}
	var build func(client.CollectionVersion) (*core.DocumentMapping, error)
	build = func(def client.CollectionVersion) (*core.DocumentMapping, error) {
		key := collectionVersion{collectionID: def.CollectionID, versionID: def.VersionID}
		if mapping, ok := mappings[key]; ok {
			return mapping, nil
		}

		mapping := core.NewDocumentMapping()
		mappings[key] = mapping
		for index, field := range def.Fields {
			mapping.Add(index, field.Name)
		}
		for index, field := range def.Fields {
			if !field.Kind.IsObject() {
				continue
			}

			related, found, err := description.GetRelatedCollection(p.ctx, p.collectionRepository, def, field.Kind)
			if err != nil {
				return nil, fmt.Errorf("resolve incremental view field %q: %w", field.Name, err)
			}
			if !found {
				return nil, fmt.Errorf("resolve incremental view field %q: related collection %q not found", field.Name, field.Kind)
			}
			child, err := build(related)
			if err != nil {
				return nil, err
			}
			mapping.SetChildAt(index, child)
		}
		return mapping, nil
	}

	return build(def)
}

func (p *Planner) newIncrementalViewFetcher(
	def client.CollectionVersion,
) (*incrementalViewFetcher, bool, error) {
	provider, ok := p.db.(incrementalViewReadProvider)
	if !ok {
		return nil, false, nil
	}

	viewShortID, err := id.GetCollectionShortID(p.ctx, def.CollectionID)
	if err != nil {
		return nil, false, err
	}
	epoch, serve, err := provider.IncrementalViewRead(p.ctx, viewShortID)
	if err != nil {
		return nil, false, err
	}
	if !serve {
		return nil, false, nil
	}

	grouped := def.Query.HasValue() && def.Query.Value().Query.GroupBy.HasValue()
	mapping, err := p.incrementalViewMapping(def)
	if err != nil {
		return nil, false, err
	}
	return &incrementalViewFetcher{
		p:           p,
		def:         def,
		viewShortID: viewShortID,
		epoch:       epoch,
		grouped:     grouped,
		docMapper:   docMapper{mapping},
	}, true, nil
}

func (n *incrementalViewFetcher) Init() error {
	n.rows = nil
	n.next = 0

	rows, err := n.readRows()
	if err != nil {
		return err
	}
	n.rows = rows
	return nil
}

func (n *incrementalViewFetcher) readRows() (_ []incrementalViewRow, err error) {
	txn := datastore.CtxMustGetTxn(n.p.ctx)
	iter, err := txn.Systemstore().Iterator(n.p.ctx, corekv.IterOptions{
		Prefix: keys.NewViewRowEpochPrefix(n.viewShortID, n.epoch).Bytes(),
	})
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, iter.Close())
	}()

	type rawRow struct {
		key   []byte
		value []byte
	}
	rawRows := make([]rawRow, 0)
	for {
		hasNext, nextErr := iter.Next()
		if nextErr != nil {
			return nil, nextErr
		}
		if !hasNext {
			break
		}
		value, valueErr := iter.Value()
		if valueErr != nil {
			return nil, valueErr
		}
		row := rawRow{key: bytes.Clone(iter.Key()), value: bytes.Clone(value)}
		if len(rawRows) != 0 {
			switch bytes.Compare(row.key, rawRows[len(rawRows)-1].key) {
			case -1:
				return nil, fmt.Errorf("incremental view rows are not ordered")
			case 0:
				rawRows[len(rawRows)-1] = row
				continue
			}
		}
		rawRows = append(rawRows, row)
	}

	rows := make([]incrementalViewRow, 0, len(rawRows))
	for _, raw := range rawRows {
		key, keyErr := keys.DecodeViewRowKey(raw.key)
		emptyKeyAllowed := n.grouped && len(n.def.Query.Value().Query.GroupBy.Value().Fields) == 0
		if keyErr != nil || key.ViewShortID != n.viewShortID || key.Epoch != n.epoch ||
			(len(key.RowKey) == 0 && !emptyKeyAllowed) ||
			(!n.grouped && !utf8.Valid(key.RowKey)) || !bytes.Equal(key.Bytes(), raw.key) {
			return nil, fmt.Errorf("invalid incremental view row key %q", raw.key)
		}
		outcome, decodeErr := views.DecodeRowOutcomeStrict(raw.value)
		if decodeErr != nil {
			return nil, fmt.Errorf("decode incremental view row %q: %w", raw.key, decodeErr)
		}
		if outcome.EvaluationError != nil || outcome.Row == nil {
			return nil, fmt.Errorf("incremental view row %q does not contain a row", raw.key)
		}
		if n.grouped && outcome.DocShortID != 0 {
			return nil, fmt.Errorf("incremental grouped view row %q has a document short ID", raw.key)
		}
		if !n.grouped && outcome.DocShortID == 0 {
			return nil, fmt.Errorf("incremental view row %q has a zero document short ID", raw.key)
		}
		if len(outcome.Row.Fields) != len(n.def.Fields) {
			return nil, fmt.Errorf(
				"incremental view row %q has %d fields, schema requires %d",
				raw.key,
				len(outcome.Row.Fields),
				len(n.def.Fields),
			)
		}
		if outcome.Row.CollectionVersionID != n.def.VersionID {
			return nil, fmt.Errorf(
				"incremental view row %q has collection version %q, expected %q",
				raw.key,
				outcome.Row.CollectionVersionID,
				n.def.VersionID,
			)
		}

		if !n.grouped {
			outcome.Row.SetID(string(key.RowKey))
		}
		rows = append(rows, incrementalViewRow{docShortID: outcome.DocShortID, doc: *outcome.Row})
	}

	if !n.grouped {
		sort.SliceStable(rows, func(i, j int) bool {
			return rows[i].docShortID < rows[j].docShortID
		})
		for i := 1; i < len(rows); i++ {
			if rows[i-1].docShortID == rows[i].docShortID {
				return nil, fmt.Errorf("incremental view contains duplicate document short ID %d", rows[i].docShortID)
			}
		}
	}
	return rows, nil
}

func (n *incrementalViewFetcher) Start() error {
	return nil
}

func (n *incrementalViewFetcher) Prefixes(prefixes []keys.Walkable) {
	// no-op
}

func (n *incrementalViewFetcher) Next() (bool, error) {
	if n.next >= len(n.rows) {
		return false, nil
	}
	n.currentValue = n.rows[n.next].doc
	n.next++
	return true, nil
}

func (n *incrementalViewFetcher) Source() planNode {
	return nil
}

func (n *incrementalViewFetcher) Kind() string {
	return "incrementalViewFetcher"
}

func (n *incrementalViewFetcher) Close() error {
	n.rows = nil
	n.next = 0
	return nil
}
