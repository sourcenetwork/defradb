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
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
)

func TestGroupWorkRoundTrip(t *testing.T) {
	id := [16]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	for _, test := range []struct {
		name string
		work GroupWork
	}{
		{
			name: "ingest start",
			work: GroupWork{Sequence: 1, CaptureGroupID: id, GroupSize: 4, Phase: GroupWorkIngest},
		},
		{
			name: "ingest complete",
			work: GroupWork{Sequence: 2, CaptureGroupID: id, GroupSize: 4, NextOrdinal: 4, Phase: GroupWorkIngest},
		},
		{
			name: "cleanup",
			work: GroupWork{Sequence: math.MaxUint64, CaptureGroupID: id, GroupSize: 4, NextOrdinal: 3, Phase: GroupWorkCleanup},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			encoded, err := EncodeGroupWork(test.work)
			require.NoError(t, err)
			require.Equal(t, codecVersion, encoded[0])

			decoded, err := DecodeGroupWork(encoded)
			require.NoError(t, err)
			require.Equal(t, test.work, decoded)

			reencoded, err := EncodeGroupWork(decoded)
			require.NoError(t, err)
			require.Equal(t, encoded, reencoded)
		})
	}
}

func TestGroupWorkRejectsInvalidValues(t *testing.T) {
	id := [16]byte{1}
	valid := GroupWork{
		Sequence:       1,
		CaptureGroupID: id,
		GroupSize:      2,
		NextOrdinal:    1,
		Phase:          GroupWorkIngest,
	}
	cases := []struct {
		name   string
		mutate func(*GroupWork)
		error  string
	}{
		{name: "zero sequence", mutate: func(work *GroupWork) { work.Sequence = 0 }, error: "sequence"},
		{name: "zero capture group ID", mutate: func(work *GroupWork) { work.CaptureGroupID = [16]byte{} }, error: "capture group ID"},
		{name: "zero group size", mutate: func(work *GroupWork) { work.GroupSize = 0 }, error: "group size"},
		{name: "ordinal past group", mutate: func(work *GroupWork) { work.NextOrdinal = 3 }, error: "next ordinal"},
		{name: "unknown phase", mutate: func(work *GroupWork) { work.Phase = "unknown" }, error: "phase"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			work := valid
			test.mutate(&work)
			_, err := EncodeGroupWork(work)
			require.ErrorContains(t, err, test.error)
		})
	}
}

func TestGroupWorkRejectsInvalidEncoding(t *testing.T) {
	em, err := client.CborEncodingOptions().EncMode()
	require.NoError(t, err)
	id := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	valid, err := EncodeGroupWork(GroupWork{
		Sequence:       1,
		CaptureGroupID: [16]byte{1},
		GroupSize:      2,
		NextOrdinal:    1,
		Phase:          GroupWorkCleanup,
	})
	require.NoError(t, err)

	nonCanonical := append([]byte(nil), valid...)
	nonCanonical = append(nonCanonical[:1], append([]byte{0x98, 0x05}, nonCanonical[2:]...)...)
	cases := []struct {
		name string
		data []byte
	}{
		{name: "empty", data: nil},
		{name: "version only", data: []byte{codecVersion}},
		{name: "unknown version", data: append([]byte{2}, valid[1:]...)},
		{name: "invalid CBOR", data: []byte{codecVersion, 0xff}},
		{name: "wrong schema", data: versionedMarshal(t, em, []any{uint64(1)})},
		{name: "wrong sequence type", data: versionedMarshal(t, em, []any{"1", id, uint32(2), uint32(1), "ingest"})},
		{name: "zero sequence", data: versionedMarshal(t, em, []any{uint64(0), id, uint32(2), uint32(1), "ingest"})},
		{name: "wrong capture group type", data: versionedMarshal(t, em, []any{uint64(1), "id", uint32(2), uint32(1), "ingest"})},
		{name: "short capture group", data: versionedMarshal(t, em, []any{uint64(1), []byte{1}, uint32(2), uint32(1), "ingest"})},
		{name: "zero capture group", data: versionedMarshal(t, em, []any{uint64(1), make([]byte, 16), uint32(2), uint32(1), "ingest"})},
		{name: "group size overflow", data: versionedMarshal(t, em, []any{uint64(1), id, uint64(math.MaxUint32) + 1, uint32(1), "ingest"})},
		{name: "zero group size", data: versionedMarshal(t, em, []any{uint64(1), id, uint32(0), uint32(0), "ingest"})},
		{name: "ordinal overflow", data: versionedMarshal(t, em, []any{uint64(1), id, uint32(2), uint64(math.MaxUint32) + 1, "ingest"})},
		{name: "ordinal past group", data: versionedMarshal(t, em, []any{uint64(1), id, uint32(2), uint32(3), "ingest"})},
		{name: "wrong phase type", data: versionedMarshal(t, em, []any{uint64(1), id, uint32(2), uint32(1), uint64(1)})},
		{name: "unknown phase", data: versionedMarshal(t, em, []any{uint64(1), id, uint32(2), uint32(1), "unknown"})},
		{name: "trailing CBOR item", data: append(append([]byte(nil), valid...), 0x00)},
		{name: "non-canonical array", data: nonCanonical},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			_, err := DecodeGroupWork(test.data)
			require.Error(t, err)
		})
	}
	for i := range valid {
		_, err := DecodeGroupWork(valid[:i])
		require.Error(t, err, "truncated at byte %d", i)
	}
}

