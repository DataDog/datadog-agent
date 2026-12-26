// Package proto mirrors runtime/dynpoc.h and implements the agent side of
// the shared-memory protocol.
package proto

import (
	"encoding/binary"
	"errors"
	"fmt"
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
	Version   = 24
	ArchAMD64 = 1
	ArchARM64 = 2

	MaxProbes = 64
	CmdData   = 4096

	DNNameMax    = 64
	MaxSites     = 64
	SiteMaxLen   = 16
	MaxRetired   = 1024
	ProbeIDBits  = 6
	ProbeGenMask = 0x3ff
	OutRingCap   = 1 << 23
	DropRingCap  = 1 << 14
	BRingBusy    = 1 << 31
	BRingDiscard = 1 << 30
	FXRegFP      = 1
	FXRegLR      = 2
	OpDNVar      = 5
	OpDNMap      = 6
	OpDNMapWrite = 7

	OpConfig    = 1
	OpAllocNear = 2
	OpWrite     = 3
	OpReset     = 8
	OpFree      = 9
	OpPatchSet  = 10

	// PatchExpect is the PatchRec flag: Expect holds the expected live
	// bytes.
	PatchExpect = 1
)

// PatchRec is one site of OpPatchSet (struct dynpoc_patch_rec).
type PatchRec struct {
	Addr, Lo, Hi uint64
	Len, Flags   uint32
	Data, Expect [SiteMaxLen]byte
}

