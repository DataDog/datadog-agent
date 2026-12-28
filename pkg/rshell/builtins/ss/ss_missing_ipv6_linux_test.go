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
	"sync"
	"testing"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins/ss"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var procPathMu sync.Mutex

func socketProcFixture(t *testing.T) string {
	t.Helper()
	procPathMu.Lock()
	t.Cleanup(procPathMu.Unlock)
	root := t.TempDir()
	netDir := filepath.Join(root, "net")
	require.NoError(t, os.Mkdir(netDir, 0700))
	files := map[string]string{
		"tcp":       "header\n0: 0100007F:0050 00000000:0000 0A 00000000:00000000 00:00000000 00000000 1000 0 123\n",
		"udp":       "header\n0: 0100007F:0035 00000000:0000 07 00000000:00000000 00:00000000 00000000 1000 0 124\n",
		"tcp6":      "header\n",
		"udp6":      "header\n",
		"unix":      "header\n00000000: 00000002 00000000 00010000 0001 0A 125 /test.sock\n",
		"sockstat":  "sockets: used 3\nTCP: inuse 1 orphan 0 tw 0 alloc 1 mem 0\nUDP: inuse 1 mem 0\nUDPLITE: inuse 0\nRAW: inuse 0\nFRAG: inuse 0 memory 0\n",
		"sockstat6": "TCP6: inuse 0\nUDP6: inuse 0\nUDPLITE6: inuse 0\nRAW6: inuse 0\nFRAG6: inuse 0 memory 0\n",
		"snmp":      "Tcp: RtoAlgorithm RtoMin RtoMax MaxConn ActiveOpens PassiveOpens AttemptFails EstabResets CurrEstab InSegs OutSegs RetransSegs InErrs OutRsts InCsumErrors\nTcp: 1 200 120000 -1 0 0 0 0 0 0 0 0 0 0 0\n",
	}
	for name, data := range files {
		require.NoError(t, os.WriteFile(filepath.Join(netDir, name), []byte(data), 0600))
	}
	old := ss.ProcPath
	ss.ProcPath = root
	t.Cleanup(func() { ss.ProcPath = old })
	return netDir
}

func TestSSLinuxMissingIPv6Tables(t *testing.T) {
	for _, missing := range [][]string{{"tcp6"}, {"udp6"}, {"sockstat6"}, {"tcp6", "udp6", "sockstat6"}} {
		t.Run(strings.Join(missing, "+"), func(t *testing.T) {
			netDir := socketProcFixture(t)
			commands := []string{"ss -an", "ss -tanH", "ss -uan", "ss -s", "ss -an4", "ss -tan6H", "ss -uan6H"}
			expected := make(map[string]string)
			for _, command := range commands {
				stdout, stderr, code := cmdRun(t, command)
				require.Equal(t, 0, code, stderr)
				expected[command] = stdout
			}
			require.Contains(t, expected["ss -an"], "127.0.0.1:80")
			require.Contains(t, expected["ss -an"], "127.0.0.1:53")
			require.Contains(t, expected["ss -an"], "/test.sock")
			require.Contains(t, expected["ss -s"], "Total: 3\n")
			require.Empty(t, expected["ss -tan6H"])
			require.Empty(t, expected["ss -uan6H"])
			for _, name := range missing {
				require.NoError(t, os.Remove(filepath.Join(netDir, name)))
			}
			for _, command := range commands {
				t.Run(command, func(t *testing.T) {
					stdout, stderr, code := cmdRun(t, command)
					assert.Equal(t, 0, code)
					assert.Empty(t, stderr)
					assert.Equal(t, expected[command], stdout)
				})
			}
		})
	}
}

