// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && ebpf_bindata

// Package tests holds tests related files
package tests

import (
	"encoding/binary"
	"strconv"
	"testing"

	"github.com/safchain/baloum/pkg/baloum"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

const (
	networkStatsTestNetNS     = 0x1234
	networkStatsTestIfIndex   = 7
	networkStatsTestSportBase = 1000
	flowStatsSize             = 72
	// network_device_context_t followed by flows_count
	flowsHeaderTailSize = 8 + 8
)

func runNetworkStatsFlush(t *testing.T, section string) []byte {
	t.Helper()

	var ctx baloum.StdContext
	vm := newVM(t)

	events, err := vm.LoadMap("events")
	require.NoError(t, err)
	records, err := events.Read()
	require.NoError(t, err)

	code, err := vm.RunProgram(&ctx, section)
	require.NoError(t, err)
	require.Equal(t, int64(1), code)

	select {
	case record := <-records:
		return record
	default:
		t.Fatalf("%s: no event sent", section)
		return nil
	}
}

func TestNetworkStatsFlushFlowsCount(t *testing.T) {
	single := runNetworkStatsFlush(t, "test/network_stats_flush_1")
	require.Greater(t, len(single), flowsHeaderTailSize+flowStatsSize)
	// offset of network_device_context_t, the start of NetworkFlowMonitorEvent
	deviceOffset := len(single) - flowStatsSize - flowsHeaderTailSize

	for _, flowsCount := range []int{1, 127, 128} {
		t.Run(strconv.Itoa(flowsCount), func(t *testing.T) {
			record := runNetworkStatsFlush(t, "test/network_stats_flush_"+strconv.Itoa(flowsCount))

			assert.Equal(t, deviceOffset+flowsHeaderTailSize+flowsCount*flowStatsSize, len(record), "wrong event size")
			require.GreaterOrEqual(t, len(record), deviceOffset+flowsHeaderTailSize)
			assert.Equal(t, uint64(flowsCount), binary.NativeEndian.Uint64(record[deviceOffset+8:]), "wrong flows_count field")

			var evt model.NetworkFlowMonitorEvent
			read, err := evt.UnmarshalBinary(record[deviceOffset:])
			require.NoError(t, err, "decode")
			assert.Equal(t, len(record)-deviceOffset, read, "wrong decoded size")
			assert.Equal(t, uint32(networkStatsTestNetNS), evt.Device.NetNS, "wrong netns")
			assert.Equal(t, uint32(networkStatsTestIfIndex), evt.Device.IfIndex, "wrong ifindex")
			assert.Equal(t, uint64(flowsCount), evt.FlowsCount, "wrong FlowsCount")
			require.Len(t, evt.Flows, flowsCount, "wrong decoded flows")
			assert.Equal(t, uint16(networkStatsTestSportBase+flowsCount-1), evt.Flows[flowsCount-1].Source.Port, "wrong last flow")
		})
	}
}
