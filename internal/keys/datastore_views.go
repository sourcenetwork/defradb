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
	"math"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/internal/encoding"
)

const (
	VIEW_DIRTY        = "/vd"
	VIEW_INVALIDATION = "/vi"
	VIEW_TRACE        = "/vt"
	VIEW_ROW          = "/vr"
	VIEW_WORK         = "/vw"
	VIEW_STATE        = "/vs"
)

// ViewWorkKind identifies the two kinds of durable view work.
type ViewWorkKind byte

const (
	ViewWorkContinuation ViewWorkKind = 'c'
	ViewWorkRow          ViewWorkKind = 'r'
)

// ViewDirtyKey identifies one document in a writer-transaction handoff group.
type ViewDirtyKey struct {
	Sequence uint64
	Ordinal  uint64
	parts    uint8
}

// ViewInvalidationKey identifies one durable rebuild request.
type ViewInvalidationKey struct {
	SubjectShortID uint32
	ControlID      [16]byte
	parts          uint8
}

// ViewTraceKey identifies one document entry in a view trace.
type ViewTraceKey struct {
	ViewShortID uint32
	Epoch       uint64
	TraceID     []byte
	IndexKey    []byte
	DocShortID  uint64
	parts       uint8
}

// ViewRowKey identifies one materialized view outcome.
type ViewRowKey struct {
	ViewShortID uint32
	Epoch       uint64
	RowKey      []byte
	parts       uint8
}

// ViewWorkKey identifies one durable continuation or queued row.
type ViewWorkKey struct {
	ViewShortID uint32
	Epoch       uint64
	Kind        ViewWorkKind
	WorkID      []byte
	parts       uint8
}

// ViewStateKey identifies the lifecycle state of one view.
type ViewStateKey struct {
	ViewShortID uint32
	parts       uint8
}

// These keys intentionally have no GetCollectionShortID method: the view worker
// manages collection locks explicitly instead of through CollectionedKey.

func NewViewDirtyPrefix() ViewDirtyKey {
	return ViewDirtyKey{}
}

func NewViewDirtySequencePrefix(sequence uint64) ViewDirtyKey {
	return ViewDirtyKey{Sequence: sequence, parts: 1}
}

func NewViewDirtyKey(sequence, ordinal uint64) ViewDirtyKey {
	return ViewDirtyKey{Sequence: sequence, Ordinal: ordinal, parts: 2}
}

func (k ViewDirtyKey) Bytes() []byte {
	b := []byte(VIEW_DIRTY)
	if k.parts > 0 {
		b = appendViewUint(b, k.Sequence)
	}
	if k.parts > 1 {
		b = appendViewUint(b, k.Ordinal)
	}
	return finishViewPrefix(b, k.parts < 2)
}

func (k ViewDirtyKey) ToString() string { return string(k.Bytes()) }

func DecodeViewDirtyKey(raw []byte) (ViewDirtyKey, error) {
	data, err := decodeViewRoot(raw, VIEW_DIRTY)
	if err != nil {
		return ViewDirtyKey{}, err
	}
	data, sequence, err := decodeViewUint(data)
	if err != nil {
		return ViewDirtyKey{}, err
	}
	data, err = consumeViewSeparator(data)
	if err != nil {
		return ViewDirtyKey{}, err
	}
	data, ordinal, err := decodeViewUint(data)
	if err != nil || len(data) != 0 {
		return ViewDirtyKey{}, ErrInvalidKey
	}
	return NewViewDirtyKey(sequence, ordinal), nil
}

func NewViewInvalidationPrefix() ViewInvalidationKey {
	return ViewInvalidationKey{}
}

func NewViewInvalidationSubjectPrefix(subjectShortID uint32) ViewInvalidationKey {
	return ViewInvalidationKey{SubjectShortID: subjectShortID, parts: 1}
}

func NewViewInvalidationKey(subjectShortID uint32, controlID [16]byte) ViewInvalidationKey {
	return ViewInvalidationKey{SubjectShortID: subjectShortID, ControlID: controlID, parts: 2}
}

func (k ViewInvalidationKey) Bytes() []byte {
	b := []byte(VIEW_INVALIDATION)
	if k.parts > 0 {
		b = appendViewUint(b, uint64(k.SubjectShortID))
	}
	if k.parts > 1 {
		b = appendViewBytes(b, k.ControlID[:])
	}
	return finishViewPrefix(b, k.parts < 2)
}

func (k ViewInvalidationKey) ToString() string { return string(k.Bytes()) }

