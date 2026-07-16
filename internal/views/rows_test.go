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
	"reflect"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/immutable"
)

func requireValue[T any](t *testing.T, value any) T {
	t.Helper()
	typed, ok := value.(T)
	require.True(t, ok)
	return typed
}

func typedTestDoc(t *testing.T) core.Doc {
	t.Helper()
	timestamp := time.Date(2026, time.July, 16, 12, 34, 56, 789123456, time.UTC)
	jsonValue, err := client.NewJSON(map[string]any{
		"z": []any{true, nil, float64(2.5)},
		"a": "first",
	})
	require.NoError(t, err)
	nested := core.Doc{
		Hidden:              true,
		Fields:              core.DocFields{"nested", int64(-7)},
		Status:              client.Deleted,
		CollectionVersionID: "nested-version",
	}
	return core.Doc{
		Hidden: true,
		Fields: core.DocFields{
			nil,
			true,
			int(-1),
			int64(-2),
			uint(3),
			uint64(4),
			float32(1.25),
			float64(2.5),
			"value",
			[]byte{1, 2, 3},
			timestamp,
			jsonValue,
			nested,
			[]core.Doc{nested},
			[]bool{true, false},
			[]int{-1, 2},
			[]int64{-3, 4},
			[]uint{5, 6},
			[]uint64{7, 8},
			[]float32{1.5, 2.5},
			[]float64{3.5, 4.5},
			[]string{"a", "b"},
			[][]byte{{1}, nil, {}},
			[]time.Time{timestamp},
			[]immutable.Option[bool]{immutable.Some(true), immutable.None[bool]()},
			[]immutable.Option[int64]{immutable.Some(int64(-9)), immutable.None[int64]()},
			[]immutable.Option[float32]{immutable.Some(float32(5.5)), immutable.None[float32]()},
			[]immutable.Option[float64]{immutable.Some(6.5), immutable.None[float64]()},
			[]immutable.Option[string]{immutable.Some("present"), immutable.None[string]()},
			[]immutable.Option[time.Time]{immutable.Some(timestamp), immutable.None[time.Time]()},
		},
		Status:              client.Deleted,
		CollectionVersionID: "root-version",
	}
}

func TestRowOutcomeRowRoundTrip(t *testing.T) {
	row := typedTestDoc(t)

	encoded, err := EncodeRowOutcome(RowOutcome{DocShortID: 42, Row: &row})
	require.NoError(t, err)
	require.Equal(t, codecVersion, encoded[0])

	var whole any
	require.Error(t, cbor.Unmarshal(encoded, &whole), "the version must not be part of the CBOR item")
	var body any
	require.NoError(t, cbor.Unmarshal(encoded[1:], &body))

	decoded, err := DecodeRowOutcome(encoded)
	require.NoError(t, err)
	require.Equal(t, uint64(42), decoded.DocShortID)
	require.Nil(t, decoded.EvaluationError)
	require.NotNil(t, decoded.Row)
	require.Equal(t, row.Hidden, decoded.Row.Hidden)
	require.Equal(t, row.Status, decoded.Row.Status)
	require.Equal(t, row.CollectionVersionID, decoded.Row.CollectionVersionID)
	require.Len(t, decoded.Row.Fields, len(row.Fields))

	for i := range row.Fields {
		require.Equal(t, reflect.TypeOf(row.Fields[i]), reflect.TypeOf(decoded.Row.Fields[i]), "field %d type", i)
	}
	require.Equal(t, row.Fields[:11], decoded.Row.Fields[:11])
	decodedJSON, ok := decoded.Row.Fields[11].(client.JSON)
	require.True(t, ok)
	require.Equal(t, requireValue[client.JSON](t, row.Fields[11]).Unwrap(), decodedJSON.Unwrap())
	require.Equal(t, row.Fields[12:], decoded.Row.Fields[12:])
}

func TestRowOutcomePreservesNilAndEmptySlices(t *testing.T) {
	row := core.Doc{Fields: core.DocFields{
		[]byte(nil),
		[]byte{},
		[]string(nil),
		[]string{},
		[]core.Doc(nil),
		[]core.Doc{},
		[]immutable.Option[int64](nil),
		[]immutable.Option[int64]{},
		[][]byte(nil),
		[][]byte{},
	}}
	encoded, err := EncodeRowOutcome(RowOutcome{Row: &row})
	require.NoError(t, err)
	decoded, err := DecodeRowOutcome(encoded)
	require.NoError(t, err)

	for i := range row.Fields {
		require.Equal(t, reflect.TypeOf(row.Fields[i]), reflect.TypeOf(decoded.Row.Fields[i]))
		require.Equal(t, i%2 == 0, reflect.ValueOf(decoded.Row.Fields[i]).IsNil())
	}
}

