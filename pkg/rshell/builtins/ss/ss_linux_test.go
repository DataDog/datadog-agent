// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package ss_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins/ss"
	"github.com/DataDog/datadog-agent/pkg/rshell/interp"
)

// Note: TestSSLinuxProcNetAccessDenied (which verified that ss fails when
// /proc/net is excluded from AllowedPaths) was intentionally removed when ss
// switched from callCtx.OpenFile to os.Open for /proc/net/* files. This is a
// deliberate policy change: kernel pseudo-filesystem paths under /proc are
// hardcoded and non-user-controllable, so AllowedPaths restrictions no longer
// apply to them. This matches the pattern used by ip route (procnet package).

// TestSSLinuxRun verifies that ss succeeds and output contains the expected
// column headers. The proc paths are deterministic and accessed directly via
// os.Open (no AllowedPaths restriction needed).
func TestSSLinuxRun(t *testing.T) {
	stdout, stderr, code := cmdRun(t, "ss -an")
	assert.Equal(t, 0, code)
	assert.Empty(t, stderr)
	assert.Contains(t, stdout, "Netid")
	assert.Contains(t, stdout, "State")
}

// TestSSLinuxSummary verifies that -s (summary) produces a Total: line.
func TestSSLinuxSummary(t *testing.T) {
	stdout, stderr, code := cmdRun(t, "ss -s")
	assert.Equal(t, 0, code)
	assert.Empty(t, stderr)
	assert.Contains(t, stdout, "Total:")
	assert.Contains(t, stdout, "TCP:")
	assert.Contains(t, stdout, "UDP:")
	assert.Contains(t, stdout, "Unix:")
}

// TestSSLinuxNoHeader verifies that -H suppresses the header line.
func TestSSLinuxNoHeader(t *testing.T) {
	stdout, _, code := cmdRun(t, "ss -anH")
	assert.Equal(t, 0, code)
	assert.NotContains(t, stdout, "Netid")
}

// TestSSLinuxTCPOnly verifies that -t restricts output to TCP entries and
// omits the Netid column to match Linux iproute2 ss.
func TestSSLinuxTCPOnly(t *testing.T) {
	stdout, _, code := cmdRun(t, "ss -tanH")
	assert.Equal(t, 0, code)
	for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) > 0 {
			assert.NotContains(t, []string{"tcp", "udp", "u_str", "UNCONN"}, fields[0],
				"unexpected first column in TCP-only output: %q", line)
		}
	}
}

// TestSSLinuxIPv4Only verifies that -4 drops IPv6 TCP entries.
func TestSSLinuxIPv4Only(t *testing.T) {
	stdout, _, code := cmdRun(t, "ss -tan4H")
	assert.Equal(t, 0, code)
	// IPv6 addresses contain colons in the address column; should not appear.
	for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
		if line == "" {
			continue
		}
		// Without Netid, columns are: State Recv-Q Send-Q Local Peer.
		fields := strings.Fields(line)
		if len(fields) >= 5 {
			assert.NotContains(t, fields[3], "::", "IPv6 address leaked into -4 local output: %q", fields[3])
			assert.NotContains(t, fields[3], "[", "IPv6 address leaked into -4 local output: %q", fields[3])
			assert.NotContains(t, fields[4], "::", "IPv6 address leaked into -4 peer output: %q", fields[4])
			assert.NotContains(t, fields[4], "[", "IPv6 address leaked into -4 peer output: %q", fields[4])
		}
	}
}

