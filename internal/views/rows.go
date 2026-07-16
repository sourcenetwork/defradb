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
	"encoding/json"
	"fmt"
	"time"

	"github.com/fxamacker/cbor/v2"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/immutable"
)

const codecVersion byte = 1

// These tags are private to the view-state format. Their values are persisted
// and must not be changed without incrementing codecVersion.
const (
	tagRowArm uint64 = 60000 + iota
	tagErrorArm
	tagNil
	tagBool
	tagInt
	tagInt64
	tagUint
	tagUint64
	tagFloat32
	tagFloat64
	tagString
	tagBytes
	tagTime
	tagJSON
	tagDoc
	tagDocs
	tagBools
	tagInts
	tagInt64s
	tagUints
	tagUint64s
	tagFloat32s
	tagFloat64s
	tagStrings
	tagBytesArray
	tagTimes
	tagOptionalBools
	tagOptionalInt64s
	tagOptionalFloat32s
	tagOptionalFloat64s
	tagOptionalStrings
	tagOptionalTimes
	tagJSONObject
	tagJSONArray
)

// EvaluationError is a recoverable, data-dependent row evaluation failure.
type EvaluationError struct {
	Code    string
	Path    []string
	Details map[string]any
}

// RowOutcome is exactly one assembled row or evaluation error.
type RowOutcome struct {
	DocShortID      uint64
	Row             *core.Doc
	EvaluationError *EvaluationError
}

// DirtyEntry identifies one committed document write awaiting view maintenance.
type DirtyEntry struct {
	Timestamp         int64
	CaptureGroupID    [16]byte
	GroupSize         uint32
	CollectionShortID uint32
	DocShortID        uint64
	DocID             []byte
}

// TraceRecord is one projected source row persisted in a dataflow trace.
type TraceRecord struct {
	DocID []byte
	Row   core.Doc
}

// EncodeRowOutcome encodes an outcome as one version byte followed by canonical CBOR.
func EncodeRowOutcome(outcome RowOutcome) ([]byte, error) {
	if (outcome.Row == nil) == (outcome.EvaluationError == nil) {
		return nil, fmt.Errorf("row outcome must contain exactly one row or evaluation error")
	}

	em, err := client.CborEncodingOptions().EncMode()
	if err != nil {
		return nil, fmt.Errorf("create CBOR encoder: %w", err)
	}

	var arm cbor.RawMessage
	if outcome.Row != nil {
		row, err := encodeValue(em, *outcome.Row)
		if err != nil {
			return nil, err
		}
		arm, err = encodeTag(em, tagRowArm, row)
		if err != nil {
			return nil, fmt.Errorf("encode row arm: %w", err)
		}
	} else {
		arm, err = encodeEvaluationError(em, *outcome.EvaluationError)
		if err != nil {
			return nil, err
		}
	}

	body, err := em.Marshal([]any{outcome.DocShortID, arm})
	if err != nil {
		return nil, fmt.Errorf("encode row outcome: %w", err)
	}
	return append([]byte{codecVersion}, body...), nil
}

// DecodeRowOutcome decodes a versioned row outcome.
func DecodeRowOutcome(data []byte) (RowOutcome, error) {
	body, err := decodeVersion(data)
	if err != nil {
		return RowOutcome{}, err
	}

	items, err := decodeArray(body, 2, "row outcome")
	if err != nil {
		return RowOutcome{}, err
	}
	result := RowOutcome{}
	result.DocShortID, err = decodeRequired[uint64](items[0])
	if err != nil {
		return RowOutcome{}, fmt.Errorf("decode row outcome document short ID: %w", err)
	}

	arm, err := decodeTag(items[1])
	if err != nil {
		return RowOutcome{}, fmt.Errorf("decode row outcome arm: %w", err)
	}
	switch arm.Number {
	case tagRowArm:
		value, err := decodeValue(arm.Content)
		if err != nil {
			return RowOutcome{}, fmt.Errorf("decode row: %w", err)
		}
		row, ok := value.(core.Doc)
		if !ok {
			return RowOutcome{}, fmt.Errorf("row arm contains %T, expected core.Doc", value)
		}
		result.Row = &row
	case tagErrorArm:
		evaluationError, err := decodeEvaluationError(arm.Content)
		if err != nil {
			return RowOutcome{}, err
		}
		result.EvaluationError = &evaluationError
	default:
		return RowOutcome{}, fmt.Errorf("unknown row outcome arm tag %d", arm.Number)
	}
	return result, nil
}

