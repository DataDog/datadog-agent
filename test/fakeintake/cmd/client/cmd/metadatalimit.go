// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package cmd

import (
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/DataDog/datadog-agent/test/fakeintake/api"
	"github.com/DataDog/datadog-agent/test/fakeintake/client"
)

// NewMetadataLimitCommand returns the metadata-limit command
func NewMetadataLimitCommand(cl **client.Client) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "metadata-limit",
		Short: "Advertise and apply metadata payload size limits on an endpoint",
	}
	cmd.AddCommand(newMetadataLimitSetCommand(cl), newMetadataLimitStatsCommand(cl))
	return cmd
}

func newMetadataLimitSetCommand(cl **client.Client) *cobra.Command {
	var limit api.MetadataLimit
	cmd := &cobra.Command{
		Use:   "set",
		Short: "Set the metadata limit of an endpoint; without --uncompressed nor --header, remove it",
		Example: `  # Reject metadata payloads over 1 MiB uncompressed with HTTP 413
  fakeintakectl --url http://localhost:80 metadata-limit set \
      --endpoint /api/v1/metadata --uncompressed 1048576 --mode enforce

  # Remove the limit
  fakeintakectl --url http://localhost:80 metadata-limit set --endpoint /api/v1/metadata`,
		RunE: func(_ *cobra.Command, _ []string) error {
			return (*cl).ConfigureMetadataLimit(limit)
		},
	}
	cmd.Flags().StringVar(&limit.Endpoint, "endpoint", "", "endpoint path (e.g. /api/v1/metadata)")
	cmd.Flags().IntVar(&limit.Uncompressed, "uncompressed", 0, "limit of the decompressed body, in bytes")
	cmd.Flags().IntVar(&limit.Compressed, "compressed", 0, "limit of the body as sent, in bytes")
	cmd.Flags().StringVar(&limit.Mode, "mode", api.MetadataLimitModeReport, "enforce or report")
	cmd.Flags().StringVar(&limit.Header, "header", "", "header value sent verbatim in place of the one built from the flags")
	_ = cmd.MarkFlagRequired("endpoint")
	return cmd
}

func newMetadataLimitStatsCommand(cl **client.Client) *cobra.Command {
	var endpoint string
	cmd := &cobra.Command{
		Use:   "stats",
		Short: "Print the stats of the metadata limit of an endpoint",
		RunE: func(_ *cobra.Command, _ []string) error {
			stats, err := (*cl).GetMetadataLimitStats(endpoint)
			if err != nil {
				return err
			}
			output, err := json.MarshalIndent(stats, "", "  ")
			if err != nil {
				return err
			}
			fmt.Println(string(output))
			return nil
		},
	}
	cmd.Flags().StringVar(&endpoint, "endpoint", "", "endpoint path (e.g. /api/v1/metadata)")
	_ = cmd.MarkFlagRequired("endpoint")
	return cmd
}
