// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package keys

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
)

type viewTestKey interface {
	Bytes() []byte
	ToString() string
}

func TestViewKeysRoundTrip(t *testing.T) {
	controlID := [16]byte{0, '/', 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 0xff}
	opaque := []byte{'a', '/', 0, 'b', 0xff}

	tests := []struct {
		name   string
		key    viewTestKey
		decode func([]byte) (viewTestKey, error)
	}{
		{
			name: "dirty",
			key:  NewViewDirtyKey(303, 0),
			decode: func(data []byte) (viewTestKey, error) {
				key, err := DecodeViewDirtyKey(data)
				return key, err
			},
		},
		{
			name: "invalidation",
			key:  NewViewInvalidationKey(12, controlID),
			decode: func(data []byte) (viewTestKey, error) {
				key, err := DecodeViewInvalidationKey(data)
				return key, err
			},
		},
		{
			name: "trace",
			key:  NewViewTraceKey(12, 4, opaque, append([]byte(nil), opaque...), 303),
			decode: func(data []byte) (viewTestKey, error) {
				key, err := DecodeViewTraceKey(data)
				return key, err
			},
		},
		{
			name: "row",
			key:  NewViewRowKey(12, 4, opaque),
			decode: func(data []byte) (viewTestKey, error) {
				key, err := DecodeViewRowKey(data)
				return key, err
			},
		},
		{
			name: "work continuation",
			key:  NewViewWorkKey(12, 4, ViewWorkContinuation, opaque),
			decode: func(data []byte) (viewTestKey, error) {
				key, err := DecodeViewWorkKey(data)
				return key, err
			},
		},
		{
			name: "work row",
			key:  NewViewWorkKey(12, 4, ViewWorkRow, opaque),
			decode: func(data []byte) (viewTestKey, error) {
				key, err := DecodeViewWorkKey(data)
				return key, err
			},
		},
		{
			name: "state",
			key:  NewViewStateKey(12),
			decode: func(data []byte) (viewTestKey, error) {
				key, err := DecodeViewStateKey(data)
				return key, err
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			decoded, err := test.decode(test.key.Bytes())
			require.NoError(t, err)
			require.True(t, reflect.DeepEqual(test.key, decoded))
			require.Equal(t, test.key.Bytes(), []byte(test.key.ToString()))
			_, collectioned := test.key.(CollectionedKey)
			require.False(t, collectioned)
		})
	}
}

func TestViewKeyParsersRejectMalformedInput(t *testing.T) {
	controlID := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	tests := []struct {
		name   string
		valid  []byte
		prefix []byte
		decode func([]byte) error
	}{
		{
			name:   "dirty",
			valid:  NewViewDirtyKey(3, 4).Bytes(),
			prefix: NewViewDirtySequencePrefix(3).Bytes(),
			decode: func(data []byte) error { _, err := DecodeViewDirtyKey(data); return err },
		},
		{
			name:   "invalidation",
			valid:  NewViewInvalidationKey(3, controlID).Bytes(),
			prefix: NewViewInvalidationSubjectPrefix(3).Bytes(),
			decode: func(data []byte) error { _, err := DecodeViewInvalidationKey(data); return err },
		},
		{
			name:   "trace",
			valid:  NewViewTraceKey(3, 4, []byte("trace"), []byte("index"), 5).Bytes(),
			prefix: NewViewTraceIndexPrefix(3, 4, []byte("trace"), []byte("index")).Bytes(),
			decode: func(data []byte) error { _, err := DecodeViewTraceKey(data); return err },
		},
		{
			name:   "row",
			valid:  NewViewRowKey(3, 4, []byte("row")).Bytes(),
			prefix: NewViewRowEpochPrefix(3, 4).Bytes(),
			decode: func(data []byte) error { _, err := DecodeViewRowKey(data); return err },
		},
		{
			name:   "work",
			valid:  NewViewWorkKey(3, 4, ViewWorkRow, []byte("work")).Bytes(),
			prefix: NewViewWorkKindPrefix(3, 4, ViewWorkRow).Bytes(),
			decode: func(data []byte) error { _, err := DecodeViewWorkKey(data); return err },
		},
		{
			name:   "state",
			valid:  NewViewStateKey(3).Bytes(),
			prefix: NewViewStatePrefix().Bytes(),
			decode: func(data []byte) error { _, err := DecodeViewStateKey(data); return err },
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			malformed := [][]byte{
				nil,
				test.prefix,
				append(append([]byte(nil), test.valid...), 'x'),
				append([]byte(nil), test.valid[:len(test.valid)-1]...),
				append([]byte("/xx"), test.valid[3:]...),
			}
			for _, data := range malformed {
				require.Error(t, test.decode(data), "% x", data)
			}
		})
	}

	invalidKind := NewViewWorkKey(3, 4, ViewWorkRow, []byte("work")).Bytes()
	kindOffset := len(NewViewWorkEpochPrefix(3, 4).Bytes())
	invalidKind[kindOffset] = 'x'
	require.Error(t, tests[4].decode(invalidKind))

	shortControlID := append([]byte(VIEW_INVALIDATION+"/"), NewViewInvalidationKey(3, controlID).Bytes()[len(VIEW_INVALIDATION)+1:]...)
	shortControlID = shortControlID[:len(shortControlID)-3]
	require.Error(t, tests[1].decode(shortControlID))
	_, err := DecodeViewTraceKey(NewViewTraceKey(3, 4, []byte("trace"), []byte("index"), 0).Bytes())
	require.Error(t, err)
}