// DecodeRowOutcomeStrict decodes an outcome and rejects noncanonical encodings.
func DecodeRowOutcomeStrict(data []byte) (RowOutcome, error) {
	outcome, err := DecodeRowOutcome(data)
	if err != nil {
		return RowOutcome{}, err
	}
	canonical, err := EncodeRowOutcome(outcome)
	if err != nil {
		return RowOutcome{}, err
	}
	if !bytes.Equal(data, canonical) {
		return RowOutcome{}, fmt.Errorf("row outcome is not canonically encoded")
	}
	return outcome, nil
}

// EncodeDirtyEntry encodes a dirty entry as one version byte followed by canonical CBOR.
func EncodeDirtyEntry(entry DirtyEntry) ([]byte, error) {
	em, err := client.CborEncodingOptions().EncMode()
	if err != nil {
		return nil, fmt.Errorf("create CBOR encoder: %w", err)
	}
	body, err := em.Marshal([]any{
		entry.Timestamp,
		entry.CaptureGroupID[:],
		entry.GroupSize,
		entry.CollectionShortID,
		entry.DocShortID,
		entry.DocID,
	})
	if err != nil {
		return nil, fmt.Errorf("encode dirty entry: %w", err)
	}
	return append([]byte{codecVersion}, body...), nil
}

// DecodeDirtyEntry decodes a versioned dirty entry.
func DecodeDirtyEntry(data []byte) (DirtyEntry, error) {
	body, err := decodeVersion(data)
	if err != nil {
		return DirtyEntry{}, err
	}
	items, err := decodeArray(body, 6, "dirty entry")
	if err != nil {
		return DirtyEntry{}, err
	}

	result := DirtyEntry{}
	result.Timestamp, err = decodeRequired[int64](items[0])
	if err != nil {
		return DirtyEntry{}, fmt.Errorf("decode dirty timestamp: %w", err)
	}
	var captureGroupID []byte
	if err := cbor.Unmarshal(items[1], &captureGroupID); err != nil {
		return DirtyEntry{}, fmt.Errorf("decode dirty capture group ID: %w", err)
	}
	if len(captureGroupID) != len(result.CaptureGroupID) {
		return DirtyEntry{}, fmt.Errorf(
			"dirty capture group ID has length %d, expected %d",
			len(captureGroupID),
			len(result.CaptureGroupID),
		)
	}
	copy(result.CaptureGroupID[:], captureGroupID)
	result.GroupSize, err = decodeRequired[uint32](items[2])
	if err != nil {
		return DirtyEntry{}, fmt.Errorf("decode dirty group size: %w", err)
	}
	result.CollectionShortID, err = decodeRequired[uint32](items[3])
	if err != nil {
		return DirtyEntry{}, fmt.Errorf("decode dirty collection short ID: %w", err)
	}
	result.DocShortID, err = decodeRequired[uint64](items[4])
	if err != nil {
		return DirtyEntry{}, fmt.Errorf("decode dirty document short ID: %w", err)
	}
	if err := cbor.Unmarshal(items[5], &result.DocID); err != nil {
		return DirtyEntry{}, fmt.Errorf("decode dirty document ID: %w", err)
	}
	return result, nil
}

// EncodeTraceRecord encodes a trace record as one version byte followed by canonical CBOR.
func EncodeTraceRecord(record TraceRecord) ([]byte, error) {
	em, err := client.CborEncodingOptions().EncMode()
	if err != nil {
		return nil, fmt.Errorf("create CBOR encoder: %w", err)
	}
	row, err := encodeValue(em, record.Row)
	if err != nil {
		return nil, fmt.Errorf("encode trace row: %w", err)
	}
	body, err := em.Marshal([]any{record.DocID, row})
	if err != nil {
		return nil, fmt.Errorf("encode trace record: %w", err)
	}
	return append([]byte{codecVersion}, body...), nil
}

