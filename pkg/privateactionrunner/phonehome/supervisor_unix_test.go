// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test && !windows

package phonehome

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidSupervisorSocketUnix(t *testing.T) {
	require.True(t, validSupervisorSocket("/var/run/x.sock"))
	require.False(t, validSupervisorSocket("x.sock"))
}
