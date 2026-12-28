// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// White-box tests for unexported helpers in the ping package.
package ping

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"syscall"
	"testing"
	"time"

	probing "github.com/prometheus-community/pro-bing"
	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins"
)

func TestIsPermissionErrEPROTONOSUPPORT(t *testing.T) {
	assert.True(t, isPermissionErr(syscall.EPROTONOSUPPORT))
}

// ============================================================================
// isPermissionErr
// ============================================================================

func TestIsPermissionErrNil(t *testing.T) {
	assert.False(t, isPermissionErr(nil))
}

func TestIsPermissionErrEPERM(t *testing.T) {
	assert.True(t, isPermissionErr(syscall.EPERM))
}

func TestIsPermissionErrEACCES(t *testing.T) {
	assert.True(t, isPermissionErr(syscall.EACCES))
}

func TestIsPermissionErrWrappedEPERM(t *testing.T) {
	// net.OpError wrapping an os.SyscallError wrapping EPERM.
	inner := &net.OpError{
		Op:  "socket",
		Err: fmt.Errorf("wrapped: %w", syscall.EPERM),
	}
	assert.True(t, isPermissionErr(inner))
}

func TestIsPermissionErrWrappedEACCES(t *testing.T) {
	inner := &net.OpError{
		Op:  "socket",
		Err: fmt.Errorf("wrapped: %w", syscall.EACCES),
	}
	assert.True(t, isPermissionErr(inner))
}

func TestIsPermissionErrStringFallback(t *testing.T) {
	assert.True(t, isPermissionErr(errors.New("operation not permitted")))
	assert.True(t, isPermissionErr(errors.New("OPERATION NOT PERMITTED"))) // case-insensitive
	assert.True(t, isPermissionErr(errors.New("access is denied")))
	assert.True(t, isPermissionErr(errors.New("permission denied")))
	// Linux: EPROTONOSUPPORT wrapped as string (e.g. "listen udp4: socket: protocol not supported")
	assert.True(t, isPermissionErr(errors.New("protocol not supported")))
	// Windows WSAEPROTONOSUPPORT (10043): returned by pro-bing when unprivileged
	// raw socket creation fails; privileged retry should be attempted.
	assert.True(t, isPermissionErr(errors.New("The requested protocol has not been configured into the system, or no implementation for it exists."))) //nolint:revive // Exact Windows error text.
}

func TestIsPermissionErrUnrelated(t *testing.T) {
	assert.False(t, isPermissionErr(errors.New("connection refused")))
	assert.False(t, isPermissionErr(errors.New("no such host")))
	assert.False(t, isPermissionErr(errors.New("i/o timeout")))
}

// ============================================================================
// parsePingDuration
// ============================================================================

func TestParsePingDurationGoDuration(t *testing.T) {
	d, err := parsePingDuration("1s")
	assert.NoError(t, err)
	assert.Equal(t, time.Second, d)

	d, err = parsePingDuration("500ms")
	assert.NoError(t, err)
	assert.Equal(t, 500*time.Millisecond, d)

	d, err = parsePingDuration("1m30s")
	assert.NoError(t, err)
	assert.Equal(t, 90*time.Second, d)
}

func TestParsePingDurationIntegerSeconds(t *testing.T) {
	d, err := parsePingDuration("1")
	assert.NoError(t, err)
	assert.Equal(t, time.Second, d)

	d, err = parsePingDuration("30")
	assert.NoError(t, err)
	assert.Equal(t, 30*time.Second, d)
}

func TestParsePingDurationFloatSeconds(t *testing.T) {
	d, err := parsePingDuration("0.2")
	assert.NoError(t, err)
	assert.Equal(t, 200*time.Millisecond, d)

	d, err = parsePingDuration("1.5")
	assert.NoError(t, err)
	assert.Equal(t, 1500*time.Millisecond, d)
}

func TestParsePingDurationInvalid(t *testing.T) {
	_, err := parsePingDuration("abc")
	assert.Error(t, err)

	_, err = parsePingDuration("1x")
	assert.Error(t, err)
}

func TestParsePingDurationNegative(t *testing.T) {
	_, err := parsePingDuration("-1")
	assert.Error(t, err)
}

func TestParsePingDurationInfNaN(t *testing.T) {
	_, err := parsePingDuration("inf")
	assert.Error(t, err, "inf should be rejected")

	_, err = parsePingDuration("+Inf")
	assert.Error(t, err, "+Inf should be rejected")

	_, err = parsePingDuration("NaN")
	assert.Error(t, err, "NaN should be rejected")
}

