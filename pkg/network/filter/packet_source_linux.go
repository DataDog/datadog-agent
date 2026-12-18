// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package filter exposes interfaces and implementations for packet capture
package filter

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"sync"
	"syscall"
	"time"

	manager "github.com/DataDog/ebpf-manager"
	"github.com/google/gopacket"
	"github.com/google/gopacket/afpacket"
	"github.com/google/gopacket/layers"
	"golang.org/x/net/bpf"
	"golang.org/x/sys/unix"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	telemetryModuleName = "network_tracer__filter"
	defaultSnapLen      = 4096
)

// Telemetry
var packetSourceTelemetry = struct {
	polls     *telemetry.StatCounterWrapper
	processed *telemetry.StatCounterWrapper
	captured  *telemetry.StatCounterWrapper
	dropped   *telemetry.StatCounterWrapper
}{
	telemetry.NewStatCounterWrapper(telemetryimpl.GetCompatComponent(), telemetryModuleName, "polled_packets", []string{}, "Counter measuring the number of polled packets"),
	telemetry.NewStatCounterWrapper(telemetryimpl.GetCompatComponent(), telemetryModuleName, "processed_packets", []string{}, "Counter measuring the number of processed packets"),
	telemetry.NewStatCounterWrapper(telemetryimpl.GetCompatComponent(), telemetryModuleName, "captured_packets", []string{}, "Counter measuring the number of captured packets"),
	telemetry.NewStatCounterWrapper(telemetryimpl.GetCompatComponent(), telemetryModuleName, "dropped_packets", []string{}, "Counter measuring the number of dropped packets"),
}

// AFPacketSource provides a packet socket attached to an eBPF SOCKET_FILTER
type AFPacketSource struct {
	*afpacket.TPacket
	// store AFPacketInfo used to visit packets to avoid malloc on a per-packet basis
	afPacketInfo *AFPacketInfo

	// stripLinkLayer is set when the socket is SOCK_DGRAM: packets then start at
	// their network header instead of their link-layer header.
	stripLinkLayer bool

	// pcapMu is used to synchronize access to afpacket.TPacket.
	// Consumers use a read lock, and Close() uses an exclusive lock.
	pcapMu sync.RWMutex
	exit   chan struct{}
}

// AFPacketInfo holds information about a packet
type AFPacketInfo struct {
	// PktType corresponds to sll_pkttype in the
	// sockaddr_ll struct; see packet(7)
	// https://man7.org/linux/man-pages/man7/packet.7.html
	PktType uint8
	// firstLayer is the layer type the packet data starts with. It is left
	// zero, which stands for Ethernet, on SOCK_RAW sockets.
	firstLayer  gopacket.LayerType
	originalLen int
	capturedLen int
}

// PacketType returns the packet direction type
func (a *AFPacketInfo) PacketType() uint8 {
	return a.PktType
}

// LinkLayerType returns the gopacket layer type the packet data starts with.
// A SOCK_RAW source delivers Ethernet frames. A source created with
// OptStripLinkLayer delivers packets starting at their network header, so this
// returns LayerTypeIPv4 or LayerTypeIPv6.
func (a *AFPacketInfo) LinkLayerType() gopacket.LayerType {
	if a.firstLayer == gopacket.LayerTypeZero {
		return layers.LayerTypeEthernet
	}
	return a.firstLayer
}

// OriginalLength returns the packet length before capture truncation.
func (a *AFPacketInfo) OriginalLength() int {
	return a.originalLen
}

// CapturedLength returns the number of bytes supplied to the visitor.
func (a *AFPacketInfo) CapturedLength() int {
	return a.capturedLen
}

// GetPacketInfoBuffer returns a pointer to AFPacketInfo which is reused between calls
func (p *AFPacketSource) GetPacketInfoBuffer() *AFPacketInfo {
	return p.afPacketInfo
}

type packetSourceConfig struct {
	snapLen        uint16
	stripLinkLayer bool
}

// Option configures AFPacketSource
type Option func(*packetSourceConfig)

// OptSnapLen specifies the maximum length of the packet to read
//
// Defaults to 4096 bytes
func OptSnapLen(v uint16) Option {
	return func(p *packetSourceConfig) {
		p.snapLen = v
	}
}

// OptStripLinkLayer opens the source as a SOCK_DGRAM packet socket instead of
// SOCK_RAW: the kernel removes the link-layer header, if the device has one,
// before running the socket filter and delivering the packet. Every packet then
// starts at its network header whatever the device's link layer, including
// raw-IP devices without a link-layer header (ARPHRD_NONE, such as WireGuard or
// tun), on which a SOCK_RAW socket would also deliver packets starting at the
// network header.
//
// The lengths in AFPacketInfo then exclude the link-layer header too.
//
// Socket filters attached to such a source must read the network protocol from
// skb->protocol and the network header from offset 0, and AFPacketInfo's
// LinkLayerType reports LayerTypeIPv4 or LayerTypeIPv6 for each packet.
func OptStripLinkLayer() Option {
	return func(p *packetSourceConfig) {
		p.stripLinkLayer = true
	}
}

