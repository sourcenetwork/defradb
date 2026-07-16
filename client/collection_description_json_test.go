// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package client

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCollectionVersionJSONRoundTrip_PreservesLocalMaterializationFlags(t *testing.T) {
	expected := CollectionVersion{
		IsMaterialized: true,
		IsIncremental:  true,
	}

	data, err := json.Marshal(expected)
	require.NoError(t, err)

	var actual CollectionVersion
	require.NoError(t, json.Unmarshal(data, &actual))
	require.Equal(t, expected.IsMaterialized, actual.IsMaterialized)
	require.Equal(t, expected.IsIncremental, actual.IsIncremental)
}
