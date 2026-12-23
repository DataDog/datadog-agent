// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !windows

package guiimpl

import (
	"context"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func wrapSyscallListenErr(errno syscall.Errno) error {
	return &net.OpError{
		Op:  "listen",
		Net: "tcp6",
		Err: os.NewSyscallError("bind", errno),
	}
}

func Test_isAddrFamilyUnavailable_unix(t *testing.T) {
	assert.True(t, isAddrFamilyUnavailable(wrapSyscallListenErr(syscall.EAFNOSUPPORT)))
	assert.True(t, isAddrFamilyUnavailable(wrapSyscallListenErr(syscall.EPROTONOSUPPORT)))
	assert.True(t, isAddrFamilyUnavailable(wrapSyscallListenErr(syscall.EADDRNOTAVAIL)))

	assert.False(t, isAddrFamilyUnavailable(wrapSyscallListenErr(syscall.EADDRINUSE)))
	assert.False(t, isAddrFamilyUnavailable(wrapSyscallListenErr(syscall.EACCES)))
	assert.False(t, isAddrFamilyUnavailable(wrapSyscallListenErr(syscall.EPERM)))
}

func Test_listenLoopback_singleStackUnix(t *testing.T) {
	t.Run("IPv4-only host skips unavailable IPv6", func(t *testing.T) {
		listen := func(network, _ string) (net.Listener, error) {
			if network == "tcp4" {
				return &fakeListener{addr: newFakeTCPAddr("127.0.0.1", 5002)}, nil
			}
			return nil, wrapSyscallListenErr(syscall.EAFNOSUPPORT)
		}

		listeners, err := listenLoopback(context.Background(), "localhost", "5002", listen, nil)
		require.NoError(t, err)
		require.Len(t, listeners, 1)
		assert.Equal(t, "127.0.0.1:5002", listeners[0].Addr().String())
	})

	t.Run("IPv6-only host skips unavailable IPv4", func(t *testing.T) {
		listen := func(network, _ string) (net.Listener, error) {
			if network == "tcp6" {
				return &fakeListener{addr: newFakeTCPAddr("::1", 5002)}, nil
			}
			return nil, wrapSyscallListenErr(syscall.EADDRNOTAVAIL)
		}

		listeners, err := listenLoopback(context.Background(), "localhost", "5002", listen, nil)
		require.NoError(t, err)
		require.Len(t, listeners, 1)
		assert.Equal(t, "[::1]:5002", listeners[0].Addr().String())
	})

	t.Run("fails when no loopback family is available", func(t *testing.T) {
		listen := func(_, _ string) (net.Listener, error) {
			return nil, wrapSyscallListenErr(syscall.EAFNOSUPPORT)
		}

		listeners, err := listenLoopback(context.Background(), "localhost", "5002", listen, nil)
		assert.Error(t, err)
		assert.Nil(t, listeners)
	})

	t.Run("fails closed on EADDRINUSE and EACCES", func(t *testing.T) {
		for _, errno := range []syscall.Errno{syscall.EADDRINUSE, syscall.EACCES} {
			first := &fakeListener{addr: newFakeTCPAddr("127.0.0.1", 5002)}
			listen := func(network, _ string) (net.Listener, error) {
				if network == "tcp4" {
					return first, nil
				}
				return nil, wrapSyscallListenErr(errno)
			}

			listeners, err := listenLoopback(context.Background(), "localhost", "5002", listen, nil)
			assert.ErrorIs(t, err, errno)
			assert.Nil(t, listeners)
			assert.True(t, first.closed)
		}
	})
}
