// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package remote

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/profile"
	"github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/types"

	ncmconfig "github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/config"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

var (
	knownCiphers      []string
	knownKeyExchanges []string
	knownHostKeys     []string
)

func init() {
	supported := ssh.SupportedAlgorithms()
	insecure := ssh.InsecureAlgorithms()

	knownCiphers = slices.Concat(supported.Ciphers, insecure.Ciphers)
	knownKeyExchanges = slices.Concat(supported.KeyExchanges, insecure.KeyExchanges)
	knownHostKeys = slices.Concat(supported.HostKeys, insecure.HostKeys)
}

// SSHConnector implements Client using SSH
type SSHConnector struct {
	ipAddress string
	auth      *ncmconfig.AuthCredentials
}

var _ Connector = (*SSHConnector)(nil)

// SSHConnection implements Connection over SSH
type SSHConnection struct {
	client    *RetryingSSHClient
	ipAddress string
	prof      *profile.NCMProfile
	// verifyCache holds the raw (unvalidated) results of non-interactive verify
	// commands, keyed by command string, so profiles that share a verify command
	// don't re-run it on the device.
	verifyCache map[string]verifyResult
}

type verifyResult struct {
	result *types.CommandResult
	err    error
}

var _ Connection = (*SSHConnection)(nil)

// NewSSHConnector creates a new SSH connector for the given device configuration
func NewSSHConnector(ipAddress string, auth *ncmconfig.AuthCredentials) (Connector, error) {
	if auth.SSH != nil {
		if err := ValidateSSHConfig(auth.SSH); err != nil {
			return nil, fmt.Errorf("error validating ssh client config: %w", err)
		}
	} else {
		return nil, errors.New("missing ssh client config")
	}
	return &SSHConnector{
		ipAddress: ipAddress,
		auth:      auth,
	}, nil
}

func ConnectOverSSH(ctx context.Context, device *ncmconfig.DeviceInstance) (Connection, error) {
	c, err := NewSSHConnector(device.IPAddress, &device.Auth)
	if err != nil {
		return nil, err
	}
	return c.Connect(ctx)
}

func buildHostKeyCallback(config *ncmconfig.SSHConfig) (ssh.HostKeyCallback, error) {
	if config.KnownHostsPath != "" {
		callbackFn, err := knownhosts.New(config.KnownHostsPath)
		if err != nil {
			return nil, fmt.Errorf("error parsing known_hosts file from path: %w", err)
		}
		return callbackFn, nil
	}
	if config.InsecureSkipVerify {
		log.Warnf("SSH host key verification is disabled - connects are insecure!")
		// no-dd-sa:go-security/ssh-ignore-keys
		return ssh.InsecureIgnoreHostKey(), nil
	}
	return nil, errors.New("No SSH host key configured: set known_hosts file path or enable insecure_skip_verify")
}

func buildAuthMethods(auth ncmconfig.AuthCredentials) ([]ssh.AuthMethod, error) {
	var methods []ssh.AuthMethod

	if auth.PrivateKeyFile != "" {
		key, err := os.ReadFile(auth.PrivateKeyFile)
		if err != nil {
			return nil, fmt.Errorf("error reading private key: %s", err)
		}

		var signer ssh.Signer
		if auth.PrivateKeyPassphrase != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase(key, []byte(auth.PrivateKeyPassphrase))
		} else {
			signer, err = ssh.ParsePrivateKey(key)
		}
		if err != nil {
			return nil, fmt.Errorf("error parsing private key: %s", err)
		}
		methods = append(methods, ssh.PublicKeys(signer))
	}

	if auth.Password != "" {
		methods = append(methods, ssh.Password(auth.Password), ssh.KeyboardInteractive(func(_, _ string, _ []string, echos []bool) ([]string, error) {
			var answers []string
			for _, echo := range echos {
				// simple heuristic: if a prompt has echo=false, then it's probably a password.
				if echo {
					answers = append(answers, "")
				} else {
					answers = append(answers, auth.Password)
				}
			}
			return answers, nil
		}))
	}

	if len(methods) == 0 {
		return nil, errors.New("no SSH authentication methods configured")
	}

	return methods, nil
}

