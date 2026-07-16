// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package dataflow

// TraceID identifies one persistent trace.
type TraceID string

// Iterator walks trace entries in document-short-ID order.
type Iterator interface {
	Next() (bool, error)
	Value() Entry
	Close() error
}

// StateStore presents snapshot reads overlaid with writes staged by the current
// circuit step.
type StateStore interface {
	Get(trace TraceID, key []byte, docShortID uint64) (Entry, bool, error)
	Scan(trace TraceID, key []byte) Iterator
	Apply(trace TraceID, entry Entry) error
}
