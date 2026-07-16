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
	"crypto/rand"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sourcenetwork/corekv"

	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/views"
)

type viewCaptureCoordinator struct {
	gate      sync.RWMutex
	trackedMu sync.RWMutex
	tracked   map[uint32]struct{}

	dirtySequence atomic.Uint64
}

func newViewCaptureCoordinator(
	ctx context.Context,
	rootstore corekv.ReaderWriter,
) (*viewCaptureCoordinator, error) {
	coordinator := &viewCaptureCoordinator{}
	if err := coordinator.seedDirtySequence(ctx, datastore.SystemstoreFrom(rootstore)); err != nil {
		return nil, err
	}
	return coordinator, nil
}

func (c *viewCaptureCoordinator) seedDirtySequence(
	ctx context.Context,
	systemstore corekv.ReaderWriter,
) error {
	iter, err := systemstore.Iterator(ctx, corekv.IterOptions{
		Prefix:   keys.NewViewDirtyPrefix().Bytes(),
		KeysOnly: true,
	})
	if err != nil {
		return fmt.Errorf("scan pending view dirty keys: %w", err)
	}

	var maxSequence uint64
	for {
		hasNext, err := iter.Next()
		if err != nil {
			_ = iter.Close()
			return fmt.Errorf("iterate pending view dirty keys: %w", err)
		}
		if !hasNext {
			break
		}
		key, err := keys.DecodeViewDirtyKey(iter.Key())
		if err != nil {
			_ = iter.Close()
			return fmt.Errorf("decode pending view dirty key: %w", err)
		}
		if key.Sequence > maxSequence {
			maxSequence = key.Sequence
		}
	}
	if err := iter.Close(); err != nil {
		return fmt.Errorf("close pending view dirty iterator: %w", err)
	}
	c.dirtySequence.Store(maxSequence)
	return nil
}

func (c *viewCaptureCoordinator) trackedCollections() map[uint32]struct{} {
	c.trackedMu.RLock()
	defer c.trackedMu.RUnlock()
	return cloneTrackedSet(c.tracked)
}

func (c *viewCaptureCoordinator) publishTracked(tracked map[uint32]struct{}) {
	c.trackedMu.Lock()
	defer c.trackedMu.Unlock()
	c.tracked = cloneTrackedSet(tracked)
}

func (c *viewCaptureCoordinator) commit(txn *Txn, capture captureSnapshot) error {
	if len(capture.documents) == 0 && !capture.changesCompilation {
		return txn.BasicTxn.Commit()
	}

	var publish func()
	if capture.hasPostTracked {
		publish = func() { c.publishTracked(capture.postTracked) }
	}

	var release func()
	if capture.changesCompilation {
		c.gate.Lock()
		release = c.gate.Unlock
	} else {
		c.gate.RLock()
		release = c.gate.RUnlock
	}

	txn.capture.prepareCompletion(release, publish)
	defer txn.capture.complete(false)

	tracked := c.trackedCollections()
	if len(capture.postTracked) > 0 && tracked == nil {
		tracked = make(map[uint32]struct{}, len(capture.postTracked))
	}
	for collectionShortID := range capture.postTracked {
		tracked[collectionShortID] = struct{}{}
	}

	documents := make([]capturedDocument, 0, len(capture.documents))
	for _, document := range capture.documents {
		if _, ok := tracked[document.collectionShortID]; ok {
			documents = append(documents, document)
		}
	}
	if uint64(len(documents)) > math.MaxUint32 {
		return fmt.Errorf("view dirty capture group exceeds uint32 size")
	}

	ctx := context.Background()
	if len(documents) != 0 {
		captureGroupID, err := newViewControlID()
		if err != nil {
			return err
		}
		sequence := c.dirtySequence.Add(1)
		timestamp := time.Now().UnixMilli()
		for ordinal, document := range documents {
			value, err := views.EncodeDirtyEntry(views.DirtyEntry{
				Timestamp:         timestamp,
				CaptureGroupID:    captureGroupID,
				GroupSize:         uint32(len(documents)),
				CollectionShortID: document.collectionShortID,
				DocShortID:        document.docShortID,
				DocID:             []byte(document.docID),
			})
			if err != nil {
				return err
			}
			if err := txn.Systemstore().Set(
				ctx,
				keys.NewViewDirtyKey(sequence, uint64(ordinal)).Bytes(),
				value,
			); err != nil {
				return err
			}
		}
	}

	for _, invalidation := range capture.viewInvalidations {
		value, err := views.EncodeInvalidation(invalidation.invalidation)
		if err != nil {
			return err
		}
		if err := txn.Systemstore().Set(
			ctx,
			keys.NewViewInvalidationKey(invalidation.subjectShortID, invalidation.controlID).Bytes(),
			value,
		); err != nil {
			return err
		}
	}

	err := txn.BasicTxn.Commit()
	txn.capture.complete(err == nil)
	return err
}

func newViewControlID() ([16]byte, error) {
	var id [16]byte
	_, err := rand.Read(id[:])
	if err != nil {
		return [16]byte{}, fmt.Errorf("generate view control ID: %w", err)
	}
	return id, nil
}
