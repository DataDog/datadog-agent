// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build linux

package filter

import (
	"testing"
	"time"

	"github.com/google/gopacket"
	"github.com/google/gopacket/afpacket"
	"github.com/google/gopacket/layers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

type mockPacketCapture struct {
	data []byte
	ci   gopacket.CaptureInfo
	err  error
}

type mockPacketReader struct {
	packets <-chan mockPacketCapture
}

func (m *mockPacketReader) ZeroCopyReadPacketData() (data []byte, ci gopacket.CaptureInfo, err error) {
	capture, ok := <-m.packets
	if !ok {
		return nil, gopacket.CaptureInfo{}, afpacket.ErrCancelled
	}
	return capture.data, capture.ci, capture.err
}
func (m *mockPacketReader) GetPacketInfoBuffer() *AFPacketInfo {
	return &AFPacketInfo{}
}

func mockCaptureInfo(ancillaryData []interface{}) gopacket.CaptureInfo {
	return gopacket.CaptureInfo{
		Timestamp:      time.Now(),
		CaptureLength:  128,
		Length:         1500,
		InterfaceIndex: 0,
		AncillaryData:  ancillaryData,
	}
}

func expectAncillaryPktType(t *testing.T, ancillaryData []interface{}, pktType uint8) {
	packets := make(chan mockPacketCapture, 1)
	packets <- mockPacketCapture{
		data: []byte{},
		ci:   mockCaptureInfo(ancillaryData),
		err:  nil,
	}
	close(packets)

	p := mockPacketReader{
		packets: packets,
	}

	visited := false

	err := visitPackets(&p, false, func(_ []byte, info PacketInfo, _ time.Time) error {
		// make sure the callback ran since it's responsible for the require call
		visited = true

		// convert to linux packet info
		pktInfo := info.(*AFPacketInfo)
		// use assert so that we close the exit channel on failure
		assert.Equal(t, pktType, pktInfo.PktType)
		assert.Equal(t, layers.LayerTypeEthernet, pktInfo.LinkLayerType())
		assert.Equal(t, 1500, pktInfo.OriginalLength())
		assert.Equal(t, 128, pktInfo.CapturedLength())

		return nil
	})
	require.NoError(t, err)
	require.True(t, visited)
}

func TestVisitingRegularPacketOutgoing(t *testing.T) {
	expectAncillaryPktType(t, []interface{}{
		afpacket.AncillaryPktType{
			Type: unix.PACKET_OUTGOING,
		},
	}, unix.PACKET_OUTGOING)
}

func TestVisitingVLANPacketOutgoing(t *testing.T) {
	expectAncillaryPktType(t, []interface{}{
		afpacket.AncillaryVLAN{
			VLAN: 0,
		},
		afpacket.AncillaryPktType{
			Type: unix.PACKET_OUTGOING,
		},
	}, unix.PACKET_OUTGOING)
}

func TestVisitingRegularPacketIncoming(t *testing.T) {
	expectAncillaryPktType(t, []interface{}{
		afpacket.AncillaryPktType{
			Type: unix.PACKET_HOST,
		},
	}, unix.PACKET_HOST)
}

func TestVisitingVLANPacketIncoming(t *testing.T) {
	expectAncillaryPktType(t, []interface{}{
		afpacket.AncillaryVLAN{
			VLAN: 0,
		},
		afpacket.AncillaryPktType{
			Type: unix.PACKET_HOST,
		},
	}, unix.PACKET_HOST)
}

func TestVisitingCorruptedPacketSkipped(t *testing.T) {
	packets := make(chan mockPacketCapture, 2)
	packets <- mockPacketCapture{
		data: nil,
		ci:   mockCaptureInfo(nil),
		err:  afpacket.ErrCorruptedPacket,
	}
	packets <- mockPacketCapture{
		data: []byte{},
		ci:   mockCaptureInfo(nil),
		err:  nil,
	}
	close(packets)

	p := mockPacketReader{
		packets: packets,
	}

	visited := false

	err := visitPackets(&p, false, func(_ []byte, _ PacketInfo, _ time.Time) error {
		visited = true
		return nil
	})
	require.NoError(t, err)
	require.True(t, visited, "the packet following the corrupted one should have been visited")
}

// TestVisitingStrippedLinkLayer checks that a source whose packets start at
// their network header (SOCK_DGRAM) reports IPv4 or IPv6 for each packet,
// whatever the previous packet was, since the AFPacketInfo buffer is reused.
func TestVisitingStrippedLinkLayer(t *testing.T) {
	tests := []struct {
		name     string
		data     []byte
		expected gopacket.LayerType
	}{
		{name: "IPv4", data: []byte{0x45, 0x00}, expected: layers.LayerTypeIPv4},
		{name: "IPv6", data: []byte{0x60, 0x00}, expected: layers.LayerTypeIPv6},
		{name: "IPv4 after IPv6", data: []byte{0x45, 0x00}, expected: layers.LayerTypeIPv4},
		{name: "empty", data: []byte{}, expected: layers.LayerTypeIPv4},
	}

	packets := make(chan mockPacketCapture, len(tests))
	for _, tt := range tests {
		packets <- mockPacketCapture{data: tt.data, ci: mockCaptureInfo(nil)}
	}
	close(packets)

	info := &AFPacketInfo{}
	p := mockPacketReaderWithInfo{mockPacketReader: mockPacketReader{packets: packets}, info: info}

	var got []gopacket.LayerType
	err := visitPackets(&p, true, func(_ []byte, info PacketInfo, _ time.Time) error {
		got = append(got, info.LinkLayerType())
		return nil
	})
	require.NoError(t, err)

	require.Len(t, got, len(tests))
	for i, tt := range tests {
		assert.Equal(t, tt.expected, got[i], tt.name)
	}
}

// mockPacketReaderWithInfo reuses one AFPacketInfo across packets, as
// AFPacketSource does.
type mockPacketReaderWithInfo struct {
	mockPacketReader
	info *AFPacketInfo
}

func (m *mockPacketReaderWithInfo) GetPacketInfoBuffer() *AFPacketInfo {
	return m.info
}

func TestZeroAFPacketInfoIsEthernet(t *testing.T) {
	assert.Equal(t, layers.LayerTypeEthernet, (&AFPacketInfo{}).LinkLayerType())
}