func DecodeViewInvalidationKey(raw []byte) (ViewInvalidationKey, error) {
	data, err := decodeViewRoot(raw, VIEW_INVALIDATION)
	if err != nil {
		return ViewInvalidationKey{}, err
	}
	data, subjectShortID, err := decodeViewUint32(data)
	if err != nil {
		return ViewInvalidationKey{}, err
	}
	data, err = consumeViewSeparator(data)
	if err != nil {
		return ViewInvalidationKey{}, err
	}
	data, controlIDBytes, err := decodeViewBytes(data)
	if err != nil || len(data) != 0 || len(controlIDBytes) != len([16]byte{}) {
		return ViewInvalidationKey{}, ErrInvalidKey
	}
	var controlID [16]byte
	copy(controlID[:], controlIDBytes)
	return NewViewInvalidationKey(subjectShortID, controlID), nil
}

func NewViewTracePrefix() ViewTraceKey {
	return ViewTraceKey{}
}

func NewViewTraceViewPrefix(viewShortID uint32) ViewTraceKey {
	return ViewTraceKey{ViewShortID: viewShortID, parts: 1}
}

func NewViewTraceEpochPrefix(viewShortID uint32, epoch uint64) ViewTraceKey {
	return ViewTraceKey{ViewShortID: viewShortID, Epoch: epoch, parts: 2}
}

func NewViewTraceIDPrefix(viewShortID uint32, epoch uint64, traceID []byte) ViewTraceKey {
	return ViewTraceKey{ViewShortID: viewShortID, Epoch: epoch, TraceID: traceID, parts: 3}
}

func NewViewTraceIndexPrefix(viewShortID uint32, epoch uint64, traceID, indexKey []byte) ViewTraceKey {
	return ViewTraceKey{
		ViewShortID: viewShortID,
		Epoch:       epoch,
		TraceID:     traceID,
		IndexKey:    indexKey,
		parts:       4,
	}
}

func NewViewTraceKey(
	viewShortID uint32,
	epoch uint64,
	traceID, indexKey []byte,
	docShortID uint64,
) ViewTraceKey {
	return ViewTraceKey{
		ViewShortID: viewShortID,
		Epoch:       epoch,
		TraceID:     traceID,
		IndexKey:    indexKey,
		DocShortID:  docShortID,
		parts:       5,
	}
}

func (k ViewTraceKey) Bytes() []byte {
	b := []byte(VIEW_TRACE)
	if k.parts > 0 {
		b = appendViewUint(b, uint64(k.ViewShortID))
	}
	if k.parts > 1 {
		b = appendViewUint(b, k.Epoch)
	}
	if k.parts > 2 {
		b = appendViewBytes(b, k.TraceID)
	}
	if k.parts > 3 {
		b = appendViewBytes(b, k.IndexKey)
	}
	if k.parts > 4 {
		b = append(b, '/')
		b = append(b, EncodeDocShortID(k.DocShortID)...)
	}
	return finishViewPrefix(b, k.parts < 5)
}

func (k ViewTraceKey) ToString() string { return string(k.Bytes()) }

func DecodeViewTraceKey(raw []byte) (ViewTraceKey, error) {
	data, err := decodeViewRoot(raw, VIEW_TRACE)
	if err != nil {
		return ViewTraceKey{}, err
	}
	data, viewShortID, err := decodeViewUint32(data)
	if err != nil {
		return ViewTraceKey{}, err
	}
	data, err = consumeViewSeparator(data)
	if err != nil {
		return ViewTraceKey{}, err
	}
	data, epoch, err := decodeViewUint(data)
	if err != nil {
		return ViewTraceKey{}, err
	}
	data, err = consumeViewSeparator(data)
	if err != nil {
		return ViewTraceKey{}, err
	}
	data, traceID, err := decodeViewBytes(data)
	if err != nil {
		return ViewTraceKey{}, err
	}
	data, err = consumeViewSeparator(data)
	if err != nil {
		return ViewTraceKey{}, err
	}
	data, indexKey, err := decodeViewBytes(data)
	if err != nil {
		return ViewTraceKey{}, err
	}
	data, err = consumeViewSeparator(data)
	if err != nil {
		return ViewTraceKey{}, err
	}
	data, docShortID, err := decodeViewDocShortID(data)
	if err != nil || len(data) != 0 {
		return ViewTraceKey{}, ErrInvalidKey
	}
	return NewViewTraceKey(viewShortID, epoch, traceID, indexKey, docShortID), nil
}

func NewViewRowPrefix() ViewRowKey {
	return ViewRowKey{}
}