// DecodeTraceRecord decodes a strictly canonical, versioned trace record.
func DecodeTraceRecord(data []byte) (TraceRecord, error) {
	body, err := decodeVersion(data)
	if err != nil {
		return TraceRecord{}, err
	}
	items, err := decodeArray(body, 2, "trace record")
	if err != nil {
		return TraceRecord{}, err
	}

	result := TraceRecord{}
	if err := cbor.Unmarshal(items[0], &result.DocID); err != nil {
		return TraceRecord{}, fmt.Errorf("decode trace document ID: %w", err)
	}
	value, err := decodeValue(items[1])
	if err != nil {
		return TraceRecord{}, fmt.Errorf("decode trace row: %w", err)
	}
	row, ok := value.(core.Doc)
	if !ok {
		return TraceRecord{}, fmt.Errorf("trace row contains %T, expected core.Doc", value)
	}
	result.Row = row

	canonical, err := EncodeTraceRecord(result)
	if err != nil {
		return TraceRecord{}, err
	}
	if !bytes.Equal(data, canonical) {
		return TraceRecord{}, fmt.Errorf("trace record is not canonically encoded")
	}
	return result, nil
}

func encodeEvaluationError(em cbor.EncMode, evaluationError EvaluationError) (cbor.RawMessage, error) {
	details := make(map[string]cbor.RawMessage, len(evaluationError.Details))
	if evaluationError.Details == nil {
		details = nil
	}
	for key, value := range evaluationError.Details {
		encoded, err := encodeValue(em, value)
		if err != nil {
			return nil, fmt.Errorf("encode evaluation error detail %q: %w", key, err)
		}
		details[key] = encoded
	}
	return encodeTag(em, tagErrorArm, []any{evaluationError.Code, evaluationError.Path, details})
}

func decodeEvaluationError(data cbor.RawMessage) (EvaluationError, error) {
	items, err := decodeArray(data, 3, "evaluation error")
	if err != nil {
		return EvaluationError{}, err
	}
	result := EvaluationError{}
	result.Code, err = decodeRequired[string](items[0])
	if err != nil {
		return EvaluationError{}, fmt.Errorf("decode evaluation error code: %w", err)
	}
	if err := cbor.Unmarshal(items[1], &result.Path); err != nil {
		return EvaluationError{}, fmt.Errorf("decode evaluation error path: %w", err)
	}
	var details map[string]cbor.RawMessage
	if err := cbor.Unmarshal(items[2], &details); err != nil {
		return EvaluationError{}, fmt.Errorf("decode evaluation error details: %w", err)
	}
	if details != nil {
		result.Details = make(map[string]any, len(details))
	}
	for key, encoded := range details {
		value, err := decodeValue(encoded)
		if err != nil {
			return EvaluationError{}, fmt.Errorf("decode evaluation error detail %q: %w", key, err)
		}
		result.Details[key] = value
	}
	return result, nil
}

