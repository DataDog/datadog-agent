// Package proto mirrors runtime/dynpoc.h and implements the agent side of
// the protocol: requests over the handoff socket, which goload's control
// goroutine serves in the target, and the shared memory the runtime writes.
package proto

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// Constants mirrored from dynpoc.h.
const (
	Magic     = 0x31434f504e5944
	Version   = 25
	ArchAMD64 = 1
	ArchARM64 = 2

	MaxProbes = 64
	// ReqData is the most data a request carries.
	ReqData = 65536

	DNNameMax    = 64
	MaxSites     = 64
	SiteMaxLen   = 16
	ProbeIDBits  = 6
	ProbeGenMask = 0x3ff
	OutRingCap   = 1 << 23
	DropRingCap  = 1 << 14
	BRingBusy    = 1 << 31
	BRingDiscard = 1 << 30

	OpConfig      = 1
	OpAllocNear   = 2
	OpWrite       = 3
	OpDNVar       = 5
	OpDNMap       = 6
	OpDNMapWrite  = 7
	OpReset       = 8
	OpFree        = 9
	OpPatchSet    = 10
	OpProbeSet    = 11
	OpProbeRemap  = 12
	OpProbeLink   = 13
	OpProbeEnable = 14
	OpLease       = 15
	OpPing        = 16

	// OpReset's arg.
	ResetAgent  = 0
	ResetLease  = 1
	ResetClosed = 2

	// PatchExpect is the PatchRec flag: Expect holds the expected live
	// bytes.
	PatchExpect = 1

	// ReqHdrSize and RespSize are the sizes of struct dynpoc_req_hdr and
	// struct dynpoc_resp.
	ReqHdrSize = 40
	RespSize   = 16
)

// ReqHdr mirrors struct dynpoc_req_hdr.
type ReqHdr struct {
	Op, Len   uint32
	Addr, Arg uint64
	Lo, Hi    uint64
}

// Marshal appends the header's wire form to b.
func (h *ReqHdr) Marshal(b []byte) []byte {
	b = binary.LittleEndian.AppendUint32(b, h.Op)
	b = binary.LittleEndian.AppendUint32(b, h.Len)
	b = binary.LittleEndian.AppendUint64(b, h.Addr)
	b = binary.LittleEndian.AppendUint64(b, h.Arg)
	b = binary.LittleEndian.AppendUint64(b, h.Lo)
	return binary.LittleEndian.AppendUint64(b, h.Hi)
}

// Config mirrors struct dynpoc_config, OpConfig's data.
type Config struct {
	OffGM, OffMG0, OffGSchedSP, OffGStackHi uint64
	OffGGoid, OffMProcid, OffGStackLo       uint64
	OffMCurg, OffMGsignal                   uint64
	AsyncPreemptOffAddr                     uint64
	FaultLimit, RunBudgetNs, TestGCFlag     uint64
}

// ConfigReq sets the runtime's settings.
func ConfigReq(cfg Config) Req {
	return Req{Op: OpConfig, Data: bytesOf(&cfg)}
}

// Config sets the runtime's settings (OpConfig).
func (c *Client) Config(cfg Config) error {
	return c.Pipeline([]Req{ConfigReq(cfg)})[0].Err
}

// ProbeCfg mirrors struct dynpoc_probe_cfg, OpProbeSet's data.
type ProbeCfg struct {
	Cookie, InjectPC      uint64
	TestInject, TestEvery uint32
}

// ProbeSetReq gives probe slot i to a new probe, disabled and with no link
// and no fault-handling entries. Its result address is the slot's new
// generation.
func ProbeSetReq(i int, cfg ProbeCfg) Req {
	return Req{Op: OpProbeSet, Addr: uint64(i), Data: bytesOf(&cfg)}
}

// ProbeSet sends ProbeSetReq and returns the slot's new generation.
func (c *Client) ProbeSet(i int, cfg ProbeCfg) (uint32, error) {
	r := c.Pipeline([]Req{ProbeSetReq(i, cfg)})[0]
	return uint32(r.Addr), r.Err
}

// Remap mirrors struct dynpoc_remap, OpProbeRemap's data.
type Remap struct {
	RelocPC, OrigPC, RelocLen uint64
	TrapPC, TrapStub          uint64
}

// ProbeRemapReq sets the fault-handling entries of probe slot i.
func ProbeRemapReq(i int, r Remap) Req {
	return Req{Op: OpProbeRemap, Addr: uint64(i), Data: bytesOf(&r)}
}

