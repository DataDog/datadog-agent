// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build test

package remote

import (
	"context"
	"errors"
	"io"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/profile"
)

func TestCommand(t *testing.T) {
	srv := StartFakeSSHServer(t, map[string]FakeResponse{
		"show version": Ok("Fakesco fOS\n"),
		"show venison": Fail("bad command", 1),
	})
	conn := connectTestConn(t, srv)

	for _, tc := range []struct {
		name      string
		cmd       *profile.PlainCommand
		expected  string
		expectErr string
	}{{
		name: "unchecked_command",
		cmd: &profile.PlainCommand{
			Command: "show version",
		},
		expected: "Fakesco fOS\n",
	}, {
		name: "valid_command",
		cmd: &profile.PlainCommand{
			Command: "show version",
			Validator: profile.Validator{
				Require: []*regexp.Regexp{regexp.MustCompile("Fakesco")},
				Reject:  []*regexp.Regexp{regexp.MustCompile("Realco")},
			},
		},
		expected: "Fakesco fOS\n",
	}, {
		name: "missing_req",
		cmd: &profile.PlainCommand{
			Command: "show version",
			Validator: profile.Validator{
				Require: []*regexp.Regexp{regexp.MustCompile("Realco")},
			},
		},
		expectErr: "does not match required regex",
	}, {
		name: "has_rejection",
		cmd: &profile.PlainCommand{
			Command: "show version",
			Validator: profile.Validator{
				Reject: []*regexp.Regexp{regexp.MustCompile("Fakesco")},
			},
		},
		expectErr: "matches failure regex",
	}, {
		name: "command_fails",
		cmd: &profile.PlainCommand{
			Command: "show venison",
			Validator: profile.Validator{
				Require: []*regexp.Regexp{regexp.MustCompile("Fakesco")},
				Reject:  []*regexp.Regexp{regexp.MustCompile("Realco")},
			},
		},
		expectErr: `Process exited with status 1`,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := ExecuteCommand(t.Context(), conn, tc.cmd)
			if tc.expectErr != "" {
				assert.Error(t, err)
				assert.ErrorContains(t, result.FormattedError(), tc.expectErr)
			} else {
				require.NoError(t, err)
				assert.Empty(t, result.Error)
				assert.Equal(t, tc.expected, result.Output)
			}
		})
	}
}

func TestSCPCommand(t *testing.T) {
	for _, tc := range []struct {
		name      string
		op        ShellFunc
		validator profile.Validator
		expected  string
		expectErr string
	}{{
		name: "unchecked_command",
		op: func(_ string, shell *ShellContext) uint32 {
			shell.stdout.Write([]byte{0, 0})
			// wait for the other end to *finish* writing so we don't close stdin early
			io.Copy(io.Discard, shell.stdin)
			return 0
		},
		expected: "",
	}, {
		name: "failing_from_stdout",
		op: func(_ string, shell *ShellContext) uint32 {
			io.WriteString(shell.stdout, "\x01permission denied")
			shell.stdin.ReadByte()
			return 1
		},
		expectErr: "permission denied",
	}, {
		name: "failing_from_stderr",
		op: func(_ string, shell *ShellContext) uint32 {
			io.WriteString(shell.stderr, "Unknown command: scp")
			return 0
		},
		expectErr: "Unknown command: scp",
	}, {
		name: "failing_without_feedback",
		op: func(_ string, _ *ShellContext) uint32 {
			return 0
		},
		expectErr: "unexpected EOF",
	}, {
		name: "validate_response",
		op: func(_ string, shell *ShellContext) uint32 {
			io.WriteString(shell.stdout, "\x00\x00returning feedback")
			// wait for the other end to *finish* writing so we don't close shell.stdin early
			io.Copy(io.Discard, shell.stdin)
			return 0
		},
		validator: profile.Validator{
			Require: []*regexp.Regexp{
				regexp.MustCompile("feedback"),
			},
		},
		expected: "returning feedback",
	}, {
		name: "invalid_response",
		op: func(_ string, shell *ShellContext) uint32 {
			io.WriteString(shell.stdout, "\x00\x00incorrect response")
			// wait for the other end to *finish* writing so we don't close shell.stdin early
			io.Copy(io.Discard, shell.stdin)
			return 0
		},
		validator: profile.Validator{
			Require: []*regexp.Regexp{
				regexp.MustCompile("feedback"),
			},
		},
		expectErr: "does not match required regex",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			srv := StartFakeSSHServerWithFunc(t, tc.op)
			client := MustConnect(t, srv)
			cmd := &profile.SCPCommand{
				RemoteCommand: "scp",
				Filepath:      "/mnt/flash/backup.txt",
				Validator:     tc.validator,
			}
			response, err := ExecuteSCP(t.Context(), plainClient{client}, cmd, "this is the data")
			if tc.expectErr != "" {
				assert.ErrorContains(t, err, tc.expectErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.expected, response.Output)
			}
		})
	}
}

