// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build darwin

package connection

import (
	"fmt"
	"time"

	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/network/filter"
)

// nowNanoseconds returns a wall-clock timestamp in nanoseconds.
// On Darwin there is no eBPF, so we use wall-clock time directly.
func nowNanoseconds() (int64, error) {
	return time.Now().UnixNano(), nil
}

const (
	// the segment length to read on Darwin
	segmentLen = 142
	// captureHoldsTLSHello is whether captured segments are long enough to hold a TLS hello. libpcap truncates each
	// packet to segmentLen.
	captureHoldsTLSHello = false
)

// createPacketSource creates a Darwin-specific libpcap packet source
func createPacketSource(_ *config.Config) (filter.PacketSource, error) {
	packetSrc, err := filter.NewLibpcapSource(
		filter.OptSnapLen(segmentLen))
	if err != nil {
		return nil, fmt.Errorf("error creating libpcap source: %w", err)
	}
	return packetSrc, nil
}

// isPlatformFatalPacketSourceError reports whether err is a fatal libpcap source error.
// The libpcap source stops reading an interface on its own when it fails, and never
// returns such errors from VisitPackets.
func isPlatformFatalPacketSourceError(_ error) bool {
	return false
}
