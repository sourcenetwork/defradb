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
	"sync"
	"sync/atomic"

	"github.com/ipfs/go-cid"

	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/db/id"
)

// blockOwnerLocks coordinates concurrent block-owner edge additions with concurrent
// history pruning.
//
// Global lock order is strictly:
//
//	docMergeQueue -> lockSet -> blockOwnerLocks.mu -> Badger Commit.
//
// Transactions that attach owner edges only hold mu momentarily to update inFlight
// and ownerAddSeq (never across Commit or lockSet), while purgeChunk holds mu around
// non-composite block deletion re-verification and Commit.
type blockOwnerLocks struct {
	mu          sync.Mutex
	inFlight    map[cid.Cid]int
	ownerAddSeq atomic.Uint64
}

func newBlockOwnerLocks() *blockOwnerLocks {
	return &blockOwnerLocks{
		inFlight: make(map[cid.Cid]int),
	}
}

func (l *blockOwnerLocks) pin(blockCID cid.Cid) {
	if !blockCID.Defined() {
		return
	}
	l.mu.Lock()
	l.inFlight[blockCID]++
	l.mu.Unlock()
}

func (l *blockOwnerLocks) unpin(blockCID cid.Cid, committed bool) {
	if !blockCID.Defined() {
		return
	}
	l.mu.Lock()
	if committed {
		l.ownerAddSeq.Add(1)
	}
	if n := l.inFlight[blockCID]; n <= 1 {
		delete(l.inFlight, blockCID)
	} else {
		l.inFlight[blockCID] = n - 1
	}
	l.mu.Unlock()
}

// txnBlockOwnerPins tracks the deduplicated set of block CIDs pinned by one write
// transaction (shared across explicit child Txn clones via pointer).
type txnBlockOwnerPins struct {
	mu       sync.Mutex
	pinned   map[cid.Cid]struct{}
	released bool
}

func (p *txnBlockOwnerPins) pin(locks *blockOwnerLocks, blockCID cid.Cid) {
	if p == nil || locks == nil || !blockCID.Defined() {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.released {
		return
	}
	if _, already := p.pinned[blockCID]; already {
		return
	}
	if p.pinned == nil {
		p.pinned = make(map[cid.Cid]struct{}, 4)
	}
	p.pinned[blockCID] = struct{}{}
	locks.pin(blockCID)
}

func (p *txnBlockOwnerPins) release(locks *blockOwnerLocks, committed bool) {
	if p == nil || locks == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.released {
		return
	}
	p.released = true
	for blockCID := range p.pinned {
		locks.unpin(blockCID, committed)
	}
	p.pinned = nil
}

func pinOwnedBlockInCtx(ctx context.Context, blockCID cid.Cid) {
	if !blockCID.Defined() {
		return
	}
	rawTxn, ok := datastore.CtxTryGetTxn(ctx)
	if !ok {
		return
	}
	txn, ok := rawTxn.(*Txn)
	if !ok || txn.db == nil {
		return
	}
	txn.ownerPins.pin(txn.db.blockOwnerLocks, blockCID)
}

func setBlockDocIDMappingWithPin(ctx context.Context, blockCID cid.Cid, docID string) error {
	if !blockCID.Defined() || docID == "" {
		return nil
	}
	pinOwnedBlockInCtx(ctx, blockCID)
	return id.SetBlockDocIDMapping(ctx, blockCID, docID)
}
