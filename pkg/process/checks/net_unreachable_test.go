// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package checks

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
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

// dialErr is what getNetworkID returns when the system-probe socket is missing: a dial
// *net.OpError wrapped by the HTTP client and the network ID helpers.
func dialErr() error {
	opErr := &net.OpError{Op: "dial", Net: "unix", Err: errors.New("connect: no such file or directory")}
	urlErr := &url.Error{Op: "Get", URL: "http://sysprobe/network_tracer/network_id", Err: opErr}
	return fmt.Errorf("failed to get network ID from system-probe: %w", fmt.Errorf("failed to execute request: %w", urlErr))
}

func TestNetworkIDRetryOnlyForUnreachableSystemProbe(t *testing.T) {
	// Default path on a non-cloud host: metadata and system-probe both answered "no ID".
	assert.False(t, isSystemProbeUnreachable(errors.New("could not detect network ID")))
	assert.False(t, isSystemProbeUnreachable(fmt.Errorf("network ID request failed: status code: %d", 500)))
	// system-probe not up yet.
	assert.True(t, isSystemProbeUnreachable(dialErr()))
}

func stubGetNetworkID(t *testing.T, results ...error) *int {
	calls := 0
	orig := getNetworkIDFunc
	t.Cleanup(func() { getNetworkIDFunc = orig })
	getNetworkIDFunc = func(*http.Client) (string, error) {
		err := results[min(calls, len(results)-1)]
		calls++
		if err != nil {
			return "", err
		}
		return "vpc-1", nil
	}
	return &calls
}

func TestRefreshNetworkIDIsBounded(t *testing.T) {
	now := time.Now()

	t.Run("final is never fetched again", func(t *testing.T) {
		calls := stubGetNetworkID(t, nil)
		c := &ConnectionsCheck{networkIDFinal: true}
		c.refreshNetworkID(now.Add(24 * time.Hour))
		assert.Zero(t, *calls)
	})

	t.Run("not before the retry time", func(t *testing.T) {
		calls := stubGetNetworkID(t, nil)
		c := &ConnectionsCheck{networkIDRetryAfter: now.Add(time.Minute)}
		c.refreshNetworkID(now)
		assert.Zero(t, *calls)
	})

	t.Run("unreachable system-probe: doubling delay, capped retries", func(t *testing.T) {
		calls := stubGetNetworkID(t, dialErr())
		c := &ConnectionsCheck{networkIDRetryAfter: now}
		at := now
		for i := 1; i <= maxNetworkIDRetries; i++ {
			c.refreshNetworkID(at)
			assert.Equal(t, i, *calls)
			assert.Equal(t, at.Add(networkIDRetryInterval<<i), c.networkIDRetryAfter)
			at = c.networkIDRetryAfter
		}
		assert.True(t, c.networkIDFinal, "stops after maxNetworkIDRetries")
		c.refreshNetworkID(at.Add(24 * time.Hour))
		assert.Equal(t, maxNetworkIDRetries, *calls)
	})

	t.Run("other failure stops at once", func(t *testing.T) {
		calls := stubGetNetworkID(t, errors.New("could not detect network ID"))
		c := &ConnectionsCheck{networkIDRetryAfter: now}
		c.refreshNetworkID(now)
		assert.Equal(t, 1, *calls)
		assert.True(t, c.networkIDFinal)
	})

	t.Run("found once system-probe is back", func(t *testing.T) {
		calls := stubGetNetworkID(t, dialErr(), nil)
		c := &ConnectionsCheck{networkIDRetryAfter: now}
		c.refreshNetworkID(now)
		c.refreshNetworkID(c.networkIDRetryAfter)
		assert.Equal(t, 2, *calls)
		assert.Equal(t, "vpc-1", c.networkID)
		assert.True(t, c.networkIDFinal)
	})
}
