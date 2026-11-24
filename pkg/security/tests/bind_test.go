// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && functionaltests

// Package tests holds tests related files
package tests

import (
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"syscall"
	"testing"

	"github.com/iceber/iouring-go"
	"github.com/stretchr/testify/assert"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
)

// getFreePort finds a free port by binding to port 0 and returning the assigned port
func getFreePort(network string) (int, error) {
	var addr string
	switch network {
	case "tcp", "tcp4", "udp", "udp4":
		addr = "127.0.0.1:0"
	default:
		addr = "127.0.0.1:0"
	}

	if network == "udp" || network == "udp4" {
		conn, err := net.ListenPacket(network, addr)
		if err != nil {
			return 0, err
		}
		defer conn.Close()
		return conn.LocalAddr().(*net.UDPAddr).Port, nil
	}

	listener, err := net.Listen(network, addr)
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

func TestBindEvent(t *testing.T) {
	SkipIfNotAvailable(t)

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_bind_af_inet_udp",
			Expression: `bind.addr.family == AF_INET && process.file.name in [ "syscall_tester", "testsuite" ] && bind.addr.ip == 0.0.0.0/32`,
		},
		{
			ID:         "test_bind_af_inet_tcp",
			Expression: `bind.addr.family == AF_INET && process.file.name in [ "syscall_tester", "testsuite" ] && bind.addr.ip == 0.0.0.0/32`,
		},
		{
			ID:         "test_bind_af_inet6",
			Expression: `bind.addr.family == AF_INET6 && process.file.name == "syscall_tester" && bind.addr.ip == ::/128`,
		},
		{
			ID:         "test_bind_af_unix",
			Expression: `bind.addr.family == AF_UNIX && process.file.name == "syscall_tester"`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	test.RunMultiMode(t, "bind-af-inet-any-success-tcp", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		port, err := getFreePort("tcp")
		if err != nil {
			t.Fatalf("failed to get free port: %v", err)
		}
		args := []string{"bind", "AF_INET", "any", "tcp", strconv.Itoa(port)}
		envs := []string{}

		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc(syscallTester, args, envs)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("%s: %w", out, err)
			}

			return nil
		}, func(event *model.Event, _ *rules.Rule) {
			assert.Equal(t, "bind", event.GetType(), "wrong event type")
			assert.Equal(t, uint16(unix.AF_INET), event.Bind.AddrFamily, "wrong address family")
			assert.Equal(t, uint16(port), event.Bind.Addr.Port, "wrong address port")
			assert.Equal(t, string("0.0.0.0/32"), event.Bind.Addr.IPNet.String(), "wrong address")
			assert.Equal(t, int64(0), event.Bind.Retval, "wrong retval")
			assert.Equal(t, uint16(unix.IPPROTO_TCP), event.Bind.Protocol, "wrong protocol")

			test.validateBindSchema(t, event)
		}, "test_bind_af_inet_tcp")
	})

	t.Run("bind-af-inet-any-success-tcp-io-uring", func(t *testing.T) {
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, unix.IPPROTO_TCP)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(fd)

		iour, err := iouring.New(1)
		if err != nil {
			if errors.Is(err, unix.ENOTSUP) {
				t.Fatal(err)
			}
			t.Skip("io_uring not supported")
		}
		defer iour.Close()

		port, err := getFreePort("tcp")
		if err != nil {
			t.Fatalf("failed to get free port: %v", err)
		}

		sa := unix.SockaddrInet4{
			Port: port,
			Addr: [4]byte(net.IPv4(0, 0, 0, 0)),
		}

		prepRequest, err := iouring.Bind(int32(fd), sa)
		if err != nil {
			t.Fatal(err)
		}

		ch := make(chan iouring.Result, 1)

		test.WaitSignalFromRule(t, func() error {
			if _, err = iour.SubmitRequest(prepRequest, ch); err != nil {
				return err
			}

			result := <-ch
			ret, err := result.ReturnInt()
			if err != nil {
				if err == syscall.EBADF || err == syscall.EINVAL {
					return ErrSkipTest{fmt.Sprintf("bind not supported by io_uring: %s", err)}
				}
				return err
			}

			if ret < 0 {
				return fmt.Errorf("failed to bind with io_uring: %d", ret)
			}

			return err
		}, func(event *model.Event, _ *rules.Rule) {
			assert.Equal(t, "bind", event.GetType(), "wrong event type")
			assert.Equal(t, uint16(unix.AF_INET), event.Bind.AddrFamily, "wrong address family")
			assert.Equal(t, uint16(port), event.Bind.Addr.Port, "wrong address port")
			assert.Equal(t, string("0.0.0.0/32"), event.Bind.Addr.IPNet.String(), "wrong address")
			assert.Equal(t, int64(0), event.Bind.Retval, "wrong retval")
			assert.Equal(t, uint16(unix.IPPROTO_TCP), event.Bind.Protocol, "wrong protocol")

			test.validateBindSchema(t, event)
		}, "test_bind_af_inet_tcp")
	})

	t.Run("bind-af-inet-tcp-protocol-zero", func(t *testing.T) {
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(fd)

		port, err := getFreePort("tcp")
		if err != nil {
			t.Fatalf("failed to get free port: %v", err)
		}

		sa := &unix.SockaddrInet4{
			Port: port,
			Addr: [4]byte{0, 0, 0, 0},
		}

		test.WaitSignalFromRule(t, func() error {
			return unix.Bind(fd, sa)
		}, func(event *model.Event, _ *rules.Rule) {
			assert.Equal(t, "bind", event.GetType(), "wrong event type")
			assert.Equal(t, uint16(unix.AF_INET), event.Bind.AddrFamily, "wrong address family")
			assert.Equal(t, uint16(port), event.Bind.Addr.Port, "wrong address port")
			assert.Equal(t, string("0.0.0.0/32"), event.Bind.Addr.IPNet.String(), "wrong address")
			assert.Equal(t, int64(0), event.Bind.Retval, "wrong retval")
			// socket(AF_INET, SOCK_STREAM, 0) creates a TCP socket; the kernel sets
			// sk->sk_protocol = IPPROTO_TCP. The eBPFless ptracer mirrors that
			// resolution so that bind.protocol is consistent with the eBPF path.
			assert.Equal(t, uint16(unix.IPPROTO_TCP), event.Bind.Protocol, "wrong protocol")

			test.validateBindSchema(t, event)
		}, "test_bind_af_inet_tcp")
	})

	t.Run("bind-af-inet-udp-protocol-zero", func(t *testing.T) {
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(fd)

		port, err := getFreePort("udp")
		if err != nil {
			t.Fatalf("failed to get free port: %v", err)
		}

		sa := &unix.SockaddrInet4{
			Port: port,
			Addr: [4]byte{0, 0, 0, 0},
		}

		test.WaitSignalFromRule(t, func() error {
			return unix.Bind(fd, sa)
		}, func(event *model.Event, _ *rules.Rule) {
			assert.Equal(t, "bind", event.GetType(), "wrong event type")
			assert.Equal(t, uint16(unix.AF_INET), event.Bind.AddrFamily, "wrong address family")
			assert.Equal(t, uint16(port), event.Bind.Addr.Port, "wrong address port")
			assert.Equal(t, string("0.0.0.0/32"), event.Bind.Addr.IPNet.String(), "wrong address")
			assert.Equal(t, int64(0), event.Bind.Retval, "wrong retval")
			// socket(AF_INET, SOCK_DGRAM, 0) creates a UDP socket; the kernel sets
			// sk->sk_protocol = IPPROTO_UDP. The eBPFless ptracer mirrors that
			// resolution so that bind.protocol is consistent with the eBPF path.
			assert.Equal(t, uint16(unix.IPPROTO_UDP), event.Bind.Protocol, "wrong protocol")

			test.validateBindSchema(t, event)
		}, "test_bind_af_inet_udp")
	})

	test.RunMultiMode(t, "bind-af-inet-any-success-udp", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		port, err := getFreePort("udp")
		if err != nil {
			t.Fatalf("failed to get free port: %v", err)
		}
		args := []string{"bind", "AF_INET", "any", "udp", strconv.Itoa(port)}
		envs := []string{}

		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc(syscallTester, args, envs)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("%s: %w", out, err)
			}

			return nil
		}, func(event *model.Event, _ *rules.Rule) {
			assert.Equal(t, "bind", event.GetType(), "wrong event type")
			assert.Equal(t, uint16(unix.AF_INET), event.Bind.AddrFamily, "wrong address family")
			assert.Equal(t, uint16(port), event.Bind.Addr.Port, "wrong address port")
			assert.Equal(t, string("0.0.0.0/32"), event.Bind.Addr.IPNet.String(), "wrong address")
			assert.Equal(t, int64(0), event.Bind.Retval, "wrong retval")
			assert.Equal(t, uint16(unix.IPPROTO_UDP), event.Bind.Protocol, "wrong protocol")

			test.validateBindSchema(t, event)
		}, "test_bind_af_inet_udp")
	})

	test.RunMultiMode(t, "bind-af-inet6-any-success", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		port, err := getFreePort("tcp")
		if err != nil {
			t.Fatalf("failed to get free port: %v", err)
		}
		args := []string{"bind", "AF_INET6", "any", strconv.Itoa(port)}
		envs := []string{}

		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc(syscallTester, args, envs)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("%s: %w", out, err)
			}

			return nil
		}, func(event *model.Event, _ *rules.Rule) {
			assert.Equal(t, "bind", event.GetType(), "wrong event type")
			assert.Equal(t, uint16(unix.AF_INET6), event.Bind.AddrFamily, "wrong address family")
			assert.Equal(t, uint16(port), event.Bind.Addr.Port, "wrong address port")
			assert.Equal(t, string("::/128"), event.Bind.Addr.IPNet.String(), "wrong address")
			assert.Equal(t, int64(0), event.Bind.Retval, "wrong retval")

			test.validateBindSchema(t, event)
		}, "test_bind_af_inet6")
	})

	test.RunMultiMode(t, "bind-af-unknown-unix", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		args := []string{"bind", "AF_UNIX"}
		envs := []string{}

		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc(syscallTester, args, envs)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("%s: %w", out, err)
			}

			return nil
		}, func(event *model.Event, _ *rules.Rule) {
			assert.Equal(t, "bind", event.GetType(), "wrong event type")
			assert.Equal(t, uint16(unix.AF_UNIX), event.Bind.AddrFamily, "wrong address family")
			assert.Equal(t, uint16(0), event.Bind.Addr.Port, "wrong address port")
			assert.Equal(t, net.IPNet{IP: net.IP(nil), Mask: net.IPMask(nil)},
				event.Bind.Addr.IPNet, "wrong address")
			assert.Equal(t, int64(0), event.Bind.Retval, "wrong retval")

			test.validateBindSchema(t, event)
		}, "test_bind_af_unix")
	})
}