func TestViewKeyNumericOrdering(t *testing.T) {
	values := []uint64{0, 1, 47, 255, 256, 303, 1 << 32, 1 << 48}

	for i := 1; i < len(values); i++ {
		require.Negative(t, bytes.Compare(
			NewViewDirtyKey(values[i-1], 0).Bytes(),
			NewViewDirtyKey(values[i], 0).Bytes(),
		), "sequence %d before %d", values[i-1], values[i])
		require.Negative(t, bytes.Compare(
			NewViewDirtyKey(9, values[i-1]).Bytes(),
			NewViewDirtyKey(9, values[i]).Bytes(),
		), "ordinal %d before %d", values[i-1], values[i])
		if values[i-1] != 0 {
			require.Negative(t, bytes.Compare(
				NewViewTraceKey(9, 2, []byte("t"), []byte("i"), values[i-1]).Bytes(),
				NewViewTraceKey(9, 2, []byte("t"), []byte("i"), values[i]).Bytes(),
			), "document short ID %d before %d", values[i-1], values[i])
		}
	}
}

func TestViewKeyPrefixesCoverCompleteKeys(t *testing.T) {
	controlID := [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	tests := []struct {
		name     string
		complete viewTestKey
		prefixes []viewTestKey
		excluded viewTestKey
	}{
		{
			name:     "dirty",
			complete: NewViewDirtyKey(7, 8),
			prefixes: []viewTestKey{NewViewDirtyPrefix(), NewViewDirtySequencePrefix(7)},
			excluded: NewViewDirtyKey(6, 8),
		},
		{
			name:     "invalidation",
			complete: NewViewInvalidationKey(7, controlID),
			prefixes: []viewTestKey{NewViewInvalidationPrefix(), NewViewInvalidationSubjectPrefix(7)},
			excluded: NewViewInvalidationKey(6, controlID),
		},
		{
			name:     "trace",
			complete: NewViewTraceKey(7, 8, []byte("trace"), []byte("index"), 9),
			prefixes: []viewTestKey{
				NewViewTracePrefix(),
				NewViewTraceViewPrefix(7),
				NewViewTraceEpochPrefix(7, 8),
				NewViewTraceIDPrefix(7, 8, []byte("trace")),
				NewViewTraceIndexPrefix(7, 8, []byte("trace"), []byte("index")),
			},
			excluded: NewViewTraceKey(7, 7, []byte("trace"), []byte("index"), 9),
		},
		{
			name:     "row",
			complete: NewViewRowKey(7, 8, []byte("row")),
			prefixes: []viewTestKey{NewViewRowPrefix(), NewViewRowViewPrefix(7), NewViewRowEpochPrefix(7, 8)},
			excluded: NewViewRowKey(7, 7, []byte("row")),
		},
		{
			name:     "work",
			complete: NewViewWorkKey(7, 8, ViewWorkRow, []byte("work")),
			prefixes: []viewTestKey{
				NewViewWorkPrefix(),
				NewViewWorkViewPrefix(7),
				NewViewWorkEpochPrefix(7, 8),
				NewViewWorkKindPrefix(7, 8, ViewWorkRow),
			},
			excluded: NewViewWorkKey(7, 8, ViewWorkContinuation, []byte("work")),
		},
		{
			name:     "state",
			complete: NewViewStateKey(7),
			prefixes: []viewTestKey{NewViewStatePrefix()},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			for _, prefix := range test.prefixes {
				require.Equal(t, byte('/'), prefix.Bytes()[len(prefix.Bytes())-1])
				require.True(t, bytes.HasPrefix(test.complete.Bytes(), prefix.Bytes()))
			}
			if test.excluded != nil {
				mostSpecific := test.prefixes[len(test.prefixes)-1]
				require.False(t, bytes.HasPrefix(test.excluded.Bytes(), mostSpecific.Bytes()))
			}
		})
	}
}