func ValidateSSHConfig(config *ncmconfig.SSHConfig) error {
	var validCiphers, validKeyExchanges, validHostKeys []string
	if config.AllowLegacyAlgorithms {
		// Log a warning about the insecure nature of algorithms, still check that it's a "valid" algorithm vs. only a safe/supported algo
		log.Warnf("checking supported SSH algorithms is disabled - this is insecure and should only be used with legacy devices in controlled environments ")
		validCiphers, validKeyExchanges, validHostKeys = knownCiphers, knownKeyExchanges, knownHostKeys
	} else {
		supported := ssh.SupportedAlgorithms()
		validCiphers, validKeyExchanges, validHostKeys = supported.Ciphers, supported.KeyExchanges, supported.HostKeys
	}
	if err := validateSupportedAlgorithms("cipher", config.Ciphers, validCiphers); err != nil {
		return err
	}
	if err := validateSupportedAlgorithms("key exchange", config.KeyExchanges, validKeyExchanges); err != nil {
		return err
	}
	if err := validateSupportedAlgorithms("host key algorithm", config.HostKeyAlgorithms, validHostKeys); err != nil {
		return err
	}
	return nil
}

func validateSupportedAlgorithms(algoType string, configuredAlgos []string, supportedAlgos []string) error {
	for _, algo := range configuredAlgos {
		if !slices.Contains(supportedAlgos, algo) {
			return fmt.Errorf("unsupported %s: %s", algoType, algo)
		}
	}
	return nil
}

// SetProfile sets the NCM profile that tells the connection what commands to run.
func (c *SSHConnection) SetProfile(profile *profile.NCMProfile) {
	c.prof = profile
}

// Connect establishes a new SSH connection to the specified IP address using the provided authentication credentials
func (c *SSHConnector) Connect(ctx context.Context) (Connection, error) {
	client, err := NewRetryingSSHClient(ctx, func(ctx context.Context) (*ssh.Client, error) {
		return connectToHost(ctx, c.ipAddress, *c.auth)
	})
	if err != nil {
		return nil, err
	}
	return &SSHConnection{
		client:    client,
		ipAddress: c.ipAddress,
	}, nil
}

func (c *SSHConnection) PushConfig(ctx context.Context, rawConfig string) (*types.PushResult, types.TypedError) {

	if c.prof == nil {
		return nil, types.WrapErrorf(types.ErrNoProfile, "no device type provided for %q", c.ipAddress)
	}
	pc := c.prof.Commands.PushConfig
	if !pc.CanPush() {
		return nil, types.WrapErrorf(types.ErrPushUnsupported, "no push commands for profile %q", c.prof.Name)
	}
	results := &types.PushResult{}
	// Copy the raw configuration to the device
	result, err := ExecuteSCP(ctx, c.client, pc.Copy, rawConfig)
	if result != nil {
		results.CopyConfig = append(results.CopyConfig, result)
	}
	if err != nil {
		return results, types.WrapErrorf(types.ErrCopyFailed, "unable to copy config to device %q: %w", c.ipAddress, err)
	}
	// Set the running configuration from the file
	result, err = c.execute(ctx, pc.SetRunning)
	if result != nil {
		results.SetRunning = append(results.SetRunning, result)
	}
	if err != nil {
		return results, types.WrapErrorf(types.ErrSetRunningFailed, "error while pushing config to device %q: %w", c.ipAddress, err)
	}
	if pc.SetStartup != nil {
		// Set the startup configuration from the running config
		result, err = c.execute(ctx, pc.SetStartup)
		if result != nil {
			results.SetStartup = append(results.SetStartup, result)
		}
		if err != nil {
			return results, types.WrapErrorf(types.ErrSetStartupFailed, "error while pushing config to device %q: %w", c.ipAddress, err)
		}
	}
	return results, nil
}

// Verify validates that the profile works as we expect it to. If the device
// couldn't be reached or the command couldn't be run, the returned error is a
// types.TypedError of type ErrCannotConnect (a retryable failure). Any other
// error means the device responded but the output did not match the profile.
// The output of non-interactive verify commands is reused across calls on this
// connection, so profiles with identical verify commands run it only once.
func (c *SSHConnection) Verify(ctx context.Context) error {
	if c.prof == nil {
		return fmt.Errorf("no device type provided for %q", c.ipAddress)
	}
	cmd := c.prof.Commands.Verify
	if cmd == nil {
		return fmt.Errorf("no verify command for profile %q", c.prof.Name)
	}
	if cmd.Interactive {
		r, err := c.execute(ctx, cmd)
		var typed types.TypedError
		if err != nil && r == nil && (ctx.Err() != nil || (errors.As(err, &typed) && typed.Type() == types.ErrCannotConnect)) {
			// The shell couldn't be started or the context ended; this says
			// nothing about whether the profile matches.
			return types.WrapErrorf(types.ErrCannotConnect, "unable to run verify command on %q: %w", c.ipAddress, err)
		}
		return err
	}
	vr, ok := c.verifyCache[cmd.Command]
	if !ok {
		r, transportErr, err := runMainDetailed(ctx, c.client, cmd)
		if err == nil {
			err = transportErr
		}
		vr = verifyResult{result: r, err: err}
		// Don't cache context cancellation: it says nothing about the command.
		if ctx.Err() == nil {
			if c.verifyCache == nil {
				c.verifyCache = map[string]verifyResult{}
			}
			c.verifyCache[cmd.Command] = vr
		}
	}
	if vr.err != nil {
		return types.WrapErrorf(types.ErrCannotConnect, "unable to run verify command on %q: %w", c.ipAddress, vr.err)
	}
	// Validate a copy: ValidateResult records its outcome on the result, and
	// each profile has its own validator.
	r := *vr.result
	cmd.Validator.ValidateResult(&r)
	return r.FormattedError()
}

