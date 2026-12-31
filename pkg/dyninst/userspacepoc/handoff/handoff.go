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
// executable it received, and drives the runtime with requests on the same
// connection, which the goroutine that called Offer serves (goload's
// Runtime.Serve). The runtime publishes its counters and the probes' output
// in the shared memory.
//
// When the process exits, the agent reads end-of-file and drops its
// session. When the connection ends otherwise, or the agent's lease expires,
// the runtime restores every patched site and disables every probe, and the
// tracer connects again: the next agent takes over the runtime with the
// descriptors it sends again.
package handoff

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"syscall"
	"time"
)

// Version is the handoff protocol's version.
const Version = 2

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

// Runtime is the probe runtime that Offer hands over (goload's Runtime).
type Runtime interface {
	// Fd is the runtime's shared memory.
	Fd() int
	// Serve serves the agent's requests on conn until it fails, and then
	// restores every site the runtime patched.
	Serve(conn *net.UnixConn) error
}

// Offer gives rt to the agent listening at socket and serves the agent's
// requests, and gives it again each time the connection drops, until ctx is
// done. It returns only then, with ctx's error. connected, if not nil, is
// called after each successful send; logf, if not nil, gets the failures.
func Offer(ctx context.Context, socket string, h Hello, rt Runtime,
	connected func(), logf func(format string, args ...any)) error {
	h.Version = Version
	payload, err := json.Marshal(h)
	if err != nil {
		return err
	}
	// /proc/self names the thread group leader, whose exe link fails once it
	// has exited; the calling thread's names the same file.
	exe, err := os.Open("/proc/thread-self/exe")
	if err != nil {
		return err
	}
	defer exe.Close()
	rights := syscall.UnixRights(rt.Fd(), int(exe.Fd()))
	const retry = time.Second
	for {
		err := offerOnce(ctx, socket, rt, payload, rights, connected)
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

// offerOnce connects, sends, and serves the agent until the connection
// ends.
func offerOnce(ctx context.Context, socket string, rt Runtime,
	payload, rights []byte, connected func()) error {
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
	return fmt.Errorf("agent connection ended: %w", rt.Serve(uc))
}

// Listener accepts processes' runtimes.
type Listener struct {
	l *net.UnixListener
	// conns delivers the connections whose hello was read.
	conns chan *Conn
	// closed is closed, and err set, when the accept loop ends.
	closed chan struct{}
	err    error

	mu sync.Mutex
	// reading counts the connections whose hello is being read, in all and
	// by the peer's UID.
	reading      int
	readingByUID map[uint32]int
}

// Bounds on the connections whose hello is being read. A connection that
// sends nothing holds its slot for helloTimeout; one beyond the bounds is
// closed at once, and a tracer connects again a second later.
const (
	maxReadingPerUID = 8
	maxReading       = 64
	helloTimeout     = 5 * time.Second
)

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
	ln := &Listener{l: l, conns: make(chan *Conn), closed: make(chan struct{}),
		readingByUID: map[uint32]int{}}
	go ln.acceptLoop()
	return ln, nil
}

// Close stops listening and removes the socket file. The connections not yet
// returned by Accept are closed.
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

	s *stream
}

// stream is the connection, as Requests returns it.
type stream struct {
	*net.UnixConn
	once sync.Once
	done chan struct{}
}

// Read reads from the connection; a failure closes done.
func (s *stream) Read(b []byte) (int, error) {
	n, err := s.UnixConn.Read(b)
	if err != nil {
		s.end()
	}
	return n, err
}

func (s *stream) end() { s.once.Do(func() { close(s.done) }) }

// ExePath is a path that opens the process's executable, for
// driver.OpenTarget.
func (c *Conn) ExePath() string { return fmt.Sprintf("/proc/self/fd/%d", c.Exe.Fd()) }

// Requests is the connection, on which the agent sends the runtime its
// requests and reads the answers (proto.Open).
func (c *Conn) Requests() net.Conn { return c.s }

// Done is closed when a read of Requests fails: the process exited, or
// gave up on this agent; or when Close closed the connection.
func (c *Conn) Done() <-chan struct{} { return c.s.done }

// Close closes the connection and the descriptors.
func (c *Conn) Close() error {
	err := errors.Join(c.s.Close(), c.Shm.Close(), c.Exe.Close())
	c.s.end()
	return err
}

// Accept waits for a process whose hello was read. A process whose message
// is malformed is dropped. After the listener fails or is closed, Accept
// returns the error that ended it.
func (l *Listener) Accept() (*Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, l.err
	}
}

// acceptLoop accepts connections and reads each one's hello in its own
// goroutine, so that a peer that sends nothing does not hold up the others.
func (l *Listener) acceptLoop() {
	for {
		uc, err := l.l.AcceptUnix()
		if err != nil {
			l.err = err
			close(l.closed)
			return
		}
		cred, err := peerCred(uc)
		if err != nil || !l.startReading(cred.Uid) {
			uc.Close()
			continue
		}
		go func() {
			defer l.doneReading(cred.Uid)
			c, err := readHello(uc, cred)
			if err != nil {
				uc.Close()
				return
			}
			select {
			case l.conns <- c:
			case <-l.closed:
				_ = c.Close()
			}
		}()
	}
}

// startReading takes a slot to read a hello from a peer running as uid, or
// returns false if there is none.
func (l *Listener) startReading(uid uint32) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.reading >= maxReading || l.readingByUID[uid] >= maxReadingPerUID {
		return false
	}
	l.reading++
	l.readingByUID[uid]++
	return true
}

func (l *Listener) doneReading(uid uint32) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reading--
	if l.readingByUID[uid]--; l.readingByUID[uid] == 0 {
		delete(l.readingByUID, uid)
	}
}

// peerCred returns the credentials of uc's peer, as of its connect.
func peerCred(uc *net.UnixConn) (*syscall.Ucred, error) {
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
	return cred, credErr
}

func readHello(uc *net.UnixConn, cred *syscall.Ucred) (_ *Conn, retErr error) {
	if err := uc.SetReadDeadline(time.Now().Add(helloTimeout)); err != nil {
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
	if err := uc.SetReadDeadline(time.Time{}); err != nil {
		return nil, err
	}
	return &Conn{
		Hello: h, PID: int(cred.Pid), UID: int(cred.Uid),
		Shm: files[0], Exe: files[1],
		s: &stream{UnixConn: uc, done: make(chan struct{})},
	}, nil
}
