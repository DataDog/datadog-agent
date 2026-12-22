// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux || (windows && npm)

package sender

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"runtime"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
	"unique"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go4.org/intern"

	"github.com/DataDog/datadog-agent/comp/core/config"
	hostname "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	sysprobeconfigmock "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/mock"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	taggernoop "github.com/DataDog/datadog-agent/comp/core/tagger/impl-noop"
	"github.com/DataDog/datadog-agent/comp/core/tagger/tags"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	connectionsforwardermock "github.com/DataDog/datadog-agent/comp/forwarder/connectionsforwarder/mock"
	npcollectorimpl "github.com/DataDog/datadog-agent/comp/networkpath/npcollector/impl"
	npmodel "github.com/DataDog/datadog-agent/comp/networkpath/npcollector/model"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/eventmonitor"
	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/dns"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
	"github.com/DataDog/datadog-agent/pkg/process/util"
	"github.com/DataDog/datadog-agent/pkg/process/util/api"
	evmodel "github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	utilintern "github.com/DataDog/datadog-agent/pkg/util/intern"
)

const (
	testTaskARN    = "arn:aws:ecs:us-east-1:123456789012:task/cluster/0123456789abcdef"
	testTaskARNTag = tags.TaskARN + ":" + testTaskARN
)

func makeConnection(pid int32) network.ConnectionStats {
	return network.ConnectionStats{
		ConnectionTuple: network.ConnectionTuple{
			Pid:    uint32(pid),
			Source: util.AddressFromString(fmt.Sprintf("1.1.1.%d", pid)),
			Dest:   util.AddressFromString(fmt.Sprintf("1.1.%d.1", pid)),
		},
	}
}

func makeConnections(n int) []network.ConnectionStats {
	conns := make([]network.ConnectionStats, 0)
	for i := 1; i <= n; i++ {
		c := makeConnection(int32(i))
		c.ContainerID.Source = intern.GetByString(strconv.Itoa(int(c.Pid)))
		conns = append(conns, c)
	}
	return conns
}

type fakeConnectionSource struct{}

func (f *fakeConnectionSource) RegisterClient(_ string) error { return nil }
func (f *fakeConnectionSource) GetActiveConnections(_ string) (*network.Connections, func(), error) {
	return nil, nil, nil
}
func (f *fakeConnectionSource) GetProcessCacheTags() map[uint32][]string {
	return nil
}

func mockDirectSender(t *testing.T, overrides map[string]interface{}) *directSender {
	hostnameComp, _ := hostname.NewMock("test")
	wmeta := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Supply(config.Params{}),
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	d, err := New(t.Context(), &fakeConnectionSource{}, Dependencies{
		Config:         config.NewMock(t),
		Logger:         logmock.New(t),
		Sysprobeconfig: sysprobeconfigmock.NewMockWithOverrides(t, overrides),
		Tagger:         taggernoop.NewComponent(),
		Wmeta:          wmeta,
		Hostname:       hostnameComp,
		Forwarder:      connectionsforwardermock.Mock(t),
		NPCollector:    npcollectorimpl.NewMock().Comp,
	})
	require.NoError(t, err)
	return d.(*directSender)
}

func TestNetworkConnectionBatching(t *testing.T) {
	d := mockDirectSender(t, nil)
	for i, tc := range []struct {
		cur, last      []network.ConnectionStats
		maxSize        int
		expectedTotal  int
		expectedChunks int
	}{
		{
			cur:            makeConnections(3),
			maxSize:        1,
			expectedTotal:  3,
			expectedChunks: 3,
		},
		{
			cur:            makeConnections(3),
			maxSize:        2,
			expectedTotal:  3,
			expectedChunks: 2,
		},
		{
			cur:            makeConnections(4),
			maxSize:        10,
			expectedTotal:  4,
			expectedChunks: 1,
		},
		{
			cur:            makeConnections(4),
			maxSize:        3,
			expectedTotal:  4,
			expectedChunks: 2,
		},
		{
			cur:            makeConnections(6),
			maxSize:        2,
			expectedTotal:  6,
			expectedChunks: 3,
		},
	} {
		d.maxConnsPerMessage = tc.maxSize
		d.networkID = "nid"
		conns := &network.Connections{BufferedData: network.BufferedData{Conns: tc.cur}}
		payloads := slices.Collect(d.batches(conns, 1))
		assert.Equal(t, tc.expectedChunks, len(payloads), "len %d", i)
		total := 0
		for i, payload := range payloads {
			m, err := model.DecodeMessage(payload)
			require.NoError(t, err)
			c, ok := m.Body.(*model.CollectorConnections)
			require.True(t, ok)

			total += len(c.Connections)
			assert.Equal(t, int32(tc.expectedChunks), c.GroupSize, "group size test %d", i)

			assert.Equal(t, len(c.Connections), len(c.ContainerForPid))
			assert.Equal(t, "nid", c.NetworkId)
			for _, conn := range c.Connections {
				assert.Contains(t, c.ContainerForPid, conn.Pid)
				assert.Equal(t, strconv.Itoa(int(conn.Pid)), c.ContainerForPid[conn.Pid])
			}
		}
		assert.Equal(t, tc.expectedTotal, total, "total test %d", i)
	}
}

func TestNetworkPathConnectionsBytes(t *testing.T) {
	d := mockDirectSender(t, nil)
	conn := makeConnection(1)
	conn.Last.SentBytes = 5
	conn.Last.RecvBytes = 6

	conns := &network.Connections{BufferedData: network.BufferedData{Conns: []network.ConnectionStats{conn}}}
	got := d.networkPathConnection(&conns.Conns[0], conns)

	assert.Equal(t, uint64(5), got.SentBytes)
	assert.Equal(t, uint64(6), got.RecvBytes)
}