func TestRowOutcomeRoundTripsNormalizedJSON(t *testing.T) {
	field := client.CollectionFieldDescription{Name: "payload", Kind: client.FieldKind_NILLABLE_JSON}
	object, err := core.NormalizeFieldValue(field, map[any]any{
		"nested": []any{float64(1.5), true, nil},
	})
	require.NoError(t, err)
	array, err := core.NormalizeFieldValue(field, []any{
		map[any]any{"key": "value"},
	})
	require.NoError(t, err)

	row := core.Doc{Fields: core.DocFields{
		object,
		array,
		map[string]any(nil),
		map[string]any{},
		[]any(nil),
		[]any{},
	}}
	encoded, err := EncodeRowOutcome(RowOutcome{Row: &row})
	require.NoError(t, err)
	decoded, err := DecodeRowOutcome(encoded)
	require.NoError(t, err)
	require.Equal(t, row.Fields, decoded.Row.Fields)
	require.True(t, reflect.ValueOf(decoded.Row.Fields[2]).IsNil())
	require.False(t, reflect.ValueOf(decoded.Row.Fields[3]).IsNil())
	require.True(t, reflect.ValueOf(decoded.Row.Fields[4]).IsNil())
	require.False(t, reflect.ValueOf(decoded.Row.Fields[5]).IsNil())
}

func TestRowOutcomePreservesNilAndEmptyDocumentFields(t *testing.T) {
	for _, fields := range []core.DocFields{nil, {}} {
		row := core.Doc{Fields: fields}
		encoded, err := EncodeRowOutcome(RowOutcome{Row: &row})
		require.NoError(t, err)
		decoded, err := DecodeRowOutcome(encoded)
		require.NoError(t, err)
		if fields == nil {
			require.Nil(t, decoded.Row.Fields)
		} else {
			require.NotNil(t, decoded.Row.Fields)
		}
	}
}

func TestRowOutcomeEvaluationErrorRoundTrip(t *testing.T) {
	timestamp := time.Date(2026, time.July, 16, 1, 2, 3, 4, time.UTC)
	jsonValue, err := client.NewJSON(map[string]any{"value": "json"})
	require.NoError(t, err)
	evaluationError := EvaluationError{
		Code: "overflow",
		Path: []string{"authors", "bookCount"},
		Details: map[string]any{
			"limit":  uint64(100),
			"actual": int64(101),
			"when":   timestamp,
			"values": []float32{1.25, 2.5},
			"nested": core.Doc{Fields: core.DocFields{"doc"}, Hidden: true},
			"json":   jsonValue,
			"none":   nil,
		},
	}

	encoded, err := EncodeRowOutcome(RowOutcome{DocShortID: 99, EvaluationError: &evaluationError})
	require.NoError(t, err)
	decoded, err := DecodeRowOutcome(encoded)
	require.NoError(t, err)
	require.Equal(t, uint64(99), decoded.DocShortID)
	require.Nil(t, decoded.Row)
	require.Equal(t, evaluationError.Code, decoded.EvaluationError.Code)
	require.Equal(t, evaluationError.Path, decoded.EvaluationError.Path)
	require.Equal(t, reflect.TypeOf(evaluationError.Details["limit"]), reflect.TypeOf(decoded.EvaluationError.Details["limit"]))
	require.Equal(t, reflect.TypeOf(evaluationError.Details["actual"]), reflect.TypeOf(decoded.EvaluationError.Details["actual"]))
	require.Equal(t, evaluationError.Details["limit"], decoded.EvaluationError.Details["limit"])
	require.Equal(t, evaluationError.Details["actual"], decoded.EvaluationError.Details["actual"])
	require.Equal(t, evaluationError.Details["when"], decoded.EvaluationError.Details["when"])
	require.Equal(t, evaluationError.Details["values"], decoded.EvaluationError.Details["values"])
	require.Equal(t, evaluationError.Details["nested"], decoded.EvaluationError.Details["nested"])
	decodedJSON, ok := decoded.EvaluationError.Details["json"].(client.JSON)
	require.True(t, ok)
	require.Equal(t, jsonValue.Unwrap(), decodedJSON.Unwrap())
	require.Nil(t, decoded.EvaluationError.Details["none"])
}