func TestGroupWorkEncodingCompatibility(t *testing.T) {
	encoded, err := EncodeGroupWork(GroupWork{
		Sequence:       1,
		CaptureGroupID: [16]byte{1},
		GroupSize:      2,
		NextOrdinal:    1,
		Phase:          GroupWorkIngest,
	})
	require.NoError(t, err)
	require.Equal(t, []byte{
		0x01, 0x85, 0x01, 0x50,
		0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x02, 0x01, 0x66, 'i', 'n', 'g', 'e', 's', 't',
	}, encoded)
}

func TestAffectedWorkID(t *testing.T) {
	generation := [16]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	dirty, err := dirtyAffectedWorkID(generation, 0x01020304)
	require.NoError(t, err)
	require.Equal(t, []byte{
		'd', 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 1, 2, 3, 4,
	}, dirty)
	dirtyAgain, err := dirtyAffectedWorkID(generation, 0x01020304)
	require.NoError(t, err)
	require.Equal(t, dirty, dirtyAgain)

	backfill, err := backfillAffectedWorkID(generation)
	require.NoError(t, err)
	require.Equal(t, []byte{
		'b', 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 0, 0, 0, 0,
	}, backfill)
	backfillAgain, err := backfillAffectedWorkID(generation)
	require.NoError(t, err)
	require.Equal(t, backfill, backfillAgain)

	_, err = dirtyAffectedWorkID([16]byte{}, 1)
	require.ErrorContains(t, err, "generation")
	_, err = backfillAffectedWorkID([16]byte{})
	require.ErrorContains(t, err, "generation")
}

func TestAffectedWorkRoundTrip(t *testing.T) {
	work := validAffectedWork()
	encoded, err := EncodeAffectedWork(work)
	require.NoError(t, err)
	require.Equal(t, codecVersion, encoded[0])

	decoded, err := DecodeAffectedWork(encoded)
	require.NoError(t, err)
	require.Equal(t, work, decoded)

	reencoded, err := EncodeAffectedWork(decoded)
	require.NoError(t, err)
	require.Equal(t, encoded, reencoded)
	separatelyEncoded, err := EncodeAffectedWork(validAffectedWork())
	require.NoError(t, err)
	require.Equal(t, encoded, separatelyEncoded)
}

