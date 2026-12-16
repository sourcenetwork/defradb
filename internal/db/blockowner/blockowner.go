// Copyright 2025 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

// Package blockowner reads the systemstore index recording which documents own a
// block. It takes an explicit store rather than a transaction from the context, so
// that layers below the db package can consult ownership too.
package blockowner

import (
	"bytes"
	"context"
	stderrors "errors"

	"github.com/ipfs/go-cid"

	"github.com/sourcenetwork/corekv"

	"github.com/sourcenetwork/defradb/internal/keys"
)

// prefix is the key prefix under which every owner DocID of blockCID is stored.
func prefix(blockCID cid.Cid) []byte {
	return append(keys.NewBlockCIDToDocIDKey(blockCID.String(), "").Bytes(), '/')
}

// DocIDs returns every DocID that owns blockCID.
// Field blocks can be byte-identical across documents, so ownership is a set.
// The index stores DocIDs directly so block ownership survives doc-ref cleanup.
func DocIDs(ctx context.Context, store corekv.Reader, blockCID cid.Cid) ([]string, error) {
	if !blockCID.Defined() {
		return nil, nil
	}

	p := prefix(blockCID)
	iter, err := store.Iterator(ctx, corekv.IterOptions{
		Prefix:   p,
		KeysOnly: true,
	})
	if err != nil {
		return nil, err
	}

	var docIDs []string
	for {
		hasNext, err := iter.Next()
		if err != nil {
			return nil, stderrors.Join(err, iter.Close())
		}
		if !hasNext {
			break
		}
		docID := bytes.TrimPrefix(iter.Key(), p)
		if len(docID) != 0 {
			docIDs = append(docIDs, string(docID))
		}
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	return docIDs, nil
}

// HasOwners reports whether any document still owns blockCID. Prefer this over DocIDs
// when only the presence of an owner matters: it stops at the first match rather than
// materializing the whole owner set.
func HasOwners(ctx context.Context, store corekv.Reader, blockCID cid.Cid) (bool, error) {
	return HasOwnersExcept(ctx, store, blockCID, nil)
}

// SortedBlock pairs a block CID with its string representation for sorted batch ownership lookups.
type SortedBlock struct {
	CID    cid.Cid
	CIDStr string
}

// HasOwnersExcept reports whether any document owns blockCID, ignoring owner edges whose keys
// are in excluded. It lets a caller read ownership from a read-only snapshot while treating edges
// it deleted in a separate, uncommitted transaction as already gone. Excluded keys are
// BlockCIDToDocIDKey bytes, as yielded by the owner-edge iterator; a nil set makes this a plain
// ownership scan. It stops at the first surviving owner.
func HasOwnersExcept(
	ctx context.Context,
	store corekv.Reader,
	blockCID cid.Cid,
	excluded map[string]struct{},
) (bool, error) {
	_, found, err := FindOwnerExcept(ctx, store, blockCID, excluded)
	return found, err
}

// FindOwnerExcept returns a copy of the first surviving owner-edge key for blockCID whose key
// is not in excluded, or (nil, false, nil) if no unexcluded owner remains.
func FindOwnerExcept(
	ctx context.Context,
	store corekv.Reader,
	blockCID cid.Cid,
	excluded map[string]struct{},
) ([]byte, bool, error) {
	if !blockCID.Defined() {
		return nil, false, nil
	}

	p := prefix(blockCID)
	iter, err := store.Iterator(ctx, corekv.IterOptions{
		Prefix:   p,
		KeysOnly: true,
	})
	if err != nil {
		return nil, false, err
	}

	for {
		hasNext, err := iter.Next()
		if err != nil {
			return nil, false, stderrors.Join(err, iter.Close())
		}
		if !hasNext {
			break
		}
		key := iter.Key()
		if len(bytes.TrimPrefix(key, p)) == 0 {
			continue
		}
		if _, isExcluded := excluded[string(key)]; isExcluded {
			continue
		}
		witness := bytes.Clone(key)
		return witness, true, iter.Close()
	}
	return nil, false, iter.Close()
}

// FindOwnersExceptSorted checks ownership for a slice of deduplicated blocks sorted ascending
// by CIDStr using a single range-bounded KeysOnly iterator. It returns a map containing one
// surviving (non-excluded) owner-edge key for every block in blocks that still has an owner.
// Blocks absent from the returned map have no surviving owners.
func FindOwnersExceptSorted(
	ctx context.Context,
	store corekv.Reader,
	blocks []SortedBlock,
	excluded map[string]struct{},
) (map[cid.Cid][]byte, error) {
	if len(blocks) == 0 {
		return nil, nil
	}

	start := append(keys.NewBlockCIDToDocIDKey(blocks[0].CIDStr, "").Bytes(), '/')
	end := append(keys.NewBlockCIDToDocIDKey(blocks[len(blocks)-1].CIDStr, "").Bytes(), '/'+1)

	iter, err := store.Iterator(ctx, corekv.IterOptions{
		Start:    start,
		End:      end,
		KeysOnly: true,
	})
	if err != nil {
		return nil, err
	}

	hasCur, err := iter.Next()
	if err != nil {
		return nil, stderrors.Join(err, iter.Close())
	}
	var curKey []byte
	if hasCur {
		curKey = iter.Key()
	}

	var witnesses map[cid.Cid][]byte
	for _, b := range blocks {
		if !b.CID.Defined() {
			continue
		}
		if !hasCur {
			break
		}
		p := append(keys.NewBlockCIDToDocIDKey(b.CIDStr, "").Bytes(), '/')
		if bytes.Compare(curKey, p) < 0 {
			hasCur, err = iter.Seek(p)
			if err != nil {
				return nil, stderrors.Join(err, iter.Close())
			}
			if !hasCur {
				break
			}
			curKey = iter.Key()
		}
		for hasCur && bytes.HasPrefix(curKey, p) {
			if len(curKey) > len(p) {
				if _, isExcluded := excluded[string(curKey)]; !isExcluded {
					if witnesses == nil {
						witnesses = make(map[cid.Cid][]byte)
					}
					witnesses[b.CID] = bytes.Clone(curKey)
					break
				}
			}
			hasCur, err = iter.Next()
			if err != nil {
				return nil, stderrors.Join(err, iter.Close())
			}
			if hasCur {
				curKey = iter.Key()
			}
		}
	}

	if err := iter.Close(); err != nil {
		return nil, err
	}
	return witnesses, nil
}
