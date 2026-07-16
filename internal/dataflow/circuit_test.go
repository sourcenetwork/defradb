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

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/sourcenetwork/defradb/internal/core"
)

func TestCircuitStepUpdatesBranchedTraces(t *testing.T) {
	const (
		authorSource  SourceID = "authors"
		bookSource    SourceID = "books"
		authorBase    TraceID  = "authors-by-doc-id"
		bookBase      TraceID  = "books-by-doc-id"
		booksByAuthor TraceID  = "books-by-author"
	)

	projectByDocumentID := Transform{Fn: func(entry Entry) (Entry, bool) {
		entry.Key = entry.DocID
		return entry, true
	}}
	rekeyBook := Transform{Fn: func(entry Entry) (Entry, bool) {
		if entry.Sign == Remove {
			entry.Key = []byte("author-old")
		} else {
			entry.Key = []byte("author-new")
		}
		return entry, true
	}}

	circuit := Circuit{
		Nodes: map[NodeID]Node{
			"project-author":  projectByDocumentID,
			"author-base":     Arrange{Trace: authorBase},
			"project-book":    projectByDocumentID,
			"book-base":       Arrange{Trace: bookBase},
			"rekey-book":      rekeyBook,
			"books-by-author": Arrange{Trace: booksByAuthor},
		},
		Inputs: map[SourceID][]NodeID{
			authorSource: {"project-author"},
			bookSource:   {"project-book"},
		},
		Edges: map[NodeID][]NodeID{
			"project-author": {"author-base"},
			"project-book":   {"book-base", "rekey-book"},
			"rekey-book":     {"books-by-author"},
		},
		Order: []NodeID{
			"project-author",
			"author-base",
			"project-book",
			"book-base",
			"rekey-book",
			"books-by-author",
		},
	}

	oldBook := Entry{
		Key: []byte("book-9"), DocID: []byte("book-9"), DocShortID: 9,
		Row: core.Doc{Fields: core.DocFields{"old book"}}, Sign: Add,
	}
	store := newMemoryStateStore()
	store.seed(bookBase, oldBook)
	oldArrangedBook := oldBook
	oldArrangedBook.Key = []byte("author-old")
	store.seed(booksByAuthor, oldArrangedBook)

	removeBook := oldBook
	removeBook.Sign = Remove
	updatedBook := Entry{
		Key: []byte("ignored"), DocID: []byte("book-9"), DocShortID: 9,
		Row: core.Doc{Fields: core.DocFields{"updated book"}}, Sign: Add,
	}
	newBook := Entry{
		Key: []byte("ignored"), DocID: []byte("book-3"), DocShortID: 3,
		Row: core.Doc{Fields: core.DocFields{"new book"}}, Sign: Add,
	}
	author := Entry{
		Key: []byte("ignored"), DocID: []byte("author-new"), DocShortID: 5,
		Row: core.Doc{Fields: core.DocFields{"new author"}}, Sign: Add,
	}

	err := circuit.Step(context.Background(), map[SourceID]Delta{
		authorSource: {Entries: []Entry{author}},
		bookSource:   {Entries: []Entry{updatedBook, removeBook, newBook}},
	}, store)
	if err != nil {
		t.Fatalf("step failed: %v", err)
	}

	assertStored(t, store, authorBase, []byte("author-new"), 5, true, "author-new")
	assertStored(t, store, bookBase, []byte("book-9"), 9, true, "book-9")
	assertStored(t, store, booksByAuthor, []byte("author-old"), 9, false, "")
	assertStored(t, store, booksByAuthor, []byte("author-new"), 9, true, "book-9")

	iterator := store.Scan(booksByAuthor, []byte("author-new"))
	defer iterator.Close()
	var docShortIDs []uint64
	for {
		ok, err := iterator.Next()
		if err != nil {
			t.Fatalf("scan failed: %v", err)
		}
		if !ok {
			break
		}
		docShortIDs = append(docShortIDs, iterator.Value().DocShortID)
	}
	if !reflect.DeepEqual(docShortIDs, []uint64{3, 9}) {
		t.Fatalf("unexpected scan order: %v", docShortIDs)
	}

	updatedBook.DocID[0] = 'X'
	stored, ok, err := store.Get(bookBase, []byte("book-9"), 9)
	if err != nil || !ok || string(stored.DocID) != "book-9" {
		t.Fatalf("store retained caller-owned bytes: entry=%#v found=%v err=%v", stored, ok, err)
	}
}

