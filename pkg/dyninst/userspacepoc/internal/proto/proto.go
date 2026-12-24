// Package proto mirrors runtime/dynpoc.h and implements the agent side of
// the shared-memory protocol.
package proto

import (
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// Constants mirrored from dynpoc.h.
const (
	Magic     = 0x31434f504e5944
	Version   = 1
	ArchAMD64 = 1
	ArchARM64 = 2

	MaxProbes = 64
	MaxArgs   = 8
	StrMax    = 64
	CmdData   = 4096
	RingSlots = 65536

	OpConfig    = 1
	OpAllocNear = 2
	OpWrite     = 3
	OpPatch     = 4

	ArgInt    = 1
	ArgString = 2
	ArgFloat  = 3

	EvStrFault = 1
	EvStrTrunc = 2
)

// Arg mirrors struct dynpoc_arg.
type Arg struct {
	Kind, Reg0, Reg1, Pad uint32
}

// Probe mirrors struct dynpoc_probe.
type Probe struct {
	Enabled uint64
	NArgs   uint32
	Pad     uint32
	Args    [MaxArgs]Arg
	Hits    uint64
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

	Cmd    Cmd
	Probes [MaxProbes]Probe

	RingHead uint64
	PadHead  [7]uint64
	Ring     [RingSlots]Event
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
	for atomic.LoadUint64(&c.S.Magic) != Magic ||
		atomic.LoadUint64(&c.S.Ready) != 1 {
		if time.Now().After(deadline) {
			return nil, errors.New("runtime not ready")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if c.S.ShmSize != uint64(size) ||
		c.S.RingOffset != uint64(unsafe.Offsetof(Shm{}.Ring)) {
		return nil, fmt.Errorf("layout mismatch: runtime size %d ring %d, "+
			"agent size %d ring %d", c.S.ShmSize, c.S.RingOffset, size,
			unsafe.Offsetof(Shm{}.Ring))
	}
	return c, nil
}

// Do executes one command and returns the result address.
func (c *Client) Do(op uint32, addr, arg, lo, hi uint64, data []byte) (uint64, error) {
	if len(data) > CmdData {
		return 0, errors.New("command data too large")
	}
	cmd := &c.S.Cmd
	cmd.Op = op
	cmd.Len = uint32(len(data))
	cmd.Addr, cmd.Arg, cmd.Lo, cmd.Hi = addr, arg, lo, hi
	copy(cmd.Data[:], data)
	seq := atomic.LoadUint64(&c.S.CmdSeq) + 1
	atomic.StoreUint64(&c.S.CmdSeq, seq)
	deadline := time.Now().Add(10 * time.Second)
	for atomic.LoadUint64(&c.S.AckSeq) != seq {
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("op %d timed out", op)
		}
		time.Sleep(20 * time.Microsecond)
	}
	if r := c.S.Result; r < 0 {
		return 0, fmt.Errorf("op %d: %w", op, syscall.Errno(-r))
	}
	return c.S.ResultAddr, nil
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
