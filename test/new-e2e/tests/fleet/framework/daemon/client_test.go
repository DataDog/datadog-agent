// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package daemon

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/nacl/box"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client"
)

const (
	linuxDaemon       = "sudo datadog-installer daemon"
	linuxPID          = "sudo systemctl show -p MainPID datadog-agent-installer.service | cut -d= -f2"
	linuxPIDExp       = "sudo systemctl show -p MainPID datadog-agent-installer-exp.service | cut -d= -f2"
	windowsDaemon     = `& "C:\Program Files\Datadog\Datadog Agent\bin\datadog-installer.exe" daemon`
	windowsPID        = `(Get-CimInstance Win32_Service -Filter "Name='Datadog Installer'").ProcessId`
	windowsStartTime  = "(Get-Process -Id 100).StartTime.ToFileTimeUtc()"
	linuxStatus       = "sudo datadog-installer status --json"
	linuxLegacyStatus = "sudo curl -s --unix-socket /opt/datadog-packages/run/installer.sock -H 'Content-Type: application/json' -H 'Accept: application/json' http://daemon/status"
)

type fakeResponse struct {
	output string
	err    error
}

func ok(output string) fakeResponse { return fakeResponse{output: output} }

func fail(message string) fakeResponse { return fakeResponse{err: errors.New(message)} }

// fakeHost answers each command with the next response queued for it, repeating the last one
// once the queue is drained. Commands without responses succeed with no output.
type fakeHost struct {
	responses map[string][]fakeResponse
	calls     []string
}

func (f *fakeHost) Execute(command string, _ ...client.ExecuteOption) (string, error) {
	f.calls = append(f.calls, command)
	queue := f.responses[command]
	if len(queue) == 0 {
		return "", nil
	}
	response := queue[0]
	if len(queue) > 1 {
		f.responses[command] = queue[1:]
	}
	return response.output, response.err
}

func (f *fakeHost) count(command string) int {
	n := 0
	for _, call := range f.calls {
		if call == command {
			n++
		}
	}
	return n
}

// synctestRun runs a subtest in a synctest bubble, so the client's retry backoffs advance a fake
// clock instead of sleeping.
func synctestRun(f func(t *testing.T)) func(t *testing.T) {
	return func(t *testing.T) { synctest.Test(t, f) }
}

func newTestClient(t *testing.T, family e2eos.Family, responses map[string][]fakeResponse) (*Client, *fakeHost) {
	host := &fakeHost{responses: responses}
	return &Client{
		t:        func() *testing.T { return t },
		host:     host,
		osFamily: family,
	}, host
}

func TestRestartTracker(t *testing.T) {
	before := DaemonProcess{PID: 100, StartTime: 1}
	for _, tc := range []struct {
		name      string
		stopped   bool
		current   DaemonProcess
		restarted bool
	}{
		{name: "same process", current: before, restarted: false},
		{name: "PID changed", current: DaemonProcess{PID: 200}, restarted: true},
		{name: "start time changed", current: DaemonProcess{PID: 100, StartTime: 2}, restarted: true},
		{name: "seen stopped then same PID", stopped: true, current: before, restarted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracker := restartTracker{before: before}
			if tc.stopped {
				tracker.observeStopped()
			}
			require.Equal(t, tc.restarted, tracker.restarted(tc.current))
		})
	}
}

