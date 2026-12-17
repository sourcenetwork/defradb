// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package p2p

import (
	"context"
	"testing"

	"github.com/ipfs/go-cid"
	ipld "github.com/ipfs/go-ipld-format"
	cidlink "github.com/ipld/go-ipld-prime/linking/cid"
	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/corekv/blockstore"
	"github.com/sourcenetwork/immutable"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/event"
	coreblock "github.com/sourcenetwork/defradb/internal/core/block"
	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/db/p2p/protocol"
)

// purgingDB merges a document only when every block its head links to is in the store. purge
// runs once, right before the first merge, between a push storing the document's DAG and merging
// it. As the database does, a merge that finds a block missing calls restore and checks again.
type purgingDB struct {
	*ingestDB
	purge    func()
	restores int
}

func (d *purgingDB) Merge(ctx context.Context, evt event.Merge, restore func(context.Context) error) error {
	if d.purge != nil {
		d.purge()
		d.purge = nil
	}
	missing, err := d.firstMissingLink(ctx, evt.Cid)
	if err == nil && missing.Defined() && restore != nil {
		d.restores++
		if err = restore(ctx); err == nil {
			missing, err = d.firstMissingLink(ctx, evt.Cid)
		}
	}
	if err != nil {
		return err
	}
	if missing.Defined() {
		return ipld.ErrNotFound{Cid: missing}
	}
	d.merged = append(d.merged, evt)
	return nil
}

func (d *purgingDB) MergeBatchWithTxn(
	ctx context.Context,
	merges []event.Merge,
	restore func(context.Context, int) error,
) ([]event.MergeOutcome, error) {
	outcomes := make([]event.MergeOutcome, len(merges))
	for i, evt := range merges {
		var restoreOne func(context.Context) error
		if restore != nil {
			restoreOne = func(ctx context.Context) error { return restore(ctx, i) }
		}
		if err := d.Merge(ctx, evt, restoreOne); err != nil {
			return outcomes, err
		}
		outcomes[i] = event.MergeCommitted
	}
	return outcomes, nil
}

// firstMissingLink returns the first block the head links to that the store does not hold, or
// an undefined CID when it holds them all.
func (d *purgingDB) firstMissingLink(ctx context.Context, head cid.Cid) (cid.Cid, error) {
	store := d.Multistore().Blockstore()
	raw, err := store.Get(ctx, head)
	if err != nil {
		return cid.Undef, err
	}
	block, err := coreblock.GetFromBytes(raw.RawData())
	if err != nil {
		return cid.Undef, err
	}
	for _, link := range block.AllLinks() {
		held, err := store.Has(ctx, link.Cid)
		if err != nil || !held {
			return link.Cid, err
		}
	}
	return cid.Undef, nil
}

// fetchingStore reads the local store first and fetches a block it does not hold from the
// network, storing it locally, as the node's blockservice does.
type fetchingStore struct {
	local, network blockstore.IPLDStore
}

func (s fetchingStore) Has(ctx context.Context, key string) (bool, error) {
	return s.local.Has(ctx, key)
}

func (s fetchingStore) Get(ctx context.Context, key string) ([]byte, error) {
	if data, err := s.local.Get(ctx, key); err == nil {
		return data, nil
	}
	data, err := s.network.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	return data, s.local.Put(ctx, key, data)
}

func (s fetchingStore) Put(ctx context.Context, key string, content []byte) error {
	return s.local.Put(ctx, key, content)
}

// newPurgingRig returns a rig whose database is a purgingDB, and whose host reads its own store
// first and fetches what that does not hold from the rig's network.
func newPurgingRig(t *testing.T) (*gateRig, *purgingDB) {
	t.Helper()
	r := newGateRig(t, nil)
	db := &purgingDB{ingestDB: r.db}
	r.p.db = db
	local := blockstore.NewIPLDStore(datastore.P2PBlockstoreFrom(r.db.Rootstore(), immutable.None[int]()))
	r.p.host = ipldHost{store: fetchingStore{local: local, network: blockstore.NewIPLDStore(r.network)}}
	return r, db
}