func TestNetworkConnectionBatchingWithDNS(t *testing.T) {
	d := mockDirectSender(t, nil)
	d.maxConnsPerMessage = 1
	p := makeConnections(4)
	conns := &network.Connections{
		BufferedData: network.BufferedData{Conns: p},
		DNS: map[util.Address][]dns.Hostname{
			util.AddressFromString("1.1.4.1"): {dns.ToHostname("datacat.edu")},
		},
	}
	payloads := slices.Collect(d.batches(conns, 1))
	assert.Len(t, payloads, 4)
	for i, payload := range payloads {
		m, err := model.DecodeMessage(payload)
		require.NoError(t, err)
		c, ok := m.Body.(*model.CollectorConnections)
		require.True(t, ok)

		// Only the last chunk should have a DNS mapping
		if i == 3 {
			assert.NotEmpty(t, c.EncodedDnsLookups)
		} else {
			assert.Empty(t, c.EncodedDnsLookups)
		}
	}
}

func TestBatchSimilarConnectionsTogether(t *testing.T) {
	p := makeConnections(6)
	p[0].Dest = util.AddressFromString("1.1.2.3")
	p[1].Dest = util.AddressFromString("1.2.3.4")
	p[2].Dest = util.AddressFromString("1.3.4.5")
	p[3].Dest = util.AddressFromString("1.1.2.3")
	p[4].Dest = util.AddressFromString("1.2.3.4")
	p[5].Dest = util.AddressFromString("1.3.4.5")

	d := mockDirectSender(t, nil)
	d.maxConnsPerMessage = 2
	conns := &network.Connections{BufferedData: network.BufferedData{Conns: p}}
	sortConnections(conns.Conns)
	payloads := slices.Collect(d.batches(conns, 1))

	assert.Len(t, payloads, 3)
	for _, payload := range payloads {
		m, err := model.DecodeMessage(payload)
		require.NoError(t, err)
		c, ok := m.Body.(*model.CollectorConnections)
		require.True(t, ok)

		rAddr := c.Connections[0].Raddr.Ip
		for _, cc := range c.Connections {
			assert.Equal(t, rAddr, cc.Raddr.Ip)
		}

		lastSeenPID := c.Connections[0].Pid
		for _, cc := range c.Connections {
			assert.LessOrEqual(t, lastSeenPID, cc.Pid)
			lastSeenPID = cc.Pid
		}
	}
}

func TestNetworkConnectionBatchingWithDomainsByQueryType(t *testing.T) {
	p := makeConnections(4)
	domains := []string{"foo.com", "bar.com", "baz.com"}
	p[1].DNSStats = map[dns.Hostname]map[dns.QueryType]dns.Stats{
		dns.ToHostname("foo.com"): {dns.TypeA: dns.Stats{Timeouts: 1}},
	}
	p[2].DNSStats = map[dns.Hostname]map[dns.QueryType]dns.Stats{
		dns.ToHostname("foo.com"): {dns.TypeA: dns.Stats{Timeouts: 2}},
		dns.ToHostname("baz.com"): {dns.TypeA: dns.Stats{Timeouts: 3}},
	}
	p[3].DNSStats = map[dns.Hostname]map[dns.QueryType]dns.Stats{
		dns.ToHostname("bar.com"): {dns.TypeA: dns.Stats{Timeouts: 4}},
		dns.ToHostname("baz.com"): {dns.TypeA: dns.Stats{Timeouts: 5}},
	}

	d := mockDirectSender(t, nil)
	d.maxConnsPerMessage = 1
	conns := &network.Connections{BufferedData: network.BufferedData{Conns: p}}
	payloads := slices.Collect(d.batches(conns, 1))

	assert.Len(t, payloads, 4)
	for i, payload := range payloads {
		m, err := model.DecodeMessage(payload)
		require.NoError(t, err)
		c, ok := m.Body.(*model.CollectorConnections)
		require.True(t, ok)

		domaindb, _ := c.GetDNSNames()

		// verify nothing was put in the DnsStatsByDomain bucket by mistake
		assert.Equal(t, len(c.Connections[0].DnsStatsByDomain), 0)
		assert.Equal(t, len(c.Connections[0].DnsStatsByDomainByQueryType), 0)

		switch i {
		case 0:
			assert.Equal(t, len(domaindb), 0)
		case 1:
			assert.Equal(t, len(domaindb), 1)
			assert.Equal(t, domains[0], domaindb[0])

			// check for correctness of the data
			conn := c.Connections[0]
			//val, ok := conn.DnsStatsByDomainByQueryType[0]
			assert.Equal(t, 1, len(conn.DnsStatsByDomainOffsetByQueryType))
			// we don't know what hte offset will be, but since there's only one
			// the iteration should only happen once
			for off, val := range conn.DnsStatsByDomainOffsetByQueryType {
				// first, verify the hostname is what we expect
				domainstr, err := c.GetDNSNameByOffset(off)
				assert.Nil(t, err)
				assert.Equal(t, domainstr, domains[0])
				assert.Equal(t, val.DnsStatsByQueryType[int32(dns.TypeA)].DnsTimeouts, uint32(1))
			}

		case 2:
			assert.Equal(t, len(domaindb), 2)
			assert.Contains(t, domaindb, domains[0])
			assert.Contains(t, domaindb, domains[2])
			assert.NotContains(t, domaindb, domains[1])

			conn := c.Connections[0]
			for off, val := range conn.DnsStatsByDomainOffsetByQueryType {
				// first, verify the hostname is what we expect
				domainstr, err := c.GetDNSNameByOffset(off)
				assert.Nil(t, err)

				idx := slices.Index(domains, domainstr)
				assert.NotEqual(t, -1, idx)

				switch idx {
				case 0:
					assert.Equal(t, val.DnsStatsByQueryType[int32(dns.TypeA)].DnsTimeouts, uint32(2))
				case 2:
					assert.Equal(t, val.DnsStatsByQueryType[int32(dns.TypeA)].DnsTimeouts, uint32(3))
				default:
					assert.True(t, false, fmt.Sprintf("unexpected index %v", idx))
				}
			}

		case 3:
			assert.Equal(t, len(domaindb), 2)
			assert.Contains(t, domaindb, domains[1])
			assert.Contains(t, domaindb, domains[2])
			assert.NotContains(t, domaindb, domains[0])

			conn := c.Connections[0]
			for off, val := range conn.DnsStatsByDomainOffsetByQueryType {
				// first, verify the hostname is what we expect
				domainstr, err := c.GetDNSNameByOffset(off)
				assert.Nil(t, err)

				idx := slices.Index(domains, domainstr)
				assert.NotEqual(t, -1, idx)

				switch idx {
				case 1:
					assert.Equal(t, val.DnsStatsByQueryType[int32(dns.TypeA)].DnsTimeouts, uint32(4))
				case 2:
					assert.Equal(t, val.DnsStatsByQueryType[int32(dns.TypeA)].DnsTimeouts, uint32(5))
				default:
					assert.True(t, false, fmt.Sprintf("unexpected index %v", idx))
				}
			}
		}
	}
}

