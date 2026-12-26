//go:build linux && (amd64 || arm64)

package goload

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

// The control goroutine: the goroutine that calls Serve executes the
// agent's requests, by calling the runtime's entry points on the C stack,
// and makes the stops of Go's world that patches need. The runtime has no
// thread of its own for requests: its only thread is the watchdog.

// The request protocol, mirrored from dynpoc.h.
const (
	reqData     = 65536
	reqHdrSize  = 40
	opReset     = 8
	opLease     = 15
	opPing      = 16
	resetLease  = 1
	resetClosed = 2
	// cmdSTW is the return of dynpoc_exec and dynpoc_resume when the
	// request needs a stop of Go's world.
	cmdSTW = 1
)

// cReq mirrors struct dynpoc_req in runtime.c.
type cReq struct {
	hdr  reqHdr
	data [reqData]byte
	resp cResp
}

type reqHdr struct {
	op, len   uint32
	addr, arg uint64
	lo, hi    uint64
}

type cResp struct {
	result int64
	addr   uint64
}

// Serve serves the agent's requests on conn, the connection the runtime was
// handed over on, until the connection fails. The runtime then restores
// every site it patched and disables every probe, and Serve closes conn and
// returns the error. A request for a lease (DYNPOC_OP_LEASE) makes a read
// or a write that waits longer than the lease fail too: the agent hangs, or
// was stopped, or sends requests without reading the responses. Only one
// Serve runs at a time.
func (rt *Runtime) Serve(conn *net.UnixConn) error {
	rt.serving.Lock()
	defer rt.serving.Unlock()
	var lease time.Duration
	var hb [reqHdrSize]byte
	var out [16]byte
	for {
		if err := readFull(conn, hb[:], lease); err != nil {
			return rt.end(conn, err)
		}
		le := binary.LittleEndian
		h := reqHdr{op: le.Uint32(hb[0:]), len: le.Uint32(hb[4:]),
			addr: le.Uint64(hb[8:]), arg: le.Uint64(hb[16:]),
			lo: le.Uint64(hb[24:]), hi: le.Uint64(hb[32:])}
		if h.len > reqData {
			return rt.end(conn, errors.New("goload: request too large"))
		}
		if err := readFull(conn, rt.req.data[:h.len], lease); err != nil {
			return rt.end(conn, err)
		}
		var res cResp
		switch h.op {
		case opLease:
			lease = time.Duration(min(h.arg, 1<<62))
		case opPing:
		default:
			rt.req.hdr = h
			rt.run()
			res = rt.req.resp
		}
		le.PutUint64(out[0:], uint64(res.result))
		le.PutUint64(out[8:], res.addr)
		if err := writeFull(conn, out[:], lease); err != nil {
			return rt.end(conn, err)
		}
	}
}

// readFull fills b from conn. With a lease, each read waits at most the
// lease for the agent's next bytes. A read that times out with no byte
// pending in the socket means that the agent sent nothing for that long.
// One that times out with bytes pending means only that this goroutine ran
// late: Go fails a read whose deadline passed before it looks at the
// socket, which a goroutine starved of CPU for longer than the lease does
// even when the agent's pings are waiting. The next read then takes those
// bytes with no deadline, which a goroutine that runs late again could not
// meet either.
func readFull(conn *net.UnixConn, b []byte, lease time.Duration) error {
	late := false
	for n := 0; n < len(b); {
		var deadline time.Time
		if lease > 0 && !late {
			deadline = time.Now().Add(lease)
		}
		if err := conn.SetReadDeadline(deadline); err != nil {
			return err
		}
		m, err := conn.Read(b[n:])
		n += m
		late = false
		if err == nil || m > 0 {
			continue
		}
		if err == io.EOF && n > 0 {
			return io.ErrUnexpectedEOF
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() && pending(conn) {
			late = true
			continue
		}
		return err
	}
	return nil
}

// writeFull writes b to conn. With a lease, each write waits at most the
// lease for room in the socket's buffer, which the agent makes by reading
// responses. As in readFull, a write that times out while the socket has
// room means only that this goroutine ran late, and the next write takes
// no deadline.
func writeFull(conn *net.UnixConn, b []byte, lease time.Duration) error {
	late := false
	for n := 0; n < len(b); {
		var deadline time.Time
		if lease > 0 && !late {
			deadline = time.Now().Add(lease)
		}
		if err := conn.SetWriteDeadline(deadline); err != nil {
			return err
		}
		m, err := conn.Write(b[n:])
		n += m
		late = false
		if err == nil || m > 0 {
			continue
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() && writable(conn) {
			late = true
			continue
		}
		return err
	}
	return nil
}

// pollFd mirrors struct pollfd.
type pollFd struct {
	fd      int32
	events  int16
	revents int16
}

const pollOut = 0x4

// writable reports whether conn's send buffer has room.
func writable(conn *net.UnixConn) bool {
	rc, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	var ready bool
	if err := rc.Control(func(fd uintptr) {
		p := pollFd{fd: int32(fd), events: pollOut}
		var zero syscall.Timespec
		n, _, errno := syscall.Syscall6(syscall.SYS_PPOLL,
			uintptr(unsafe.Pointer(&p)), 1, /* nfds */
			uintptr(unsafe.Pointer(&zero)), 0 /* sigmask */, 0, 0)
		ready = errno == 0 && n == 1 && p.revents&pollOut != 0
	}); err != nil {
		return false
	}
	return ready
}

// pending reports whether bytes wait to be read on conn.
func pending(conn *net.UnixConn) bool {
	rc, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	var n int32
	var errno syscall.Errno
	if err := rc.Control(func(fd uintptr) {
		_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, fd,
			syscall.TIOCINQ, uintptr(unsafe.Pointer(&n)))
	}); err != nil {
		return false
	}
	return errno == 0 && n > 0
}

// end resets the runtime for a connection that failed with err, closes it,
// and returns err. The reset comes first: an agent that reads end-of-file
// knows the sites are restored.
func (rt *Runtime) end(conn *net.UnixConn, err error) error {
	why := uint64(resetClosed)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		why = resetLease
	}
	rt.req.hdr = reqHdr{op: opReset, arg: why}
	rt.run()
	_ = conn.Close()
	return err
}

// run executes the request in rt.req, with the stops of Go's world it asks
// for.
func (rt *Runtime) run() {
	r := callC(rt.exec, rt.stack)
	for r == cmdSTW {
		rt.stopped()
		r = callC(rt.resume, rt.stack)
	}
}

// stopped calls dynpoc_stw_act with Go's world stopped. Everything the
// runtime needs is prepared before the stop: between the stop and the start
// the goroutine runs only callC, which is NOSPLIT, on the C stack, so it
// allocates nothing and takes no lock. What follows runs as it does after
// the runtime's own stops: startTheWorld may grow the goroutine's stack,
// and stopTheWorld keeps it from being preempted until the start. The
// goroutine stays on its thread across the stop.
func (rt *Runtime) stopped() {
	runtime.LockOSThread()
	callC(rt.stwBegin, rt.stack)
	w := stopFn(0 /* reason: unknown */)
	callC(rt.stwAct, rt.stack)
	startFn(w)
	callC(rt.stwEnd, rt.stack)
	runtime.UnlockOSThread()
}