func TestParsePingDurationNegativeGoLiteral(t *testing.T) {
	// Negative Go duration literals (e.g. "-1s") are explicitly rejected.
	// Providing a negative wait/interval is clearly invalid; an error is
	// more useful than silently clamping to the minimum.
	_, err := parsePingDuration("-1s")
	assert.Error(t, err, "negative Go literal should be rejected")

	_, err = parsePingDuration("-250ms")
	assert.Error(t, err, "negative Go millisecond literal should be rejected")
}

func TestParsePingDurationOverflow(t *testing.T) {
	// Very large finite float overflows time.Duration (int64 ns) to negative.
	// Must be caught before the conversion.
	_, err := parsePingDuration("1e20")
	assert.Error(t, err, "1e20 seconds should be rejected as overflow")
}

// ============================================================================
// clampInt / clampDuration
// ============================================================================

func TestClampIntAtMin(t *testing.T) {
	assert.Equal(t, 1, clampInt(-5, 1, 20))
	assert.Equal(t, 1, clampInt(0, 1, 20))
	assert.Equal(t, 1, clampInt(1, 1, 20))
}

func TestClampIntAtMax(t *testing.T) {
	assert.Equal(t, 20, clampInt(21, 1, 20))
	assert.Equal(t, 20, clampInt(1<<30, 1, 20))
}

func TestClampIntMiddle(t *testing.T) {
	assert.Equal(t, 10, clampInt(10, 1, 20))
}

func TestClampDurationAtMin(t *testing.T) {
	assert.Equal(t, minInterval, clampDuration(0, minInterval, 60e9))
	assert.Equal(t, minInterval, clampDuration(1, minInterval, 60e9))
	assert.Equal(t, minInterval, clampDuration(minInterval, minInterval, 60e9))
}

func TestClampDurationAtMax(t *testing.T) {
	assert.Equal(t, maxWait, clampDuration(maxWait+1, 0, maxWait))
}

// ============================================================================
// durToMS
// ============================================================================

func TestDurToMS(t *testing.T) {
	assert.InDelta(t, 1.0, durToMS(1e6), 1e-9)        // 1ms
	assert.InDelta(t, 17.045, durToMS(17045e3), 1e-6) // 17.045ms
	assert.Equal(t, 0.0, durToMS(0))
}

// ============================================================================
// printHeader
// ============================================================================

func TestPrintHeaderIPv4(t *testing.T) {
	var out bytes.Buffer
	callCtx := &builtins.CallContext{Stdout: &out}
	printHeader(callCtx, "127.0.0.1", &net.IPAddr{IP: net.ParseIP("127.0.0.1")}, 56)
	assert.Equal(t, "PING 127.0.0.1 (127.0.0.1) 56(84) bytes of data.\n", out.String())
}

func TestPrintHeaderIPv4Hostname(t *testing.T) {
	var out bytes.Buffer
	callCtx := &builtins.CallContext{Stdout: &out}
	printHeader(callCtx, "localhost", &net.IPAddr{IP: net.ParseIP("127.0.0.1")}, 56)
	assert.Equal(t, "PING localhost (127.0.0.1) 56(84) bytes of data.\n", out.String())
}

func TestPrintHeaderIPv6(t *testing.T) {
	var out bytes.Buffer
	callCtx := &builtins.CallContext{Stdout: &out}
	printHeader(callCtx, "::1", &net.IPAddr{IP: net.ParseIP("::1")}, 56)
	assert.Equal(t, "PING ::1 (::1) 56 data bytes\n", out.String())
}

// ============================================================================
// printStats
// ============================================================================

func TestPrintStatsSuccessIputilsFormat(t *testing.T) {
	var out bytes.Buffer
	callCtx := &builtins.CallContext{Stdout: &out}
	stats := &probing.Statistics{
		PacketsSent: 2,
		PacketsRecv: 2,
		PacketLoss:  0,
		MinRtt:      44 * time.Microsecond,
		AvgRtt:      45 * time.Microsecond,
		MaxRtt:      46 * time.Microsecond,
		StdDevRtt:   1 * time.Microsecond,
	}
	printStats(callCtx, "127.0.0.1", stats, 1062*time.Millisecond)
	want := "\n--- 127.0.0.1 ping statistics ---\n" +
		"2 packets transmitted, 2 received, 0% packet loss, time 1062ms\n" +
		"rtt min/avg/max/mdev = 0.044/0.045/0.046/0.001 ms\n"
	assert.Equal(t, want, out.String())
}