func TestEvaluationErrorPreservesNilAndEmptyCollections(t *testing.T) {
	for _, evaluationError := range []EvaluationError{
		{Path: nil, Details: nil},
		{Path: []string{}, Details: map[string]any{}},
	} {
		encoded, err := EncodeRowOutcome(RowOutcome{EvaluationError: &evaluationError})
		require.NoError(t, err)
		decoded, err := DecodeRowOutcome(encoded)
		require.NoError(t, err)
		if evaluationError.Path == nil {
			require.Nil(t, decoded.EvaluationError.Path)
			require.Nil(t, decoded.EvaluationError.Details)
		} else {
			require.NotNil(t, decoded.EvaluationError.Path)
			require.NotNil(t, decoded.EvaluationError.Details)
		}
	}
}

func TestRowOutcomeCanonicalMapEncoding(t *testing.T) {
	firstJSON, err := client.NewJSON(map[string]any{"z": int64(1), "a": "two"})
	require.NoError(t, err)
	secondJSON, err := client.NewJSON(map[string]any{"a": "two", "z": int64(1)})
	require.NoError(t, err)
	first := EvaluationError{Details: map[string]any{
		"z": int64(1), "a": "two", "json": firstJSON,
		"normalized": map[string]any{"z": int64(1), "a": "two"},
	}}
	second := EvaluationError{Details: map[string]any{
		"json":       secondJSON,
		"normalized": map[string]any{"a": "two", "z": int64(1)},
	}}
	second.Details["a"] = "two"
	second.Details["z"] = int64(1)

	firstBytes, err := EncodeRowOutcome(RowOutcome{EvaluationError: &first})
	require.NoError(t, err)
	secondBytes, err := EncodeRowOutcome(RowOutcome{EvaluationError: &second})
	require.NoError(t, err)
	require.Equal(t, firstBytes, secondBytes)
}

func TestRowOutcomeRejectsInvalidValues(t *testing.T) {
	row := core.Doc{Fields: core.DocFields{make(chan struct{})}}
	_, err := EncodeRowOutcome(RowOutcome{Row: &row})
	require.ErrorContains(t, err, "unsupported row value type")

	badEvaluationError := EvaluationError{Details: map[string]any{"bad": make(chan struct{})}}
	_, err = EncodeRowOutcome(RowOutcome{EvaluationError: &badEvaluationError})
	require.ErrorContains(t, err, "unsupported row value type")

	_, err = EncodeRowOutcome(RowOutcome{})
	require.ErrorContains(t, err, "exactly one")
	evaluationError := EvaluationError{}
	_, err = EncodeRowOutcome(RowOutcome{Row: &row, EvaluationError: &evaluationError})
	require.ErrorContains(t, err, "exactly one")
}

func TestRowOutcomeRejectsInvalidEncoding(t *testing.T) {
	em, err := client.CborEncodingOptions().EncMode()
	require.NoError(t, err)

	validRow, err := encodeValue(em, core.Doc{})
	require.NoError(t, err)
	validArm, err := encodeTag(em, tagRowArm, validRow)
	require.NoError(t, err)

	unknownArm, err := encodeTag(em, 99999, nil)
	require.NoError(t, err)
	unknownValue, err := encodeTag(em, 99998, nil)
	require.NoError(t, err)
	badRowArm, err := encodeTag(em, tagRowArm, unknownValue)
	require.NoError(t, err)
	badDetailArm, err := encodeTag(em, tagErrorArm, []any{"code", []string(nil), map[string]cbor.RawMessage{"bad": unknownValue}})
	require.NoError(t, err)

	cases := []struct {
		name string
		data []byte
	}{
		{name: "empty", data: nil},
		{name: "version only", data: []byte{codecVersion}},
		{name: "unknown version", data: append([]byte{2}, validArm...)},
		{name: "invalid CBOR", data: []byte{codecVersion, 0xff}},
		{name: "empty union", data: versionedMarshal(t, em, []any{uint64(1)})},
		{name: "multiple union arms", data: versionedMarshal(t, em, []any{uint64(1), validArm, validArm})},
		{name: "unknown union tag", data: versionedMarshal(t, em, []any{uint64(1), unknownArm})},
		{name: "unknown row value tag", data: versionedMarshal(t, em, []any{uint64(1), badRowArm})},
		{name: "unknown detail value tag", data: versionedMarshal(t, em, []any{uint64(1), badDetailArm})},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			_, err := DecodeRowOutcome(test.data)
			require.Error(t, err)
		})
	}
}

