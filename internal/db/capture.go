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
	"bytes"
	"context"
	"sort"
	"sync"

	"github.com/sourcenetwork/defradb/internal/datastore"
	"github.com/sourcenetwork/defradb/internal/views"
)

type capturedDocument struct {
	collectionShortID uint32
	docShortID        uint64
	docID             string
}

type capturedDocumentIdentity struct {
	collectionShortID uint32
	docShortID        uint64
}

type capturedViewInvalidation struct {
	subjectShortID uint32
	controlID      [16]byte
	invalidation   views.Invalidation
}

type captureSnapshot struct {
	documents          []capturedDocument
	changesCompilation bool
	hasPostTracked     bool
	postTracked        map[uint32]struct{}
	viewInvalidations  []capturedViewInvalidation
}

type captureState struct {
	mu sync.Mutex

	writtenDocuments   map[capturedDocumentIdentity]capturedDocument
	changesCompilation bool
	hasPostTracked     bool
	postTracked        map[uint32]struct{}
	viewInvalidations  []capturedViewInvalidation

	release func()
	publish func()
}

func newCaptureState() *captureState {
	return &captureState{}
}

func (c *captureState) recordDocument(document capturedDocument) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.writtenDocuments == nil {
		c.writtenDocuments = make(map[capturedDocumentIdentity]capturedDocument)
	}
	c.writtenDocuments[capturedDocumentIdentity{
		collectionShortID: document.collectionShortID,
		docShortID:        document.docShortID,
	}] = document
}

func (c *captureState) recordCompilationChange() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.changesCompilation = true
}

// setPostTracked is the definition-publication seam. Phase 4 keeps the
// production set empty; the view lifecycle will provide real sets in Phase 6.
func (c *captureState) setPostTracked(tracked map[uint32]struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.changesCompilation = true
	c.hasPostTracked = true
	c.postTracked = cloneTrackedSet(tracked)
}

// addViewInvalidation records a definition invalidation for atomic staging by
// the owner transaction.
func (c *captureState) addViewInvalidation(invalidation capturedViewInvalidation) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.changesCompilation = true
	invalidation.invalidation.DependencyCursor = append(
		[]byte(nil), invalidation.invalidation.DependencyCursor...,
	)
	c.viewInvalidations = append(c.viewInvalidations, invalidation)
}

func (c *captureState) documents() []capturedDocument {
	return c.snapshot().documents
}

func (c *captureState) snapshot() captureSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()

	documents := make([]capturedDocument, 0, len(c.writtenDocuments))
	for _, document := range c.writtenDocuments {
		documents = append(documents, document)
	}
	sort.Slice(documents, func(i, j int) bool {
		if documents[i].collectionShortID != documents[j].collectionShortID {
			return documents[i].collectionShortID < documents[j].collectionShortID
		}
		if documents[i].docShortID != documents[j].docShortID {
			return documents[i].docShortID < documents[j].docShortID
		}
		return documents[i].docID < documents[j].docID
	})

	invalidations := make([]capturedViewInvalidation, len(c.viewInvalidations))
	for i, invalidation := range c.viewInvalidations {
		invalidation.invalidation.DependencyCursor = append(
			[]byte(nil), invalidation.invalidation.DependencyCursor...,
		)
		invalidations[i] = invalidation
	}
	sort.Slice(invalidations, func(i, j int) bool {
		if invalidations[i].subjectShortID != invalidations[j].subjectShortID {
			return invalidations[i].subjectShortID < invalidations[j].subjectShortID
		}
		return bytes.Compare(invalidations[i].controlID[:], invalidations[j].controlID[:]) < 0
	})

	return captureSnapshot{
		documents:          documents,
		changesCompilation: c.changesCompilation,
		hasPostTracked:     c.hasPostTracked,
		postTracked:        cloneTrackedSet(c.postTracked),
		viewInvalidations:  invalidations,
	}
}

func (c *captureState) prepareCompletion(release, publish func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.release = release
	c.publish = publish
}

func (c *captureState) complete(committed bool) {
	c.mu.Lock()
	release := c.release
	publish := c.publish
	c.release = nil
	c.publish = nil
	c.mu.Unlock()

	if release == nil {
		return
	}
	defer release()
	if committed && publish != nil {
		publish()
	}
}

func recordDocumentWrite(
	ctx context.Context,
	collectionShortID uint32,
	docShortID uint64,
	docID string,
) {
	txn, ok := datastore.CtxTryGetTxn(ctx)
	if !ok {
		return
	}
	dbTxn, ok := txn.(*Txn)
	if !ok {
		return
	}
	dbTxn.capture.recordDocument(capturedDocument{
		collectionShortID: collectionShortID,
		docShortID:        docShortID,
		docID:             docID,
	})
}

func recordViewCompilationChange(ctx context.Context) {
	txn, ok := datastore.CtxTryGetTxn(ctx)
	if !ok {
		return
	}
	dbTxn, ok := txn.(*Txn)
	if !ok {
		return
	}
	dbTxn.capture.recordCompilationChange()
}

func cloneTrackedSet(tracked map[uint32]struct{}) map[uint32]struct{} {
	if tracked == nil {
		return nil
	}
	result := make(map[uint32]struct{}, len(tracked))
	for collectionShortID := range tracked {
		result[collectionShortID] = struct{}{}
	}
	return result
}
