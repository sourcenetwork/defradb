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
	"testing"

	"github.com/fxamacker/cbor/v2"
	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
)

func TestInvalidationRoundTrip(t *testing.T) {
	reasons := []InvalidationReason{
		InvalidationReasonTruncate,
		InvalidationReasonDefinition,
		InvalidationReasonRepair,
	}
	phases := []InvalidationPhase{InvalidationPhaseDeleting, InvalidationPhaseReady}
	for _, reason := range reasons {
		for _, phase := range phases {
			t.Run(string(reason)+"/"+string(phase), func(t *testing.T) {
				invalidation := Invalidation{
					Reason:           reason,
					Timestamp:        -123456789,
					Phase:            phase,
					DependencyCursor: []byte{0, 255, 1, 254},
				}
				encoded, err := EncodeInvalidation(invalidation)
				require.NoError(t, err)
				require.Equal(t, codecVersion, encoded[0])

				decoded, err := DecodeInvalidation(encoded)
				require.NoError(t, err)
				require.Equal(t, invalidation, decoded)

				reencoded, err := EncodeInvalidation(decoded)
				require.NoError(t, err)
				require.Equal(t, encoded, reencoded)
			})
		}
	}
}

func TestInvalidationPreservesNilAndEmptyDependencyCursor(t *testing.T) {
	for _, cursor := range [][]byte{nil, {}} {
		encoded, err := EncodeInvalidation(Invalidation{
			Reason:           InvalidationReasonRepair,
			Phase:            InvalidationPhaseReady,
			DependencyCursor: cursor,
		})
		require.NoError(t, err)
		decoded, err := DecodeInvalidation(encoded)
		require.NoError(t, err)
		if cursor == nil {
			require.Nil(t, decoded.DependencyCursor)
		} else {
			require.NotNil(t, decoded.DependencyCursor)
		}
	}
}

func TestInvalidationRejectsInvalidValues(t *testing.T) {
	_, err := EncodeInvalidation(Invalidation{Reason: "unknown", Phase: InvalidationPhaseReady})
	require.ErrorContains(t, err, "reason")

	_, err = EncodeInvalidation(Invalidation{Reason: InvalidationReasonRepair, Phase: "unknown"})
	require.ErrorContains(t, err, "phase")
}

func TestInvalidationRejectsInvalidEncoding(t *testing.T) {
	em, err := client.CborEncodingOptions().EncMode()
	require.NoError(t, err)
	valid, err := EncodeInvalidation(Invalidation{
		Reason:    InvalidationReasonTruncate,
		Timestamp: 123,
		Phase:     InvalidationPhaseDeleting,
	})
	require.NoError(t, err)

	nonCanonical := append([]byte(nil), valid...)
	nonCanonical = append(nonCanonical[:1], append([]byte{0x98, 0x04}, nonCanonical[2:]...)...)

	cases := []struct {
		name string
		data []byte
	}{
		{name: "unknown version", data: []byte{2, 0x80}},
		{name: "invalid CBOR", data: []byte{codecVersion, 0xff}},
		{name: "wrong schema", data: versionedMarshal(t, em, []any{"truncate"})},
		{name: "unknown reason", data: versionedMarshal(t, em, []any{"unknown", int64(1), "ready", []byte(nil)})},
		{name: "unknown phase", data: versionedMarshal(t, em, []any{"repair", int64(1), "unknown", []byte(nil)})},
		{name: "null reason", data: versionedMarshal(t, em, []any{nil, int64(1), "ready", []byte(nil)})},
		{name: "wrong timestamp type", data: versionedMarshal(t, em, []any{"repair", "now", "ready", []byte(nil)})},
		{name: "wrong cursor type", data: versionedMarshal(t, em, []any{"repair", int64(1), "ready", uint64(1)})},
		{name: "trailing CBOR item", data: append(append([]byte(nil), valid...), 0x00)},
		{name: "non-canonical array", data: nonCanonical},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			_, err := DecodeInvalidation(test.data)
			require.Error(t, err)
		})
	}

	for i := range valid {
		_, err := DecodeInvalidation(valid[:i])
		require.Error(t, err, "truncated at byte %d", i)
	}

	var body any
	require.NoError(t, cbor.Unmarshal(valid[1:], &body))
}
