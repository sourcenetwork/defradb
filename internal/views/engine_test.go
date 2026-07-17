// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package views

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/request"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/defradb/internal/dataflow"
	"github.com/sourcenetwork/defradb/internal/keys"
	"github.com/sourcenetwork/defradb/internal/query/semantics"
	"github.com/sourcenetwork/immutable"
)

type engineDocRef struct {
	collection uint32
	document   uint64
}

type engineMemoryReader struct {
	values    map[string][]byte
	docs      map[engineDocRef]core.Doc
	readDelay time.Duration
}

func newEngineMemoryReader() *engineMemoryReader {
	return &engineMemoryReader{values: map[string][]byte{}, docs: map[engineDocRef]core.Doc{}}
}

func (r *engineMemoryReader) Get(_ context.Context, key []byte) ([]byte, bool, error) {
	value, found := r.values[string(key)]
	return bytes.Clone(value), found, nil
}

func (r *engineMemoryReader) Scan(_ context.Context, prefix []byte) (StepIterator, error) {
	items := make([]rawPair, 0)
	for key, value := range r.values {
		if bytes.HasPrefix([]byte(key), prefix) {
			items = append(items, rawPair{key: []byte(key), value: bytes.Clone(value)})
		}
	}
	sort.Slice(items, func(i, j int) bool { return bytes.Compare(items[i].key, items[j].key) < 0 })
	return &engineMemoryIterator{items: items}, nil
}

func (r *engineMemoryReader) ScanRange(_ context.Context, start, end []byte) (StepIterator, error) {
	items := make([]rawPair, 0)
	for key, value := range r.values {
		rawKey := []byte(key)
		if bytes.Compare(rawKey, start) >= 0 && (len(end) == 0 || bytes.Compare(rawKey, end) < 0) {
			items = append(items, rawPair{key: rawKey, value: bytes.Clone(value)})
		}
	}
	sort.Slice(items, func(i, j int) bool { return bytes.Compare(items[i].key, items[j].key) < 0 })
	return &engineMemoryIterator{items: items}, nil
}

func (r *engineMemoryReader) ReadDocument(
	_ context.Context,
	collectionShortID uint32,
	docShortID uint64,
) (core.Doc, bool, error) {
	if r.readDelay > 0 {
		time.Sleep(r.readDelay)
	}
	doc, found := r.docs[engineDocRef{collection: collectionShortID, document: docShortID}]
	if !found {
		return core.Doc{}, false, nil
	}
	return doc.Clone(), true, nil
}

func (r *engineMemoryReader) apply(result StepResult) {
	for _, mutation := range result.Mutations {
		if mutation.Delete {
			delete(r.values, string(mutation.Key))
		} else {
			r.values[string(mutation.Key)] = bytes.Clone(mutation.Value)
		}
	}
}

type engineMemoryIterator struct {
	items   []rawPair
	index   int
	current rawPair
	closed  bool
}

func (i *engineMemoryIterator) Next() (bool, error) {
	if i.closed || i.index == len(i.items) {
		return false, nil
	}
	i.current = i.items[i.index]
	i.index++
	return true, nil
}

func (i *engineMemoryIterator) Key() []byte   { return i.current.key }
func (i *engineMemoryIterator) Value() []byte { return i.current.value }
func (i *engineMemoryIterator) Close() error  { i.closed = true; return nil }

type engineTrackingReader struct {
	*engineMemoryReader
	nextCalls  map[string]int
	closeCalls map[string]int
	closeErrs  map[string]error
	onNext     map[string]func(int)
	scanItems  map[string][]rawPair
}

func newEngineTrackingReader() *engineTrackingReader {
	return &engineTrackingReader{
		engineMemoryReader: newEngineMemoryReader(),
		nextCalls:          make(map[string]int),
		closeCalls:         make(map[string]int),
		closeErrs:          make(map[string]error),
		onNext:             make(map[string]func(int)),
		scanItems:          make(map[string][]rawPair),
	}
}

func (r *engineTrackingReader) Scan(ctx context.Context, prefix []byte) (StepIterator, error) {
	name := string(prefix)
	var iterator StepIterator
	if items, ok := r.scanItems[name]; ok {
		iterator = &engineMemoryIterator{items: items}
	} else {
		var err error
		iterator, err = r.engineMemoryReader.Scan(ctx, prefix)
		if err != nil {
			return nil, err
		}
	}
	return &engineTrackingIterator{StepIterator: iterator, reader: r, prefix: name}, nil
}

type engineTrackingIterator struct {
	StepIterator
	reader *engineTrackingReader
	prefix string
}

func (i *engineTrackingIterator) Next() (bool, error) {
	i.reader.nextCalls[i.prefix]++
	if hook := i.reader.onNext[i.prefix]; hook != nil {
		hook(i.reader.nextCalls[i.prefix])
	}
	return i.StepIterator.Next()
}

func (i *engineTrackingIterator) Close() error {
	i.reader.closeCalls[i.prefix]++
	return errors.Join(i.StepIterator.Close(), i.reader.closeErrs[i.prefix])
}

func TestStagedOverlayGetScanReplacementDeleteOrder(t *testing.T) {
	ctx := context.Background()
	reader := newEngineMemoryReader()
	reader.values["/x/a"] = []byte("old-a")
	reader.values["/x/c"] = []byte("old-c")
	overlay := newStagedOverlay(reader)

	require.NoError(t, overlay.put(ctx, []byte("/x/a"), []byte("new-a")))
	require.NoError(t, overlay.delete(ctx, []byte("/x/c")))
	require.NoError(t, overlay.put(ctx, []byte("/x/b"), []byte("new-b")))

	value, found, err := overlay.get(ctx, []byte("/x/a"))
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []byte("new-a"), value)
	_, found, err = overlay.get(ctx, []byte("/x/c"))
	require.NoError(t, err)
	require.False(t, found)

	pairs, err := overlay.scan(ctx, []byte("/x/"))
	require.NoError(t, err)
	require.Equal(t, []rawPair{
		{key: []byte("/x/a"), value: []byte("new-a")},
		{key: []byte("/x/b"), value: []byte("new-b")},
	}, pairs)

	mutations, cost := overlay.export()
	require.Equal(t, []string{"/x/a", "/x/b", "/x/c"}, []string{
		string(mutations[0].Key), string(mutations[1].Key), string(mutations[2].Key),
	})
	require.Equal(t, len("/x/a")+len("new-a")+len("/x/b")+len("new-b")+len("/x/c"), cost)
}

func TestStagedOverlayScanCoalescesAdjacentSnapshotVersions(t *testing.T) {
	reader := newEngineTrackingReader()
	prefix := []byte("/x/")
	reader.scanItems[string(prefix)] = []rawPair{
		{key: []byte("/x/a"), value: []byte("old")},
		{key: []byte("/x/a"), value: []byte("new")},
	}
	overlay := newStagedOverlay(reader)
	var visited []rawPair

	err := overlay.scanPrefix(context.Background(), prefix, time.Time{}, func(pair rawPair) (bool, error) {
		visited = append(visited, pair)
		return true, nil
	})
	require.NoError(t, err)
	require.Equal(t, []rawPair{{key: []byte("/x/a"), value: []byte("new")}}, visited)
	require.Equal(t, 1, reader.closeCalls[string(prefix)])
}

func TestUnitRunnerRollsBackNonFittingChild(t *testing.T) {
	ctx := context.Background()
	overlay := newStagedOverlay(newEngineMemoryReader())
	runner := unitRunner{ctx: ctx, overlay: overlay, budget: StepBudget{MaxBytes: 8}}
	applied, err := runner.run(unitIdentity{kind: "test"}, func(child *stagedOverlay) error {
		return child.put(ctx, []byte("a"), []byte("1234567"))
	})
	require.NoError(t, err)
	require.True(t, applied)

	applied, err = runner.run(unitIdentity{kind: "test"}, func(child *stagedOverlay) error {
		return child.put(ctx, []byte("b"), []byte("too-large"))
	})
	require.NoError(t, err)
	require.False(t, applied)
	mutations, cost := overlay.export()
	require.Equal(t, 8, cost)
	require.Equal(t, []Mutation{{Key: []byte("a"), Value: []byte("1234567")}}, mutations)
}

func TestTraceStoreScanUsesStagedStateInDocumentShortIDOrder(t *testing.T) {
	ctx := context.Background()
	reader := newEngineMemoryReader()
	putTrace := func(docShortID uint64, name string) {
		key := keys.NewViewTraceKey(4, 2, []byte("trace"), []byte("group"), docShortID).Bytes()
		value, err := EncodeTraceRecord(TraceRecord{
			DocID: []byte(name),
			Row:   core.Doc{Fields: core.DocFields{name}},
		})
		require.NoError(t, err)
		reader.values[string(key)] = value
	}
	putTrace(2, "two")
	putTrace(1, "one")
	overlay := newStagedOverlay(reader)
	state := traceStore{ctx: ctx, viewShortID: 4, epoch: 2, overlay: overlay}
	require.NoError(t, state.Apply("trace", dataflow.Entry{
		Key: []byte("group"), DocID: []byte("one-new"), DocShortID: 1,
		Row: core.Doc{Fields: core.DocFields{"one-new"}}, Sign: dataflow.Add,
	}))
	require.NoError(t, state.Apply("trace", dataflow.Entry{
		Key: []byte("group"), DocID: []byte("two"), DocShortID: 2, Sign: dataflow.Remove,
	}))
	require.NoError(t, state.Apply("trace", dataflow.Entry{
		Key: []byte("group"), DocID: []byte("three"), DocShortID: 3,
		Row: core.Doc{Fields: core.DocFields{"three"}}, Sign: dataflow.Add,
	}))

	iterator := state.Scan("trace", []byte("group"))
	var ids []uint64
	var names []string
	for {
		next, err := iterator.Next()
		require.NoError(t, err)
		if !next {
			break
		}
		ids = append(ids, iterator.Value().DocShortID)
		names = append(names, string(iterator.Value().DocID))
	}
	require.NoError(t, iterator.Close())
	require.Equal(t, []uint64{1, 3}, ids)
	require.Equal(t, []string{"one-new", "three"}, names)
}

func TestDrainStepRejectsCorruptDirtyGroup(t *testing.T) {
	reader := newEngineMemoryReader()
	plan := engineRunnablePlan(t, 10)
	id := [16]byte{1}
	enginePutDirty(t, reader, 1, 0, DirtyEntry{
		CaptureGroupID: id, GroupSize: 2, CollectionShortID: 7, DocShortID: 1, DocID: []byte("doc-1"),
	})

	result, err := DrainStep(context.Background(), StepRequest{Reader: reader, Plans: []RunnablePlan{plan}})
	require.ErrorIs(t, err, ErrCorruptViewState)
	require.Empty(t, result.Mutations)
}

