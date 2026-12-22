// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package listeners

import (
	"errors"
	"expvar"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/comp/dogstatsd/packets"
	replay "github.com/DataDog/datadog-agent/comp/dogstatsd/replay/def"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

var (
	udpExpvars             = expvar.NewMap("dogstatsd-udp")
	udpPacketReadingErrors = expvar.Int{}
	udpPackets             = expvar.Int{}
	udpBytes               = expvar.Int{}
)

// RandomPortName is the value for dogstatsd_port setting that indicates that the server should allocate a random unique port.
const RandomPortName = "__random__" // this would be zero if zero wasn't used already to disable udp support.

// udpReceiverFDEnvVar is the environment variable holding the file descriptor of an already bound UDP socket,
// inherited from the parent process. It is the equivalent of DD_APM_NET_RECEIVER_FD in the trace-agent.
const udpReceiverFDEnvVar = "DD_DOGSTATSD_UDP_RECEIVER_FD"

func init() {
	udpExpvars.Set("PacketReadingErrors", &udpPacketReadingErrors)
	udpExpvars.Set("Packets", &udpPackets)
	udpExpvars.Set("Bytes", &udpBytes)
}

type netUDPConn interface {
	LocalAddr() net.Addr
	ReadFrom(b []byte) (int, net.Addr, error)
	Close() error
}

// UDPListener implements the StatsdListener interface for UDP protocol.
// It listens to a given UDP address and sends back packets ready to be
// processed.
// Origin detection is not implemented for UDP.
type UDPListener struct {
	conn            netUDPConn
	packetsBuffer   *packets.Buffer
	packetAssembler *packets.Assembler
	buffer          []byte
	trafficCapture  replay.Component // Currently ignored
	listenWg        sync.WaitGroup
	telemetryStore  *TelemetryStore
}

// NewUDPListener returns an idle UDP Statsd listener
func NewUDPListener(packetOut chan packets.Packets, sharedPacketPoolManager *packets.PoolManager[packets.Packet], cfg model.Reader, capture replay.Component, telemetryStore *TelemetryStore, packetsTelemetryStore *packets.TelemetryStore) (*UDPListener, error) {
	var err error
	var url string

	port := cfg.GetString("dogstatsd_port")
	if port == RandomPortName {
		port = "0"
	}

	if cfg.GetBool("dogstatsd_non_local_traffic") {
		// Listen to all network interfaces
		url = ":" + port
	} else {
		url = net.JoinHostPort(configutils.GetBindHost(cfg), port)
	}

	addr, err := net.ResolveUDPAddr("udp", url)
	if err != nil {
		return nil, fmt.Errorf("could not resolve udp addr: %s", err)
	}
	// A supervisor can hand over an already bound socket, so that the kernel keeps queueing packets
	// while the Agent restarts. Fall back to binding the configured address if it can't be used.
	var conn *net.UDPConn
	if fdStr, ok := os.LookupEnv(udpReceiverFDEnvVar); ok {
		conn, err = getUDPConnFromFD(fdStr)
		if err != nil {
			log.Errorf("dogstatsd-udp: error using the socket from file descriptor %q: %v", fdStr, err)
		} else {
			log.Infof("dogstatsd-udp: using the socket from file descriptor %s", fdStr)
		}
	}
	if conn == nil {
		conn, err = net.ListenUDP("udp", addr)
		if err != nil {
			return nil, fmt.Errorf("can't listen: %s", err)
		}
	}

	if rcvbuf := cfg.GetInt("dogstatsd_so_rcvbuf"); rcvbuf != 0 {
		if err := conn.SetReadBuffer(rcvbuf); err != nil {
			return nil, fmt.Errorf("could not set socket rcvbuf: %s", err)
		}
	}

	bufferSize := cfg.GetInt("dogstatsd_buffer_size")
	packetsBufferSize := cfg.GetInt("dogstatsd_packet_buffer_size")
	flushTimeout := cfg.GetDuration("dogstatsd_packet_buffer_flush_timeout")

	buffer := make([]byte, bufferSize)
	packetsBuffer := packets.NewBuffer(uint(packetsBufferSize), flushTimeout, packetOut, "udp", packetsTelemetryStore)
	packetAssembler := packets.NewAssembler(flushTimeout, packetsBuffer, sharedPacketPoolManager, packets.UDP)

	listener := &UDPListener{
		conn:            conn,
		packetsBuffer:   packetsBuffer,
		packetAssembler: packetAssembler,
		buffer:          buffer,
		trafficCapture:  capture,
		telemetryStore:  telemetryStore,
	}
	log.Debugf("dogstatsd-udp: %s successfully initialized", conn.LocalAddr())
	return listener, nil
}

// getUDPConnFromFD creates a UDP connection from an inherited file descriptor.
//
// The descriptor is duplicated for the Go runtime, and the original is closed if it is valid.
func getUDPConnFromFD(fdStr string) (*net.UDPConn, error) {
	fd, err := strconv.ParseUint(fdStr, 10, 31)
	if err != nil {
		return nil, fmt.Errorf("could not parse file descriptor: %w", err)
	}
	f := os.NewFile(uintptr(fd), "dogstatsd_udp")
	if f == nil {
		return nil, errors.New("invalid file descriptor")
	}
	defer f.Close()

	packetConn, err := net.FilePacketConn(f)
	if err != nil {
		return nil, fmt.Errorf("could not create packet connection: %w", err)
	}
	conn, ok := packetConn.(*net.UDPConn)
	if !ok {
		packetConn.Close()
		return nil, fmt.Errorf("not a UDP socket: %T", packetConn)
	}
	return conn, nil
}

// LocalAddr returns the local network address of the listener.
func (l *UDPListener) LocalAddr() string {
	return l.conn.LocalAddr().String()
}

// Listen runs the intake loop. Should be called in its own goroutine
func (l *UDPListener) Listen() {
	l.listenWg.Go(func() {
		l.listen()
	})
}

func (l *UDPListener) listen() {
	var t1, t2 time.Time
	log.Infof("dogstatsd-udp: starting to listen on %s", l.conn.LocalAddr())
	for {
		n, _, err := l.conn.ReadFrom(l.buffer)
		t1 = time.Now()
		udpPackets.Add(1)

		if err != nil {
			// connection has been closed
			if strings.HasSuffix(err.Error(), " use of closed network connection") {
				return
			}

			log.Errorf("dogstatsd-udp: error reading packet: %v", err)
			udpPacketReadingErrors.Add(1)
			l.telemetryStore.tlmUDPPackets.Inc("error")
		} else {
			l.telemetryStore.tlmUDPPackets.Inc("ok")

			udpBytes.Add(int64(n))
			l.telemetryStore.tlmUDPPacketsBytes.Add(float64(n), "agent")

			// packetAssembler merges multiple packets together and sends them when its buffer is full
			l.packetAssembler.AddMessage(l.buffer[:n])
		}

		t2 = time.Now()
		l.telemetryStore.tlmListener.Observe(float64(t2.Sub(t1).Nanoseconds()), "udp", "udp", "udp")
	}
}

// Stop closes the UDP connection and stops listening
func (l *UDPListener) Stop() {
	l.packetAssembler.Close()
	l.packetsBuffer.Close()
	l.conn.Close()
	l.listenWg.Wait()
}
