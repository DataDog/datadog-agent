// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package handoff is how a process gives its probe runtime to the agent. The
// tracer starts the runtime (goload), connects to the agent's Unix socket and
// sends, in one message, a description of the process (Hello) and two file
// descriptors: the runtime's shared memory and the process's executable. The
// agent needs nothing else from the process: no /proc/<pid> access, no shared
// filesystem, no ptrace permission. It compiles the probes against the
// executable it received and drives the runtime through the shared memory.
//
// The tracer keeps the connection open. When the process exits, the agent
// reads end-of-file and drops its session; when the agent goes away, the
// tracer connects again, and the next agent takes over the runtime (removing
// whatever probes the last one left) with the descriptors it sends again.
// The runtime also removes the probes by itself once the agent's heartbeat
// stops.
package handoff

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"time"
)

// Version is the handoff protocol's version.
const Version = 1

// Hello describes the process to the agent: what Remote Config needs to find
// its probes, and what the uploads are tagged with.
type Hello struct {
	Version          int    `json:"version"`
	RuntimeID        string `json:"runtime_id"`
	Service          string `json:"service"`
	Env              string `json:"env"`
	AppVersion       string `json:"app_version"`
	GitRepositoryURL string `json:"git_repository_url,omitempty"`
	GitCommitSHA     string `json:"git_commit_sha,omitempty"`
}

// maxHello bounds the hello message.
const maxHello = 16 << 10

// Offer gives the runtime whose shared memory is shm to the agent listening
// at socket, and gives it again each time the connection drops, until ctx is
// done. It returns only then, with ctx's error. connected, if not nil, is
// called after each successful send; logf, if not nil, gets the failures.
func Offer(ctx context.Context, socket string, h Hello, shm int,
	connected func(), logf func(format string, args ...any)) error {
	h.Version = Version
	payload, err := json.Marshal(h)
	if err != nil {
		return err
	}
	exe, err := os.Open("/proc/self/exe")
	if err != nil {
		return err
	}
	defer exe.Close()
	rights := syscall.UnixRights(shm, int(exe.Fd()))
	const retry = time.Second
	for {
		err := offerOnce(ctx, socket, payload, rights, connected)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if logf != nil && err != nil {
			logf("handoff: %v", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retry):
		}
	}
}

// offerOnce connects, sends, and waits for the connection to end.
func offerOnce(ctx context.Context, socket string, payload, rights []byte,
	connected func()) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return err
	}
	uc := conn.(*net.UnixConn)
	defer uc.Close()
	stop := context.AfterFunc(ctx, func() { uc.Close() })
	defer stop()
	n, oobn, err := uc.WriteMsgUnix(payload, rights, nil)
	if err != nil {
		return err
	}
	if n != len(payload) || oobn != len(rights) {
		return errors.New("short write")
	}
	if connected != nil {
		connected()
	}
	// The agent sends nothing: the read returns when it closes the connection.
	var b [1]byte
	_, err = uc.Read(b[:])
	return fmt.Errorf("agent connection closed: %w", err)
}

// Listener accepts processes' runtimes.
type Listener struct {
	l *net.UnixListener
}

// Listen listens at socket, replacing a stale socket file there. Any user
// may connect, as to the trace agent's socket: the processes to probe run as
// other users.
func Listen(socket string) (*Listener, error) {
	if fi, err := os.Lstat(socket); err == nil && fi.Mode()&os.ModeSocket != 0 {
		_ = os.Remove(socket)
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socket, 0o722); err != nil {
		_ = l.Close()
		return nil, err
	}
	return &Listener{l: l}, nil
}

// Close stops listening and removes the socket file.
func (l *Listener) Close() error { return l.l.Close() }

// Conn is a process that handed over its runtime.
type Conn struct {
	Hello Hello
	// PID and UID are the process's, from the socket's peer credentials, in
	// the agent's PID namespace: the process does not choose them.
	PID, UID int
	// Shm is the runtime's shared memory, for driver.Open.
	Shm *os.File
	// Exe is the process's executable.
	Exe *os.File

	c    *net.UnixConn
	done chan struct{}
}

// ExePath is a path that opens the process's executable, for
// driver.OpenTarget.
func (c *Conn) ExePath() string { return fmt.Sprintf("/proc/self/fd/%d", c.Exe.Fd()) }

// Done is closed when the process closes the connection: it exited, or gave
// up on this agent.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Close closes the connection and the descriptors.
func (c *Conn) Close() error {
	return errors.Join(c.c.Close(), c.Shm.Close(), c.Exe.Close())
}

// Accept waits for a process and reads its hello. A process whose message is
// malformed is dropped, and Accept waits for the next one.
func (l *Listener) Accept() (*Conn, error) {
	for {
		uc, err := l.l.AcceptUnix()
		if err != nil {
			return nil, err
		}
		c, err := readHello(uc)
		if err != nil {
			uc.Close()
			continue
		}
		return c, nil
	}
}

func readHello(uc *net.UnixConn) (_ *Conn, retErr error) {
	if err := uc.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return nil, err
	}
	buf := make([]byte, maxHello)
	oob := make([]byte, syscall.CmsgSpace(2*4))
	n, oobn, flags, _, err := uc.ReadMsgUnix(buf, oob)
	if err != nil {
		return nil, err
	}
	// Received descriptors are closed on every failure past this point.
	var files []*os.File
	defer func() {
		if retErr != nil {
			for _, f := range files {
				f.Close()
			}
		}
	}()
	msgs, err := syscall.ParseSocketControlMessage(oob[:oobn])
	if err != nil {
		return nil, err
	}
	for _, m := range msgs {
		fds, err := syscall.ParseUnixRights(&m)
		if err != nil {
			continue
		}
		for _, fd := range fds {
			syscall.CloseOnExec(fd)
			files = append(files, os.NewFile(uintptr(fd), "handoff"))
		}
	}
	if flags&(syscall.MSG_TRUNC|syscall.MSG_CTRUNC) != 0 {
		return nil, errors.New("truncated hello")
	}
	if len(files) != 2 {
		return nil, fmt.Errorf("%d descriptors, want 2", len(files))
	}
	var h Hello
	if err := json.Unmarshal(buf[:n], &h); err != nil {
		return nil, err
	}
	if h.Version != Version {
		return nil, fmt.Errorf("handoff version %d, agent %d", h.Version, Version)
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return nil, err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET,
			syscall.SO_PEERCRED)
	}); err != nil {
		return nil, err
	}
	if credErr != nil {
		return nil, credErr
	}
	if err := uc.SetReadDeadline(time.Time{}); err != nil {
		return nil, err
	}
	c := &Conn{
		Hello: h, PID: int(cred.Pid), UID: int(cred.Uid),
		Shm: files[0], Exe: files[1], c: uc, done: make(chan struct{}),
	}
	go func() {
		// The process sends nothing more: the read ends when it closes the
		// connection (or when Close does).
		var b [1]byte
		for {
			if _, err := uc.Read(b[:]); err != nil {
				close(c.done)
				return
			}
		}
	}()
	return c, nil
}
