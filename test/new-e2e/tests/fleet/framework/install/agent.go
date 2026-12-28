// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package install

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/packages"
)

// Option configures how Agent installs the Agent.
type Option func(*params)

type params struct {
	remoteUpdates        bool
	remoteConfig         bool
	stablePackages       bool
	stablePackageVersion *string
	stagingPackages      string
	pipelineID           string
	otelCollectorEnabled bool
}

// WithRemoteUpdates enables remote updates.
func WithRemoteUpdates() Option {
	return func(p *params) {
		p.remoteUpdates = true
	}
}

// WithRemoteConfig points the Agent and the installer daemon at the environment's fakeintake for
// Remote Config, which a host provisioned with ec2.WithoutAgent() does not get. macOS only.
func WithRemoteConfig() Option {
	return func(p *params) {
		p.remoteConfig = true
	}
}

// WithStablePackages uses the stable packages.
func WithStablePackages() Option {
	return func(p *params) {
		p.stablePackages = true
	}
}

// WithStablePackageVersion installs an exact released Agent package version, with an optional v
// prefix and package revision. It cannot be combined with staging packages.
func WithStablePackageVersion(version string) Option {
	return func(p *params) {
		p.stablePackages = true
		p.stablePackageVersion = &version
	}
}

// WithStagingPackages uses the staging packages.
func WithStagingPackages(version string) Option {
	return func(p *params) {
		p.stagingPackages = version
	}
}

// WithOTelCollectorEnabled installs the DDOT extension along with the Agent.
func WithOTelCollectorEnabled() Option {
	return func(p *params) {
		p.otelCollectorEnabled = true
	}
}

// Agent installs the Agent on the environment's host and fails the test if it cannot.
func Agent(t *testing.T, env *environments.Host, options ...Option) {
	params, err := resolveParams(options...)
	require.NoError(t, err)
	host := env.RemoteHost
	switch host.OSFamily {
	case e2eos.LinuxFamily:
		err = agentLinux(t, host, params)
	case e2eos.WindowsFamily:
		err = agentWindows(host, params)
	case e2eos.MacOSFamily:
		err = agentMacOS(env, params)
	default:
		err = fmt.Errorf("unsupported OS family: %v", host.OSFamily)
	}
	require.NoError(t, err)
}

// Uninstall removes the Agent from the environment's host and fails the test if it is still installed.
func Uninstall(t *testing.T, env *environments.Host) {
	var err error
	switch env.RemoteHost.OSFamily {
	case e2eos.LinuxFamily:
		err = uninstallLinux(t, env.RemoteHost)
	case e2eos.WindowsFamily:
		err = uninstallWindows(t, env.RemoteHost)
	default:
		err = fmt.Errorf("unsupported OS family: %v", env.RemoteHost.OSFamily)
	}
	require.NoError(t, err)
}

var stablePackageVersionPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[1-9][0-9]*)?$`)

func resolveParams(options ...Option) (*params, error) {
	// E2E_PIPELINE_ID is read directly: packages.PipelineID() loads the runner profile, which can panic during package init.
	p := params{pipelineID: os.Getenv("E2E_PIPELINE_ID")}
	for _, option := range options {
		option(&p)
	}
	if p.stablePackageVersion != nil {
		if p.stagingPackages != "" {
			return nil, errors.New("an exact stable package version cannot be combined with staging packages")
		}
		version := strings.TrimPrefix(*p.stablePackageVersion, "v")
		if !stablePackageVersionPattern.MatchString(version) {
			return nil, fmt.Errorf("invalid stable package version %q: expected major.minor.patch with an optional numeric package revision", *p.stablePackageVersion)
		}
		p.stablePackageVersion = &version
	}
	return &p, nil
}

func (p *params) pipelinePackages() bool {
	return !p.stablePackages && p.stagingPackages == ""
}

// pinnedStableEnvironment pins the native packages, which the Linux script resolves from the major
// and minor versions, and the OCI package, which the Windows installer takes as an exact version.
func (p *params) pinnedStableEnvironment() map[string]string {
	if p.stablePackageVersion == nil {
		return nil
	}
	version := *p.stablePackageVersion
	major, minor, _ := strings.Cut(version, ".")
	return map[string]string{
		"DD_AGENT_MAJOR_VERSION":                         major,
		"DD_AGENT_MINOR_VERSION":                         minor,
		"DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_AGENT": version,
	}
}

func (p *params) env() map[string]string {
	env := packages.Env()
	if p.remoteUpdates {
		env["DD_REMOTE_UPDATES"] = "true"
	}
	if p.otelCollectorEnabled {
		env["DD_OTELCOLLECTOR_ENABLED"] = "true"
	}
	return env
}

// commandSucceeded tells a command that ran and exited non-zero apart from one that could not run.
func commandSucceeded(_ string, err error) (bool, error) {
	var exitErr *ssh.ExitError
	if errors.As(err, &exitErr) {
		return false, nil
	}
	return err == nil, err
}
