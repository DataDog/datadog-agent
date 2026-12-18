// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package remote

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/cli"
	"github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/profile"
	"github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/types"
)

// sshClient is a common interface between ssh.Client and RetryingSSHClient
type sshClient interface {
	NewSessionContext(ctx context.Context) (*ssh.Session, error)
}

// errorStr converts an error to a string. It's just like e.Error() except that
// nil maps to "" instead of panicking.
func errorStr(e error) string {
	if e == nil {
		return ""
	}
	return e.Error()
}

// newSessionCtx is client.NewSession, except that it returns when ctx ends.
// ssh.Client.NewSession can't be canceled, so it runs in its own goroutine; a
// session that arrives after ctx ended is closed.
func newSessionCtx(ctx context.Context, client sshClient) (*ssh.Session, error) {
	type result struct {
		session *ssh.Session
		err     error
	}
	// Buffered so the goroutine never blocks.
	ch := make(chan result, 1)
	go func() {
		s, err := client.NewSessionContext(ctx)
		ch <- result{s, err}
	}()
	select {
	case r := <-ch:
		return r.session, r.err
	case <-ctx.Done():
		go func() {
			if r := <-ch; r.session != nil {
				_ = r.session.Close()
			}
		}()
		return nil, fmt.Errorf("unable to open session: %w", ctx.Err())
	}
}

// ExecuteCommand runs a command and validates the output with its validation
// rules. The validation runs on the combined stdout and stderr of the command.
func ExecuteCommand(ctx context.Context, conn *SSHConnection, cmd *profile.PlainCommand) (*types.CommandResult, error) {
	if cmd.Interactive {
		return runInteractive(ctx, conn, cmd)
	}
	r, err := runMain(ctx, conn.client, cmd)
	if err != nil {
		return nil, err
	}
	cmd.Validator.ValidateResult(r)
	return r, r.FormattedError()
}

// sessionEndWait bounds how long to wait for the device to hang up after an
// interactive session ends.
const sessionEndWait = 2 * time.Second

// The check runs without a deadline, and unlike an exec request a shell never
// ends on its own, so every wait in an interactive session is bounded.
var (
	// interactiveLoginTimeout bounds opening the shell, reaching the first
	// prompt and running the dialect's setup. It is short because a device
	// that never shows the dialect's prompt (e.g. while testing profiles
	// against an unknown device) would otherwise stall the check.
	interactiveLoginTimeout = 30 * time.Second
	// interactiveCommandTimeout bounds the command itself, including printing
	// a large running config.
	interactiveCommandTimeout = 5 * time.Minute
	// nonInteractiveCommandTimeout bounds opening a session and running a
	// non-interactive command or an SCP copy.
	nonInteractiveCommandTimeout = 5 * time.Minute
)

// runInteractive runs the command in a shell session using the CLI dialect
// for the connection's profile, for devices that scope command side effects
// (such as the pager) to the session.
func runInteractive(ctx context.Context, conn *SSHConnection, cmd *profile.PlainCommand) (*types.CommandResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if conn.prof == nil {
		return nil, fmt.Errorf("no device type provided for %q", conn.ipAddress)
	}
	dialect, err := cli.ForProfile(conn.prof.Name)
	if err != nil {
		return nil, err
	}
	// Paging devices will not read commands without a terminal; StartShell
	// requests one.
	loginCtx, cancelLogin := context.WithTimeout(ctx, interactiveLoginTimeout)
	defer cancelLogin()
	sh, terr := conn.StartShell(loginCtx)
	if terr != nil {
		return nil, terr
	}
	defer sh.Close()

	session, err := cli.Open(loginCtx, sh, dialect)
	if err != nil {
		return nil, err
	}
	runCtx, cancelRun := context.WithTimeout(ctx, interactiveCommandTimeout)
	defer cancelRun()
	reply, runErr := session.Run(runCtx, cmd.Command)
	session.End(ctx, sessionEndWait)

	r := &types.CommandResult{
		CommandStr: cmd.Command,
		Output:     reply.Output,
	}
	if runErr != nil {
		// this could be a context closure or a problem with the actual send/receive.
		r.Error = runErr.Error()
	} else if err := dialect.CheckError(r.Output); err != nil {
		// indicates that the dialect sees this output as an error
		r.Error = err.Error()
	} else {
		cmd.Validator.ValidateResult(r)
	}
	if reply.Prompt == "" {
		// Without the closing prompt there is no telling whether the output
		// is complete. The partial output stays in the result but not in the
		// error: it hasn't been redacted, and the error is shown in the check
		// status.
		r.Error = fmt.Sprintf("no %s prompt after %q, output may be incomplete (%d bytes received): %v", dialect.Name, cmd.Command, len(r.Output), runErr)
		return r, errors.New(r.Error)
	}
	return r, r.FormattedError()
}

