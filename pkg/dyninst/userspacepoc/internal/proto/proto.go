// Package proto mirrors runtime/dynpoc.h and implements the agent side of
// the shared-memory protocol.
package proto

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// Constants mirrored from dynpoc.h.
const (
	Magic     = 0x31434f504e5944
	Version   = 10
	ArchAMD64 = 1
	ArchARM64 = 2

	MaxProbes = 64
	MaxArgs   = 8
	StrMax    = 64
	CmdData   = 4096
	RingSlots = 65536

	DNNameMax    = 64
	MaxFXStores  = 8
	MaxSites     = 64
	SiteMaxLen   = 16
	MaxRetired   = 1024
	ProbeIDBits  = 6
	ProbeGenMask = 0x3ff
	OutRingCap   = 1 << 23
	DropRingCap  = 1 << 14
	BRingBusy    = 1 << 31
	BRingDiscard = 1 << 30
	ModeArgs     = 0
	ModeDyninst  = 1
	FXRegFP      = 1
	FXRegLR      = 2
	OpDNVar      = 5
	OpDNMap      = 6
	OpDNMapWrite = 7

	OpConfig    = 1
	OpAllocNear = 2
	OpWrite     = 3
	OpPatch     = 4
	OpReset     = 8

	// PatchExpect is the OpPatch arg flag: data holds the expected live
	// bytes after the new ones.
	PatchExpect = 1

	ArgInt    = 1
	ArgString = 2
	ArgFloat  = 3

	EvStrFault = 1
	EvStrTrunc = 2
	EvAborted  = 4
)

// Test injections (enum dynpoc_test_inject).
const (
	InjectNone = iota
	InjectSegv
	InjectHang
	InjectLock
	InjectRing
	InjectTrap
	InjectStack
)

// InjectByName maps the names the agents' -inject flag takes to values.
var InjectByName = map[string]uint32{
	"none": InjectNone, "segv": InjectSegv, "hang": InjectHang,
	"lock": InjectLock, "ring": InjectRing, "trap": InjectTrap,
	"stack": InjectStack,
}

// Arg mirrors struct dynpoc_arg.
type Arg struct {
	Kind, Reg0, Reg1, Pad uint32
}

// FXStore mirrors struct dynpoc_fx_store.
type FXStore struct {
	SPOff int32
	Reg   uint32
}

// Probe mirrors struct dynpoc_probe.
type Probe struct {
	Enabled uint64
	NArgs   uint32
	Mode    uint32
	Args    [MaxArgs]Arg
	Hits    uint64

	Cookie   uint64
	InjectPC uint64
	SPDelta  int32
	FPOff    int32
	FPSet    uint32
	NStores  uint32
	Stores   [MaxFXStores]FXStore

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

	Gen    uint32
	PadGen uint32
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

// Event mirrors struct dynpoc_event.
type Event struct {
	Seq     uint64
	ProbeID uint32
	Tid     uint32
	Goid    uint64
	TsNs    uint64
	NVals   uint32
	Flags   uint32
	Vals    [MaxArgs]uint64
	StrLen  uint32
	Pad0    uint32
	Str     [StrMax]byte
	Pad1    [80]byte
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
	RingOffset uint64

	OffGM       uint64
	OffMG0      uint64
	OffGSchedSP uint64
	OffGStackHi uint64
	OffGGoid    uint64
	OffMProcid  uint64
	OffGStackLo uint64
	OffMCurg    uint64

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
	StatReadErrors    uint64
	StatRetryPCInside uint64
	StatRetryNested   uint64
	StatRetryTimeout  uint64

	StatTextWritesProcMem  uint64
	StatTextWritesMprotect uint64
	StatTrampDualMapped    uint64
	StatTrampRWX           uint64
	StatSigReinstalls      uint64
	StatFaultRemaps        uint64
	StatAbortsFault        uint64
	StatAbortsBudget       uint64
	StatWatchdogSignals    uint64
	StatProbesDisabled     uint64
	StatLeaseExpiries      uint64
	StatSitesRestored      uint64
	StatCopyFaults         uint64
	StatTrapHits           uint64
	StatRetryStack         uint64
	StatSTWBusy            uint64
	StatTextRXFailures     uint64
	StatTextTorn           uint64
	StatTextStale          uint64
	StatSkipNoG            uint64
	StatSkipNotCurg        uint64
	StatSkipG0Low          uint64

	FaultLimit  uint64
	RunBudgetNs uint64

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

	RingHead     uint64
	PadHead      [7]uint64
	Ring         [RingSlots]Event
	OutRingData  [OutRingCap]byte
	DropRingData [DropRingCap]byte
}

func init() {
	if unsafe.Sizeof(Event{}) != 256 {
		panic(fmt.Sprintf("Event size %d", unsafe.Sizeof(Event{})))
	}
}

// Client is a connection to the runtime in one process.
type Client struct {
	mem  []byte
	S    *Shm
	tail uint64
	// last is the sequence number of the last command sent.
	last uint64
}

// Open maps /dev/shm/dynpoc.<pid> and waits for the runtime to be ready.
func Open(pid int, timeout time.Duration) (*Client, error) {
	path := fmt.Sprintf("/dev/shm/dynpoc.%d", pid)
	deadline := time.Now().Add(timeout)
	var f *os.File
	var err error
	for {
		f, err = os.OpenFile(path, os.O_RDWR, 0)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer f.Close()
	size := int(unsafe.Sizeof(Shm{}))
	mem, err := syscall.Mmap(int(f.Fd()), 0, size,
		syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		return nil, err
	}
	c := &Client{mem: mem, S: (*Shm)(unsafe.Pointer(&mem[0]))}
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
	if c.S.ShmSize != uint64(size) ||
		c.S.RingOffset != uint64(unsafe.Offsetof(Shm{}.Ring)) {
		return nil, fmt.Errorf("layout mismatch: runtime size %d ring %d, "+
			"agent size %d ring %d", c.S.ShmSize, c.S.RingOffset, size,
			unsafe.Offsetof(Shm{}.Ring))
	}
	if c.S.OutRing.DataOffset != uint64(unsafe.Offsetof(Shm{}.OutRingData)) {
		return nil, errors.New("layout mismatch: out ring data offset")
	}
	return c, nil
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
			return false
		}
		time.Sleep(20 * time.Microsecond)
	}
	return true
}