// ProbeLinkReq sets the link of probe slot i.
func ProbeLinkReq(i int, next uint32) Req {
	return Req{Op: OpProbeLink, Addr: uint64(i), Arg: uint64(next)}
}

// ProbeEnableReq enables or disables probe slot i.
func ProbeEnableReq(i int, on bool) Req {
	var v uint64
	if on {
		v = 1
	}
	return Req{Op: OpProbeEnable, Addr: uint64(i), Arg: v}
}

// ProbeEnable sends ProbeEnableReq.
func (c *Client) ProbeEnable(i int, on bool) error {
	return c.Pipeline([]Req{ProbeEnableReq(i, on)})[0].Err
}

func bytesOf[T any](v *T) []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(v)), unsafe.Sizeof(*v))
}

// PatchRec is one site of OpPatchSet (struct dynpoc_patch_rec).
type PatchRec struct {
	Addr, Lo, Hi uint64
	Len, Flags   uint32
	Data, Expect [SiteMaxLen]byte
}

// PatchSet patches every site of recs in one stop of the world, or none
// (OpPatchSet).
func (c *Client) PatchSet(recs []PatchRec) error {
	if len(recs) == 0 {
		return nil
	}
	if len(recs) > MaxSites {
		return fmt.Errorf("a patch set of %d sites; the runtime takes %d",
			len(recs), MaxSites)
	}
	buf := make([]byte, 0, len(recs)*int(unsafe.Sizeof(PatchRec{})))
	for i := range recs {
		buf = append(buf, bytesOf(&recs[i])...)
	}
	_, err := c.Do(OpPatchSet, 0, uint64(len(recs)), 0, 0, buf)
	return err
}

// Test injections (enum dynpoc_test_inject).
const (
	InjectNone = iota
	InjectSegv
	InjectHang
	InjectLock
	InjectRing
	InjectTrap
	InjectStack
	InjectSpin
	InjectRingCommitted
)

// InjectByName maps the names the agents' -inject flag takes to values.
var InjectByName = map[string]uint32{
	"none": InjectNone, "segv": InjectSegv, "hang": InjectHang,
	"lock": InjectLock, "ring": InjectRing, "trap": InjectTrap,
	"stack": InjectStack, "spin": InjectSpin,
	"ring-committed": InjectRingCommitted,
}

// ProbeStat mirrors struct dynpoc_probe_stat.
type ProbeStat struct {
	Hits     uint64
	Faults   uint64
	Disabled uint32
	LastSig  uint32
	LastPC   uint64
	LastAddr uint64
	Gen      uint32
	Inflight uint32
	Enabled  uint32
	Pad      uint32
}

// Site mirrors struct dynpoc_site.
type Site struct {
	Addr   uint64
	Lo, Hi uint64
	Len    uint32
	Active uint32
	Orig   [SiteMaxLen]byte
}

// BRing mirrors struct dynpoc_bring.
type BRing struct {
	Cons       uint64
	Pad0       [7]uint64
	Prod       uint64
	Pad1       [7]uint64
	Cap        uint64
	Dropped    uint64
	DataOffset uint64
	Pad3       [5]uint64
}

// Shm mirrors struct dynpoc_shm. The runtime writes it all but the rings'
// Cons, and reads nothing else from it.
type Shm struct {
	Magic      uint64
	Version    uint32
	Arch       uint32
	Pid        uint64
	CommonAddr uint64
	ShmSize    uint64
	ExeBias    uint64

	StatSTWRounds       uint64
	StatSTWLastNs       uint64
	StatSTWMaxNs        uint64
	StatSTWWaitMaxNs    uint64
	StatSTWTotalNs      uint64
	StatSTWWaitTotalNs  uint64
	StatSTWOver10ms     uint64
	StatDropped         uint64
	StatHandlerCalls    uint64
	StatTrampDualMapped uint64
	StatTrampRWX        uint64
	StatSigReinstalls   uint64
	StatFaultRemaps     uint64
	StatAbortsFault     uint64
	StatAbortsBudget    uint64
	StatWatchdogSignals uint64
	StatProbesDisabled  uint64
	StatLeaseExpiries   uint64
	StatClosedResets    uint64
	StatSitesRestored   uint64
	StatCopyFaults      uint64
	StatTrapHits        uint64
	StatTextTorn        uint64
	StatTextStale       uint64
	StatSkipNoG         uint64
	StatSkipNotCurg     uint64
	StatSkipG0Low       uint64
	StatTrampFreed      uint64
	StatTrampReused     uint64
	StatReclaims        uint64
	StatSigInProbe      uint64
	StatRunInGC         uint64
	StatSigFwdStale     uint64
	StatSigChainLoops   uint64
	StatSTWURGKept      uint64
	StatWatchdogSleeps  uint64
	StatWatchdogWakes   uint64
	StatDNRuns          uint64

	NSites   uint32
	PadSites uint32
	Sites    [MaxSites]Site

	Probes [MaxProbes]ProbeStat

	OutRing  BRing
	DropRing BRing

	OutRingData  [OutRingCap]byte
	DropRingData [DropRingCap]byte
}