func TestRestartWait(t *testing.T) {
	for _, tc := range []struct {
		name      string
		family    e2eos.Family
		responses map[string][]fakeResponse
		restarted bool
	}{
		{
			name:   "linux PID change",
			family: e2eos.LinuxFamily,
			responses: map[string][]fakeResponse{
				linuxPID:    {ok("100"), ok("100"), ok("200")},
				linuxPIDExp: {ok("0")},
			},
			restarted: true,
		},
		{
			name:   "linux experiment unit takes over",
			family: e2eos.LinuxFamily,
			responses: map[string][]fakeResponse{
				linuxPID:    {ok("100")},
				linuxPIDExp: {ok("0"), ok("0"), ok("300")},
			},
			restarted: true,
		},
		{
			name:   "linux seen stopped then same PID",
			family: e2eos.LinuxFamily,
			responses: map[string][]fakeResponse{
				linuxPID:    {ok("100"), ok("0"), ok("100")},
				linuxPIDExp: {ok("0")},
			},
			restarted: true,
		},
		{
			name:   "linux no change until timeout",
			family: e2eos.LinuxFamily,
			responses: map[string][]fakeResponse{
				linuxPID:    {ok("100")},
				linuxPIDExp: {ok("0")},
			},
			restarted: false,
		},
		{
			name:   "windows PID change",
			family: e2eos.WindowsFamily,
			responses: map[string][]fakeResponse{
				windowsPID:       {ok("100"), ok("100"), ok("200")},
				windowsStartTime: {ok("1")},
			},
			restarted: true,
		},
		{
			name:   "windows start time change with a reused PID",
			family: e2eos.WindowsFamily,
			responses: map[string][]fakeResponse{
				windowsPID:       {ok("100")},
				windowsStartTime: {ok("1"), ok("1"), ok("2")},
			},
			restarted: true,
		},
		{
			name:   "windows seen stopped then same process",
			family: e2eos.WindowsFamily,
			responses: map[string][]fakeResponse{
				windowsPID:       {ok("100"), ok(""), ok("100")},
				windowsStartTime: {ok("1")},
			},
			restarted: true,
		},
		{
			name:   "windows no change until timeout",
			family: e2eos.WindowsFamily,
			responses: map[string][]fakeResponse{
				windowsPID:       {ok("100")},
				windowsStartTime: {ok("1")},
			},
			restarted: false,
		},
	} {
		t.Run(tc.name, synctestRun(func(t *testing.T) {
			c, _ := newTestClient(t, tc.family, tc.responses)
			start := time.Now()
			_, err := c.StopExperiment("datadog-agent", WithRestartWait())
			if tc.restarted {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "error waiting for daemon to restart")
				require.GreaterOrEqual(t, time.Since(start), (restartTries-1)*restartInterval)
			}
		}))
	}
}

func TestRestartWaitIsOptIn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, host := newTestClient(t, e2eos.LinuxFamily, nil)
		_, err := c.StopExperiment("datadog-agent")
		require.NoError(t, err)
		require.Zero(t, host.count(linuxPID))
		require.Equal(t, 1, host.count(linuxDaemon+" stop-experiment 'datadog-agent'"))
	})
}

func TestRestartWaitSkippedWhenCommandFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stop := windowsDaemon + ` stop-experiment '"datadog-agent"'`
		c, host := newTestClient(t, e2eos.WindowsFamily, map[string][]fakeResponse{
			windowsPID:       {ok("100")},
			windowsStartTime: {ok("1")},
			stop:             {fail("boom")},
		})
		_, err := c.StopExperiment("datadog-agent", WithRestartWait())
		require.ErrorContains(t, err, "boom")
		require.Equal(t, 1, host.count(windowsPID))
	})
}

func TestIgnoreEOF(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stop := linuxDaemon + " stop-experiment 'datadog-agent'"
		responses := func() map[string][]fakeResponse {
			return map[string][]fakeResponse{stop: {fail("Post \"http://daemon/stop\": EOF")}}
		}

		c, _ := newTestClient(t, e2eos.LinuxFamily, responses())
		_, err := c.StopExperiment("datadog-agent")
		require.ErrorContains(t, err, "EOF")

		c, _ = newTestClient(t, e2eos.LinuxFamily, responses())
		_, err = c.StopExperiment("datadog-agent", WithIgnoreEOF())
		require.NoError(t, err)
	})
}

func TestLegacyBundledAgentFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, host := newTestClient(t, e2eos.LinuxFamily, map[string][]fakeResponse{
			linuxDaemon + " --help": {fail(`Error: unknown command "daemon" for "datadog-installer"`)},
		})
		_, err := c.PromoteExperiment("datadog-agent")
		require.NoError(t, err)
		require.Equal(t, 1, host.count("sudo DD_BUNDLED_AGENT=installer datadog-agent daemon promote-experiment 'datadog-agent'"))
	})
}

func TestDaemonReadinessWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, host := newTestClient(t, e2eos.LinuxFamily, map[string][]fakeResponse{
			linuxDaemon + " rc-status": {fail("connection refused"), ok("{}")},
		})
		_, err := c.PromoteExperiment("datadog-agent")
		require.NoError(t, err)
		require.Equal(t, 2, host.count(linuxDaemon+" rc-status"))
	})
}

func TestStartExperimentRetriesOnlyDownloadErrors(t *testing.T) {
	start := linuxDaemon + " start-experiment 'datadog-agent' '7.80.0-1'"
	for _, tc := range []struct {
		name     string
		first    fakeResponse
		attempts int
		wantErr  bool
	}{
		{name: "download error", first: fail("could not download package: timeout"), attempts: 2},
		{name: "layer extraction error", first: fail("could not extract package layer: EOF"), attempts: 2},
		{name: "config layer extraction error", first: fail("could not extract package config layer: EOF"), attempts: 2},
		{name: "other error", first: fail("invalid version"), attempts: 1, wantErr: true},
	} {
		t.Run(tc.name, synctestRun(func(t *testing.T) {
			c, host := newTestClient(t, e2eos.LinuxFamily, map[string][]fakeResponse{start: {tc.first, ok("")}})
			_, err := c.StartExperiment("datadog-agent", "7.80.0-1")
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.attempts, host.count(start))
		}))
	}
}

func TestSetCatalogQuoting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		catalog := Catalog{Packages: []PackageEntry{{Package: "datadog-agent", Version: "7.80.2-1", URL: "oci://install.datadoghq.com/agent-package:7.80"}}}
		serialized := `{"packages":[{"package":"datadog-agent","version":"7.80.2-1","url":"oci://install.datadoghq.com/agent-package:7.80"}]}`

		c, host := newTestClient(t, e2eos.LinuxFamily, nil)
		_, err := c.SetCatalog(catalog)
		require.NoError(t, err)
		require.Equal(t, 1, host.count(linuxDaemon+" set-catalog '"+serialized+"'"))

		c, host = newTestClient(t, e2eos.WindowsFamily, nil)
		_, err = c.SetCatalog(catalog)
		require.NoError(t, err)
		require.Equal(t, 1, host.count(windowsDaemon+" set-catalog '"+windowsCRTEscape(serialized)+"'"))
	})
}

func TestStartConfigExperimentEncryptsSecrets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		publicKey, privateKey, err := box.GenerateKey(rand.Reader)
		require.NoError(t, err)
		c, host := newTestClient(t, e2eos.LinuxFamily, map[string][]fakeResponse{
			linuxDaemon + " rc-status ": {ok(`{"secrets_pub_key":"` + base64.StdEncoding.EncodeToString(publicKey[:]) + `"}`)},
		})
		_, err = c.StartConfigExperiment("datadog-agent", ConfigOperations{DeploymentID: "d"}, map[string]string{"api_key": "s3cr3t"})
		require.NoError(t, err)
		var startCall string
		for _, call := range host.calls {
			if strings.HasPrefix(call, linuxDaemon+" start-config-experiment ") {
				startCall = call
			}
		}
		require.Contains(t, startCall, `'datadog-agent' '{"deployment_id":"d","file_operations":null}' '--secret=api_key=`)
		require.NotContains(t, startCall, "s3cr3t")
		encoded := strings.TrimSuffix(startCall[strings.Index(startCall, "--secret=api_key=")+len("--secret=api_key="):], "'")
		sealed, err := base64.StdEncoding.DecodeString(encoded)
		require.NoError(t, err)
		opened, valid := box.OpenAnonymous(nil, sealed, publicKey, privateKey)
		require.True(t, valid)
		require.Equal(t, "s3cr3t", string(opened))
	})
}

func TestStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := newTestClient(t, e2eos.LinuxFamily, map[string][]fakeResponse{
			linuxStatus: {ok(`{"version":"7.70.0","packages":{"states":{"datadog-agent":{"Stable":"7.70.0-1","Experiment":""}}}}`)},
		})
		status, err := c.Status()
		require.NoError(t, err)
		require.Equal(t, "7.70.0", status.Version)
		require.Equal(t, StableExperimentStatus{Stable: "7.70.0-1"}, status.Packages.States["datadog-agent"])
	})
}

func TestStatusLegacyFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := newTestClient(t, e2eos.LinuxFamily, map[string][]fakeResponse{
			linuxStatus: {fail(`unknown flag: --json`)},
			linuxLegacyStatus: {ok(`{"version":"7.60.0","packages":{` +
				`"datadog-agent":{"Version":{"Stable":"7.60.0-1","Experiment":"7.61.0-1"}},` +
				`"datadog-apm-inject":{"Stable":"0.20.0-1","Experiment":""}}}`)},
		})
		status, err := c.Status()
		require.NoError(t, err)
		require.Equal(t, InstallerStatus{
			Version: "7.60.0",
			Packages: PackageStatus{States: map[string]StableExperimentStatus{
				"datadog-agent":      {Stable: "7.60.0-1", Experiment: "7.61.0-1"},
				"datadog-apm-inject": {Stable: "0.20.0-1"},
			}},
		}, status)
	})
}

func TestStatusHasNoLegacyFallbackOnWindows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, host := newTestClient(t, e2eos.WindowsFamily, map[string][]fakeResponse{
			`& "C:\Program Files\Datadog\Datadog Agent\bin\datadog-installer.exe" status --json`: {fail("boom")},
		})
		_, err := c.Status()
		require.ErrorContains(t, err, "boom")
		require.Zero(t, host.count(linuxLegacyStatus))
	})
}

func TestRemoteConfigStatusPackage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := newTestClient(t, e2eos.LinuxFamily, map[string][]fakeResponse{
			linuxDaemon + " rc-status ": {ok(`{"remote_config_state":[{"package":"datadog-agent","stable_version":"7.70.0-1"}]}`)},
		})
		pkg, err := c.RemoteConfigStatusPackage("datadog-agent")
		require.NoError(t, err)
		require.Equal(t, "7.70.0-1", pkg.StableVersion)

		_, err = c.RemoteConfigStatusPackage("datadog-apm-inject")
		require.ErrorContains(t, err, "package datadog-apm-inject not found")
	})
}

func TestWithInstallerBinary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			family  e2eos.Family
			binary  string
			promote string
			status  string
		}{
			{
				family:  e2eos.LinuxFamily,
				binary:  "/opt/custom/bin/datadog-installer",
				promote: "sudo /opt/custom/bin/datadog-installer daemon promote-experiment 'datadog-agent'",
				status:  "sudo /opt/custom/bin/datadog-installer status --json",
			},
			{
				family:  e2eos.WindowsFamily,
				binary:  `C:\ddinstall\bin\datadog-installer.exe`,
				promote: `& "C:\ddinstall\bin\datadog-installer.exe" daemon promote-experiment '"datadog-agent"'`,
				status:  `& "C:\ddinstall\bin\datadog-installer.exe" status --json`,
			},
		} {
			c, host := newTestClient(t, tc.family, map[string][]fakeResponse{tc.status: {ok(`{"version":"7.70.0"}`)}})
			WithInstallerBinary(tc.binary)(c)
			_, err := c.PromoteExperiment("datadog-agent")
			require.NoError(t, err)
			require.Equal(t, 1, host.count(tc.promote))
			status, err := c.Status()
			require.NoError(t, err)
			require.Equal(t, "7.70.0", status.Version)
		}
	})
}

