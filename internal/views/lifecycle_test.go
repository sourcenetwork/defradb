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

	"github.com/fxamacker/cbor/v2"
	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
)

func TestViewStateRoundTripEveryLifecycle(t *testing.T) {
	lifecycles := []ViewLifecycle{
		ViewLifecycleBuilding,
		ViewLifecycleActive,
		ViewLifecycleRebuilding,
		ViewLifecycleDegraded,
		ViewLifecycleDropping,
	}
	for _, lifecycle := range lifecycles {
		t.Run(string(lifecycle), func(t *testing.T) {
			state := validViewState()
			state.Lifecycle = lifecycle
			if lifecycle == ViewLifecycleDegraded {
				state.DegradedReason = "document exceeds transaction limit"
			}
			encoded, err := EncodeViewState(state)
			require.NoError(t, err)
			require.Equal(t, byte(ViewStateVersion), encoded[0])

			decoded, err := DecodeViewState(encoded)
			require.NoError(t, err)
			require.Equal(t, state, decoded)

			reencoded, err := EncodeViewState(decoded)
			require.NoError(t, err)
			require.Equal(t, encoded, reencoded)
		})
	}
}

func TestViewStatePreservesNilAndEmptyScanCursors(t *testing.T) {
	cases := []struct {
		name    string
		cursors map[string][]byte
	}{
		{name: "nil map", cursors: nil},
		{name: "empty map", cursors: map[string][]byte{}},
		{name: "nil value", cursors: map[string][]byte{"source": nil}},
		{name: "empty value", cursors: map[string][]byte{"source": {}}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			state := validViewState()
			state.ScanCursors = test.cursors
			encoded, err := EncodeViewState(state)
			require.NoError(t, err)
			decoded, err := DecodeViewState(encoded)
			require.NoError(t, err)
			require.Equal(t, state, decoded)
			if test.cursors == nil {
				require.Nil(t, decoded.ScanCursors)
			} else {
				require.NotNil(t, decoded.ScanCursors)
				for source, cursor := range test.cursors {
					if cursor == nil {
						require.Nil(t, decoded.ScanCursors[source])
					} else {
						require.NotNil(t, decoded.ScanCursors[source])
					}
				}
			}
		})
	}
}

func TestViewStateScanCursorEncodingIsDeterministic(t *testing.T) {
	first := validViewState()
	first.ScanCursors = map[string][]byte{"z": {1}, "a": {2}, "middle": {3}}
	second := validViewState()
	second.ScanCursors = make(map[string][]byte)
	second.ScanCursors["middle"] = []byte{3}
	second.ScanCursors["a"] = []byte{2}
	second.ScanCursors["z"] = []byte{1}

	firstEncoded, err := EncodeViewState(first)
	require.NoError(t, err)
	secondEncoded, err := EncodeViewState(second)
	require.NoError(t, err)
	require.Equal(t, firstEncoded, secondEncoded)
}

func TestViewStateDeepCopiesScanCursors(t *testing.T) {
	state := validViewState()
	clone := state.Clone()
	state.ScanCursors["source"][0] = 99
	state.ScanCursors["added"] = []byte{1}
	require.Equal(t, map[string][]byte{"source": {1, 2, 3}}, clone.ScanCursors)

	encoded, err := EncodeViewState(clone)
	require.NoError(t, err)
	clone.ScanCursors["source"][0] = 88
	first, err := DecodeViewState(encoded)
	require.NoError(t, err)
	require.Equal(t, []byte{1, 2, 3}, first.ScanCursors["source"])

	second, err := DecodeViewState(encoded)
	require.NoError(t, err)
	first.ScanCursors["source"][0] = 77
	first.ScanCursors["new"] = []byte{4}
	require.Equal(t, map[string][]byte{"source": {1, 2, 3}}, second.ScanCursors)
}

func TestViewStateClonePreservesNilAndEmptyCursors(t *testing.T) {
	for _, cursors := range []map[string][]byte{
		nil,
		{},
		{"nil": nil, "empty": {}},
	} {
		state := validViewState()
		state.ScanCursors = cursors
		clone := state.Clone()
		require.Equal(t, state, clone)
		if cursors == nil {
			require.Nil(t, clone.ScanCursors)
		} else {
			require.NotNil(t, clone.ScanCursors)
			for key, cursor := range cursors {
				if cursor == nil {
					require.Nil(t, clone.ScanCursors[key])
				} else {
					require.NotNil(t, clone.ScanCursors[key])
				}
			}
		}
	}
}

