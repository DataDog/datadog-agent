// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package daemon

import (
	"cmp"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v7"
	"golang.org/x/crypto/nacl/box"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client"
)

type executor interface {
	Execute(command string, options ...client.ExecuteOption) (string, error)
}

// Client runs `datadog-installer daemon` commands on a remote Linux or Windows host.
type Client struct {
	t               func() *testing.T
	host            executor
	osFamily        e2eos.Family
	osFlavor        e2eos.Flavor
	osVersion       string
	installerBinary string
	executeOptions  []client.ExecuteOption
	ignoreEOF       bool
}

// NewClient returns a Client for host. t is called on every use so the client follows the
// current test of a suite.
func NewClient(t func() *testing.T, host *components.RemoteHost, opts ...ClientOption) *Client {
	c := &Client{t: t, host: host, osFamily: host.OSFamily, osFlavor: host.OSFlavor, osVersion: host.OSVersion}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// ClientOption changes how a Client reaches the daemon.
type ClientOption func(*Client)

// WithInstallerBinary runs the installer from path instead of its default install location.
func WithInstallerBinary(path string) ClientOption {
	return func(c *Client) { c.installerBinary = path }
}

// WithEnv sets environment variables on every daemon command. sudo drops them on Linux.
func WithEnv(env map[string]string) ClientOption {
	return func(c *Client) { c.executeOptions = append(c.executeOptions, client.WithEnvVariables(env)) }
}

// WithIgnoreEOF treats an EOF from the daemon as success. Installers before 7.68 close the
// connection, instead of answering, on commands that restart the daemon.
func WithIgnoreEOF() ClientOption {
	return func(c *Client) { c.ignoreEOF = true }
}

// Option changes how a single daemon command runs.
type Option func(*options)

type options struct {
	restartWait bool
}

// WithRestartWait makes the command return only once the daemon has restarted.
func WithRestartWait() Option {
	return func(o *options) { o.restartWait = true }
}

// SetCatalog sends the catalog the daemon picks package URLs from.
func (c *Client) SetCatalog(catalog Catalog) error {
	serializedCatalog, err := json.Marshal(catalog)
	if err != nil {
		return err
	}
	return c.Run("set-catalog", []string{string(serializedCatalog)})
}

// StartExperiment starts an update experiment of pkg to version. Download and extraction errors
// happen before any state change, so the command is retried on them.
func (c *Client) StartExperiment(pkg, version string, opts ...Option) error {
	return c.retry(func() error {
		err := c.Run("start-experiment", []string{pkg, version}, opts...)
		if err != nil && !strings.Contains(err.Error(), "could not download package:") &&
			!strings.Contains(err.Error(), "could not extract package layer:") &&
			!strings.Contains(err.Error(), "could not extract package config layer:") {
			return backoff.Permanent(err)
		}
		return err
	}, backoff.WithMaxTries(3), backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second)))
}

// PromoteExperiment promotes the update experiment of pkg.
func (c *Client) PromoteExperiment(pkg string, opts ...Option) error {
	return c.Run("promote-experiment", []string{pkg}, opts...)
}

// StopExperiment stops the update experiment of pkg.
func (c *Client) StopExperiment(pkg string, opts ...Option) error {
	return c.Run("stop-experiment", []string{pkg}, opts...)
}

// StartConfigExperiment starts a config experiment of pkg. Each secret is encrypted with the
// daemon's rc-status public key before it leaves the test runner.
func (c *Client) StartConfigExperiment(pkg string, operations ConfigOperations, secrets map[string]string, opts ...Option) error {
	rawOperations, err := json.Marshal(operations)
	if err != nil {
		return err
	}
	args := []string{pkg, string(rawOperations)}
	if len(secrets) > 0 {
		publicKey, err := c.secretsPublicKey()
		if err != nil {
			return err
		}
		for key, secret := range secrets {
			encryptedSecret, err := box.SealAnonymous(nil, []byte(secret), publicKey, rand.Reader)
			if err != nil {
				return fmt.Errorf("error encrypting secret: %w", err)
			}
			args = append(args, fmt.Sprintf("--secret=%s=%s", key, base64.StdEncoding.EncodeToString(encryptedSecret)))
		}
	}
	return c.Run("start-config-experiment", args, opts...)
}

// PromoteConfigExperiment promotes the config experiment of pkg.
func (c *Client) PromoteConfigExperiment(pkg string, opts ...Option) error {
	return c.Run("promote-config-experiment", []string{pkg}, opts...)
}

