// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package daemon

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
)

var errDaemonNotRunning = errors.New("daemon is not running")

// DaemonProcess identifies one run of the daemon. Windows promptly reuses freed PIDs, so there the
// process start time tells a restarted daemon from the original one; on Linux it stays zero.
type DaemonProcess struct {
	PID       int
	StartTime int64
}

// Same reports whether other is the same run of the daemon as p.
func (p DaemonProcess) Same(other DaemonProcess) bool {
	return p == other
}

// Restarted reports whether other is a later run of the daemon than p.
func (p DaemonProcess) Restarted(other DaemonProcess) bool {
	return !p.Same(other)
}

// RestartOption changes how long a restart wait polls the daemon.
type RestartOption func(*restartBudget)

type restartBudget struct {
	maxTries int
	interval time.Duration
}

// WithRestartBudget polls the daemon up to maxTries times, interval apart, instead of 30 times
// 15s apart. Both must be positive.
func WithRestartBudget(maxTries int, interval time.Duration) RestartOption {
	return func(b *restartBudget) {
		b.maxTries = maxTries
		b.interval = interval
	}
}

func (b restartBudget) pollOptions() []backoff.RetryOption {
	return []backoff.RetryOption{
		backoff.WithMaxTries(uint(b.maxTries)),
		backoff.WithBackOff(backoff.NewConstantBackOff(b.interval)),
		// The budget is the number of polls alone: backoff's default 15 minute limit would cut
		// longer budgets short.
		backoff.WithMaxElapsedTime(0),
	}
}

func buildRestartBudget(opts []RestartOption) (restartBudget, error) {
	budget := restartBudget{maxTries: restartTries, interval: restartInterval}
	for _, opt := range opts {
		opt(&budget)
	}
	if budget.maxTries <= 0 || budget.interval <= 0 {
		return restartBudget{}, fmt.Errorf("invalid restart budget: %d tries %s apart, both must be positive", budget.maxTries, budget.interval)
	}
	return budget, nil
}

// restartTracker decides whether the daemon restarted since before, from successive observations.
type restartTracker struct {
	before      DaemonProcess
	seenStopped bool
}

func (r *restartTracker) observeStopped() {
	r.seenStopped = true
}

func (r *restartTracker) restarted(current DaemonProcess) bool {
	return r.seenStopped || r.before.Restarted(current)
}

// DaemonProcess returns the running daemon, waiting up to 10s for it to run.
func (c *Client) DaemonProcess() (DaemonProcess, error) {
	var process DaemonProcess
	err := c.retry(func() error {
		var err error
		process, err = c.daemonProcess()
		return err
	}, backoff.WithMaxTries(pidReadTries), backoff.WithBackOff(backoff.NewConstantBackOff(pidReadInterval)))
	return process, err
}

// WaitForRestart runs action, which may be nil, then polls until a daemon is running again and it is
// either another process than before the action (PID or Windows start time differ) or the
// original was seen stopped in between. A daemon that stops and stays stopped never ends the wait.
func (c *Client) WaitForRestart(action func(), opts ...RestartOption) error {
	budget, err := buildRestartBudget(opts)
	if err != nil {
		return err
	}
	return c.aroundRestart(func() error {
		if action != nil {
			action()
		}
		return nil
	}, budget)
}

// WaitForStop runs action, which may be nil, then polls until the daemon is seen stopped (no
// service, or no main PID) or another process than before the action is running (PID or Windows
// start time differ). It does not wait for the daemon to run again.
func (c *Client) WaitForStop(action func(), opts ...RestartOption) error {
	budget, err := buildRestartBudget(opts)
	if err != nil {
		return err
	}
	before, err := c.DaemonProcess()
	if err != nil {
		return err
	}
	if action != nil {
		action()
	}
	err = c.retry(func() error {
		current, err := c.daemonProcessComparedTo(before)
		if errors.Is(err, errDaemonNotRunning) {
			return nil
		}
		if err != nil {
			return err
		}
		if before.Same(current) {
			return fmt.Errorf("daemon PID %d is still running", current.PID)
		}
		return nil
	}, budget.pollOptions()...)
	if err != nil {
		return fmt.Errorf("error waiting for daemon to stop: %w", err)
	}
	return nil
}

