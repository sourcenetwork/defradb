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

	cidlink "github.com/ipld/go-ipld-prime/linking/cid"
	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
)

// A node without an identity has no key service, so a walk stores an encrypted block without
// asking for its key.
func TestSyncDAGStoresAnEncryptedBlockWithoutAKeyService(t *testing.T) {
	ctx := context.Background()
	r := newGateRig(t, nil)
	_, key := fieldBlock(t, "key", client.NewNormalString("key"))
	block, _ := compositeLinking(t)
	block.Encryption = &cidlink.Link{Cid: key.Cid()}

	require.NoError(t, r.p.syncDAG(ctx, block))

	held, err := r.network.Has(ctx, encodeBlock(t, block).Cid())
	require.NoError(t, err)
	require.True(t, held)
}