func TestWithEnv(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := WithEnv(map[string]string{"DD_SITE": "datadoghq.com", "DD_API_KEY": `it's a "key" with $HOME`})

		c, host := newTestClient(t, e2eos.LinuxFamily, nil)
		_, err := c.StopExperiment("datadog-agent", env)
		require.NoError(t, err)
		linuxStop := `sudo DD_API_KEY='it'\''s a "key" with $HOME' DD_SITE='datadoghq.com' datadog-installer daemon stop-experiment 'datadog-agent'`
		require.Equal(t, 1, host.count(linuxStop))
		require.Equal(t, []string{"sudo", `DD_API_KEY=it's a "key" with $HOME`, "DD_SITE=datadoghq.com", "datadog-installer", "daemon", "stop-experiment", "datadog-agent"}, posixDecode(linuxStop))
		require.Equal(t, 1, host.count(linuxDaemon+" rc-status"), "the readiness probe runs without the call's environment")

		c, host = newTestClient(t, e2eos.WindowsFamily, nil)
		_, err = c.StopExperiment("datadog-agent", env)
		require.NoError(t, err)
		windowsStop := `$env:DD_API_KEY='it''s a "key" with $HOME'; $env:DD_SITE='datadoghq.com'; ` + windowsDaemon + ` stop-experiment '"datadog-agent"'`
		require.Equal(t, 1, host.count(windowsStop))
		require.Equal(t, `it's a "key" with $HOME`, powerShellSingleQuoteDecode(t, `'it''s a "key" with $HOME'`))
		require.Equal(t, 1, host.count(windowsDaemon+" rc-status"))
	})
}

func TestWithEnvLegacyBundledAgent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, host := newTestClient(t, e2eos.LinuxFamily, map[string][]fakeResponse{
			linuxDaemon + " --help": {fail(`Error: unknown command "daemon" for "datadog-installer"`)},
		})
		_, err := c.PromoteExperiment("datadog-agent", WithEnv(map[string]string{"DD_SITE": "datadoghq.com"}))
		require.NoError(t, err)
		require.Equal(t, 1, host.count("sudo DD_SITE='datadoghq.com' DD_BUNDLED_AGENT=installer datadog-agent daemon promote-experiment 'datadog-agent'"))
	})
}

func TestWithEnvRejectsInvalidNames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := newTestClient(t, e2eos.LinuxFamily, nil)
		_, err := c.PromoteExperiment("datadog-agent", WithEnv(map[string]string{"DD_SITE; rm -rf /": "x"}))
		require.ErrorContains(t, err, "invalid environment variable name")
	})
}

func TestDaemonProcessSameAndRestarted(t *testing.T) {
	before := DaemonProcess{PID: 100, StartTime: 1}
	require.True(t, before.Same(DaemonProcess{PID: 100, StartTime: 1}))
	require.False(t, before.Restarted(DaemonProcess{PID: 100, StartTime: 1}))
	require.True(t, before.Restarted(DaemonProcess{PID: 200}))
	require.True(t, before.Restarted(DaemonProcess{PID: 100, StartTime: 2}))
}

func TestDaemonProcess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := newTestClient(t, e2eos.WindowsFamily, map[string][]fakeResponse{
			windowsPID:       {ok(""), ok("100")},
			windowsStartTime: {ok("7")},
		})
		process, err := c.DaemonProcess()
		require.NoError(t, err)
		require.Equal(t, DaemonProcess{PID: 100, StartTime: 7}, process)
	})
}

func TestWaitForRestart(t *testing.T) {
	t.Run("nil action waits for a watchdog restart", synctestRun(func(t *testing.T) {
		c, _ := newTestClient(t, e2eos.WindowsFamily, map[string][]fakeResponse{
			windowsPID:       {ok("100")},
			windowsStartTime: {ok("1"), ok("1"), ok("2")},
		})
		require.NoError(t, c.WaitForRestart(nil))
	}))
	t.Run("action with several steps runs before the wait", synctestRun(func(t *testing.T) {
		c, host := newTestClient(t, e2eos.LinuxFamily, map[string][]fakeResponse{
			linuxPID:    {ok("100")},
			linuxPIDExp: {ok("0")},
		})
		steps := 0
		err := c.WaitForRestart(func() {
			steps++
			_, _ = c.PromoteExperiment("datadog-agent")
			steps++
			host.responses[linuxPID] = []fakeResponse{ok("200")}
		})
		require.NoError(t, err)
		require.Equal(t, 2, steps)
	}))
	for _, tc := range []struct {
		name    string
		wait    func(c *Client) error
		elapsed time.Duration
	}{
		{
			name:    "default budget",
			wait:    func(c *Client) error { return c.WaitForRestart(nil) },
			elapsed: 29 * 15 * time.Second,
		},
		{
			name:    "custom budget",
			wait:    func(c *Client) error { return c.WaitForRestart(nil, WithRestartBudget(10, 30*time.Second)) },
			elapsed: 9 * 30 * time.Second,
		},
		{
			name: "custom budget on a command",
			wait: func(c *Client) error {
				_, err := c.StopExperiment("datadog-agent", WithRestartWait(WithRestartBudget(100, 5*time.Second)))
				return err
			},
			elapsed: 99 * 5 * time.Second,
		},
	} {
		t.Run(tc.name+" times out", synctestRun(func(t *testing.T) {
			c, _ := newTestClient(t, e2eos.LinuxFamily, map[string][]fakeResponse{
				linuxPID:    {ok("100")},
				linuxPIDExp: {ok("0")},
			})
			start := time.Now()
			require.ErrorContains(t, tc.wait(c), "error waiting for daemon to restart")
			require.Equal(t, tc.elapsed, time.Since(start))
		}))
	}
}