func TestDrainStepRejectsDirtyEntryPastDeclaredGroupSize(t *testing.T) {
	reader := newEngineMemoryReader()
	plan := engineRunnablePlan(t, 10)
	for ordinal := uint64(0); ordinal < 2; ordinal++ {
		enginePutDirty(t, reader, 1, ordinal, DirtyEntry{
			CaptureGroupID: [16]byte{1}, GroupSize: 1, CollectionShortID: 7,
			DocShortID: ordinal + 1, DocID: []byte(fmt.Sprintf("doc-%d", ordinal+1)),
		})
	}

	result, err := DrainStep(context.Background(), StepRequest{Reader: reader, Plans: []RunnablePlan{plan}})
	require.ErrorIs(t, err, ErrCorruptViewState)
	require.Empty(t, result.Mutations)
}

func TestDrainStepRejectsMismatchedTraceDocumentIdentity(t *testing.T) {
	reader := newEngineMemoryReader()
	runnable := engineRunnablePlan(t, 10)
	reader.docs[engineDocRef{collection: 7, document: 1}] = engineDocument("doc-1", "new", "ignored")
	enginePutSingleDirty(t, reader, 1, 1, "doc-1")
	traceKey := keys.NewViewTraceKey(10, 1, []byte(rootBaseTraceID), []byte("doc-1"), 1).Bytes()
	traceValue, err := EncodeTraceRecord(TraceRecord{
		DocID: []byte("other-doc"),
		Row:   engineDocument("doc-1", "old", "ignored"),
	})
	require.NoError(t, err)
	reader.values[string(traceKey)] = traceValue

	result, err := DrainStep(context.Background(), StepRequest{Reader: reader, Plans: []RunnablePlan{runnable}})
	require.ErrorIs(t, err, ErrCorruptViewState)
	var attributed *ViewStepError
	require.ErrorAs(t, err, &attributed)
	require.Equal(t, runnable.ViewShortID, attributed.ViewShortID)
	require.Empty(t, result.Mutations)
	require.Zero(t, result.CompletedEntries)
	require.Equal(t, traceValue, reader.values[string(traceKey)])
	require.Contains(t, reader.values, string(keys.NewViewDirtyKey(1, 0).Bytes()))
}

func TestDrainStepBoundsDirtyAndRowWorkScans(t *testing.T) {
	t.Run("dirty", func(t *testing.T) {
		reader := newEngineTrackingReader()
		runnable := engineRunnablePlan(t, 10)
		reader.docs[engineDocRef{collection: 7, document: 1}] = engineDocument("doc-1", "one", "ignored")
		enginePutSingleDirty(t, reader.engineMemoryReader, 1, 1, "doc-1")
		for sequence := uint64(2); sequence <= 100; sequence++ {
			enginePutSingleDirty(t, reader.engineMemoryReader, sequence, sequence, fmt.Sprintf("doc-%d", sequence))
		}

		result, err := DrainStep(context.Background(), StepRequest{
			Reader: reader,
			Plans:  []RunnablePlan{runnable},
			Budget: StepBudget{MaxEntries: 1},
		})
		require.NoError(t, err)
		require.Equal(t, 1, result.CompletedEntries)
		require.Equal(t, 3, reader.nextCalls[string(keys.NewViewDirtyPrefix().Bytes())])
		require.Equal(t, 1, reader.closeCalls[string(keys.NewViewDirtyPrefix().Bytes())])
	})

	t.Run("row work", func(t *testing.T) {
		reader := newEngineTrackingReader()
		runnable := engineRunnablePlan(t, 10)
		for index := 0; index < 100; index++ {
			key := keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, []byte(fmt.Sprintf("row-%03d", index))).Bytes()
			reader.values[string(key)] = []byte{}
		}

		result, err := DrainStep(context.Background(), StepRequest{
			Reader: reader,
			Plans:  []RunnablePlan{runnable},
			Budget: StepBudget{MaxEntries: 1},
		})
		require.NoError(t, err)
		require.Equal(t, 1, result.CompletedEntries)
		require.Equal(t, 2, reader.nextCalls[string(keys.NewViewWorkKindPrefix(10, 1, keys.ViewWorkRow).Bytes())])
		require.Equal(t, 1, reader.closeCalls[string(keys.NewViewWorkKindPrefix(10, 1, keys.ViewWorkRow).Bytes())])
	})
}

func TestDrainStepRowWorkDeadlineStopsBetweenIteratorReads(t *testing.T) {
	reader := newEngineTrackingReader()
	runnable := engineRunnablePlan(t, 10)
	for index := 0; index < 10; index++ {
		key := keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, []byte(fmt.Sprintf("row-%03d", index))).Bytes()
		reader.values[string(key)] = []byte{}
	}
	prefix := string(keys.NewViewWorkKindPrefix(10, 1, keys.ViewWorkRow).Bytes())
	deadline := time.Now().Add(100 * time.Millisecond)
	reader.onNext[prefix] = func(call int) {
		if call == 1 {
			time.Sleep(time.Until(deadline) + time.Millisecond)
		}
	}

	result, err := DrainStep(context.Background(), StepRequest{
		Reader: reader,
		Plans:  []RunnablePlan{runnable},
		Budget: StepBudget{MaxEntries: 10, SoftDeadline: deadline},
	})
	require.NoError(t, err)
	require.Empty(t, result.Mutations)
	require.Zero(t, result.CompletedEntries)
	require.Equal(t, 1, reader.nextCalls[prefix])
	require.Equal(t, 1, reader.closeCalls[prefix])
}

func TestDrainStepIteratorCloseErrorsDiscardResults(t *testing.T) {
	closeErr := errors.New("close failed")
	t.Run("dirty discovery", func(t *testing.T) {
		reader := newEngineTrackingReader()
		runnable := engineRunnablePlan(t, 10)
		reader.docs[engineDocRef{collection: 7, document: 1}] = engineDocument("doc-1", "one", "ignored")
		enginePutSingleDirty(t, reader.engineMemoryReader, 1, 1, "doc-1")
		prefix := string(keys.NewViewDirtyPrefix().Bytes())
		reader.closeErrs[prefix] = closeErr

		result, err := DrainStep(context.Background(), StepRequest{Reader: reader, Plans: []RunnablePlan{runnable}})
		require.ErrorIs(t, err, closeErr)
		require.Empty(t, result.Mutations)
		require.Zero(t, result.CompletedEntries)
		require.Contains(t, reader.values, string(keys.NewViewDirtyKey(1, 0).Bytes()))
	})

	t.Run("row work", func(t *testing.T) {
		reader := newEngineTrackingReader()
		runnable := engineRunnablePlan(t, 10)
		workKey := keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, []byte("row")).Bytes()
		reader.values[string(workKey)] = []byte{}
		prefix := string(keys.NewViewWorkKindPrefix(10, 1, keys.ViewWorkRow).Bytes())
		reader.closeErrs[prefix] = closeErr

		result, err := DrainStep(context.Background(), StepRequest{
			Reader: reader, Plans: []RunnablePlan{runnable}, Budget: StepBudget{MaxEntries: 1},
		})
		require.ErrorIs(t, err, closeErr)
		require.Empty(t, result.Mutations)
		require.Zero(t, result.CompletedEntries)
		require.Contains(t, reader.values, string(workKey))
	})
}

func TestDrainStepAddUpdateDeleteUnprojectedAndReplay(t *testing.T) {
	reader := newEngineMemoryReader()
	runnable := engineRunnablePlan(t, 10)
	request := StepRequest{Reader: reader, Plans: []RunnablePlan{runnable}}
	ref := engineDocRef{collection: 7, document: 1}
	reader.docs[ref] = engineDocument("doc-1", "first", "ignored-1")
	enginePutSingleDirty(t, reader, 1, 1, "doc-1")
	engineDrainToQuiescence(t, reader, request)
	engineRequireRowName(t, reader, runnable, "doc-1", "first")

	reader.docs[ref] = engineDocument("doc-1", "second", "ignored-1")
	enginePutSingleDirty(t, reader, 2, 1, "doc-1")
	engineDrainToQuiescence(t, reader, request)
	engineRequireRowName(t, reader, runnable, "doc-1", "second")
	traceKey := keys.NewViewTraceKey(10, 1, []byte(rootBaseTraceID), []byte("doc-1"), 1).Bytes()
	traceBefore := bytes.Clone(reader.values[string(traceKey)])
	rowKey := keys.NewViewRowKey(10, 1, []byte("doc-1")).Bytes()
	rowBefore := bytes.Clone(reader.values[string(rowKey)])

	reader.docs[ref] = engineDocument("doc-1", "second", "ignored-2")
	enginePutSingleDirty(t, reader, 3, 1, "doc-1")
	engineDrainToQuiescence(t, reader, request)
	require.Equal(t, traceBefore, reader.values[string(traceKey)])
	require.Equal(t, rowBefore, reader.values[string(rowKey)])

	enginePutSingleDirty(t, reader, 4, 1, "doc-1")
	engineDrainToQuiescence(t, reader, request)
	require.Equal(t, traceBefore, reader.values[string(traceKey)])
	require.Equal(t, rowBefore, reader.values[string(rowKey)])

	delete(reader.docs, ref)
	enginePutSingleDirty(t, reader, 5, 1, "doc-1")
	engineDrainToQuiescence(t, reader, request)
	_, found := reader.values[string(traceKey)]
	require.False(t, found)
	_, found = reader.values[string(rowKey)]
	require.False(t, found)
}

func TestDrainStepTwoDependentViewsRetainDirtyUntilBothComplete(t *testing.T) {
	reader := newEngineMemoryReader()
	first := engineRunnablePlan(t, 10)
	second := engineRunnablePlan(t, 20)
	reader.docs[engineDocRef{collection: 7, document: 1}] = engineDocument("doc-1", "Ada", "ignored")
	enginePutSingleDirty(t, reader, 1, 1, "doc-1")
	request := StepRequest{
		Reader: reader,
		Plans:  []RunnablePlan{second, first},
		Budget: StepBudget{MaxEntries: 1},
	}
	dirtyKey := keys.NewViewDirtyKey(1, 0).Bytes()

	firstBatch, err := DrainStep(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, 1, firstBatch.CompletedEntries)
	require.False(t, engineMutationDeletes(firstBatch, dirtyKey))
	reader.apply(firstBatch)
	firstWork := engineDecodeGroupWork(t, reader, first, [16]byte{1})
	require.Equal(t, uint32(1), firstWork.NextOrdinal)
	_, found := reader.values[string(groupWorkKey(second, [16]byte{1}))]
	require.False(t, found)

	secondBatch, err := DrainStep(context.Background(), request)
	require.NoError(t, err)
	require.False(t, engineMutationDeletes(secondBatch, dirtyKey))
	reader.apply(secondBatch)
	secondWork := engineDecodeGroupWork(t, reader, second, [16]byte{1})
	require.Equal(t, uint32(1), secondWork.NextOrdinal)

	ownerBatch, err := DrainStep(context.Background(), request)
	require.NoError(t, err)
	require.False(t, engineMutationDeletes(ownerBatch, dirtyKey))
	reader.apply(ownerBatch)

	markerBatch, err := DrainStep(context.Background(), request)
	require.NoError(t, err)
	require.False(t, engineMutationDeletes(markerBatch, dirtyKey), "final dirty input must outlive dependent cursors")
	require.True(t, engineMutationDeletes(markerBatch, groupWorkKey(second, [16]byte{1})))
	reader.apply(markerBatch)

	finalBatch, err := DrainStep(context.Background(), request)
	require.NoError(t, err)
	require.True(t, engineMutationDeletes(finalBatch, dirtyKey))
	require.True(t, engineMutationDeletes(finalBatch, groupWorkKey(first, [16]byte{1})))
	reader.apply(finalBatch)
	engineDrainToQuiescence(t, reader, request)
	_, found = reader.values[string(dirtyKey)]
	require.False(t, found)
	engineRequireRowName(t, reader, first, "doc-1", "Ada")
	engineRequireRowName(t, reader, second, "doc-1", "Ada")
}