func TestNetworkConnectionBatchingWithRoutes(t *testing.T) {
	p := makeConnections(8)
	routes := []*model.Route{
		{Subnet: &model.Subnet{Alias: "foo1"}},
		{Subnet: &model.Subnet{Alias: "foo2"}},
		{Subnet: &model.Subnet{Alias: "foo3"}},
		{Subnet: &model.Subnet{Alias: "foo4"}},
		{Subnet: &model.Subnet{Alias: "foo5"}},
	}

	p[0].Via = &network.Via{Subnet: network.Subnet{Alias: "foo1"}}
	p[1].Via = &network.Via{Subnet: network.Subnet{Alias: "foo2"}}
	p[2].Via = &network.Via{Subnet: network.Subnet{Alias: "foo3"}}
	p[3].Via = &network.Via{Subnet: network.Subnet{Alias: "foo4"}}
	p[4].Via = nil
	p[5].Via = &network.Via{Subnet: network.Subnet{Alias: "foo5"}}
	p[6].Via = &network.Via{Subnet: network.Subnet{Alias: "foo4"}}
	p[7].Via = &network.Via{Subnet: network.Subnet{Alias: "foo3"}}

	d := mockDirectSender(t, nil)
	d.maxConnsPerMessage = 4
	conns := &network.Connections{BufferedData: network.BufferedData{Conns: p}}
	payloads := slices.Collect(d.batches(conns, 1))
	assert.Len(t, payloads, 2)

	for i, payload := range payloads {
		m, err := model.DecodeMessage(payload)
		require.NoError(t, err)
		c, ok := m.Body.(*model.CollectorConnections)
		require.True(t, ok)

		switch i {
		case 0:
			require.Equal(t, int32(0), c.Connections[0].RouteIdx)
			require.Equal(t, int32(1), c.Connections[1].RouteIdx)
			require.Equal(t, int32(2), c.Connections[2].RouteIdx)
			require.Equal(t, int32(3), c.Connections[3].RouteIdx)
			require.Len(t, c.Routes, 4)
			require.Equal(t, routes[0].Subnet.Alias, c.Routes[0].Subnet.Alias)
			require.Equal(t, routes[1].Subnet.Alias, c.Routes[1].Subnet.Alias)
			require.Equal(t, routes[2].Subnet.Alias, c.Routes[2].Subnet.Alias)
			require.Equal(t, routes[3].Subnet.Alias, c.Routes[3].Subnet.Alias)
		case 1:
			require.Equal(t, int32(-1), c.Connections[0].RouteIdx)
			require.Equal(t, int32(0), c.Connections[1].RouteIdx)
			require.Equal(t, int32(1), c.Connections[2].RouteIdx)
			require.Equal(t, int32(2), c.Connections[3].RouteIdx)
			require.Len(t, c.Routes, 3)
			require.Equal(t, routes[4].Subnet.Alias, c.Routes[0].Subnet.Alias)
			require.Equal(t, routes[3].Subnet.Alias, c.Routes[1].Subnet.Alias)
			require.Equal(t, routes[2].Subnet.Alias, c.Routes[2].Subnet.Alias)
		}
	}
}

func TestNetworkConnectionTags(t *testing.T) {
	p := makeConnections(8)
	tags := []string{
		"tag0",
		"tag1",
		"tag2",
		"tag3",
	}
	p[0].Tags = []*intern.Value{intern.GetByString(tags[0])}
	// p[1] contains no tags
	p[2].Tags = []*intern.Value{intern.GetByString(tags[0]), intern.GetByString(tags[2])}
	p[3].Tags = []*intern.Value{intern.GetByString(tags[1]), intern.GetByString(tags[2])}
	p[4].Tags = []*intern.Value{intern.GetByString(tags[1])}
	p[5].Tags = []*intern.Value{intern.GetByString(tags[2])}
	p[6].Tags = []*intern.Value{intern.GetByString(tags[3])}
	p[7].Tags = []*intern.Value{intern.GetByString(tags[2]), intern.GetByString(tags[3])}

	type fakeConn struct {
		tags []string
	}
	expectedTags := []fakeConn{
		{tags: []string{"tag0"}},
		{},
		{tags: []string{"tag0", "tag2"}},
		{tags: []string{"tag1", "tag2"}},
		{tags: []string{"tag1"}},
		{tags: []string{"tag2"}},
		{tags: []string{"tag3"}},
		{tags: []string{"tag2", "tag3"}},
	}
	var foundTags []fakeConn

	d := mockDirectSender(t, nil)
	d.maxConnsPerMessage = 4
	conns := &network.Connections{BufferedData: network.BufferedData{Conns: p}}
	payloads := slices.Collect(d.batches(conns, 1))

	assert.Len(t, payloads, 2)
	for _, p := range payloads {
		m, err := model.DecodeMessage(p)
		require.NoError(t, err)
		c, ok := m.Body.(*model.CollectorConnections)
		require.True(t, ok)

		for _, conn := range c.Connections {
			// conn.Tags must be used between system-probe and the agent only
			assert.Nil(t, conn.Tags)
			foundTags = append(foundTags, fakeConn{tags: c.GetConnectionsTags(conn.TagsIdx)})
		}
	}

	require.EqualValues(t, expectedTags, foundTags)
}