// NewAFPacketSource creates an AFPacketSource using the provided BPF filter
func NewAFPacketSource(size uint32, opts ...Option) (*AFPacketSource, error) {
	cfg := packetSourceConfig{
		snapLen: defaultSnapLen,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.snapLen == 0 {
		return nil, errors.New("SnapLen should be greater than zero")
	}

	frameSize, blockSize, numBlocks, err := afpacketComputeSize(size, cfg.snapLen, uint32(os.Getpagesize()))
	if err != nil {
		return nil, fmt.Errorf("error computing mmap'ed buffer parameters: %w", err)
	}

	socketType := afpacket.SocketRaw
	if cfg.stripLinkLayer {
		socketType = afpacket.SocketDgram
	}

	log.Debugf("creating tpacket source with socket_type=%s frame_size=%d block_size=%d num_blocks=%d", socketType, frameSize, blockSize, numBlocks)
	rawSocket, err := afpacket.NewTPacket(
		afpacket.OptPollTimeout(time.Second),
		afpacket.OptFrameSize(frameSize),
		afpacket.OptBlockSize(blockSize),
		afpacket.OptNumBlocks(numBlocks),
		afpacket.OptAddPktType(true),
		afpacket.OptTPacketVersion(afpacket.TPacketVersion3),
		afpacket.OptSocketType(socketType),
	)
	if err != nil {
		return nil, fmt.Errorf("error creating packet socket: %s", err)
	}

	ps := &AFPacketSource{
		TPacket:        rawSocket,
		afPacketInfo:   &AFPacketInfo{},
		stripLinkLayer: cfg.stripLinkLayer,
		exit:           make(chan struct{}),
	}
	go ps.pollStats()

	return ps, nil
}

// SetEbpf attaches an eBPF socket filter to the AFPacketSource
func (p *AFPacketSource) SetEbpf(filter *manager.Probe) error {
	// The underlying socket file descriptor is private, hence the use of reflection
	// Point socket filter program to the packet socket file descriptor
	// Note the filter attachment itself is triggered by the ebpf.Manager
	f := reflect.ValueOf(p.TPacket).Elem().FieldByName("fd")
	if !f.IsValid() {
		return errors.New("could not find fd field in TPacket object")
	}

	if !f.CanInt() {
		return errors.New("fd TPacket field is not an int")
	}

	filter.SocketFD = int(f.Int())
	return nil
}

// SetBPF attaches a (classic) BPF socket filter to the AFPacketSource
func (p *AFPacketSource) SetBPF(filter []bpf.RawInstruction) error {
	return p.TPacket.SetBPF(filter)
}

type zeroCopyPacketReader interface {
	ZeroCopyReadPacketData() (data []byte, ci gopacket.CaptureInfo, err error)
	// GetPacketInfoBuffer returns a pointer to AFPacketInfo which is reused between calls
	GetPacketInfoBuffer() *AFPacketInfo
}

// AFPacketVisitor is the callback that AFPacketSource will trigger for packets
// The data buffer is reused between calls, so be careful
type AFPacketVisitor = func(data []byte, info PacketInfo, t time.Time) error

// visitPackets reads packets from p and visits them. stripLinkLayer tells that
// the packets start at their network header (see OptStripLinkLayer).
func visitPackets(p zeroCopyPacketReader, stripLinkLayer bool, visit AFPacketVisitor) error {
	pktInfo := p.GetPacketInfoBuffer()
	for {
		data, stats, err := p.ZeroCopyReadPacketData()

		// Immediately retry for EAGAIN
		if errors.Is(err, syscall.EAGAIN) {
			continue
		}

		if errors.Is(err, afpacket.ErrTimeout) || errors.Is(err, afpacket.ErrCancelled) {
			return nil
		}

		// Corrupted packets are skipped, we count them as dropped
		if errors.Is(err, afpacket.ErrCorruptedPacket) {
			packetSourceTelemetry.dropped.Add(1)
			continue
		}

		if err != nil {
			return err
		}

		for _, data := range stats.AncillaryData {
			// if addPktType = true, AncillaryData will contain an AncillaryPktType element;
			// however, it might not be the first element, so scan through.
			pktType, ok := data.(afpacket.AncillaryPktType)
			if ok {
				pktInfo.PktType = pktType.Type
			}
		}
		if stripLinkLayer {
			pktInfo.firstLayer = networkLayerType(data)
		}
		pktInfo.originalLen = stats.Length
		pktInfo.capturedLen = stats.CaptureLength
		if err := visit(data, pktInfo, stats.Timestamp); err != nil {
			return err
		}
	}
}

// VisitPackets starts reading packets from the source
func (p *AFPacketSource) VisitPackets(visit AFPacketVisitor) error {
	p.pcapMu.RLock()
	defer p.pcapMu.RUnlock()
	return visitPackets(p, p.stripLinkLayer, visit)
}

// networkLayerType returns the layer type of a packet that starts at its
// network header, from the IP version in its first byte. The socket filters
// attached to such a source only accept IPv4 and IPv6 packets (by
// skb->protocol), so any version other than 6 is reported as IPv4.
func networkLayerType(data []byte) gopacket.LayerType {
	if len(data) > 0 && data[0]>>4 == 6 {
		return layers.LayerTypeIPv6
	}
	return layers.LayerTypeIPv4
}

// LayerType is the gopacket.LayerType for this source. A source created with
// OptStripLinkLayer delivers both IPv4 and IPv6 packets; it returns
// LayerTypeIPv4, and callers should use AFPacketInfo.LinkLayerType() for the
// type of each packet.
func (p *AFPacketSource) LayerType() gopacket.LayerType {
	if p.stripLinkLayer {
		return layers.LayerTypeIPv4
	}
	return layers.LayerTypeEthernet
}

// Close stops packet reading
func (p *AFPacketSource) Close() {
	// signal the consumers to close which have read locks
	close(p.exit)
	p.TPacket.Stop()

	// get an exclusive lock now that we told the poll routines to exit
	p.pcapMu.Lock()
	defer p.pcapMu.Unlock()
	p.TPacket.Close()
}

func (p *AFPacketSource) pollStats() {
	p.pcapMu.RLock()
	defer p.pcapMu.RUnlock()

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	var (
		prevPolls     int64
		prevProcessed int64
		prevCaptured  int64
		prevDropped   int64
	)

	for {
		select {
		case <-ticker.C:
			sourceStats, _ := p.TPacket.Stats()            // off TPacket
			_, socketStats, err := p.TPacket.SocketStats() // off TPacket
			if err != nil {
				log.Errorf("error polling socket stats: %s", err)
				continue
			}

			packetSourceTelemetry.polls.Add(sourceStats.Polls - prevPolls)
			packetSourceTelemetry.processed.Add(sourceStats.Packets - prevProcessed)
			packetSourceTelemetry.captured.Add(int64(socketStats.Packets) - prevCaptured)
			packetSourceTelemetry.dropped.Add(int64(socketStats.Drops) - prevDropped)

			prevPolls = sourceStats.Polls
			prevProcessed = sourceStats.Packets
			prevCaptured = int64(socketStats.Packets)
			prevDropped = int64(socketStats.Drops)
		case <-p.exit:
			return
		}
	}
}

// afpacketComputeSize computes the block_size and the num_blocks in such a way that the
// allocated mmap buffer is close to but smaller than target_size_mb.
// The restriction is that the block_size must be divisible by both the
// frame size and page size.
//
// See https://www.kernel.org/doc/Documentation/networking/packet_mmap.txt
func afpacketComputeSize(targetSize uint32, snaplen uint16, pageSize uint32) (frameSize, blockSize, numBlocks uint32, err error) {
	frameSize = uint32(tpacketAlign(unix.TPACKET_HDRLEN)) + uint32(tpacketAlign(int(snaplen)))
	if frameSize <= pageSize {
		frameSize = uint32(nextPowerOf2(int64(frameSize)))
		if frameSize <= pageSize {
			blockSize = pageSize
		}
	} else {
		// align frameSize to pageSize
		frameSize = (frameSize + pageSize - 1) & ^(pageSize - 1)
		blockSize = frameSize
	}

	numBlocks = targetSize / blockSize
	if numBlocks == 0 {
		return 0, 0, 0, errors.New("buffer size is too small")
	}

	blockSizeInc := blockSize
	for numBlocks > afpacket.DefaultNumBlocks {
		blockSize += blockSizeInc
		numBlocks = targetSize / blockSize
	}

	return frameSize, blockSize, numBlocks, nil
}

func tpacketAlign(x int) int {
	return (x + unix.TPACKET_ALIGNMENT - 1) & ^(unix.TPACKET_ALIGNMENT - 1)
}

// nextPowerOf2 rounds up `v` to the next power of 2
//
// Taken from Hacker's Delight by Henry S. Warren, Jr.,
// https://en.wikipedia.org/wiki/Hacker%27s_Delight
func nextPowerOf2(v int64) int64 {
	v--
	v |= v >> 1
	v |= v >> 2
	v |= v >> 4
	v |= v >> 8
	v |= v >> 16
	v |= v >> 32
	v++

	return v
}
