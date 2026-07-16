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
)

// Transform fuses filtering and projection into one stateless node.
type Transform struct {
	Fn func(Entry) (Entry, bool)
}

// Step applies the transform to every input entry.
func (t Transform) Step(ctx context.Context, input Delta, _ StateStore) (Delta, error) {
	if t.Fn == nil {
		return Delta{}, fmt.Errorf("dataflow: nil transform function")
	}
	output := make([]Entry, 0, len(input.Entries))
	for _, entry := range input.Entries {
		if err := ctx.Err(); err != nil {
			return Delta{}, err
		}
		if transformed, ok := t.Fn(entry); ok {
			output = append(output, transformed)
		}
	}
	return Delta{Entries: output}.Consolidate(), nil
}

// Arrange stages its input in a trace and forwards it unchanged.
type Arrange struct {
	Trace TraceID
}

// Step applies all input changes to the arrangement.
func (a Arrange) Step(ctx context.Context, input Delta, state StateStore) (Delta, error) {
	if state == nil {
		return Delta{}, fmt.Errorf("dataflow: nil state store")
	}
	for _, entry := range input.Entries {
		if err := ctx.Err(); err != nil {
			return Delta{}, err
		}
		if entry.Sign != Add && entry.Sign != Remove {
			return Delta{}, fmt.Errorf("dataflow: invalid entry sign %d", entry.Sign)
		}
		if err := state.Apply(a.Trace, entry); err != nil {
			return Delta{}, fmt.Errorf("apply trace %q: %w", a.Trace, err)
		}
	}
	return input, nil
}