func TestDrainStepHardEntryCursorAndExactByteBudget(t *testing.T) {
	makeReader := func() *engineMemoryReader {
		reader := newEngineMemoryReader()
		reader.docs[engineDocRef{collection: 7, document: 1}] = engineDocument("doc-1", "one", "x")
		reader.docs[engineDocRef{collection: 7, document: 2}] = engineDocument("doc-2", "two", "x")
		id := [16]byte{9}
		enginePutDirty(t, reader, 1, 0, DirtyEntry{
			CaptureGroupID: id, GroupSize: 2, CollectionShortID: 7, DocShortID: 1, DocID: []byte("doc-1"),
		})
		enginePutDirty(t, reader, 1, 1, DirtyEntry{
			CaptureGroupID: id, GroupSize: 2, CollectionShortID: 7, DocShortID: 2, DocID: []byte("doc-2"),
		})
		return reader
	}
	runnable := engineRunnablePlan(t, 10)

	entryReader := makeReader()
	entryRequest := StepRequest{Reader: entryReader, Plans: []RunnablePlan{runnable}, Budget: StepBudget{MaxEntries: 1}}
	entryResult, err := DrainStep(context.Background(), entryRequest)
	require.NoError(t, err)
	require.Equal(t, 1, entryResult.CompletedEntries)
	entryReader.apply(entryResult)
	work := engineDecodeGroupWork(t, entryReader, runnable, [16]byte{9})
	require.Equal(t, uint32(1), work.NextOrdinal)
	require.Contains(t, entryReader.values, string(keys.NewViewDirtyKey(1, 0).Bytes()))
	require.Contains(t, entryReader.values, string(keys.NewViewDirtyKey(1, 1).Bytes()))

	measuredReader := makeReader()
	measured, err := DrainStep(context.Background(), StepRequest{
		Reader: measuredReader, Plans: []RunnablePlan{runnable}, Budget: StepBudget{MaxEntries: 1},
	})
	require.NoError(t, err)
	require.NotZero(t, measured.MutationBytes)

	exactReader := makeReader()
	exact, err := DrainStep(context.Background(), StepRequest{
		Reader: exactReader,
		Plans:  []RunnablePlan{runnable},
		Budget: StepBudget{MaxEntries: 1, MaxBytes: measured.MutationBytes},
	})
	require.NoError(t, err)
	require.Equal(t, measured.Mutations, exact.Mutations)
	require.Equal(t, measured.MutationBytes, exact.MutationBytes)

	smallReader := makeReader()
	tooSmall, err := DrainStep(context.Background(), StepRequest{
		Reader: smallReader,
		Plans:  []RunnablePlan{runnable},
		Budget: StepBudget{MaxEntries: 1, MaxBytes: measured.MutationBytes - 1},
	})
	var oversized *StepUnitTooLargeError
	require.ErrorAs(t, err, &oversized)
	require.Equal(t, measured.MutationBytes, oversized.RequiredBytes)
	require.Empty(t, tooSmall.Mutations)
	require.Zero(t, tooSmall.CompletedEntries)
}

func TestDrainStepDoesNotAssemblePartiallyIngestedGroup(t *testing.T) {
	reader := newEngineMemoryReader()
	runnable := engineRunnablePlan(t, 10)
	reader.docs[engineDocRef{collection: 7, document: 1}] = engineDocument("doc-1", "one", "x")
	reader.docs[engineDocRef{collection: 7, document: 2}] = engineDocument("doc-2", "two", "x")
	groupID := [16]byte{8}
	enginePutDirty(t, reader, 1, 0, DirtyEntry{
		CaptureGroupID: groupID, GroupSize: 2, CollectionShortID: 7,
		DocShortID: 1, DocID: []byte("doc-1"),
	})
	enginePutDirty(t, reader, 1, 1, DirtyEntry{
		CaptureGroupID: groupID, GroupSize: 2, CollectionShortID: 7,
		DocShortID: 2, DocID: []byte("doc-2"),
	})

	result, err := DrainStep(context.Background(), StepRequest{
		Reader: reader,
		Plans:  []RunnablePlan{runnable},
		Budget: StepBudget{MaxEntries: 1},
	})
	require.NoError(t, err)
	require.Equal(t, 1, result.CompletedEntries)
	rowWorkKey := keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, []byte("doc-1")).Bytes()
	require.True(t, engineHasPut(result, rowWorkKey), "the committed transition may queue durable row work")
	require.False(t, engineMutationDeletes(result, rowWorkKey), "partial group ingest must not acknowledge row work")
	require.False(t, engineHasPut(result, keys.NewViewRowKey(10, 1, []byte("doc-1")).Bytes()),
		"partial group ingest must not assemble a row")
}

func TestDrainStepRowWorkPresenceCoalescesAndAssemblyAcknowledgesAtomically(t *testing.T) {
	reader := newEngineMemoryReader()
	runnable := engineRunnablePlan(t, 10)
	reader.docs[engineDocRef{collection: 7, document: 1}] = engineDocument("doc-1", "Ada", "ignored")
	rowWorkKey := keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, []byte("doc-1")).Bytes()
	reader.values[string(rowWorkKey)] = []byte{}
	enginePutSingleDirty(t, reader, 1, 1, "doc-1")

	result, err := DrainStep(context.Background(), StepRequest{Reader: reader, Plans: []RunnablePlan{runnable}})
	require.NoError(t, err)
	seen := 0
	for _, mutation := range result.Mutations {
		if bytes.Equal(mutation.Key, rowWorkKey) {
			seen++
			require.True(t, mutation.Delete)
		}
	}
	require.Equal(t, 1, seen, "presence-keyed work must export one net acknowledgement")
	rowKey := keys.NewViewRowKey(10, 1, []byte("doc-1")).Bytes()
	require.True(t, engineHasPut(result, rowKey), "row put and work delete must share one result")
}

func TestDrainStepModesSeparateTransitionsAndRows(t *testing.T) {
	reader := newEngineMemoryReader()
	first := engineRunnablePlan(t, 10)
	second := engineRunnablePlan(t, 20)
	reader.docs[engineDocRef{collection: 7, document: 1}] = engineDocument("doc-1", "Ada", "ignored")
	enginePutSingleDirty(t, reader, 1, 1, "doc-1")
	transitions := StepRequest{
		Reader: reader,
		Mode:   StepModeTransitionsOnly,
		Plans:  []RunnablePlan{second, first},
	}
	firstWorkKey := keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, []byte("doc-1")).Bytes()
	secondWorkKey := keys.NewViewWorkKey(20, 1, keys.ViewWorkRow, []byte("doc-1")).Bytes()

	transitionResult, err := DrainStep(context.Background(), transitions)
	require.NoError(t, err)
	require.True(t, engineHasPut(transitionResult, firstWorkKey))
	require.True(t, engineHasPut(transitionResult, secondWorkKey))
	require.Empty(t, engineKeysWithPrefixResult(transitionResult, keys.NewViewRowPrefix().Bytes()))
	reader.apply(transitionResult)

	cleanupResult, err := DrainStep(context.Background(), transitions)
	require.NoError(t, err)
	require.True(t, engineMutationDeletes(cleanupResult, keys.NewViewDirtyKey(1, 0).Bytes()))
	require.Empty(t, engineKeysWithPrefixResult(cleanupResult, keys.NewViewRowPrefix().Bytes()))
	reader.apply(cleanupResult)
	require.Empty(t, engineKeysWithPrefix(reader, keys.NewViewDirtyPrefix().Bytes()))
	require.Empty(t, engineKeysWithPrefix(reader, keys.NewViewRowPrefix().Bytes()))

	reader.docs[engineDocRef{collection: 7, document: 2}] = engineDocument("doc-2", "Grace", "ignored")
	enginePutSingleDirty(t, reader, 2, 2, "doc-2")
	newerDirtyKey := keys.NewViewDirtyKey(2, 0).Bytes()
	rowResult, err := DrainStep(context.Background(), StepRequest{
		Reader: reader,
		Mode:   StepModeRowsOnly,
		Plans:  []RunnablePlan{first},
	})
	require.NoError(t, err)
	require.True(t, engineMutationDeletes(rowResult, firstWorkKey))
	require.False(t, engineMutationDeletes(rowResult, secondWorkKey))
	require.False(t, engineMutationDeletes(rowResult, newerDirtyKey))
	require.True(t, engineHasPut(rowResult, keys.NewViewRowKey(10, 1, []byte("doc-1")).Bytes()))
	require.False(t, engineHasPut(rowResult, keys.NewViewRowKey(20, 1, []byte("doc-1")).Bytes()))
	reader.apply(rowResult)
	require.Contains(t, reader.values, string(newerDirtyKey))
	require.Contains(t, reader.values, string(secondWorkKey))
	engineRequireRowName(t, reader, first, "doc-1", "Ada")
}

func TestDrainStepContextCancellationAndSoftDeadline(t *testing.T) {
	reader := newEngineMemoryReader()
	runnable := engineRunnablePlan(t, 10)
	reader.docs[engineDocRef{collection: 7, document: 1}] = engineDocument("doc-1", "Ada", "ignored")
	enginePutSingleDirty(t, reader, 1, 1, "doc-1")
	request := StepRequest{Reader: reader, Plans: []RunnablePlan{runnable}}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	canceled, err := DrainStep(ctx, request)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, canceled.Mutations)

	request.Budget.SoftDeadline = time.Now().Add(-time.Second)
	soft, err := DrainStep(context.Background(), request)
	require.NoError(t, err)
	require.Empty(t, soft.Mutations)
	require.Zero(t, soft.CompletedEntries)
	require.True(t, soft.SoftDeadlineExceeded)
	require.Contains(t, reader.values, string(keys.NewViewDirtyKey(1, 0).Bytes()))

	reader.readDelay = 10 * time.Millisecond
	request.Budget.SoftDeadline = time.Now().Add(time.Millisecond)
	overrun, err := DrainStep(context.Background(), request)
	require.NoError(t, err)
	require.NotEmpty(t, overrun.Mutations)
	require.True(t, overrun.SoftDeadlineExceeded)
}