func TestViewStateRejectsInvalidValues(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*ViewState)
		error  string
	}{
		{name: "zero version", mutate: func(state *ViewState) { state.Version = 0 }, error: "version"},
		{name: "unknown version", mutate: func(state *ViewState) { state.Version = 2 }, error: "version"},
		{name: "unknown lifecycle", mutate: func(state *ViewState) { state.Lifecycle = "unknown" }, error: "lifecycle"},
		{name: "zero build epoch", mutate: func(state *ViewState) { state.BuildEpoch = 0 }, error: "build epoch"},
		{name: "abandoned after build", mutate: func(state *ViewState) { state.AbandonedThrough = 8 }, error: "abandoned-through"},
		{name: "degraded without reason", mutate: func(state *ViewState) { state.Lifecycle = ViewLifecycleDegraded }, error: "degraded reason"},
		{name: "reason while building", mutate: func(state *ViewState) { state.DegradedReason = "failed" }, error: "degraded reason"},
		{name: "empty cursor source", mutate: func(state *ViewState) { state.ScanCursors[""] = []byte{1} }, error: "cursor source"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			state := validViewState()
			test.mutate(&state)
			_, err := EncodeViewState(state)
			require.ErrorContains(t, err, test.error)
		})
	}
}

func TestViewStateRejectsMalformedEncoding(t *testing.T) {
	em, err := client.CborEncodingOptions().EncMode()
	require.NoError(t, err)
	valid, err := EncodeViewState(validViewState())
	require.NoError(t, err)

	shortArray := []any{"active", "", "fingerprint", uint64(7), uint64(3), map[string][]byte{"source": {1}}, uint64(4)}
	longArray := append(append([]any(nil), shortArray...), uint64(9), uint64(10))
	nonCanonicalArray := append([]byte(nil), valid...)
	nonCanonicalArray = append(nonCanonicalArray[:1], append([]byte{0x98, 0x08}, nonCanonicalArray[2:]...)...)
	nonCanonicalInteger := versionedMarshal(t, em, []any{
		"active", "", "fingerprint", cbor.RawMessage{0x18, 0x07}, uint64(3),
		map[string][]byte{"source": {1}}, uint64(4), uint64(5),
	})
	nonCanonicalMap := versionedMarshal(t, em, []any{
		"active", "", "fingerprint", uint64(7), uint64(3),
		cbor.RawMessage{0xa2, 0x61, 'z', 0x41, 1, 0x61, 'a', 0x41, 2}, uint64(4), uint64(5),
	})

	cases := []struct {
		name string
		data []byte
	}{
		{name: "empty", data: nil},
		{name: "version only", data: []byte{codecVersion}},
		{name: "unknown version", data: append([]byte{2}, valid[1:]...)},
		{name: "invalid CBOR", data: []byte{codecVersion, 0xff}},
		{name: "too few fields", data: versionedMarshal(t, em, shortArray)},
		{name: "too many fields", data: versionedMarshal(t, em, longArray)},
		{name: "null lifecycle", data: encodedViewStateFields(t, em, nil, "", "fingerprint", uint64(7), uint64(3), map[string][]byte{}, uint64(4), uint64(5))},
		{name: "wrong lifecycle type", data: encodedViewStateFields(t, em, uint64(1), "", "fingerprint", uint64(7), uint64(3), map[string][]byte{}, uint64(4), uint64(5))},
		{name: "unknown lifecycle", data: encodedViewStateFields(t, em, "unknown", "", "fingerprint", uint64(7), uint64(3), map[string][]byte{}, uint64(4), uint64(5))},
		{name: "wrong degraded reason type", data: encodedViewStateFields(t, em, "active", uint64(1), "fingerprint", uint64(7), uint64(3), map[string][]byte{}, uint64(4), uint64(5))},
		{name: "reason while active", data: encodedViewStateFields(t, em, "active", "failed", "fingerprint", uint64(7), uint64(3), map[string][]byte{}, uint64(4), uint64(5))},
		{name: "degraded without reason", data: encodedViewStateFields(t, em, "degraded", "", "fingerprint", uint64(7), uint64(3), map[string][]byte{}, uint64(4), uint64(5))},
		{name: "wrong fingerprint type", data: encodedViewStateFields(t, em, "active", "", uint64(1), uint64(7), uint64(3), map[string][]byte{}, uint64(4), uint64(5))},
		{name: "wrong build epoch type", data: encodedViewStateFields(t, em, "active", "", "fingerprint", "7", uint64(3), map[string][]byte{}, uint64(4), uint64(5))},
		{name: "negative build epoch", data: encodedViewStateFields(t, em, "active", "", "fingerprint", int64(-1), uint64(3), map[string][]byte{}, uint64(4), uint64(5))},
		{name: "zero build epoch", data: encodedViewStateFields(t, em, "active", "", "fingerprint", uint64(0), uint64(0), map[string][]byte{}, uint64(4), uint64(5))},
		{name: "wrong abandoned epoch type", data: encodedViewStateFields(t, em, "active", "", "fingerprint", uint64(7), "3", map[string][]byte{}, uint64(4), uint64(5))},
		{name: "negative abandoned epoch", data: encodedViewStateFields(t, em, "active", "", "fingerprint", uint64(7), int64(-1), map[string][]byte{}, uint64(4), uint64(5))},
		{name: "abandoned after build", data: encodedViewStateFields(t, em, "active", "", "fingerprint", uint64(7), uint64(8), map[string][]byte{}, uint64(4), uint64(5))},
		{name: "wrong cursors type", data: encodedViewStateFields(t, em, "active", "", "fingerprint", uint64(7), uint64(3), []byte{1}, uint64(4), uint64(5))},
		{name: "wrong cursor key type", data: encodedViewStateFields(t, em, "active", "", "fingerprint", uint64(7), uint64(3), map[uint64][]byte{1: {}}, uint64(4), uint64(5))},
		{name: "wrong cursor value type", data: encodedViewStateFields(t, em, "active", "", "fingerprint", uint64(7), uint64(3), map[string]string{"source": "cursor"}, uint64(4), uint64(5))},
		{name: "empty cursor key", data: encodedViewStateFields(t, em, "active", "", "fingerprint", uint64(7), uint64(3), map[string][]byte{"": {1}}, uint64(4), uint64(5))},
		{name: "wrong evaluation errors type", data: encodedViewStateFields(t, em, "active", "", "fingerprint", uint64(7), uint64(3), map[string][]byte{}, "4", uint64(5))},
		{name: "evaluation errors overflow", data: encodedViewStateFields(t, em, "active", "", "fingerprint", uint64(7), uint64(3), map[string][]byte{}, cbor.RawMessage{0xc2, 0x49, 1, 0, 0, 0, 0, 0, 0, 0, 0}, uint64(5))},
		{name: "wrong step count type", data: encodedViewStateFields(t, em, "active", "", "fingerprint", uint64(7), uint64(3), map[string][]byte{}, uint64(4), "5")},
		{name: "negative step count", data: encodedViewStateFields(t, em, "active", "", "fingerprint", uint64(7), uint64(3), map[string][]byte{}, uint64(4), int64(-1))},
		{name: "trailing CBOR item", data: append(append([]byte(nil), valid...), 0x00)},
		{name: "noncanonical array", data: nonCanonicalArray},
		{name: "noncanonical integer", data: nonCanonicalInteger},
		{name: "noncanonical map order", data: nonCanonicalMap},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			_, err := DecodeViewState(test.data)
			require.Error(t, err)
		})
	}
	for i := range valid {
		_, err := DecodeViewState(valid[:i])
		require.Error(t, err, "truncated at byte %d", i)
	}
}

