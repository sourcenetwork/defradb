// Copyright 2026 Democratized Data Foundation
//
// This file is part of the DefraDB test suite.
//
// The DefraDB test suite is licensed under either:
//
//   (1) GNU Affero General Public License v3
//   (2) Business Source License 1.1
//
// See tests/LICENSE for details.

package simple

import (
	"testing"

	"github.com/sourcenetwork/immutable"

	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/tests/action"
	testUtils "github.com/sourcenetwork/defradb/tests/integration"
	"github.com/sourcenetwork/defradb/tests/state"
)

func TestView_IncrementalLifecyclePublicAPI(t *testing.T) {
	viewOptions := options.Views().SetCollectionName("UserView")
	test := testUtils.TestCase{
		SupportedClientTypes: immutable.Some([]state.ClientType{
			state.GoClientType,
			state.HTTPClientType,
			state.CLIClientType,
		}),
		SupportedViewTypes: immutable.Some([]testUtils.ViewType{testUtils.IncrementalViewType}),
		Actions: []any{
			&action.AddCollection{SDL: `type User { name: String }`},
			&action.AddView{
				Query: `User { name }`,
				SDL: `
					type UserView {
						name: String
					}
				`,
			},
			&action.FlushViews{FilterOptions: viewOptions},
			&action.ListViewStatus{FilterOptions: viewOptions},
			&action.AddDoc{Doc: `{"name":"John"}`},
			&action.FlushViews{FilterOptions: viewOptions},
			&action.Request{
				DoNotRefreshViews: true,
				Request:           `query { UserView { name } }`,
				Results: map[string]any{
					"UserView": []map[string]any{{"name": "John"}},
				},
			},
			&action.RepairViews{FilterOptions: viewOptions},
			&action.FlushViews{FilterOptions: viewOptions},
			&action.Request{
				DoNotRefreshViews: true,
				Request:           `query { UserView { name } }`,
				Results: map[string]any{
					"UserView": []map[string]any{{"name": "John"}},
				},
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}
