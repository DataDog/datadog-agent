// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build aix

package packages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseSRCStatus(t *testing.T) {
	active := "Subsystem         Group            PID          Status\n datadog-agent     datadog-agent    21168574     active\n"
	state, err := parseSRCStatus(active, "datadog-agent")
	require.NoError(t, err)
	assert.Equal(t, "active", state)

	inoperative := "Subsystem         Group            PID     Status\n datadog-agent                            inoperative\n"
	state, err = parseSRCStatus(inoperative, "datadog-agent")
	require.NoError(t, err)
	assert.Equal(t, "inoperative", state)

	// Another subsystem's line must not be matched.
	state, err = parseSRCStatus(active, "datadog-trace-agent")
	require.Error(t, err)
	assert.Empty(t, state)
}
