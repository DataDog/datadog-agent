// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package daemon

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v7"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client"
)

const (
	linuxInstallerBinary   = "datadog-installer"
	windowsInstallerBinary = `C:\Program Files\Datadog\Datadog Agent\bin\datadog-installer.exe`
)

type executor interface {
	Execute(command string, options ...client.ExecuteOption) (string, error)
}

// Client drives the installer daemon of a remote Linux or Windows host through its CLI.
type Client struct {
	t         func() *testing.T
	host      executor
	osFamily  e2eos.Family
	osFlavor  e2eos.Flavor
	osVersion string
	// installerBinary overrides the OS default installer binary when set.
	installerBinary string
}

const (
	pidReadTries         = 10
	pidReadInterval      = time.Second
	restartTries         = 30
	restartInterval      = 15 * time.Second
	downloadTries        = 3
	downloadInterval     = 30 * time.Second
	legacyStatusTries    = 30
	legacyStatusInterval = time.Second
)

// ClientOption changes how a Client reaches the installer.
type ClientOption func(*Client)

// WithInstallerBinary runs the installer from path instead of the default install location.
func WithInstallerBinary(path string) ClientOption {
	return func(c *Client) { c.installerBinary = path }
}

// NewClient returns a Client for the installer daemon of host. t is called on every use so the
// client follows the current test of a suite.
func NewClient(t func() *testing.T, host *components.RemoteHost, opts ...ClientOption) *Client {
	c := &Client{
		t:         t,
		host:      host,
		osFamily:  host.OSFamily,
		osFlavor:  host.OSFlavor,
		osVersion: host.OSVersion,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// installerCommand returns the command that starts the installer binary on the host.
func (c *Client) installerCommand() (string, error) {
	switch c.osFamily {
	case e2eos.LinuxFamily:
		binary := linuxInstallerBinary
		if c.installerBinary != "" {
			binary = c.installerBinary
		}
		return "sudo " + binary, nil
	case e2eos.WindowsFamily:
		binary := windowsInstallerBinary
		if c.installerBinary != "" {
			binary = c.installerBinary
		}
		return fmt.Sprintf(`& "%s"`, binary), nil
	default:
		return "", fmt.Errorf("unsupported OS family: %v", c.osFamily)
	}
}

// Option changes how a single daemon command runs.
type Option func(*options)

type options struct {
	restartWait   bool
	restartBudget []RestartOption
	ignoreEOF     bool
	env           map[string]string
}

// WithRestartWait makes the call return only once the daemon has restarted after the command.
func WithRestartWait(opts ...RestartOption) Option {
	return func(o *options) {
		o.restartWait = true
		o.restartBudget = opts
	}
}

// WithIgnoreEOF treats an EOF from the daemon as success. Installers before 7.68 close the
// connection, instead of answering, on commands that restart the daemon.
func WithIgnoreEOF() Option {
	return func(o *options) { o.ignoreEOF = true }
}

func buildOptions(opts []Option) options {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// SetCatalog sends the catalog the daemon picks package URLs from.
func (c *Client) SetCatalog(catalog Catalog, opts ...Option) (string, error) {
	serializedCatalog, err := json.Marshal(catalog)
	if err != nil {
		return "", err
	}
	return c.Run("set-catalog", []string{string(serializedCatalog)}, opts...)
}

// StartExperiment starts an update experiment of pkg to version. Download and extraction errors
// happen before any state change, so the command is retried on them.
func (c *Client) StartExperiment(pkg, version string, opts ...Option) (string, error) {
	var output string
	err := c.retry(func() error {
		var err error
		output, err = c.Run("start-experiment", []string{pkg, version}, opts...)
		if err != nil && !isDownloadOrExtractError(err) {
			return backoff.Permanent(err)
		}
		return err
	}, backoff.WithMaxTries(downloadTries), backoff.WithBackOff(backoff.NewConstantBackOff(downloadInterval)))
	return output, err
}

func isDownloadOrExtractError(err error) bool {
	return strings.Contains(err.Error(), "could not download package:") ||
		strings.Contains(err.Error(), "could not extract package layer:") ||
		strings.Contains(err.Error(), "could not extract package config layer:")
}

// PromoteExperiment promotes the update experiment of pkg.
func (c *Client) PromoteExperiment(pkg string, opts ...Option) (string, error) {
	return c.Run("promote-experiment", []string{pkg}, opts...)
}

// StopExperiment stops the update experiment of pkg.
func (c *Client) StopExperiment(pkg string, opts ...Option) (string, error) {
	return c.Run("stop-experiment", []string{pkg}, opts...)
}

// Run runs `daemon <command> <args...>` once the daemon answers rc-status. Each argument reaches
// the daemon byte for byte.
func (c *Client) Run(command string, args []string, opts ...Option) (string, error) {
	o := buildOptions(opts)
	if !o.restartWait {
		return c.run(command, args, o)
	}
	budget, err := buildRestartBudget(o.restartBudget)
	if err != nil {
		return "", err
	}
	var output string
	err = c.aroundRestart(func() error {
		var err error
		output, err = c.run(command, args, o)
		return err
	}, budget)
	if err != nil {
		return "", err
	}
	return output, nil
}

func (c *Client) run(command string, args []string, o options) (string, error) {
	baseCommand, quote, err := c.daemonCommand()
	if err != nil {
		return "", err
	}
	err = c.retry(func() error {
		_, err := c.host.Execute(baseCommand + " rc-status")
		return err
	}, backoff.WithMaxTries(10))
	if err != nil {
		return "", fmt.Errorf("error waiting for daemon to be ready: %w", err)
	}
	quotedArgs := make([]string, 0, len(args))
	for _, arg := range args {
		quotedArgs = append(quotedArgs, quote(arg))
	}
	commandWithEnv, err := c.withEnv(baseCommand, o.env)
	if err != nil {
		return "", err
	}
	output, err := c.host.Execute(fmt.Sprintf("%s %s %s", commandWithEnv, command, strings.Join(quotedArgs, " ")))
	if err != nil && o.ignoreEOF && strings.Contains(err.Error(), "EOF") {
		c.t().Logf("Ignoring EOF from daemon %s: %v", command, err)
		return output, nil
	}
	return output, err
}

// daemonCommand returns the command prefix that reaches the daemon, and the quoting its
// arguments need.
func (c *Client) daemonCommand() (string, func(string) string, error) {
	installer, err := c.installerCommand()
	if err != nil {
		return "", nil, err
	}
	baseCommand := installer + " daemon"
	if c.osFamily == e2eos.WindowsFamily {
		return baseCommand, quotePowerShellNative, nil
	}
	_, err = c.host.Execute(baseCommand + " --help")
	if err != nil {
		if !strings.Contains(err.Error(), "unknown command") {
			return "", nil, err
		}
		if c.installerBinary != "" {
			return "", nil, fmt.Errorf("installer binary %s has no daemon command: %w", c.installerBinary, err)
		}
		baseCommand = "sudo DD_BUNDLED_AGENT=installer datadog-agent daemon"
	}
	return baseCommand, quotePOSIX, nil
}

func (c *Client) retry(fn func() error, opts ...backoff.RetryOption) error {
	_, err := backoff.Retry(c.t().Context(), func() (struct{}, error) {
		return struct{}{}, fn()
	}, opts...)
	return err
}
