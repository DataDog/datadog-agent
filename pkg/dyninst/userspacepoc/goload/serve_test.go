//go:build linux && (amd64 || arm64)

package goload

import (
	"errors"
	"net"
	"os"
	"syscall"
	"testing"
	"time"
)

func socketPair(t *testing.T) (*net.UnixConn, *net.UnixConn) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	conn := func(fd int) *net.UnixConn {
		f := os.NewFile(uintptr(fd), "socket")
		defer f.Close()
		c, err := net.FileConn(f)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c.(*net.UnixConn)
	}
	return conn(fds[0]), conn(fds[1])
}

// A read whose deadline passes before it looks at the socket must still
// take the bytes waiting there: the agent sent them in time, and only the
// control goroutine ran late.
func TestReadFullLate(t *testing.T) {
	a, b := socketPair(t)
	want := []byte("0123456789")
	if _, err := b.Write(want); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(want))
	if err := readFull(a, got, time.Nanosecond /* lease */); err != nil {
		t.Fatalf("readFull with the bytes waiting: %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestReadFullTimeout(t *testing.T) {
	a, b := socketPair(t)
	if _, err := b.Write([]byte("01234")); err != nil {
		t.Fatal(err)
	}
	err := readFull(a, make([]byte, 10), time.Millisecond /* lease */)
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("readFull with the agent silent: %v, want a timeout", err)
	}
}

// An agent that sends requests without reading the responses fills the
// socket: the write of a response must then fail within the lease, as a
// read does when the agent sends nothing.
func TestWriteFullTimeout(t *testing.T) {
	a, _ := socketPair(t)
	if err := syscall.SetsockoptInt(sockFd(t, a), syscall.SOL_SOCKET,
		syscall.SO_SNDBUF, 4096); err != nil {
		t.Fatal(err)
	}
	out := make([]byte, 16)
	done := make(chan error, 1)
	go func() {
		for {
			if err := writeFull(a, out, 10*time.Millisecond /* lease */); err != nil {
				done <- err
				return
			}
		}
	}()
	select {
	case err := <-done:
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			t.Fatalf("writeFull to a full socket: %v, want a timeout", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("writeFull to a full socket did not return")
	}
}

// A write whose deadline passes before it looks at the socket must still
// go through when the socket has room.
func TestWriteFullLate(t *testing.T) {
	a, b := socketPair(t)
	want := []byte("0123456789")
	if err := writeFull(a, want, time.Nanosecond /* lease */); err != nil {
		t.Fatalf("writeFull with room in the socket: %v", err)
	}
	got := make([]byte, len(want))
	if err := readFull(b, got, 0 /* lease */); err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func sockFd(t *testing.T, c *net.UnixConn) int {
	rc, err := c.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var fd int
	if err := rc.Control(func(f uintptr) { fd = int(f) }); err != nil {
		t.Fatal(err)
	}
	return fd
}