func TestPrintStatsFullPacketLossOmitsRTT(t *testing.T) {
	var out bytes.Buffer
	callCtx := &builtins.CallContext{Stdout: &out}
	stats := &probing.Statistics{
		PacketsSent: 2,
		PacketsRecv: 0,
		PacketLoss:  100,
	}
	printStats(callCtx, "192.0.2.1", stats, 2005*time.Millisecond)
	want := "\n--- 192.0.2.1 ping statistics ---\n" +
		"2 packets transmitted, 0 received, 100% packet loss, time 2005ms\n"
	assert.Equal(t, want, out.String())
}

func TestPrintStatsFractionalPacketLoss(t *testing.T) {
	var out bytes.Buffer
	callCtx := &builtins.CallContext{Stdout: &out}
	stats := &probing.Statistics{
		PacketsSent: 3,
		PacketsRecv: 2,
		PacketLoss:  float64(100) / 3,
		MinRtt:      1 * time.Millisecond,
		AvgRtt:      2 * time.Millisecond,
		MaxRtt:      3 * time.Millisecond,
		StdDevRtt:   1 * time.Millisecond,
	}
	printStats(callCtx, "example.test", stats, -5*time.Millisecond)
	assert.Contains(t, out.String(), "3 packets transmitted, 2 received, 33.3333% packet loss, time 0ms\n")
	assert.Contains(t, out.String(), "rtt min/avg/max/mdev = 1.000/2.000/3.000/1.000 ms\n")
}

// ============================================================================
// sendTimer
// ============================================================================

func TestSendTimerZeroProbes(t *testing.T) {
	now := time.Unix(1000, 0)
	st := &sendTimer{now: func() time.Time { return now }}
	assert.Equal(t, time.Duration(0), st.elapsed())
}

func TestSendTimerSingleProbeIgnoresWait(t *testing.T) {
	now := time.Unix(1000, 0)
	st := &sendTimer{now: func() time.Time { return now }}
	st.onSend(&probing.Packet{Seq: 0})
	// Simulate 5s -W wait after the only probe was sent.
	now = now.Add(5 * time.Second)
	assert.Equal(t, time.Duration(0), st.elapsed())
}

func TestSendTimerMultipleProbesStopsAtLastSend(t *testing.T) {
	now := time.Unix(1000, 0)
	st := &sendTimer{now: func() time.Time { return now }}
	for seq := range 4 {
		st.onSend(&probing.Packet{Seq: seq})
		now = now.Add(time.Second)
	}
	// Simulate extra RTT / -W wait after the 4th probe was sent.
	now = now.Add(5 * time.Second)
	assert.Equal(t, 3*time.Second, st.elapsed())
}

// ============================================================================
// formatDNSError
// ============================================================================

func TestFormatDNSError(t *testing.T) {
	tests := []struct {
		name string
		host string
		err  error
		want string
	}{
		{
			name: "temporary server misbehaving",
			host: "kafka",
			err: &net.DNSError{
				Err:         "server misbehaving",
				Name:        "kafka",
				Server:      "172.18.0.1:53",
				IsTemporary: true,
			},
			want: "kafka: Temporary failure in name resolution",
		},
		{
			name: "timeout",
			host: "kafka",
			err: &net.DNSError{
				Err:       "i/o timeout",
				Name:      "kafka",
				Server:    "172.18.0.1:53",
				IsTimeout: true,
			},
			want: "kafka: Temporary failure in name resolution",
		},
		{
			name: "not found",
			host: "no-such-host.invalid",
			err: &net.DNSError{
				Err:        "no such host",
				Name:       "no-such-host.invalid",
				Server:     "127.0.0.53:53",
				IsNotFound: true,
			},
			want: "no-such-host.invalid: Name or service not known",
		},
		{
			name: "nameserver connection refused",
			host: "kafka",
			err: &net.DNSError{
				Err:    "read udp 127.0.0.1:12345->127.0.0.53:53: read: connection refused",
				Name:   "kafka",
				Server: "127.0.0.53:53",
			},
			want: "kafka: Temporary failure in name resolution",
		},
		{
			name: "cgo gai error without server",
			host: "kafka",
			err: &net.DNSError{
				Err:  "Non-recoverable failure in name resolution",
				Name: "kafka",
			},
			want: "kafka: Non-recoverable failure in name resolution",
		},
		{
			name: "context deadline exceeded",
			host: "kafka",
			err:  context.DeadlineExceeded,
			want: "kafka: Temporary failure in name resolution",
		},
		{
			name: "generic error fallback",
			host: "kafka",
			err:  errors.New("custom resolver error"),
			want: "kafka: custom resolver error",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, formatDNSError(tc.host, tc.err))
		})
	}
}
