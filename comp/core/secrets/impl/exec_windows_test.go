// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2018-present Datadog, Inc.

//go:build windows

package secretsimpl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"

	"github.com/DataDog/datadog-agent/pkg/util/filesystem"
)

func TestSecretCommandHelperProcess(t *testing.T) {
	if os.Getenv("DD_SECRET_COMMAND_HELPER") != "1" {
		return
	}
	switch os.Args[len(os.Args)-1] {
	case "protocol":
		input, err := io.ReadAll(os.Stdin)
		if err != nil {
			os.Exit(2)
		}
		fmt.Printf("received: %s", input)
		fmt.Fprint(os.Stderr, "backend diagnostic")
	case "exit":
		os.Exit(23)
	case "wait":
		fmt.Print("ready")
		_, _ = io.Copy(io.Discard, os.Stdin)
	}
	os.Exit(0)
}

func secretHelperCommand(t *testing.T, ctx context.Context, action string, token windows.Token) *exec.Cmd {
	t.Helper()
	executable, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestSecretCommandHelperProcess$", "--", action)
	cmd.Env = append(os.Environ(), "DD_SECRET_COMMAND_HELPER=1")
	if token != 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{Token: syscall.Token(token)}
	}
	return cmd
}

func TestRunCommandWindows(t *testing.T) {
	var token windows.Token
	require.NoError(t, windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ASSIGN_PRIMARY|windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY, &token))
	t.Cleanup(func() { require.NoError(t, token.Close()) })

	for _, tc := range []struct {
		name  string
		token windows.Token
	}{
		{name: "current user"},
		{name: "service token", token: token},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("stdin stdout stderr", func(t *testing.T) {
				cmd := secretHelperCommand(t, context.Background(), "protocol", tc.token)
				cmd.Stdin = strings.NewReader("secret request")
				var stdout, stderr bytes.Buffer
				cmd.Stdout, cmd.Stderr = &stdout, &stderr
				err := runCommand(cmd)
				if errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
					t.Skip("CreateProcessAsUser requires privileges unavailable to this test user; the SYSTEM path is covered by E2E")
				}
				require.NoError(t, err)
				require.Equal(t, "received: secret request", stdout.String())
				require.Equal(t, "backend diagnostic", stderr.String())
				require.True(t, cmd.ProcessState.Success())
			})
			t.Run("exit error", func(t *testing.T) {
				cmd := secretHelperCommand(t, context.Background(), "exit", tc.token)
				err := runCommand(cmd)
				if errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
					t.Skip("CreateProcessAsUser privileges unavailable")
				}
				var exitErr *exec.ExitError
				require.ErrorAs(t, err, &exitErr)
				require.Equal(t, 23, exitErr.ExitCode())
			})
			t.Run("start error", func(t *testing.T) {
				cmd := exec.CommandContext(context.Background(), filepath.Join(t.TempDir(), "missing.exe"))
				if tc.token != 0 {
					cmd.SysProcAttr = &syscall.SysProcAttr{Token: syscall.Token(tc.token)}
				}
				require.Error(t, runCommand(cmd))
				require.Nil(t, cmd.Process)
			})
			t.Run("context cancellation", func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				cmd := secretHelperCommand(t, ctx, "wait", tc.token)
				input, writer, err := os.Pipe()
				require.NoError(t, err)
				defer input.Close()
				defer writer.Close()
				cmd.Stdin = input
				ready := make(chan struct{}, 1)
				cmd.Stdout = secretReadyWriter{ready: ready}
				finished := make(chan error, 1)
				go func() { finished <- runCommand(cmd) }()
				select {
				case err := <-finished:
					if errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
						t.Skip("CreateProcessAsUser privileges unavailable")
					}
					t.Fatalf("backend exited before cancellation: %v", err)
				case <-ctx.Done():
					t.Fatal("backend never became ready")
				case <-ready:
				}
				cancel()
				select {
				case err := <-finished:
					require.Error(t, err)
					require.NotNil(t, cmd.ProcessState, "cancelled child must be reaped")
				case <-time.After(10 * time.Second):
					t.Fatal("cancellation did not terminate the backend")
				}
			})
		})
	}
}

type secretReadyWriter struct {
	ready chan<- struct{}
}

func (w secretReadyWriter) Write(p []byte) (int, error) {
	select {
	case w.ready <- struct{}{}:
	default:
	}
	return len(p), nil
}

func TestRunCommandInvalidToken(t *testing.T) {
	cmd := secretHelperCommand(t, context.Background(), "protocol", windows.Token(0xdeadbeef))
	require.ErrorContains(t, runCommand(cmd), "could not duplicate secret backend impersonation token")
	require.Nil(t, cmd.Process, "must not fall back to executing as SYSTEM")
}

func TestSecretBackendRejectsEveryone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backend.exe")
	require.NoError(t, os.WriteFile(path, nil, 0700))
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(t, err)
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x1200a9;;;" + user.User.Sid.String() + ")(A;;0x1200a9;;;WD)")
	require.NoError(t, err)
	dacl, _, err := sd.DACL()
	require.NoError(t, err)
	require.NoError(t, windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil))
	require.ErrorContains(t, filesystem.CheckRights(path, false), "other users/groups")
}