func TestNetworkConnectionCertTags(t *testing.T) {
	p := makeConnections(4)
	p[0].CertInfo = unique.Make(network.CertInfo{
		SerialNumber: "0a03",
		Algorithms:   network.CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha384"},
	})
	p[1].PeerCertInfo = unique.Make(network.CertInfo{
		Algorithms: network.CertAlgorithms{KeyAlgorithm: "rsa", KeySize: 2048, SignatureAlgorithm: "sha256-rsa"},
		IssuerAKI:  "e40fc638a8bdda66661fe7d5e28493c0e90d2064",
	})
	// p[2] has no certificate
	// p[3] has TLS tags too, so both certs' tags are merged into the TLS tags' map
	p[3].TLSTags = tls.Tags{ChosenVersion: 0x0304, CipherSuite: 0x1301}
	p[3].CertInfo = p[0].CertInfo
	p[3].PeerCertInfo = p[1].PeerCertInfo

	d := mockDirectSender(t, nil)
	conns := &network.Connections{BufferedData: network.BufferedData{Conns: p}}
	payloads := slices.Collect(d.batches(conns, 1))
	require.Len(t, payloads, 1)
	m, err := model.DecodeMessage(payloads[0])
	require.NoError(t, err)
	c, ok := m.Body.(*model.CollectorConnections)
	require.True(t, ok)
	require.Len(t, c.Connections, 4)

	assert.ElementsMatch(t, []string{
		"tls_cert_serial:0a03",
		"tls_cert_key_algorithm:ecdsa",
		"tls_cert_curve:p256",
		"tls_cert_signature_algorithm:ecdsa-sha384",
	}, c.GetConnectionsTags(c.Connections[0].TagsIdx))
	assert.ElementsMatch(t, []string{
		"tls_peer_cert_key_algorithm:rsa",
		"tls_peer_cert_key_size:2048",
		"tls_peer_cert_signature_algorithm:sha256-rsa",
		"tls_peer_cert_issuer_aki:e40fc638a8bdda66661fe7d5e28493c0e90d2064",
		"tls_peer_chain_algs:rsa-2048_sha256-rsa",
	}, c.GetConnectionsTags(c.Connections[1].TagsIdx))
	assert.Empty(t, c.GetConnectionsTags(c.Connections[2].TagsIdx))
	assert.ElementsMatch(t, []string{
		"tls.version:tls_1.3",
		"tls.cipher_suite_id:0x1301",
		"tls_cert_serial:0a03",
		"tls_cert_key_algorithm:ecdsa",
		"tls_cert_curve:p256",
		"tls_cert_signature_algorithm:ecdsa-sha384",
		"tls_peer_cert_key_algorithm:rsa",
		"tls_peer_cert_key_size:2048",
		"tls_peer_cert_signature_algorithm:sha256-rsa",
		"tls_peer_cert_issuer_aki:e40fc638a8bdda66661fe7d5e28493c0e90d2064",
		"tls_peer_chain_algs:rsa-2048_sha256-rsa",
	}, c.GetConnectionsTags(c.Connections[3].TagsIdx))
}

func TestNetworkConnectionTagsTLSPreexisting(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("pre-existing connections are not detected on Windows")
	}

	p := makeConnections(3)
	for i := range p {
		p[i].Type = network.TCP
		p[i].ProtocolStack = protocols.Stack{Encryption: protocols.TLS}
	}
	// p[0] was already established when first seen and has no hello tags
	p[1].Monotonic.TCPEstablished = 1
	p[1].TLSTags = tls.Tags{ChosenVersion: 0x0304}
	// p[2] is new and still mid-handshake
	p[2].Monotonic.TCPEstablished = 1

	d := mockDirectSender(t, nil)
	conns := &network.Connections{BufferedData: network.BufferedData{Conns: p}}
	payloads := slices.Collect(d.batches(conns, 1))
	require.Len(t, payloads, 1)
	m, err := model.DecodeMessage(payloads[0])
	require.NoError(t, err)
	c, ok := m.Body.(*model.CollectorConnections)
	require.True(t, ok)
	require.Len(t, c.Connections, 3)

	assert.Contains(t, c.GetConnectionsTags(c.Connections[0].TagsIdx), tls.TagTLSPreexisting)
	assert.NotContains(t, c.GetConnectionsTags(c.Connections[1].TagsIdx), tls.TagTLSPreexisting)
	assert.NotContains(t, c.GetConnectionsTags(c.Connections[2].TagsIdx), tls.TagTLSPreexisting)
}

type fakeEventMonitor struct{}

func (f *fakeEventMonitor) AddEventConsumerHandler(_ eventmonitor.EventConsumerHandler) error {
	return nil
}

