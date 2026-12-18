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
	"strings"
	"testing"
	"time"

	blocks "github.com/ipfs/go-block-format"
	ipld "github.com/ipfs/go-ipld-format"
	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/immutable"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/errors"
	"github.com/sourcenetwork/defradb/event"
	coreblock "github.com/sourcenetwork/defradb/internal/core/block"
	"github.com/sourcenetwork/defradb/internal/datastore"
)

// A block a document links to can be deleted after the document's DAG was stored and before its
// merge reads it. Given a restore, the merge stores the DAG again and merges once more, and the
// document is counted once, by how its last merge ended.
func TestMergeRestoresAMissingBlock(t *testing.T) {
	errRestore := errors.New("restore failed")

	for _, tc := range []struct {
		name   string
		height int64
		// putBack is whether the restore writes the deleted block back, and deletedAgain
		// whether the block is then deleted before the merge.
		putBack          bool
		deletedAgain     bool
		want             event.MergeOutcome
		wantDrops        map[string]int64
		wantAfterRestore int64
		wantRejected     int64
	}{
		{
			name:             "restored",
			height:           101,
			putBack:          true,
			want:             event.MergeCommitted,
			wantDrops:        map[string]int64{},
			wantAfterRestore: 1,
		},
		{
			name:      "not restored",
			height:    101,
			want:      event.MergeDropped,
			wantDrops: map[string]int64{dropMissingBlock: 1},
		},
		{
			name:         "restored and then deleted again",
			height:       101,
			putBack:      true,
			deletedAgain: true,
			want:         event.MergeDropped,
			wantDrops:    map[string]int64{dropMissingBlock: 1},
		},
		{
			name:         "restored and then refused",
			height:       100,
			putBack:      true,
			want:         event.MergeRejected,
			wantDrops:    map[string]int64{},
			wantRejected: 1,
		},
	} {
		for _, path := range []string{"single", "batch"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				ctx := context.Background()
				db, col := newRetentionDB(t, floorRule{field: "blockNumber", floor: 100}, retentionLogSchema)
				store := datastore.P2PBlockstoreFrom(db.rootstore, immutable.None[int]())
				docID, evt := stageLog(t, db, col, map[string]any{"blockNumber": tc.height, "address": "0xa"})

				head, err := store.Get(ctx, evt.Cid)
				require.NoError(t, err)
				headBlock, err := coreblock.GetFromBytes(head.RawData())
				require.NoError(t, err)
				var deleted blocks.Block
				for _, link := range headBlock.Links {
					if link.Name == "address" {
						deleted, err = store.Get(ctx, link.Cid)
						require.NoError(t, err)
						require.NoError(t, store.DeleteBlock(ctx, link.Cid))
					}
				}
				require.NotNil(t, deleted)

				restores := 0
				restore := func(ctx context.Context) error {
					restores++
					// A merge holds the document's lock, so taking it here only succeeds when the
					// restore runs outside the merge.
					unlocked := make(chan struct{})
					go func() {
						db.docMergeQueue.add(evt.DocID)
						db.docMergeQueue.done(evt.DocID)
						close(unlocked)
					}()
					select {
					case <-unlocked:
					case <-time.After(time.Second):
						t.Error("the restore ran with the document locked")
					}
					if !tc.putBack {
						return errRestore
					}
					if err := store.Put(ctx, deleted); err != nil || !tc.deletedAgain {
						return err
					}
					return store.DeleteBlock(ctx, deleted.Cid())
				}

				// The batch also carries a document that merges on the first attempt, so the
				// restore must reach only the one that found a block missing.
				wantCreates := int64(0)
				if path == "batch" {
					_, other := stageLog(t, db, col, map[string]any{"blockNumber": 150, "address": "0xb"})
					var outcomes []event.MergeOutcome
					outcomes, err = db.MergeBatchWithTxn(ctx, []event.Merge{other, evt},
						func(ctx context.Context, i int) error {
							require.Equal(t, 1, i)
							return restore(ctx)
						})
					require.Equal(t, []event.MergeOutcome{event.MergeCommitted, tc.want}, outcomes)
					wantCreates++
				} else {
					err = db.Merge(ctx, evt, restore)
				}

				switch {
				case tc.want == event.MergeDropped:
					require.ErrorIs(t, err, ipld.ErrNotFound{})
					require.ErrorContains(t, err, errMergeAfterRestore)
					if !tc.putBack {
						require.ErrorContains(t, err, errRestore.Error(), "why the restore failed is reported with the drop")
					}
					require.NotContains(t, err.Error(), "\n", "the drop is reported on one line")
					if path == "batch" {
						require.Equal(t, 1, strings.Count(err.Error(), errMergeEventDropped),
							"the batch error names the dropped document once")
					}
				case tc.want == event.MergeRejected && path == "single":
					require.ErrorIs(t, err, client.ErrBelowRetentionFloor)
				default:
					require.NoError(t, err)
				}

				if tc.want == event.MergeCommitted {
					wantCreates++
				}
				require.Equal(t, tc.want == event.MergeCommitted, isStored(t, col, docID))
				require.Equal(t, 1, restores)
				require.Equal(t, tc.wantDrops, drainedDrops(db.stats), "only the last attempt is counted")
				require.Equal(t, tc.wantAfterRestore, db.stats.mergedAfterRestore.Load())
				require.Equal(t, tc.wantRejected, db.stats.rejectedBelowFloor.Load())
				require.Equal(t, wantCreates, db.stats.creates.Load())
			})
		}
	}
}
