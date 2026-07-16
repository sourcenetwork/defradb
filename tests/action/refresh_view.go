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

	acpIdentity "github.com/sourcenetwork/defradb/acp/identity"
	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/tests/state"
	"github.com/sourcenetwork/immutable"
)

// RefreshViews action will execute a call to `store.RefreshViews` using the provided options.
type RefreshViews struct {
	stateful

	// NodeID may hold the ID (index) of a node to refresh views on.
	//
	// If a value is not provided the views will be refreshed on all nodes.
	NodeID immutable.Option[int]

	// The identity of this request. Optional.
	//
	// If node acp is enabled, identity will be used to check if this operation can be performed.
	Identity immutable.Option[state.Identity]

	// The set of fetch options for the views.
	FilterOptions *options.RefreshViewsOptionsBuilder

	// Any error expected from the action. Optional.
	//
	// String can be a partial, and the test will pass if an error is returned that
	// contains this string.
	ExpectedError string

	// Used to identify the transaction for this to run against. Optional.
	TransactionID immutable.Option[int]
}

var _ Action = (*RefreshViews)(nil)
var _ Stateful = (*RefreshViews)(nil)

// Execute executes the refresh views action.
func (a *RefreshViews) Execute() {
	nodeIDs, nodes := getNodesWithIDs(a.NodeID, a.s.Nodes)
	for index, node := range nodes {
		nodeID := nodeIDs[index]

		identOpts := options.RefreshViews()
		identOption := getIdentityForRequestSpecificToNode(a.s, a.Identity, nodeID)
		if identOption.HasValue() {
			identOpts.SetIdentity(identOption.Value())
		}

		var allOpts []options.Enumerable[options.RefreshViewsOptions]
		if a.FilterOptions != nil {
			a.FilterOptions.Reset()
			allOpts = append(allOpts, a.FilterOptions)
		}
		allOpts = append(allOpts, identOpts)

		// Check if a transaction is attached to this action. If so, we will be using it.
		var txn client.Txn
		var err error
		if a.TransactionID.HasValue() {
			txn, err = a.s.GetTransaction(node, a.TransactionID)
			require.NoError(a.s.T, err)
			err = txn.RefreshViews(a.s.Ctx, allOpts...)
		} else {
			err = node.RefreshViews(a.s.Ctx, allOpts...)
		}

		expectedErrorRaised := assertError(a.s.T, err, a.ExpectedError)
		assertExpectedErrorRaised(a.s.T, a.ExpectedError, expectedErrorRaised)
	}
}

// refreshViews refreshes or flushes views for all collection names in state.
// This is used by the Request action before asserting view results.
func refreshViews(
	s *state.State,
	node *state.NodeState,
	identity immutable.Option[acpIdentity.Identity],
	expectedError string,
) bool {
	if s.ViewType == state.CachelessViewType {
		return false
	}
	if s.ViewType == state.IncrementalViewType {
		opts := options.Views()
		if identity.HasValue() {
			opts.SetIdentity(identity.Value())
		}
		return assertError(s.T, node.FlushViews(s.Ctx, opts), expectedError)
	}
	for _, colName := range s.CollectionNames {
		opts := options.RefreshViews().SetCollectionName(colName)
		if identity.HasValue() {
			opts.SetIdentity(identity.Value())
		}
		if assertError(s.T, node.RefreshViews(s.Ctx, opts), expectedError) {
			return true
		}
	}
	return false
}