// patchRecSize is the size of struct dynpoc_patch_rec.
const patchRecSize = 3*8 + 2*4 + 2*SiteMaxLen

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
	buf := make([]byte, 0, len(recs)*patchRecSize)
	for _, r := range recs {
		buf = binary.LittleEndian.AppendUint64(buf, r.Addr)
		buf = binary.LittleEndian.AppendUint64(buf, r.Lo)
		buf = binary.LittleEndian.AppendUint64(buf, r.Hi)
		buf = binary.LittleEndian.AppendUint32(buf, r.Len)
		buf = binary.LittleEndian.AppendUint32(buf, r.Flags)
		buf = append(buf, r.Data[:]...)
		buf = append(buf, r.Expect[:]...)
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

// Probe mirrors struct dynpoc_probe.
type Probe struct {
	Enabled uint64
	Hits    uint64

	Cookie   uint64
	InjectPC uint64

	RelocPC  uint64
	OrigPC   uint64
	RelocLen uint64

	TrapPC   uint64
	TrapStub uint64

	Faults     uint64
	Disabled   uint32
	LastSig    uint32
	LastPC     uint64
	LastAddr   uint64
	TestInject uint32
	TestEvery  uint32

	Gen      uint32
	Inflight uint32
	Next     uint32
	PadNext  uint32
}

// Remap mirrors struct dynpoc_remap.
type Remap struct {
	RelocPC  uint64
	OrigPC   uint64
	RelocLen uint64
	TrapPC   uint64
	TrapStub uint64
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
	Lock       uint32
	Pad2       uint32
	Cap        uint64
	Dropped    uint64
	DataOffset uint64
	Pad3       [4]uint64
}

// Cmd mirrors struct dynpoc_cmd.
type Cmd struct {
	Op, Len   uint32
	Addr, Arg uint64
	Lo, Hi    uint64
	Data      [CmdData]byte
}

// Shm mirrors struct dynpoc_shm.
type Shm struct {
	Magic      uint64
	Version    uint32
	Arch       uint32
	Pid        uint64
	Ready      uint64
	CommonAddr uint64
	ShmSize    uint64
	ExeBias    uint64

	OffGM       uint64
	OffMG0      uint64
	OffGSchedSP uint64
	OffGStackHi uint64
	OffGGoid    uint64
	OffMProcid  uint64
	OffGStackLo uint64
	OffMCurg    uint64
	OffMGsignal uint64

	AsyncPreemptOffAddr uint64

	CmdSeq     uint64
	AckSeq     uint64
	Result     int64
	ResultAddr uint64

	StatSTWRounds     uint64
	StatSTWRetries    uint64
	StatSTWThreadsMax uint64
	StatSTWLastNs     uint64
	StatSTWMaxNs      uint64
	StatDropped       uint64
	StatHandlerCalls  uint64
	StatRetryPCInside uint64
	StatRetryNested   uint64
	StatRetryTimeout  uint64

	StatTrampDualMapped uint64
	StatTrampRWX        uint64
	StatSigReinstalls   uint64
	StatFaultRemaps     uint64
	StatAbortsFault     uint64
	StatAbortsBudget    uint64
	StatWatchdogSignals uint64
	StatProbesDisabled  uint64
	StatLeaseExpiries   uint64
	StatSitesRestored   uint64
	StatCopyFaults      uint64
	StatTrapHits        uint64
	StatRetryStack      uint64
	StatSTWBusy         uint64
	StatTextTorn        uint64
	StatTextStale       uint64
	StatSkipNoG         uint64
	StatSkipNotCurg     uint64
	StatSkipG0Low       uint64
	StatTrampFreed      uint64
	StatTrampReused     uint64
	StatReclaims        uint64
	StatReclaimDeferred uint64
	StatSigInProbe      uint64
	StatScanStale       uint64
	StatRunInGC         uint64
	Restoring           uint64
	StatSTWAlt          uint64
	StatSigFwdStale     uint64
	StatSigChainLoops   uint64
	StatSTWURGKept      uint64

	FaultLimit  uint64
	RunBudgetNs uint64
	TestGCFlag  uint64

	Heartbeat uint64
	LeaseNs   uint64

	NSites   uint32
	PadSites uint32
	Sites    [MaxSites]Site

	Cmd    Cmd
	Probes [MaxProbes]Probe

	NRetired uint64
	Retired  [MaxRetired]Remap

	OutRing    BRing
	DropRing   BRing
	StatDNRuns uint64

	OutRingData  [OutRingCap]byte
	DropRingData [DropRingCap]byte
}

// Client is a connection to the runtime in one process.
type Client struct {
	mem []byte
	S   *Shm
	// last is the sequence number of the last command sent.
	last uint64
}

// Open maps the runtime's shared memory, from the file descriptor fd that
// the tracer passed, and waits for the runtime to be ready. It does not keep
// fd.
func Open(fd int, timeout time.Duration) (_ *Client, retErr error) {
	deadline := time.Now().Add(timeout)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return nil, err
	}
	size := int(unsafe.Sizeof(Shm{}))
	if st.Size < int64(size) {
		return nil, fmt.Errorf("shared memory of %d bytes, want %d", st.Size, size)
	}
	// The runtime seals the memfd's size. Unsealed, the target could shrink
	// it, and the agent's next access past the new end would fault.
	seals, err := fcntl(fd, fGetSeals, 0)
	if err != nil {
		return nil, fmt.Errorf("shared memory seals: %w", err)
	}
	if seals&fSealShrink == 0 {
		return nil, errors.New("shared memory is not sealed against shrinking")
	}
	mem, err := syscall.Mmap(fd, 0, size,
		syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		return nil, err
	}
	c := &Client{mem: mem, S: (*Shm)(unsafe.Pointer(&mem[0]))}
	defer func() {
		if retErr != nil {
			_ = c.Close()
		}
	}()
	c.last = atomic.LoadUint64(&c.S.CmdSeq)
	for atomic.LoadUint64(&c.S.Magic) != Magic ||
		atomic.LoadUint64(&c.S.Ready) != 1 {
		if time.Now().After(deadline) {
			return nil, errors.New("runtime not ready")
		}
		time.Sleep(10 * time.Millisecond)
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
	return c, nil
}

// Close unmaps the shared memory. Nothing may use the client or what it
// returned (its S, a Lease that still runs) afterwards.
func (c *Client) Close() error {
	if c.mem == nil {
		return nil
	}
	err := syscall.Munmap(c.mem)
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

// cmdTimeout is how long Do waits for the runtime to execute a command.
const cmdTimeout = 10 * time.Second

// Do executes one command and returns the result address.
//
// If the runtime has not acknowledged the previous command (Do timed out
// on it), Do first waits for that, and fails without touching the mailbox
// if it still has not: a command overwritten while the runtime executes it
// would be executed with the new one's bytes. The previous command's
// result is lost either way, so the caller should reset the runtime
// (OpReset) before trusting its state again.
func (c *Client) Do(op uint32, addr, arg, lo, hi uint64, data []byte) (uint64, error) {
	if len(data) > CmdData {
		return 0, errors.New("command data too large")
	}
	if c.last != 0 && !c.waitAck(c.last, time.Now().Add(cmdTimeout)) {
		return 0, fmt.Errorf("op %d: the runtime is still executing an "+
			"earlier command", op)
	}
	cmd := &c.S.Cmd
	cmd.Op = op
	cmd.Len = uint32(len(data))
	cmd.Addr, cmd.Arg, cmd.Lo, cmd.Hi = addr, arg, lo, hi
	copy(cmd.Data[:], data)
	seq := atomic.LoadUint64(&c.S.CmdSeq) + 1
	atomic.StoreUint64(&c.S.CmdSeq, seq)
	// The runtime's control thread sleeps on the low 32 bits of CmdSeq.
	const futexWake = 1
	syscall.Syscall6(syscall.SYS_FUTEX,
		uintptr(unsafe.Pointer(&c.S.CmdSeq)), futexWake, 1 /* waiters */, 0, 0, 0)
	c.last = seq
	if !c.waitAck(seq, time.Now().Add(cmdTimeout)) {
		return 0, fmt.Errorf("op %d timed out", op)
	}
	if r := c.S.Result; r < 0 {
		return 0, fmt.Errorf("op %d: %w", op, syscall.Errno(-r))
	}
	return c.S.ResultAddr, nil
}

// waitAck waits until the runtime acknowledged command seq, or deadline.
func (c *Client) waitAck(seq uint64, deadline time.Time) bool {
	for atomic.LoadUint64(&c.S.AckSeq) != seq {
		if time.Now().After(deadline) {
			// The agent may have been stopped since the load, past the
			// deadline, while the runtime acknowledged.
			return atomic.LoadUint64(&c.S.AckSeq) == seq
		}
		time.Sleep(20 * time.Microsecond)
	}
	return true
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

// StartLease makes the runtime remove every probe if the agent stops
// incrementing the heartbeat for longer than lease (the agent died or
// hangs). A goroutine increments the heartbeat until the lease's Stop or
// EndHeartbeat.
func (c *Client) StartLease(lease time.Duration) *Lease {
	atomic.AddUint64(&c.S.Heartbeat, 1)
	atomic.StoreUint64(&c.S.LeaseNs, uint64(lease))
	l := &Lease{c: c, done: make(chan struct{}), exited: make(chan struct{})}
	go func() {
		defer close(l.exited)
		t := time.NewTicker(lease / 4)
		defer t.Stop()
		for {
			select {
			case <-l.done:
				return
			case <-t.C:
				atomic.AddUint64(&c.S.Heartbeat, 1)
			}
		}
	}()
	return l
}

// EndHeartbeat stops incrementing the heartbeat, and returns once the
// goroutine that increments it has exited. The lease stays: unless the agent
// starts another, the runtime removes every probe once it expires.
func (l *Lease) EndHeartbeat() {
	l.once.Do(func() { close(l.done) })
	<-l.exited
}

// Stop ends the lease: the runtime keeps the probes without a heartbeat.
func (l *Lease) Stop() {
	l.EndHeartbeat()
	atomic.StoreUint64(&l.c.S.LeaseNs, 0)
}

// ClearLease ends any lease, whoever started it, without stopping a
// heartbeat.
func (c *Client) ClearLease() {
	atomic.StoreUint64(&c.S.LeaseNs, 0)
}