// runMain runs the command and captures its output. It does not validate the
// output; callers apply cmd.Validator.
func runMain(ctx context.Context, client sshClient, cmd *profile.PlainCommand) (*types.CommandResult, error) {
	r, _, err := runMainDetailed(ctx, client, cmd)
	return r, err
}

// runMainDetailed is like runMain, but also reports whether the command failed
// for a reason other than the device rejecting it (e.g. the connection dropped
// mid-command). The failure is still recorded in the result's Error.
func runMainDetailed(ctx context.Context, client sshClient, cmd *profile.PlainCommand) (r *types.CommandResult, transportErr error, err error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, nonInteractiveCommandTimeout)
	defer cancel()
	session, err := newSessionCtx(ctx, client)
	if err != nil {
		return nil, nil, err
	}
	defer session.Close()

	type outcome struct {
		result    *types.CommandResult
		transport error
	}
	ch := make(chan outcome, 1)
	go func() {
		output, err := session.CombinedOutput(cmd.Command)
		var o outcome
		o.result = &types.CommandResult{
			CommandStr: cmd.Command,
			Output:     string(output),
			Error:      errorStr(err),
		}
		var exitErr *ssh.ExitError
		if err != nil && !errors.As(err, &exitErr) {
			o.transport = err
		}
		ch <- o
	}()
	select {
	case o := <-ch:
		return o.result, o.transport, nil
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
}

// We found experimentally that some systems silently fail with unexpected
// filenames; since we provide the filenames ourselves in our profiles, we can
// ensure that we limit them to reasonable characters.
var filenameRE = regexp.MustCompile("^[a-zA-Z0-9_:./-]*$")

// ExecuteSCP executes an SCP command, sending the given data over SSH.
func ExecuteSCP(ctx context.Context, client sshClient, cmd *profile.SCPCommand, data string) (*types.CommandResult, error) {
	if !filenameRE.MatchString(cmd.Filepath) {
		return nil, fmt.Errorf("bad filename for scp: %q", cmd.Filepath)
	}
	ctx, cancel := context.WithTimeout(ctx, nonInteractiveCommandTimeout)
	defer cancel()
	session, err := newSessionCtx(ctx, client)
	if err != nil {
		return nil, err
	}
	defer session.Close()
	cmdStr := fmt.Sprintf("%s -t %s", cmd.RemoteCommand, cmd.Filepath)
	// Buffered so the goroutine can finish after a timeout.
	ch := make(chan *types.CommandResult, 1)
	go func() {
		response, err := executeSCP(session, cmdStr, filepath.Base(cmd.Filepath), data)
		ch <- &types.CommandResult{
			CommandStr: cmdStr,
			Output:     response,
			Error:      errorStr(err),
		}
	}()
	var r *types.CommandResult
	select {
	case r = <-ch:
		// got a result, continue
	case <-ctx.Done():
		return nil, fmt.Errorf("scp command %q failed: %w", cmdStr, ctx.Err())
	}
	cmd.Validator.ValidateResult(r)
	return r, r.FormattedError()
}