func TestSCPCommand_Timeout(t *testing.T) {
	// The handler holds the session open until the test is done, so only ctx
	// can end the copy. The deferred close runs before the server's cleanup.
	done := make(chan struct{})
	defer close(done)
	srv := StartFakeSSHServerWithFunc(t, func(_ string, sc *ShellContext) uint32 {
		io.WriteString(sc.stdout, "\x01some random data but it never closes")
		<-done
		return 0
	})
	client := MustConnect(t, srv)
	ctx, cancel := context.WithTimeout(t.Context(), time.Microsecond)
	defer cancel()
	_, err := ExecuteSCP(ctx, plainClient{client}, &profile.SCPCommand{
		RemoteCommand: "scp",
		Filepath:      "/ignored.txt",
	}, "this is the data")
	assert.ErrorContains(t, err, "context deadline exceeded")
}

// TestSCPCommand_StallTimesOutWithoutCallerDeadline checks that
// nonInteractiveCommandTimeout bounds an SCP transfer that stalls after it has
// started, when the caller's ctx has no deadline of its own.
func TestSCPCommand_StallTimesOutWithoutCallerDeadline(t *testing.T) {
	old := nonInteractiveCommandTimeout
	nonInteractiveCommandTimeout = 200 * time.Millisecond
	t.Cleanup(func() { nonInteractiveCommandTimeout = old })

	// The handler acknowledges the control line, then never acknowledges the
	// data. The deferred close runs before the server's cleanup.
	done := make(chan struct{})
	defer close(done)
	transferStarted := make(chan struct{})
	srv := StartFakeSSHServerWithFunc(t, func(_ string, sc *ShellContext) uint32 {
		if _, err := sc.stdin.ReadString('\n'); err != nil {
			return 1
		}
		io.WriteString(sc.stdout, "\x00")
		close(transferStarted)
		<-done
		return 0
	})
	client := MustConnect(t, srv)

	errCh := make(chan error, 1)
	go func() {
		_, err := ExecuteSCP(t.Context(), plainClient{client}, &profile.SCPCommand{
			RemoteCommand: "scp",
			Filepath:      "/ignored.txt",
		}, "this is the data")
		errCh <- err
	}()
	select {
	case err := <-errCh:
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(10 * time.Second):
		t.Fatal("ExecuteSCP did not return after nonInteractiveCommandTimeout")
	}
	select {
	case <-transferStarted:
	default:
		t.Fatal("the timeout fired before the transfer started")
	}
}