func TestDecodeRowOutcomeStrictRejectsNoncanonicalAndTrailingBytes(t *testing.T) {
	row := core.Doc{Fields: core.DocFields{"doc-1"}}
	encoded, err := EncodeRowOutcome(RowOutcome{DocShortID: 1, Row: &row})
	require.NoError(t, err)
	require.Equal(t, []byte{codecVersion, 0x82, 0x01}, encoded[:3])

	noncanonical := append([]byte{codecVersion, 0x82, 0x18, 0x01}, encoded[3:]...)
	_, err = DecodeRowOutcome(noncanonical)
	require.NoError(t, err, "the permissive decoder must retain its behavior")
	_, err = DecodeRowOutcomeStrict(noncanonical)
	require.ErrorContains(t, err, "not canonically encoded")

	trailing := append(bytes.Clone(encoded), 0x00)
	_, err = DecodeRowOutcomeStrict(trailing)
	require.Error(t, err)
}

func TestDirtyEntryRoundTrip(t *testing.T) {
	entry := DirtyEntry{
		Timestamp:         -123456789,
		CaptureGroupID:    [16]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
		GroupSize:         17,
		CollectionShortID: 18,
		DocShortID:        19,
		DocID:             []byte{0, 255, 1, 254},
	}
	encoded, err := EncodeDirtyEntry(entry)
	require.NoError(t, err)
	require.Equal(t, codecVersion, encoded[0])

	var whole any
	require.Error(t, cbor.Unmarshal(encoded, &whole), "the version must not be part of the CBOR item")
	var body any
	require.NoError(t, cbor.Unmarshal(encoded[1:], &body))

	decoded, err := DecodeDirtyEntry(encoded)
	require.NoError(t, err)
	require.Equal(t, entry, decoded)
}

func TestDirtyEntryPreservesNilAndEmptyDocID(t *testing.T) {
	for _, docID := range [][]byte{nil, {}} {
		encoded, err := EncodeDirtyEntry(DirtyEntry{DocID: docID})
		require.NoError(t, err)
		decoded, err := DecodeDirtyEntry(encoded)
		require.NoError(t, err)
		if docID == nil {
			require.Nil(t, decoded.DocID)
		} else {
			require.NotNil(t, decoded.DocID)
		}
	}
}

func TestDirtyEntryRejectsInvalidEncoding(t *testing.T) {
	em, err := client.CborEncodingOptions().EncMode()
	require.NoError(t, err)
	cases := []struct {
		name string
		data []byte
	}{
		{name: "empty", data: nil},
		{name: "version only", data: []byte{codecVersion}},
		{name: "unknown version", data: []byte{2, 0x80}},
		{name: "invalid CBOR", data: []byte{codecVersion, 0xff}},
		{name: "wrong schema", data: versionedMarshal(t, em, []any{int64(1)})},
		{name: "short capture group", data: versionedMarshal(t, em, []any{int64(1), []byte{1}, uint32(2), uint32(3), uint64(4), []byte("id")})},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			_, err := DecodeDirtyEntry(test.data)
			require.Error(t, err)
		})
	}
}

func TestTraceRecordRoundTrip(t *testing.T) {
	record := TraceRecord{DocID: []byte{0, 255, 1, 254}, Row: typedTestDoc(t)}
	encoded, err := EncodeTraceRecord(record)
	require.NoError(t, err)
	require.Equal(t, codecVersion, encoded[0])

	decoded, err := DecodeTraceRecord(encoded)
	require.NoError(t, err)
	require.Equal(t, record.DocID, decoded.DocID)
	require.Equal(t, record.Row.Hidden, decoded.Row.Hidden)
	require.Equal(t, record.Row.Status, decoded.Row.Status)
	require.Equal(t, record.Row.CollectionVersionID, decoded.Row.CollectionVersionID)
	require.Len(t, decoded.Row.Fields, len(record.Row.Fields))
	for i := range record.Row.Fields {
		require.Equal(t, reflect.TypeOf(record.Row.Fields[i]), reflect.TypeOf(decoded.Row.Fields[i]), "field %d type", i)
	}
	require.Equal(t, record.Row.Fields[:11], decoded.Row.Fields[:11])
	decodedJSON, ok := decoded.Row.Fields[11].(client.JSON)
	require.True(t, ok)
	require.Equal(t, requireValue[client.JSON](t, record.Row.Fields[11]).Unwrap(), decodedJSON.Unwrap())
	require.Equal(t, record.Row.Fields[12:], decoded.Row.Fields[12:])

	reencoded, err := EncodeTraceRecord(decoded)
	require.NoError(t, err)
	require.Equal(t, encoded, reencoded)
}