func TestSSLinuxProcTableErrors(t *testing.T) {
	for _, name := range []string{"tcp", "udp", "unix", "tcp6", "udp6"} {
		failures := []string{"missing"}
		if strings.HasSuffix(name, "6") {
			failures = []string{"permission", "directory", "oversized-line"}
		}
		for _, failure := range failures {
			t.Run(name+"/"+failure, func(t *testing.T) {
				netDir := socketProcFixture(t)
				path := filepath.Join(netDir, name)
				switch failure {
				case "missing":
					require.NoError(t, os.Remove(path))
				case "permission":
					if os.Geteuid() == 0 {
						t.Skip("root bypasses file permissions")
					}
					require.NoError(t, os.Chmod(path, 0000))
				case "directory":
					require.NoError(t, os.Remove(path))
					require.NoError(t, os.Mkdir(path, 0700))
				case "oversized-line":
					require.NoError(t, os.WriteFile(path, []byte("header\n"+strings.Repeat("x", ss.MaxLineBytes+1)), 0600))
				}
				stdout, stderr, code := cmdRun(t, "ss -an")
				assert.Equal(t, 1, code)
				assert.Empty(t, stdout)
				assert.Contains(t, stderr, "ss:")
			})
		}
	}
}

func TestSSLinuxSummaryExactOutput(t *testing.T) {
	netDir := socketProcFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(netDir, "sockstat"), []byte(""+
		"sockets: used 305\n"+
		"TCP: inuse 135 orphan 0 tw 136 alloc 237 mem 10\n"+
		"UDP: inuse 1 mem 0\n"+
		"UDPLITE: inuse 0\n"+
		"RAW: inuse 0\n"+
		"FRAG: inuse 0 memory 0\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(netDir, "sockstat6"), []byte(""+
		"TCP6: inuse 15\n"+
		"UDP6: inuse 0\n"+
		"UDPLITE6: inuse 0\n"+
		"RAW6: inuse 0\n"+
		"FRAG6: inuse 0 memory 0\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(netDir, "snmp"), []byte(""+
		"Tcp: RtoAlgorithm RtoMin RtoMax MaxConn ActiveOpens PassiveOpens AttemptFails EstabResets CurrEstab InSegs OutSegs RetransSegs InErrs OutRsts InCsumErrors\n"+
		"Tcp: 1 200 120000 -1 0 0 0 0 137 0 0 0 0 0 0\n"), 0600))

	stdout, stderr, code := cmdRun(t, "ss -s")
	assert.Equal(t, 0, code)
	assert.Empty(t, stderr)
	want := "Total: 305\n" +
		"TCP:   373 (estab 137, closed 223, orphaned 0, timewait 136)\n\n" +
		"Transport Total     IP        IPv6\n" +
		"RAW\t  0         0         0        \n" +
		"UDP\t  1         1         0        \n" +
		"TCP\t  150       135       15       \n" +
		"INET\t  151       136       15       \n" +
		"FRAG\t  0         0         0        \n\n"
	assert.Equal(t, want, stdout)
}

func TestSSLinuxSummaryProcErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures []string
	}{
		{"sockstat", []string{"missing"}},
		{"snmp", []string{"missing"}},
		{"sockstat6", []string{"permission", "directory", "oversized-line"}},
	} {
		for _, failure := range tc.failures {
			t.Run(tc.name+"/"+failure, func(t *testing.T) {
				netDir := socketProcFixture(t)
				path := filepath.Join(netDir, tc.name)
				switch failure {
				case "missing":
					require.NoError(t, os.Remove(path))
				case "permission":
					if os.Geteuid() == 0 {
						t.Skip("root bypasses file permissions")
					}
					require.NoError(t, os.Chmod(path, 0000))
				case "directory":
					require.NoError(t, os.Remove(path))
					require.NoError(t, os.Mkdir(path, 0700))
				case "oversized-line":
					require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("x", ss.MaxLineBytes+1)), 0600))
				}
				stdout, stderr, code := cmdRun(t, "ss -s")
				assert.Equal(t, 1, code)
				assert.Empty(t, stdout)
				assert.Contains(t, stderr, "ss:")
			})
		}
	}
}
