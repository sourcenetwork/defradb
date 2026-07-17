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
	"reflect"

	"github.com/sourcenetwork/defradb/client/request"
	"github.com/sourcenetwork/defradb/internal/core"
	"github.com/sourcenetwork/defradb/internal/dataflow"
	"github.com/sourcenetwork/defradb/internal/query/semantics"
	"github.com/sourcenetwork/immutable"
)

const (
	filterEvaluationErrorCode    = "filter_evaluation_failed"
	aggregateEvaluationErrorCode = "aggregate_evaluation_failed"
)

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

type aggregateContributionError struct {
	host string
	err  error
}

func (e *aggregateContributionError) Error() string { return e.err.Error() }
func (e *aggregateContributionError) Unwrap() error { return e.err }

// Assemble rebuilds one output row from the plan's recursively assembled traces.
func (p *Plan) Assemble(
	ctx context.Context,
	rowKey []byte,
	state dataflow.StateStore,
) (*RowOutcome, error) {
	if p.Grouped {
		return p.assembleGrouped(ctx, rowKey, state)
	}
	return p.assembleDocument(ctx, rowKey, state)
}

func (p *Plan) assembleDocument(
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

func (p *Plan) assembleGrouped(
	ctx context.Context,
	rowKey []byte,
	state dataflow.StateStore,
) (*RowOutcome, error) {
	role, ok := p.Roles[rootSourceID]
	if !ok {
		return nil, fmt.Errorf("assemble group %x: root source role is missing", rowKey)
	}
	entries, err := scanTrace(ctx, state, p.groupTraceID, rowKey, false, "root group trace")
	if err != nil {
		return nil, fmt.Errorf("assemble group %x: %w", rowKey, err)
	}
	if len(entries) == 0 {
		return nil, nil
	}
	groupValues, err := p.decodeGroupKey(rowKey)
	if err != nil {
		return nil, fmt.Errorf("assemble group %x: %w", rowKey, err)
	}
	if len(groupValues) != len(p.GroupFields) {
		return nil, corruptf("group key has %d values, expected %d", len(groupValues), len(p.GroupFields))
	}

	contributors := make([]core.Doc, 0, len(entries))
	for _, entry := range entries {
		evaluation, _, evaluationError, err := p.assembleEvaluation(
			ctx,
			state,
			rootSourceID,
			entry,
			nil,
		)
		if err != nil {
			return nil, fmt.Errorf("assemble group %x: %w", rowKey, err)
		}
		if evaluationError != nil {
			return &RowOutcome{EvaluationError: evaluationError}, nil
		}
		matches, err := role.matcher.Match(evaluation)
		if err != nil {
			return &RowOutcome{EvaluationError: filterEvaluationError([]string{request.FilterClause}, err)}, nil
		}
		if matches {
			contributors = append(contributors, evaluation)
		}
	}
	if len(contributors) == 0 {
		return nil, nil
	}

	evaluation := core.Doc{
		Fields:              make(core.DocFields, role.evalWidth),
		CollectionVersionID: role.source.VersionID,
	}
	for index, field := range p.GroupFields {
		if field.sourceIndex < 0 || field.sourceIndex >= len(evaluation.Fields) {
			return nil, fmt.Errorf("assemble group %x: group field %q has invalid source index", rowKey, field.Name)
		}
		evaluation.Fields[field.sourceIndex] = groupValues[index]
	}
	present, evaluationError := p.applyAggregates(&evaluation, contributors, role.aggregates, nil)
	if evaluationError != nil {
		return &RowOutcome{EvaluationError: evaluationError}, nil
	}
	if !present {
		return nil, nil
	}

	row := core.Doc{
		Fields:              make(core.DocFields, len(p.view.Fields)),
		CollectionVersionID: p.view.VersionID,
	}
	for index, field := range p.GroupFields {
		for _, destination := range field.destinationIndexes {
			if destination < 0 || destination >= len(row.Fields) {
				return nil, fmt.Errorf("assemble group %x: group field %q has invalid output index", rowKey, field.Name)
			}
			row.Fields[destination] = groupValues[index]
		}
	}
	for _, projection := range role.aggregates {
		if projection.evalIndex < 0 || projection.evalIndex >= len(evaluation.Fields) {
			return nil, fmt.Errorf(
				"assemble group %x: aggregate %q has invalid evaluation index",
				rowKey,
				projection.responseName,
			)
		}
		for _, destination := range projection.destinationIndexes {
			if destination < 0 || destination >= len(row.Fields) {
				return nil, fmt.Errorf("assemble group %x: aggregate %q has invalid output index", rowKey, projection.responseName)
			}
			row.Fields[destination] = evaluation.Fields[projection.evalIndex]
		}
	}
	for _, projection := range role.groups {
		members := make([]core.Doc, 0, len(contributors))
		for _, contributor := range contributors {
			matches, err := projection.matcher.Match(contributor)
			if err != nil {
				path := []string{projection.responseName, request.FilterClause}
				return &RowOutcome{EvaluationError: filterEvaluationError(path, err)}, nil
			}
			if !matches {
				continue
			}
			member := core.Doc{
				Fields:              make(core.DocFields, len(projection.outputSchema.Fields)),
				CollectionVersionID: projection.outputSchema.VersionID,
			}
			if len(member.Fields) > core.DocIDFieldIndex &&
				projection.outputSchema.Fields[core.DocIDFieldIndex].Name == request.DocIDFieldName {
				member.Fields[core.DocIDFieldIndex] = contributor.Fields[core.DocIDFieldIndex]
			}
			for _, assignment := range projection.output {
				if assignment.sourceIndex < 0 || assignment.sourceIndex >= len(contributor.Fields) ||
					assignment.destinationIndex < 0 || assignment.destinationIndex >= len(member.Fields) {
					return nil, fmt.Errorf(
						"assemble group %x: GROUP %q has invalid output assignment",
						rowKey,
						projection.responseName,
					)
				}
				member.Fields[assignment.destinationIndex] = contributor.Fields[assignment.sourceIndex]
			}
			members = append(members, member)
		}
		for _, destination := range projection.destinationIndexes {
			if destination < 0 || destination >= len(row.Fields) {
				return nil, fmt.Errorf("assemble group %x: GROUP %q has invalid output index", rowKey, projection.responseName)
			}
			row.Fields[destination] = members
		}
	}
	return &RowOutcome{Row: &row}, nil
}

func (p *Plan) assembleRole(
	ctx context.Context,
	state dataflow.StateStore,
	roleID dataflow.SourceID,
	entry dataflow.Entry,
	path []string,
) (assembledRole, error) {
	evaluation, visible, evaluationError, err := p.assembleEvaluation(ctx, state, roleID, entry, path)
	if err != nil {
		return assembledRole{}, err
	}
	if evaluationError != nil {
		return assembledRole{evaluationError: evaluationError}, nil
	}
	role := p.Roles[roleID]
	present, evaluationError := p.applyAggregates(&evaluation, []core.Doc{evaluation}, role.aggregates, path)
	if evaluationError != nil {
		return assembledRole{evaluationError: evaluationError}, nil
	}
	if !present {
		return assembledRole{}, nil
	}
	matches, err := role.matcher.Match(evaluation)
	if err != nil {
		return assembledRole{evaluationError: filterEvaluationError(
			append(append([]string(nil), path...), request.FilterClause),
			err,
		)}, nil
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
	for _, projection := range role.aggregates {
		for _, destination := range projection.destinationIndexes {
			if destination < 0 || destination >= len(output.Fields) {
				return assembledRole{}, fmt.Errorf(
					"relation source role %q aggregate %q has invalid output index",
					roleID,
					projection.responseName,
				)
			}
			output.Fields[destination] = evaluation.Fields[projection.evalIndex]
		}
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

func (p *Plan) assembleEvaluation(
	ctx context.Context,
	state dataflow.StateStore,
	roleID dataflow.SourceID,
	entry dataflow.Entry,
	path []string,
) (core.Doc, []visibleRelationValue, *EvaluationError, error) {
	role, ok := p.Roles[roleID]
	if !ok {
		return core.Doc{}, nil, nil, fmt.Errorf("relation source role %q is missing", roleID)
	}
	if err := validateRoleEntry(roleID, role, entry); err != nil {
		return core.Doc{}, nil, nil, err
	}
	if role.evalWidth < len(role.source.Fields) {
		return core.Doc{}, nil, nil, fmt.Errorf(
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
			return core.Doc{}, nil, nil, fmt.Errorf("relation edge %q is missing", edgeID)
		}
		if edge.parent != roleID {
			return core.Doc{}, nil, nil, fmt.Errorf("relation edge %q has parent %q, expected %q", edgeID, edge.parent, roleID)
		}
		evaluations, outputs, evaluationError, err := p.assembleRelation(ctx, state, edge, entry, path)
		if err != nil {
			return core.Doc{}, nil, nil, err
		}
		if evaluationError != nil {
			return core.Doc{}, nil, evaluationError, nil
		}
		if edge.hidden {
			if edge.evalIndex < len(role.source.Fields) || edge.evalIndex >= len(evaluation.Fields) {
				return core.Doc{}, nil, nil, fmt.Errorf(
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
	return evaluation, visible, nil, nil
}

func (p *Plan) applyAggregates(
	destination *core.Doc,
	contributors []core.Doc,
	projections []aggregateProjection,
	path []string,
) (present bool, evaluationError *EvaluationError) {
	for _, projection := range projections {
		sources := p.aggregateSources(*destination, contributors, projection)
		value, empty, err := p.fold(projection.kind, sources)
		if err != nil {
			var contributionError *aggregateContributionError
			if errors.As(err, &contributionError) {
				filterPath := append(
					append([]string(nil), path...),
					projection.responseName,
					contributionError.host,
					request.FilterClause,
				)
				return false, filterEvaluationError(filterPath, contributionError.err)
			}
			return false, &EvaluationError{
				Code:    aggregateEvaluationErrorCode,
				Path:    append(append([]string(nil), path...), projection.responseName),
				Details: map[string]any{"error": err.Error()},
			}
		}
		destination.Fields[projection.evalIndex] = value
		if projection.kind == aggregateAverage && empty {
			continue
		}
		matches, err := projection.matcher.Match(*destination)
		if err != nil {
			filterPath := append(append([]string(nil), path...), projection.responseName, request.FilterClause)
			return false, filterEvaluationError(filterPath, err)
		}
		if !matches {
			return false, nil
		}
	}
	return true, nil
}

func (p *Plan) aggregateSources(
	destination core.Doc,
	contributors []core.Doc,
	projection aggregateProjection,
) []semantics.NumericSource {
	sources := make([]semantics.NumericSource, len(projection.targets))
	for index := range projection.targets {
		target := projection.targets[index]
		host, inlineArray := p.aggregateTargetHost(destination, target)
		sources[index] = semantics.NumericSource{
			Values: func(yield func(any) bool) error {
				return p.streamAggregateTarget(contributors, projection.kind, target, host, inlineArray, yield)
			},
			Accumulator:       target.accumulator,
			Result:            target.result,
			IntegerViaFloat64: target.integerViaFloat64,
		}
	}
	return sources
}

func (p *Plan) streamAggregateTarget(
	contributors []core.Doc,
	kind aggregateKind,
	target aggregateTarget,
	host string,
	inlineArray bool,
	yield func(any) bool,
) error {
	emit := func(value any, document *core.Doc) (bool, error) {
		var matches bool
		var err error
		if document == nil {
			matches, err = target.matcher.MatchValue(value)
		} else {
			matches, err = target.matcher.Match(*document)
		}
		if err != nil {
			return false, &aggregateContributionError{host: host, err: err}
		}
		if !matches || (kind == aggregateAverage && emptyAggregateValue(value)) {
			return true, nil
		}
		return yield(value), nil
	}

	for contributorIndex := range contributors {
		contributor := &contributors[contributorIndex]
		switch target.mode {
		case aggregateTargetField:
			value := contributor.Fields[target.hostIndex]
			if kind == aggregateCount && target.matcher == nil {
				for count := semantics.CountValue(value); count > 0; count-- {
					if !yield(struct{}{}) {
						return nil
					}
				}
				continue
			}
			if value == nil {
				continue
			}
			if inlineArray {
				array := reflect.ValueOf(value)
				if array.Kind() != reflect.Array && array.Kind() != reflect.Slice {
					continue
				}
				for item := 0; item < array.Len(); item++ {
					more, err := emit(array.Index(item).Interface(), nil)
					if err != nil || !more {
						return err
					}
				}
				continue
			}
			more, err := emit(value, nil)
			if err != nil || !more {
				return err
			}
		case aggregateTargetRelation:
			emitDocument := func(document *core.Doc) (bool, error) {
				value := any(struct{}{})
				if target.valueIndex >= 0 {
					value = document.Fields[target.valueIndex]
				}
				return emit(value, document)
			}
			switch value := contributor.Fields[target.hostIndex].(type) {
			case core.Doc:
				more, err := emitDocument(&value)
				if err != nil || !more {
					return err
				}
			case []core.Doc:
				for documentIndex := range value {
					more, err := emitDocument(&value[documentIndex])
					if err != nil || !more {
						return err
					}
				}
			}
		case aggregateTargetGroup:
			value := any(struct{}{})
			if target.valueIndex >= 0 {
				value = contributor.Fields[target.valueIndex]
			}
			more, err := emit(value, contributor)
			if err != nil || !more {
				return err
			}
		}
	}
	return nil
}

func (p *Plan) aggregateTargetHost(destination core.Doc, target aggregateTarget) (string, bool) {
	switch target.mode {
	case aggregateTargetGroup:
		return request.GroupFieldName, false
	case aggregateTargetRelation:
		if edge, ok := p.edges[target.edge]; ok {
			return edge.responseName, false
		}
	}
	for _, role := range p.Roles {
		if role.source.VersionID == destination.CollectionVersionID &&
			target.hostIndex >= 0 && target.hostIndex < len(role.source.Fields) {
			field := role.source.Fields[target.hostIndex]
			return field.Name, field.Kind != nil && field.Kind.IsArray()
		}
	}
	return fmt.Sprintf("field[%d]", target.hostIndex), false
}

func emptyAggregateValue(value any) bool {
	if value == nil {
		return true
	}
	switch typed := value.(type) {
	case immutable.Option[int64]:
		return !typed.HasValue()
	case immutable.Option[float32]:
		return !typed.HasValue()
	case immutable.Option[float64]:
		return !typed.HasValue()
	default:
		return false
	}
}

func foldAggregate(kind aggregateKind, sources []semantics.NumericSource) (any, bool, error) {
	switch kind {
	case aggregateCount:
		count := 0
		for _, source := range sources {
			value, err := semantics.Count(source.Values)
			if err != nil {
				return nil, false, err
			}
			count += value
		}
		return count, false, nil
	case aggregateSum:
		value, err := semantics.Sum(sources...)
		return value, false, err
	case aggregateAverage:
		sum, err := semantics.Sum(sources...)
		if err != nil {
			return nil, false, err
		}
		count := 0
		for _, source := range sources {
			value, err := semantics.Count(source.Values)
			if err != nil {
				return nil, false, err
			}
			count += value
		}
		return semantics.Average(sum, count)
	case aggregateMin:
		value, err := semantics.Min(sources...)
		return value, value == nil, err
	case aggregateMax:
		value, err := semantics.Max(sources...)
		return value, value == nil, err
	default:
		return nil, false, fmt.Errorf("unknown aggregate kind %d", kind)
	}
}

func filterEvaluationError(path []string, err error) *EvaluationError {
	return &EvaluationError{
		Code:    filterEvaluationErrorCode,
		Path:    append([]string(nil), path...),
		Details: map[string]any{"error": err.Error()},
	}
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
