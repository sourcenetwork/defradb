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
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/tests/state"

	"github.com/sourcenetwork/defradb/event"
)

// AddShadowView adds a non-materialized view without applying the active view matrix mode.
type AddShadowView struct {
	stateful

	Query string
	SDL   string
	Name  string
}

var _ Action = (*AddShadowView)(nil)
var _ Stateful = (*AddShadowView)(nil)

func (a *AddShadowView) Execute() {
	for _, node := range a.s.Nodes {
		versions, err := node.AddView(a.s.Ctx, a.Query, a.SDL, options.AddView())
		require.NoError(a.s.T, err)
		shadowFound := false
		for _, version := range versions {
			if version.Name == a.Name {
				require.False(a.s.T, version.IsMaterialized, "differential shadow view must be non-materialized")
				shadowFound = true
			}
		}
		require.True(a.s.T, shadowFound, "differential shadow view definition is missing")
		for _, version := range versions {
			appendCollectionVersion(a.s, version.VersionID)
		}
	}
	RefreshCollections(a.s)
}

// CompareViewResults flushes incremental work and compares two view roots as multisets.
// Nested arrays remain ordered because each row is compared through canonical JSON.
type CompareViewResults struct {
	stateful

	IncrementalRequest string
	IncrementalRoot    string
	ShadowRequest      string
	ShadowRoot         string
	Seed               int64
	Step               int
}

var _ Action = (*CompareViewResults)(nil)
var _ Stateful = (*CompareViewResults)(nil)

func (a *CompareViewResults) Execute() {
	for nodeID, node := range a.s.Nodes {
		require.NoError(a.s.T, node.FlushViews(a.s.Ctx, options.Views()))
		incremental := node.ExecRequest(a.s.Ctx, replace(a.s, nodeID, a.IncrementalRequest))
		shadow := node.ExecRequest(a.s.Ctx, replace(a.s, nodeID, a.ShadowRequest))
		require.Empty(a.s.T, incremental.GQL.Errors)
		require.Empty(a.s.T, shadow.GQL.Errors)
		require.Equal(
			a.s.T,
			canonicalRootRows(a.s.T, shadow.GQL.Data, a.ShadowRoot),
			canonicalRootRows(a.s.T, incremental.GQL.Data, a.IncrementalRoot),
			"differential view mismatch for seed %d after step %d",
			a.Seed,
			a.Step,
		)
	}
}

func canonicalRootRows(t require.TestingT, data any, root string) []string {
	result, ok := data.(map[string]any)
	require.True(t, ok, "request data has type %T", data)
	value, ok := result[root]
	require.True(t, ok, "request data has no root %q", root)
	encodedRows, err := json.Marshal(value)
	require.NoError(t, err)
	var rows []json.RawMessage
	require.NoError(t, json.Unmarshal(encodedRows, &rows), "request root %q has type %T", root, value)
	encoded := make([]string, len(rows))
	for index, row := range rows {
		encoded[index] = string(row)
	}
	sort.Strings(encoded)
	return encoded
}

// ConcurrentRequests executes one committed request per goroutine and waits for every result.
type ConcurrentRequests struct {
	stateful

	Requests []string
}

var _ Action = (*ConcurrentRequests)(nil)
var _ Stateful = (*ConcurrentRequests)(nil)

func (a *ConcurrentRequests) Execute() {
	for nodeID, node := range a.s.Nodes {
		results := make(chan error, len(a.Requests))
		var wait sync.WaitGroup
		for _, raw := range a.Requests {
			request := replace(a.s, nodeID, raw)
			wait.Go(func() {
				results <- withRetryOnNode(node, func() error {
					result := node.ExecRequest(a.s.Ctx, request)
					return errors.Join(result.GQL.Errors...)
				})
			})
		}
		wait.Wait()
		close(results)
		for err := range results {
			require.NoError(a.s.T, err)
		}
		consumed := drainUpdateEvents(a.s.T, node, 250*time.Millisecond)
		require.GreaterOrEqual(a.s.T, consumed, len(a.Requests))
	}
}

func drainUpdateEvents(t require.TestingT, node *state.NodeState, quietFor time.Duration) int {
	quiet := time.NewTimer(quietFor)
	consumed := 0
drainEvents:
	for {
		select {
		case message, ok := <-node.Event.Update.Message():
			require.True(t, ok, "subscription closed waiting for update event")
			update, ok := message.Data.(event.Update)
			require.True(t, ok, "update event has type %T", message.Data)
			if !update.IsRelay {
				consumed++
			}
			if !quiet.Stop() {
				select {
				case <-quiet.C:
				default:
				}
			}
			quiet.Reset(quietFor)
		case <-quiet.C:
			break drainEvents
		}
	}
	return consumed
}
