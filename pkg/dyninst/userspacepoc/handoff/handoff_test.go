// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package handoff

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestOfferAccept hands a descriptor over and checks what the agent gets,
// and that each side sees the other go away.
func TestOfferAccept(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "s.sock")
	l, err := Listen(sock)
	require.NoError(t, err)
	defer l.Close()

	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()
	defer w.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	connected := make(chan struct{}, 4)
	done := make(chan error, 1)
	go func() {
		done <- Offer(ctx, sock, Hello{RuntimeID: "rid", Service: "svc"},
			int(w.Fd()), func() { connected <- struct{}{} }, nil /* logf */)
	}()

	c, err := l.Accept()
	require.NoError(t, err)
	require.Equal(t, "rid", c.Hello.RuntimeID)
	require.Equal(t, "svc", c.Hello.Service)
	require.Equal(t, Version, c.Hello.Version)
	require.Equal(t, os.Getpid(), c.PID)
	require.Equal(t, os.Getuid(), c.UID)

	// The shared-memory descriptor is the pipe's write end.
	_, err = c.Shm.Write([]byte("x"))
	require.NoError(t, err)
	b := make([]byte, 1)
	_, err = r.Read(b)
	require.NoError(t, err)
	require.Equal(t, "x", string(b))

	// The executable is this test binary.
	var got, want syscall.Stat_t
	require.NoError(t, syscall.Fstat(int(c.Exe.Fd()), &got))
	require.NoError(t, syscall.Stat("/proc/self/exe", &want))
	require.Equal(t, want.Ino, got.Ino)
	_, err = os.Stat(c.ExePath())
	require.NoError(t, err)
	<-connected

	// The agent goes away: the process offers its runtime again.
	require.NoError(t, c.Close())
	c2, err := l.Accept()
	require.NoError(t, err)
	<-connected

	// The process goes away: the agent sees the connection end.
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	select {
	case <-c2.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the agent did not see the process go away")
	}
	require.NoError(t, c2.Close())
}

// TestSilentPeers checks that peers that connect and send nothing do not
// hold up a process's handoff.
func TestSilentPeers(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "s.sock")
	l, err := Listen(sock)
	require.NoError(t, err)
	defer l.Close()
	for i := 0; i < maxReadingPerUID-1; i++ {
		c, err := net.Dial("unix", sock)
		require.NoError(t, err)
		defer c.Close()
	}
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = Offer(ctx, sock, Hello{RuntimeID: "rid"}, int(w.Fd()),
			nil /* connected */, nil /* logf */)
	}()
	got := make(chan *Conn, 1)
	go func() {
		c, err := l.Accept()
		if err == nil {
			got <- c
		}
	}()
	// Well before the silent peers' hello timeout, and before the tracer's
	// first retry.
	select {
	case c := <-got:
		require.Equal(t, "rid", c.Hello.RuntimeID)
		require.NoError(t, c.Close())
	case <-time.After(helloTimeout / 5):
		t.Fatal("the handoff waited for the silent peers")
	}
}

// TestPeerSendsMore checks that a process that sends more after its hello is
// treated as gone.
func TestPeerSendsMore(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "s.sock")
	l, err := Listen(sock)
	require.NoError(t, err)
	defer l.Close()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()
	defer w.Close()
	exe, err := os.Open("/proc/self/exe")
	require.NoError(t, err)
	defer exe.Close()
	conn, err := net.Dial("unix", sock)
	require.NoError(t, err)
	defer conn.Close()
	uc := conn.(*net.UnixConn)
	_, _, err = uc.WriteMsgUnix([]byte(`{"version":1,"runtime_id":"rid"}`),
		syscall.UnixRights(int(w.Fd()), int(exe.Fd())), nil)
	require.NoError(t, err)
	c, err := l.Accept()
	require.NoError(t, err)
	defer c.Close()
	_, err = uc.Write([]byte("x"))
	require.NoError(t, err)
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the agent did not drop the process")
	}
}
