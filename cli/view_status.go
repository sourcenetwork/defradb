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

func MakeViewStatusCommand(ctx context.Context) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status",
		Short: "List view lifecycle status",
		Args:  cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			statuses, err := mustGetContextCLIClient(cmd).ListViewStatus(
				cmd.Context(),
				getViewSelectorOptions(cmd),
			)
			if err != nil {
				return err
			}
			return writeJSON(cmd, statuses)
		},
	}

	EmbedCLIExample(ctx, cmd, "list all active view statuses",
		`defradb client view status`)
	EmbedCLIExample(ctx, cmd, "list a view status by name",
		`defradb client view status --collection-name UserView`)

	setCollectionSelectorFlags(cmd)
	return cmd
}
