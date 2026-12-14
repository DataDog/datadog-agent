// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

// Package fentry provides connection tracing for fentry
package fentry

import (
	manager "github.com/DataDog/ebpf-manager"

	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
)

func initManager(mgr *ddebpf.Manager) {
	mgr.Maps = []*manager.Map{
		{Name: probes.ConnMap},
		{Name: probes.TCPStatsMap},
		{Name: probes.TCPRetransmitsMap},
		{Name: probes.TCPOngoingConnectPid},
		{Name: "udp_recv_sock"},
		{Name: "udpv6_recv_sock"},
		{Name: probes.PortBindingsMap},
		{Name: probes.UDPPortBindingsMap},
		{Name: "pending_bind"},
		{Name: probes.TelemetryMap},
		{Name: probes.ConnectionProtocolMap},
		{Name: probes.ClassificationProgsMap},
		{Name: probes.EnhancedTLSTagsMap},
		{Name: probes.TLSHandshakeContinuationMap},
		{Name: probes.ConnectionTupleToSocketSKBConnMap},
		{Name: probes.TCPFailureTelemetry},
		// SSL cert maps
		{Name: probes.SSLCertsStatemArgsMap},
		{Name: probes.SSLCertsI2DX509ArgsMap},
		{Name: probes.SSLCertsNotPeerDepthMap},
		{Name: probes.SSLHandshakeStateMap},
		{Name: probes.SSLCertInfoMap},
		{Name: probes.SSLCertLastSeenMap},
		{Name: probes.SSLPeerHandshakeStateMap},
		{Name: probes.SSLPeerCertInfoMap},
		{Name: probes.SSLPeerCertLastSeenMap},
		{Name: probes.SSLCertScratchMap},
	}

	for funcName := range programs {
		p := &manager.Probe{
			ProbeIdentificationPair: manager.ProbeIdentificationPair{
				EBPFFuncName: funcName,
				UID:          probeUID,
			},
		}
		mgr.Probes = append(mgr.Probes, p)
	}

	// Add the net_dev_queue probes; the raw tracepoint needs its special TracepointName/Category
	mgr.Probes = append(mgr.Probes,
		&manager.Probe{ProbeIdentificationPair: manager.ProbeIdentificationPair{EBPFFuncName: netDevQueueTPBTF, UID: probeUID}},
		&manager.Probe{ProbeIdentificationPair: manager.ProbeIdentificationPair{EBPFFuncName: netDevQueueRawTracepoint, UID: probeUID}, TracepointName: "net_dev_queue", TracepointCategory: "net"},
	)
}