func TestPagerCommand(t *testing.T) {
	config := "ASA Version 9.24(1)\nhostname FW01\n"
	srv := StartFakeSSHServer(t, map[string]FakeResponse{
		"terminal pager 0":           Ok(""),
		"more system:running-config": Ok(config),
	}, WithPrompt("fw01# "), WithEcho())
	conn := connectASAConn(t, srv)

	cmd := &profile.PlainCommand{
		Command:     "more system:running-config",
		Interactive: true,
		Validator: profile.Validator{
			Require: []*regexp.Regexp{
				regexp.MustCompile(`ASA Version \d+\.\d+\(\d+\)`),
			},
			Reject: []*regexp.Regexp{
				regexp.MustCompile(`(?i)(<---\s*More\s*--->|--More--)`),
			},
		},
	}

	result, err := ExecuteCommand(t.Context(), conn, cmd)
	require.NoError(t, err)
	assert.Empty(t, result.Error)
	assert.Equal(t, config, result.Output)
	assert.Equal(t, []string{"terminal pager 0", "more system:running-config", "exit"}, srv.Received())
}

func TestPagerCommand_SetupAppliesToMainCommand(t *testing.T) {
	config := "ASA Version 9.24(1)\n: Saved\nhostname FW01\ninterface G0/0\n: end\n"
	srv := StartFakeSSHServerWithFactory(t, FakeASA(config, 2),
		WithBanner("User datadog logged in to cml-asav\n"),
		WithPrompt("cml-asav# "),
		WithEcho(),
	)
	conn := connectASAConn(t, srv)

	cmd := &profile.PlainCommand{
		Command:     "more system:running-config",
		Interactive: true,
		Validator: profile.Validator{
			Require: []*regexp.Regexp{regexp.MustCompile(`ASA Version \d+\.\d+\(\d+\)`)},
			Reject:  []*regexp.Regexp{regexp.MustCompile(`(?i)(<---\s*More\s*--->|--More--)`)},
		},
	}

	result, err := ExecuteCommand(t.Context(), conn, cmd)
	require.NoError(t, err)
	assert.Equal(t, config, result.Output)
	assert.NotContains(t, result.Output, "<--- More --->")
	assert.NotContains(t, result.Output, "logged in", "banner must not land in the config")
	assert.NotContains(t, result.Output, "terminal pager 0", "setup echo must not land in the config")
}

func TestPagerCommand_SeparateSessionsTruncate(t *testing.T) {
	config := "ASA Version 9.24(1)\n: Saved\nhostname FW01\n: end\n"
	srv := StartFakeSSHServerWithFactory(t, FakeASA(config, 2))
	conn := connectTestConn(t, srv)

	pager := &profile.PlainCommand{Command: "terminal pager 0"}
	_, err := ExecuteCommand(t.Context(), conn, pager)
	require.NoError(t, err)

	running := &profile.PlainCommand{Command: "more system:running-config"}
	result, err := ExecuteCommand(t.Context(), conn, running)
	require.NoError(t, err)
	assert.Contains(t, result.Output, "<--- More --->")
}

// TestPagerCommand_ClosedContext checks that a command whose prompt never
// comes fails with the ctx error. Whether the partial output is kept depends
// on how much of it the client has received when ctx ends, which only the
// shell can observe; TestShell_ReadUntilCanceledRetainsOutput covers that.
func TestPagerCommand_ClosedContext(t *testing.T) {
	// The handler never prints the closing prompt while the test runs, so only
	// ctx can end the read. The deferred close runs before the server's cleanup.
	done := make(chan struct{})
	defer close(done)
	ctx, cancel := context.WithCancel(t.Context())
	srv := StartFakeSSHServerWithFunc(t, func(cmd string, sc *ShellContext) uint32 {
		if cmd == "terminal pager 0" {
			return 0
		}
		io.WriteString(sc.stdout, "some output")
		cancel()
		<-done
		return 0
	}, WithPrompt("fw01# "), WithEcho())
	conn := connectASAConn(t, srv)

	cmd := &profile.PlainCommand{
		Command:     "more system:running-config",
		Interactive: true,
	}
	result, err := ExecuteCommand(ctx, conn, cmd)
	require.NotNil(t, result)
	assert.Equal(t, cmd.Command, result.CommandStr)
	assert.ErrorContains(t, err, "context canceled")
}