// Client is a connection to the runtime in one process: the requests go
// over the handoff socket, and the shared memory holds what the runtime
// publishes.
type Client struct {
	mem []byte
	S   *Shm

	conn net.Conn
	// mu serializes requests: the runtime answers them in order.
	mu    sync.Mutex
	resps chan resp
	// sent counts the requests sent and not answered yet.
	sent atomic.Int64
	// done is closed, and err set, when the connection fails.
	done chan struct{}
	err  error
}

type resp struct {
	result int64
	addr   uint64
}

// Open maps the runtime's shared memory, from the file descriptor shmFd
// that the tracer passed, and sends requests over conn, the connection
// the tracer handed it over on, which the client then owns. It does not
// keep shmFd.
func Open(shmFd int, conn net.Conn) (_ *Client, retErr error) {
	var st syscall.Stat_t
	if err := syscall.Fstat(shmFd, &st); err != nil {
		return nil, err
	}
	size := int(unsafe.Sizeof(Shm{}))
	if st.Size < int64(size) {
		return nil, fmt.Errorf("shared memory of %d bytes, want %d", st.Size, size)
	}
	// The runtime seals the memfd's size. Unsealed, the target could shrink
	// it, and the agent's next access past the new end would fault.
	seals, err := fcntl(shmFd, fGetSeals, 0)
	if err != nil {
		return nil, fmt.Errorf("shared memory seals: %w", err)
	}
	if seals&fSealShrink == 0 {
		return nil, errors.New("shared memory is not sealed against shrinking")
	}
	mem, err := syscall.Mmap(shmFd, 0, size,
		syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		return nil, err
	}
	c := &Client{mem: mem, S: (*Shm)(unsafe.Pointer(&mem[0])), conn: conn,
		resps: make(chan resp, MaxPipeline), done: make(chan struct{})}
	defer func() {
		if retErr != nil {
			_ = conn.Close()
			_ = syscall.Munmap(mem)
		}
	}()
	// The runtime fills the header before it returns the descriptor.
	if atomic.LoadUint64(&c.S.Magic) != Magic {
		return nil, errors.New("not the runtime's shared memory")
	}
	if v := c.S.Version; v != Version {
		return nil, fmt.Errorf("runtime protocol version %d, agent %d", v, Version)
	}
	if a, want := c.S.Arch, hostArch(); a != want {
		return nil, fmt.Errorf("runtime arch %d, agent %d", a, want)
	}
	if c.S.ShmSize != uint64(size) {
		return nil, fmt.Errorf("layout mismatch: runtime size %d, agent %d",
			c.S.ShmSize, size)
	}
	if c.S.OutRing.DataOffset != uint64(unsafe.Offsetof(Shm{}.OutRingData)) {
		return nil, errors.New("layout mismatch: out ring data offset")
	}
	go c.read()
	return c, nil
}

// read delivers the responses until the connection fails.
func (c *Client) read() {
	var b [RespSize]byte
	for {
		if _, err := io.ReadFull(c.conn, b[:]); err != nil {
			if err == io.ErrUnexpectedEOF || err == io.EOF {
				err = errors.New("the process closed the connection")
			}
			c.err = err
			close(c.done)
			return
		}
		// At most MaxPipeline requests are in flight, so a response finds
		// room.
		if c.sent.Add(-1) < 0 {
			_ = c.conn.Close()
			c.err = errors.New("a response to no request")
			close(c.done)
			return
		}
		c.resps <- resp{int64(binary.LittleEndian.Uint64(b[:])),
			binary.LittleEndian.Uint64(b[8:])}
	}
}

// Done is closed when the connection fails: the process exited, gave up on
// this agent (its lease expired), or Close closed it.
func (c *Client) Done() <-chan struct{} { return c.done }

// Close closes the connection, which makes the runtime remove every probe,
// and unmaps the shared memory. Nothing may use the client or what it
// returned (its S, a Lease that still runs) afterwards.
func (c *Client) Close() error {
	if c.mem == nil {
		return nil
	}
	err := c.conn.Close()
	<-c.done
	err = errors.Join(err, syscall.Munmap(c.mem))
	c.mem, c.S = nil, nil
	return err
}