func TestViewStateUint64Boundaries(t *testing.T) {
	state := validViewState()
	state.BuildEpoch = math.MaxUint64
	state.AbandonedThrough = math.MaxUint64
	state.EvaluationErrors = math.MaxUint64
	state.StepCount = math.MaxUint64
	encoded, err := EncodeViewState(state)
	require.NoError(t, err)
	decoded, err := DecodeViewState(encoded)
	require.NoError(t, err)
	require.Equal(t, state, decoded)
}

func TestViewStateCanServe(t *testing.T) {
	cases := []struct {
		name        string
		lifecycle   ViewLifecycle
		stored      string
		requested   string
		errors      uint64
		shouldServe bool
	}{
		{name: "active exact fingerprint", lifecycle: ViewLifecycleActive, stored: "fp", requested: "fp", shouldServe: true},
		{name: "building", lifecycle: ViewLifecycleBuilding, stored: "fp", requested: "fp"},
		{name: "rebuilding", lifecycle: ViewLifecycleRebuilding, stored: "fp", requested: "fp"},
		{name: "degraded", lifecycle: ViewLifecycleDegraded, stored: "fp", requested: "fp"},
		{name: "dropping", lifecycle: ViewLifecycleDropping, stored: "fp", requested: "fp"},
		{name: "fingerprint mismatch", lifecycle: ViewLifecycleActive, stored: "old", requested: "new"},
		{name: "evaluation error", lifecycle: ViewLifecycleActive, stored: "fp", requested: "fp", errors: 1},
		{name: "empty exact fingerprints", lifecycle: ViewLifecycleActive, shouldServe: true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			state := ViewState{
				Lifecycle:        test.lifecycle,
				Fingerprint:      test.stored,
				EvaluationErrors: test.errors,
			}
			require.Equal(t, test.shouldServe, state.CanServe(test.requested))
		})
	}
}

func validViewState() ViewState {
	return ViewState{
		Version:          ViewStateVersion,
		Lifecycle:        ViewLifecycleActive,
		Fingerprint:      "fingerprint",
		BuildEpoch:       7,
		AbandonedThrough: 3,
		ScanCursors:      map[string][]byte{"source": {1, 2, 3}},
		EvaluationErrors: 4,
		StepCount:        5,
	}
}

func encodedViewStateFields(t *testing.T, em cbor.EncMode, fields ...any) []byte {
	t.Helper()
	return versionedMarshal(t, em, fields)
}