func TestDrainStepRestartAfterEveryBatchConverges(t *testing.T) {
	reader := newEngineMemoryReader()
	first := engineRunnablePlan(t, 10)
	second := engineRunnablePlan(t, 20)
	for docShortID, name := range map[uint64]string{1: "one", 2: "two", 3: "three"} {
		reader.docs[engineDocRef{collection: 7, document: docShortID}] = engineDocument(
			"doc-"+name,
			name,
			"ignored",
		)
	}
	id := [16]byte{7}
	for ordinal, item := range []struct {
		shortID uint64
		docID   string
	}{{1, "doc-one"}, {2, "doc-two"}, {3, "doc-three"}} {
		enginePutDirty(t, reader, 1, uint64(ordinal), DirtyEntry{
			CaptureGroupID: id, GroupSize: 3, CollectionShortID: 7,
			DocShortID: item.shortID, DocID: []byte(item.docID),
		})
	}
	request := StepRequest{
		Plans:  []RunnablePlan{second, first},
		Budget: StepBudget{MaxEntries: 1},
	}

	for step := 0; step < 100; step++ {
		// Reconstruct the adapter for every call: only committed maps survive.
		restarted := &engineMemoryReader{values: reader.values, docs: reader.docs}
		request.Reader = restarted
		result, err := DrainStep(context.Background(), request)
		require.NoError(t, err)
		if len(result.Mutations) == 0 {
			require.Zero(t, result.CompletedEntries)
			break
		}
		restarted.apply(result)
		if step == 99 {
			t.Fatal("drain did not converge")
		}
	}
	require.Empty(t, engineKeysWithPrefix(reader, keys.NewViewDirtyPrefix().Bytes()))
	require.Empty(t, engineKeysWithPrefix(reader, keys.NewViewWorkPrefix().Bytes()))
	for _, runnable := range []RunnablePlan{first, second} {
		engineRequireRowName(t, reader, runnable, "doc-one", "one")
		engineRequireRowName(t, reader, runnable, "doc-two", "two")
		engineRequireRowName(t, reader, runnable, "doc-three", "three")
	}
}

func TestDrainStepLifecycleStateMismatchAndStepCountOnce(t *testing.T) {
	t.Run("state mismatch", func(t *testing.T) {
		reader := newEngineMemoryReader()
		runnable := engineRunnablePlan(t, 10)
		expected := engineViewState(runnable, 0, 0)
		stored := expected
		stored.StepCount = 1
		enginePutViewState(t, reader, runnable.ViewShortID, stored)
		runnable.State = &expected
		enginePutSingleDirty(t, reader, 1, 1, "doc-1")

		result, err := DrainStep(context.Background(), StepRequest{
			Reader: reader,
			Plans:  []RunnablePlan{runnable},
		})
		require.ErrorIs(t, err, ErrCorruptViewState)
		require.Empty(t, result.Mutations)
		require.Zero(t, result.CompletedEntries)
	})

	t.Run("one proposal increments once", func(t *testing.T) {
		reader := newEngineMemoryReader()
		runnable := engineRunnablePlan(t, 10)
		state := engineViewState(runnable, 0, 0)
		enginePutViewState(t, reader, runnable.ViewShortID, state)
		runnable.State = &state
		reader.docs[engineDocRef{collection: 7, document: 1}] = engineDocument("doc-1", "Ada", "ignored")
		enginePutSingleDirty(t, reader, 1, 1, "doc-1")

		result, err := DrainStep(context.Background(), StepRequest{
			Reader: reader,
			Plans:  []RunnablePlan{runnable},
		})
		require.NoError(t, err)
		require.Greater(t, result.CompletedEntries, 1)
		reader.apply(result)
		updated := engineReadViewState(t, reader, runnable.ViewShortID)
		require.Equal(t, uint64(1), updated.StepCount)
		require.Zero(t, updated.EvaluationErrors)
	})
}

func TestDrainStepLifecycleStateBytesParticipateInUnitFit(t *testing.T) {
	makeReader := func() *engineMemoryReader {
		reader := newEngineMemoryReader()
		reader.docs[engineDocRef{collection: 7, document: 1}] = engineDocument("doc-1", "Ada", "ignored")
		enginePutSingleDirty(t, reader, 1, 1, "doc-1")
		return reader
	}

	phaseFiveReader := makeReader()
	runnable := engineRunnablePlan(t, 10)
	phaseFive, err := DrainStep(context.Background(), StepRequest{
		Reader: phaseFiveReader,
		Plans:  []RunnablePlan{runnable},
		Budget: StepBudget{MaxEntries: 1},
	})
	require.NoError(t, err)

	lifecycleReader := makeReader()
	state := engineViewState(runnable, 0, 0)
	enginePutViewState(t, lifecycleReader, runnable.ViewShortID, state)
	runnable.State = &state
	measured, err := DrainStep(context.Background(), StepRequest{
		Reader: lifecycleReader,
		Plans:  []RunnablePlan{runnable},
		Budget: StepBudget{MaxEntries: 1},
	})
	require.NoError(t, err)
	require.Greater(t, measured.MutationBytes, phaseFive.MutationBytes)

	tooSmall, err := DrainStep(context.Background(), StepRequest{
		Reader: lifecycleReader,
		Plans:  []RunnablePlan{runnable},
		Budget: StepBudget{MaxEntries: 1, MaxBytes: phaseFive.MutationBytes},
	})
	var oversized *StepUnitTooLargeError
	require.ErrorAs(t, err, &oversized)
	require.Equal(t, measured.MutationBytes, oversized.RequiredBytes)
	require.Empty(t, tooSmall.Mutations)
	require.Zero(t, tooSmall.CompletedEntries)
	require.Equal(t, state, engineReadViewState(t, lifecycleReader, runnable.ViewShortID))
	require.Contains(t, lifecycleReader.values, string(keys.NewViewDirtyKey(1, 0).Bytes()))
}

func TestDrainStepOrphanCleanupIsExplicitAndBounded(t *testing.T) {
	reader := newEngineMemoryReader()
	groupID := [16]byte{4}
	for ordinal := uint64(0); ordinal < 2; ordinal++ {
		enginePutDirty(t, reader, 1, ordinal, DirtyEntry{
			CaptureGroupID: groupID, GroupSize: 2, CollectionShortID: 7,
			DocShortID: ordinal + 1, DocID: []byte(fmt.Sprintf("doc-%d", ordinal+1)),
		})
	}

	defaultResult, err := DrainStep(context.Background(), StepRequest{Reader: reader})
	require.ErrorIs(t, err, ErrCorruptViewState)
	require.Empty(t, defaultResult.Mutations)
	require.Len(t, engineKeysWithPrefix(reader, keys.NewViewDirtyPrefix().Bytes()), 2)

	request := StepRequest{
		Reader:             reader,
		AllowOrphanCleanup: true,
		Budget:             StepBudget{MaxEntries: 1},
	}
	first, err := DrainStep(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, 1, first.CompletedEntries)
	require.True(t, engineMutationDeletes(first, keys.NewViewDirtyKey(1, 1).Bytes()))
	require.Empty(t, engineKeysWithPrefixResult(first, keys.NewViewRowPrefix().Bytes()))
	reader.apply(first)

	second, err := DrainStep(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, 1, second.CompletedEntries)
	require.True(t, engineMutationDeletes(second, keys.NewViewDirtyKey(1, 0).Bytes()))
	reader.apply(second)
	require.Empty(t, engineKeysWithPrefix(reader, keys.NewViewDirtyPrefix().Bytes()))
	require.Empty(t, engineKeysWithPrefix(reader, keys.NewViewWorkPrefix().Bytes()))
}

func TestDrainStepRejectsSameSequenceExtraOrdinalWithBoundedDiscovery(t *testing.T) {
	reader := newEngineTrackingReader()
	runnable := engineRunnablePlan(t, 10)
	for ordinal := uint64(0); ordinal < 100; ordinal++ {
		enginePutDirty(t, reader.engineMemoryReader, 1, ordinal, DirtyEntry{
			CaptureGroupID: [16]byte{1}, GroupSize: 1, CollectionShortID: 7,
			DocShortID: ordinal + 1, DocID: []byte(fmt.Sprintf("doc-%d", ordinal+1)),
		})
	}

	result, err := DrainStep(context.Background(), StepRequest{
		Reader: reader,
		Plans:  []RunnablePlan{runnable},
	})
	require.ErrorIs(t, err, ErrCorruptViewState)
	require.Empty(t, result.Mutations)
	require.Equal(t, 3, reader.nextCalls[string(keys.NewViewDirtyPrefix().Bytes())])
}

