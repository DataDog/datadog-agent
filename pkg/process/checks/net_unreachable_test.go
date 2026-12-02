// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package checks

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
)

func TestConnectionsCheckSkipsQuietlyWhenSystemProbeIsDown(t *testing.T) {
	c := &ConnectionsCheck{
		sysprobeClient: sysprobeclient.Get(filepath.Join(t.TempDir(), "sysprobe.sock")),
	}
	result, err := c.Run(func() int32 { return 0 }, nil)
	require.NoError(t, err, "a missing system-probe socket must not surface as a check error")
	assert.Nil(t, result)
}

func TestRefreshNetworkIDIsBounded(t *testing.T) {
	now := time.Now()

	// Known (or unsupported) network ID: never fetched again.
	c := &ConnectionsCheck{networkID: "vpc-1", networkIDFinal: true}
	c.refreshNetworkID(now.Add(time.Hour))
	assert.Equal(t, "vpc-1", c.networkID)

	// Missing: not fetched before the retry time, and the retry time is left untouched.
	retryAfter := now.Add(networkIDRetryInterval)
	c = &ConnectionsCheck{networkIDRetryAfter: retryAfter}
	c.refreshNetworkID(now)
	assert.Equal(t, retryAfter, c.networkIDRetryAfter)
	assert.Empty(t, c.networkID)
}