func TestCircuitStepPropagatesContextAndNodeErrors(t *testing.T) {
	t.Run("context", func(t *testing.T) {
		called := false
		circuit := oneNodeCircuit(nodeFunc(func(context.Context, Delta, StateStore) (Delta, error) {
			called = true
			return Delta{}, nil
		}))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := circuit.Step(ctx, map[SourceID]Delta{"source": {}}, newMemoryStateStore())
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected canceled context, got %v", err)
		}
		if called {
			t.Fatal("node was called after cancellation")
		}
	})

	t.Run("node error", func(t *testing.T) {
		failure := errors.New("transform failed")
		laterCalled := false
		circuit := Circuit{
			Nodes: map[NodeID]Node{
				"node": nodeFunc(func(context.Context, Delta, StateStore) (Delta, error) {
					return Delta{}, failure
				}),
				"later": nodeFunc(func(context.Context, Delta, StateStore) (Delta, error) {
					laterCalled = true
					return Delta{}, nil
				}),
			},
			Inputs: map[SourceID][]NodeID{"source": {"node"}},
			Edges:  map[NodeID][]NodeID{"node": {"later"}},
			Order:  []NodeID{"node", "later"},
		}

		err := circuit.Step(context.Background(), map[SourceID]Delta{"source": {}}, newMemoryStateStore())
		if !errors.Is(err, failure) || !strings.Contains(err.Error(), `dataflow node "node"`) {
			t.Fatalf("unexpected node error: %v", err)
		}
		if laterCalled {
			t.Fatal("circuit continued after node error")
		}
	})

	t.Run("state error", func(t *testing.T) {
		failure := errors.New("write failed")
		store := newMemoryStateStore()
		store.applyErr = failure
		_, err := (Arrange{Trace: "trace"}).Step(context.Background(), Delta{Entries: []Entry{{Sign: Add}}}, store)
		if !errors.Is(err, failure) {
			t.Fatalf("unexpected state error: %v", err)
		}
	})
}

func TestCircuitStepRejectsMissingNodes(t *testing.T) {
	node := nodeFunc(func(context.Context, Delta, StateStore) (Delta, error) { return Delta{}, nil })
	tests := map[string]Circuit{
		"order": {
			Nodes: map[NodeID]Node{}, Order: []NodeID{"missing"},
		},
		"source target": {
			Nodes: map[NodeID]Node{"node": node}, Inputs: map[SourceID][]NodeID{"source": {"missing"}},
			Order: []NodeID{"node"},
		},
		"edge target": {
			Nodes: map[NodeID]Node{"node": node}, Edges: map[NodeID][]NodeID{"node": {"missing"}},
			Order: []NodeID{"node"},
		},
	}

	for name, circuit := range tests {
		t.Run(name, func(t *testing.T) {
			err := circuit.Step(context.Background(), nil, newMemoryStateStore())
			if err == nil || !strings.Contains(err.Error(), "missing node") {
				t.Fatalf("expected clear missing-node error, got %v", err)
			}
		})
	}
}

type nodeFunc func(context.Context, Delta, StateStore) (Delta, error)

func (f nodeFunc) Step(ctx context.Context, input Delta, state StateStore) (Delta, error) {
	return f(ctx, input, state)
}

func oneNodeCircuit(node Node) Circuit {
	return Circuit{
		Nodes:  map[NodeID]Node{"node": node},
		Inputs: map[SourceID][]NodeID{"source": {"node"}},
		Order:  []NodeID{"node"},
	}
}