func NewViewRowViewPrefix(viewShortID uint32) ViewRowKey {
	return ViewRowKey{ViewShortID: viewShortID, parts: 1}
}

func NewViewRowEpochPrefix(viewShortID uint32, epoch uint64) ViewRowKey {
	return ViewRowKey{ViewShortID: viewShortID, Epoch: epoch, parts: 2}
}

func NewViewRowKey(viewShortID uint32, epoch uint64, rowKey []byte) ViewRowKey {
	return ViewRowKey{ViewShortID: viewShortID, Epoch: epoch, RowKey: rowKey, parts: 3}
}

func (k ViewRowKey) Bytes() []byte {
	b := []byte(VIEW_ROW)
	if k.parts > 0 {
		b = appendViewUint(b, uint64(k.ViewShortID))
	}
	if k.parts > 1 {
		b = appendViewUint(b, k.Epoch)
	}
	if k.parts > 2 {
		b = appendViewBytes(b, k.RowKey)
	}
	return finishViewPrefix(b, k.parts < 3)
}

func (k ViewRowKey) ToString() string { return string(k.Bytes()) }

func DecodeViewRowKey(raw []byte) (ViewRowKey, error) {
	data, err := decodeViewRoot(raw, VIEW_ROW)
	if err != nil {
		return ViewRowKey{}, err
	}
	data, viewShortID, err := decodeViewUint32(data)
	if err != nil {
		return ViewRowKey{}, err
	}
	data, err = consumeViewSeparator(data)
	if err != nil {
		return ViewRowKey{}, err
	}
	data, epoch, err := decodeViewUint(data)
	if err != nil {
		return ViewRowKey{}, err
	}
	data, err = consumeViewSeparator(data)
	if err != nil {
		return ViewRowKey{}, err
	}
	data, rowKey, err := decodeViewBytes(data)
	if err != nil || len(data) != 0 {
		return ViewRowKey{}, ErrInvalidKey
	}
	return NewViewRowKey(viewShortID, epoch, rowKey), nil
}

func NewViewWorkPrefix() ViewWorkKey {
	return ViewWorkKey{}
}

func NewViewWorkViewPrefix(viewShortID uint32) ViewWorkKey {
	return ViewWorkKey{ViewShortID: viewShortID, parts: 1}
}

func NewViewWorkEpochPrefix(viewShortID uint32, epoch uint64) ViewWorkKey {
	return ViewWorkKey{ViewShortID: viewShortID, Epoch: epoch, parts: 2}
}

func NewViewWorkKindPrefix(viewShortID uint32, epoch uint64, kind ViewWorkKind) ViewWorkKey {
	return ViewWorkKey{ViewShortID: viewShortID, Epoch: epoch, Kind: kind, parts: 3}
}

func NewViewWorkKey(viewShortID uint32, epoch uint64, kind ViewWorkKind, workID []byte) ViewWorkKey {
	return ViewWorkKey{ViewShortID: viewShortID, Epoch: epoch, Kind: kind, WorkID: workID, parts: 4}
}

func (k ViewWorkKey) Bytes() []byte {
	b := []byte(VIEW_WORK)
	if k.parts > 0 {
		b = appendViewUint(b, uint64(k.ViewShortID))
	}
	if k.parts > 1 {
		b = appendViewUint(b, k.Epoch)
	}
	if k.parts > 2 {
		b = append(b, '/', byte(k.Kind))
	}
	if k.parts > 3 {
		b = appendViewBytes(b, k.WorkID)
	}
	return finishViewPrefix(b, k.parts < 4)
}

func (k ViewWorkKey) ToString() string { return string(k.Bytes()) }

func DecodeViewWorkKey(raw []byte) (ViewWorkKey, error) {
	data, err := decodeViewRoot(raw, VIEW_WORK)
	if err != nil {
		return ViewWorkKey{}, err
	}
	data, viewShortID, err := decodeViewUint32(data)
	if err != nil {
		return ViewWorkKey{}, err
	}
	data, err = consumeViewSeparator(data)
	if err != nil {
		return ViewWorkKey{}, err
	}
	data, epoch, err := decodeViewUint(data)
	if err != nil {
		return ViewWorkKey{}, err
	}
	data, err = consumeViewSeparator(data)
	if err != nil || len(data) == 0 {
		return ViewWorkKey{}, ErrInvalidKey
	}
	kind := ViewWorkKind(data[0])
	if kind != ViewWorkContinuation && kind != ViewWorkRow {
		return ViewWorkKey{}, ErrInvalidKey
	}
	data, err = consumeViewSeparator(data[1:])
	if err != nil {
		return ViewWorkKey{}, err
	}
	data, workID, err := decodeViewBytes(data)
	if err != nil || len(data) != 0 {
		return ViewWorkKey{}, ErrInvalidKey
	}
	return NewViewWorkKey(viewShortID, epoch, kind, workID), nil
}