func TestAffectedWorkRejectsInvalidValues(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*AffectedWork)
		error  string
	}{
		{name: "zero origin", mutate: func(work *AffectedWork) { work.OriginDocShortID = 0 }, error: "origin"},
		{name: "empty tasks", mutate: func(work *AffectedWork) { work.Tasks = nil }, error: "tasks"},
		{name: "zero rule", mutate: func(work *AffectedWork) { work.Tasks[0].RuleID = 0 }, error: "rule ID"},
		{name: "empty seed", mutate: func(work *AffectedWork) { work.Tasks[0].Seed = nil }, error: "seed"},
		{name: "unordered rule", mutate: func(work *AffectedWork) { work.Tasks[0].RuleID = 3 }, error: "sorted"},
		{name: "unordered hop", mutate: func(work *AffectedWork) { work.Tasks[0].Hop = 3 }, error: "sorted"},
		{name: "unordered seed", mutate: func(work *AffectedWork) { work.Tasks[1] = AffectedTask{RuleID: 1, Hop: 0, Seed: []byte("0")} }, error: "sorted"},
		{name: "duplicate task", mutate: func(work *AffectedWork) { work.Tasks[1] = work.Tasks[0] }, error: "unique"},
		{name: "task index past end", mutate: func(work *AffectedWork) { work.TaskIndex = uint32(len(work.Tasks)) }, error: "task index"},
		{name: "empty frame key", mutate: func(work *AffectedWork) { work.Frames[0].IndexKey = nil }, error: "index key"},
		{name: "frame before task", mutate: func(work *AffectedWork) { work.Frames[0].Hop = 1 }, error: "active task"},
		{name: "frame hops equal", mutate: func(work *AffectedWork) { work.Frames[1].Hop = work.Frames[0].Hop }, error: "strictly increasing"},
		{name: "frame hops descending", mutate: func(work *AffectedWork) { work.Frames[0].Hop, work.Frames[1].Hop = 4, 3 }, error: "strictly increasing"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			work := validAffectedWork()
			test.mutate(&work)
			_, err := EncodeAffectedWork(work)
			require.ErrorContains(t, err, test.error)
		})
	}
}

