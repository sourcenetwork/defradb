// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package dataflow

import (
	"context"
	"fmt"
	"sort"
)

// NodeID identifies one node within a circuit.
type NodeID string

// SourceID identifies one circuit input role.
type SourceID string

// Node is one operator in a circuit.
type Node interface {
	Step(context.Context, Delta, StateStore) (Delta, error)
}

// Circuit is an acyclic graph evaluated once in topological order.
type Circuit struct {
	Nodes  map[NodeID]Node
	Inputs map[SourceID][]NodeID
	Edges  map[NodeID][]NodeID
	Order  []NodeID
}

// Step seeds input inboxes, then steps every node once in Order and broadcasts
// its output to each downstream inbox.
func (c *Circuit) Step(ctx context.Context, input map[SourceID]Delta, state StateStore) error {
	if err := c.validate(input); err != nil {
		return err
	}

	inboxes := make(map[NodeID][]Entry, len(c.Nodes))
	sources := make([]string, 0, len(input))
	for source := range input {
		sources = append(sources, string(source))
	}
	sort.Strings(sources)
	for _, value := range sources {
		source := SourceID(value)
		for _, nodeID := range c.Inputs[source] {
			inboxes[nodeID] = append(inboxes[nodeID], input[source].Entries...)
		}
	}

	for _, nodeID := range c.Order {
		if err := ctx.Err(); err != nil {
			return err
		}
		inbox := Delta{Entries: inboxes[nodeID]}
		if err := inbox.validate(); err != nil {
			return fmt.Errorf("dataflow node %q inbox: %w", nodeID, err)
		}
		output, err := c.Nodes[nodeID].Step(ctx, inbox.Consolidate(), state)
		if err != nil {
			return fmt.Errorf("dataflow node %q: %w", nodeID, err)
		}
		if err := output.validate(); err != nil {
			return fmt.Errorf("dataflow node %q output: %w", nodeID, err)
		}
		for _, downstreamID := range c.Edges[nodeID] {
			inboxes[downstreamID] = append(inboxes[downstreamID], output.Entries...)
		}
	}
	return nil
}

func (c *Circuit) validate(input map[SourceID]Delta) error {
	if c == nil {
		return fmt.Errorf("dataflow: nil circuit")
	}

	position := make(map[NodeID]int, len(c.Order))
	for index, nodeID := range c.Order {
		node, ok := c.Nodes[nodeID]
		if !ok || node == nil {
			return fmt.Errorf("dataflow: order references missing node %q", nodeID)
		}
		if _, ok := position[nodeID]; ok {
			return fmt.Errorf("dataflow: order contains node %q more than once", nodeID)
		}
		position[nodeID] = index
	}

	nodeIDs := make([]string, 0, len(c.Nodes))
	for nodeID := range c.Nodes {
		nodeIDs = append(nodeIDs, string(nodeID))
	}
	sort.Strings(nodeIDs)
	for _, value := range nodeIDs {
		nodeID := NodeID(value)
		if _, ok := position[nodeID]; !ok {
			return fmt.Errorf("dataflow: node %q is missing from order", nodeID)
		}
	}

	for source := range input {
		if _, ok := c.Inputs[source]; !ok {
			return fmt.Errorf("dataflow: input references missing source %q", source)
		}
	}
	for source, targets := range c.Inputs {
		for _, target := range targets {
			if _, ok := c.Nodes[target]; !ok {
				return fmt.Errorf("dataflow: source %q references missing node %q", source, target)
			}
		}
	}
	for source, targets := range c.Edges {
		sourcePosition, ok := position[source]
		if !ok {
			return fmt.Errorf("dataflow: edges reference missing node %q", source)
		}
		for _, target := range targets {
			targetPosition, ok := position[target]
			if !ok {
				return fmt.Errorf("dataflow: node %q references missing node %q", source, target)
			}
			if sourcePosition >= targetPosition {
				return fmt.Errorf("dataflow: edge %q -> %q violates node order", source, target)
			}
		}
	}
	return nil
}