func TestDrainStepCleanupOwnerSurvivesEpochAdvance(t *testing.T) {
	reader := newEngineMemoryReader()
	runnable := engineRunnablePlan(t, 10)
	runnable.Epoch = 2
	state := engineViewState(runnable, 0, 0)
	state.AbandonedThrough = 1
	enginePutViewState(t, reader, runnable.ViewShortID, state)
	runnable.State = &state
	groupID := [16]byte{5}
	enginePutDirty(t, reader, 1, 0, DirtyEntry{
		CaptureGroupID: groupID, GroupSize: 1, CollectionShortID: 7,
		DocShortID: 1, DocID: []byte("doc-1"),
	})
	oldEpoch := runnable
	oldEpoch.Epoch = 1
	work, err := EncodeGroupWork(GroupWork{
		Sequence: 1, CaptureGroupID: groupID, GroupSize: 1, Phase: GroupWorkCleanup,
	})
	require.NoError(t, err)
	oldWorkKey := groupWorkKey(oldEpoch, groupID)
	reader.values[string(oldWorkKey)] = work

	result, err := DrainStep(context.Background(), StepRequest{
		Reader: reader,
		Plans:  []RunnablePlan{runnable},
	})
	require.NoError(t, err)
	require.True(t, engineMutationDeletes(result, keys.NewViewDirtyKey(1, 0).Bytes()))
	require.True(t, engineMutationDeletes(result, oldWorkKey))
	reader.apply(result)
	require.Equal(t, uint64(1), engineReadViewState(t, reader, runnable.ViewShortID).StepCount)
}
func TestDrainStepCleanupOwnerSurvivesMissingPlan(t *testing.T) {
	reader := newEngineMemoryReader()
	owner := engineRunnablePlan(t, 10)
	groupID := [16]byte{6}
	enginePutDirty(t, reader, 1, 0, DirtyEntry{
		CaptureGroupID: groupID, GroupSize: 1, CollectionShortID: 7,
		DocShortID: 1, DocID: []byte("doc-1"),
	})
	work, err := EncodeGroupWork(GroupWork{
		Sequence: 1, CaptureGroupID: groupID, GroupSize: 1, Phase: GroupWorkCleanup,
	})
	require.NoError(t, err)
	workKey := groupWorkKey(owner, groupID)
	reader.values[string(workKey)] = work

	cleanupOwner := owner
	cleanupOwner.Plan = nil
	result, err := DrainStep(context.Background(), StepRequest{
		Reader: reader, Mode: StepModeTransitionsOnly, AllowOrphanCleanup: true,
		CleanupPlans: []RunnablePlan{cleanupOwner},
	})
	require.NoError(t, err)
	require.True(t, engineMutationDeletes(result, keys.NewViewDirtyKey(1, 0).Bytes()))
	require.True(t, engineMutationDeletes(result, workKey))
}
func TestDrainStepCleanupDiscardsAbandonedIncompleteIngest(t *testing.T) {
	reader := newEngineMemoryReader()
	owner := engineRunnablePlan(t, 10)
	abandoned := engineRunnablePlan(t, 20)
	groupID := [16]byte{7}
	enginePutDirty(t, reader, 1, 0, DirtyEntry{
		CaptureGroupID: groupID, GroupSize: 1, CollectionShortID: 7,
		DocShortID: 1, DocID: []byte("doc-1"),
	})
	ownerValue, err := EncodeGroupWork(GroupWork{
		Sequence: 1, CaptureGroupID: groupID, GroupSize: 1, Phase: GroupWorkCleanup,
	})
	require.NoError(t, err)
	ownerKey := groupWorkKey(owner, groupID)
	reader.values[string(ownerKey)] = ownerValue
	abandonedValue, err := EncodeGroupWork(GroupWork{
		Sequence: 1, CaptureGroupID: groupID, GroupSize: 1, Phase: GroupWorkIngest,
	})
	require.NoError(t, err)
	abandonedKey := groupWorkKey(abandoned, groupID)
	reader.values[string(abandonedKey)] = abandonedValue

	abandonedCleanup := abandoned
	abandonedCleanup.Plan = nil
	result, err := DrainStep(context.Background(), StepRequest{
		Reader: reader, Mode: StepModeTransitionsOnly, Plans: []RunnablePlan{owner},
		CleanupPlans: []RunnablePlan{abandonedCleanup},
	})
	require.NoError(t, err)
	require.True(t, engineMutationDeletes(result, keys.NewViewDirtyKey(1, 0).Bytes()))
	require.True(t, engineMutationDeletes(result, ownerKey))
	require.True(t, engineMutationDeletes(result, abandonedKey))
}
func TestDrainStepCleanupAttributesIncompleteCursorToOffendingView(t *testing.T) {
	reader := newEngineMemoryReader()
	owner := engineRunnablePlan(t, 10)
	offender := engineRunnablePlan(t, 20)
	groupID := [16]byte{8}
	enginePutDirty(t, reader, 1, 0, DirtyEntry{
		CaptureGroupID: groupID, GroupSize: 1, CollectionShortID: 7,
		DocShortID: 1, DocID: []byte("doc-1"),
	})
	ownerValue, err := EncodeGroupWork(GroupWork{
		Sequence: 1, CaptureGroupID: groupID, GroupSize: 1, Phase: GroupWorkCleanup,
	})
	require.NoError(t, err)
	reader.values[string(groupWorkKey(owner, groupID))] = ownerValue
	offenderValue, err := EncodeGroupWork(GroupWork{
		Sequence: 1, CaptureGroupID: groupID, GroupSize: 1, Phase: GroupWorkIngest,
	})
	require.NoError(t, err)
	reader.values[string(groupWorkKey(offender, groupID))] = offenderValue

	result, err := DrainStep(context.Background(), StepRequest{
		Reader: reader, Mode: StepModeTransitionsOnly, Plans: []RunnablePlan{owner, offender},
	})
	var attributed *ViewStepError
	require.ErrorAs(t, err, &attributed)
	require.Equal(t, offender.ViewShortID, attributed.ViewShortID)
	require.ErrorIs(t, err, ErrCorruptViewState)
	require.Empty(t, result.Mutations)
}

func TestDrainStepEvaluationErrorAccounting(t *testing.T) {
	t.Run("row to error and error to row", func(t *testing.T) {
		reader := newEngineMemoryReader()
		runnable := engineRunnablePlan(t, 10)
		state := engineViewState(runnable, 0, 0)
		enginePutViewState(t, reader, runnable.ViewShortID, state)
		runnable.State = &state
		enginePutTraceRecord(t, reader, runnable, 1, "doc-1")
		rowKey := keys.NewViewRowKey(10, 1, []byte("doc-1")).Bytes()
		rowValue, err := EncodeRowOutcome(engineStoreRow(1, "doc-1", "old"))
		require.NoError(t, err)
		reader.values[string(rowKey)] = rowValue
		enginePutRowWork(reader, runnable, "doc-1")
		engineSetFilterError(runnable)

		toError, err := DrainStep(context.Background(), StepRequest{
			Reader: reader, Mode: StepModeRowsOnly, Plans: []RunnablePlan{runnable},
		})
		require.NoError(t, err)
		reader.apply(toError)
		updated := engineReadViewState(t, reader, runnable.ViewShortID)
		require.Equal(t, uint64(1), updated.StepCount)
		require.Equal(t, uint64(1), updated.EvaluationErrors)
		outcome, err := DecodeRowOutcomeStrict(reader.values[string(rowKey)])
		require.NoError(t, err)
		require.NotNil(t, outcome.EvaluationError)

		runnable.State = &updated
		role := runnable.Plan.Roles[rootSourceID]
		role.matcher = nil
		runnable.Plan.Roles[rootSourceID] = role
		enginePutRowWork(reader, runnable, "doc-1")
		toRow, err := DrainStep(context.Background(), StepRequest{
			Reader: reader, Mode: StepModeRowsOnly, Plans: []RunnablePlan{runnable},
		})
		require.NoError(t, err)
		reader.apply(toRow)
		updated = engineReadViewState(t, reader, runnable.ViewShortID)
		require.Equal(t, uint64(2), updated.StepCount)
		require.Zero(t, updated.EvaluationErrors)
	})

	t.Run("error to absent and underflow", func(t *testing.T) {
		makeReader := func(errorCount uint64) (*engineMemoryReader, RunnablePlan) {
			reader := newEngineMemoryReader()
			runnable := engineRunnablePlan(t, 10)
			state := engineViewState(runnable, errorCount, 0)
			enginePutViewState(t, reader, runnable.ViewShortID, state)
			runnable.State = &state
			outcome := RowOutcome{
				DocShortID:      1,
				EvaluationError: &EvaluationError{Code: "test", Path: []string{"root"}},
			}
			encoded, err := EncodeRowOutcome(outcome)
			require.NoError(t, err)
			reader.values[string(keys.NewViewRowKey(10, 1, []byte("doc-1")).Bytes())] = encoded
			enginePutRowWork(reader, runnable, "doc-1")
			return reader, runnable
		}

		reader, runnable := makeReader(1)
		result, err := DrainStep(context.Background(), StepRequest{
			Reader: reader, Mode: StepModeRowsOnly, Plans: []RunnablePlan{runnable},
		})
		require.NoError(t, err)
		reader.apply(result)
		require.Zero(t, engineReadViewState(t, reader, runnable.ViewShortID).EvaluationErrors)

		underflowReader, underflowRunnable := makeReader(0)
		underflow, err := DrainStep(context.Background(), StepRequest{
			Reader: underflowReader, Mode: StepModeRowsOnly, Plans: []RunnablePlan{underflowRunnable},
		})
		require.ErrorIs(t, err, ErrCorruptViewState)
		require.Empty(t, underflow.Mutations)
		require.Zero(t, underflow.CompletedEntries)
	})
}

func TestDrainStepAggregateFoldErrorRecovery(t *testing.T) {
	const viewShortID uint32 = 10
	reader := newEngineMemoryReader()
	source := compilerSource()
	source.Fields = append(source.Fields, client.CollectionFieldDescription{
		Name: "scores", Kind: client.FieldKind_INT_ARRAY,
	})
	query := request.Select{
		Field: request.Field{Name: source.Name},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Field{Name: "name"},
			&request.Aggregate{
				Field:   request.Field{Name: request.SumFieldName, Alias: immutable.Some("total")},
				Targets: []*request.AggregateTarget{{HostName: "scores"}},
			},
		}},
	}
	view := compilerView(query)
	view.Fields = []client.CollectionFieldDescription{
		{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
		{Name: "name", Kind: client.FieldKind_STRING},
		{Name: "total", Kind: client.FieldKind_INT},
	}
	plan, err := Compile(view, map[string]client.CollectionVersion{source.Name: source}, nil)
	require.NoError(t, err)
	require.NoError(t, plan.BindSourceShortIDs(map[string]uint32{source.CollectionID: 7}))
	runnable := RunnablePlan{ViewShortID: viewShortID, Epoch: 1, Plan: plan}
	state := engineViewState(runnable, 0, 0)
	enginePutViewState(t, reader, viewShortID, state)
	runnable.State = &state

	document := engineDocument("doc-1", "Ada", "ignored")
	document.Fields = append(document.Fields, []int64{1, 2, 3})
	record, err := EncodeTraceRecord(TraceRecord{
		DocID: []byte("doc-1"), Row: plan.Roles[rootSourceID].project(document),
	})
	require.NoError(t, err)
	traceKey := keys.NewViewTraceKey(
		viewShortID, 1, []byte(rootBaseTraceID), []byte("doc-1"), 1,
	).Bytes()
	reader.values[string(traceKey)] = record
	workKey := keys.NewViewWorkKey(viewShortID, 1, keys.ViewWorkRow, []byte("doc-1")).Bytes()
	enginePutRowWork(reader, runnable, "doc-1")
	injected := errors.New("injected fold failure")
	plan.fold = func(aggregateKind, []semantics.NumericSource) (any, bool, error) {
		return nil, false, injected
	}

	toError, err := DrainStep(context.Background(), StepRequest{
		Reader: reader, Mode: StepModeRowsOnly, Plans: []RunnablePlan{runnable},
	})
	require.NoError(t, err)
	reader.apply(toError)
	require.NotContains(t, reader.values, string(workKey))
	updated := engineReadViewState(t, reader, viewShortID)
	require.Equal(t, uint64(1), updated.EvaluationErrors)
	rowKey := keys.NewViewRowKey(viewShortID, 1, []byte("doc-1")).Bytes()
	outcome, err := DecodeRowOutcomeStrict(reader.values[string(rowKey)])
	require.NoError(t, err)
	require.Equal(t, &EvaluationError{
		Code:    aggregateEvaluationErrorCode,
		Path:    []string{"total"},
		Details: map[string]any{"error": injected.Error()},
	}, outcome.EvaluationError)

	plan.fold = foldAggregate
	runnable.State = &updated
	enginePutRowWork(reader, runnable, "doc-1")
	toRow, err := DrainStep(context.Background(), StepRequest{
		Reader: reader, Mode: StepModeRowsOnly, Plans: []RunnablePlan{runnable},
	})
	require.NoError(t, err)
	reader.apply(toRow)
	require.NotContains(t, reader.values, string(workKey))
	updated = engineReadViewState(t, reader, viewShortID)
	require.Zero(t, updated.EvaluationErrors)
	outcome, err = DecodeRowOutcomeStrict(reader.values[string(rowKey)])
	require.NoError(t, err)
	require.NotNil(t, outcome.Row)
	require.Nil(t, outcome.EvaluationError)
	require.Equal(t, int64(6), outcome.Row.Fields[2])
}