func NewViewStatePrefix() ViewStateKey {
	return ViewStateKey{}
}

func NewViewStateKey(viewShortID uint32) ViewStateKey {
	return ViewStateKey{ViewShortID: viewShortID, parts: 1}
}

func (k ViewStateKey) Bytes() []byte {
	b := []byte(VIEW_STATE)
	if k.parts > 0 {
		b = appendViewUint(b, uint64(k.ViewShortID))
	}
	return finishViewPrefix(b, k.parts < 1)
}

func (k ViewStateKey) ToString() string { return string(k.Bytes()) }

func DecodeViewStateKey(raw []byte) (ViewStateKey, error) {
	data, err := decodeViewRoot(raw, VIEW_STATE)
	if err != nil {
		return ViewStateKey{}, err
	}
	data, viewShortID, err := decodeViewUint32(data)
	if err != nil || len(data) != 0 {
		return ViewStateKey{}, ErrInvalidKey
	}
	return NewViewStateKey(viewShortID), nil
}

// EncodeViewGroupKey returns the order-preserving concatenation of group values.
func EncodeViewGroupKey(values []client.NormalValue) []byte {
	var data []byte
	for _, value := range values {
		data = encoding.EncodeFieldValue(data, value, false)
	}
	return data
}

// DecodeViewGroupKey decodes exactly one value for every supplied field kind.
func DecodeViewGroupKey(data []byte, kinds []client.FieldKind) ([]client.NormalValue, error) {
	values := make([]client.NormalValue, len(kinds))
	var err error
	for i, kind := range kinds {
		if kind == nil {
			return nil, ErrInvalidFieldValue
		}
		data, values[i], err = encoding.DecodeFieldValue(data, false, kind)
		if err != nil {
			return nil, err
		}
	}
	if len(data) != 0 {
		return nil, ErrInvalidKey
	}
	return values, nil
}

func appendViewUint(data []byte, value uint64) []byte {
	data = append(data, '/')
	return encoding.EncodeUvarintAscending(data, value)
}

func appendViewBytes(data, value []byte) []byte {
	data = append(data, '/')
	return encoding.EncodeBytesAscending(data, value)
}

func finishViewPrefix(data []byte, prefix bool) []byte {
	if prefix {
		return append(data, '/')
	}
	return data
}

func decodeViewRoot(data []byte, root string) ([]byte, error) {
	if len(data) <= len(root) || !bytes.Equal(data[:len(root)], []byte(root)) || data[len(root)] != '/' {
		return nil, ErrInvalidKey
	}
	return data[len(root)+1:], nil
}

func consumeViewSeparator(data []byte) ([]byte, error) {
	if len(data) == 0 || data[0] != '/' {
		return nil, ErrInvalidKey
	}
	return data[1:], nil
}

func decodeViewUint(data []byte) ([]byte, uint64, error) {
	rest, value, err := encoding.DecodeUvarintAscending(data)
	if err != nil {
		return nil, 0, err
	}
	consumed := data[:len(data)-len(rest)]
	if !bytes.Equal(consumed, encoding.EncodeUvarintAscending(nil, value)) {
		return nil, 0, ErrInvalidKey
	}
	return rest, value, nil
}

func decodeViewUint32(data []byte) ([]byte, uint32, error) {
	rest, value, err := decodeViewUint(data)
	if err != nil || value == 0 || value > math.MaxUint32 {
		return nil, 0, ErrInvalidKey
	}
	return rest, uint32(value), nil
}

func decodeViewDocShortID(data []byte) ([]byte, uint64, error) {
	rest, value, err := DecodeDocShortIDPrefix(data)
	if err != nil {
		return nil, 0, err
	}
	consumed := data[:len(data)-len(rest)]
	if !bytes.Equal(consumed, EncodeDocShortID(value)) {
		return nil, 0, ErrInvalidKey
	}
	return rest, value, nil
}

func decodeViewBytes(data []byte) ([]byte, []byte, error) {
	rest, value, err := encoding.DecodeBytesAscending(data)
	if err != nil {
		return nil, nil, err
	}
	consumed := data[:len(data)-len(rest)]
	if !bytes.Equal(consumed, encoding.EncodeBytesAscending(nil, value)) {
		return nil, nil, ErrInvalidKey
	}
	return rest, value, nil
}