// StopConfigExperiment stops the config experiment of pkg.
func (c *Client) StopConfigExperiment(pkg string, opts ...Option) error {
	return c.Run("stop-config-experiment", []string{pkg}, opts...)
}

func (c *Client) secretsPublicKey() (*[32]byte, error) {
	rcStatus, err := c.RemoteConfigStatus()
	if err != nil {
		return nil, fmt.Errorf("error getting remote config status: %w", err)
	}
	publicKey, err := base64.StdEncoding.DecodeString(rcStatus.SecretsPubKey)
	if err != nil {
		return nil, fmt.Errorf("error decoding secrets public key: %w", err)
	}
	if len(publicKey) != 32 {
		return nil, fmt.Errorf("unexpected public key length: got %d, want 32", len(publicKey))
	}
	var pk [32]byte
	copy(pk[:], publicKey)
	return &pk, nil
}

// RemoteConfigStatus returns the daemon's `rc-status`.
func (c *Client) RemoteConfigStatus() (RemoteConfigState, error) {
	output, err := c.run("rc-status", nil)
	if err != nil {
		return RemoteConfigState{}, err
	}
	var state RemoteConfigState
	err = json.Unmarshal([]byte(output), &state)
	return state, err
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

// Run runs `daemon <command> <args...>` once the daemon answers rc-status. Each argument reaches
// the daemon byte for byte.
func (c *Client) Run(command string, args []string, opts ...Option) error {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	if !o.restartWait {
		_, err := c.run(command, args)
		return err
	}
	return c.aroundRestart(func() error {
		_, err := c.run(command, args)
		return err
	})
}

func (c *Client) run(command string, args []string) (string, error) {
	baseCommand, quote, err := c.daemonCommand()
	if err != nil {
		return "", err
	}
	err = c.retry(func() error {
		_, err := c.host.Execute(baseCommand+" rc-status", c.executeOptions...)
		return err
	}, backoff.WithMaxTries(10))
	if err != nil {
		return "", fmt.Errorf("error waiting for daemon to be ready: %w", err)
	}
	quotedArgs := make([]string, 0, len(args))
	for _, arg := range args {
		quotedArgs = append(quotedArgs, quote(arg))
	}
	output, err := c.host.Execute(fmt.Sprintf("%s %s %s", baseCommand, command, strings.Join(quotedArgs, " ")), c.executeOptions...)
	if err != nil && c.ignoreEOF && strings.Contains(err.Error(), "EOF") {
		c.t().Logf("Ignoring EOF from daemon %s: %v", command, err)
		return output, nil
	}
	return output, err
}

func (c *Client) daemonCommand() (string, func(string) string, error) {
	switch c.osFamily {
	case e2eos.LinuxFamily:
		baseCommand := fmt.Sprintf("sudo %s daemon", cmp.Or(c.installerBinary, "datadog-installer"))
		_, err := c.host.Execute(baseCommand + " --help")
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
	case e2eos.WindowsFamily:
		return fmt.Sprintf(`& "%s" daemon`, cmp.Or(c.installerBinary, `C:\Program Files\Datadog\Datadog Agent\bin\datadog-installer.exe`)), quotePowerShellNative, nil
	default:
		return "", nil, fmt.Errorf("unsupported OS family: %v", c.osFamily)
	}
}

func (c *Client) aroundRestart(command func() error) error {
	var originalPID int
	err := c.retry(func() error {
		var err error
		originalPID, err = c.daemonPID()
		return err
	}, backoff.WithMaxTries(10), backoff.WithBackOff(backoff.NewConstantBackOff(time.Second)))
	if err != nil {
		return err
	}
	if err := command(); err != nil {
		return err
	}
	// Windows promptly reuses freed PIDs, so the restarted daemon can get its
	// original PID back; having seen it stopped also proves the restart.
	daemonStopped := false
	err = c.retry(func() error {
		newPID, err := c.daemonPID()
		if errors.Is(err, errDaemonNotRunning) {
			daemonStopped = true
		}
		if err != nil {
			return err
		}
		if newPID == originalPID && !daemonStopped {
			return fmt.Errorf("daemon PID %d is still running and was never seen stopped", newPID)
		}
		return nil
	}, backoff.WithMaxTries(30), backoff.WithBackOff(backoff.NewConstantBackOff(15*time.Second)))
	if err != nil {
		return fmt.Errorf("error waiting for daemon to restart: %w", err)
	}
	return nil
}

// WaitForStop runs action, then polls the daemon up to tries times, interval apart, until it is
// seen stopped or another process runs it. It does not wait for the daemon to run again.
func (c *Client) WaitForStop(action func(), tries int, interval time.Duration) error {
	if tries <= 0 || interval <= 0 {
		return fmt.Errorf("invalid stop wait budget: %d tries %s apart, both must be positive", tries, interval)
	}
	before, err := c.daemonProcess()
	if err != nil {
		return err
	}
	action()
	err = c.retry(func() error {
		stopped, err := c.stoppedOrReplaced(before)
		if err == nil && !stopped {
			err = fmt.Errorf("daemon PID %d is still running", before.pid)
		}
		return err
	}, backoff.WithMaxTries(uint(tries)), backoff.WithBackOff(backoff.NewConstantBackOff(interval)), backoff.WithMaxElapsedTime(0))
	if err != nil {
		return fmt.Errorf("error waiting for daemon to stop: %w", err)
	}
	return nil
}

// CheckNoRestart runs action, then fails unless the process that ran the daemon before it still does.
func (c *Client) CheckNoRestart(action func()) error {
	before, err := c.daemonProcess()
	if err != nil {
		return err
	}
	action()
	stopped, err := c.stoppedOrReplaced(before)
	if err != nil {
		return err
	}
	if stopped {
		return fmt.Errorf("daemon restarted: PID %d started at %d no longer runs it", before.pid, before.startTime)
	}
	return nil
}

// daemonProcess identifies one run of the daemon. Windows promptly reuses freed PIDs, so there the
// start time tells a restarted daemon from the original one.
type daemonProcess struct {
	pid       int
	startTime int64
}

func (c *Client) daemonProcess() (daemonProcess, error) {
	pid, err := c.daemonPID()
	if err != nil {
		return daemonProcess{}, err
	}
	startTime, err := c.processStartTime(pid)
	return daemonProcess{pid: pid, startTime: startTime}, err
}

func (c *Client) stoppedOrReplaced(before daemonProcess) (bool, error) {
	pid, err := c.daemonPID()
	if errors.Is(err, errDaemonNotRunning) {
		return true, nil
	}
	if err != nil || pid != before.pid {
		return err == nil, err
	}
	startTime, err := c.processStartTime(pid)
	return startTime != before.startTime, err
}

func (c *Client) processStartTime(pid int) (int64, error) {
	if c.osFamily != e2eos.WindowsFamily {
		return 0, nil
	}
	output, err := c.host.Execute(fmt.Sprintf("(Get-Process -Id %d).StartTime.ToFileTimeUtc()", pid))
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(output), 10, 64)
}