// A document links a field block the store already holds for another document, so storing the
// document's DAG skips that block, and a purge deletes it before the document merges. The
// restore a push hands the merge stores the DAG again the way the push stored it: from the CAR,
// or by walking it over the network.
func TestPushRestoresABlockPurgedBeforeTheMerge(t *testing.T) {
	for _, single := range []bool{true, false} {
		for _, withCAR := range []bool{true, false} {
			transport := "DAG sync"
			if withCAR {
				transport = "CAR"
			}
			t.Run(pathName(single)+"/"+transport, func(t *testing.T) {
				ctx := context.Background()
				r, db := newPurgingRig(t)

				_, shared := fieldBlock(t, "name", client.NewNormalString("shared"))
				_, head := compositeLinking(t, shared.Cid())
				require.NoError(t, r.db.Multistore().Blockstore().Put(ctx, shared))
				db.purge = func() {
					require.NoError(t, r.db.Multistore().Blockstore().DeleteBlock(ctx, shared.Cid()))
				}

				// The blocks are on one source only, so restoring from the other one fails.
				info := protocol.DocumentInfo{DocID: head.Cid().String(), CID: head.Cid().Bytes(), Block: head.RawData()}
				if withCAR {
					info.CAR = carWith(t, head.Cid(), head, shared)
				} else {
					require.NoError(t, r.network.Put(ctx, head))
					require.NoError(t, r.network.Put(ctx, shared))
				}

				require.NoError(t, r.push(t, single, info))
				require.Equal(t, 1, db.restores, "the merge must find the purged block missing")
				require.Equal(t, int64(1), r.p.statMergedDocs.Load())
			})
		}
	}
}

// An update arrives with its CAR, which leaves out its parent, and the store does not hold the
// parent either. The restore fetches it over the network.
func TestPushRestoresAParentMissingFromTheCAR(t *testing.T) {
	for _, single := range []bool{true, false} {
		t.Run(pathName(single), func(t *testing.T) {
			r, db := newPurgingRig(t)
			_, parent := compositeLinking(t)
			require.NoError(t, r.network.Put(context.Background(), parent))
			update, _ := compositeLinking(t)
			update.Heads = []cidlink.Link{{Cid: parent.Cid()}}
			head := encodeBlock(t, update)

			require.NoError(t, r.push(t, single, protocol.DocumentInfo{
				DocID: "doc",
				CID:   head.Cid().Bytes(),
				Block: head.RawData(),
				CAR:   carWith(t, head.Cid(), head),
			}))
			require.Equal(t, 1, db.restores, "the merge must find the parent missing")
			require.Equal(t, int64(1), r.p.statMergedDocs.Load())
		})
	}
}

// A sync skips a block the store already holds, and a purge deletes it before the merge. The
// restore fetches it over the network.
func TestSyncRestoresABlockPurgedBeforeTheMerge(t *testing.T) {
	for name, syncAndMerge := range map[string]func(context.Context, *P2P, cid.Cid) error{
		"document": func(ctx context.Context, p *P2P, head cid.Cid) error {
			return p.syncDocumentAndMerge(ctx, "peer", "collection", "doc", head)
		},
		"collection": func(ctx context.Context, p *P2P, head cid.Cid) error {
			return p.syncCollectionAndMerge(ctx, "peer", "collection", head)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			r, db := newPurgingRig(t)
			_, shared := fieldBlock(t, "name", client.NewNormalString("shared"))
			_, head := compositeLinking(t, shared.Cid())
			require.NoError(t, r.network.Put(ctx, head))
			require.NoError(t, r.network.Put(ctx, shared))
			db.purge = func() {
				require.NoError(t, r.db.Multistore().Blockstore().DeleteBlock(ctx, shared.Cid()))
			}

			require.NoError(t, syncAndMerge(ctx, r.p, head.Cid()))
			require.Equal(t, 1, db.restores, "the merge must find the purged block missing")
			require.Len(t, db.merged, 1)
		})
	}
}