func TestAffectedWorkRejectsInvalidEncoding(t *testing.T) {
	em, err := client.CborEncodingOptions().EncMode()
	require.NoError(t, err)
	valid, err := EncodeAffectedWork(validAffectedWork())
	require.NoError(t, err)
	tasks := []any{
		[]any{uint32(1), uint16(0), []byte("a")},
		[]any{uint32(1), uint16(2), []byte("b")},
		[]any{uint32(2), uint16(3), []byte("c")},
	}
	frames := []any{
		[]any{uint16(2), []byte("first"), uint64(0)},
		[]any{uint16(4), []byte("second"), uint64(math.MaxUint64)},
	}
	marshal := func(fields ...any) []byte {
		return versionedMarshal(t, em, fields)
	}
	nonCanonicalArray := append([]byte(nil), valid...)
	nonCanonicalArray = append(nonCanonicalArray[:1], append([]byte{0x98, 0x05}, nonCanonicalArray[2:]...)...)
	nonCanonicalOrigin := append([]byte(nil), valid...)
	nonCanonicalOrigin = append(nonCanonicalOrigin[:11], append([]byte{0x18, 0x01}, nonCanonicalOrigin[12:]...)...)
	cases := []struct {
		name string
		data []byte
	}{
		{name: "empty", data: nil},
		{name: "version only", data: []byte{codecVersion}},
		{name: "unknown version", data: append([]byte{2}, valid[1:]...)},
		{name: "invalid CBOR", data: []byte{codecVersion, 0xff}},
		{name: "wrong schema", data: marshal(affectedWorkTag)},
		{name: "wrong tag type", data: marshal(uint64(1), uint64(1), tasks, uint32(1), frames)},
		{name: "unknown tag", data: marshal("other", uint64(1), tasks, uint32(1), frames)},
		{name: "wrong origin type", data: marshal(affectedWorkTag, "1", tasks, uint32(1), frames)},
		{name: "zero origin", data: marshal(affectedWorkTag, uint64(0), tasks, uint32(1), frames)},
		{name: "wrong tasks type", data: marshal(affectedWorkTag, uint64(1), "tasks", uint32(1), frames)},
		{name: "empty tasks", data: marshal(affectedWorkTag, uint64(1), []any{}, uint32(0), []any{})},
		{name: "wrong task schema", data: marshal(affectedWorkTag, uint64(1), []any{[]any{uint32(1)}}, uint32(0), []any{})},
		{name: "wrong rule type", data: marshal(affectedWorkTag, uint64(1), []any{[]any{"1", uint16(0), []byte("a")}}, uint32(0), []any{})},
		{name: "rule overflow", data: marshal(affectedWorkTag, uint64(1), []any{[]any{uint64(math.MaxUint32) + 1, uint16(0), []byte("a")}}, uint32(0), []any{})},
		{name: "zero rule", data: marshal(affectedWorkTag, uint64(1), []any{[]any{uint32(0), uint16(0), []byte("a")}}, uint32(0), []any{})},
		{name: "wrong task hop type", data: marshal(affectedWorkTag, uint64(1), []any{[]any{uint32(1), "0", []byte("a")}}, uint32(0), []any{})},
		{name: "task hop overflow", data: marshal(affectedWorkTag, uint64(1), []any{[]any{uint32(1), uint64(1 << 16), []byte("a")}}, uint32(0), []any{})},
		{name: "wrong seed type", data: marshal(affectedWorkTag, uint64(1), []any{[]any{uint32(1), uint16(0), "a"}}, uint32(0), []any{})},
		{name: "empty seed", data: marshal(affectedWorkTag, uint64(1), []any{[]any{uint32(1), uint16(0), []byte{}}}, uint32(0), []any{})},
		{name: "unordered tasks", data: marshal(affectedWorkTag, uint64(1), []any{tasks[1], tasks[0]}, uint32(0), []any{})},
		{name: "duplicate tasks", data: marshal(affectedWorkTag, uint64(1), []any{tasks[0], tasks[0]}, uint32(0), []any{})},
		{name: "wrong task index type", data: marshal(affectedWorkTag, uint64(1), tasks, "1", frames)},
		{name: "task index overflow", data: marshal(affectedWorkTag, uint64(1), tasks, uint64(math.MaxUint32)+1, frames)},
		{name: "task index out of range", data: marshal(affectedWorkTag, uint64(1), tasks, uint32(3), frames)},
		{name: "wrong frames type", data: marshal(affectedWorkTag, uint64(1), tasks, uint32(1), "frames")},
		{name: "wrong frame schema", data: marshal(affectedWorkTag, uint64(1), tasks, uint32(1), []any{[]any{uint16(2)}})},
		{name: "wrong frame hop type", data: marshal(affectedWorkTag, uint64(1), tasks, uint32(1), []any{[]any{"2", []byte("key"), uint64(0)}})},
		{name: "frame hop overflow", data: marshal(affectedWorkTag, uint64(1), tasks, uint32(1), []any{[]any{uint64(1 << 16), []byte("key"), uint64(0)}})},
		{name: "frame before active task", data: marshal(affectedWorkTag, uint64(1), tasks, uint32(1), []any{[]any{uint16(1), []byte("key"), uint64(0)}})},
		{name: "wrong index key type", data: marshal(affectedWorkTag, uint64(1), tasks, uint32(1), []any{[]any{uint16(2), "key", uint64(0)}})},
		{name: "empty index key", data: marshal(affectedWorkTag, uint64(1), tasks, uint32(1), []any{[]any{uint16(2), []byte{}, uint64(0)}})},
		{name: "wrong frame cursor type", data: marshal(affectedWorkTag, uint64(1), tasks, uint32(1), []any{[]any{uint16(2), []byte("key"), "0"}})},
		{name: "negative frame cursor", data: marshal(affectedWorkTag, uint64(1), tasks, uint32(1), []any{[]any{uint16(2), []byte("key"), int64(-1)}})},
		{name: "unordered frames", data: marshal(affectedWorkTag, uint64(1), tasks, uint32(1), []any{frames[1], frames[0]})},
		{name: "duplicate frame hops", data: marshal(affectedWorkTag, uint64(1), tasks, uint32(1), []any{frames[0], frames[0]})},
		{name: "trailing CBOR item", data: append(append([]byte(nil), valid...), 0x00)},
		{name: "non-canonical array", data: nonCanonicalArray},
		{name: "non-canonical value", data: nonCanonicalOrigin},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			_, err := DecodeAffectedWork(test.data)
			require.Error(t, err)
		})
	}
	for index := range valid {
		_, err := DecodeAffectedWork(valid[:index])
		require.Error(t, err, "truncated at byte %d", index)
	}
}