func TestNetworkConnectionTagsWithService(t *testing.T) {
	p := makeConnections(1)
	tags := []string{"tag0"}
	p[0].Tags = []*intern.Value{intern.GetByString(tags[0])}

	// Have to be sorted with the usage of tags encoder v3
	expectedTags := []string{"process_context:my-server", "process_name:my-server.sh", "tag0"}

	var dsch eventmonitor.EventConsumerHandler
	d := mockDirectSender(t, map[string]interface{}{
		"network_config.enabled":                                true, // necessary to prevent Adjust from undoing the setting below
		"system_probe_config.process_service_inference.enabled": true,
	})
	evm := &fakeEventMonitor{}
	dsc, err := NewDirectSenderConsumer(evm, d.log, d.sysprobeconfig)
	require.NoError(t, err)
	t.Cleanup(func() { directSenderConsumerInstance.Store(nil) })
	dsch = dsc.(eventmonitor.EventConsumerHandler)
	e := evmodel.NewFakeEvent()
	e.Type = uint32(evmodel.ExecEventType)
	e.ProcessContext = &evmodel.ProcessContext{Process: evmodel.Process{PIDContext: evmodel.PIDContext{Pid: p[0].Pid}}}
	e.Exec.Process = &e.ProcessContext.Process
	copiedEvent := dsch.Copy(e)
	proc := copiedEvent.(*process)
	proc.Cmdline = []string{"my-server.sh"}
	proc.Cwd = t.TempDir()
	proc.Comm = "my-server.sh"
	proc.Exe = "/usr/bin/bash"
	dsch.HandleEvent(proc)

	d.maxConnsPerMessage = 1
	conns := &network.Connections{BufferedData: network.BufferedData{Conns: p}}
	payloads := slices.Collect(d.batches(conns, 1))

	assert.Len(t, payloads, 1)
	m, err := model.DecodeMessage(payloads[0])
	require.NoError(t, err)
	connections, ok := m.Body.(*model.CollectorConnections)
	require.True(t, ok)
	assert.Len(t, connections.Connections, 1)
	require.EqualValues(t, expectedTags, connections.GetConnectionsTags(connections.Connections[0].TagsIdx))
}

func TestNetworkConnectionProcessTags(t *testing.T) {
	p := makeConnections(4)
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	// Configure process tags for specific PIDs
	pid1EntityID := taggertypes.NewEntityID(taggertypes.Process, strconv.Itoa(int(p[0].Pid)))
	pid2EntityID := taggertypes.NewEntityID(taggertypes.Process, strconv.Itoa(int(p[1].Pid)))
	pid3EntityID := taggertypes.NewEntityID(taggertypes.Process, strconv.Itoa(int(p[2].Pid)))
	// Intentionally leave conns[3].Pid without tags to test empty case

	fakeTagger.SetTags(pid1EntityID, "process", nil, nil, []string{"env:prod", "service:web"}, nil)
	fakeTagger.SetTags(pid2EntityID, "process", nil, nil, []string{"env:staging", "team:backend"}, nil)
	fakeTagger.SetTags(pid3EntityID, "process", nil, nil, []string{"env:dev"}, nil)

	d := mockDirectSender(t, nil)
	d.maxConnsPerMessage = 2
	d.tagger = fakeTagger
	conns := &network.Connections{BufferedData: network.BufferedData{Conns: p}}
	payloads := slices.Collect(d.batches(conns, 1))
	assert.Len(t, payloads, 2)

	// Verify first chunk (connections 0 and 1)
	m, err := model.DecodeMessage(payloads[0])
	require.NoError(t, err)
	connections0, ok := m.Body.(*model.CollectorConnections)
	require.True(t, ok)

	assert.Len(t, connections0.Connections, 2)

	// Check tags for first connection (PID 1)
	conn0Tags := connections0.GetConnectionsTags(connections0.Connections[0].TagsIdx)
	expectedTags0 := []string{"env:prod", "service:web"}
	assert.ElementsMatch(t, expectedTags0, conn0Tags)

	// Check tags for second connection (PID 2)
	conn1Tags := connections0.GetConnectionsTags(connections0.Connections[1].TagsIdx)
	expectedTags1 := []string{"env:staging", "team:backend"}
	assert.ElementsMatch(t, expectedTags1, conn1Tags)

	// Verify second chunk (connections 2 and 3)
	m, err = model.DecodeMessage(payloads[1])
	require.NoError(t, err)
	connections1, ok := m.Body.(*model.CollectorConnections)
	require.True(t, ok)
	assert.Len(t, connections1.Connections, 2)

	// Check tags for third connection (PID 3)
	conn2Tags := connections1.GetConnectionsTags(connections1.Connections[0].TagsIdx)
	expectedTags2 := []string{"env:dev"}
	assert.ElementsMatch(t, expectedTags2, conn2Tags)

	// Check tags for fourth connection (PID 4, no tags configured)
	conn3Tags := connections1.GetConnectionsTags(connections1.Connections[1].TagsIdx)
	assert.Empty(t, conn3Tags, "Connection with no configured process tags should have no tags")
}

func TestNetworkConnectionBatchingWithResolvConf(t *testing.T) {
	stringInterner := utilintern.NewStringInterner()
	resolvConfData := stringInterner.GetString("nameserver 1.2.3.4")

	p := makeConnections(2)
	containerID := p[0].ContainerID.Source

	d := mockDirectSender(t, nil)
	d.maxConnsPerMessage = 10
	conns := &network.Connections{
		BufferedData: network.BufferedData{Conns: p},
		ResolvConfs: map[network.ContainerID]network.ResolvConf{
			containerID: resolvConfData,
		},
	}
	payloads := slices.Collect(d.batches(conns, 1))
	require.Len(t, payloads, 1)

	m, err := model.DecodeMessage(payloads[0])
	require.NoError(t, err)
	cc, ok := m.Body.(*model.CollectorConnections)
	require.True(t, ok)

	require.Len(t, cc.Connections, 2)

	conn := cc.Connections[0]
	require.GreaterOrEqual(t, conn.ResolvConfIdx, int32(0), "connection should have a non-negative resolv.conf index")
	require.NotNil(t, cc.ResolvConfs, "batch should have resolv.conf list")
	require.Equal(t, "nameserver 1.2.3.4", cc.ResolvConfs[conn.ResolvConfIdx])

	connMissing := cc.Connections[1]
	require.Equal(t, int32(-1), connMissing.ResolvConfIdx, "connection without resolv.conf should have idx=-1")
}