func TestDrainStepGroupedRootMovesQueueOldAndNewKeys(t *testing.T) {
	runnable := engineGroupedRunnable(t, []string{"region"})
	reader := newEngineMemoryReader()
	ref := engineDocRef{collection: 7, document: 1}
	docID := "doc-1"
	rowWorkKey := func(group any) []byte {
		rowKey, err := runnable.Plan.encodeGroupKey(engineGroupedDocument(docID, group))
		require.NoError(t, err)
		return keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, rowKey).Bytes()
	}
	drain := func(sequence uint64) {
		enginePutSingleDirty(t, reader, sequence, 1, docID)
		engineDrainToQuiescence(t, reader, StepRequest{
			Mode: StepModeTransitionsOnly, Plans: []RunnablePlan{runnable},
		})
	}
	clear := func(groups ...any) {
		for _, group := range groups {
			delete(reader.values, string(rowWorkKey(group)))
		}
	}

	reader.docs[ref] = engineGroupedDocument(docID, nil)
	drain(1)
	require.Contains(t, reader.values, string(rowWorkKey(nil)), "create queues the new nil group")
	clear(nil)

	reader.docs[ref] = engineGroupedDocument(docID, "west")
	drain(2)
	require.Contains(t, reader.values, string(rowWorkKey(nil)), "nil to value queues the old group")
	require.Contains(t, reader.values, string(rowWorkKey("west")), "nil to value queues the new group")
	clear(nil, "west")

	reader.docs[ref] = engineGroupedDocument(docID, "east")
	drain(3)
	require.Contains(t, reader.values, string(rowWorkKey("west")), "value move queues the old group")
	require.Contains(t, reader.values, string(rowWorkKey("east")), "value move queues the new group")
	clear("west", "east")

	delete(reader.docs, ref)
	drain(4)
	require.Contains(t, reader.values, string(rowWorkKey("east")), "delete queues the removed group")
}

func TestDrainStepGroupedZeroFieldRowWorkID(t *testing.T) {
	zeroField := engineGroupedRunnable(t, []string{})
	zeroKey := keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, []byte{}).Bytes()
	transitionReader := newEngineMemoryReader()
	transitionReader.docs[engineDocRef{collection: 7, document: 1}] = engineGroupedDocument("doc-1", "ignored")
	enginePutSingleDirty(t, transitionReader, 1, 1, "doc-1")
	queued, err := DrainStep(context.Background(), StepRequest{
		Reader: transitionReader, Mode: StepModeTransitionsOnly, Plans: []RunnablePlan{zeroField},
		Budget: StepBudget{MaxEntries: 1},
	})
	require.NoError(t, err)
	require.True(t, engineHasPut(queued, zeroKey), "the zero-field group queues its explicit empty row ID")

	reader := newEngineMemoryReader()
	reader.values[string(zeroKey)] = []byte{}

	result, err := DrainStep(context.Background(), StepRequest{
		Reader: reader, Mode: StepModeRowsOnly, Plans: []RunnablePlan{zeroField},
	})
	require.NoError(t, err)
	require.True(t, engineMutationDeletes(result, zeroKey))

	for name, runnable := range map[string]RunnablePlan{
		"ungrouped":          engineRunnablePlan(t, 10),
		"grouped with field": engineGroupedRunnable(t, []string{"region"}),
	} {
		t.Run(name, func(t *testing.T) {
			invalidReader := newEngineMemoryReader()
			invalidReader.values[string(zeroKey)] = []byte{}
			invalid, err := DrainStep(context.Background(), StepRequest{
				Reader: invalidReader, Mode: StepModeRowsOnly, Plans: []RunnablePlan{runnable},
			})
			require.ErrorIs(t, err, ErrCorruptViewState)
			require.Empty(t, invalid.Mutations)
		})
	}
}

func TestDrainStepGroupedFKRepointQueuesOldAndNewGroups(t *testing.T) {
	view, sources, parent, child, _ := relationCompilerFixture(true)
	plan, err := Compile(view, sources, nil)
	require.NoError(t, err)
	require.NoError(t, plan.BindSourceShortIDs(map[string]uint32{
		parent.CollectionID: 7,
		child.CollectionID:  8,
	}))
	plan.Grouped = true
	plan.GroupFields = []groupField{{Name: "name", Kind: client.FieldKind_STRING, sourceIndex: 1}}
	runnable := RunnablePlan{ViewShortID: 10, Epoch: 1, Plan: plan}
	reader := newEngineMemoryReader()
	enginePutRawTrace(t, reader, runnable, rootBaseTraceID, "old-parent", 1, "old-parent", core.DocFields{"old-parent", "old-group"})
	enginePutRawTrace(t, reader, runnable, rootBaseTraceID, "new-parent", 2, "new-parent", core.DocFields{"new-parent", "new-group"})
	ref := engineDocRef{collection: 8, document: 1}
	reader.docs[ref] = core.Doc{
		Fields: core.DocFields{"child", nil, "title", "old-parent"}, CollectionVersionID: child.VersionID,
	}
	enginePutDirty(t, reader, 1, 0, DirtyEntry{
		CaptureGroupID: [16]byte{1}, GroupSize: 1,
		CollectionShortID: 8, DocShortID: 1, DocID: []byte("child"),
	})
	engineDrainToQuiescence(t, reader, StepRequest{
		Mode: StepModeTransitionsOnly, Plans: []RunnablePlan{runnable},
	})
	oldGroup, err := plan.encodeGroupKey(core.Doc{Fields: core.DocFields{nil, "old-group"}})
	require.NoError(t, err)
	newGroup, err := plan.encodeGroupKey(core.Doc{Fields: core.DocFields{nil, "new-group"}})
	require.NoError(t, err)
	delete(reader.values, string(keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, oldGroup).Bytes()))

	reader.docs[ref] = core.Doc{
		Fields: core.DocFields{"child", nil, "title", "new-parent"}, CollectionVersionID: child.VersionID,
	}
	enginePutDirty(t, reader, 2, 0, DirtyEntry{
		CaptureGroupID: [16]byte{2}, GroupSize: 1,
		CollectionShortID: 8, DocShortID: 1, DocID: []byte("child"),
	})
	result, err := DrainStep(context.Background(), StepRequest{
		Reader: reader, Mode: StepModeTransitionsOnly, Plans: []RunnablePlan{runnable},
		Budget: StepBudget{MaxEntries: 1},
	})
	require.NoError(t, err)
	require.True(t, engineHasPut(result, keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, oldGroup).Bytes()))
	require.True(t, engineHasPut(result, keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, newGroup).Bytes()))
}

func TestDrainStepFKRepointQueuesOldAndNewRoots(t *testing.T) {
	view, sources, parent, child, _ := relationCompilerFixture(true)
	plan, err := Compile(view, sources, nil)
	require.NoError(t, err)
	require.NoError(t, plan.BindSourceShortIDs(map[string]uint32{
		parent.CollectionID: 7,
		child.CollectionID:  8,
	}))
	runnable := RunnablePlan{ViewShortID: 10, Epoch: 1, Plan: plan}
	reader := newEngineMemoryReader()
	ref := engineDocRef{collection: 8, document: 1}
	reader.docs[ref] = core.Doc{
		Fields: core.DocFields{"child", nil, "title", "old-parent"}, CollectionVersionID: child.VersionID,
	}
	enginePutDirty(t, reader, 1, 0, DirtyEntry{
		CaptureGroupID: [16]byte{1}, GroupSize: 1,
		CollectionShortID: 8, DocShortID: 1, DocID: []byte("child"),
	})
	engineDrainToQuiescence(t, reader, StepRequest{
		Mode: StepModeTransitionsOnly, Plans: []RunnablePlan{runnable},
	})
	delete(reader.values, string(keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, []byte("old-parent")).Bytes()))

	reader.docs[ref] = core.Doc{
		Fields: core.DocFields{"child", nil, "title", "new-parent"}, CollectionVersionID: child.VersionID,
	}
	enginePutDirty(t, reader, 2, 0, DirtyEntry{
		CaptureGroupID: [16]byte{2}, GroupSize: 1,
		CollectionShortID: 8, DocShortID: 1, DocID: []byte("child"),
	})
	result, err := DrainStep(context.Background(), StepRequest{
		Reader: reader, Mode: StepModeTransitionsOnly, Plans: []RunnablePlan{runnable},
		Budget: StepBudget{MaxEntries: 1},
	})
	require.NoError(t, err)
	require.True(t, engineHasPut(result, keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, []byte("old-parent")).Bytes()))
	require.True(t, engineHasPut(result, keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, []byte("new-parent")).Bytes()))
}

func TestCollectAffectedDeduplicatesSidesWithoutMergingRoles(t *testing.T) {
	direct := map[string][]byte{}
	tasks := map[affectedTaskKey]AffectedTask{}
	entry := dataflow.Entry{DocID: []byte("same"), Row: core.Doc{Fields: core.DocFields{"same"}}}
	firstRole := affectedRule{
		id: 1, source: "self-role-1",
		hops: []affectedHop{{parent: rootSourceID, mode: affectedHopReverseScan, arrangementID: "one"}},
	}
	secondRole := affectedRule{
		id: 2, source: "self-role-2",
		hops: []affectedHop{{parent: rootSourceID, mode: affectedHopReverseScan, arrangementID: "two"}},
	}
	require.NoError(t, collectAffected(context.Background(), &Plan{}, nil, firstRole, entry, direct, tasks))
	require.NoError(t, collectAffected(context.Background(), &Plan{}, nil, firstRole, entry, direct, tasks))
	require.Len(t, tasks, 1, "old/new sides for one role coalesce")
	require.NoError(t, collectAffected(context.Background(), &Plan{}, nil, secondRole, entry, direct, tasks))
	require.Len(t, tasks, 2, "distinct self-relation roles retain distinct traversal rules")
}

