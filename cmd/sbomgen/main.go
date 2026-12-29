// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && trivy && containerd && docker && crio

// Package main holds sbomgen code
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	stdslog "log/slog"
	"os"
	"runtime/pprof"
	"strings"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/log/slog"
	"github.com/DataDog/datadog-agent/pkg/util/log/slog/formatters"
	"github.com/DataDog/datadog-agent/pkg/util/log/slog/handlers"
	xos "github.com/aquasecurity/trivy/pkg/x/os"
	"github.com/spf13/cobra"
)

func main() {
	var fast bool
	var analyzers []string
	var usageIndex bool

	var cpuprofile string
	var logLevel string
	var closers []io.Closer

	var rootCmd = &cobra.Command{
		Use:   "sbomgen",
		Short: "A generator for SBOMs",
	}
	rootCmd.PersistentFlags().BoolVar(&fast, "fast", false, "use fast mode")
	rootCmd.PersistentFlags().StringSliceVar(&analyzers, "analyzers", nil, "analyzers to use")
	rootCmd.PersistentFlags().StringVar(&cpuprofile, "cpuprofile", "", "write cpu profile to file")
	rootCmd.PersistentFlags().BoolVar(&usageIndex, "usage-index", false, "build the usage index of the SBOM and print its size on stderr")
	rootCmd.PersistentFlags().StringVar(&logLevel, "log-level", "info", "print the log messages of the scan at this level and above on stderr")
	rootCmd.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		// Cobra checks the command line before it runs this hook, so only
		// the errors it finds there print the usage.
		cmd.SilenceUsage = true
		if err := setupLogger(logLevel); err != nil {
			return err
		}
		if cpuprofile != "" {
			f, err := os.Create(cpuprofile)
			if err != nil {
				return fmt.Errorf("error creating CPU profile: %w", err)
			}
			closers = append(closers, f)
			if err := pprof.StartCPUProfile(f); err != nil {
				return fmt.Errorf("error starting CPU profile: %w", err)
			}
		}
		return nil
	}
	var fsCmd = &cobra.Command{
		Use:  "fs",
		Args: cobra.MinimumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			path := args[0]
			return runScanFS(path, analyzers, fast, usageIndex)
		},
	}
	rootCmd.AddCommand(fsCmd)

	var dockerStrategy string
	var dockerCmd = &cobra.Command{
		Use:  "docker",
		Args: cobra.MinimumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			metaPath := args[0]
			imageMeta, err := unmarshalImageMetadata(metaPath)
			if err != nil {
				return err
			}
			return runScanDocker(imageMeta, analyzers, fast, dockerStrategy, usageIndex)
		},
	}
	dockerCmd.Flags().StringVar(&dockerStrategy, "strategy", "image", "strategy to use (overlayfs or image)")
	rootCmd.AddCommand(dockerCmd)

	var containerdStrategy string
	var containerdCmd = &cobra.Command{
		Use:  "containerd",
		Args: cobra.MinimumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			metaPath := args[0]
			imageMeta, err := unmarshalImageMetadata(metaPath)
			if err != nil {
				return err
			}
			return runScanContainerd(imageMeta, analyzers, fast, containerdStrategy, usageIndex)
		},
	}
	containerdCmd.Flags().StringVar(&containerdStrategy, "strategy", "image", "strategy to use (overlayfs or image)")
	rootCmd.AddCommand(containerdCmd)

	var crioCmd = &cobra.Command{
		Use:  "crio",
		Args: cobra.MinimumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			metaPath := args[0]
			imageMeta, err := unmarshalImageMetadata(metaPath)
			if err != nil {
				return err
			}
			return runScanCrio(imageMeta, analyzers, fast, usageIndex)
		},
	}
	rootCmd.AddCommand(crioCmd)

	err := rootCmd.Execute()
	// Cobra skips the post-run hooks after an error, so the profile
	// stops here.
	pprof.StopCPUProfile()
	for _, c := range closers {
		if cerr := c.Close(); cerr != nil {
			fmt.Fprintln(os.Stderr, "Error: error closing:", cerr)
			err = errors.Join(err, cerr)
		}
	}
	// Trivy writes the temporary files of the scan to a directory of the
	// process and leaves its removal to the caller.
	if cerr := xos.Cleanup(); cerr != nil {
		fmt.Fprintln(os.Stderr, "Error: error removing the temporary files:", cerr)
		err = errors.Join(err, cerr)
	}
	if err != nil {
		os.Exit(1)
	}
}

// setupLogger sets up the logger to print the log messages of the scan at
// level and above on stderr, apart from the SBOM on stdout.
func setupLogger(level string) error {
	if _, err := log.ValidateLogLevel(level); err != nil {
		return err
	}
	handler := handlers.NewFormat(func(_ context.Context, r stdslog.Record) string {
		return formatters.UppercaseLevel(r.Level) + " " + r.Message + "\n"
	}, os.Stderr)
	log.SetupLogger(slog.NewWrapper(handler), level)
	return nil
}

func unmarshalImageMetadata(metaPath string) (*workloadmeta.ContainerImageMetadata, error) {
	if metaPath == "" {
		return nil, errors.New("path/image meta is required")
	}

	var metaContent []byte
	if after, ok := strings.CutPrefix(metaPath, "@"); ok {
		content, err := os.ReadFile(after)
		if err != nil {
			return nil, fmt.Errorf("error reading image metadata: %w", err)
		}
		metaContent = content
	} else {
		metaContent = []byte(metaPath)
	}

	var imageMeta workloadmeta.ContainerImageMetadata
	if err := json.Unmarshal(metaContent, &imageMeta); err != nil {
		return nil, fmt.Errorf("error unmarshalling image metadata: %w", err)
	}

	return &imageMeta, nil
}
