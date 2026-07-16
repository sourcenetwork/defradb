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

type assembledRole struct {
	evaluation      core.Doc
	output          core.Doc
	present         bool
	evaluationError *EvaluationError
}

type visibleRelationValue struct {
	edge      relationEdge
	documents []core.Doc
}

// Assemble rebuilds one output row from the plan's recursively assembled traces.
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

	entry, found, err := scanSingleton(ctx, state, role.baseID, rowKey, "root trace")
	if err != nil {
		return nil, fmt.Errorf("assemble row %q: %w", rowKey, err)
	}
	if !found {
		return nil, nil
	}
	if !bytes.Equal(entry.DocID, rowKey) {
		return nil, corruptf("root trace row identity %q does not match key %q", entry.DocID, rowKey)
	}

	assembled, err := p.assembleRole(ctx, state, rootSourceID, entry, nil)
	if err != nil {
		return nil, fmt.Errorf("assemble row %q: %w", rowKey, err)
	}
	if assembled.evaluationError != nil {
		return &RowOutcome{DocShortID: entry.DocShortID, EvaluationError: assembled.evaluationError}, nil
	}
	if !assembled.present {
		return nil, nil
	}
	if len(assembled.output.Fields) != len(p.view.Fields) || assembled.output.CollectionVersionID != p.view.VersionID {
		return nil, fmt.Errorf("assemble row %q: root output schema does not match view", rowKey)
	}
	assembled.output.Fields[core.DocIDFieldIndex] = string(entry.DocID)
	return &RowOutcome{DocShortID: entry.DocShortID, Row: &assembled.output}, nil
}

func (p *Plan) assembleRole(
	ctx context.Context,
	state dataflow.StateStore,
	roleID dataflow.SourceID,
	entry dataflow.Entry,
	path []string,
) (assembledRole, error) {
	role, ok := p.Roles[roleID]
	if !ok {
		return assembledRole{}, fmt.Errorf("relation source role %q is missing", roleID)
	}
	if err := validateRoleEntry(roleID, role, entry); err != nil {
		return assembledRole{}, err
	}
	if role.evalWidth < len(role.source.Fields) {
		return assembledRole{}, fmt.Errorf(
			"relation source role %q evaluation width %d is smaller than source width %d",
			roleID,
			role.evalWidth,
			len(role.source.Fields),
		)
	}

	evaluation := entry.Row.Clone()
	if len(evaluation.Fields) < role.evalWidth {
		evaluation.Fields = append(evaluation.Fields, make(core.DocFields, role.evalWidth-len(evaluation.Fields))...)
	}
	evaluation.Fields[core.DocIDFieldIndex] = string(entry.DocID)
	visible := make([]visibleRelationValue, 0, len(role.children))
	for _, edgeID := range role.children {
		edge, ok := p.edges[edgeID]
		if !ok {
			return assembledRole{}, fmt.Errorf("relation edge %q is missing", edgeID)
		}
		if edge.parent != roleID {
			return assembledRole{}, fmt.Errorf("relation edge %q has parent %q, expected %q", edgeID, edge.parent, roleID)
		}
		evaluations, outputs, evaluationError, err := p.assembleRelation(ctx, state, edge, entry, path)
		if err != nil {
			return assembledRole{}, err
		}
		if evaluationError != nil {
			return assembledRole{evaluationError: evaluationError}, nil
		}
		if edge.hidden {
			if edge.evalIndex < len(role.source.Fields) || edge.evalIndex >= len(evaluation.Fields) {
				return assembledRole{}, fmt.Errorf(
					"hidden relation edge %q has invalid evaluation index %d",
					edgeID,
					edge.evalIndex,
				)
			}
			setRelationValue(evaluation.Fields, edge.evalIndex, edge.many, evaluations)
			continue
		}
		visible = append(visible, visibleRelationValue{edge: edge, documents: outputs})
	}

	matches, err := role.matcher.Match(evaluation)
	if err != nil {
		return assembledRole{evaluationError: &EvaluationError{
			Code:    filterEvaluationErrorCode,
			Path:    append(append([]string(nil), path...), request.FilterClause),
			Details: map[string]any{"error": err.Error()},
		}}, nil
	}
	if !matches {
		return assembledRole{}, nil
	}

	output := core.Doc{
		Fields:              make(core.DocFields, len(role.outputSchema.Fields)),
		CollectionVersionID: role.outputSchema.VersionID,
	}
	if len(role.outputSchema.Fields) > core.DocIDFieldIndex &&
		role.outputSchema.Fields[core.DocIDFieldIndex].Name == request.DocIDFieldName {
		output.Fields[core.DocIDFieldIndex] = string(entry.DocID)
	}
	for _, assignment := range role.output {
		if assignment.sourceIndex < 0 || assignment.sourceIndex >= len(evaluation.Fields) ||
			assignment.destinationIndex < 0 || assignment.destinationIndex >= len(output.Fields) {
			return assembledRole{}, fmt.Errorf("relation source role %q has invalid output assignment", roleID)
		}
		output.Fields[assignment.destinationIndex] = evaluation.Fields[assignment.sourceIndex]
	}
	for _, relation := range visible {
		var value any
		if relation.edge.many {
			value = relation.documents
		} else if len(relation.documents) != 0 {
			value = relation.documents[0]
		}
		for _, destination := range relation.edge.destinationIndexes {
			if destination < 0 || destination >= len(output.Fields) {
				return assembledRole{}, fmt.Errorf("relation edge %q has invalid output index %d", relation.edge.id, destination)
			}
			field := role.outputSchema.Fields[destination]
			if field.Kind == nil || !field.Kind.IsObject() || field.Kind.IsArray() != relation.edge.many {
				return assembledRole{}, fmt.Errorf(
					"relation edge %q output cardinality does not match schema field %q",
					relation.edge.id,
					field.Name,
				)
			}
			output.Fields[destination] = value
		}
	}
	return assembledRole{evaluation: evaluation, output: output, present: true}, nil
}
func setRelationValue(fields core.DocFields, index int, many bool, documents []core.Doc) {
	if many {
		fields[index] = documents
	} else if len(documents) != 0 {
		fields[index] = documents[0]
	} else {
		fields[index] = nil
	}
}

