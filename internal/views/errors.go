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
	"errors"
	"strings"
)

// ReasonCode identifies a query shape unsupported by incremental views.
type ReasonCode string

const (
	ReasonViewDefinitionOrder         ReasonCode = "view_definition_order"
	ReasonViewDefinitionLimit         ReasonCode = "view_definition_limit"
	ReasonViewDefinitionOffset        ReasonCode = "view_definition_offset"
	ReasonViewGroupedRelation         ReasonCode = "view_grouped_relation"
	ReasonViewAggregateRelationFilter ReasonCode = "view_aggregate_relation_filter"
	ReasonViewAggregateTargetOrder    ReasonCode = "view_aggregate_target_order"
	ReasonViewAggregateTargetLimit    ReasonCode = "view_aggregate_target_limit"
	ReasonViewAggregateTargetOffset   ReasonCode = "view_aggregate_target_offset"
	ReasonViewSource                  ReasonCode = "view_source"
	ReasonViewVersion                 ReasonCode = "view_version"
	ReasonViewCIDTarget               ReasonCode = "view_cid_target"
	ReasonViewDocIDTarget             ReasonCode = "view_doc_id_target"
	ReasonViewShowDeleted             ReasonCode = "view_show_deleted"
	ReasonViewLens                    ReasonCode = "view_lens"
	ReasonViewSimilarity              ReasonCode = "view_similarity"
	ReasonViewSourcePolicy            ReasonCode = "view_source_policy"
	ReasonViewRelationPhase3          ReasonCode = "view_relation_phase3"
	ReasonViewGroupByPhase3           ReasonCode = "view_group_by_phase3"
	ReasonViewAggregatePhase3         ReasonCode = "view_aggregate_phase3"
)

// UnsupportedError describes the highest-priority unsupported query shape.
type UnsupportedError struct {
	Code ReasonCode
	Path []string
}

func (e *UnsupportedError) Error() string {
	if len(e.Path) == 0 {
		return string(e.Code)
	}
	return string(e.Code) + ": " + strings.Join(e.Path, ".")
}

// Reason extracts an unsupported-view reason from err, including wrapped errors.
func Reason(err error) (ReasonCode, bool) {
	var unsupported *UnsupportedError
	if !errors.As(err, &unsupported) {
		return "", false
	}
	return unsupported.Code, true
}