func TestTraceRecordPreservesNilAndEmptyDocID(t *testing.T) {
	for _, docID := range [][]byte{nil, {}} {
		encoded, err := EncodeTraceRecord(TraceRecord{DocID: docID})
		require.NoError(t, err)
		decoded, err := DecodeTraceRecord(encoded)
		require.NoError(t, err)
		if docID == nil {
			require.Nil(t, decoded.DocID)
		} else {
			require.NotNil(t, decoded.DocID)
		}
	}
}

func TestTraceRecordDeepCopiesBytes(t *testing.T) {
	record := TraceRecord{
		DocID: []byte{1, 2},
		Row: core.Doc{Fields: core.DocFields{
			[]byte{3, 4},
			[][]byte{{5, 6}},
			core.Doc{Fields: core.DocFields{[]byte{7, 8}}},
		}},
	}
	encoded, err := EncodeTraceRecord(record)
	require.NoError(t, err)

	record.DocID[0] = 9
	requireValue[[]byte](t, record.Row.Fields[0])[0] = 9
	requireValue[[][]byte](t, record.Row.Fields[1])[0][0] = 9
	nested := requireValue[core.Doc](t, record.Row.Fields[2])
	requireValue[[]byte](t, nested.Fields[0])[0] = 9

	decoded, err := DecodeTraceRecord(encoded)
	require.NoError(t, err)
	require.Equal(t, []byte{1, 2}, decoded.DocID)
	require.Equal(t, []byte{3, 4}, decoded.Row.Fields[0])
	require.Equal(t, [][]byte{{5, 6}}, decoded.Row.Fields[1])
	require.Equal(t, []byte{7, 8}, requireValue[core.Doc](t, decoded.Row.Fields[2]).Fields[0])

	decoded.DocID[0] = 10
	requireValue[[]byte](t, decoded.Row.Fields[0])[0] = 10
	decodedAgain, err := DecodeTraceRecord(encoded)
	require.NoError(t, err)
	require.Equal(t, []byte{1, 2}, decodedAgain.DocID)
	require.Equal(t, []byte{3, 4}, decodedAgain.Row.Fields[0])
}

func TestTraceRecordRejectsInvalidValues(t *testing.T) {
	_, err := EncodeTraceRecord(TraceRecord{Row: core.Doc{Fields: core.DocFields{make(chan struct{})}}})
	require.ErrorContains(t, err, "unsupported row value type")
}

func TestTraceRecordRejectsInvalidEncoding(t *testing.T) {
	em, err := client.CborEncodingOptions().EncMode()
	require.NoError(t, err)
	valid, err := EncodeTraceRecord(TraceRecord{DocID: []byte("id")})
	require.NoError(t, err)
	unknownValue, err := encodeTag(em, 99998, nil)
	require.NoError(t, err)
	nonDocument, err := encodeValue(em, "not a document")
	require.NoError(t, err)

	nonCanonical := append([]byte(nil), valid...)
	nonCanonical = append(nonCanonical[:1], append([]byte{0x98, 0x02}, nonCanonical[2:]...)...)
	cases := []struct {
		name string
		data []byte
	}{
		{name: "empty", data: nil},
		{name: "version only", data: []byte{codecVersion}},
		{name: "unknown version", data: append([]byte{2}, valid[1:]...)},
		{name: "invalid CBOR", data: []byte{codecVersion, 0xff}},
		{name: "wrong schema", data: versionedMarshal(t, em, []any{[]byte("id")})},
		{name: "wrong document ID type", data: versionedMarshal(t, em, []any{"id", nonDocument})},
		{name: "unknown row value tag", data: versionedMarshal(t, em, []any{[]byte("id"), unknownValue})},
		{name: "non-document row value", data: versionedMarshal(t, em, []any{[]byte("id"), nonDocument})},
		{name: "trailing CBOR item", data: append(append([]byte(nil), valid...), 0x00)},
		{name: "non-canonical array", data: nonCanonical},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			_, err := DecodeTraceRecord(test.data)
			require.Error(t, err)
		})
	}
	for i := range valid {
		_, err := DecodeTraceRecord(valid[:i])
		require.Error(t, err, "truncated at byte %d", i)
	}
}

func versionedMarshal(t *testing.T, em cbor.EncMode, value any) []byte {
	t.Helper()
	encoded, err := em.Marshal(value)
	require.NoError(t, err)
	return append([]byte{codecVersion}, encoded...)
}