func (p *Plan) assembleRelation(
	ctx context.Context,
	state dataflow.StateStore,
	edge relationEdge,
	parent dataflow.Entry,
	path []string,
) ([]core.Doc, []core.Doc, *EvaluationError, error) {
	childRole, ok := p.Roles[edge.child]
	if !ok {
		return nil, nil, nil, fmt.Errorf("relation edge %q child role %q is missing", edge.id, edge.child)
	}
	var entries []dataflow.Entry
	switch edge.fkRole {
	case edge.parent:
		if edge.many {
			return nil, nil, nil, fmt.Errorf("relation edge %q has parent-carried FK for to-many field", edge.id)
		}
		foreignKey, present, err := relationForeignKey(parent.Row, edge.fkIndex, edge.id)
		if err != nil || !present {
			return nil, nil, nil, err
		}
		entry, found, err := scanSingleton(ctx, state, childRole.baseID, []byte(foreignKey), "relation base trace")
		if err != nil {
			return nil, nil, nil, err
		}
		if found {
			if !bytes.Equal(entry.DocID, []byte(foreignKey)) {
				return nil, nil, nil, corruptf(
					"relation edge %q base row identity %q does not match FK %q",
					edge.id,
					entry.DocID,
					foreignKey,
				)
			}
			entries = append(entries, entry)
		}
	case edge.child:
		var err error
		entries, err = scanTrace(ctx, state, edge.arrangementID, parent.DocID, !edge.many, "relation arrangement")
		if err != nil {
			return nil, nil, nil, err
		}
		for _, entry := range entries {
			foreignKey, present, err := relationForeignKey(entry.Row, edge.fkIndex, edge.id)
			if err != nil {
				return nil, nil, nil, err
			}
			if !present || !bytes.Equal([]byte(foreignKey), parent.DocID) {
				return nil, nil, nil, corruptf(
					"relation edge %q arrangement FK %q does not match index key %q",
					edge.id,
					foreignKey,
					parent.DocID,
				)
			}
		}
	default:
		return nil, nil, nil, fmt.Errorf("relation edge %q has invalid FK role %q", edge.id, edge.fkRole)
	}

	evaluations := make([]core.Doc, 0, len(entries))
	outputs := make([]core.Doc, 0, len(entries))
	childPath := append(append([]string(nil), path...), edge.responseName)
	for _, entry := range entries {
		assembled, err := p.assembleRole(ctx, state, edge.child, entry, childPath)
		if err != nil {
			return nil, nil, nil, err
		}
		if assembled.evaluationError != nil {
			return nil, nil, assembled.evaluationError, nil
		}
		if assembled.present {
			evaluations = append(evaluations, assembled.evaluation)
			outputs = append(outputs, assembled.output)
		}
	}
	return evaluations, outputs, nil, nil
}

