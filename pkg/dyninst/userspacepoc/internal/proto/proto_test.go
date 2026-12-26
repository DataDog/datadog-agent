//go:build linux

package proto

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
)

// serve answers the requests on conn like the control goroutine: one
// answer per request, in order, with the request's Arg as the address and
// EINVAL for OpPing. It closes conn after answering max requests.
func serve(conn net.Conn, max int) {
	defer conn.Close()
	var h [ReqHdrSize]byte
	for n := 0; n < max; n++ {
		if _, err := io.ReadFull(conn, h[:]); err != nil {
			return
		}
		op := binary.LittleEndian.Uint32(h[0:])
		l := binary.LittleEndian.Uint32(h[4:])
		arg := binary.LittleEndian.Uint64(h[16:])
		if _, err := io.CopyN(io.Discard, conn, int64(l)); err != nil {
			return
		}
		var r [RespSize]byte
		if op == OpPing {
			res := -int64(syscall.EINVAL)
			binary.LittleEndian.PutUint64(r[0:], uint64(res))
		}
		binary.LittleEndian.PutUint64(r[8:], arg)
		if _, err := conn.Write(r[:]); err != nil {
			return
		}
	}
}

func testClient(t *testing.T, max int) *Client {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	conn := func(fd int) net.Conn {
		f := os.NewFile(uintptr(fd), "socket")
		defer f.Close()
		c, err := net.FileConn(f)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	go serve(conn(fds[1]), max)
	c := &Client{conn: conn(fds[0]), resps: make(chan resp, MaxPipeline),
		done: make(chan struct{})}
	go c.read()
	t.Cleanup(func() { c.conn.Close(); <-c.done })
	return c
}

// Each request gets its own answer, in order; a failed request leaves the
// later ones to run; and a batch larger than the socket's buffers in both
// directions completes.
func TestPipeline(t *testing.T) {
	c := testClient(t, 1<<20 /* max */)
	data := make([]byte, ReqData)
	var reqs []Req
	for i := range MaxPipeline {
		op := uint32(OpWrite)
		if i == 3 {
			op = OpPing
		}
		reqs = append(reqs, Req{Op: op, Arg: uint64(i), Data: data[:i%5*1000]})
	}
	reqs[7].Data = data
	rs := c.Pipeline(reqs)
	for i, r := range rs {
		if i == 3 {
			if !errors.Is(r.Err, syscall.EINVAL) {
				t.Fatalf("request 3: %v, want EINVAL", r.Err)
			}
			continue
		}
		if r.Err != nil || r.Addr != uint64(i) {
			t.Fatalf("request %d: %#x, %v", i, r.Addr, r.Err)
		}
	}
}

// The answers that came before the connection ended stand, and the
// requests left fail with ErrConn, as does any later one.
func TestPipelineConnEnds(t *testing.T) {
	c := testClient(t, 2 /* max */)
	reqs := make([]Req, 4)
	for i := range reqs {
		reqs[i] = Req{Op: OpWrite, Arg: uint64(i + 10)}
	}
	rs := c.Pipeline(reqs)
	for i, r := range rs {
		if i < 2 {
			if r.Err != nil || r.Addr != uint64(i+10) {
				t.Fatalf("request %d: %#x, %v", i, r.Addr, r.Err)
			}
		} else if !errors.Is(r.Err, ErrConn) {
			t.Fatalf("request %d: %v, want ErrConn", i, r.Err)
		}
	}
	if _, err := c.Do(OpWrite, 0, 0, 0, 0, nil); !errors.Is(err, ErrConn) {
		t.Fatalf("after the end: %v, want ErrConn", err)
	}
}
