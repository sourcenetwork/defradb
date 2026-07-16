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

package action

import (
	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/immutable"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/tests/state"
)

// ListViewStatus lists lifecycle status for the selected views.
type ListViewStatus struct {
	stateful

	NodeID          immutable.Option[int]
	Identity        immutable.Option[state.Identity]
	FilterOptions   *options.ViewOptionsBuilder
	ExpectedResults []client.ViewStatus
	ExpectedError   string
}

var _ Action = (*ListViewStatus)(nil)
var _ Stateful = (*ListViewStatus)(nil)

func (a *ListViewStatus) Execute() {
	nodeIDs, nodes := getNodesWithIDs(a.NodeID, a.s.Nodes)
	for index, node := range nodes {
		nodeID := nodeIDs[index]
		actual, err := node.ListViewStatus(
			a.s.Ctx,
			viewLifecycleOptions(a.s, nodeID, a.Identity, a.FilterOptions)...,
		)
		expectedErrorRaised := assertError(a.s.T, err, a.ExpectedError)
		assertExpectedErrorRaised(a.s.T, a.ExpectedError, expectedErrorRaised)
		if expectedErrorRaised || a.ExpectedResults == nil {
			continue
		}

		expected := append([]client.ViewStatus(nil), a.ExpectedResults...)
		for i := range expected {
			expected[i].Name = replace(a.s, nodeID, expected[i].Name)
			expected[i].CollectionID = replace(a.s, nodeID, expected[i].CollectionID)
			expected[i].VersionID = replace(a.s, nodeID, expected[i].VersionID)
		}
		require.Equal(a.s.T, expected, actual)
	}
}

// RepairViews schedules rebuilds for the selected incremental views.
type RepairViews struct {
	stateful

	NodeID        immutable.Option[int]
	Identity      immutable.Option[state.Identity]
	FilterOptions *options.ViewOptionsBuilder
	ExpectedError string
}

var _ Action = (*RepairViews)(nil)
var _ Stateful = (*RepairViews)(nil)

func (a *RepairViews) Execute() {
	nodeIDs, nodes := getNodesWithIDs(a.NodeID, a.s.Nodes)
	for index, node := range nodes {
		err := node.RepairViews(
			a.s.Ctx,
			viewLifecycleOptions(a.s, nodeIDs[index], a.Identity, a.FilterOptions)...,
		)
		expectedErrorRaised := assertError(a.s.T, err, a.ExpectedError)
		assertExpectedErrorRaised(a.s.T, a.ExpectedError, expectedErrorRaised)
	}
}

// FlushViews waits for the selected incremental views to catch up.
type FlushViews struct {
	stateful

	NodeID        immutable.Option[int]
	Identity      immutable.Option[state.Identity]
	FilterOptions *options.ViewOptionsBuilder
	ExpectedError string
}

var _ Action = (*FlushViews)(nil)
var _ Stateful = (*FlushViews)(nil)

func (a *FlushViews) Execute() {
	nodeIDs, nodes := getNodesWithIDs(a.NodeID, a.s.Nodes)
	for index, node := range nodes {
		err := node.FlushViews(
			a.s.Ctx,
			viewLifecycleOptions(a.s, nodeIDs[index], a.Identity, a.FilterOptions)...,
		)
		expectedErrorRaised := assertError(a.s.T, err, a.ExpectedError)
		assertExpectedErrorRaised(a.s.T, a.ExpectedError, expectedErrorRaised)
	}
}

func viewLifecycleOptions(
	s *state.State,
	nodeID int,
	identity immutable.Option[state.Identity],
	filter *options.ViewOptionsBuilder,
) []options.Enumerable[options.ViewOptions] {
	result := make([]options.Enumerable[options.ViewOptions], 0, 2)
	if filter != nil {
		filter.Reset()
		result = append(result, filter)
	}
	identityOptions := options.Views()
	ident := getIdentityForRequestSpecificToNode(s, identity, nodeID)
	if ident.HasValue() {
		identityOptions.SetIdentity(ident.Value())
	}
	return append(result, identityOptions)
}
