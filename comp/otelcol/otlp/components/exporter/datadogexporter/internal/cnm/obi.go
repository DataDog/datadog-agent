// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package cnm

import (
	"net/netip"
	"strings"

	model "github.com/DataDog/agent-payload/v5/process"
	"go.opentelemetry.io/collector/pdata/pcommon"
)

// OBI metric names, as emitted by OBI v1.0.x (pkg/export/attributes/metric.go).
const (
	metricFlowBytes        = "obi.network.flow.bytes"
	metricFlowPackets      = "obi.network.flow.packets"
	metricTCPRTT           = "obi.stat.tcp.rtt"
	metricTCPFailed        = "obi.stat.tcp.failed.connections"
	metricTCPRetransmits   = "obi.stat.tcp.retransmits"
	metricTCPSuccessful    = "obi.stat.tcp.successful.connections"
	metricTCPIO            = "obi.stat.tcp.io"
	obiNetworkMetricPrefix = "obi.network."
	obiTCPStatMetricPrefix = "obi.stat.tcp."
)

// OBI attribute keys (pkg/export/attributes/names/attrs.go).
const (
	attrOBIIP        = "obi.ip"
	attrTransport    = "transport"
	attrSrcAddress   = "src.address"
	attrDstAddress   = "dst.address"
	attrSrcPort      = "src.port"
	attrDstPort      = "dst.port"
	attrSrcName      = "src.name"
	attrDstName      = "dst.name"
	attrDirection    = "direction"
	attrRole         = "network.tcp.handshake.role"
	attrIODirection  = "network.io.direction"
	attrReason       = "reason"
	attrK8sSrcNodeIP = "k8s.src.node.ip"
	attrK8sDstNodeIP = "k8s.dst.node.ip"
	attrK8sSrcName   = "k8s.src.name"
	attrK8sDstName   = "k8s.dst.name"
)

// Attributes the assembler needs on each kind of point. OBI leaves most of them out by default.
var (
	flowAttrs      = []string{attrOBIIP, attrTransport, attrSrcAddress, attrSrcPort, attrDstAddress, attrDstPort}
	statAttrs      = []string{attrSrcAddress, attrSrcPort, attrDstAddress, attrDstPort, attrRole}
	tcpIOAttrs     = []string{attrSrcAddress, attrSrcPort, attrDstAddress, attrDstPort, attrRole, attrIODirection}
	tcpFailedAttrs = []string{attrSrcAddress, attrSrcPort, attrDstAddress, attrDstPort, attrRole, attrReason}
)

// neededAttrs returns the attributes the assembler needs on a metric's points.
func neededAttrs(metric string) []string {
	switch metric {
	case metricFlowBytes, metricFlowPackets:
		return flowAttrs
	case metricTCPIO:
		return tcpIOAttrs
	case metricTCPFailed:
		return tcpFailedAttrs
	default:
		return statAttrs
	}
}

// Values of the TCP handshake role attribute.
const (
	roleClient = "client"
	roleServer = "server"
)

// Values of the I/O direction attribute of obi.stat.tcp.io.
const (
	ioTransmit = "transmit"
	ioReceive  = "receive"
)

// IsCNMMetric reports whether a metric is consumed by the CNM assembler. All OBI network and
// TCP stat metrics are, so none of them reaches the metrics intake as per-flow timeseries.
func IsCNMMetric(name string) bool {
	return strings.HasPrefix(name, obiNetworkMetricPrefix) || strings.HasPrefix(name, obiTCPStatMetricPrefix)
}

// failureErrno maps OBI's failed-connection reasons to the errnos system-probe reports.
// OBI's "unknown" is a socket closed in SYN_SENT without an error, which system-probe calls ECANCELED.
var failureErrno = map[string]uint32{
	"refused":          111, // ECONNREFUSED
	"reset":            104, // ECONNRESET
	"timed-out":        110, // ETIMEDOUT
	"host-unreachable": 113, // EHOSTUNREACH
	"net-unreachable":  101, // ENETUNREACH
	"unknown":          125, // ECANCELED
}

func transportOf(attrs pcommon.Map) (model.ConnectionType, bool) {
	v, ok := attrs.Get(attrTransport)
	if !ok {
		return 0, false
	}
	switch strings.ToUpper(v.AsString()) {
	case "TCP":
		return model.ConnectionType_tcp, true
	case "UDP":
		return model.ConnectionType_udp, true
	}
	return 0, false
}

func addrOf(attrs pcommon.Map, key string) (netip.Addr, bool) {
	v, ok := attrs.Get(key)
	if !ok {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(v.AsString())
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func portOf(attrs pcommon.Map, key string) (uint16, bool) {
	v, ok := attrs.Get(key)
	if !ok {
		return 0, false
	}
	var p int64
	switch v.Type() {
	case pcommon.ValueTypeInt:
		p = v.Int()
	case pcommon.ValueTypeDouble:
		p = int64(v.Double())
	default:
		return 0, false
	}
	if p < 0 || p > 65535 {
		return 0, false
	}
	return uint16(p), true
}

func addrPortOf(attrs pcommon.Map, addrKey, portKey string) (netip.AddrPort, bool) {
	addr, ok := addrOf(attrs, addrKey)
	if !ok {
		return netip.AddrPort{}, false
	}
	port, ok := portOf(attrs, portKey)
	if !ok {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(addr, port), true
}

func stringOf(attrs pcommon.Map, key string) string {
	if v, ok := attrs.Get(key); ok {
		return v.AsString()
	}
	return ""
}
