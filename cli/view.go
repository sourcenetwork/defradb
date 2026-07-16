// Copyright 2023 Democratized Data Foundation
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

	"github.com/sourcenetwork/defradb/client/options"
	iIdentity "github.com/sourcenetwork/defradb/internal/identity"
)

func MakeViewCommand(ctx context.Context) *cobra.Command {
	var cmd = &cobra.Command{
		Use:   "view",
		Short: "Manage views within a running DefraDB instance",
		Long:  "Manage views within a running DefraDB instance",
	}

	return cmd
}

func getViewSelectorOptions(cmd *cobra.Command) *options.ViewOptionsBuilder {
	name, _ := cmd.Flags().GetString("collection-name")
	collectionID, _ := cmd.Flags().GetString("collection-id")
	collectionSetID, _ := cmd.Flags().GetString("collection-set-id")
	versionID, _ := cmd.Flags().GetString("version-id")
	getInactive, _ := cmd.Flags().GetBool("get-inactive")

	opt := options.WithIdentity(options.Views(), iIdentity.FromContext(cmd.Context()))
	if versionID != "" {
		opt.SetVersionID(versionID)
	}
	if collectionID != "" {
		opt.SetCollectionID(collectionID)
	}
	if collectionSetID != "" {
		opt.SetCollectionSetID(collectionSetID)
	}
	if name != "" {
		opt.SetCollectionName(name)
	}
	if getInactive {
		opt.SetGetInactive(true)
	}
	return opt
}