// blockingConnectionSource holds a collection open until it is released, and
// records the moment that collection returns.
type blockingConnectionSource struct {
	entered chan struct{}
	release chan struct{}
	order   chan string
}

func (f *blockingConnectionSource) RegisterClient(_ string) error { return nil }
func (f *blockingConnectionSource) GetActiveConnections(_ string) (*network.Connections, func(), error) {
	close(f.entered)
	<-f.release
	f.order <- "collection returned"
	return nil, nil, errors.New("collection released")
}
func (f *blockingConnectionSource) GetProcessCacheTags() map[uint32][]string { return nil }

// collectOnlySender builds the smallest sender the collection loop needs. New
// is unusable here: it sleeps for over a second retrying the network ID, which
// is far too slow to pay once per iteration.
func collectOnlySender(t *testing.T, tracer ConnectionsSource) *directSender {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	return &directSender{
		log:          logmock.New(t),
		ctx:          ctx,
		cancelFunc:   cancel,
		tracer:       tracer,
		resultsQueue: api.NewWeightedQueue(1, 1024),
	}
}

func TestStopWaitsForInFlightCollection(t *testing.T) {
	// Waiting is only observable as an ordering, never as elapsed time: a Stop
	// that waits records the collection first whatever the scheduler does, so
	// this cannot flake, while a Stop that returns early only sometimes loses
	// the race. Repeat until losing it every single time is not credible.
	for i := 0; i < 100; i++ {
		source := &blockingConnectionSource{
			entered: make(chan struct{}),
			release: make(chan struct{}),
			order:   make(chan string, 2),
		}
		d := collectOnlySender(t, source)

		// Drive the collection loop by hand instead of waiting on the real ticker.
		tick := make(chan time.Time)
		d.collectWG.Add(1)
		go d.collectLoop(tick)

		tick <- time.Now()
		<-source.entered

		stopping := make(chan struct{})
		go func() {
			close(stopping)
			d.Stop()
			source.order <- "Stop returned"
		}()

		// Let Stop get going before releasing the collection, otherwise the
		// collection finishes first by default and the race is never run.
		<-stopping
		close(source.release)

		require.Equal(t, "collection returned", <-source.order,
			"Stop returned while a collection was still in flight")
		require.Equal(t, "Stop returned", <-source.order)
	}
}

// countingConnectionSource records how many collections were started.
type countingConnectionSource struct {
	calls atomic.Int32
}

func (f *countingConnectionSource) RegisterClient(_ string) error { return nil }
func (f *countingConnectionSource) GetActiveConnections(_ string) (*network.Connections, func(), error) {
	f.calls.Add(1)
	return nil, nil, errors.New("no connections")
}
func (f *countingConnectionSource) GetProcessCacheTags() map[uint32][]string { return nil }

func TestCollectLoopIgnoresPendingTickAfterCancel(t *testing.T) {
	source := &countingConnectionSource{}
	d := collectOnlySender(t, source)
	d.cancelFunc()

	// A pending tick and a cancelled context are both ready, and select picks
	// a ready case at random, so repeat often enough that a loop missing the
	// cancellation check would collect at least once.
	for i := 0; i < 100; i++ {
		tick := make(chan time.Time, 1)
		tick <- time.Now()
		d.collectWG.Add(1)
		d.collectLoop(tick)
	}

	require.Zero(t, source.calls.Load(), "collectLoop collected after the context was cancelled")
}

func TestNetworkConnectionNetNSReattributed(t *testing.T) {
	// two sockets owned by the same proxy process: one in its own container, one that the
	// tracer attributed to the pod owning the socket's network namespace. The reattributed one
	// sorts first (lower Dest), so the PID's container comes from it unless encoding corrects it.
	p := makeConnections(2)
	p[1].Pid = p[0].Pid
	p[0].SPort++
	proxyCID := p[1].ContainerID.Source
	p[0].ContainerID.Source = intern.GetByString("app-container")
	p[0].NetNSOriginalContainerID = proxyCID

	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.Process, strconv.Itoa(int(p[0].Pid))), "process", nil, nil, []string{"service:ztunnel"}, nil)

	d := mockDirectSender(t, nil)
	d.maxConnsPerMessage = 10
	d.tagger = fakeTagger
	payloads := slices.Collect(d.batches(&network.Connections{BufferedData: network.BufferedData{Conns: p}}, 1))
	require.Len(t, payloads, 1)
	m, err := model.DecodeMessage(payloads[0])
	require.NoError(t, err)
	cc, ok := m.Body.(*model.CollectorConnections)
	require.True(t, ok)

	assert.Equal(t, proxyCID.Get().(string), cc.ContainerForPid[int32(p[0].Pid)], "the PID must keep mapping to the process's own container")
	require.Len(t, cc.Connections, 2)
	for _, c := range cc.Connections {
		tags := cc.GetConnectionsTags(c.TagsIdx)
		if c.Laddr.ContainerId == "app-container" {
			assert.NotContains(t, tags, "service:ztunnel", "the proxy's process tags must not move onto the pod")
			assert.Equal(t, proxyCID.Get().(string), c.NetnsOriginalContainerId, "the payload must mark the reattribution")
		} else {
			assert.Contains(t, tags, "service:ztunnel")
			assert.Empty(t, c.NetnsOriginalContainerId)
		}
	}
}

