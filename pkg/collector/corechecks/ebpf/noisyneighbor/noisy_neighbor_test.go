// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package noisyneighbor

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
)

// TestRunIgnoresSystemProbeNotStarted: while system-probe is not up yet (or restarting), the
// check client returns ErrNotStartedYet and the check must not report an error each run.
func TestRunIgnoresSystemProbeNotStarted(t *testing.T) {
	client := sysprobeclient.GetCheckClient(sysprobeclient.WithSocketPath(filepath.Join(t.TempDir(), "sysprobe.sock")))
	_, err := sysprobeclient.GetCheck[struct{}](client, "noisy_neighbor")
	require.ErrorIs(t, err, sysprobeclient.ErrNotStartedYet, "precondition: inside the startup grace period")

	check := &NoisyNeighborCheck{sysProbeClient: client}
	require.NoError(t, check.Run())
}
