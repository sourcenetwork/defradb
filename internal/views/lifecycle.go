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
	"fmt"

	"github.com/fxamacker/cbor/v2"

	"github.com/sourcenetwork/defradb/client"
)

// ViewLifecycle values are persisted and must remain stable.
type ViewLifecycle string

const (
	ViewLifecycleBuilding   ViewLifecycle = "building"
	ViewLifecycleActive     ViewLifecycle = "active"
	ViewLifecycleRebuilding ViewLifecycle = "rebuilding"
	ViewLifecycleDegraded   ViewLifecycle = "degraded"
	ViewLifecycleDropping   ViewLifecycle = "dropping"
)

const ViewStateVersion uint8 = 1

// ViewState is persisted as one version byte followed by an eight-field canonical CBOR array.
type ViewState struct {
	Version          uint8
	Lifecycle        ViewLifecycle
	DegradedReason   string
	Fingerprint      string
	BuildEpoch       uint64
	AbandonedThrough uint64
	ScanCursors      map[string][]byte
	EvaluationErrors uint64
	StepCount        uint64
}

// EncodeViewState preserves the fixed field order of the durable state record.
func EncodeViewState(state ViewState) ([]byte, error) {
	if err := state.validate(); err != nil {
		return nil, err
	}
	em, err := client.CborEncodingOptions().EncMode()
	if err != nil {
		return nil, fmt.Errorf("create CBOR encoder: %w", err)
	}
	body, err := em.Marshal([]any{
		string(state.Lifecycle),
		state.DegradedReason,
		state.Fingerprint,
		state.BuildEpoch,
		state.AbandonedThrough,
		state.ScanCursors,
		state.EvaluationErrors,
		state.StepCount,
	})
	if err != nil {
		return nil, fmt.Errorf("encode view state: %w", err)
	}
	return append([]byte{state.Version}, body...), nil
}

// DecodeViewState accepts only the canonical durable representation.
func DecodeViewState(data []byte) (ViewState, error) {
	body, err := decodeVersion(data)
	if err != nil {
		return ViewState{}, err
	}
	items, err := decodeArray(body, 8, "view state")
	if err != nil {
		return ViewState{}, err
	}

	result := ViewState{Version: data[0]}
	lifecycle, err := decodeRequired[string](items[0])
	if err != nil {
		return ViewState{}, fmt.Errorf("decode view state lifecycle: %w", err)
	}
	result.Lifecycle = ViewLifecycle(lifecycle)
	result.DegradedReason, err = decodeRequired[string](items[1])
	if err != nil {
		return ViewState{}, fmt.Errorf("decode view state degraded reason: %w", err)
	}
	result.Fingerprint, err = decodeRequired[string](items[2])
	if err != nil {
		return ViewState{}, fmt.Errorf("decode view state fingerprint: %w", err)
	}
	result.BuildEpoch, err = decodeRequired[uint64](items[3])
	if err != nil {
		return ViewState{}, fmt.Errorf("decode view state build epoch: %w", err)
	}
	result.AbandonedThrough, err = decodeRequired[uint64](items[4])
	if err != nil {
		return ViewState{}, fmt.Errorf("decode view state abandoned through: %w", err)
	}
	if err := cbor.Unmarshal(items[5], &result.ScanCursors); err != nil {
		return ViewState{}, fmt.Errorf("decode view state scan cursors: %w", err)
	}
	result.EvaluationErrors, err = decodeRequired[uint64](items[6])
	if err != nil {
		return ViewState{}, fmt.Errorf("decode view state evaluation errors: %w", err)
	}
	result.StepCount, err = decodeRequired[uint64](items[7])
	if err != nil {
		return ViewState{}, fmt.Errorf("decode view state step count: %w", err)
	}
	if err := result.validate(); err != nil {
		return ViewState{}, err
	}

	canonical, err := EncodeViewState(result)
	if err != nil {
		return ViewState{}, err
	}
	if !bytes.Equal(data, canonical) {
		return ViewState{}, fmt.Errorf("view state is not canonically encoded")
	}
	return result, nil
}

func (state ViewState) Clone() ViewState {
	clone := state
	if state.ScanCursors == nil {
		return clone
	}
	clone.ScanCursors = make(map[string][]byte, len(state.ScanCursors))
	for source, cursor := range state.ScanCursors {
		clone.ScanCursors[source] = bytes.Clone(cursor)
	}
	return clone
}

func (state ViewState) CanServe(fingerprint string) bool {
	return state.Lifecycle == ViewLifecycleActive &&
		state.Fingerprint == fingerprint &&
		state.EvaluationErrors == 0
}

func (state ViewState) validate() error {
	if state.Version != ViewStateVersion {
		return fmt.Errorf("invalid view state version %d", state.Version)
	}
	switch state.Lifecycle {
	case ViewLifecycleBuilding,
		ViewLifecycleActive,
		ViewLifecycleRebuilding,
		ViewLifecycleDegraded,
		ViewLifecycleDropping:
	default:
		return fmt.Errorf("invalid view state lifecycle %q", state.Lifecycle)
	}
	if state.BuildEpoch == 0 {
		return fmt.Errorf("view state build epoch must be nonzero")
	}
	if state.AbandonedThrough > state.BuildEpoch {
		return fmt.Errorf(
			"view state abandoned-through epoch %d exceeds build epoch %d",
			state.AbandonedThrough,
			state.BuildEpoch,
		)
	}
	if state.Lifecycle == ViewLifecycleDegraded {
		if state.DegradedReason == "" {
			return fmt.Errorf("degraded view state must have a degraded reason")
		}
	} else if state.DegradedReason != "" {
		return fmt.Errorf("view state degraded reason is set for lifecycle %q", state.Lifecycle)
	}
	for source := range state.ScanCursors {
		if source == "" {
			return fmt.Errorf("view state scan cursor source must not be empty")
		}
	}
	return nil
}