func TestAddConnectionListenersSkipsNetNSReattributed(t *testing.T) {
	// the proxy's inbound socket on the pod's address, attributed to the pod
	proxied := makeConnection(7)
	proxied.Type, proxied.IntraHost, proxied.SPort = network.TCP, true, 8080
	proxied.ContainerID.Source = intern.GetByString("app-container")
	proxied.NetNSOriginalContainerID = intern.GetByString("proxy-container")
	// a normal listener
	direct := makeConnection(8)
	direct.Type, direct.IntraHost, direct.SPort = network.TCP, true, 9090

	listeners := make(map[listenKey]int32)
	addConnectionListeners(listeners, []network.ConnectionStats{proxied, direct})

	assert.NotContains(t, listeners, listenKey{IP: proxied.Source.Addr, Port: 8080}, "the proxy's PID must not name the pod's listener")
	assert.Equal(t, int32(8), listeners[listenKey{IP: direct.Source.Addr, Port: 9090}])
}

func TestResolveDestinationContainerIDsReattributedTunnelLegs(t *testing.T) {
	podA, podB := intern.GetByString("pod-a"), intern.GetByString("pod-b")
	conn := func(src, dst string, sport, dport uint16, netns uint32, dir network.ConnectionDirection, cid *intern.Value) network.ConnectionStats {
		c := network.ConnectionStats{ConnectionTuple: network.ConnectionTuple{
			Source: util.AddressFromString(src), SPort: sport, Dest: util.AddressFromString(dst), DPort: dport,
			NetNS: netns, Type: network.TCP, Direction: dir,
		}, IntraHost: true}
		c.ContainerID.Source = cid
		c.NetNSOriginalContainerID = intern.GetByString("ztunnel")
		return c
	}
	// a proxy's tunnel between pods on the same node: its socket in pod A's namespace and the one it
	// accepted in pod B's, each attributed to its pod
	conns := []network.ConnectionStats{
		conn("10.0.0.1", "10.0.0.2", 40000, 15008, 1, network.OUTGOING, podA),
		conn("10.0.0.2", "10.0.0.1", 15008, 40000, 2, network.INCOMING, podB),
	}

	r := &containerResolver{addrToContainerID: make(map[containerAddr]containerID)}
	r.resolveDestinationContainerIDs(&network.Connections{BufferedData: network.BufferedData{Conns: conns}})

	require.NotNil(t, conns[0].ContainerID.Dest)
	assert.Equal(t, "pod-b", conns[0].ContainerID.Dest.Get().(string))
	require.NotNil(t, conns[1].ContainerID.Dest)
	assert.Equal(t, "pod-a", conns[1].ContainerID.Dest.Get().(string))
}

// TestContainerResolverTaggingWindowFallbacks verifies that a container
// qualifies for the tagDuration window with a start time or only a creation
// time, and does not with neither.
func TestContainerResolverTaggingWindowFallbacks(t *testing.T) {
	// Push the agent start time outside the tag window so only the
	// containers' own timestamps can qualify them.
	pkgconfigsetup.StartTime = time.Now().Add(-2 * time.Hour)
	t.Cleanup(func() { pkgconfigsetup.StartTime = time.Now() })

	r := newContainerResolver(nil, time.Hour)

	recentlyStarted := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "recent"},
		State:    workloadmeta.ContainerState{StartedAt: time.Now().Add(-time.Minute)},
	}
	creationOnly := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "creation-only"},
		State:    workloadmeta.ContainerState{CreatedAt: time.Now().Add(-time.Minute)},
	}
	unknownStart := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "unknown"},
		State:    workloadmeta.ContainerState{},
	}

	r.process(workloadmeta.EventBundle{
		Ch: make(chan struct{}),
		Events: []workloadmeta.Event{
			{Type: workloadmeta.EventTypeSet, Entity: recentlyStarted},
			{Type: workloadmeta.EventTypeSet, Entity: creationOnly},
			{Type: workloadmeta.EventTypeSet, Entity: unknownStart},
		},
	})

	assert.True(t, r.shouldTagContainer(intern.GetByString("recent")))
	assert.True(t, r.shouldTagContainer(intern.GetByString("creation-only")),
		"a container with only a creation time qualifies through the fallback")
	assert.False(t, r.shouldTagContainer(intern.GetByString("unknown")),
		"a container with neither timestamp must not enter the tag window")
}

// keyPerDestCollector keys every connection by its own destination, so a decoded
// connection carrying another destination's key is a pairing bug.
type keyPerDestCollector struct{}

func (keyPerDestCollector) ScheduleNetflowPathTests(iter.Seq[npmodel.NetworkPathConnection]) {}

func (keyPerDestCollector) NetworkPathFor(_ string, conn npmodel.NetworkPathConnection) (model.NetworkPath, bool) {
	return model.NetworkPath{TestEligible: true, CorrelationKey: "key-" + conn.Dest.Addr().String()}, true
}

func TestNetworkPathMetadataSurvivesChunking(t *testing.T) {
	const count = 5

	d := mockDirectSender(t, nil)
	d.maxConnsPerMessage = 2
	d.npCollector = keyPerDestCollector{}

	conns := &network.Connections{BufferedData: network.BufferedData{Conns: makeConnections(count)}}
	slices.Reverse(conns.Conns)

	seen := 0
	for _, payload := range slices.Collect(d.batches(conns, 1)) {
		m, err := model.DecodeMessage(payload)
		require.NoError(t, err)
		c, ok := m.Body.(*model.CollectorConnections)
		require.True(t, ok)
		for _, conn := range c.Connections {
			require.NotNilf(t, conn.NetworkPath, "connection to %s lost its metadata", conn.Raddr.Ip)
			assert.Equalf(t, "key-"+conn.Raddr.Ip, conn.NetworkPath.CorrelationKey,
				"connection to %s carries another flow's key", conn.Raddr.Ip)
			seen++
		}
	}
	assert.Equal(t, count, seen)
}