func encodeValue(em cbor.EncMode, value any) (cbor.RawMessage, error) {
	var tag uint64
	var content any
	switch value := value.(type) {
	case nil:
		tag, content = tagNil, nil
	case bool:
		tag, content = tagBool, value
	case int:
		tag, content = tagInt, value
	case int64:
		tag, content = tagInt64, value
	case uint:
		tag, content = tagUint, value
	case uint64:
		tag, content = tagUint64, value
	case float32:
		tag, content = tagFloat32, value
	case float64:
		tag, content = tagFloat64, value
	case string:
		tag, content = tagString, value
	case []byte:
		tag, content = tagBytes, value
	case time.Time:
		tag, content = tagTime, value.Format(time.RFC3339Nano)
	case client.JSON:
		encoded, err := json.Marshal(value.Unwrap())
		if err != nil {
			return nil, fmt.Errorf("encode JSON: %w", err)
		}
		tag, content = tagJSON, encoded
	case map[string]any:
		encoded := make(map[string]cbor.RawMessage, len(value))
		if value == nil {
			encoded = nil
		}
		for key, item := range value {
			var err error
			encoded[key], err = encodeValue(em, item)
			if err != nil {
				return nil, fmt.Errorf("encode JSON field %q: %w", key, err)
			}
		}
		tag, content = tagJSONObject, encoded
	case []any:
		encoded := make([]cbor.RawMessage, len(value))
		if value == nil {
			encoded = nil
		}
		for i := range value {
			var err error
			encoded[i], err = encodeValue(em, value[i])
			if err != nil {
				return nil, fmt.Errorf("encode JSON item %d: %w", i, err)
			}
		}
		tag, content = tagJSONArray, encoded
	case core.Doc:
		encoded, err := encodeDoc(em, value)
		if err != nil {
			return nil, err
		}
		tag, content = tagDoc, encoded
	case []core.Doc:
		encoded := make([]cbor.RawMessage, len(value))
		if value == nil {
			encoded = nil
		}
		for i := range value {
			var err error
			encoded[i], err = encodeValue(em, value[i])
			if err != nil {
				return nil, fmt.Errorf("encode document %d: %w", i, err)
			}
		}
		tag, content = tagDocs, encoded
	case []bool:
		tag, content = tagBools, value
	case []int:
		tag, content = tagInts, value
	case []int64:
		tag, content = tagInt64s, value
	case []uint:
		tag, content = tagUints, value
	case []uint64:
		tag, content = tagUint64s, value
	case []float32:
		tag, content = tagFloat32s, value
	case []float64:
		tag, content = tagFloat64s, value
	case []string:
		tag, content = tagStrings, value
	case [][]byte:
		tag, content = tagBytesArray, value
	case []time.Time:
		encoded := make([]string, len(value))
		if value == nil {
			encoded = nil
		}
		for i := range value {
			encoded[i] = value[i].Format(time.RFC3339Nano)
		}
		tag, content = tagTimes, encoded
	case []immutable.Option[bool]:
		return encodeOptionSlice(em, tagOptionalBools, value)
	case []immutable.Option[int64]:
		return encodeOptionSlice(em, tagOptionalInt64s, value)
	case []immutable.Option[float32]:
		return encodeOptionSlice(em, tagOptionalFloat32s, value)
	case []immutable.Option[float64]:
		return encodeOptionSlice(em, tagOptionalFloat64s, value)
	case []immutable.Option[string]:
		return encodeOptionSlice(em, tagOptionalStrings, value)
	case []immutable.Option[time.Time]:
		return encodeOptionSlice(em, tagOptionalTimes, value)
	default:
		return nil, fmt.Errorf("unsupported row value type %T", value)
	}
	return encodeTag(em, tag, content)
}

func encodeDoc(em cbor.EncMode, doc core.Doc) (cbor.RawMessage, error) {
	fields := make([]cbor.RawMessage, len(doc.Fields))
	if doc.Fields == nil {
		fields = nil
	}
	for i, field := range doc.Fields {
		encoded, err := encodeValue(em, field)
		if err != nil {
			return nil, fmt.Errorf("encode document field %d: %w", i, err)
		}
		fields[i] = encoded
	}
	encoded, err := em.Marshal([]any{doc.Hidden, fields, uint8(doc.Status), doc.CollectionVersionID})
	if err != nil {
		return nil, fmt.Errorf("encode document: %w", err)
	}
	return encoded, nil
}

func encodeOptionSlice[T any](
	em cbor.EncMode,
	tag uint64,
	values []immutable.Option[T],
) (cbor.RawMessage, error) {
	var result []cbor.RawMessage
	if values != nil {
		result = make([]cbor.RawMessage, len(values))
	}
	for i := range values {
		var value any
		if values[i].HasValue() {
			value = values[i].Value()
		}
		encoded, err := encodeValue(em, value)
		if err != nil {
			return nil, fmt.Errorf("encode optional item %d: %w", i, err)
		}
		result[i] = encoded
	}
	return encodeTag(em, tag, result)
}

func encodeTag(em cbor.EncMode, number uint64, content any) (cbor.RawMessage, error) {
	encodedContent, err := em.Marshal(content)
	if err != nil {
		return nil, err
	}
	return em.Marshal(cbor.RawTag{Number: number, Content: encodedContent})
}

