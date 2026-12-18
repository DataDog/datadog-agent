// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package guiimpl

import (
	"context"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func wrapWindowsListenErr(errno syscall.Errno) error {
	return &net.OpError{
		Op:  "listen",
		Net: "tcp6",
		Err: os.NewSyscallError("bind", errno),
	}
}

func Test_isAddrFamilyUnavailable_windows(t *testing.T) {
	assert.True(t, isAddrFamilyUnavailable(wrapWindowsListenErr(windows.WSAEAFNOSUPPORT)))
	assert.True(t, isAddrFamilyUnavailable(wrapWindowsListenErr(windows.WSAEPROTONOSUPPORT)))
	assert.True(t, isAddrFamilyUnavailable(wrapWindowsListenErr(windows.WSAEADDRNOTAVAIL)))

	assert.False(t, isAddrFamilyUnavailable(wrapWindowsListenErr(windows.WSAEADDRINUSE)))
	assert.False(t, isAddrFamilyUnavailable(wrapWindowsListenErr(windows.WSAEACCES)))
}

func Test_listenLoopback_singleStackWindows(t *testing.T) {
	t.Run("IPv4-only host skips unavailable IPv6", func(t *testing.T) {
		listen := func(network, _ string) (net.Listener, error) {
			if network == "tcp4" {
				return &fakeListener{addr: newFakeTCPAddr("127.0.0.1", 5002)}, nil
			}
			return nil, wrapWindowsListenErr(windows.WSAEAFNOSUPPORT)
		}

		listeners, err := listenLoopback(context.Background(), "localhost", "5002", listen, nil)
		require.NoError(t, err)
		require.Len(t, listeners, 1)
		assert.Equal(t, "127.0.0.1:5002", listeners[0].Addr().String())
	})

	t.Run("fails closed on WSAEADDRINUSE and WSAEACCES", func(t *testing.T) {
		for _, errno := range []syscall.Errno{windows.WSAEADDRINUSE, windows.WSAEACCES} {
			first := &fakeListener{addr: newFakeTCPAddr("127.0.0.1", 5002)}
			listen := func(network, _ string) (net.Listener, error) {
				if network == "tcp4" {
					return first, nil
				}
				return nil, wrapWindowsListenErr(errno)
			}

			listeners, err := listenLoopback(context.Background(), "localhost", "5002", listen, nil)
			assert.ErrorIs(t, err, errno)
			assert.Nil(t, listeners)
			assert.True(t, first.closed)
		}
	})
}
