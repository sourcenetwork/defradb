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
