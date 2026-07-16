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
	"reflect"
	"testing"
)

func TestDeltaConsolidate(t *testing.T) {
	removeA := Entry{Key: []byte{'a'}, DocShortID: 2, DocID: []byte("old"), Sign: Remove}
	addA := Entry{Key: []byte{'a'}, DocShortID: 2, DocID: []byte("new"), Sign: Add}
	latestAddA := Entry{Key: []byte{'a'}, DocShortID: 2, DocID: []byte("newest"), Sign: Add}
	addBinary := Entry{Key: []byte{'a', 0}, DocShortID: 1, DocID: []byte("binary"), Sign: Add}
	addBOne := Entry{Key: []byte{'b'}, DocShortID: 1, DocID: []byte("one"), Sign: Add}
	addBTwo := Entry{Key: []byte{'b'}, DocShortID: 2, DocID: []byte("two"), Sign: Add}

	got := (Delta{Entries: []Entry{
		addBTwo,
		addA,
		addBOne,
		removeA,
		addBinary,
		latestAddA,
		removeA,
	}}).Consolidate()
	want := Delta{Entries: []Entry{removeA, latestAddA, addBinary, addBOne, addBTwo}}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected consolidation:\n got: %#v\nwant: %#v", got, want)
	}
}

func TestTransformConsolidatesRekeyedEntries(t *testing.T) {
	transform := Transform{Fn: func(entry Entry) (Entry, bool) {
		entry.Key = []byte("shared")
		return entry, string(entry.DocID) != "filtered"
	}}
	output, err := transform.Step(context.Background(), Delta{Entries: []Entry{
		{Key: []byte("first"), DocID: []byte("old"), DocShortID: 1, Sign: Add},
		{Key: []byte("second"), DocID: []byte("latest"), DocShortID: 1, Sign: Add},
		{Key: []byte("third"), DocID: []byte("filtered"), DocShortID: 2, Sign: Add},
	}}, nil)
	if err != nil {
		t.Fatalf("transform failed: %v", err)
	}
	if len(output.Entries) != 1 || string(output.Entries[0].DocID) != "latest" {
		t.Fatalf("unexpected transform output: %#v", output)
	}
}