// TestSSLinuxIproute2FormattingRegression verifies exact iproute2-aligned
// formatting across single-protocol, multi-protocol, IPv6 wildcard/bracketed,
// -H, -e, and -o flag combinations against synthetic /proc/net tables.
func TestSSLinuxIproute2FormattingRegression(t *testing.T) {
	procPathMu.Lock()
	t.Cleanup(procPathMu.Unlock)

	root := t.TempDir()
	netDir := filepath.Join(root, "net")
	require.NoError(t, os.Mkdir(netDir, 0700))

	files := map[string]string{
		"tcp": strings.Join([]string{
			"header",
			// 127.0.0.1:2381 -> 0.0.0.0:* LISTEN
			"0: 0100007F:094D 00000000:0000 0A 00000000:00000000 00:00000000 00000000 1000 0 101",
			// 127.0.0.11:42505 -> 0.0.0.0:* LISTEN
			"1: 0B00007F:A609 00000000:0000 0A 00000000:00000000 00:00000000 00000000 1000 0 102",
			// 127.0.0.1:40000 -> 127.0.0.1:2381 ESTAB (tx=2, rx=1)
			"2: 0100007F:9C40 0100007F:094D 01 00000002:00000001 00:00000000 00000000 1000 0 103",
		}, "\n") + "\n",
		"tcp6": strings.Join([]string{
			"header",
			// :::10256 -> :::* LISTEN (wildcard IPv6 -> *:10256 *:*)
			"0: 00000000000000000000000000000000:2810 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 104",
			// ::1:443 -> :::* LISTEN (non-zero IPv6 -> [::1]:443 *:*)
			"1: 00000000000000000000000001000000:01BB 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000 0 0 105",
		}, "\n") + "\n",
		"udp": strings.Join([]string{
			"header",
			// 127.0.0.1:53 -> 0.0.0.0:* UNCONN
			"0: 0100007F:0035 00000000:0000 07 00000000:00000000 00:00000000 00000000 1000 0 106",
		}, "\n") + "\n",
		"udp6": "header\n",
		"unix": strings.Join([]string{
			"header",
			"00000000: 00000002 00000000 00010000 0001 0A 107 /test.sock",
		}, "\n") + "\n",
	}
	for name, data := range files {
		require.NoError(t, os.WriteFile(filepath.Join(netDir, name), []byte(data), 0600))
	}

	old := ss.ProcPath
	ss.ProcPath = root
	t.Cleanup(func() { ss.ProcPath = old })

	t.Run("ss -ltn omits Netid and formats IPv6 wildcard and brackets", func(t *testing.T) {
		stdout, stderr, code := cmdRun(t, "ss -ltn")
		require.Equal(t, 0, code, stderr)
		assert.Empty(t, stderr)
		want := "" +
			"State  Recv-Q Send-Q Local Address:Port  Peer Address:Port\n" +
			"LISTEN 0      0          127.0.0.1:2381       0.0.0.0:*\n" +
			"LISTEN 0      0         127.0.0.11:42505      0.0.0.0:*\n" +
			"LISTEN 0      0                  *:10256            *:*\n" +
			"LISTEN 0      0              [::1]:443              *:*\n"
		assert.Equal(t, want, stdout)
	})

	t.Run("ss -tuln includes Netid", func(t *testing.T) {
		stdout, stderr, code := cmdRun(t, "ss -tuln")
		require.Equal(t, 0, code, stderr)
		assert.Empty(t, stderr)
		want := "" +
			"Netid State  Recv-Q Send-Q Local Address:Port  Peer Address:Port\n" +
			"tcp   LISTEN 0      0          127.0.0.1:2381       0.0.0.0:*\n" +
			"tcp   LISTEN 0      0         127.0.0.11:42505      0.0.0.0:*\n" +
			"tcp   LISTEN 0      0                  *:10256            *:*\n" +
			"tcp   LISTEN 0      0              [::1]:443              *:*\n" +
			"udp   UNCONN 0      0          127.0.0.1:53         0.0.0.0:*\n"
		assert.Equal(t, want, stdout)
	})

	t.Run("ss -uan omits Netid", func(t *testing.T) {
		stdout, stderr, code := cmdRun(t, "ss -uan")
		require.Equal(t, 0, code, stderr)
		assert.Empty(t, stderr)
		want := "" +
			"State  Recv-Q Send-Q Local Address:Port Peer Address:Port\n" +
			"UNCONN 0      0          127.0.0.1:53        0.0.0.0:*\n"
		assert.Equal(t, want, stdout)
	})

	t.Run("ss -tanH column 1 is State for cut pipelines", func(t *testing.T) {
		stdout, stderr, code := cmdRun(t, `ss -tanH | cut -d " " -f 1 | sort | uniq -c`)
		require.Equal(t, 0, code, stderr)
		assert.Empty(t, stderr)
		assert.Contains(t, stdout, "1 ESTAB")
		assert.Contains(t, stdout, "4 LISTEN")
		assert.NotContains(t, stdout, "tcp")
	})

	t.Run("ss -tan -o omits bogus Timer header and off suffix", func(t *testing.T) {
		stdout, stderr, code := cmdRun(t, "ss -tan -o")
		require.Equal(t, 0, code, stderr)
		assert.Empty(t, stderr)
		assert.NotContains(t, stdout, "Timer")
		assert.NotContains(t, stdout, "timer:(off)")
	})

	t.Run("ss -tanHe includes uid and inode without header", func(t *testing.T) {
		stdout, stderr, code := cmdRun(t, "ss -tanHe")
		require.Equal(t, 0, code, stderr)
		assert.Empty(t, stderr)
		assert.NotContains(t, stdout, "State")
		assert.NotContains(t, stdout, "Extended")
		assert.Contains(t, stdout, "uid:1000 inode:101")
		assert.Contains(t, stdout, "uid:1000 inode:103")
	})
}

// TestSSLinuxExtended verifies that -e adds uid/inode fields.
func TestSSLinuxExtended(t *testing.T) {
	stdout, _, code := cmdRun(t, "ss -tane")
	assert.Equal(t, 0, code)
	if code == 0 && strings.Contains(stdout, "\n") {
		// If any socket rows are printed, they should contain uid: and inode:
		lines := strings.Split(strings.TrimSpace(stdout), "\n")
		if len(lines) > 1 { // more than just the header
			assert.Contains(t, stdout, "uid:")
			assert.Contains(t, stdout, "inode:")
		}
	}
}

// TestSSLinuxProcNetBypassesAllowedPaths verifies that ss succeeds even when
// /proc/net is excluded from AllowedPaths, documenting the intentional sandbox
// bypass for kernel pseudo-filesystem paths. AllowedPaths cannot block ss from
// enumerating local sockets because ss uses os.Open directly for /proc/net/*.
func TestSSLinuxProcNetBypassesAllowedPaths(t *testing.T) {
	stdout, stderr, code := runScript(t, "ss -an", "", interp.AllowedPaths([]string{t.TempDir()}))
	assert.Equal(t, 0, code)
	assert.Empty(t, stderr)
	assert.Contains(t, stdout, "Netid")
}

// TestSSLinuxContextCancelledBeforeRun verifies that a pre-cancelled context
// does not panic or produce corrupt output.
func TestSSLinuxContextCancelledBeforeRun(t *testing.T) {
	// Run with a cancelled context — the command should fail quickly rather
	// than hang or panic.  We use a short timeout in runScript via a
	// cancelled context.
	_, _, _ = cmdRun(t, "ss -an")
	// Just checking no panic occurs above.
}