func TestViewOpaqueSegmentsRoundTrip(t *testing.T) {
	opaque := []byte{'/', 0, 'a', '/', 0, 0xff}
	controlID := [16]byte{'/', 0, 'a', '/', 0, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}

	invalidation, err := DecodeViewInvalidationKey(NewViewInvalidationKey(1, controlID).Bytes())
	require.NoError(t, err)
	require.Equal(t, controlID, invalidation.ControlID)

	trace, err := DecodeViewTraceKey(NewViewTraceKey(1, 2, opaque, opaque, 3).Bytes())
	require.NoError(t, err)
	require.Equal(t, opaque, trace.TraceID)
	require.Equal(t, opaque, trace.IndexKey)

	row, err := DecodeViewRowKey(NewViewRowKey(1, 2, opaque).Bytes())
	require.NoError(t, err)
	require.Equal(t, opaque, row.RowKey)

	work, err := DecodeViewWorkKey(NewViewWorkKey(1, 2, ViewWorkRow, opaque).Bytes())
	require.NoError(t, err)
	require.Equal(t, opaque, work.WorkID)
}

func TestViewGroupKeyRoundTripAndNilOrdering(t *testing.T) {
	nilString, err := client.NewNormalNil(client.FieldKind_NILLABLE_STRING)
	require.NoError(t, err)
	values := []client.NormalValue{nilString, client.NewNormalInt(-2), client.NewNormalString("a/\x00b")}
	kinds := []client.FieldKind{
		client.FieldKind_NILLABLE_STRING,
		client.FieldKind_INT,
		client.FieldKind_STRING,
	}

	encoded := EncodeViewGroupKey(values)
	require.Equal(t, encoded, EncodeViewGroupKey(values))
	decoded, err := DecodeViewGroupKey(encoded, kinds)
	require.NoError(t, err)
	require.True(t, decoded[0].IsNil())
	require.Equal(t, int64(-2), decoded[1].Unwrap())
	require.Equal(t, "a/\x00b", decoded[2].Unwrap())

	nilKey := EncodeViewGroupKey([]client.NormalValue{nilString})
	emptyKey := EncodeViewGroupKey([]client.NormalValue{client.NewNormalString("")})
	valueKey := EncodeViewGroupKey([]client.NormalValue{client.NewNormalString("a")})
	require.NotEqual(t, nilKey, emptyKey)
	require.Negative(t, bytes.Compare(nilKey, emptyKey))
	require.Negative(t, bytes.Compare(emptyKey, valueKey))

	_, err = DecodeViewGroupKey(append(append([]byte(nil), encoded...), 'x'), kinds)
	require.Error(t, err)
	_, err = DecodeViewGroupKey(encoded, kinds[:2])
	require.Error(t, err)
	_, err = DecodeViewGroupKey(encoded, append(kinds, client.FieldKind_BOOL))
	require.Error(t, err)
	_, err = DecodeViewGroupKey(encoded, []client.FieldKind{nil})
	require.Error(t, err)
}