// TestBindSampleAfterFailure checks that a failed bind, kept because capture_all_errors is enabled,
// doesn't take the sampling slot of its endpoint: a later successful bind of the same process to the
// same endpoint must still be sampled for security profiles.
var _ = declare(TestBindSampleAfterFailure, testOpts{
	captureAllSyscallErrorsEnabled: true,
})

func TestBindSampleAfterFailure(t *testing.T) {
	SkipIfNotAvailable(t)

	// only AF_UNIX binds are approved, so AF_INET binds go through sampling
	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_bind_af_unix",
			Expression: `bind.addr.family == AF_UNIX && process.file.name == "syscall_tester"`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	if testEnvironment != DockerEnvironment && !ebpfLessEnabled {
		const containerID = "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"
		testCGroup, err := newCGroup("docker-"+containerID+".scope", "systemd")
		if err != nil {
			t.Fatal(err)
		}
		if err := testCGroup.create(); err != nil {
			t.Fatal(err)
		}
		defer testCGroup.remove(t)
		if err := testCGroup.enter(); err != nil {
			t.Fatal(err)
		}
		defer testCGroup.leave(t)
	}

	// hold a port on 0.0.0.0 so the first bind fails with EADDRINUSE, sparing `sa`'s sample slot
	holder, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, unix.IPPROTO_TCP)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if holder != -1 {
			unix.Close(holder)
		}
	}()
	if err := unix.Bind(holder, &unix.SockaddrInet4{}); err != nil {
		t.Fatal(err)
	}
	holderAddr, err := unix.Getsockname(holder)
	if err != nil {
		t.Fatal(err)
	}
	port := holderAddr.(*unix.SockaddrInet4).Port
	sa := &unix.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}}

	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, unix.IPPROTO_TCP)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)

	err = test.GetProbeEvent(func() error {
		if err := unix.Bind(fd, sa); !errors.Is(err, unix.EADDRINUSE) {
			return fmt.Errorf("expected EADDRINUSE, got %v", err)
		}
		err := unix.Close(holder)
		holder = -1
		if err != nil {
			return err
		}
		return unix.Bind(fd, sa)
	}, func(event *model.Event) bool {
		// skip the 0.0.0.0 bind, whose sample would hide a discarded bind to `sa`
		if event.Bind.Addr.Port != uint16(port) || event.Bind.Addr.IPNet.String() != "127.0.0.1/32" {
			return false
		}
		assert.Equal(t, int64(0), event.Bind.Retval, "the failed bind shouldn't be sampled")
		assert.True(t, event.IsSavedByActivityDumps(), "the successful bind should be a sample")
		return true
	}, getEventTimeout, model.BindEventType)
	if err != nil {
		t.Fatal(err)
	}
}
