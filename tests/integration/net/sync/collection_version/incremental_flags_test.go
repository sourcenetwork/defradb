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

package collection_version

import (
	"testing"

	"github.com/sourcenetwork/immutable"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/tests/action"
	testUtils "github.com/sourcenetwork/defradb/tests/integration"
)

func TestSyncColVersion_IncrementalFlagsRemainLocal(t *testing.T) {
	test := testUtils.TestCase{
		SupportedViewTypes: immutable.Some([]testUtils.ViewType{
			testUtils.MaterializedViewType,
		}),
		Actions: []any{
			testUtils.RandomNetworkingConfig(),
			testUtils.RandomNetworkingConfig(),
			&action.AddCollection{
				SDL: `
					type User {
						name: String
					}
				`,
			},
			&action.AddView{
				NodeID: immutable.Some(0),
				Query: `
					User {
						name
					}
				`,
				SDL: `
					type UserView @materialized(if: true) @materialized(incremental: true) {
						name: String
					}
				`,
			},
			// Syncing an already-local definition must preserve its local flags.
			&action.SyncCollectionVersions{
				NodeID:     0,
				VersionIDs: []string{"{{.CollectionVersionID1}}"},
			},
			&action.GetCollections{
				NodeID:        immutable.Some(0),
				FilterOptions: options.GetCollections().SetCollectionName("UserView"),
				ExpectedResults: []client.CollectionVersion{
					{
						Name:           "UserView",
						IsActive:       true,
						IsMaterialized: true,
						IsIncremental:  true,
					},
				},
			},
			testUtils.ConnectPeers{
				SourceNodeID: 0,
				TargetNodeID: 1,
			},
			&action.SyncCollectionVersions{
				NodeID:     1,
				VersionIDs: []string{"{{.CollectionVersionID1}}"},
			},
			&action.GetCollections{
				NodeID:        immutable.Some(1),
				FilterOptions: options.GetCollections().SetGetInactive(true),
				ExpectedResults: []client.CollectionVersion{
					{
						Name:           "UserView",
						IsActive:       false,
						IsMaterialized: false,
						IsIncremental:  false,
					},
				},
			},
			&action.PatchCollection{
				NodeID: immutable.Some(1),
				Patch: `[
					{"op":"replace", "path":"/{{.CollectionVersionID1}}/IsMaterialized", "value":true},
					{"op":"replace", "path":"/{{.CollectionVersionID1}}/IsIncremental", "value":true}
				]`,
			},
			&action.GetCollections{
				NodeID:        immutable.Some(1),
				FilterOptions: options.GetCollections().SetGetInactive(true).SetCollectionName("UserView"),
				ExpectedResults: []client.CollectionVersion{
					{
						Name:           "UserView",
						IsActive:       false,
						IsMaterialized: true,
						IsIncremental:  true,
					},
				},
			},
		},
	}

	testUtils.ExecuteTestCase(t, test)
}
