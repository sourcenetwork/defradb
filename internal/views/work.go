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
	"encoding/binary"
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

// ContinuationKind identifies the record stored under a continuation work key.
type ContinuationKind uint8

const (
	ContinuationGroup ContinuationKind = iota + 1
	ContinuationAffected
)

// Continuation is one strictly discriminated continuation record.
type Continuation struct {
	Kind     ContinuationKind
	Group    GroupWork
	Affected AffectedWork
}

const (
	affectedWorkTag         = "affected"
	dirtyAffectedWorkTag    = byte('d')
	backfillAffectedWorkTag = byte('b')
	affectedWorkIDLength    = 21
)

// AffectedTask identifies one resumable affected-row traversal.
type AffectedTask struct {
	RuleID uint32
	Hop    uint16
	Seed   []byte
}

// AffectedFrame is one exclusive reverse-scan cursor in an affected traversal.
type AffectedFrame struct {
	Hop             uint16
	IndexKey        []byte
	AfterDocShortID uint64
}

// AffectedWork is the durable cursor for affected-row traversal.
type AffectedWork struct {
	OriginDocShortID uint64
	Tasks            []AffectedTask
	TaskIndex        uint32
	Frames           []AffectedFrame
}

func dirtyAffectedWorkID(captureGroupID [16]byte, ordinal uint32) ([]byte, error) {
	return affectedWorkID(dirtyAffectedWorkTag, captureGroupID, ordinal)
}

func backfillAffectedWorkID(generation [16]byte) ([]byte, error) {
	return affectedWorkID(backfillAffectedWorkTag, generation, 0)
}

func affectedWorkID(tag byte, generation [16]byte, ordinal uint32) ([]byte, error) {
	if generation == ([16]byte{}) {
		return nil, fmt.Errorf("affected work generation must be nonzero")
	}
	result := make([]byte, affectedWorkIDLength)
	result[0] = tag
	copy(result[1:17], generation[:])
	binary.BigEndian.PutUint32(result[17:], ordinal)
	return result, nil
}

// EncodeAffectedWork encodes affected work as one version byte followed by canonical CBOR.
func EncodeAffectedWork(work AffectedWork) ([]byte, error) {
	if err := work.validate(); err != nil {
		return nil, err
	}
	tasks := make([]any, len(work.Tasks))
	for index, task := range work.Tasks {
		tasks[index] = []any{task.RuleID, task.Hop, task.Seed}
	}
	frames := make([]any, len(work.Frames))
	for index, frame := range work.Frames {
		frames[index] = []any{frame.Hop, frame.IndexKey, frame.AfterDocShortID}
	}
	em, err := client.CborEncodingOptions().EncMode()
	if err != nil {
		return nil, fmt.Errorf("create CBOR encoder: %w", err)
	}
	body, err := em.Marshal([]any{affectedWorkTag, work.OriginDocShortID, tasks, work.TaskIndex, frames})
	if err != nil {
		return nil, fmt.Errorf("encode affected work: %w", err)
	}
	return append([]byte{codecVersion}, body...), nil
}

// DecodeAffectedWork decodes strictly canonical, versioned affected work.
func DecodeAffectedWork(data []byte) (AffectedWork, error) {
	body, err := decodeVersion(data)
	if err != nil {
		return AffectedWork{}, err
	}
	items, err := decodeArray(body, 5, "affected work")
	if err != nil {
		return AffectedWork{}, err
	}
	tag, err := decodeRequired[string](items[0])
	if err != nil {
		return AffectedWork{}, fmt.Errorf("decode affected work tag: %w", err)
	}
	if tag != affectedWorkTag {
		return AffectedWork{}, fmt.Errorf("invalid affected work tag %q", tag)
	}

	result := AffectedWork{}
	result.OriginDocShortID, err = decodeRequired[uint64](items[1])
	if err != nil {
		return AffectedWork{}, fmt.Errorf("decode affected work origin document short ID: %w", err)
	}
	var rawTasks []cbor.RawMessage
	if err := cbor.Unmarshal(items[2], &rawTasks); err != nil {
		return AffectedWork{}, fmt.Errorf("decode affected work tasks: %w", err)
	}
	result.Tasks = make([]AffectedTask, len(rawTasks))
	for index, rawTask := range rawTasks {
		task, err := decodeAffectedTask(rawTask)
		if err != nil {
			return AffectedWork{}, fmt.Errorf("decode affected work task %d: %w", index, err)
		}
		result.Tasks[index] = task
	}
	result.TaskIndex, err = decodeRequired[uint32](items[3])
	if err != nil {
		return AffectedWork{}, fmt.Errorf("decode affected work task index: %w", err)
	}
	var rawFrames []cbor.RawMessage
	if err := cbor.Unmarshal(items[4], &rawFrames); err != nil {
		return AffectedWork{}, fmt.Errorf("decode affected work frames: %w", err)
	}
	result.Frames = make([]AffectedFrame, len(rawFrames))
	for index, rawFrame := range rawFrames {
		frame, err := decodeAffectedFrame(rawFrame)
		if err != nil {
			return AffectedWork{}, fmt.Errorf("decode affected work frame %d: %w", index, err)
		}
		result.Frames[index] = frame
	}
	if err := result.validate(); err != nil {
		return AffectedWork{}, err
	}
	canonical, err := EncodeAffectedWork(result)
	if err != nil {
		return AffectedWork{}, err
	}
	if !bytes.Equal(data, canonical) {
		return AffectedWork{}, fmt.Errorf("affected work is not canonically encoded")
	}
	return result, nil
}

