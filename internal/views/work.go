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

// GroupWorkPhase identifies the current stage of a durable capture-group cursor.
type GroupWorkPhase string

const (
	GroupWorkIngest  GroupWorkPhase = "ingest"
	GroupWorkCleanup GroupWorkPhase = "cleanup"
)

// GroupWork is the durable cursor for ingesting and cleaning up one capture group.
type GroupWork struct {
	Sequence       uint64
	CaptureGroupID [16]byte
	GroupSize      uint32
	NextOrdinal    uint32
	Phase          GroupWorkPhase
}

// EncodeGroupWork encodes group work as one version byte followed by canonical CBOR.
func EncodeGroupWork(work GroupWork) ([]byte, error) {
	if err := work.validate(); err != nil {
		return nil, err
	}
	em, err := client.CborEncodingOptions().EncMode()
	if err != nil {
		return nil, fmt.Errorf("create CBOR encoder: %w", err)
	}
	body, err := em.Marshal([]any{
		work.Sequence,
		work.CaptureGroupID[:],
		work.GroupSize,
		work.NextOrdinal,
		string(work.Phase),
	})
	if err != nil {
		return nil, fmt.Errorf("encode group work: %w", err)
	}
	return append([]byte{codecVersion}, body...), nil
}

// DecodeGroupWork decodes strictly canonical, versioned group work.
func DecodeGroupWork(data []byte) (GroupWork, error) {
	body, err := decodeVersion(data)
	if err != nil {
		return GroupWork{}, err
	}
	items, err := decodeArray(body, 5, "group work")
	if err != nil {
		return GroupWork{}, err
	}

	result := GroupWork{}
	result.Sequence, err = decodeRequired[uint64](items[0])
	if err != nil {
		return GroupWork{}, fmt.Errorf("decode group work sequence: %w", err)
	}
	var captureGroupID []byte
	if err := cbor.Unmarshal(items[1], &captureGroupID); err != nil {
		return GroupWork{}, fmt.Errorf("decode group work capture group ID: %w", err)
	}
	if len(captureGroupID) != len(result.CaptureGroupID) {
		return GroupWork{}, fmt.Errorf(
			"group work capture group ID has length %d, expected %d",
			len(captureGroupID),
			len(result.CaptureGroupID),
		)
	}
	copy(result.CaptureGroupID[:], captureGroupID)
	result.GroupSize, err = decodeRequired[uint32](items[2])
	if err != nil {
		return GroupWork{}, fmt.Errorf("decode group work group size: %w", err)
	}
	result.NextOrdinal, err = decodeRequired[uint32](items[3])
	if err != nil {
		return GroupWork{}, fmt.Errorf("decode group work next ordinal: %w", err)
	}
	phase, err := decodeRequired[string](items[4])
	if err != nil {
		return GroupWork{}, fmt.Errorf("decode group work phase: %w", err)
	}
	result.Phase = GroupWorkPhase(phase)
	if err := result.validate(); err != nil {
		return GroupWork{}, err
	}

	canonical, err := EncodeGroupWork(result)
	if err != nil {
		return GroupWork{}, err
	}
	if !bytes.Equal(data, canonical) {
		return GroupWork{}, fmt.Errorf("group work is not canonically encoded")
	}
	return result, nil
}

func (work GroupWork) validate() error {
	if work.Sequence == 0 {
		return fmt.Errorf("group work sequence must be nonzero")
	}
	if work.CaptureGroupID == ([16]byte{}) {
		return fmt.Errorf("group work capture group ID must be nonzero")
	}
	if work.GroupSize == 0 {
		return fmt.Errorf("group work group size must be nonzero")
	}
	if work.NextOrdinal > work.GroupSize {
		return fmt.Errorf(
			"group work next ordinal %d exceeds group size %d",
			work.NextOrdinal,
			work.GroupSize,
		)
	}
	switch work.Phase {
	case GroupWorkIngest, GroupWorkCleanup:
	default:
		return fmt.Errorf("invalid group work phase %q", work.Phase)
	}
	return nil
}