func TestCheckNoRestart(t *testing.T) {
	for _, tc := range []struct {
		name      string
		family    e2eos.Family
		responses map[string][]fakeResponse
		restarted bool
	}{
		{
			name:      "linux same process",
			family:    e2eos.LinuxFamily,
			responses: map[string][]fakeResponse{linuxPID: {ok("100")}, linuxPIDExp: {ok("0")}},
		},
		{
			name:      "linux PID changed",
			family:    e2eos.LinuxFamily,
			responses: map[string][]fakeResponse{linuxPID: {ok("100"), ok("200")}, linuxPIDExp: {ok("0")}},
			restarted: true,
		},
		{
			name:      "linux stopped",
			family:    e2eos.LinuxFamily,
			responses: map[string][]fakeResponse{linuxPID: {ok("100"), ok("0")}, linuxPIDExp: {ok("0")}},
			restarted: true,
		},
		{
			name:      "windows same process",
			family:    e2eos.WindowsFamily,
			responses: map[string][]fakeResponse{windowsPID: {ok("100")}, windowsStartTime: {ok("1")}},
		},
		{
			name:      "windows start time changed with a reused PID",
			family:    e2eos.WindowsFamily,
			responses: map[string][]fakeResponse{windowsPID: {ok("100")}, windowsStartTime: {ok("1"), ok("2")}},
			restarted: true,
		},
	} {
		t.Run(tc.name, synctestRun(func(t *testing.T) {
			c, _ := newTestClient(t, tc.family, tc.responses)
			ran := false
			err := c.CheckNoRestart(func() { ran = true })
			require.True(t, ran)
			if tc.restarted {
				require.ErrorContains(t, err, "daemon restarted")
			} else {
				require.NoError(t, err)
			}
		}))
	}
}

func TestRestartBudgetLongerThanBackoffElapsedLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := newTestClient(t, e2eos.LinuxFamily, map[string][]fakeResponse{
			linuxPID:    {ok("100")},
			linuxPIDExp: {ok("0")},
		})
		start := time.Now()
		err := c.WaitForRestart(nil, WithRestartBudget(60, 30*time.Second))
		require.ErrorContains(t, err, "error waiting for daemon to restart")
		require.Equal(t, 59*30*time.Second, time.Since(start))
	})
}

func TestInvalidRestartBudget(t *testing.T) {
	for _, tc := range []struct {
		name     string
		maxTries int
		interval time.Duration
	}{
		{name: "zero tries", maxTries: 0, interval: time.Second},
		{name: "negative tries", maxTries: -1, interval: time.Second},
		{name: "zero interval", maxTries: 5, interval: 0},
		{name: "negative interval", maxTries: 5, interval: -time.Second},
	} {
		t.Run(tc.name, synctestRun(func(t *testing.T) {
			c, host := newTestClient(t, e2eos.LinuxFamily, nil)
			budget := WithRestartBudget(tc.maxTries, tc.interval)

			require.ErrorContains(t, c.WaitForRestart(nil, budget), "invalid restart budget")
			_, err := c.StopExperiment("datadog-agent", WithRestartWait(budget))
			require.ErrorContains(t, err, "invalid restart budget")
			require.Empty(t, host.calls, "nothing runs on the host with an invalid budget")
		}))
	}
}

