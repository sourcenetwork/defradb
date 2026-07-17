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

	badgerds "github.com/dgraph-io/badger/v4"
	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/corekv"
	"github.com/sourcenetwork/corekv/badger"
	"github.com/sourcenetwork/corekv/leveldb"
	"github.com/sourcenetwork/corekv/memory"

	"github.com/sourcenetwork/defradb/client"
	acpDB "github.com/sourcenetwork/defradb/internal/db/acp"
)

func BenchmarkViewCaptureGateAndDirtyPut(b *testing.B) {
	backends := []struct {
		name string
		open func(testing.TB, context.Context) corekv.TxnStore
	}{
		{
			name: "memory",
			open: func(_ testing.TB, ctx context.Context) corekv.TxnStore {
				return memory.NewDatastore(ctx)
			},
		},
		{
			name: "badger",
			open: func(t testing.TB, _ context.Context) corekv.TxnStore {
				store, err := badger.NewDatastore("", badgerds.DefaultOptions("").WithInMemory(true).WithLogger(nil))
				require.NoError(t, err)
				return store
			},
		},
		{
			name: "leveldb",
			open: func(t testing.TB, _ context.Context) corekv.TxnStore {
				store, err := leveldb.NewDatastore(t.TempDir(), nil)
				require.NoError(t, err)
				return store
			},
		},
	}
	for _, backend := range backends {
		b.Run(backend.name, func(b *testing.B) {
			ctx := context.Background()
			adminInfo, err := acpDB.NewNACInfo(ctx, "", false)
			require.NoError(b, err)
			db, err := newDB(ctx, backend.open(b, ctx), adminInfo)
			require.NoError(b, err)
			b.Cleanup(db.Close)
			_, err = db.AddCollection(ctx, `type User { name: String }`)
			require.NoError(b, err)
			collection, err := db.GetCollectionByName(ctx, "User")
			require.NoError(b, err)
			_, err = db.AddView(
				ctx,
				`User { name }`,
				`type UserCaptureView @materialized(if: true) @materialized(incremental: true) { name: String }`,
			)
			require.NoError(b, err)
			require.NoError(b, db.FlushViews(ctx))
			db.viewWorker.stop()

			b.ReportAllocs()
			b.ResetTimer()
			for index := 0; index < b.N; index++ {
				document, err := client.NewDocFromJSON(
					ctx,
					[]byte(fmt.Sprintf(`{"name":"user-%d"}`, index)),
					collection.Version(),
				)
				require.NoError(b, err)
				require.NoError(b, collection.AddDocument(ctx, document))
			}
		})
	}
}
