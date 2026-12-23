// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/msi"
)

// platformRootCommands contains Windows-only MSI maintenance commands.
func platformRootCommands() []*cobra.Command {
	var fips, confirm bool
	cmd := &cobra.Command{
		Use:     "clean-agent-registration",
		Short:   "Back up and remove orphaned Agent MSI registration (advanced recovery)",
		GroupID: "installer",
		Hidden:  true, // Destructive diagnostic entry point for disposable Windows E2E hosts only.
		Args:    cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if !confirm || os.Getenv("DD_TEST_MSI_REGISTRATION_RECOVERY") != "1" {
				return errors.New("test-only registry cleanup requires --confirm and DD_TEST_MSI_REGISTRATION_RECOVERY=1 on a disposable host")
			}
			result, err := msi.CleanAgentRegistration(context.Background(), fips)
			// Print backup locations even on partial failure so recovery remains possible.
			if encodeErr := json.NewEncoder(os.Stdout).Encode(result); encodeErr != nil {
				return fmt.Errorf("report MSI registration cleanup result: %w", encodeErr)
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&fips, "fips", false, "clean FIPS Agent registration instead of standard Agent")
	cmd.Flags().BoolVar(&confirm, "confirm", false, "confirm this destructive operation on an already snapshotted host")
	return []*cobra.Command{cmd}
}
