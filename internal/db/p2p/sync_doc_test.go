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
	"crypto/rand"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
)

// answeringHost is connected to one peer, which answers every request at once with reply.
type answeringHost struct {
	client.Host
	peer  peer.ID
	reply any
}

func (h *answeringHost) ActivePeers() ([]string, error) {
	return []string{"/ip4/127.0.0.1/tcp/9171/p2p/" + h.peer.String()}, nil
}

func (h *answeringHost) PublishToTopic(context.Context, string, []byte, bool) (<-chan client.PubsubResponse, error) {
	reply, err := cbor.Marshal(h.reply)
	if err != nil {
		return nil, err
	}
	responses := make(chan client.PubsubResponse, 1)
	responses <- client.PubsubResponse{From: h.peer.String(), Data: reply}
	return responses, nil
}

// A sync returns once every connected peer has answered, even with nothing to sync, rather than
// waiting out its deadline and reporting a timeout.
func TestSyncReturnsOnceEveryPeerAnswers(t *testing.T) {
	key, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	id, err := peer.IDFromPrivateKey(key)
	require.NoError(t, err)

	for _, tc := range []struct {
		name  string
		reply any
		sync  func(context.Context, *P2P) error
	}{
		{
			name:  "documents",
			reply: docSyncReply{Sender: id.String()},
			sync: func(ctx context.Context, p *P2P) error {
				_, err := p.syncDocuments(ctx, "collection", []string{"bae-00000000-0000-0000-0000-000000000000"})
				return err
			},
		},
		{
			name:  "branchable collection",
			reply: syncBranchableCollectionReply{Sender: id.String(), CollectionID: "collection"},
			sync: func(ctx context.Context, p *P2P) error {
				return p.syncBranchableCollection(ctx, "collection")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &P2P{host: &answeringHost{peer: id, reply: tc.reply}}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			require.NoError(t, tc.sync(ctx, p))
		})
	}
}