// RetrieveRunningConfig retrieves the running configuration for the device connected via SSH
func (c *SSHConnection) RetrieveRunningConfig(ctx context.Context) (*types.CommandResult, error) {
	if c.prof == nil {
		return nil, fmt.Errorf("no device type provided for %q", c.ipAddress)
	}
	cmd := c.prof.Commands.GetRunning
	if cmd == nil {
		return nil, fmt.Errorf("%w: no get_running command for profile %q", types.ErrCommandNotSupported, c.prof.Name)
	}
	return c.execute(ctx, cmd)
}

// RetrieveStartupConfig retrieves the startup configuration for the device connected via SSH
func (c *SSHConnection) RetrieveStartupConfig(ctx context.Context) (*types.CommandResult, error) {
	if c.prof == nil {
		return nil, fmt.Errorf("no device type provided for %q", c.ipAddress)
	}
	cmd := c.prof.Commands.GetStartup
	if cmd == nil {
		return nil, fmt.Errorf("%w: no get_startup command for profile %q", types.ErrCommandNotSupported, c.prof.Name)
	}
	return c.execute(ctx, cmd)
}

func (c *SSHConnection) execute(ctx context.Context, cmd *profile.PlainCommand) (*types.CommandResult, error) {
	return ExecuteCommand(ctx, c, cmd)
}

// Close closes the SSH client connection
func (c *SSHConnection) Close() error {
	if c.client != nil {
		return c.client.Close()
	}
	return nil
}

// connectToHost establishes an SSH connection to the specified IP address using the provided authentication credentials.
// The SSH timeout bounds the TCP connect and the SSH handshake together, and
// ctx can cancel either. ssh.Dial only applies the timeout to the TCP connect,
// so a server that accepts the connection but never answers the handshake
// would otherwise block forever.
func connectToHost(ctx context.Context, ipAddress string, auth ncmconfig.AuthCredentials) (*ssh.Client, error) {
	if auth.SSH == nil {
		return nil, fmt.Errorf("SSH configuration is required (host verification) but not provided for device %s", ipAddress)
	}
	callback, err := buildHostKeyCallback(auth.SSH)
	if err != nil {
		return nil, err
	}
	methods, err := buildAuthMethods(auth)
	if err != nil {
		return nil, err
	}
	sshConfig := &ssh.ClientConfig{
		User:              auth.Username,
		Auth:              methods,
		HostKeyCallback:   callback,
		Timeout:           auth.SSH.Timeout,
		Ciphers:           auth.SSH.Ciphers,
		KeyExchanges:      auth.SSH.KeyExchanges,
		HostKeyAlgorithms: auth.SSH.HostKeyAlgorithms,
	}

	host := net.JoinHostPort(ipAddress, auth.Port)
	dialer := net.Dialer{Timeout: auth.SSH.Timeout}
	conn, err := dialer.DialContext(ctx, auth.Protocol, host)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to %s: %w", host, err)
	}

	// A zero timeout means no timeout of its own, as with ssh.Dial; ctx still applies.
	var deadline time.Time
	if auth.SSH.Timeout > 0 {
		deadline = time.Now().Add(auth.SSH.Timeout)
	}
	if d, ok := ctx.Deadline(); ok && (deadline.IsZero() || d.Before(deadline)) {
		deadline = d
	}
	// ssh.NewClientConn can't be canceled, but closing the connection makes
	// its reads and writes fail.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := conn.SetDeadline(deadline); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("failed to connect to %s: %w", host, err)
	}
	c, chans, reqs, err := ssh.NewClientConn(conn, host, sshConfig)
	if err != nil {
		_ = conn.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		return nil, fmt.Errorf("failed to connect to %s: %w", host, err)
	}
	// stop reports whether the close hook was prevented from running. If it
	// already ran, the connection is closed even though the handshake finished.
	if !stop() {
		_ = c.Close()
		return nil, fmt.Errorf("failed to connect to %s: %w", host, ctx.Err())
	}
	// The deadline only covers the handshake; the connection is long-lived.
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("failed to connect to %s: %w", host, err)
	}
	return ssh.NewClient(c, chans, reqs), nil
}
