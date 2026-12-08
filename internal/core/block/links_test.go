// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package coreblock

import (
	"testing"

	"github.com/fxamacker/cbor/v2"
	"github.com/ipfs/go-cid"
	cidlink "github.com/ipld/go-ipld-prime/linking/cid"
	"github.com/ipld/go-ipld-prime/storage/memstore"
	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/internal/core/crdt"
)

func TestExtractLinksMatchesGetFromBytes(t *testing.T) {
	lsys := cidlink.DefaultLinkSystem()
	store := memstore.Store{}
	lsys.SetReadStorage(&store)
	lsys.SetWriteStorage(&store)

	encBlock := &Encryption{Key: []byte("0123456789abcdef")}
	encLink := storeBlock(t, &lsys, Block{Delta: crdt.CRDT{LWWDelta: &crdt.LWWDelta{FieldName: "k", Priority: 1, Data: encBlock.Key}}})
	sigLink := storeBlock(t, &lsys, Block{Delta: crdt.CRDT{LWWDelta: &crdt.LWWDelta{FieldName: "s", Priority: 1, Data: []byte("sig")}}})

	compositeWithHistory := makeCompositeBlock(t, &lsys)
	compositeWithHistory.Encryption = &encLink
	compositeWithHistory.Signature = &sigLink

	cases := []struct {
		name  string
		block Block
	}{
		{
			name: "lww field create",
			block: Block{
				Delta: crdt.CRDT{
					LWWDelta: &crdt.LWWDelta{
						FieldName:           "input",
						Priority:            1,
						CollectionVersionID: "col-v1",
						Data:                make([]byte, 1024),
					},
				},
			},
		},
		{
			name: "counter field signed and encrypted",
			block: Block{
				Delta: crdt.CRDT{
					CounterDelta: &crdt.CounterDelta{
						FieldName:           "count",
						Priority:            2,
						CollectionVersionID: "col-v1",
						Nonce:               7,
						Data:                []byte{1, 2, 3},
					},
				},
				Heads:      []cidlink.Link{encLink},
				Encryption: &encLink,
				Signature:  &sigLink,
			},
		},
		{
			name:  "composite with heads links encryption signature",
			block: compositeWithHistory,
		},
		{
			name: "collection commit",
			block: Block{
				Delta: crdt.CRDT{
					CollectionDelta: &crdt.CollectionDelta{
						Priority:            1,
						CollectionVersionID: "col-v1",
					},
				},
				Links: []DAGLink{
					{Name: "doc", Link: encLink},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := tc.block.Marshal()
			require.NoError(t, err)

			full, err := GetFromBytes(raw)
			require.NoError(t, err)

			got, err := ExtractLinks(raw)
			require.NoError(t, err)

			require.Equal(t, full.Delta.IsField(), got.IsField)

			wantHeads := make([]cid.Cid, len(full.Heads))
			for i, h := range full.Heads {
				wantHeads[i] = h.Cid
			}
			if len(wantHeads) == 0 {
				require.Empty(t, got.Heads)
			} else {
				require.Equal(t, wantHeads, got.Heads)
			}

			wantLinks := make([]cid.Cid, len(full.Links))
			for i, l := range full.Links {
				wantLinks[i] = l.Cid
			}
			if len(wantLinks) == 0 {
				require.Empty(t, got.Links)
			} else {
				require.Equal(t, wantLinks, got.Links)
			}

			if full.Encryption == nil {
				require.False(t, got.Encryption.Defined())
			} else {
				require.Equal(t, full.Encryption.Cid, got.Encryption)
			}

			if full.Signature == nil {
				require.False(t, got.Signature.Defined())
			} else {
				require.Equal(t, full.Signature.Cid, got.Signature)
			}

			wantAll := make([]cid.Cid, 0, len(full.AllLinks()))
			for _, l := range full.AllLinks() {
				wantAll = append(wantAll, l.Cid)
			}
			if len(wantAll) == 0 {
				require.Empty(t, got.AllLinks())
			} else {
				require.Equal(t, wantAll, got.AllLinks())
			}
		})
	}
}

func TestExtractLinksMissingDelta(t *testing.T) {
	cases := []struct {
		name  string
		input map[string]any
	}{
		{name: "empty map", input: map[string]any{}},
		{name: "map without delta", input: map[string]any{"heads": []any{}}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := cbor.Marshal(tc.input)
			require.NoError(t, err)

			_, err = ExtractLinks(raw)
			require.ErrorIs(t, err, errInvalidDeltaUnion)
		})
	}
}

func BenchmarkDecodeBlock(b *testing.B) {
	lsys := cidlink.DefaultLinkSystem()
	store := memstore.Store{}
	lsys.SetReadStorage(&store)
	lsys.SetWriteStorage(&store)

	blk := makeCompositeBlock(new(testing.T), &lsys)
	raw, err := blk.Marshal()
	require.NoError(b, err)

	b.Run("GetFromBytes", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, err := GetFromBytes(raw)
			if err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("ExtractLinks", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, err := ExtractLinks(raw)
			if err != nil {
				b.Fatal(err)
			}
		}
	})
}
