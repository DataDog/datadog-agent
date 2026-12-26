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
