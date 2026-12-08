// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package daemon

import (
	"encoding/json"
	"fmt"

	"github.com/cenkalti/backoff/v7"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
)

const legacyDaemonSocket = "/opt/datadog-packages/run/installer.sock"

// RemoteConfigStatus returns the daemon's `rc-status`.
func (c *Client) RemoteConfigStatus() (RemoteConfigState, error) {
	status, err := c.Run("rc-status", nil)
	if err != nil {
		return RemoteConfigState{}, err
	}
	var remoteConfigState RemoteConfigState
	err = json.Unmarshal([]byte(status), &remoteConfigState)
	if err != nil {
		return RemoteConfigState{}, err
	}
	return remoteConfigState, nil
}

// RemoteConfigStatusPackage returns the `rc-status` entry of pkg.
func (c *Client) RemoteConfigStatusPackage(pkg string) (RemoteConfigStatePackage, error) {
	status, err := c.RemoteConfigStatus()
	if err != nil {
		return RemoteConfigStatePackage{}, err
	}
	for _, p := range status.Packages {
		if p.Package == pkg {
			return p, nil
		}
	}
	return RemoteConfigStatePackage{}, fmt.Errorf("package %s not found", pkg)
}

// Status returns `datadog-installer status --json`. On Linux, installers too old to support it
// are read from the daemon's /status socket endpoint instead.
func (c *Client) Status() (InstallerStatus, error) {
	var command string
	switch c.osFamily {
	case e2eos.LinuxFamily:
		command = "sudo datadog-installer status --json"
	case e2eos.WindowsFamily:
		command = fmt.Sprintf(`& "%s" status --json`, windowsInstallerBinary)
	default:
		return InstallerStatus{}, fmt.Errorf("unsupported OS family: %v", c.osFamily)
	}
	var status InstallerStatus
	response, err := c.host.Execute(command)
	if err == nil {
		err = json.Unmarshal([]byte(response), &status)
	}
	if err == nil {
		return status, nil
	}
	if c.osFamily != e2eos.LinuxFamily {
		return InstallerStatus{}, err
	}
	c.t().Logf("Failed to get installer status, trying legacy format (err is %v)", err)
	return c.legacyStatus()
}

func (c *Client) legacyStatus() (InstallerStatus, error) {
	var response string
	err := c.retry(func() error {
		var err error
		response, err = c.host.Execute(fmt.Sprintf(
			"sudo curl -s --unix-socket %s -H 'Content-Type: application/json' -H 'Accept: application/json' http://daemon/status",
			legacyDaemonSocket,
		))
		return err
	}, backoff.WithMaxTries(c.timing.legacyStatusTries), backoff.WithBackOff(backoff.NewConstantBackOff(c.timing.legacyStatusBackoff)))
	if err != nil {
		journal, _ := c.host.Execute("sudo journalctl -xeu datadog-agent-installer")
		journalExp, _ := c.host.Execute("sudo journalctl -xeu datadog-agent-installer-exp")
		return InstallerStatus{}, fmt.Errorf("failed to get installer status: %w\n\n%s\n\n%s", err, journal, journalExp)
	}
	var statusLegacy InstallerStatusLegacy
	if err := json.Unmarshal([]byte(response), &statusLegacy); err != nil {
		return InstallerStatus{}, err
	}
	return statusLegacy.toInstallerStatus(), nil
}

func (s InstallerStatusLegacy) toInstallerStatus() InstallerStatus {
	status := InstallerStatus{
		Version: s.Version,
		Packages: PackageStatus{
			States: make(map[string]StableExperimentStatus),
		},
	}
	for name, pkg := range s.Packages {
		version := pkg.Version
		if pkg.LegacyVersionStable != "" || pkg.LegacyVersionExperiment != "" {
			version = StableExperimentStatus{Stable: pkg.LegacyVersionStable, Experiment: pkg.LegacyVersionExperiment}
		}
		status.Packages.States[name] = version
	}
	return status
}
