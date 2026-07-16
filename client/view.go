// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package client

// ViewStatus describes the lifecycle and pending work of a view.
type ViewStatus struct {
	Name             string            `json:"name"`
	CollectionID     string            `json:"collectionID"`
	VersionID        string            `json:"versionID"`
	IsIncremental    bool              `json:"isIncremental"`
	Lifecycle        string            `json:"lifecycle"`
	Reason           string            `json:"reason,omitempty"`
	Fingerprint      string            `json:"fingerprint,omitempty"`
	ClassifierReason string            `json:"classifierReason,omitempty"`
	Pending          ViewPendingWork   `json:"pending"`
	EvaluationErrors uint64            `json:"evaluationErrors"`
	StepCount        uint64            `json:"stepCount"`
	Build            ViewBuildProgress `json:"build"`
}

// ViewPendingWork describes durable work not yet processed for a view.
type ViewPendingWork struct {
	Dirty           uint64 `json:"dirty"`
	Invalidations   uint64 `json:"invalidations"`
	Continuations   uint64 `json:"continuations"`
	Assemblies      uint64 `json:"assemblies"`
	Scans           uint64 `json:"scans"`
	Bytes           uint64 `json:"bytes"`
	OldestUnixMilli int64  `json:"oldestUnixMilli"`
}

// ViewBuildProgress describes source-scan progress for a view build.
type ViewBuildProgress struct {
	SourcesDone  uint64 `json:"sourcesDone"`
	SourcesTotal uint64 `json:"sourcesTotal"`
}