// TestPagerCommand_ReconnectRerunsSetup ensures that when the connection is
// replaced mid-collection, the setup commands are re-applied on the new
// connection rather than being stranded on the old one.
func TestPagerCommand_ReconnectRerunsSetup(t *testing.T) {
	srv := StartFakeSSHServer(t, map[string]FakeResponse{
		"terminal pager 0":           Ok(""),
		"more system:running-config": Ok("from-srv1\n"),
	}, WithPrompt("fw01# "), WithEcho())
	config, err := srv.MakeConfig(MakeKnownHostsFile(t, srv))
	require.NoError(t, err)
	reconnect := func(_ context.Context) (*ssh.Client, error) {
		return ssh.Dial("tcp", srv.Addr(), config)
	}

	r, err := NewRetryingSSHClient(t.Context(), reconnect)
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })

	// Kill the first connection so the initial attempt fails transiently and
	// Pinned must reconnect.
	srv.Stop()
	_ = r.Client.Wait()

	// The reconnect lands on a fresh server: the pager setup must be re-applied
	// here, on the same connection that serves the config.
	srv = StartFakeSSHServer(t, map[string]FakeResponse{
		"terminal pager 0":           Ok(""),
		"more system:running-config": Ok("from-srv2\n"),
	}, WithPrompt("fw01# "), WithEcho())
	config, err = srv.MakeConfig(MakeKnownHostsFile(t, srv))
	require.NoError(t, err)

	cmd := &profile.PlainCommand{
		Command:     "more system:running-config",
		Interactive: true,
	}

	result, err := ExecuteCommand(t.Context(), &SSHConnection{client: r, ipAddress: srv.Host(), prof: asaProfile}, cmd)
	require.NoError(t, err)
	assert.Equal(t, "from-srv2\n", result.Output)
	assert.Equal(t, []string{"terminal pager 0", "more system:running-config", "exit"}, srv.Received())
}

func TestPagerCommand_EagerEcho(t *testing.T) {
	config := "ASA Version 9.24(1)\n: Saved\nhostname FW01\ninterface G0/0\n: end\n"
	srv := StartFakeSSHServerWithFactory(t, FakeASA(config, 2),
		WithBanner("User datadog logged in to cml-asav\n"),
		WithPrompt("cml-asav# "),
		WithEagerEcho(),
	)
	conn := connectASAConn(t, srv)

	cmd := &profile.PlainCommand{
		Command:     "more system:running-config",
		Interactive: true,
		Validator: profile.Validator{
			Require: []*regexp.Regexp{regexp.MustCompile(`ASA Version \d+\.\d+\(\d+\)`)},
			Reject:  []*regexp.Regexp{regexp.MustCompile(`(?i)(<---\s*More\s*--->|--More--)`)},
		},
	}

	result, err := ExecuteCommand(t.Context(), conn, cmd)
	require.NoError(t, err)
	assert.Equal(t, config, result.Output)
	assert.NotContains(t, result.Output, "exit", "the session-end echo must not reach the capture")
	assert.Equal(t, []string{"terminal pager 0", "more system:running-config", "exit"}, srv.Received())
}

var asaProfile = &profile.NCMProfile{Name: profile.ProfileCiscoASA}

func connectASAConn(t *testing.T, srv *FakeSSHServer) *SSHConnection {
	t.Helper()
	conn := connectTestConn(t, srv)
	conn.SetProfile(asaProfile)
	return conn
}

func TestInteractiveCommand_NoDialectForProfile(t *testing.T) {
	srv := StartFakeSSHServer(t, map[string]FakeResponse{
		"show running-config": Ok("hostname sw01\n"),
	}, WithPrompt("sw01# "), WithEcho())
	conn := connectTestConn(t, srv)
	conn.SetProfile(&profile.NCMProfile{Name: profile.ProfileEOS})

	cmd := &profile.PlainCommand{Command: "show running-config", Interactive: true}
	_, err := ExecuteCommand(t.Context(), conn, cmd)
	assert.ErrorContains(t, err, `no interactive shell defined for profile "eos"`)
	assert.Empty(t, srv.Received(), "nothing should be sent without a dialect")
}