func TestNoLegacyFallbackForCustomInstallerBinary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		custom := "sudo /opt/custom/bin/datadog-installer daemon"
		c, host := newTestClient(t, e2eos.LinuxFamily, map[string][]fakeResponse{
			custom + " --help": {fail(`Error: unknown command "daemon" for "datadog-installer"`)},
		})
		WithInstallerBinary("/opt/custom/bin/datadog-installer")(c)
		_, err := c.PromoteExperiment("datadog-agent")
		require.ErrorContains(t, err, "installer binary /opt/custom/bin/datadog-installer has no daemon command")
		for _, call := range host.calls {
			require.NotContains(t, call, "DD_BUNDLED_AGENT", "a custom binary must not fall back to the bundled agent")
		}
	})
}

func TestWaitForStop(t *testing.T) {
	for _, tc := range []struct {
		name      string
		family    e2eos.Family
		responses map[string][]fakeResponse
		stopped   bool
		polls     int
	}{
		{
			name:      "linux stopped and never restarted",
			family:    e2eos.LinuxFamily,
			responses: map[string][]fakeResponse{linuxPID: {ok("100"), ok("0")}, linuxPIDExp: {ok("0")}},
			stopped:   true,
			polls:     1,
		},
		{
			name:      "windows service gone",
			family:    e2eos.WindowsFamily,
			responses: map[string][]fakeResponse{windowsPID: {ok("100"), ok("")}, windowsStartTime: {ok("1")}},
			stopped:   true,
			polls:     1,
		},
		{
			name:      "linux PID changed",
			family:    e2eos.LinuxFamily,
			responses: map[string][]fakeResponse{linuxPID: {ok("100"), ok("200")}, linuxPIDExp: {ok("0")}},
			stopped:   true,
			polls:     1,
		},
		{
			name:      "windows start time changed with a reused PID",
			family:    e2eos.WindowsFamily,
			responses: map[string][]fakeResponse{windowsPID: {ok("100")}, windowsStartTime: {ok("1"), ok("2")}},
			stopped:   true,
			polls:     1,
		},
		{
			name:      "same process keeps polling until it stops",
			family:    e2eos.WindowsFamily,
			responses: map[string][]fakeResponse{windowsPID: {ok("100"), ok("100"), ok("100"), ok("100"), ok("")}, windowsStartTime: {ok("1")}},
			stopped:   true,
			polls:     4,
		},
		{
			name:      "no change until the budget runs out",
			family:    e2eos.LinuxFamily,
			responses: map[string][]fakeResponse{linuxPID: {ok("100")}, linuxPIDExp: {ok("0")}},
			polls:     10,
		},
	} {
		t.Run(tc.name, synctestRun(func(t *testing.T) {
			c, host := newTestClient(t, tc.family, tc.responses)
			pidCommand := linuxPID
			if tc.family == e2eos.WindowsFamily {
				pidCommand = windowsPID
			}
			ran := false
			start := time.Now()
			err := c.WaitForStop(func() { ran = true }, WithRestartBudget(10, 5*time.Second))
			require.True(t, ran)
			require.Equal(t, 1+tc.polls, host.count(pidCommand), "one snapshot read, then the polls")
			require.Equal(t, time.Duration(tc.polls-1)*5*time.Second, time.Since(start))
			if tc.stopped {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "error waiting for daemon to stop")
			}
		}))
	}
}

func TestWaitForStopRejectsInvalidBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, host := newTestClient(t, e2eos.LinuxFamily, nil)
		require.ErrorContains(t, c.WaitForStop(nil, WithRestartBudget(0, time.Second)), "invalid restart budget")
		require.Empty(t, host.calls)
	})
}

func TestWaitForRestartDoesNotEndOnAStopAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := newTestClient(t, e2eos.LinuxFamily, map[string][]fakeResponse{
			linuxPID:    {ok("100"), ok("0")},
			linuxPIDExp: {ok("0")},
		})
		require.ErrorContains(t, c.WaitForRestart(nil, WithRestartBudget(10, 5*time.Second)), "error waiting for daemon to restart")
	})
}
