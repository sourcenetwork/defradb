// Copyright 2022 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package datastore

import (
	"bytes"
	"context"

	"github.com/ipfs/go-cid"

	"github.com/sourcenetwork/corekv"
	"github.com/sourcenetwork/corekv/chunk"
	"github.com/sourcenetwork/corekv/namespace"
	"github.com/sourcenetwork/immutable"

	"github.com/sourcenetwork/defradb/errors"
	"github.com/sourcenetwork/defradb/internal/db/lock"
)

var (
	// Individual Store Keys
	systemStoreKey = byte('s')
	dataStoreKey   = byte('d')
	headStoreKey   = byte('h')
	blockStoreKey  = byte('b')
	peerStoreKey   = byte('p')
	encStoreKey    = byte('e')
)

type Multistore struct {
	block  Blockstore
	data   *datastore
	enc    Blockstore
	head   corekv.ReaderWriter
	peer   corekv.ReaderWriter
	root   corekv.ReaderWriter
	system corekv.ReaderWriter
}

func NewMultistore(rootstore corekv.ReaderWriter, lockSet *lock.LockSet, chunkSize immutable.Option[int]) *Multistore {
	return &Multistore{
		block:  BlockstoreFrom(rootstore, chunkSize),
		data:   newDatastore(rootstore, lockSet),
		enc:    newBlockstore(namespace.Wrap(rootstore, []byte{encStoreKey})),
		head:   namespace.Wrap(rootstore, []byte{headStoreKey}),
		peer:   namespace.Wrap(rootstore, []byte{peerStoreKey}),
		root:   rootstore,
		system: namespace.Wrap(rootstore, []byte{systemStoreKey}),
	}
}

func (m *Multistore) Blockstore() Blockstore {
	return m.block
}

func (m *Multistore) Datastore() Keyedstore {
	return m.data
}

func (m *Multistore) Encstore() Blockstore {
	return m.enc
}

func (m *Multistore) Headstore() corekv.ReaderWriter {
	return m.head
}

func (m *Multistore) Peerstore() corekv.ReaderWriter {
	return m.peer
}

func (m *Multistore) Rootstore() corekv.ReaderWriter {
	return m.root
}

func (m *Multistore) Systemstore() corekv.ReaderWriter {
	return m.system
}

// The key used to calculate keyLen is descriptive only, they are all the same length, and there
// is nothing special about this one.
var chunkKeyLen int = len([]byte("bafybeiet6foxcipesjurdqi4zpsgsiok5znqgw4oa5poef6qtiby5hlpzy"))

func EncstoreFrom(rootstore corekv.ReaderWriter) Blockstore {
	return newBlockstore(namespace.Wrap(rootstore, []byte{encStoreKey}))
}

func HeadstoreFrom(rootstore corekv.ReaderWriter) corekv.ReaderWriter {
	return namespace.Wrap(rootstore, []byte{headStoreKey})
}

func BlockstoreFrom(rootstore corekv.ReaderWriter, chunkSize immutable.Option[int]) Blockstore {
	return blockstoreFrom(rootstore, chunkSize)
}

func blockstoreFrom(rootstore corekv.ReaderWriter, chunkSize immutable.Option[int]) *bstore {
	var store corekv.ReaderWriter = namespace.Wrap(rootstore, []byte{blockStoreKey})

	if chunkSize.HasValue() {
		store = chunk.NewSized(store, chunkSize.Value(), chunkKeyLen)
	}

	return newBlockstore(store)
}

func P2PBlockstoreFrom(rootstore corekv.TxnReaderWriter, chunkSize immutable.Option[int]) Blockstore {
	return &p2pBlockStore{
		bstore:    blockstoreFrom(rootstore, chunkSize),
		rootstore: rootstore,
	}
}

func SystemstoreFrom(rootstore corekv.ReaderWriter) corekv.ReaderWriter {
	return namespace.Wrap(rootstore, []byte{systemStoreKey})
}

// HasEncryptionBlocks reports whether the encryption-key store holds any entries.
func HasEncryptionBlocks(ctx context.Context, rootstore corekv.Reader) (bool, error) {
	iter, err := rootstore.Iterator(ctx, corekv.IterOptions{
		Prefix:   []byte{encStoreKey},
		KeysOnly: true,
	})
	if err != nil {
		return false, err
	}
	hasNext, err := iter.Next()
	closeErr := iter.Close()
	if err != nil {
		return false, err
	}
	return hasNext, closeErr
}

// HumanReadableKey converts a raw byte and representation of a key into a human redable format.
func HumanReadableKey(key []byte) (string, error) {
	switch key[0] {
	case blockStoreKey:
		if bytes.HasPrefix(key[1:], []byte{toMergeIndexPrefix}) {
			cid, err := cid.Cast(key[2:])
			if err != nil {
				return "", errors.WithStack(err)
			}
			return "blocks/to_merge/" + cid.String(), nil
		}
		cid, err := cid.Cast(key[1:])
		if err != nil {
			return "", errors.WithStack(err)
		}
		return "blocks/" + cid.String(), nil
	case dataStoreKey:
		return "data" + string(key[1:]), nil
	case encStoreKey:
		cid, err := cid.Cast(key[1:])
		if err != nil {
			return "", errors.WithStack(err)
		}
		return "encryption/" + cid.String(), nil
	case encStoreKey:
		return "system" + string(key[1:]), nil
	case headStoreKey:
		return "heads" + string(key[1:]), nil
	case peerStoreKey:
		return "peers" + string(key[1:]), nil
	case systemStoreKey:
		return "system" + string(key[1:]), nil
	}
	return string(key), nil
}