const (
	fGetSeals   = 1034 // F_GET_SEALS.
	fSealShrink = 2    // F_SEAL_SHRINK.
)

func fcntl(fd, cmd, arg int) (int, error) {
	r, _, e := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), uintptr(cmd),
		uintptr(arg))
	if e != 0 {
		return 0, e
	}
	return int(r), nil
}

// hostArch is the Arch value of the architecture the agent runs on.
func hostArch() uint32 {
	if runtime.GOARCH == "arm64" {
		return ArchARM64
	}
	return ArchAMD64
}

// ReqTimeout is how long Do waits for the runtime's answer.
var ReqTimeout = 10 * time.Second

// ErrConn is the error of a request on a failed connection, which Do
// wraps.
var ErrConn = errors.New("connection to the process failed")

// Req is a request, for Pipeline.
type Req struct {
	Op                uint32
	Addr, Arg, Lo, Hi uint64
	Data              []byte
}

// MaxPipeline is the most requests a Pipeline sends.
const MaxPipeline = 4096

// Result is the answer to one request of a Pipeline.
type Result struct {
	Addr uint64
	Err  error
}

// FirstErr returns the first error of rs, or nil.
func FirstErr(rs []Result) error {
	for _, r := range rs {
		if r.Err != nil {
			return r.Err
		}
	}
	return nil
}

// Do executes one request and returns its result address. A request that
// gets no answer within ReqTimeout closes the connection: the runtime then
// removes every probe, and every later request fails with ErrConn.
func (c *Client) Do(op uint32, addr, arg, lo, hi uint64, data []byte) (uint64, error) {
	r := c.Pipeline([]Req{{op, addr, arg, lo, hi, data}})[0]
	return r.Addr, r.Err
}

// Pipeline sends the requests one after the other, without waiting for the
// answers, and then waits for them. The runtime executes every request in
// order, whether or not an earlier one failed, so each request must make
// sense after the failure of any before it. Pipeline returns one result per
// request; after a connection failure, the requests left unanswered fail
// with ErrConn. A pipeline makes the process's control goroutine run once
// for all its requests instead of once for each: in a process starved of
// CPU, where a goroutine waits long for its turn, an attach that sent one
// request at a time took seconds. Each answer must come within ReqTimeout
// of the one before, or the connection is closed, as with Do.
func (c *Client) Pipeline(reqs []Req) []Result {
	rs := make([]Result, len(reqs))
	fail := func(from int, err error) []Result {
		for i := from; i < len(reqs); i++ {
			rs[i].Err = fmt.Errorf("op %d: %w", reqs[i].Op, err)
		}
		return rs
	}
	if len(reqs) > MaxPipeline {
		return fail(0, errors.New("too many requests in a pipeline"))
	}
	for i, r := range reqs {
		if len(r.Data) > ReqData {
			rs[i].Err = fmt.Errorf("op %d: request data too large", r.Op)
		}
	}
	if FirstErr(rs) != nil {
		return rs
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case <-c.done:
		return fail(0, fmt.Errorf("%w: %v", ErrConn, c.err))
	default:
	}
	// The writes run while the answers come back, so that neither side
	// waits on a full socket buffer for the other.
	werr := make(chan error, 1)
	c.sent.Add(int64(len(reqs)))
	go func() {
		var buf []byte
		for _, r := range reqs {
			h := ReqHdr{Op: r.Op, Len: uint32(len(r.Data)), Addr: r.Addr,
				Arg: r.Arg, Lo: r.Lo, Hi: r.Hi}
			buf = append(h.Marshal(buf[:0]), r.Data...)
			if _, err := c.conn.Write(buf); err != nil {
				_ = c.conn.Close()
				werr <- err
				return
			}
		}
		werr <- nil
	}()
	t := time.NewTimer(ReqTimeout)
	defer t.Stop()
	for i := range reqs {
		var a resp
		select {
		case a = <-c.resps:
		case <-c.done:
			// The answers that came before the connection ended count.
			select {
			case a = <-c.resps:
			default:
				_ = c.conn.Close()
				<-werr
				return fail(i, fmt.Errorf("%w: %v", ErrConn, c.err))
			}
		case <-t.C:
			_ = c.conn.Close()
			<-c.done
			<-werr
			return fail(i, fmt.Errorf("%w: timed out", ErrConn))
		}
		rs[i].Addr = a.addr
		if a.result < 0 {
			rs[i].Err = fmt.Errorf("op %d: %w", reqs[i].Op,
				syscall.Errno(-a.result))
		}
		t.Reset(ReqTimeout)
	}
	<-werr
	return rs
}

