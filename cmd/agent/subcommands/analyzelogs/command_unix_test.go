// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build unix

package analyzelogs

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/cmd/agent/command"
)

// TestCoreConfigNamedPipeFails checks that a named pipe passed to --core-config is rejected instead of
// blocking the command: opening a pipe with no writer does not return.
func TestCoreConfigNamedPipeFails(t *testing.T) {
	logConfigPath, _ := writeCoreConfigTestFiles(t)
	pipe := filepath.Join(t.TempDir(), "pipe-datadog.yaml")
	require.NoError(t, unix.Mkfifo(pipe, 0o600))

	err := executeAnalyzeLogs(&command.GlobalParams{}, "--core-config", pipe, logConfigPath)
	require.ErrorContains(t, err, "not a regular file")
	require.ErrorContains(t, err, fmt.Sprintf("%q", pipe))
}