// decliningCollector marks only connections to an even third octet as eligible, so
// the payload has to keep the two states apart.
type decliningCollector struct{}

func (decliningCollector) ScheduleNetflowPathTests(iter.Seq[npmodel.NetworkPathConnection]) {}

func (decliningCollector) NetworkPathFor(_ string, conn npmodel.NetworkPathConnection) (model.NetworkPath, bool) {
	if conn.Dest.Addr().As4()[2]%2 != 0 {
		return model.NetworkPath{}, true
	}
	return model.NetworkPath{TestEligible: true, CorrelationKey: "key-" + conn.Dest.Addr().String()}, true
}

func TestNetworkPathDeclinedConnectionsAreMarkedIneligible(t *testing.T) {
	d := mockDirectSender(t, nil)
	d.maxConnsPerMessage = 2
	d.npCollector = decliningCollector{}

	conns := &network.Connections{BufferedData: network.BufferedData{Conns: makeConnections(5)}}
	slices.Reverse(conns.Conns)

	eligible, declined := 0, 0
	for _, payload := range slices.Collect(d.batches(conns, 1)) {
		m, err := model.DecodeMessage(payload)
		require.NoError(t, err)
		c, ok := m.Body.(*model.CollectorConnections)
		require.True(t, ok)
		for _, conn := range c.Connections {
			require.NotNilf(t, conn.NetworkPath, "connection to %s lost its metadata", conn.Raddr.Ip)
			if conn.NetworkPath.TestEligible {
				assert.Equal(t, "key-"+conn.Raddr.Ip, conn.NetworkPath.CorrelationKey)
				eligible++
				continue
			}
			assert.Emptyf(t, conn.NetworkPath.CorrelationKey, "declined connection to %s carries a key", conn.Raddr.Ip)
			declined++
		}
	}
	assert.Equal(t, 2, eligible)
	assert.Equal(t, 3, declined)
}

func TestNetworkPathAbsentWhenNotScheduled(t *testing.T) {
	d := mockDirectSender(t, nil)
	d.maxConnsPerMessage = 10
	conns := &network.Connections{BufferedData: network.BufferedData{Conns: makeConnections(2)}}

	for _, payload := range slices.Collect(d.batches(conns, 1)) {
		m, err := model.DecodeMessage(payload)
		require.NoError(t, err)
		c, ok := m.Body.(*model.CollectorConnections)
		require.True(t, ok)
		for _, conn := range c.Connections {
			assert.Nil(t, conn.NetworkPath)
		}
	}
}

// sourceKeyedCollector keys every connection by the source it was scheduled with,
// so a decoded key shows which identity encode derived the tests from.
type sourceKeyedCollector struct{}

func (sourceKeyedCollector) ScheduleNetflowPathTests(iter.Seq[npmodel.NetworkPathConnection]) {}

func (sourceKeyedCollector) NetworkPathFor(source string, _ npmodel.NetworkPathConnection) (model.NetworkPath, bool) {
	return model.NetworkPath{TestEligible: true, CorrelationKey: source}, true
}

func TestEncodeKeysConnectionsByTheTaskARNOnECSFargate(t *testing.T) {
	env.SetFeatures(t, env.ECSFargate)
	tg := taggerfxmock.SetupFakeTagger(t)
	tg.SetGlobalTags(nil, []string{testTaskARNTag}, nil, nil)

	d := mockDirectSender(t, nil)
	d.maxConnsPerMessage = 10
	d.hostname = ""
	d.tagger = tg
	d.npCollector = sourceKeyedCollector{}

	conns := &network.Connections{BufferedData: network.BufferedData{Conns: makeConnections(2)}}

	seen := 0
	for _, payload := range slices.Collect(d.batches(conns, 1)) {
		m, err := model.DecodeMessage(payload)
		require.NoError(t, err)
		c, ok := m.Body.(*model.CollectorConnections)
		require.True(t, ok)
		for _, conn := range c.Connections {
			require.NotNil(t, conn.NetworkPath)
			assert.Equal(t, "fargate_task:"+testTaskARN, conn.NetworkPath.CorrelationKey)
			seen++
		}
	}
	assert.Equal(t, 2, seen)
}

func TestNetworkPathSource(t *testing.T) {
	tests := []struct {
		name     string
		features []env.Feature
		hostname string
		taskTags []string
		want     string
	}{
		{name: "hostname wins", hostname: "host-1", features: []env.Feature{env.ECSFargate}, taskTags: []string{testTaskARNTag}, want: "host-1"},
		{name: "ECS Fargate uses the task ARN", features: []env.Feature{env.ECSFargate}, taskTags: []string{"cluster_name:c", testTaskARNTag}, want: "fargate_task:" + testTaskARN},
		{name: "ECS Fargate without the task ARN yet", features: []env.Feature{env.ECSFargate}, taskTags: []string{"cluster_name:c"}, want: ""},
		{name: "EKS Fargate is out of scope", features: []env.Feature{env.EKSFargate}, taskTags: []string{testTaskARNTag}, want: ""},
		{name: "no orchestrator and no hostname", want: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env.SetFeatures(t, tc.features...)

			tg := taggerfxmock.SetupFakeTagger(t)
			tg.SetGlobalTags(nil, tc.taskTags, nil, nil)

			d := &directSender{log: logmock.New(t), tagger: tg, hostname: tc.hostname}
			assert.Equal(t, tc.want, d.networkPathSource())
		})
	}
}