func TestDecodeContinuation(t *testing.T) {
	groupID := [16]byte{1}
	groupValue, err := EncodeGroupWork(GroupWork{
		Sequence: 1, CaptureGroupID: groupID, GroupSize: 1, Phase: GroupWorkIngest,
	})
	require.NoError(t, err)
	group, err := DecodeContinuation(groupID[:], groupValue)
	require.NoError(t, err)
	require.Equal(t, ContinuationGroup, group.Kind)
	require.Equal(t, groupID, group.Group.CaptureGroupID)
	require.Equal(t, AffectedWork{}, group.Affected)

	affectedValue, err := EncodeAffectedWork(validAffectedWork())
	require.NoError(t, err)
	affectedID, err := dirtyAffectedWorkID(groupID, 7)
	require.NoError(t, err)
	affected, err := DecodeContinuation(affectedID, affectedValue)
	require.NoError(t, err)
	require.Equal(t, ContinuationAffected, affected.Kind)
	require.Equal(t, validAffectedWork(), affected.Affected)
	require.Equal(t, GroupWork{}, affected.Group)

	backfillID, err := backfillAffectedWorkID(groupID)
	require.NoError(t, err)
	backfill, err := DecodeContinuation(backfillID, affectedValue)
	require.NoError(t, err)
	require.Equal(t, ContinuationAffected, backfill.Kind)
	require.Equal(t, validAffectedWork(), backfill.Affected)
}

func TestDecodeContinuationRejectsMalformedDiscrimination(t *testing.T) {
	groupID := [16]byte{1}
	groupValue, err := EncodeGroupWork(GroupWork{
		Sequence: 1, CaptureGroupID: groupID, GroupSize: 1, Phase: GroupWorkIngest,
	})
	require.NoError(t, err)
	affectedValue, err := EncodeAffectedWork(validAffectedWork())
	require.NoError(t, err)
	affectedID, err := dirtyAffectedWorkID(groupID, 7)
	require.NoError(t, err)

	zeroGeneration := append([]byte{'d'}, make([]byte, 20)...)
	badBackfillOrdinal, err := backfillAffectedWorkID(groupID)
	require.NoError(t, err)
	badBackfillOrdinal[len(badBackfillOrdinal)-1] = 1
	wrongGroupID := [16]byte{2}
	cases := []struct {
		name  string
		id    []byte
		value []byte
	}{
		{name: "empty ID", id: nil, value: affectedValue},
		{name: "short affected ID", id: affectedID[:20], value: affectedValue},
		{name: "long affected ID", id: append(append([]byte(nil), affectedID...), 0), value: affectedValue},
		{name: "unknown affected tag", id: append([]byte{'x'}, affectedID[1:]...), value: affectedValue},
		{name: "zero affected generation", id: zeroGeneration, value: affectedValue},
		{name: "backfill ordinal", id: badBackfillOrdinal, value: affectedValue},
		{name: "group ID value mismatch", id: wrongGroupID[:], value: groupValue},
		{name: "affected ID with group value", id: affectedID, value: groupValue},
		{name: "group ID with affected value", id: groupID[:], value: affectedValue},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			_, err := DecodeContinuation(test.id, test.value)
			require.Error(t, err)
		})
	}
}

func validAffectedWork() AffectedWork {
	return AffectedWork{
		OriginDocShortID: 1,
		Tasks: []AffectedTask{
			{RuleID: 1, Hop: 0, Seed: []byte("a")},
			{RuleID: 1, Hop: 2, Seed: []byte("b")},
			{RuleID: 2, Hop: 3, Seed: []byte("c")},
		},
		TaskIndex: 1,
		Frames: []AffectedFrame{
			{Hop: 2, IndexKey: []byte("first"), AfterDocShortID: 0},
			{Hop: 4, IndexKey: []byte("second"), AfterDocShortID: math.MaxUint64},
		},
	}
}