func TestCollectAffectedGroupedDirectSkipsAbsentRoot(t *testing.T) {
	reader := newEngineMemoryReader()
	overlay := newStagedOverlay(reader)
	state := traceStore{ctx: context.Background(), viewShortID: 10, epoch: 1, overlay: overlay}
	plan := &Plan{
		Grouped:     true,
		GroupFields: []groupField{{Name: "group", Kind: client.FieldKind_STRING, sourceIndex: 1}},
		Roles:       map[dataflow.SourceID]sourcePlan{rootSourceID: {baseID: rootBaseTraceID}},
	}
	rule := affectedRule{
		id: 1, source: "child",
		hops: []affectedHop{{parent: rootSourceID, mode: affectedHopDirectFK, fkIndex: 1}},
	}
	direct := map[string][]byte{}
	tasks := map[affectedTaskKey]AffectedTask{}
	err := collectAffected(
		context.Background(), plan, state, rule,
		dataflow.Entry{DocID: []byte("child"), Row: core.Doc{Fields: core.DocFields{"child", "missing-root"}}},
		direct, tasks,
	)
	require.NoError(t, err)
	require.Empty(t, direct)
	require.Empty(t, tasks)
}

func TestPutAffectedWorkAcceptsExactReplayAndRejectsCollision(t *testing.T) {
	reader := newEngineMemoryReader()
	overlay := newStagedOverlay(reader)
	runnable := engineAffectedRunnable()
	workID, err := dirtyAffectedWorkID([16]byte{4}, 0)
	require.NoError(t, err)
	work := AffectedWork{
		OriginDocShortID: 1,
		Tasks:            []AffectedTask{{RuleID: 1, Hop: 0, Seed: []byte("seed")}},
	}
	require.NoError(t, putAffectedWork(context.Background(), overlay, runnable, workID, work))
	require.NoError(t, putAffectedWork(context.Background(), overlay, runnable, workID, work))
	work.OriginDocShortID = 2
	require.ErrorIs(t, putAffectedWork(context.Background(), overlay, runnable, workID, work), ErrCorruptViewState)
}

func TestDrainStepAffectedContinuationMixedHopsCursorAndRowAreAtomic(t *testing.T) {
	reader := newEngineMemoryReader()
	runnable := engineAffectedRunnable()
	workID, err := dirtyAffectedWorkID([16]byte{1}, 0)
	require.NoError(t, err)
	work := AffectedWork{
		OriginDocShortID: 77,
		Tasks:            []AffectedTask{{RuleID: 1, Hop: 0, Seed: []byte("leaf")}},
	}
	encoded, err := EncodeAffectedWork(work)
	require.NoError(t, err)
	workKey := keys.NewViewWorkKey(10, 1, keys.ViewWorkContinuation, workID).Bytes()
	reader.values[string(workKey)] = encoded
	enginePutRawTrace(t, reader, runnable, "reverse", "leaf", 11, "mid", core.DocFields{"mid", "root"})
	enginePutRawTrace(t, reader, runnable, "mid.base", "mid", 11, "mid", core.DocFields{"mid", "root"})
	enginePutSingleDirty(t, reader, 9, 99, "unrelated")
	enginePutRowWork(reader, runnable, "already-queued")

	first, err := DrainStep(context.Background(), StepRequest{
		Reader: reader,
		Mode:   StepModeContinuationsOnly,
		Plans:  []RunnablePlan{runnable},
		Budget: StepBudget{MaxEntries: 1},
	})
	require.NoError(t, err)
	require.Equal(t, 1, first.CompletedEntries)
	require.True(t, engineHasPut(first, keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, []byte("root")).Bytes()))
	require.True(t, engineHasPut(first, workKey), "the row obligation and exclusive cursor share one proposal")
	require.False(t, engineMutationDeletes(first, keys.NewViewDirtyKey(9, 0).Bytes()))
	require.False(t, engineMutationDeletes(first, keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, []byte("already-queued")).Bytes()))
	reader.apply(first)

	continued, err := DecodeAffectedWork(reader.values[string(workKey)])
	require.NoError(t, err)
	require.Equal(t, []AffectedFrame{{Hop: 0, IndexKey: []byte("leaf"), AfterDocShortID: 11}}, continued.Frames)

	second, err := DrainStep(context.Background(), StepRequest{
		Reader: reader,
		Mode:   StepModeContinuationsOnly,
		Plans:  []RunnablePlan{runnable},
		Budget: StepBudget{MaxEntries: 1},
	})
	require.NoError(t, err)
	require.Equal(t, 1, second.CompletedEntries)
	require.True(t, engineMutationDeletes(second, workKey))
}

func TestDrainStepGroupedAffectedContinuationQueuesCurrentGroupAtomically(t *testing.T) {
	for _, rootPresent := range []bool{true, false} {
		name := "absent root"
		if rootPresent {
			name = "current root"
		}
		t.Run(name, func(t *testing.T) {
			reader := newEngineMemoryReader()
			runnable := engineGroupedAffectedRunnable()
			workID, err := dirtyAffectedWorkID([16]byte{7}, 0)
			require.NoError(t, err)
			encoded, err := EncodeAffectedWork(AffectedWork{
				OriginDocShortID: 77,
				Tasks:            []AffectedTask{{RuleID: 1, Hop: 0, Seed: []byte("leaf")}},
			})
			require.NoError(t, err)
			workKey := keys.NewViewWorkKey(10, 1, keys.ViewWorkContinuation, workID).Bytes()
			reader.values[string(workKey)] = encoded
			enginePutRawTrace(t, reader, runnable, "reverse", "leaf", 11, "mid", core.DocFields{"mid", "root"})
			enginePutRawTrace(t, reader, runnable, "mid.base", "mid", 11, "mid", core.DocFields{"mid", "root"})
			if rootPresent {
				enginePutRawTrace(t, reader, runnable, rootBaseTraceID, "root", 1, "root", core.DocFields{"root", "group"})
			}

			first, err := DrainStep(context.Background(), StepRequest{
				Reader: reader, Mode: StepModeContinuationsOnly, Plans: []RunnablePlan{runnable},
				Budget: StepBudget{MaxEntries: 1},
			})
			require.NoError(t, err)
			require.True(t, engineHasPut(first, workKey), "cursor advancement is committed with terminal row work")
			rowWork := engineKeysWithPrefixResult(first, keys.NewViewWorkKindPrefix(10, 1, keys.ViewWorkRow).Bytes())
			if rootPresent {
				groupKey, err := runnable.Plan.encodeGroupKey(core.Doc{Fields: core.DocFields{nil, "group"}})
				require.NoError(t, err)
				require.Equal(t, []string{string(keys.NewViewWorkKey(10, 1, keys.ViewWorkRow, groupKey).Bytes())}, rowWork)
			} else {
				require.Empty(t, rowWork, "an absent current root queues no grouped row")
			}
			reader.apply(first)

			second, err := DrainStep(context.Background(), StepRequest{
				Reader: reader, Mode: StepModeContinuationsOnly, Plans: []RunnablePlan{runnable},
				Budget: StepBudget{MaxEntries: 1},
			})
			require.NoError(t, err)
			require.True(t, engineMutationDeletes(second, workKey))
		})
	}
}

func TestDrainStepAffectedContinuationNestedReverseDeadBranchResumesOneEventAtATime(t *testing.T) {
	reader := newEngineMemoryReader()
	runnable := engineTwoReverseRunnable()
	workID, err := dirtyAffectedWorkID([16]byte{3}, 0)
	require.NoError(t, err)
	encoded, err := EncodeAffectedWork(AffectedWork{
		OriginDocShortID: 90,
		Tasks:            []AffectedTask{{RuleID: 1, Hop: 0, Seed: []byte("leaf")}},
	})
	require.NoError(t, err)
	workKey := keys.NewViewWorkKey(10, 1, keys.ViewWorkContinuation, workID).Bytes()
	reader.values[string(workKey)] = encoded
	enginePutRawTrace(t, reader, runnable, "reverse-0", "leaf", 11, "mid", core.DocFields{"mid"})
	request := StepRequest{
		Reader: reader, Mode: StepModeContinuationsOnly, Plans: []RunnablePlan{runnable},
		Budget: StepBudget{MaxEntries: 1},
	}

	first, err := DrainStep(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, 1, first.CompletedEntries)
	require.Empty(t, engineKeysWithPrefixResult(first, keys.NewViewWorkKindPrefix(10, 1, keys.ViewWorkRow).Bytes()))
	reader.apply(first)
	work, err := DecodeAffectedWork(reader.values[string(workKey)])
	require.NoError(t, err)
	require.Equal(t, []AffectedFrame{
		{Hop: 0, IndexKey: []byte("leaf"), AfterDocShortID: 11},
		{Hop: 1, IndexKey: []byte("mid")},
	}, work.Frames)

	second, err := DrainStep(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, 1, second.CompletedEntries)
	reader.apply(second)
	work, err = DecodeAffectedWork(reader.values[string(workKey)])
	require.NoError(t, err)
	require.Equal(t, []AffectedFrame{{Hop: 0, IndexKey: []byte("leaf"), AfterDocShortID: 11}}, work.Frames)

	third, err := DrainStep(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, 1, third.CompletedEntries)
	require.True(t, engineMutationDeletes(third, workKey))
}

func TestDrainStepAffectedContinuationExactBytesAndDeadline(t *testing.T) {
	makeReader := func() (*engineMemoryReader, RunnablePlan, []byte) {
		reader := newEngineMemoryReader()
		runnable := engineAffectedRunnable()
		workID, err := dirtyAffectedWorkID([16]byte{2}, 0)
		require.NoError(t, err)
		encoded, err := EncodeAffectedWork(AffectedWork{
			OriginDocShortID: 88,
			Tasks:            []AffectedTask{{RuleID: 1, Hop: 0, Seed: []byte("missing")}},
		})
		require.NoError(t, err)
		key := keys.NewViewWorkKey(10, 1, keys.ViewWorkContinuation, workID).Bytes()
		reader.values[string(key)] = encoded
		return reader, runnable, key
	}

	reader, runnable, _ := makeReader()
	proposal, err := DrainStep(context.Background(), StepRequest{
		Reader: reader, Mode: StepModeContinuationsOnly, Plans: []RunnablePlan{runnable},
	})
	require.NoError(t, err)
	require.NotZero(t, proposal.MutationBytes)

	exactReader, exactRunnable, exactKey := makeReader()
	exact, err := DrainStep(context.Background(), StepRequest{
		Reader: exactReader, Mode: StepModeContinuationsOnly, Plans: []RunnablePlan{exactRunnable},
		Budget: StepBudget{MaxBytes: proposal.MutationBytes},
	})
	require.NoError(t, err)
	require.Equal(t, proposal.MutationBytes, exact.MutationBytes)
	require.True(t, engineMutationDeletes(exact, exactKey))

	overReader, overRunnable, _ := makeReader()
	over, err := DrainStep(context.Background(), StepRequest{
		Reader: overReader, Mode: StepModeContinuationsOnly, Plans: []RunnablePlan{overRunnable},
		Budget: StepBudget{MaxBytes: proposal.MutationBytes - 1},
	})
	var tooLarge *StepUnitTooLargeError
	require.ErrorAs(t, err, &tooLarge)
	require.Empty(t, over.Mutations)

	deadlineReader, deadlineRunnable, _ := makeReader()
	deadline, err := DrainStep(context.Background(), StepRequest{
		Reader: deadlineReader, Mode: StepModeContinuationsOnly, Plans: []RunnablePlan{deadlineRunnable},
		Budget: StepBudget{SoftDeadline: time.Now().Add(-time.Second)},
	})
	require.NoError(t, err)
	require.Empty(t, deadline.Mutations)
	require.Zero(t, deadline.CompletedEntries)
	require.True(t, deadline.SoftDeadlineExceeded)
}