func validateRoleEntry(roleID dataflow.SourceID, role sourcePlan, entry dataflow.Entry) error {
	if entry.Sign != dataflow.Add {
		return corruptf("relation source role %q trace row has invalid sign %d", roleID, entry.Sign)
	}
	if entry.DocShortID == 0 {
		return corruptf("relation source role %q trace row has zero document short ID", roleID)
	}
	if len(entry.DocID) == 0 {
		return corruptf("relation source role %q trace row has empty document ID", roleID)
	}
	if width := len(entry.Row.Fields); width != len(role.source.Fields) {
		if roleID == rootSourceID {
			return corruptf(
				"root trace row has %d fields, source schema requires %d: %q",
				width,
				len(role.source.Fields),
				entry.DocID,
			)
		}
		return corruptf(
			"relation source role %q trace row has %d fields, source schema requires %d: %q",
			roleID,
			width,
			len(role.source.Fields),
			entry.DocID,
		)
	}
	if entry.Row.CollectionVersionID != role.source.VersionID {
		return corruptf(
			"relation source role %q trace row version %q does not match source version %q",
			roleID,
			entry.Row.CollectionVersionID,
			role.source.VersionID,
		)
	}
	if value := entry.Row.Fields[core.DocIDFieldIndex]; value != nil {
		docID, ok := value.(string)
		if !ok || !bytes.Equal([]byte(docID), entry.DocID) {
			return corruptf(
				"relation source role %q projected document ID does not match trace identity %q",
				roleID,
				entry.DocID,
			)
		}
	}
	return nil
}

func relationForeignKey(row core.Doc, index int, edge relationEdgeID) (string, bool, error) {
	if index < 0 || index >= len(row.Fields) {
		return "", false, corruptf("relation edge %q FK index %d is unavailable", edge, index)
	}
	value := row.Fields[index]
	if value == nil {
		return "", false, nil
	}
	foreignKey, ok := value.(string)
	if !ok || foreignKey == "" {
		return "", false, corruptf("relation edge %q has invalid non-nil FK value %T(%v)", edge, value, value)
	}
	return foreignKey, true, nil
}

func scanSingleton(
	ctx context.Context,
	state dataflow.StateStore,
	trace dataflow.TraceID,
	key []byte,
	label string,
) (dataflow.Entry, bool, error) {
	entries, err := scanTrace(ctx, state, trace, key, true, label)
	if err != nil {
		return dataflow.Entry{}, false, err
	}
	if len(entries) == 0 {
		return dataflow.Entry{}, false, nil
	}
	return entries[0], true, nil
}

func scanTrace(
	ctx context.Context,
	state dataflow.StateStore,
	trace dataflow.TraceID,
	key []byte,
	singleton bool,
	label string,
) (entries []dataflow.Entry, scanErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	iterator := state.Scan(trace, key)
	if iterator == nil {
		return nil, corruptf("%s %q returned a nil iterator", label, trace)
	}
	defer func() {
		scanErr = errors.Join(scanErr, iterator.Close())
	}()

	var previous uint64
	seenDocIDs := make(map[string]struct{})
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hasEntry, err := iterator.Next()
		if err != nil {
			return nil, fmt.Errorf("scan %s %q: %w", label, trace, err)
		}
		if !hasEntry {
			return entries, nil
		}
		entry := iterator.Value()
		if singleton && len(entries) != 0 {
			return nil, corruptf("%s contains multiple rows for key %q", label, key)
		}
		if entry.Sign != dataflow.Add {
			return nil, corruptf("%s row has invalid sign %d", label, entry.Sign)
		}
		if !bytes.Equal(entry.Key, key) {
			return nil, corruptf("%s row key %q does not match scan key %q", label, entry.Key, key)
		}
		if entry.DocShortID == 0 || entry.DocShortID <= previous {
			return nil, corruptf("%s document short IDs are not strictly increasing", label)
		}
		if len(entry.DocID) == 0 {
			return nil, corruptf("%s row has empty document ID", label)
		}
		if _, exists := seenDocIDs[string(entry.DocID)]; exists {
			return nil, corruptf("%s contains duplicate document identity %q", label, entry.DocID)
		}
		seenDocIDs[string(entry.DocID)] = struct{}{}
		previous = entry.DocShortID
		entries = append(entries, entry)
	}
}
