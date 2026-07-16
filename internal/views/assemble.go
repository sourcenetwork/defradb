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
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/sourcenetwork/defradb/client/request"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/defradb/internal/dataflow"
)

const filterEvaluationErrorCode = "filter_evaluation_failed"

// Assemble rebuilds one root-only output row from the plan's base trace.
func (p *Plan) Assemble(
	ctx context.Context,
	rowKey []byte,
	state dataflow.StateStore,
) (*RowOutcome, error) {
	role, ok := p.Roles[rootSourceID]
	if !ok {
		return nil, fmt.Errorf("assemble row %q: root source role is missing", rowKey)
	}
	if len(p.view.Fields) <= core.DocIDFieldIndex ||
		p.view.Fields[core.DocIDFieldIndex].Name != request.DocIDFieldName {
		return nil, fmt.Errorf(
			"assemble row %q: view schema must have %q at position %d",
			rowKey,
			request.DocIDFieldName,
			core.DocIDFieldIndex,
		)
	}

	entry, found, err := scanSingleRoot(ctx, state, role.baseID, rowKey)
	if err != nil {
		return nil, fmt.Errorf("assemble row %q: %w", rowKey, err)
	}
	if !found {
		return nil, nil
	}

	if !bytes.Equal(entry.DocID, rowKey) {
		return nil, corruptf("root trace row identity %q does not match key %q", entry.DocID, rowKey)
	}

	if width := len(entry.Row.Fields); width != len(role.source.Fields) {
		return nil, corruptf(
			"root trace row has %d fields, source schema requires %d: %q",
			width,
			len(role.source.Fields),
			rowKey,
		)
	}

	matches, err := role.matcher.Match(entry.Row)
	if err != nil {
		return &RowOutcome{
			DocShortID: entry.DocShortID,
			EvaluationError: &EvaluationError{
				Code:    filterEvaluationErrorCode,
				Path:    []string{request.FilterClause},
				Details: map[string]any{"error": err.Error()},
			},
		}, nil
	}
	if !matches {
		return nil, nil
	}

	row := core.Doc{
		Fields:              make(core.DocFields, len(p.view.Fields)),
		CollectionVersionID: p.view.VersionID,
	}
	for _, assignment := range role.output {
		row.Fields[assignment.destinationIndex] = entry.Row.Fields[assignment.sourceIndex]
	}
	row.Fields[core.DocIDFieldIndex] = string(entry.DocID)

	return &RowOutcome{DocShortID: entry.DocShortID, Row: &row}, nil
}

func scanSingleRoot(
	ctx context.Context,
	state dataflow.StateStore,
	trace dataflow.TraceID,
	rowKey []byte,
) (dataflow.Entry, bool, error) {
	if err := ctx.Err(); err != nil {
		return dataflow.Entry{}, false, err
	}

	iterator := state.Scan(trace, rowKey)
	hasEntry, err := iterator.Next()
	if err != nil {
		return dataflow.Entry{}, false, errors.Join(err, iterator.Close())
	}
	if !hasEntry {
		return dataflow.Entry{}, false, iterator.Close()
	}
	entry := iterator.Value()

	if err := ctx.Err(); err != nil {
		return dataflow.Entry{}, false, errors.Join(err, iterator.Close())
	}
	hasDuplicate, err := iterator.Next()
	if err != nil {
		return dataflow.Entry{}, false, errors.Join(err, iterator.Close())
	}
	if hasDuplicate {
		return dataflow.Entry{}, false, errors.Join(
			fmt.Errorf("root trace contains multiple rows for key %q", rowKey),
			iterator.Close(),
		)
	}
	if err := iterator.Close(); err != nil {
		return dataflow.Entry{}, false, err
	}
	return entry, true, nil
}
