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

// answer is a reply and the peer it arrives from.
type answer struct {
	from  peer.ID
	reply any
}

// answeringHost is connected to peers and answers every request at once with answers.
type answeringHost struct {
	client.Host
	peers   []peer.ID
	answers []answer
}

func (h *answeringHost) ActivePeers() ([]string, error) {
	addrs := make([]string, len(h.peers))
	for i, id := range h.peers {
		addrs[i] = "/ip4/127.0.0.1/tcp/9171/p2p/" + id.String()
	}
	return addrs, nil
}

func (h *answeringHost) PublishToTopic(context.Context, string, []byte, bool) (<-chan client.PubsubResponse, error) {
	responses := make(chan client.PubsubResponse, len(h.answers))
	for _, a := range h.answers {
		reply, err := cbor.Marshal(a.reply)
		if err != nil {
			return nil, err
		}
		responses <- client.PubsubResponse{From: a.from.String(), Data: reply}
	}
	return responses, nil
}

// syncs lists the syncs that wait for every connected peer. reply builds a reply whose Sender is
// sender.
var syncs = []struct {
	name    string
	reply   func(sender peer.ID) any
	sync    func(context.Context, *P2P) error
	timeout error
}{
	{
		name:  "documents",
		reply: func(sender peer.ID) any { return docSyncReply{Sender: sender.String()} },
		sync: func(ctx context.Context, p *P2P) error {
			_, err := p.syncDocuments(ctx, "collection", []string{"bae-00000000-0000-0000-0000-000000000000"})
			return err
		},
		timeout: ErrTimeoutDocSync,
	},
	{
		name: "branchable collection",
		reply: func(sender peer.ID) any {
			return syncBranchableCollectionReply{Sender: sender.String(), CollectionID: "collection"}
		},
		sync: func(ctx context.Context, p *P2P) error {
			return p.syncBranchableCollection(ctx, "collection")
		},
		timeout: ErrTimeoutCollectionSync,
	},
}

func newPeerID(t *testing.T) peer.ID {
	key, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	id, err := peer.IDFromPrivateKey(key)
	require.NoError(t, err)
	return id
}

// A sync returns once every connected peer has answered, even with nothing to sync, rather than
// waiting out its deadline and reporting a timeout.
func TestSyncReturnsOnceEveryPeerAnswers(t *testing.T) {
	id := newPeerID(t)
	for _, s := range syncs {
		t.Run(s.name, func(t *testing.T) {
			p := &P2P{host: &answeringHost{peers: []peer.ID{id}, answers: []answer{{id, s.reply(id)}}}}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			require.NoError(t, s.sync(ctx, p))
		})
	}
}

// A reply counts for the peer it arrives from, whatever Sender it names, so one peer cannot answer
// for another and end a sync early.
func TestSyncPeerCannotAnswerForAnother(t *testing.T) {
	a, b := newPeerID(t), newPeerID(t)
	for _, s := range syncs {
		t.Run(s.name, func(t *testing.T) {
			host := &answeringHost{
				peers:   []peer.ID{a, b},
				answers: []answer{{a, s.reply(a)}, {a, s.reply(b)}},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()

			require.ErrorIs(t, s.sync(ctx, &P2P{host: host}), s.timeout)
		})
	}
}