func decodeAffectedTask(data cbor.RawMessage) (AffectedTask, error) {
	items, err := decodeArray(data, 3, "affected task")
	if err != nil {
		return AffectedTask{}, err
	}
	task := AffectedTask{}
	task.RuleID, err = decodeRequired[uint32](items[0])
	if err != nil {
		return AffectedTask{}, fmt.Errorf("decode rule ID: %w", err)
	}
	task.Hop, err = decodeRequired[uint16](items[1])
	if err != nil {
		return AffectedTask{}, fmt.Errorf("decode hop: %w", err)
	}
	if err := cbor.Unmarshal(items[2], &task.Seed); err != nil {
		return AffectedTask{}, fmt.Errorf("decode seed: %w", err)
	}
	return task, nil
}

func decodeAffectedFrame(data cbor.RawMessage) (AffectedFrame, error) {
	items, err := decodeArray(data, 3, "affected frame")
	if err != nil {
		return AffectedFrame{}, err
	}
	frame := AffectedFrame{}
	frame.Hop, err = decodeRequired[uint16](items[0])
	if err != nil {
		return AffectedFrame{}, fmt.Errorf("decode hop: %w", err)
	}
	if err := cbor.Unmarshal(items[1], &frame.IndexKey); err != nil {
		return AffectedFrame{}, fmt.Errorf("decode index key: %w", err)
	}
	frame.AfterDocShortID, err = decodeRequired[uint64](items[2])
	if err != nil {
		return AffectedFrame{}, fmt.Errorf("decode after document short ID: %w", err)
	}
	return frame, nil
}

func (work AffectedWork) validate() error {
	if work.OriginDocShortID == 0 {
		return fmt.Errorf("affected work origin document short ID must be nonzero")
	}
	if len(work.Tasks) == 0 {
		return fmt.Errorf("affected work tasks must not be empty")
	}
	if uint64(work.TaskIndex) >= uint64(len(work.Tasks)) {
		return fmt.Errorf("affected work task index %d is out of range", work.TaskIndex)
	}
	for index, task := range work.Tasks {
		if task.RuleID == 0 {
			return fmt.Errorf("affected work task %d rule ID must be nonzero", index)
		}
		if len(task.Seed) == 0 {
			return fmt.Errorf("affected work task %d seed must not be empty", index)
		}
		if index > 0 && compareAffectedTasks(work.Tasks[index-1], task) >= 0 {
			return fmt.Errorf("affected work tasks must be strictly sorted and unique")
		}
	}
	activeHop := work.Tasks[work.TaskIndex].Hop
	for index, frame := range work.Frames {
		if len(frame.IndexKey) == 0 {
			return fmt.Errorf("affected work frame %d index key must not be empty", index)
		}
		if frame.Hop < activeHop {
			return fmt.Errorf("affected work frame %d hop %d precedes active task hop %d", index, frame.Hop, activeHop)
		}
		if index > 0 && frame.Hop <= work.Frames[index-1].Hop {
			return fmt.Errorf("affected work frame hops must be strictly increasing")
		}
	}
	return nil
}

func compareAffectedTasks(left, right AffectedTask) int {
	if left.RuleID < right.RuleID {
		return -1
	}
	if left.RuleID > right.RuleID {
		return 1
	}
	if left.Hop < right.Hop {
		return -1
	}
	if left.Hop > right.Hop {
		return 1
	}
	return bytes.Compare(left.Seed, right.Seed)
}

// DecodeContinuation strictly discriminates a continuation by both work ID and value.
func DecodeContinuation(workID []byte, value []byte) (Continuation, error) {
	if len(workID) == 16 {
		group, err := DecodeGroupWork(value)
		if err != nil {
			return Continuation{}, fmt.Errorf("decode group continuation: %w", err)
		}
		var groupID [16]byte
		copy(groupID[:], workID)
		if group.CaptureGroupID != groupID {
			return Continuation{}, fmt.Errorf("group continuation work ID does not match capture group ID")
		}
		return Continuation{Kind: ContinuationGroup, Group: group}, nil
	}
	if err := validateAffectedWorkID(workID); err != nil {
		return Continuation{}, err
	}
	affected, err := DecodeAffectedWork(value)
	if err != nil {
		return Continuation{}, fmt.Errorf("decode affected continuation: %w", err)
	}
	return Continuation{Kind: ContinuationAffected, Affected: affected}, nil
}

func validateAffectedWorkID(workID []byte) error {
	if len(workID) != affectedWorkIDLength {
		return fmt.Errorf("invalid continuation work ID length %d", len(workID))
	}
	if workID[0] != dirtyAffectedWorkTag && workID[0] != backfillAffectedWorkTag {
		return fmt.Errorf("invalid affected work ID tag %q", workID[0])
	}
	var generation [16]byte
	copy(generation[:], workID[1:17])
	if generation == ([16]byte{}) {
		return fmt.Errorf("affected work ID generation must be nonzero")
	}
	if workID[0] == backfillAffectedWorkTag && binary.BigEndian.Uint32(workID[17:]) != 0 {
		return fmt.Errorf("backfill affected work ID ordinal must be zero")
	}
	return nil
}
