// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package assertions

import "github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/daemon"

// RemoteWindowsInstallerAssertions provides assertions for the Datadog Installer on Windows.
type RemoteWindowsInstallerAssertions struct {
	*RemoteWindowsBinaryAssertions
}

// Status provides assertions on the status output of the Datadog Installer.
func (d *RemoteWindowsInstallerAssertions) Status() *RemoteWindowsInstallerStatusAssertions {
	status, err := daemon.NewClient(d.context.T, d.remoteHost, daemon.WithInstallerBinary(d.binaryPath)).Status()
	d.require.NoError(err)
	return &RemoteWindowsInstallerStatusAssertions{
		RemoteWindowsInstallerAssertions: d,
		status:                           status,
	}
}

// RemoteWindowsInstallerStatusAssertions provides assertions on the status output of the Datadog Installer.
type RemoteWindowsInstallerStatusAssertions struct {
	*RemoteWindowsInstallerAssertions
	status daemon.InstallerStatus
}

// HasPackage verifies that a package is present in the status output.
func (d *RemoteWindowsInstallerStatusAssertions) HasPackage(name string) *RemoteWindowsInstallerPackageAssertions {
	d.context.T().Helper()
	d.require.Contains(d.status.Packages.States, name)
	return &RemoteWindowsInstallerPackageAssertions{
		RemoteWindowsInstallerStatusAssertions: d,
		name:                                   name,
	}
}

// RemoteWindowsInstallerPackageAssertions provides assertions on a package in the status output of the Datadog Installer.
type RemoteWindowsInstallerPackageAssertions struct {
	*RemoteWindowsInstallerStatusAssertions
	name string
}

// WithExperimentVersionEqual verifies the experiment version of a package matches what's expected.
func (d *RemoteWindowsInstallerPackageAssertions) WithExperimentVersionEqual(version string) *RemoteWindowsInstallerPackageAssertions {
	d.context.T().Helper()
	d.require.Equal(version, d.status.Packages.States[d.name].Experiment, "expected matching experiment version for package %s", d.name)
	return d
}

// WithStableVersionMatchPredicate verifies the stable version of a package by using a predicate function.
func (d *RemoteWindowsInstallerPackageAssertions) WithStableVersionMatchPredicate(predicate func(version string)) *RemoteWindowsInstallerPackageAssertions {
	d.context.T().Helper()
	predicate(d.status.Packages.States[d.name].Stable)
	return d
}

// WithExperimentVersionMatchPredicate verifies the experiment version of a package by using a predicate function.
func (d *RemoteWindowsInstallerPackageAssertions) WithExperimentVersionMatchPredicate(predicate func(version string)) *RemoteWindowsInstallerPackageAssertions {
	d.context.T().Helper()
	predicate(d.status.Packages.States[d.name].Experiment)
	return d
}

// HasConfigState asserts that a package config is present in the status output.
func (d *RemoteWindowsInstallerStatusAssertions) HasConfigState(name string) *RemoteWindowsInstallerConfigStateAssertions {
	d.context.T().Helper()
	d.require.Contains(d.status.Packages.ConfigStates, name)
	return &RemoteWindowsInstallerConfigStateAssertions{
		RemoteWindowsInstallerStatusAssertions: d,
		name:                                   name,
	}
}

// RemoteWindowsInstallerConfigStateAssertions provides assertions on a package's config state in the status output.
type RemoteWindowsInstallerConfigStateAssertions struct {
	*RemoteWindowsInstallerStatusAssertions
	name string
}

// WithStableConfigEqual asserts the stable config of a package matches what's expected.
func (d *RemoteWindowsInstallerConfigStateAssertions) WithStableConfigEqual(config string) *RemoteWindowsInstallerConfigStateAssertions {
	d.context.T().Helper()
	d.require.Equal(config, d.status.Packages.ConfigStates[d.name].Stable, "expected matching stable config for package %s", d.name)
	return d
}

// WithExperimentConfigEqual asserts the experiment config of a package matches
func (d *RemoteWindowsInstallerConfigStateAssertions) WithExperimentConfigEqual(config string) *RemoteWindowsInstallerConfigStateAssertions {
	d.context.T().Helper()
	d.require.Equal(config, d.status.Packages.ConfigStates[d.name].Experiment, "expected matching experiment config for package %s", d.name)
	return d
}