func TestInteractiveCommand_NoProfile(t *testing.T) {
	srv := StartFakeSSHServer(t, map[string]FakeResponse{}, WithPrompt("fw01# "), WithEcho())
	conn := connectTestConn(t, srv)

	cmd := &profile.PlainCommand{Command: "more system:running-config", Interactive: true}
	_, err := ExecuteCommand(t.Context(), conn, cmd)
	assert.ErrorContains(t, err, "no device type provided")
}

func TestPagerCommand_RejectedSetupFails(t *testing.T) {
	srv := StartFakeSSHServer(t, map[string]FakeResponse{
		"terminal pager 0":           Fail("ERROR: % Invalid input detected at '^' marker.\n", 1),
		"more system:running-config": Ok("ASA Version 9.24(1)\n"),
	}, WithPrompt("fw01# "), WithEcho())
	conn := connectASAConn(t, srv)

	cmd := &profile.PlainCommand{Command: "more system:running-config", Interactive: true}
	_, err := ExecuteCommand(t.Context(), conn, cmd)
	assert.ErrorContains(t, err, `running "terminal pager 0": ERROR: % Invalid input`)
	assert.Equal(t, []string{"terminal pager 0"}, srv.Received())
}

func TestPagerCommand_RejectedCommandFails(t *testing.T) {
	srv := StartFakeSSHServerWithFactory(t, FakeASA("ASA Version 9.24(1)\n", 0),
		WithPrompt("fw01# "), WithEcho())
	conn := connectASAConn(t, srv)

	cmd := &profile.PlainCommand{Command: "show venison", Interactive: true}
	result, err := ExecuteCommand(t.Context(), conn, cmd)
	assert.ErrorContains(t, err, "ERROR: % Invalid input")
	require.NotNil(t, result)
	assert.Contains(t, result.Error, "ERROR: % Invalid input")
}

func TestPagerCommand_ShellClosesBeforePrompt(t *testing.T) {
	srv := StartFakeSSHServerWithFactory(t, func(*ShellContext) ShellFunc {
		return func(command string, shell *ShellContext) uint32 {
			if strings.TrimSpace(command) == "more system:running-config" {
				// Hang up partway through the config, before the next prompt.
				_, _ = io.WriteString(shell.stdout, "ASA Version 9.24(1)\nhostname FW01\n")
				_ = shell.stdout.(io.Closer).Close()
			}
			return 0
		}
	}, WithPrompt("fw01# "), WithEcho())
	conn := connectASAConn(t, srv)

	cmd := &profile.PlainCommand{
		Command:     "more system:running-config",
		Interactive: true,
		Validator: profile.Validator{
			Require: []*regexp.Regexp{regexp.MustCompile(`ASA Version \d+\.\d+\(\d+\)`)},
		},
	}
	result, err := ExecuteCommand(t.Context(), conn, cmd)
	assert.ErrorContains(t, err, `no cisco-asa prompt after "more system:running-config", output may be incomplete`)
	require.NotNil(t, result)
	assert.Equal(t, "ASA Version 9.24(1)\nhostname FW01\n", result.Output)
}

var panOSProfile = &profile.NCMProfile{Name: profile.ProfilePanOS}

func startFakePanOS(t *testing.T, outputs map[string]FakeResponse) (*FakeSSHServer, *SSHConnection) {
	t.Helper()
	srv := StartFakeSSHServer(t, outputs,
		// What PAN-OS also returns, alone, to an exec request.
		WithBanner("\n\n\nNumber of failed attempts since last successful login: 0\n\n\n\n"),
		WithPrompt("admin@PA-440(passive)> "),
		WithEcho())
	conn := connectTestConn(t, srv)
	conn.SetProfile(panOSProfile)
	return srv, conn
}

