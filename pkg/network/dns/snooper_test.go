// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package dns

import (
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/google/gopacket/layers"
	mdns "github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/network/filter"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/testutil/testdns"
	"github.com/DataDog/datadog-agent/pkg/process/util"
)

func checkSnooping(t *testing.T, destIP string, destName string, reverseDNS *dnsMonitor) {
	destAddr := util.AddressFromString(destIP)
	srcIP := "127.0.0.1"
	srcAddr := util.AddressFromString(srcIP)

	payload := map[util.Address]struct{}{srcAddr: {}, destAddr: {}}
	require.Eventually(t, func() bool {
		names := reverseDNS.Resolve(payload)
		for _, h := range names[destAddr] {
			if h == ToHostname(destName) {
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "expected Resolve to return %s for %s", destName, destIP)

	// Verify telemetry
	assert.True(t, cacheTelemetry.length.Load() >= 1)
	lookups := cacheTelemetry.lookups.Load()
	if srcIP != destIP {
		assert.GreaterOrEqual(t, lookups, int64(2))
	} else {
		assert.GreaterOrEqual(t, lookups, int64(1))
	}
	assert.GreaterOrEqual(t, cacheTelemetry.resolved.Load(), int64(1))
}

func TestDNSOverUDPSnooping(t *testing.T) {
	cacheTelemetry.length.Set(0)
	cacheTelemetry.lookups.Delete()
	cacheTelemetry.resolved.Delete()
	reverseDNS := initDNSTestsWithDomainCollection(t, false)
	defer reverseDNS.Close()

	// Connect to golang.org. This will result in a DNS lookup which will be captured by socketFilterSnooper
	_, _, reps := testdns.SendDNSQueriesAndCheckError(t, []string{"golang.org"}, testdns.GetServerIP(t), "udp")
	rep := reps[0]
	require.NotNil(t, rep)
	require.Equal(t, rep.Rcode, mdns.RcodeSuccess)

	for _, r := range rep.Answer {
		aRecord, ok := r.(*mdns.A)
		require.True(t, ok)
		require.True(t, mdns.NumField(aRecord) >= 1)
		destIP := mdns.Field(aRecord, 1)
		checkSnooping(t, destIP, "golang.org", reverseDNS)
	}
}

func TestDNSOverTCPSnooping(t *testing.T) {
	cacheTelemetry.length.Set(0)
	cacheTelemetry.lookups.Delete()
	cacheTelemetry.resolved.Delete()
	reverseDNS := initDNSTestsWithDomainCollection(t, false)
	defer reverseDNS.Close()

	_, _, reps := testdns.SendDNSQueriesAndCheckError(t, []string{"golang.org"}, testdns.GetServerIP(t), "tcp")
	rep := reps[0]
	require.NotNil(t, rep)
	require.Equal(t, rep.Rcode, mdns.RcodeSuccess)

	for _, r := range rep.Answer {
		aRecord, ok := r.(*mdns.A)
		require.True(t, ok)
		require.True(t, mdns.NumField(aRecord) >= 1)
		destIP := mdns.Field(aRecord, 1)
		checkSnooping(t, destIP, "golang.org", reverseDNS)
	}
}

const (
	localhost = "127.0.0.1"
)

func initDNSTestsWithDomainCollection(t *testing.T, localDNS bool) *dnsMonitor {
	return initDNSTests(t, localDNS, true)
}

func initDNSTests(t *testing.T, localDNS bool, collectDomain bool) *dnsMonitor {
	cfg := testConfig()
	cfg.CollectDNSStats = true
	cfg.CollectLocalDNS = localDNS
	cfg.DNSTimeout = 1 * time.Second
	cfg.CollectDNSDomains = collectDomain

	rdns, err := NewReverseDNS(cfg, nil)
	require.NoError(t, err)

	err = rdns.Start()
	require.NoError(t, err)

	return rdns.(*dnsMonitor)
}

func getKey(
	qIP string,
	qPort int,
	sIP string,
	protocol uint8,
) Key {
	return Key{
		ClientIP:   util.AddressFromString(qIP),
		ClientPort: uint16(qPort),
		ServerIP:   util.AddressFromString(sIP),
		Protocol:   protocol,
	}
}

func hasDomains(stats map[Hostname]map[QueryType]Stats, domains ...string) bool {
	for _, domain := range domains {
		if _, ok := stats[ToHostname(domain)]; !ok {
			return false
		}
	}

	return true
}

func countDNSResponses(statsByDomain map[Hostname]map[QueryType]Stats) int {
	total := 0
	for _, statsByType := range statsByDomain {
		for _, s := range statsByType {
			total += int(s.Timeouts)
			for _, count := range s.CountByRcode {
				total += int(count)
			}
		}
	}
	return total
}

func TestDNSOverTCPSuccessfulResponseCountWithoutDomain(t *testing.T) {
	reverseDNS := initDNSTests(t, true, false)
	defer reverseDNS.Close()
	statKeeper := reverseDNS.statKeeper
	domains := []string{
		"golang.org",
		"google.com",
		"acm.org",
	}
	queryIP, queryPort, reps := testdns.SendDNSQueriesAndCheckError(t, domains, testdns.GetServerIP(t), "tcp")

	// Check that all the queries succeeded
	for _, rep := range reps {
		require.NotNil(t, rep)
		require.Equal(t, rep.Rcode, mdns.RcodeSuccess)
	}

	key := getKey(queryIP, queryPort, testdns.GetServerIP(t).String(), syscall.IPPROTO_TCP)
	var allStats StatsByKeyByNameByType
	require.Eventuallyf(t, func() bool {
		allStats = statKeeper.Snapshot()
		return allStats[key] != nil && countDNSResponses(allStats[key]) >= len(domains)
	}, 3*time.Second, 10*time.Millisecond, "not enough DNS responses")

	// Exactly one rcode (0, success) is expected
	stats := allStats[key][ToHostname("")][TypeA]
	require.Equal(t, 1, len(stats.CountByRcode))
	assert.Equal(t, uint32(3), stats.CountByRcode[uint32(layers.DNSResponseCodeNoErr)])
	assert.True(t, stats.SuccessLatencySum >= uint64(1))
	assert.Equal(t, uint32(0), stats.Timeouts)
	assert.Equal(t, uint64(0), stats.FailureLatencySum)
}

func TestDNSOverTCPSuccessfulResponseCount(t *testing.T) {
	reverseDNS := initDNSTestsWithDomainCollection(t, true)
	defer reverseDNS.Close()
	statKeeper := reverseDNS.statKeeper
	domains := []string{
		"golang.org",
		"google.com",
		"acm.org",
	}
	serverIP := testdns.GetServerIP(t)
	queryIP, queryPort, reps := testdns.SendDNSQueriesAndCheckError(t, domains, serverIP, "tcp")

	// Check that all the queries succeeded
	for _, rep := range reps {
		require.NotNil(t, rep)
		require.Equal(t, rep.Rcode, mdns.RcodeSuccess)
	}

	var allStats StatsByKeyByNameByType
	key := getKey(queryIP, queryPort, serverIP.String(), syscall.IPPROTO_TCP)
	require.Eventually(t, func() bool {
		allStats = statKeeper.Snapshot()
		return hasDomains(allStats[key], domains...)
	}, 3*time.Second, 10*time.Millisecond, "missing DNS data for domains %+v", domains)

	// Exactly one rcode (0, success) is expected
	for _, d := range domains {
		stats := allStats[key][ToHostname(d)][TypeA]
		require.Equal(t, 1, len(stats.CountByRcode))
		assert.Equal(t, uint32(1), stats.CountByRcode[uint32(layers.DNSResponseCodeNoErr)])
		assert.True(t, stats.SuccessLatencySum >= uint64(1))
		assert.Equal(t, uint32(0), stats.Timeouts)
		assert.Equal(t, uint64(0), stats.FailureLatencySum)
	}
}

func TestDNSFailedResponseCount(t *testing.T) {
	reverseDNS := initDNSTestsWithDomainCollection(t, true)
	defer reverseDNS.Close()
	statKeeper := reverseDNS.statKeeper

	domains := []string{
		"nonexistenent.net.com",
		"missingdomain.com",
	}
	queryIP, queryPort, reps, _ := testdns.SendDNSQueries(domains, testdns.GetServerIP(t), "tcp")
	for _, rep := range reps {
		require.NotNil(t, rep)
		require.Equal(t, rep.Rcode, mdns.RcodeNameError) // All the queries should have failed
	}

	var allStats StatsByKeyByNameByType
	// First check the one sent over TCP. Expected error type: NXDomain
	key1 := getKey(queryIP, queryPort, testdns.GetServerIP(t).String(), syscall.IPPROTO_TCP)
	require.Eventually(t, func() bool {
		allStats = statKeeper.Snapshot()
		return hasDomains(allStats[key1], domains...)
	}, 3*time.Second, 10*time.Millisecond, "missing DNS data for TCP requests")
	for _, d := range domains {
		require.Equal(t, 1, len(allStats[key1][ToHostname(d)][TypeA].CountByRcode))
		assert.Equal(t, uint32(1), allStats[key1][ToHostname(d)][TypeA].CountByRcode[uint32(layers.DNSResponseCodeNXDomain)], "expected one NXDOMAIN for %s, got %v", d, allStats[key1][ToHostname(d)])
	}

	domains = []string{
		"failedserver.com",
		"failedservertoo.com",
	}
	queryIP, queryPort, reps = testdns.SendDNSQueriesAndCheckError(t, domains, testdns.GetServerIP(t), "udp")
	for _, rep := range reps {
		require.NotNil(t, rep)
		require.Equal(t, rep.Rcode, mdns.RcodeServerFailure) // All the queries should have failed
	}

	// Next check the one sent over UDP. Expected error type: ServFail
	key2 := getKey(queryIP, queryPort, testdns.GetServerIP(t).String(), syscall.IPPROTO_UDP)
	require.Eventually(t, func() bool {
		allStats = statKeeper.Snapshot()
		return hasDomains(allStats[key2], domains...)
	}, 3*time.Second, 10*time.Millisecond, "missing DNS data for UDP requests")
	for _, d := range domains {
		require.Equal(t, 1, len(allStats[key2][ToHostname(d)][TypeA].CountByRcode))
		assert.Equal(t, uint32(1), allStats[key2][ToHostname(d)][TypeA].CountByRcode[uint32(layers.DNSResponseCodeServFail)])
	}
}

func TestDNSOverNonPort53(t *testing.T) {
	reverseDNS := initDNSTestsWithDomainCollection(t, true)
	defer reverseDNS.Close()
	statKeeper := reverseDNS.statKeeper

	domains := []string{
		"nonexistent.net.com",
	}
	port := newTestServer(t, localhost, "udp")

	queryIP, queryPort, reps, err := testdns.SendDNSQueriesOnPort(domains, net.ParseIP(localhost), strconv.Itoa(int(port)), "udp")
	require.NoError(t, err)
	require.NotNil(t, reps[0])

	// we only pick up on configured DNS ports (default 53), so we shouldn't ever get stats
	key := getKey(queryIP, queryPort, localhost, syscall.IPPROTO_UDP)
	var allStats StatsByKeyByNameByType
	require.Never(t, func() bool {
		allStats = statKeeper.Snapshot()
		return allStats[key] != nil
	}, 3*time.Second, 10*time.Millisecond, "found DNS data for key %v when it should be missing", key)
}

func TestDNSOverCustomPort(t *testing.T) {
	port := newTestServer(t, localhost, "udp")

	cfg := testConfig()
	cfg.CollectDNSStats = true
	cfg.CollectLocalDNS = true
	cfg.DNSTimeout = 1 * time.Second
	// Add custom port
	cfg.DNSMonitoringPortList = []int{53, int(port)}

	rdns, err := NewReverseDNS(cfg, nil)
	require.NoError(t, err)
	err = rdns.Start()
	require.NoError(t, err)
	reverseDNS := rdns.(*dnsMonitor)
	t.Cleanup(reverseDNS.Close)
	statKeeper := reverseDNS.statKeeper

	domains := []string{"golang.org"}
	queryIP, queryPort, reps, err := testdns.SendDNSQueriesOnPort(domains, net.ParseIP(localhost), strconv.Itoa(int(port)), "udp")
	require.NoError(t, err)
	require.NotNil(t, reps[0])

	key := getKey(queryIP, queryPort, localhost, syscall.IPPROTO_UDP)
	var allStats StatsByKeyByNameByType
	require.Eventually(t, func() bool {
		allStats = statKeeper.Snapshot()
		if len(allStats) > 0 {
			fmt.Printf("allStats: %+v\n", allStats)
		}
		return allStats[key] != nil
	}, 3*time.Second, 10*time.Millisecond, "missing DNS data for key %+v", key)
}

// TestDNSExceedsMaxPortsTruncates verifies that configuring more distinct
// DNS ports than the BPF program supports (DNS_PORTS_MAX = 8) truncates the
// list at config-load time rather than failing.
// Confirms that:
//   - reverseDNS init still succeeds (no error)
//   - traffic to one of the first 8 (sorted ascending) ports IS captured
//   - traffic to a dropped port (slot index >= 8) is NOT captured
func TestDNSExceedsMaxPortsTruncates(t *testing.T) {
	// OS-assigned ephemeral ports, starting at 32768 on Linux, avoid conflicts
	// with host services and sort well-after the fixed ports below.
	var ports [2]uint16
	for i := range ports {
		port := newTestServer(t, localhost, "udp")
		require.Greater(t, port, uint16(1006), "assumption about OS-assigned ports does not hold: got %d", port)
		ports[i] = port
	}
	slices.Sort(ports[:])
	portKept, portDropped := int(ports[0]), int(ports[1])

	// 9 distinct ports, sorted ascending: 53, 1001, ..., 1006, N >1006, M >N.
	// DNSPortsMax = 8, so `portDropped` (slot index 8 after sort) is dropped.
	mock.NewSystemProbe(t).SetInTest(
		"network_config.dns_monitoring_ports",
		[]int{53, 1001, 1002, 1003, 1004, 1005, 1006, portKept, portDropped},
	)
	cfg := config.New()
	cfg.CollectDNSStats = true
	cfg.CollectLocalDNS = true
	cfg.DNSTimeout = 1 * time.Second
	// The checks below look for domain names, so don't rely on the default.
	cfg.CollectDNSDomains = true

	rdns, err := NewReverseDNS(cfg, nil)
	require.NoError(t, err, "exceeding DNSPortsMax should truncate, not error")
	err = rdns.Start()
	require.NoError(t, err)
	reverseDNS := rdns.(*dnsMonitor)
	defer reverseDNS.Close()
	statKeeper := reverseDNS.statKeeper

	// The stats Key has no server port, so the kept and dropped queries share a Key whenever the
	// kernel reuses the ephemeral client port. Give each its own domain and check for that domain.
	domainKept, domainDropped := "kept.example.com", "dropped.example.com"

	// The snooper processes captured packets in order on one goroutine. Send the dropped query
	// first, so that once the kept query shows up, a wrongly captured dropped query would
	// already be in the stats when the Never check starts.

	// Traffic to `portDropped` (the dropped port) MUST NOT be captured.
	queryIPDropped, queryPortDropped, repsDropped, err := testdns.SendDNSQueriesOnPort([]string{domainDropped}, net.ParseIP(localhost), strconv.Itoa(portDropped), "udp")
	require.NoError(t, err)
	require.NotNil(t, repsDropped[0])

	// Traffic to `portKept` (the last kept slot, index 7) MUST be captured.
	queryIPKept, queryPortKept, repsKept, err := testdns.SendDNSQueriesOnPort([]string{domainKept}, net.ParseIP(localhost), strconv.Itoa(portKept), "udp")
	require.NoError(t, err)
	require.NotNil(t, repsKept[0])
	keyKept := getKey(queryIPKept, queryPortKept, localhost, syscall.IPPROTO_UDP)
	require.Eventually(t, func() bool {
		return hasDomains(statKeeper.Snapshot()[keyKept], domainKept)
	}, 3*time.Second, 10*time.Millisecond, "kept port %d (slot 7) should have been captured", portKept)

	keyDropped := getKey(queryIPDropped, queryPortDropped, localhost, syscall.IPPROTO_UDP)
	require.Never(t, func() bool {
		return hasDomains(statKeeper.Snapshot()[keyDropped], domainDropped)
	}, 500*time.Millisecond, 10*time.Millisecond, "dropped port %d (beyond slot 7) should NOT be captured", portDropped)
}

// TestDNSDeduplicatesPorts verifies that duplicate entries in
// DNSMonitoringPortList do not consume LOAD_CONSTANT slots.
func TestDNSDeduplicatesPorts(t *testing.T) {
	port := newTestServer(t, localhost, "udp")
	// 33 raw entries, but only 2 distinct (53 ×32 + open port ×1). Must succeed
	// because after deduplication only two slots are needed.
	ports := make([]int, 0, 33)
	for i := 0; i < 32; i++ {
		ports = append(ports, 53)
	}
	ports = append(ports, int(port))
	mock.NewSystemProbe(t).SetInTest("network_config.dns_monitoring_ports", ports)
	cfg := config.New()
	cfg.CollectDNSStats = true
	cfg.CollectLocalDNS = true
	cfg.DNSTimeout = 1 * time.Second

	rdns, err := NewReverseDNS(cfg, nil)
	require.NoError(t, err, "33 raw entries with only 2 distinct ports should pass dedup-then-cap check")
	err = rdns.Start()
	require.NoError(t, err)
	reverseDNS := rdns.(*dnsMonitor)
	t.Cleanup(reverseDNS.Close)

	// Send DNS to the duplicate-of-53 port and to the non-duplicate 5353
	// to confirm both distinct ports actually made it into BPF slots.
	statKeeper := reverseDNS.statKeeper
	queryIP, queryPort, reps, err := testdns.SendDNSQueriesOnPort([]string{"golang.org"}, net.ParseIP(localhost), strconv.Itoa(int(port)), "udp")
	require.NoError(t, err)
	require.NotNil(t, reps[0])
	key := getKey(queryIP, queryPort, localhost, syscall.IPPROTO_UDP)
	require.Eventually(t, func() bool {
		return statKeeper.Snapshot()[key] != nil
	}, 3*time.Second, 10*time.Millisecond, "duplicate-laden config should still capture the distinct non-default port")
}

// TestDNSOverLastSlot verifies that a port assigned to the highest
// LOAD_CONSTANT slot (slot index 7 with DNS_PORTS_MAX = 8) is matched by
// the BPF scan.
func TestDNSOverLastSlot(t *testing.T) {
	cfg := testConfig()
	cfg.CollectDNSStats = true
	cfg.CollectLocalDNS = true
	cfg.DNSTimeout = 1 * time.Second
	// 8 distinct ports, sorted ascending. Port 10053 ends up at slot
	// index 7 (the last slot). Sending DNS traffic to that port must be
	// captured.
	cfg.DNSMonitoringPortList = []int{53, 1053, 5053, 5353, 5355, 8053, 9053, 10053}

	rdns, err := NewReverseDNS(cfg, nil)
	require.NoError(t, err)
	err = rdns.Start()
	require.NoError(t, err)
	reverseDNS := rdns.(*dnsMonitor)
	defer reverseDNS.Close()

	statKeeper := reverseDNS.statKeeper
	port := newTestServerOnPort(t, localhost, "udp", 10053)
	queryIP, queryPort, reps, err := testdns.SendDNSQueriesOnPort([]string{"golang.org"}, net.ParseIP(localhost), strconv.Itoa(int(port)), "udp")
	require.NoError(t, err)
	require.NotNil(t, reps[0])

	key := getKey(queryIP, queryPort, localhost, syscall.IPPROTO_UDP)
	require.Eventually(t, func() bool {
		return statKeeper.Snapshot()[key] != nil
	}, 3*time.Second, 10*time.Millisecond, "missing DNS data for port 10053 (slot index 7) — likely a regression in the unrolled is_dns_port scan or ConstantEditor emission")
}

func newTestServer(t *testing.T, ip string, protocol string) uint16 {
	return newTestServerOnPort(t, ip, protocol, 0)
}

func newTestServerOnPort(t *testing.T, ip string, protocol string, port int) uint16 {
	t.Helper()
	addr := net.JoinHostPort(ip, strconv.Itoa(port))
	srv := &mdns.Server{
		Addr: addr,
		Net:  protocol,
		Handler: mdns.HandlerFunc(func(w mdns.ResponseWriter, r *mdns.Msg) {
			msg := mdns.Msg{}
			msg.SetReply(r)
			msg.SetRcode(r, mdns.RcodeServerFailure)
			_ = w.WriteMsg(&msg)
		}),
	}

	initChan := make(chan error, 1)
	srv.NotifyStartedFunc = func() {
		initChan <- nil
	}
	go func() {
		initChan <- srv.ListenAndServe()
		close(initChan)
	}()

	if err := <-initChan; err != nil {
		t.Errorf("could not initialize DNS server: %s", err)
		return uint16(0)
	}

	t.Cleanup(func() {
		_ = srv.Shutdown()
	})
	return uint16(srv.PacketConn.LocalAddr().(*net.UDPAddr).Port)
}

func TestDNSOverUDPTimeoutCount(t *testing.T) {
	reverseDNS := initDNSTestsWithDomainCollection(t, false)
	defer reverseDNS.Close()
	statKeeper := reverseDNS.statKeeper

	invalidServerIP := "8.8.8.90"
	domainQueried := "agafsdfsdasdfsd"
	queryIP, queryPort, reps, err := testdns.SendDNSQueries([]string{domainQueried}, net.ParseIP(invalidServerIP), "udp")
	require.ErrorIs(t, err, os.ErrDeadlineExceeded, "error should be i/o timeout")
	require.Len(t, reps, 1)
	require.Nil(t, reps[0])

	var allStats StatsByKeyByNameByType
	key := getKey(queryIP, queryPort, invalidServerIP, syscall.IPPROTO_UDP)
	require.Eventually(t, func() bool {
		allStats = statKeeper.Snapshot()
		return allStats[key] != nil
	}, 3*time.Second, 10*time.Millisecond, "missing DNS data for key %v", key)
	assert.Equal(t, 0, len(allStats[key][ToHostname(domainQueried)][TypeA].CountByRcode))
	assert.Equal(t, uint32(1), allStats[key][ToHostname(domainQueried)][TypeA].Timeouts)
	assert.Equal(t, uint64(0), allStats[key][ToHostname(domainQueried)][TypeA].SuccessLatencySum)
	assert.Equal(t, uint64(0), allStats[key][ToHostname(domainQueried)][TypeA].FailureLatencySum)
}

func TestDNSOverUDPTimeoutCountWithoutDomain(t *testing.T) {
	reverseDNS := initDNSTests(t, false, false)
	defer reverseDNS.Close()
	statKeeper := reverseDNS.statKeeper

	invalidServerIP := "8.8.8.90"
	domainQueried := "agafsdfsdasdfsd"
	queryIP, queryPort, reps, err := testdns.SendDNSQueries([]string{domainQueried}, net.ParseIP(invalidServerIP), "udp")
	require.ErrorIs(t, err, os.ErrDeadlineExceeded, "error should be i/o timeout")
	require.Len(t, reps, 1)
	require.Nil(t, reps[0])

	key := getKey(queryIP, queryPort, invalidServerIP, syscall.IPPROTO_UDP)
	var allStats StatsByKeyByNameByType
	require.Eventuallyf(t, func() bool {
		allStats = statKeeper.Snapshot()
		return allStats[key] != nil
	}, 3*time.Second, 10*time.Millisecond, "missing DNS data for key %v", key)

	assert.Equal(t, 0, len(allStats[key][ToHostname("")][TypeA].CountByRcode))
	assert.Equal(t, uint32(1), allStats[key][ToHostname("")][TypeA].Timeouts)
	assert.Equal(t, uint64(0), allStats[key][ToHostname("")][TypeA].SuccessLatencySum)
	assert.Equal(t, uint64(0), allStats[key][ToHostname("")][TypeA].FailureLatencySum)
}

func TestParsingError(t *testing.T) {
	cacheTelemetry.length.Set(0)
	snooperTelemetry.decodingErrors.Delete()
	cfg := testConfig()
	cfg.CollectDNSStats = false
	cfg.CollectLocalDNS = false
	cfg.CollectDNSDomains = false
	cfg.DNSTimeout = 15 * time.Second
	rdns, err := NewReverseDNS(cfg, nil)
	require.NoError(t, err)
	err = rdns.Start()
	require.NoError(t, err)
	defer rdns.Close()

	reverseDNS := rdns.(*dnsMonitor)
	// Packets start at their IP header. Pass a complete IPv4 header with an
	// invalid header length (IHL 0), which should result in a parsing error
	// rather than a truncated packet.
	malformed := make([]byte, 20)
	malformed[0] = 0x40 // version 4, IHL 0
	err = reverseDNS.processPacket(malformed, &filter.AFPacketInfo{}, time.Now())
	require.NoError(t, err)
	assert.True(t, cacheTelemetry.length.Load() == 0)
	assert.True(t, snooperTelemetry.decodingErrors.Load() == 1)
}

func TestDNSOverIPv6(t *testing.T) {
	reverseDNS := initDNSTestsWithDomainCollection(t, true)
	defer reverseDNS.Close()
	statKeeper := reverseDNS.statKeeper
	domain := "missingdomain.com"
	serverIP := testdns.GetServerIP(t)

	queryIP, queryPort, reps := testdns.SendDNSQueriesAndCheckError(t, []string{domain}, serverIP, "udp")
	require.NotNil(t, reps[0])

	key := getKey(queryIP, queryPort, serverIP.String(), syscall.IPPROTO_UDP)
	var allStats StatsByKeyByNameByType
	require.Eventually(t, func() bool {
		allStats = statKeeper.Snapshot()
		return allStats[key] != nil
	}, 3*time.Second, 10*time.Millisecond, "missing DNS data for key %v", key)

	stats := allStats[key][ToHostname(domain)][TypeA]
	assert.Equal(t, 1, len(stats.CountByRcode))
	assert.Equal(t, uint32(1), stats.CountByRcode[uint32(layers.DNSResponseCodeNXDomain)])
}

func TestDNSNestedCNAME(t *testing.T) {
	cacheTelemetry.length.Set(0)
	cacheTelemetry.lookups.Delete()
	cacheTelemetry.resolved.Delete()
	reverseDNS := initDNSTestsWithDomainCollection(t, true)
	defer reverseDNS.Close()
	statKeeper := reverseDNS.statKeeper

	domain := "nestedcname.com"

	serverIP := testdns.GetServerIP(t)

	queryIP, queryPort, reps := testdns.SendDNSQueriesAndCheckError(t, []string{domain}, serverIP, "udp")
	require.NotNil(t, reps[0])

	key := getKey(queryIP, queryPort, serverIP.String(), syscall.IPPROTO_UDP)

	var allStats StatsByKeyByNameByType
	require.Eventually(t, func() bool {
		allStats = statKeeper.Snapshot()
		return allStats[key] != nil
	}, 3*time.Second, 10*time.Millisecond, "missing DNS data for key %v", key)

	stats := allStats[key][ToHostname(domain)][TypeA]
	assert.Equal(t, 1, len(stats.CountByRcode))
	assert.Equal(t, uint32(1), stats.CountByRcode[uint32(layers.DNSResponseCodeNoErr)])

	checkSnooping(t, serverIP.String(), domain, reverseDNS)
}

func TestDNSPortReconfiguration(t *testing.T) {
	// First configuration with port 5300
	cfg := testConfig()
	cfg.CollectDNSStats = true
	cfg.CollectLocalDNS = true
	cfg.DNSTimeout = 1 * time.Second
	cfg.CollectDNSDomains = true
	cfg.DNSMonitoringPortList = []int{5300}

	rdns, err := NewReverseDNS(cfg, nil)
	require.NoError(t, err)
	err = rdns.Start()
	require.NoError(t, err)
	reverseDNS := rdns.(*dnsMonitor)

	statKeeper := reverseDNS.statKeeper

	// The stats Key has no server port, only the client IP and port. If the kernel hands the
	// same ephemeral port to the query on the monitored port and to the query on the
	// unmonitored one (each socket is closed before the next is opened), both queries have the
	// same Key. A Key-only check then sees the monitored query's stats and wrongly concludes
	// that the unmonitored query was captured. Use a distinct domain per server port, and check
	// for that domain under the Key, so each assertion looks only at its own query.
	domains5300 := []string{"port5300.example.com"}
	domains5301 := []string{"port5301.example.com"}

	// Start test servers on both ports
	port5300 := newTestServerOnPort(t, localhost, "udp", 5300)
	port5301 := newTestServerOnPort(t, localhost, "udp", 5301)

	// The snooper processes captured packets in order on one goroutine. In each half, send the
	// unmonitored query first and wait for the monitored one before checking the unmonitored
	// one. That way, a wrongly captured unmonitored query is already in the stats when the
	// Never check starts.

	// Send queries to port 5301 (should NOT be captured)
	queryIP5301, queryPort5301, reps, err := testdns.SendDNSQueriesOnPort(domains5301, net.ParseIP(localhost), strconv.Itoa(int(port5301)), "udp")
	require.NoError(t, err)
	require.NotNil(t, reps[0])

	// Send queries to port 5300 (should be captured)
	queryIP5300, queryPort5300, reps, err := testdns.SendDNSQueriesOnPort(domains5300, net.ParseIP(localhost), strconv.Itoa(int(port5300)), "udp")
	require.NoError(t, err)
	require.NotNil(t, reps[0])

	// Verify port 5300 is captured
	key5300 := getKey(queryIP5300, queryPort5300, localhost, syscall.IPPROTO_UDP)
	require.Eventually(t, func() bool {
		allStats := statKeeper.Snapshot()
		return hasDomains(allStats[key5300], domains5300...)
	}, 3*time.Second, 10*time.Millisecond, "missing DNS data for port 5300")

	// Verify port 5301 is NOT captured
	key5301 := getKey(queryIP5301, queryPort5301, localhost, syscall.IPPROTO_UDP)
	require.Never(t, func() bool {
		allStats := statKeeper.Snapshot()
		return hasDomains(allStats[key5301], domains5301...)
	}, 500*time.Millisecond, 10*time.Millisecond, "found DNS data for port 5301 when it should be missing")

	// Close the first DNS monitor
	reverseDNS.Close()

	// Second configuration with port 5301
	cfg2 := testConfig()
	cfg2.CollectDNSStats = true
	cfg2.CollectLocalDNS = true
	cfg2.DNSTimeout = 1 * time.Second
	cfg2.CollectDNSDomains = true
	cfg2.DNSMonitoringPortList = []int{5301}

	rdns2, err := NewReverseDNS(cfg2, nil)
	require.NoError(t, err)
	err = rdns2.Start()
	require.NoError(t, err)
	reverseDNS2 := rdns2.(*dnsMonitor)
	defer reverseDNS2.Close()

	statKeeper2 := reverseDNS2.statKeeper

	// Send queries to port 5300 (should NOT be captured this time)
	queryIP5300_2, queryPort5300_2, reps, err := testdns.SendDNSQueriesOnPort(domains5300, net.ParseIP(localhost), strconv.Itoa(int(port5300)), "udp")
	require.NoError(t, err)
	require.NotNil(t, reps[0])

	// Send queries to port 5301 (should be captured this time)
	queryIP5301_2, queryPort5301_2, reps, err := testdns.SendDNSQueriesOnPort(domains5301, net.ParseIP(localhost), strconv.Itoa(int(port5301)), "udp")
	require.NoError(t, err)
	require.NotNil(t, reps[0])

	// Verify port 5301 is captured (also the sync point for the check below)
	key5301_2 := getKey(queryIP5301_2, queryPort5301_2, localhost, syscall.IPPROTO_UDP)
	require.Eventually(t, func() bool {
		allStats := statKeeper2.Snapshot()
		return hasDomains(allStats[key5301_2], domains5301...)
	}, 3*time.Second, 10*time.Millisecond, "missing DNS data for port 5301")

	// Verify port 5300 is NOT captured
	key5300_2 := getKey(queryIP5300_2, queryPort5300_2, localhost, syscall.IPPROTO_UDP)
	require.Never(t, func() bool {
		allStats := statKeeper2.Snapshot()
		return hasDomains(allStats[key5300_2], domains5300...)
	}, 500*time.Millisecond, 10*time.Millisecond, "found DNS data for port 5300 when it should be missing")
}

func testConfig() *config.Config {
	return config.New()
}
