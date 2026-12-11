// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package checks

import (
	"testing"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/pkg/process/procutil"
)

func TestFormatCommand(t *testing.T) {
	process := &procutil.Process{
		Pid:     11,
		Ppid:    1,
		Cmdline: []string{"git", "clone", "google.com"},
		Cwd:     "/home/dog",
		Exe:     "git",
	}
	expected := &model.Command{
		Args: []string{"git", "clone", "google.com"},
		Cwd:  "/home/dog",
		Ppid: 1,
		Exe:  "git",
	}
	assert.Equal(t, expected, FormatCommand(process))
}