func engineAffectedRunnable() RunnablePlan {
	leaf := dataflow.SourceID("leaf")
	mid := dataflow.SourceID("mid")
	root := rootSourceID
	plan := &Plan{
		Circuit: &dataflow.Circuit{},
		Roles: map[dataflow.SourceID]sourcePlan{
			leaf: {input: leaf, baseID: "leaf.base"},
			mid:  {input: mid, baseID: "mid.base"},
			root: {input: root, baseID: rootBaseTraceID},
		},
		ByCollection: map[uint32][]dataflow.SourceID{7: {leaf}},
		rules: map[affectedRuleID]affectedRule{
			1: {
				id: 1, source: leaf,
				hops: []affectedHop{
					{parent: mid, mode: affectedHopReverseScan, arrangementID: "reverse"},
					{parent: root, mode: affectedHopDirectFK, fkIndex: 1},
				},
			},
		},
	}
	return RunnablePlan{ViewShortID: 10, Epoch: 1, Plan: plan}
}

func engineGroupedAffectedRunnable() RunnablePlan {
	runnable := engineAffectedRunnable()
	runnable.Plan.Grouped = true
	runnable.Plan.GroupFields = []groupField{{Name: "group", Kind: client.FieldKind_STRING, sourceIndex: 1}}
	return runnable
}

func engineTwoReverseRunnable() RunnablePlan {
	runnable := engineAffectedRunnable()
	rule := runnable.Plan.rules[1]
	rule.hops = []affectedHop{
		{parent: "mid", mode: affectedHopReverseScan, arrangementID: "reverse-0"},
		{parent: rootSourceID, mode: affectedHopReverseScan, arrangementID: "reverse-1"},
	}
	runnable.Plan.rules[1] = rule
	return runnable
}

func enginePutRawTrace(
	t *testing.T,
	reader *engineMemoryReader,
	runnable RunnablePlan,
	trace dataflow.TraceID,
	indexKey string,
	docShortID uint64,
	docID string,
	fields core.DocFields,
) {
	t.Helper()
	encoded, err := EncodeTraceRecord(TraceRecord{DocID: []byte(docID), Row: core.Doc{Fields: fields}})
	require.NoError(t, err)
	key := keys.NewViewTraceKey(
		runnable.ViewShortID, runnable.Epoch, []byte(trace), []byte(indexKey), docShortID,
	).Bytes()
	reader.values[string(key)] = encoded
}

func engineRunnablePlan(t testing.TB, viewShortID uint32) RunnablePlan {
	t.Helper()
	source := compilerSource()
	plan, err := Compile(compilerView(compilerQuery()), map[string]client.CollectionVersion{source.Name: source}, nil)
	require.NoError(t, err)
	require.NoError(t, plan.BindSourceShortIDs(map[string]uint32{source.CollectionID: 7}))
	return RunnablePlan{ViewShortID: viewShortID, Epoch: 1, Plan: plan}
}

func engineGroupedRunnable(t *testing.T, groupFields []string) RunnablePlan {
	t.Helper()
	source := compilerSource()
	source.Fields = append(source.Fields,
		client.CollectionFieldDescription{Name: "region", Kind: client.FieldKind_NILLABLE_STRING},
	)
	query := request.Select{
		Field: request.Field{Name: source.Name},
		ChildSelect: request.ChildSelect{Fields: []request.Selection{
			&request.Field{Name: "region"},
		}},
		Groupable: request.Groupable{GroupBy: immutable.Some(request.GroupBy{Fields: groupFields})},
	}
	view := compilerView(query)
	view.Fields = []client.CollectionFieldDescription{
		{Name: request.DocIDFieldName, Kind: client.FieldKind_DocID},
		{Name: "region", Kind: client.FieldKind_NILLABLE_STRING},
	}
	plan, err := Compile(view, map[string]client.CollectionVersion{source.Name: source}, nil)
	require.NoError(t, err)
	require.NoError(t, plan.BindSourceShortIDs(map[string]uint32{source.CollectionID: 7}))
	return RunnablePlan{ViewShortID: 10, Epoch: 1, Plan: plan}
}

func engineViewState(runnable RunnablePlan, evaluationErrors, stepCount uint64) ViewState {
	return ViewState{
		Version:          ViewStateVersion,
		Lifecycle:        ViewLifecycleBuilding,
		Fingerprint:      runnable.Plan.Fingerprint,
		BuildEpoch:       runnable.Epoch,
		ScanCursors:      map[string][]byte{"7": nil},
		EvaluationErrors: evaluationErrors,
		StepCount:        stepCount,
	}
}

func enginePutViewState(t *testing.T, reader *engineMemoryReader, viewShortID uint32, state ViewState) {
	t.Helper()
	encoded, err := EncodeViewState(state)
	require.NoError(t, err)
	reader.values[string(keys.NewViewStateKey(viewShortID).Bytes())] = encoded
}

func engineReadViewState(t *testing.T, reader *engineMemoryReader, viewShortID uint32) ViewState {
	t.Helper()
	value, found := reader.values[string(keys.NewViewStateKey(viewShortID).Bytes())]
	require.True(t, found)
	state, err := DecodeViewState(value)
	require.NoError(t, err)
	return state
}

func enginePutTraceRecord(
	t *testing.T,
	reader *engineMemoryReader,
	runnable RunnablePlan,
	docShortID uint64,
	docID string,
) {
	t.Helper()
	record, err := EncodeTraceRecord(TraceRecord{
		DocID: []byte(docID),
		Row:   engineDocument(docID, "Ada", "ignored"),
	})
	require.NoError(t, err)
	key := keys.NewViewTraceKey(
		runnable.ViewShortID,
		runnable.Epoch,
		[]byte(rootBaseTraceID),
		[]byte(docID),
		docShortID,
	).Bytes()
	reader.values[string(key)] = record
}

func enginePutRowWork(reader *engineMemoryReader, runnable RunnablePlan, rowKey string) {
	key := keys.NewViewWorkKey(
		runnable.ViewShortID,
		runnable.Epoch,
		keys.ViewWorkRow,
		[]byte(rowKey),
	).Bytes()
	reader.values[string(key)] = []byte{}
}

func engineSetFilterError(runnable RunnablePlan) {
	role := runnable.Plan.Roles[rootSourceID]
	role.matcher = compileRequestFilter(request.Filter{Conditions: map[string]any{
		"unknown": map[string]any{"_eq": "value"},
	}}, nil, nil)
	runnable.Plan.Roles[rootSourceID] = role
}

func engineDocument(docID, name, untouched string) core.Doc {
	return core.Doc{
		Fields:              core.DocFields{docID, nil, int64(0), name, nil, untouched},
		CollectionVersionID: "root-v1",
	}
}

func engineGroupedDocument(docID string, group any) core.Doc {
	return core.Doc{
		Fields:              core.DocFields{docID, nil, int64(0), nil, nil, nil, group},
		CollectionVersionID: "root-v1",
	}
}

func enginePutDirty(t *testing.T, reader *engineMemoryReader, sequence, ordinal uint64, entry DirtyEntry) {
	t.Helper()
	value, err := EncodeDirtyEntry(entry)
	require.NoError(t, err)
	reader.values[string(keys.NewViewDirtyKey(sequence, ordinal).Bytes())] = value
}

func enginePutSingleDirty(t *testing.T, reader *engineMemoryReader, sequence, docShortID uint64, docID string) {
	t.Helper()
	enginePutDirty(t, reader, sequence, 0, DirtyEntry{
		CaptureGroupID: [16]byte{byte(sequence)},
		GroupSize:      1, CollectionShortID: 7, DocShortID: docShortID, DocID: []byte(docID),
	})
}

func engineDrainToQuiescence(t *testing.T, reader *engineMemoryReader, request StepRequest) {
	t.Helper()
	for step := 0; step < 100; step++ {
		request.Reader = reader
		result, err := DrainStep(context.Background(), request)
		require.NoError(t, err)
		if len(result.Mutations) == 0 {
			require.Zero(t, result.CompletedEntries)
			return
		}
		reader.apply(result)
	}
	t.Fatal("drain did not converge")
}

func engineRequireRowName(
	t *testing.T,
	reader *engineMemoryReader,
	runnable RunnablePlan,
	docID string,
	expected string,
) {
	t.Helper()
	value, found := reader.values[string(keys.NewViewRowKey(runnable.ViewShortID, runnable.Epoch, []byte(docID)).Bytes())]
	require.True(t, found)
	outcome, err := DecodeRowOutcome(value)
	require.NoError(t, err)
	require.NotNil(t, outcome.Row)
	require.Equal(t, expected, outcome.Row.Fields[1])
	require.Equal(t, docID, outcome.Row.Fields[core.DocIDFieldIndex])
}

func engineDecodeGroupWork(
	t *testing.T,
	reader *engineMemoryReader,
	runnable RunnablePlan,
	groupID [16]byte,
) GroupWork {
	t.Helper()
	value, found := reader.values[string(groupWorkKey(runnable, groupID))]
	require.True(t, found)
	work, err := DecodeGroupWork(value)
	require.NoError(t, err)
	return work
}

func engineMutationDeletes(result StepResult, key []byte) bool {
	for _, mutation := range result.Mutations {
		if mutation.Delete && bytes.Equal(mutation.Key, key) {
			return true
		}
	}
	return false
}

func engineHasPut(result StepResult, key []byte) bool {
	for _, mutation := range result.Mutations {
		if !mutation.Delete && bytes.Equal(mutation.Key, key) {
			return true
		}
	}
	return false
}

func engineKeysWithPrefixResult(result StepResult, prefix []byte) []string {
	var keys []string
	for _, mutation := range result.Mutations {
		if bytes.HasPrefix(mutation.Key, prefix) {
			keys = append(keys, string(mutation.Key))
		}
	}
	return keys
}

func engineKeysWithPrefix(reader *engineMemoryReader, prefix []byte) []string {
	var result []string
	for key := range reader.values {
		if bytes.HasPrefix([]byte(key), prefix) {
			result = append(result, key)
		}
	}
	sort.Strings(result)
	return result
}
