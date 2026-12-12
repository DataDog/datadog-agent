// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2018-present Datadog, Inc.

//go:build windows

package secretsimpl

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"syscall"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/DataDog/datadog-agent/pkg/util/winutil"
)

const ddAgentServiceName = "datadogagent"

// commandContext sets up an exec.Cmd for running with a context
func commandContext(ctx context.Context, name string, arg ...string) (*exec.Cmd, func(), error) {
	cmd := exec.CommandContext(ctx, name, arg...)
	done := func() {}
	localSystem, err := winutil.GetLocalSystemSID()
	if err != nil {
		return nil, nil, fmt.Errorf("could not query Local System SID: %s", err)
	}
	defer windows.FreeSid(localSystem)

	currentUser, err := winutil.GetSidFromUser()
	if err != nil {
		return nil, nil, fmt.Errorf("could not get SID for current user: %s", err)
	}

	// If we are running as Local System we need to "sandbox" execution to "ddagentuser"
	if currentUser.Equals(localSystem) {
		// Retrieve token from the running Datadog Agent service
		token, err := getDDAgentServiceToken()
		if err != nil {
			return nil, nil, err
		}

		done = func() {
			defer windows.CloseHandle(windows.Handle(token))
		}

		// Configure the token to run with
		cmd.SysProcAttr = &syscall.SysProcAttr{Token: syscall.Token(token)}
	}

	return cmd, done, nil
}

// runCommand opens the backend image as the same user that will execute it.
// CreateProcessAsUser (used by exec.Cmd with a Token) otherwise opens the image
// as the caller, which can be SYSTEM even when only the Agent user has access.
func runCommand(cmd *exec.Cmd) error {
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Token == 0 {
		return cmd.Run()
	}

	if err := startCommandAsUser(cmd); err != nil {
		// Reverting impersonation can fail after Start succeeded. Reap the child
		// and its IO goroutines before returning that error.
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		return err
	}
	return cmd.Wait()
}

func startCommandAsUser(cmd *exec.Cmd) error {
	var token windows.Token
	if err := windows.DuplicateTokenEx(windows.Token(cmd.SysProcAttr.Token), windows.TOKEN_IMPERSONATE|windows.TOKEN_QUERY,
		nil, windows.SecurityImpersonation, windows.TokenImpersonation, &token); err != nil {
		return fmt.Errorf("could not duplicate secret backend impersonation token: %w", err)
	}
	defer token.Close()

	started := make(chan error)
	go func() {
		// Impersonation is thread-local. Use a dedicated goroutine so that if
		// RevertToSelf fails, exiting without UnlockOSThread destroys the thread
		// instead of returning an impersonated thread to the runtime's pool.
		runtime.LockOSThread()
		if err := windows.SetThreadToken(nil, token); err != nil {
			runtime.UnlockOSThread()
			started <- fmt.Errorf("could not impersonate secret backend user: %w", err)
			return
		}
		err := cmd.Start()
		if revertErr := windows.RevertToSelf(); revertErr != nil {
			started <- errors.Join(err, fmt.Errorf("could not revert secret backend impersonation: %w", revertErr))
			return
		}
		runtime.UnlockOSThread()
		started <- err
	}()
	return <-started
}

// getDDAgentServiceToken retrieves token from the running Datadog Agent service
func getDDAgentServiceToken() (windows.Token, error) {
	var token, duplicatedToken windows.Token
	pid, err := getServicePid(ddAgentServiceName)
	if err != nil {
		return windows.Token(0), fmt.Errorf("could not get pid of %s service: %s", ddAgentServiceName, err)
	}

	procHandle, err := windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION, false, pid)
	if err != nil {
		return windows.Token(0), fmt.Errorf("could not get pid of %s service: %s", ddAgentServiceName, err)
	}

	defer windows.CloseHandle(procHandle)

	if err = windows.OpenProcessToken(procHandle, windows.TOKEN_ALL_ACCESS, &token); err != nil {
		return windows.Token(0), err
	}

	defer windows.CloseHandle(windows.Handle(token))

	if err := windows.DuplicateTokenEx(token, windows.MAXIMUM_ALLOWED, nil, windows.SecurityDelegation, windows.TokenPrimary, &duplicatedToken); err != nil {
		return windows.Token(0), fmt.Errorf("error duplicating %s service token: %s", ddAgentServiceName, err)
	}

	return duplicatedToken, nil
}

// getServicePid gets the PID of a running service
func getServicePid(serviceName string) (uint32, error) {
	h, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return 0, fmt.Errorf("could not connect to SCM: %s", err)
	}

	m := &mgr.Mgr{Handle: h}
	defer m.Disconnect()

	utf16ServiceName, err := syscall.UTF16PtrFromString(serviceName)
	if err != nil {
		return 0, fmt.Errorf("invalid service name %s: %v", serviceName, err)
	}
	hSvc, err := windows.OpenService(m.Handle, utf16ServiceName, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return 0, fmt.Errorf("could not access service %s: %v", serviceName, err)
	}

	service := &mgr.Service{Name: serviceName, Handle: hSvc}
	defer service.Close()
	status, err := service.Query()
	if err != nil {
		return 0, fmt.Errorf("could not query service %s: %v", serviceName, err)
	}
	return status.ProcessId, nil
}
