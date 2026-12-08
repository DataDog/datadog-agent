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

	"github.com/cenkalti/backoff/v7"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
)

var errDaemonNotRunning = errors.New("daemon is not running")

// daemonProcess identifies one run of the daemon. Windows promptly reuses freed PIDs, so there the
// process start time tells a restarted daemon from the original one; on Linux it stays zero.
type daemonProcess struct {
	pid       int
	startTime int64
}

// restartTracker decides whether the daemon restarted since before, from successive observations.
type restartTracker struct {
	before      daemonProcess
	seenStopped bool
}

func (r *restartTracker) observeStopped() {
	r.seenStopped = true
}

func (r *restartTracker) restarted(current daemonProcess) bool {
	return r.seenStopped || current != r.before
}

func (c *Client) waitForRestart(before daemonProcess) error {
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
			return fmt.Errorf("daemon PID %d is still running and was never seen stopped", current.pid)
		}
		return nil
	}, backoff.WithMaxTries(c.timing.restartTries), backoff.WithBackOff(backoff.NewConstantBackOff(c.timing.restartInterval)))
}

func (c *Client) daemonProcess() (daemonProcess, error) {
	pid, err := c.daemonPID()
	if err != nil {
		return daemonProcess{}, err
	}
	startTime, err := c.processStartTime(pid)
	if err != nil {
		return daemonProcess{}, err
	}
	return daemonProcess{pid: pid, startTime: startTime}, nil
}

// daemonProcessComparedTo reads the start time only when the PID did not change, so a process
// that exits between the two reads cannot fail an already detected restart.
func (c *Client) daemonProcessComparedTo(before daemonProcess) (daemonProcess, error) {
	pid, err := c.daemonPID()
	if err != nil {
		return daemonProcess{}, err
	}
	if pid != before.pid {
		return daemonProcess{pid: pid}, nil
	}
	startTime, err := c.processStartTime(pid)
	if err != nil {
		return daemonProcess{}, err
	}
	return daemonProcess{pid: pid, startTime: startTime}, nil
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