func decodeValue(data cbor.RawMessage) (any, error) {
	tag, err := decodeTag(data)
	if err != nil {
		return nil, err
	}
	switch tag.Number {
	case tagNil:
		if len(tag.Content) != 1 || tag.Content[0] != 0xf6 {
			return nil, fmt.Errorf("nil tag has non-null content")
		}
		return nil, nil
	case tagBool:
		return decodeRequired[bool](tag.Content)
	case tagInt:
		return decodeRequired[int](tag.Content)
	case tagInt64:
		return decodeRequired[int64](tag.Content)
	case tagUint:
		return decodeRequired[uint](tag.Content)
	case tagUint64:
		return decodeRequired[uint64](tag.Content)
	case tagFloat32:
		return decodeRequired[float32](tag.Content)
	case tagFloat64:
		return decodeRequired[float64](tag.Content)
	case tagString:
		return decodeRequired[string](tag.Content)
	case tagBytes:
		return decodeAs[[]byte](tag.Content)
	case tagTime:
		encoded, err := decodeRequired[string](tag.Content)
		if err != nil {
			return nil, err
		}
		return time.Parse(time.RFC3339Nano, encoded)
	case tagJSON:
		encoded, err := decodeAs[[]byte](tag.Content)
		if err != nil {
			return nil, err
		}
		return client.ParseJSONBytes(encoded)
	case tagJSONObject:
		encoded, err := decodeAs[map[string]cbor.RawMessage](tag.Content)
		if err != nil {
			return nil, err
		}
		var result map[string]any
		if encoded != nil {
			result = make(map[string]any, len(encoded))
		}
		for key, item := range encoded {
			result[key], err = decodeValue(item)
			if err != nil {
				return nil, fmt.Errorf("decode JSON field %q: %w", key, err)
			}
		}
		return result, nil
	case tagJSONArray:
		encoded, err := decodeAs[[]cbor.RawMessage](tag.Content)
		if err != nil {
			return nil, err
		}
		var result []any
		if encoded != nil {
			result = make([]any, len(encoded))
		}
		for i := range encoded {
			result[i], err = decodeValue(encoded[i])
			if err != nil {
				return nil, fmt.Errorf("decode JSON item %d: %w", i, err)
			}
		}
		return result, nil
	case tagDoc:
		return decodeDoc(tag.Content)
	case tagDocs:
		encoded, err := decodeAs[[]cbor.RawMessage](tag.Content)
		if err != nil {
			return nil, err
		}
		result := make([]core.Doc, len(encoded))
		if encoded == nil {
			result = nil
		}
		for i := range encoded {
			value, err := decodeValue(encoded[i])
			if err != nil {
				return nil, fmt.Errorf("decode document %d: %w", i, err)
			}
			doc, ok := value.(core.Doc)
			if !ok {
				return nil, fmt.Errorf("document array item %d contains %T", i, value)
			}
			result[i] = doc
		}
		return result, nil
	case tagBools:
		return decodeAs[[]bool](tag.Content)
	case tagInts:
		return decodeAs[[]int](tag.Content)
	case tagInt64s:
		return decodeAs[[]int64](tag.Content)
	case tagUints:
		return decodeAs[[]uint](tag.Content)
	case tagUint64s:
		return decodeAs[[]uint64](tag.Content)
	case tagFloat32s:
		return decodeAs[[]float32](tag.Content)
	case tagFloat64s:
		return decodeAs[[]float64](tag.Content)
	case tagStrings:
		return decodeAs[[]string](tag.Content)
	case tagBytesArray:
		return decodeAs[[][]byte](tag.Content)
	case tagTimes:
		encoded, err := decodeAs[[]string](tag.Content)
		if err != nil {
			return nil, err
		}
		result := make([]time.Time, len(encoded))
		if encoded == nil {
			result = nil
		}
		for i := range encoded {
			result[i], err = time.Parse(time.RFC3339Nano, encoded[i])
			if err != nil {
				return nil, fmt.Errorf("decode time %d: %w", i, err)
			}
		}
		return result, nil
	case tagOptionalBools:
		return decodeOptions[bool](tag.Content)
	case tagOptionalInt64s:
		return decodeOptions[int64](tag.Content)
	case tagOptionalFloat32s:
		return decodeOptions[float32](tag.Content)
	case tagOptionalFloat64s:
		return decodeOptions[float64](tag.Content)
	case tagOptionalStrings:
		return decodeOptions[string](tag.Content)
	case tagOptionalTimes:
		return decodeOptions[time.Time](tag.Content)
	default:
		return nil, fmt.Errorf("unknown row value tag %d", tag.Number)
	}
}

