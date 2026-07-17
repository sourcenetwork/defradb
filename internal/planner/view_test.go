// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package planner

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/internal/core"
)

func TestConvertBetweenMapsDoesNotProjectHiddenDuplicateField(t *testing.T) {
	visibleChild := core.NewDocumentMapping()
	visibleChild.Add(0, "name")
	visibleChild.RenderKeys = []core.RenderKey{{Index: 0, Key: "name"}}
	hiddenChild := core.NewDocumentMapping()
	hiddenChild.Add(0, "name")

	source := core.NewDocumentMapping()
	source.Add(0, "books")
	source.SetChildAt(0, visibleChild)
	source.RenderKeys = []core.RenderKey{{Index: 0, Key: "books"}}
	source.Add(1, "books")
	source.SetChildAt(1, hiddenChild)
	source.Add(2, "legacy")

	destinationChild := core.NewDocumentMapping()
	destinationChild.Add(0, "name")
	destinationChild.RenderKeys = []core.RenderKey{{Index: 0, Key: "name"}}
	destination := core.NewDocumentMapping()
	destination.Add(0, "books")
	destination.SetChildAt(0, destinationChild)
	destination.RenderKeys = []core.RenderKey{{Index: 0, Key: "books"}}
	destination.Add(1, "legacy")

	result := convertBetweenMaps(source, destination, core.Doc{Fields: core.DocFields{
		[]core.Doc{{Fields: core.DocFields{"Visible"}}},
		[]core.Doc{{Fields: core.DocFields{"Hidden dependency"}}},
		"Fallback",
	}})
	books, ok := result.Fields[0].([]core.Doc)
	require.True(t, ok)
	require.Equal(t, []core.Doc{{Fields: core.DocFields{"Visible"}}}, books)
	require.Equal(t, "Fallback", result.Fields[1])
}