// BadRingRecords counts the times PollRing found a corrupt record header
// and dropped the rest of the ring.
var BadRingRecords uint64

// PollRing calls fn with the data of up to max committed records of a byte
// ring and returns the number consumed. The slice passed to fn is only valid
// during the call. The target can write the whole ring, so a bad capacity
// or position drops the rest of the ring rather than reaching outside data
// or making an unaligned atomic load, which on arm64 is a fault that cannot
// be recovered.
func PollRing(r *BRing, data []byte, max int, fn func([]byte)) int {
	n := 0
	cons := atomic.LoadUint64(&r.Cons)
	capacity := atomic.LoadUint64(&r.Cap)
	if capacity < 16 || capacity&(capacity-1) != 0 ||
		capacity > uint64(len(data)) {
		atomic.AddUint64(&BadRingRecords, 1)
		atomic.StoreUint64(&r.Cons, atomic.LoadUint64(&r.Prod))
		return 0
	}
	mask := capacity - 1
	var tmp []byte
	for n < max {
		prod := atomic.LoadUint64(&r.Prod)
		if cons >= prod {
			break
		}
		if cons&7 != 0 {
			atomic.AddUint64(&BadRingRecords, 1)
			atomic.StoreUint64(&r.Cons, prod)
			break
		}
		hdr := (*uint32)(unsafe.Pointer(&data[cons&mask]))
		h := atomic.LoadUint32(hdr)
		if h&BRingBusy != 0 {
			break
		}
		size := uint64(h &^ BRingDiscard)
		if prod-cons < 8 || size > capacity-8 || (size+7)&^7 > prod-cons-8 {
			// A corrupt header: the rest of the ring cannot be framed. The
			// record's padded end must not pass prod, or cons would.
			atomic.AddUint64(&BadRingRecords, 1)
			cons = prod
			atomic.StoreUint64(&r.Cons, cons)
			break
		}
		if h&BRingDiscard != 0 {
			// Abandoned by an aborted run.
			cons += 8 + (size+7)&^7
			atomic.StoreUint64(&r.Cons, cons)
			continue
		}
		off := (cons + 8) & mask
		if off+size <= capacity {
			fn(data[off : off+size])
		} else {
			first := capacity - off
			tmp = append(tmp[:0], data[off:capacity]...)
			tmp = append(tmp, data[:size-first]...)
			fn(tmp)
		}
		cons += 8 + (size+7)&^7
		atomic.StoreUint64(&r.Cons, cons)
		n++
	}
	return n
}

// Lease is a lease that StartLease started.
type Lease struct {
	c      *Client
	once   sync.Once
	done   chan struct{}
	exited chan struct{}
}

// StartLease makes the runtime remove every probe and close the connection
// if the agent then sends nothing for longer than lease (the agent hangs or
// was stopped). A goroutine pings the runtime every lease/4, and at most
// every millisecond, until the lease's Stop or EndHeartbeat.
func (c *Client) StartLease(lease time.Duration) (*Lease, error) {
	if _, err := c.Do(OpLease, 0, uint64(lease), 0, 0, nil); err != nil {
		return nil, err
	}
	l := &Lease{c: c, done: make(chan struct{}), exited: make(chan struct{})}
	go func() {
		defer close(l.exited)
		t := time.NewTicker(max(lease/4, time.Millisecond))
		defer t.Stop()
		for {
			select {
			case <-l.done:
				return
			case <-c.done:
				return
			case <-t.C:
				_, _ = c.Do(OpPing, 0, 0, 0, 0, nil)
			}
		}
	}()
	return l, nil
}

// EndHeartbeat stops the pings, and returns once the goroutine that sends
// them has exited. The lease stays: unless the agent sends another request,
// the runtime removes every probe once it expires.
func (l *Lease) EndHeartbeat() {
	l.once.Do(func() { close(l.done) })
	<-l.exited
}

// Stop ends the lease: the runtime keeps the probes while the agent sends
// nothing.
func (l *Lease) Stop() error {
	l.EndHeartbeat()
	return l.c.ClearLease()
}

// ClearLease ends any lease, whoever started it.
func (c *Client) ClearLease() error {
	_, err := c.Do(OpLease, 0, 0, 0, 0, nil)
	return err
}