func decodeDoc(data cbor.RawMessage) (core.Doc, error) {
	items, err := decodeArray(data, 4, "document")
	if err != nil {
		return core.Doc{}, err
	}
	result := core.Doc{}
	result.Hidden, err = decodeRequired[bool](items[0])
	if err != nil {
		return core.Doc{}, fmt.Errorf("decode document hidden flag: %w", err)
	}
	var fields []cbor.RawMessage
	if err := cbor.Unmarshal(items[1], &fields); err != nil {
		return core.Doc{}, fmt.Errorf("decode document fields: %w", err)
	}
	if fields != nil {
		result.Fields = make(core.DocFields, len(fields))
	}
	for i := range fields {
		result.Fields[i], err = decodeValue(fields[i])
		if err != nil {
			return core.Doc{}, fmt.Errorf("decode document field %d: %w", i, err)
		}
	}
	status, err := decodeRequired[uint8](items[2])
	if err != nil {
		return core.Doc{}, fmt.Errorf("decode document status: %w", err)
	}
	result.Status = client.DocumentStatus(status)
	result.CollectionVersionID, err = decodeRequired[string](items[3])
	if err != nil {
		return core.Doc{}, fmt.Errorf("decode document collection version ID: %w", err)
	}
	return result, nil
}

func decodeOptions[T any](data cbor.RawMessage) ([]immutable.Option[T], error) {
	encoded, err := decodeAs[[]cbor.RawMessage](data)
	if err != nil {
		return nil, err
	}
	result := make([]immutable.Option[T], len(encoded))
	if encoded == nil {
		result = nil
	}
	for i := range encoded {
		value, err := decodeValue(encoded[i])
		if err != nil {
			return nil, fmt.Errorf("decode optional item %d: %w", i, err)
		}
		if value == nil {
			result[i] = immutable.None[T]()
			continue
		}
		typed, ok := value.(T)
		if !ok {
			return nil, fmt.Errorf("optional item %d contains %T", i, value)
		}
		result[i] = immutable.Some(typed)
	}
	return result, nil
}

func decodeAs[T any](data cbor.RawMessage) (T, error) {
	var value T
	if err := cbor.Unmarshal(data, &value); err != nil {
		return value, err
	}
	return value, nil
}

func decodeRequired[T any](data cbor.RawMessage) (T, error) {
	var value *T
	if err := cbor.Unmarshal(data, &value); err != nil {
		var zero T
		return zero, err
	}
	if value == nil {
		var zero T
		return zero, fmt.Errorf("required value is null")
	}
	return *value, nil
}

func decodeTag(data cbor.RawMessage) (cbor.RawTag, error) {
	var tag cbor.RawTag
	if err := cbor.Unmarshal(data, &tag); err != nil {
		return cbor.RawTag{}, err
	}
	return tag, nil
}

func decodeArray(data []byte, length int, name string) ([]cbor.RawMessage, error) {
	var items []cbor.RawMessage
	if err := cbor.Unmarshal(data, &items); err != nil {
		return nil, fmt.Errorf("decode %s: %w", name, err)
	}
	if len(items) != length {
		return nil, fmt.Errorf("invalid %s field count %d, expected %d", name, len(items), length)
	}
	return items, nil
}

func decodeVersion(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("missing codec version")
	}
	if data[0] != codecVersion {
		return nil, fmt.Errorf("unknown codec version %d", data[0])
	}
	if len(data) == 1 {
		return nil, fmt.Errorf("missing CBOR body")
	}
	return data[1:], nil
}