// Poll calls fn for up to max available events and returns the number
// consumed.
func (c *Client) Poll(max int, fn func(*Event)) int {
	n := 0
	for n < max {
		ev := &c.S.Ring[c.tail&(RingSlots-1)]
		if atomic.LoadUint64(&ev.Seq) != c.tail+1 {
			return n
		}
		fn(ev)
		atomic.StoreUint64(&ev.Seq, c.tail+RingSlots)
		c.tail++
		n++
	}
	return n
}

// BadRingRecords counts the times PollRing found a corrupt record header
// and dropped the rest of the ring.
var BadRingRecords uint64

// PollRing calls fn with the data of up to max committed records of a byte
// ring and returns the number consumed. The slice passed to fn is only valid
// during the call.
func PollRing(r *BRing, data []byte, max int, fn func([]byte)) int {
	n := 0
	cons := atomic.LoadUint64(&r.Cons)
	mask := r.Cap - 1
	var tmp []byte
	for n < max {
		prod := atomic.LoadUint64(&r.Prod)
		if cons >= prod {
			break
		}
		hdr := (*uint32)(unsafe.Pointer(&data[cons&mask]))
		h := atomic.LoadUint32(hdr)
		if h&BRingBusy != 0 {
			break
		}
		size := uint64(h &^ BRingDiscard)
		if size > r.Cap-8 || size > prod-cons-8 || r.Cap&(r.Cap-1) != 0 ||
			r.Cap > uint64(len(data)) {
			// A corrupt header: the rest of the ring cannot be framed.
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
		if off+size <= r.Cap {
			fn(data[off : off+size])
		} else {
			first := r.Cap - off
			tmp = append(tmp[:0], data[off:]...)
			tmp = append(tmp, data[:size-first]...)
			fn(tmp)
		}
		cons += 8 + (size+7)&^7
		atomic.StoreUint64(&r.Cons, cons)
		n++
	}
	return n
}

// StartLease makes the runtime remove every probe if the agent stops
// incrementing the heartbeat for longer than lease (the agent died or
// hangs). The returned function ends the lease.
func (c *Client) StartLease(lease time.Duration) (stop func()) {
	atomic.AddUint64(&c.S.Heartbeat, 1)
	atomic.StoreUint64(&c.S.LeaseNs, uint64(lease))
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(lease / 4)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				atomic.AddUint64(&c.S.Heartbeat, 1)
			}
		}
	}()
	return func() {
		close(done)
		atomic.StoreUint64(&c.S.LeaseNs, 0)
	}
}
