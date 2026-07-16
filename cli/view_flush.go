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
	"context"

	"github.com/spf13/cobra"
)

func MakeViewFlushCommand(ctx context.Context) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "flush",
		Short: "Wait for selected incremental views to catch up",
		Args:  cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			return mustGetContextCLIClient(cmd).FlushViews(
				cmd.Context(),
				getViewSelectorOptions(cmd),
			)
		},
	}

	EmbedCLIExample(ctx, cmd, "flush all incremental views",
		`defradb client view flush`)
	EmbedCLIExample(ctx, cmd, "flush an incremental view by name",
		`defradb client view flush --collection-name UserView`)

	setCollectionSelectorFlags(cmd)
	return cmd
}
