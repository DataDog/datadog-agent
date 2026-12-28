// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package filterlistimpl

import (
	"slices"
	"strings"

	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
)

// coreChecksLeastUsed: remove_least_used N drops the first N names.
var coreChecksLeastUsed = []string{
	// The 50 least used, sorted by name.
	"system.cpu.guest.total",
	"system.cpu.guestnice.total",
	"system.cpu.idle.total",
	"system.cpu.iowait.total",
	"system.cpu.irq.total",
	"system.cpu.nice.total",
	"system.cpu.softirq.total",
	"system.cpu.steal.total",
	"system.cpu.system.total",
	"system.fs.file_handles.allocated_unused",
	"system.net.conntrack.expect_max",
	"system.net.conntrack.tcp_max_retrans",
	"system.net.conntrack.tcp_timeout_max_retrans",
	"system.net.iface.mtu",
	"system.net.iface.num_rx_queues",
	"system.net.iface.num_tx_queues",
	"system.net.iface.tx_queue_len",
	"system.net.iface.up",
	"system.net.ip.forwarded_datagrams",
	"system.net.ip.fragmentation_creates",
	"system.net.ip.fragmentation_fails",
	"system.net.ip.fragmentation_oks",
	"system.net.ip.in_addr_errors",
	"system.net.ip.in_csum_errors",
	"system.net.ip.in_delivers",
	"system.net.ip.in_header_errors",
	"system.net.ip.in_no_routes",
	"system.net.ip.in_receives",
	"system.net.ip.in_truncated_pkts",
	"system.net.ip.in_unknown_protos",
	"system.net.ip.out_discards",
	"system.net.ip.out_no_routes",
	"system.net.ip.out_requests",
	"system.net.ip.reassembly_fails",
	"system.net.ip.reassembly_oks",
	"system.net.ip.reassembly_overlaps",
	"system.net.ip.reassembly_requests",
	"system.net.ip.reassembly_timeouts",
	"system.net.ip.reverse_path_filter",
	"system.net.tcp.from_zero_window",
	"system.net.tcp.in_csum_errors",
	"system.net.tcp.paws_connection_drops",
	"system.net.tcp.paws_established_drops",
	"system.net.tcp.prune_called",
	"system.net.tcp.prune_ofo_called",
	"system.net.tcp.prune_rcv_drops",
	"system.net.tcp.syn_cookies_failed",
	"system.net.tcp.syn_cookies_recv",
	"system.net.tcp.syn_cookies_sent",
	"system.net.tcp.tw_reused",
	// The next 30, sorted by name.
	"system.cpu.user.total",
	"system.fs.file_handles.allocated",
	"system.fs.inodes.utilized",
	"system.io.avg_rq_sz",
	"system.io.block_in",
	"system.io.block_out",
	"system.mem.commit_limit",
	"system.mem.committed_as",
	"system.mem.page_tables",
	"system.mem.slab",
	"system.mem.slab_reclaimable",
	"system.net.ip.in_discards",
	"system.net.tcp.abort_on_timeout",
	"system.net.tcp.active_opens",
	"system.net.tcp.attempt_fails",
	"system.net.tcp.established_resets",
	"system.net.tcp.in_errors",
	"system.net.tcp.in_segs",
	"system.net.tcp.out_resets",
	"system.net.tcp.passive_opens",
	"system.net.tcp.syn_retrans",
	"system.net.tcp.to_zero_window",
	"system.net.udp.in_csum_errors",
	"system.net.udp.in_datagrams",
	"system.net.udp.in_errors",
	"system.net.udp.no_ports",
	"system.net.udp.out_datagrams",
	"system.net.udp.rcv_buf_errors",
	"system.net.udp.snd_buf_errors",
	"system.swap.cached",
}

// coreChecksFilterList returns the metric_filterlist_core_checks names to drop.
// matchPrefix is the metric_filterlist_match_prefix value applied to them.
func coreChecksFilterList(config config.Component, matchPrefix bool, log log.Component) []string {
	n := config.GetInt("metric_filterlist_core_checks.remove_least_used")
	switch n {
	case 0:
		return nil
	case 50, 80:
	default:
		log.Warnf("metric_filterlist_core_checks.remove_least_used: ignoring invalid value %d, valid values are 0, 50 and 80", n)
		return nil
	}

	keep := config.GetStringSlice("metric_filterlist_core_checks.except_exact")
	names := make([]string, 0, n)
	for _, name := range coreChecksLeastUsed[:n] {
		if slices.Contains(keep, name) {
			continue
		}
		// As a prefix, name would also drop a longer kept name.
		if matchPrefix && slices.ContainsFunc(keep, func(k string) bool { return strings.HasPrefix(k, name) }) {
			log.Warnf("metric_filterlist_core_checks: keeping %q, because metric_filterlist_match_prefix would make it drop a name in except_exact", name)
			continue
		}
		names = append(names, name)
	}
	return names
}