func TestPanOSCommand(t *testing.T) {
	for name, config := range map[string]string{
		"xml":   "<config version=\"11.1.0\">\n  <mgt-config/>\n</config>\n",
		"curly": "config {\n  mgt-config {\n  }\n}\n",
	} {
		t.Run(name, func(t *testing.T) {
			srv, conn := startFakePanOS(t, map[string]FakeResponse{
				"set cli pager off":   Ok(""),
				"show config running": Ok(config),
			})
			cmd := profile.MkCommand("show config running",
				profile.Expect(`(?s)<config.*</config>|(?m)^config \{`), profile.InShell())

			result, err := ExecuteCommand(t.Context(), conn, cmd)
			require.NoError(t, err)
			assert.Equal(t, config, result.Output)
			assert.Equal(t, []string{"set cli pager off", "show config running", "exit"}, srv.Received())
		})
	}
}

func TestPanOSCommand_InvalidSyntaxFails(t *testing.T) {
	_, conn := startFakePanOS(t, map[string]FakeResponse{
		"set cli pager off":             Ok(""),
		"show config effective-running": Ok("Invalid syntax.\n"),
	})
	cmd := profile.MkCommand("show config effective-running", profile.Expect(`<config`), profile.InShell())

	_, err := ExecuteCommand(t.Context(), conn, cmd)
	assert.ErrorContains(t, err, "Invalid syntax.")
}

func TestPanOSProfile_VerifyAndRunning(t *testing.T) {
	srv, conn := startFakePanOS(t, map[string]FakeResponse{
		"set cli pager off":   Ok(""),
		"show system info":    Ok("hostname: PA-440\nmodel: PA-440\n"),
		"show config running": Ok("config {\n}\n"),
	})
	profs, err := profile.GetProfileMap()
	require.NoError(t, err)
	conn.SetProfile(profs[profile.ProfilePanOS])

	require.NoError(t, conn.Verify(t.Context()))
	result, err := conn.RetrieveRunningConfig(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "config {\n}\n", result.Output)
	assert.Contains(t, srv.Received(), "show config running")
}

func setInteractiveTimeouts(t *testing.T, login, command time.Duration) {
	oldLogin, oldCommand := interactiveLoginTimeout, interactiveCommandTimeout
	interactiveLoginTimeout, interactiveCommandTimeout = login, command
	t.Cleanup(func() { interactiveLoginTimeout, interactiveCommandTimeout = oldLogin, oldCommand })
}

func TestInteractiveCommand_StallKeepsPartialOutputOutOfError(t *testing.T) {
	setInteractiveTimeouts(t, time.Second, 200*time.Millisecond)
	// The device prints part of the config, including a secret, then stalls.
	done := make(chan struct{})
	srv := StartFakeSSHServerWithFunc(t, func(cmd string, sc *ShellContext) uint32 {
		if cmd == "show config running" {
			_, _ = io.WriteString(sc.stdout, "config {\n  phash $5$abc$secret;\n")
			<-done
		}
		return 0
	}, WithPrompt("admin@PA-440> "), WithEcho())
	// Registered after the server, so it runs first and unblocks the handler.
	t.Cleanup(func() { close(done) })
	conn := connectTestConn(t, srv)
	conn.SetProfile(panOSProfile)

	cmd := profile.MkCommand("show config running", profile.InShell())
	start := time.Now()
	result, err := ExecuteCommand(t.Context(), conn, cmd)
	assert.Less(t, time.Since(start), 5*time.Second)
	require.ErrorContains(t, err, `no pan-os prompt after "show config running"`)
	assert.ErrorContains(t, err, "bytes received")
	assert.NotContains(t, err.Error(), "secret")
	require.NotNil(t, result)
	assert.Contains(t, result.Output, "phash", "the partial output is still in the result")
}