var errDaemonNotRunning = errors.New("daemon is not running")

func (c *Client) daemonPID() (int, error) {
	var pid string
	switch c.osFamily {
	case e2eos.LinuxFamily:
		// bugfix for https://major.io/p/systemd-in-fedora-22-failed-to-restart-service-access-denied/
		if c.osFlavor == e2eos.CentOS && c.osVersion == e2eos.CentOS7.Version {
			if _, err := c.host.Execute("sudo systemctl daemon-reexec"); err != nil {
				return 0, fmt.Errorf("error reexecuting systemd: %w", err)
			}
		}
		stablePID, err := c.host.Execute(`sudo systemctl show -p MainPID datadog-agent-installer.service | cut -d= -f2`)
		experimentPID, errExp := c.host.Execute(`sudo systemctl show -p MainPID datadog-agent-installer-exp.service | cut -d= -f2`)
		if err != nil || errExp != nil {
			return 0, fmt.Errorf("error getting daemon PID: %w, %w", err, errExp)
		}
		pid = strings.TrimSpace(stablePID)
		if experimentPID = strings.TrimSpace(experimentPID); experimentPID != "0" {
			pid = experimentPID
		}
	case e2eos.WindowsFamily:
		output, err := c.host.Execute(`(Get-CimInstance Win32_Service -Filter "Name='Datadog Installer'").ProcessId`)
		if err != nil {
			return 0, err
		}
		pid = strings.TrimSpace(output)
	default:
		return 0, fmt.Errorf("unsupported OS family: %v", c.osFamily)
	}
	if pid == "0" || pid == "" {
		return 0, errDaemonNotRunning
	}
	return strconv.Atoi(pid)
}

func (c *Client) retry(fn func() error, opts ...backoff.RetryOption) error {
	_, err := backoff.Retry(c.t().Context(), func() (struct{}, error) {
		return struct{}{}, fn()
	}, opts...)
	return err
}
