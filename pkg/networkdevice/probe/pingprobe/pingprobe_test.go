// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package pingprobe

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/networkdevice/pinger"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/probe/failure"
)

func testOptions() Options {
	return Options{Count: 1, Interval: 10 * time.Millisecond, Timeout: 100 * time.Millisecond}
}

func TestRunReportsAnUnresolvableHostAsAReading(t *testing.T) {
	r := Run(context.Background(), "ndm-probe-test.invalid", testOptions())

	require.NotNil(t, r)
	assert.False(t, r.Success)
	assert.NotEmpty(t, r.FailureReason)
	assert.Contains(t, r.Error, "ndm-probe-test.invalid")
	assert.Zero(t, r.RTT)
}

func TestRunNeverReportsSuccessWithoutAnAnswer(t *testing.T) {
	r := Run(context.Background(), "ndm-probe-test.invalid", testOptions())

	require.NotNil(t, r)
	assert.NotEqual(t, failure.None, r.FailureReason)
}

func TestFingerprintIsStableAndSensitiveToEveryOption(t *testing.T) {
	base := testOptions()
	assert.Equal(t, base.Fingerprint(), testOptions().Fingerprint())

	for name, opts := range map[string]Options{
		"count":    {Count: 2, Interval: base.Interval, Timeout: base.Timeout},
		"interval": {Count: base.Count, Interval: time.Second, Timeout: base.Timeout},
		"timeout":  {Count: base.Count, Interval: base.Interval, Timeout: time.Second},
		"raw":      {Count: base.Count, Interval: base.Interval, Timeout: base.Timeout, UseRawSocket: true},
	} {
		t.Run(name, func(t *testing.T) {
			assert.NotEqual(t, base.Fingerprint(), opts.Fingerprint())
		})
	}
}

func TestFingerprintIsPrefixedWithTheProbeKind(t *testing.T) {
	assert.True(t, strings.HasPrefix(testOptions().Fingerprint(), "ping:"))
}

func TestDefaultRawSocketFollowsTheOS(t *testing.T) {
	assert.True(t, DefaultRawSocket("windows"), "windows has no unprivileged pinger")
	assert.False(t, DefaultRawSocket("darwin"), "macOS has no raw pinger")
	assert.False(t, DefaultRawSocket("linux"))
}

func TestResolveRawSocketHonorsTheOverrideOnlyOnLinux(t *testing.T) {
	raw, udp := true, false

	assert.True(t, ResolveRawSocket("linux", &raw))
	assert.False(t, ResolveRawSocket("linux", &udp))
	assert.False(t, ResolveRawSocket("linux", nil))
	assert.True(t, ResolveRawSocket("windows", &udp))
	assert.False(t, ResolveRawSocket("darwin", &raw))
}

// waitingPinger answers only when its context is done.
type waitingPinger struct{}

func (waitingPinger) Ping(ctx context.Context, _ string) (*pinger.Result, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func withWaitingPinger(t *testing.T) {
	previous := newPinger
	newPinger = func(pinger.Config) (pinger.Pinger, error) { return waitingPinger{}, nil }
	t.Cleanup(func() { newPinger = previous })
}

func TestRunReportsACancelledPingAsUnknownNotUnreachable(t *testing.T) {
	withWaitingPinger(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)

	r := Run(ctx, "192.0.2.1", Options{Count: 1, Timeout: time.Minute})

	assert.False(t, r.Success)
	assert.Equal(t, failure.Unknown, r.FailureReason)
}

func TestRunReportsAPingPastItsDeadlineAsATimeout(t *testing.T) {
	withWaitingPinger(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	r := Run(ctx, "192.0.2.1", Options{Count: 1, Timeout: time.Minute})

	assert.False(t, r.Success)
	assert.Equal(t, failure.Timeout, r.FailureReason)
}