func TestInteractiveCommand_ShellSetupStalls(t *testing.T) {
	setInteractiveTimeouts(t, 200*time.Millisecond, time.Second)
	// The server accepts the connection but never answers the shell request.
	release := make(chan struct{})
	srv := StartFakeSSHServer(t, map[string]FakeResponse{}, WithPrompt("admin@PA-440> "),
		WithRequestHook(func(reqType string) {
			if reqType == "shell" {
				<-release
			}
		}))
	t.Cleanup(func() { close(release) })
	conn := connectTestConn(t, srv)
	conn.SetProfile(panOSProfile)

	start := time.Now()
	_, err := ExecuteCommand(t.Context(), conn, profile.MkCommand("show system info", profile.InShell()))
	require.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestInteractiveCommand_WrongDialectTimesOut(t *testing.T) {
	setInteractiveTimeouts(t, 200*time.Millisecond, time.Second)
	// Testing the pan-os profile against a device with a different prompt.
	srv := StartFakeSSHServer(t, map[string]FakeResponse{}, WithPrompt("R1#"), WithEcho())
	conn := connectTestConn(t, srv)
	conn.SetProfile(panOSProfile)

	start := time.Now()
	_, err := ExecuteCommand(t.Context(), conn, profile.MkCommand("show system info", profile.InShell()))
	assert.ErrorContains(t, err, "waiting for pan-os prompt")
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Empty(t, srv.Received())
}

// blockingClient is an sshClient whose NewSession doesn't return until released.
type blockingClient struct {
	started chan struct{}
	release chan struct{}
}

func (b *blockingClient) NewSessionContext(_ context.Context) (*ssh.Session, error) {
	close(b.started)
	<-b.release
	return nil, errors.New("released")
}

func TestRunMain_NewSessionHonorsContext(t *testing.T) {
	c := &blockingClient{started: make(chan struct{}), release: make(chan struct{})}
	defer close(c.release)
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-c.started
		cancel()
	}()
	_, err := runMain(ctx, c, &profile.PlainCommand{Command: "show run"})
	assert.ErrorIs(t, err, context.Canceled)
}

func TestRunMain_NewSessionHonorsTimeout(t *testing.T) {
	old := nonInteractiveCommandTimeout
	nonInteractiveCommandTimeout = 50 * time.Millisecond
	t.Cleanup(func() { nonInteractiveCommandTimeout = old })
	c := &blockingClient{started: make(chan struct{}), release: make(chan struct{})}
	defer close(c.release)
	_, err := runMain(t.Context(), c, &profile.PlainCommand{Command: "show run"})
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestExecuteSCP_NewSessionHonorsContext(t *testing.T) {
	c := &blockingClient{started: make(chan struct{}), release: make(chan struct{})}
	defer close(c.release)
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-c.started
		cancel()
	}()
	_, err := ExecuteSCP(ctx, c, &profile.SCPCommand{Filepath: "x.cfg", RemoteCommand: "scp"}, "data")
	assert.ErrorIs(t, err, context.Canceled)
}

// plainClient adapts an *ssh.Client, which has no reconnection, to sshClient.
type plainClient struct{ *ssh.Client }

func (p plainClient) NewSessionContext(context.Context) (*ssh.Session, error) {
	return p.Client.NewSession()
}

func TestExecuteSCP_NewSessionHonorsTimeout(t *testing.T) {
	old := nonInteractiveCommandTimeout
	nonInteractiveCommandTimeout = 50 * time.Millisecond
	t.Cleanup(func() { nonInteractiveCommandTimeout = old })
	c := &blockingClient{started: make(chan struct{}), release: make(chan struct{})}
	defer close(c.release)
	_, err := ExecuteSCP(t.Context(), c, &profile.SCPCommand{Filepath: "x.cfg", RemoteCommand: "scp"}, "data")
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}
