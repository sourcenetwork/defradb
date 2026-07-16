// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package cli

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/internal/utils"
)

type viewCommandCLI struct {
	CLI
	listViewStatus func(context.Context, ...options.Enumerable[options.ViewOptions]) ([]client.ViewStatus, error)
	repairViews    func(context.Context, ...options.Enumerable[options.ViewOptions]) error
	flushViews     func(context.Context, ...options.Enumerable[options.ViewOptions]) error
}

func (c *viewCommandCLI) ListViewStatus(
	ctx context.Context,
	opts ...options.Enumerable[options.ViewOptions],
) ([]client.ViewStatus, error) {
	return c.listViewStatus(ctx, opts...)
}

func (c *viewCommandCLI) RepairViews(
	ctx context.Context,
	opts ...options.Enumerable[options.ViewOptions],
) error {
	return c.repairViews(ctx, opts...)
}

func (c *viewCommandCLI) FlushViews(
	ctx context.Context,
	opts ...options.Enumerable[options.ViewOptions],
) error {
	return c.flushViews(ctx, opts...)
}

func TestViewLifecycleCommandsAreRegistered(t *testing.T) {
	root := NewDefraCommand(context.Background())
	for _, name := range []string{"status", "repair", "flush"} {
		cmd, _, err := root.Find([]string{"client", "view", name})
		require.NoError(t, err)
		require.Equal(t, name, cmd.Name())
	}
}

func TestViewLifecycleCommandsPassSelectionOptions(t *testing.T) {
	assertOptions := func(opts ...options.Enumerable[options.ViewOptions]) {
		actual := utils.NewOptions(opts...)
		require.Equal(t, "UserView", actual.CollectionName.Value())
		require.Equal(t, "collection-id", actual.CollectionID.Value())
		require.Equal(t, "collection-set-id", actual.CollectionSetID.Value())
		require.Equal(t, "version-id", actual.VersionID.Value())
		require.True(t, actual.GetInactive.Value())
	}

	cliClient := &viewCommandCLI{}
	cliClient.listViewStatus = func(
		_ context.Context,
		opts ...options.Enumerable[options.ViewOptions],
	) ([]client.ViewStatus, error) {
		assertOptions(opts...)
		return nil, nil
	}
	cliClient.repairViews = func(
		_ context.Context,
		opts ...options.Enumerable[options.ViewOptions],
	) error {
		assertOptions(opts...)
		return nil
	}
	cliClient.flushViews = func(
		_ context.Context,
		opts ...options.Enumerable[options.ViewOptions],
	) error {
		assertOptions(opts...)
		return nil
	}

	for name, makeCommand := range map[string]func(context.Context) *cobra.Command{
		"status": MakeViewStatusCommand,
		"repair": MakeViewRepairCommand,
		"flush":  MakeViewFlushCommand,
	} {
		t.Run(name, func(t *testing.T) {
			cmd := makeCommand(context.Background())
			cmd.SetContext(context.WithValue(context.Background(), clientContextKey, cliClient))
			cmd.SetArgs([]string{
				"--collection-name", "UserView",
				"--collection-id", "collection-id",
				"--collection-set-id", "collection-set-id",
				"--version-id", "version-id",
				"--get-inactive",
			})
			require.NoError(t, cmd.Execute())
		})
	}
}

func TestViewStatusWritesAllPublicFields(t *testing.T) {
	status := client.ViewStatus{
		Name:             "UserView",
		CollectionID:     "collection-id",
		VersionID:        "version-id",
		IsIncremental:    true,
		Lifecycle:        "building",
		Reason:           "reason",
		Fingerprint:      "fingerprint",
		ClassifierReason: "classifier-reason",
		Pending: client.ViewPendingWork{
			Dirty:           1,
			Invalidations:   2,
			Continuations:   3,
			Assemblies:      4,
			Scans:           5,
			Bytes:           6,
			OldestUnixMilli: 7,
		},
		EvaluationErrors: 8,
		StepCount:        9,
		Build: client.ViewBuildProgress{
			SourcesDone:  10,
			SourcesTotal: 11,
		},
	}
	cliClient := &viewCommandCLI{
		listViewStatus: func(
			context.Context,
			...options.Enumerable[options.ViewOptions],
		) ([]client.ViewStatus, error) {
			return []client.ViewStatus{status}, nil
		},
	}
	cmd := MakeViewStatusCommand(context.Background())
	cmd.SetContext(context.WithValue(context.Background(), clientContextKey, cliClient))
	var output bytes.Buffer
	cmd.SetOut(&output)

	require.NoError(t, cmd.Execute())
	require.JSONEq(t, `[{"name":"UserView","collectionID":"collection-id","versionID":"version-id","isIncremental":true,"lifecycle":"building","reason":"reason","fingerprint":"fingerprint","classifierReason":"classifier-reason","pending":{"dirty":1,"invalidations":2,"continuations":3,"assemblies":4,"scans":5,"bytes":6,"oldestUnixMilli":7},"evaluationErrors":8,"stepCount":9,"build":{"sourcesDone":10,"sourcesTotal":11}}]`, output.String())
}

func TestViewLifecycleCommandsReturnClientErrors(t *testing.T) {
	expectedErr := errors.New("view lifecycle error")
	cliClient := &viewCommandCLI{
		listViewStatus: func(
			context.Context,
			...options.Enumerable[options.ViewOptions],
		) ([]client.ViewStatus, error) {
			return nil, expectedErr
		},
		repairViews: func(context.Context, ...options.Enumerable[options.ViewOptions]) error {
			return expectedErr
		},
		flushViews: func(context.Context, ...options.Enumerable[options.ViewOptions]) error {
			return expectedErr
		},
	}

	for name, makeCommand := range map[string]func(context.Context) *cobra.Command{
		"status": MakeViewStatusCommand,
		"repair": MakeViewRepairCommand,
		"flush":  MakeViewFlushCommand,
	} {
		t.Run(name, func(t *testing.T) {
			cmd := makeCommand(context.Background())
			cmd.SetContext(context.WithValue(context.Background(), clientContextKey, cliClient))
			require.ErrorIs(t, cmd.Execute(), expectedErr)
		})
	}
}