// CheckNoRestart runs action, then fails if the daemon is no longer the same run as before it.
func (c *Client) CheckNoRestart(action func()) error {
	before, err := c.DaemonProcess()
	if err != nil {
		return err
	}
	if action != nil {
		action()
	}
	tracker := restartTracker{before: before}
	current, err := c.daemonProcessComparedTo(before)
	if errors.Is(err, errDaemonNotRunning) {
		tracker.observeStopped()
	} else if err != nil {
		return err
	}
	if tracker.restarted(current) {
		return fmt.Errorf("daemon restarted: was PID %d started at %d, now PID %d started at %d (stopped: %t)",
			before.PID, before.StartTime, current.PID, current.StartTime, tracker.seenStopped)
	}
	return nil
}

// aroundRestart runs action and waits for the daemon to restart, unless action fails.
func (c *Client) aroundRestart(action func() error, budget restartBudget) error {
	before, err := c.DaemonProcess()
	if err != nil {
		return err
	}
	if err := action(); err != nil {
		return err
	}
	if err := c.waitForRestart(before, budget); err != nil {
		return fmt.Errorf("error waiting for daemon to restart: %w", err)
	}
	return nil
}

func (c *Client) waitForRestart(before DaemonProcess, budget restartBudget) error {
	tracker := restartTracker{before: before}
	return c.retry(func() error {
		current, err := c.daemonProcessComparedTo(before)
		if errors.Is(err, errDaemonNotRunning) {
			tracker.observeStopped()
		}
		if err != nil {
			return err
		}
		if !tracker.restarted(current) {
			return fmt.Errorf("daemon PID %d is still running and was never seen stopped", current.PID)
		}
		return nil
	}, budget.pollOptions()...)
}

func (c *Client) daemonProcess() (DaemonProcess, error) {
	pid, err := c.daemonPID()
	if err != nil {
		return DaemonProcess{}, err
	}
	startTime, err := c.processStartTime(pid)
	if err != nil {
		return DaemonProcess{}, err
	}
	return DaemonProcess{PID: pid, StartTime: startTime}, nil
}

// daemonProcessComparedTo reads the start time only when the PID did not change, so a process
// that exits between the two reads cannot fail an already detected restart.
func (c *Client) daemonProcessComparedTo(before DaemonProcess) (DaemonProcess, error) {
	pid, err := c.daemonPID()
	if err != nil {
		return DaemonProcess{}, err
	}
	if pid != before.PID {
		return DaemonProcess{PID: pid}, nil
	}
	startTime, err := c.processStartTime(pid)
	if err != nil {
		return DaemonProcess{}, err
	}
	return DaemonProcess{PID: pid, StartTime: startTime}, nil
}

func (c *Client) daemonPID() (int, error) {
	var pid string
	var err error
	switch c.osFamily {
	case e2eos.LinuxFamily:
		// bugfix for https://major.io/p/systemd-in-fedora-22-failed-to-restart-service-access-denied/
		if c.osFlavor == e2eos.CentOS && c.osVersion == e2eos.CentOS7.Version {
			_, err := c.host.Execute("sudo systemctl daemon-reexec")
			if err != nil {
				return 0, fmt.Errorf("error reexecuting systemd: %w", err)
			}
		}
		pid, err = c.host.Execute(`sudo systemctl show -p MainPID datadog-agent-installer.service | cut -d= -f2`)
		pidExp, errExp := c.host.Execute(`sudo systemctl show -p MainPID datadog-agent-installer-exp.service | cut -d= -f2`)
		pid = strings.TrimSpace(pid)
		pidExp = strings.TrimSpace(pidExp)
		if err != nil || errExp != nil {
			return 0, fmt.Errorf("error getting daemon PID: %w, %w", err, errExp)
		}
		if pidExp != "0" {
			pid = pidExp
		}
	case e2eos.WindowsFamily:
		pid, err = c.host.Execute(`(Get-CimInstance Win32_Service -Filter "Name='Datadog Installer'").ProcessId`)
		pid = strings.TrimSpace(pid)
	default:
		return 0, fmt.Errorf("unsupported OS family: %v", c.osFamily)
	}
	if err != nil {
		return 0, err
	}
	if pid == "0" || pid == "" {
		return 0, errDaemonNotRunning
	}
	return strconv.Atoi(pid)
}

func (c *Client) processStartTime(pid int) (int64, error) {
	if c.osFamily != e2eos.WindowsFamily {
		return 0, nil
	}
	out, err := c.host.Execute(fmt.Sprintf("(Get-Process -Id %d).StartTime.ToFileTimeUtc()", pid))
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(out), 10, 64)
}