func assertStored(
	t *testing.T,
	store StateStore,
	trace TraceID,
	key []byte,
	docShortID uint64,
	wantFound bool,
	wantDocID string,
) {
	t.Helper()
	entry, found, err := store.Get(trace, key, docShortID)
	if err != nil {
		t.Fatalf("get failed: %v", err)
	}
	if found != wantFound || found && string(entry.DocID) != wantDocID {
		t.Fatalf("unexpected trace entry: entry=%#v found=%v", entry, found)
	}
}

type memoryTraceKey struct {
	trace      TraceID
	key        string
	docShortID uint64
}

type stagedEntry struct {
	entry   Entry
	removed bool
}

type memoryStateStore struct {
	snapshot map[memoryTraceKey]Entry
	staged   map[memoryTraceKey]stagedEntry
	applyErr error
}

func newMemoryStateStore() *memoryStateStore {
	return &memoryStateStore{
		snapshot: map[memoryTraceKey]Entry{},
		staged:   map[memoryTraceKey]stagedEntry{},
	}
}

func (s *memoryStateStore) seed(trace TraceID, entry Entry) {
	s.snapshot[traceKey(trace, entry)] = cloneEntryBytes(entry)
}

func (s *memoryStateStore) Get(
	trace TraceID,
	key []byte,
	docShortID uint64,
) (Entry, bool, error) {
	lookup := memoryTraceKey{trace: trace, key: string(key), docShortID: docShortID}
	if staged, ok := s.staged[lookup]; ok {
		if staged.removed {
			return Entry{}, false, nil
		}
		return cloneEntryBytes(staged.entry), true, nil
	}
	entry, ok := s.snapshot[lookup]
	return cloneEntryBytes(entry), ok, nil
}

func (s *memoryStateStore) Scan(trace TraceID, key []byte) Iterator {
	byID := map[uint64]Entry{}
	for lookup, entry := range s.snapshot {
		if lookup.trace == trace && lookup.key == string(key) {
			byID[lookup.docShortID] = cloneEntryBytes(entry)
		}
	}
	for lookup, staged := range s.staged {
		if lookup.trace != trace || lookup.key != string(key) {
			continue
		}
		if staged.removed {
			delete(byID, lookup.docShortID)
		} else {
			byID[lookup.docShortID] = cloneEntryBytes(staged.entry)
		}
	}
	entries := make([]Entry, 0, len(byID))
	for _, entry := range byID {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].DocShortID < entries[j].DocShortID })
	return &memoryIterator{entries: entries, index: -1}
}

func (s *memoryStateStore) Apply(trace TraceID, entry Entry) error {
	if s.applyErr != nil {
		return s.applyErr
	}
	lookup := traceKey(trace, entry)
	switch entry.Sign {
	case Add:
		s.staged[lookup] = stagedEntry{entry: cloneEntryBytes(entry)}
	case Remove:
		s.staged[lookup] = stagedEntry{removed: true}
	default:
		return errors.New("invalid sign")
	}
	return nil
}

func traceKey(trace TraceID, entry Entry) memoryTraceKey {
	return memoryTraceKey{trace: trace, key: string(entry.Key), docShortID: entry.DocShortID}
}

func cloneEntryBytes(entry Entry) Entry {
	entry.Key = append([]byte(nil), entry.Key...)
	entry.DocID = append([]byte(nil), entry.DocID...)
	return entry
}

type memoryIterator struct {
	entries []Entry
	index   int
}

func (i *memoryIterator) Next() (bool, error) {
	i.index++
	return i.index < len(i.entries), nil
}

func (i *memoryIterator) Value() Entry {
	if i.index < 0 || i.index >= len(i.entries) {
		return Entry{}
	}
	return cloneEntryBytes(i.entries[i.index])
}

func (i *memoryIterator) Close() error { return nil }
