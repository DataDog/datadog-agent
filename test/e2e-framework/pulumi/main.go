// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/DataDog/datadog-agent/test/e2e-framework/pulumi/home"
)

func main() {
	err := run(os.Args[1:])
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		os.Exit(exitErr.ExitCode())
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", filepath.Base(os.Args[0]), err)
		os.Exit(1)
	}
}

func run(args []string) error {
	pulumiHome, err := home.Prepare()
	if err != nil {
		return err
	}
	if project, ok := os.LookupEnv("E2E_PULUMI_PROJECT"); ok {
		args = append([]string{"--cwd", filepath.Join(pulumiHome, project)}, args...)
	}
	cmd := exec.Command(filepath.Join(pulumiHome, "bin", "pulumi"), args...)
	cmd.Dir = os.Getenv("BUILD_WORKING_DIRECTORY")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
