// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package client_test

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/benbjohnson/clock"
	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/client"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/config"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/internal/fakeserver"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/report"
)

func testProfile() config.ProfileDefinition {
	return config.ProfileDefinition{
		Name: "test",
		Metrics: []config.MetricConfig{
			{
				Path:   "/openconfig/interfaces/interface/state/counters/in-octets",
				Metric: "snmp.ifHCInOctets",
				Type:   config.MetricTypeMonotonicCount,
				Tags: map[string]string{
					"interface": "name",
				},
			},
			{
				Path:   "/openconfig/interfaces/interface/state/counters/out-octets",
				Metric: "snmp.ifHCOutOctets",
				Type:   config.MetricTypeMonotonicCount,
				Tags: map[string]string{
					"interface": "name",
				},
			},
		},
	}
}

func startServer(t *testing.T) *fakeserver.Server {
	server, err := fakeserver.New()
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, server.Close())
	})
	return server
}

func newTestClient(t *testing.T, server *fakeserver.Server, opts ...client.Option) *client.Client {
	t.Helper()

	host, port, err := hostPort(server.Addr())
	require.NoError(t, err)

	cfg := client.Config{
		Address:  host,
		Port:     port,
		Username: "user",
		Password: "pass",
		Profile:  testProfile(),
		Encoding: config.DefaultEncoding,
	}
	opts = append([]client.Option{client.WithReconnectDelays(50*time.Millisecond, 200*time.Millisecond)}, opts...)

	c, err := client.New(cfg, opts...)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, c.Close())
	})
	return c
}

func startClient(t *testing.T, c *client.Client) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, c.Start(ctx))
	t.Cleanup(cancel)
	return ctx
}

func waitSubscribeEvent(t *testing.T, server *fakeserver.Server) fakeserver.SubscribeEvent {
	t.Helper()
	select {
	case event := <-server.SubscribeRequests():
		return event
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for subscribe event")
		return fakeserver.SubscribeEvent{}
	}
}

func TestSubscribeSyncUpdateAndCacheRead(t *testing.T) {
	server := startServer(t)
	server.SetExpectedCredentials("user", "pass")

	c := newTestClient(t, server)
	startClient(t, c)

	event := waitSubscribeEvent(t, server)
	require.Equal(t, "user", event.Username)
	require.Equal(t, "pass", event.Password)
	require.NotNil(t, event.Request.GetSubscribe())
	require.Equal(t, gnmipb.Encoding_JSON_IETF, event.Request.GetSubscribe().GetEncoding())
	require.Len(t, event.Request.GetSubscribe().GetSubscription(), 2+len(client.MetadataSubscriptionPaths(config.DefaultOpenConfigMetadata())))

	update := fakeserver.InterfaceInOctetsUpdate("eth0", 42)
	require.NoError(t, server.SendUpdate(event.StreamID, update))

	require.Eventually(t, func() bool {
		return c.Synchronized()
	}, 2*time.Second, 10*time.Millisecond)

	require.Eventually(t, func() bool {
		entry, ok := c.Get("/openconfig/interfaces/interface/state/counters/in-octets", map[string]string{"name": "eth0"})
		if !ok {
			return false
		}
		return entry.Value == uint64(42) && entry.Keys["name"] == "eth0"
	}, 2*time.Second, 10*time.Millisecond)
}

// Targets may reject SAMPLE subscriptions with a zero sample_interval
// ("sample interval 0 is not supported"), so every subscription must carry
// an explicit, non-zero interval.
func TestSubscribeRequestsSampleInterval(t *testing.T) {
	tests := []struct {
		name       string
		configured time.Duration
		expected   time.Duration
	}{
		{name: "unset uses default", configured: 0, expected: client.DefaultSampleInterval},
		{name: "configured value", configured: 30 * time.Second, expected: 30 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := startServer(t)
			host, port, err := hostPort(server.Addr())
			require.NoError(t, err)

			c, err := client.New(client.Config{
				Address:        host,
				Port:           port,
				Username:       "user",
				Password:       "pass",
				Profile:        testProfile(),
				SampleInterval: tt.configured,
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, c.Close()) })
			startClient(t, c)

			subscriptions := waitSubscribeEvent(t, server).Request.GetSubscribe().GetSubscription()
			require.NotEmpty(t, subscriptions)
			for _, sub := range subscriptions {
				require.Equal(t, gnmipb.SubscriptionMode_SAMPLE, sub.GetMode())
				require.Equal(t, uint64(tt.expected.Nanoseconds()), sub.GetSampleInterval())
			}
		})
	}
}

func TestNewRejectsNegativeSampleInterval(t *testing.T) {
	_, err := client.New(client.Config{
		Address:        "127.0.0.1",
		Port:           57400,
		Username:       "user",
		Password:       "pass",
		Profile:        testProfile(),
		SampleInterval: -time.Second,
	})
	require.ErrorContains(t, err, "invalid sample interval")
}

// The device timestamp is kept as reported, while ReceivedAt follows the agent
// clock, so a device with a wrong clock does not make fresh samples look stale.
func TestCacheEntryRecordsReceiveTime(t *testing.T) {
	server := startServer(t)
	c := newTestClient(t, server)
	startClient(t, c)
	event := waitSubscribeEvent(t, server)

	deviceTime := time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)
	before := time.Now()
	require.NoError(t, server.SendReplace(event.StreamID, &gnmipb.Notification{
		Timestamp: deviceTime.UnixNano(),
		Update:    []*gnmipb.Update{fakeserver.InterfaceInOctetsUpdate("eth0", 7)},
	}))

	var entry client.CacheEntry
	require.Eventually(t, func() bool {
		var ok bool
		entry, ok = c.Get("/openconfig/interfaces/interface/state/counters/in-octets", map[string]string{"name": "eth0"})
		return ok && entry.Value == uint64(7)
	}, 2*time.Second, 10*time.Millisecond)

	require.True(t, entry.Timestamp.Equal(deviceTime), "device timestamp is kept as reported")
	require.False(t, entry.ReceivedAt.Before(before), "ReceivedAt uses the agent clock")
	require.False(t, entry.ReceivedAt.After(time.Now()))
}

// Leaves flattened from a JSON container value (as sent by SR Linux with
// JSON_IETF) also carry the agent receive time.
func TestJSONContainerLeavesRecordReceiveTime(t *testing.T) {
	server := startServer(t)
	c := newTestClient(t, server)
	startClient(t, c)
	event := waitSubscribeEvent(t, server)

	before := time.Now()
	require.NoError(t, server.SendReplace(event.StreamID, &gnmipb.Notification{
		Timestamp: time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC).UnixNano(),
		Update: []*gnmipb.Update{{
			Path: &gnmipb.Path{Elem: []*gnmipb.PathElem{
				{Name: "interfaces"},
				{Name: "interface", Key: map[string]string{"name": "eth0"}},
				{Name: "state"},
				{Name: "counters"},
			}},
			Val: &gnmipb.TypedValue{Value: &gnmipb.TypedValue_JsonIetfVal{JsonIetfVal: []byte(`{"in-octets":"5"}`)}},
		}},
	}))

	var leaf client.CacheEntry
	require.Eventually(t, func() bool {
		for _, cached := range c.Snapshot() {
			if strings.HasSuffix(cached.Key.Path, "/counters/in-octets") {
				leaf = cached.Entry
				return true
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond)

	require.False(t, leaf.ReceivedAt.Before(before), "flattened leaf uses the agent receive time")
	require.False(t, leaf.ReceivedAt.After(time.Now()))
}

func TestExplicitJSONEncoding(t *testing.T) {
	server := startServer(t)
	host, port, err := hostPort(server.Addr())
	require.NoError(t, err)

	encoding, err := config.ParseEncoding("json")
	require.NoError(t, err)
	c, err := client.New(client.Config{
		Address:  host,
		Port:     port,
		Username: "user",
		Password: "pass",
		Profile:  testProfile(),
		Encoding: encoding,
	}, client.WithReconnectDelays(50*time.Millisecond, 200*time.Millisecond))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })

	startClient(t, c)
	event := waitSubscribeEvent(t, server)
	require.Equal(t, gnmipb.Encoding_JSON, event.Request.GetSubscribe().GetEncoding())
}

func TestStreamStateRequiresSync(t *testing.T) {
	server := startServer(t)
	server.SetDelaySync(true)

	c := newTestClient(t, server)
	startClient(t, c)

	event := waitSubscribeEvent(t, server)
	assert.Equal(t, client.StreamStateNotReady, c.StreamState())

	require.NoError(t, server.SendSyncResponse(event.StreamID))
	require.Eventually(t, func() bool {
		return c.StreamState() == client.StreamStateConnected
	}, time.Second, time.Millisecond)

	require.NoError(t, server.CloseStream(event.StreamID))
	require.Eventually(t, func() bool {
		return c.StreamState() == client.StreamStateReconnecting
	}, time.Second, time.Millisecond)
}

func TestReconnectAfterStreamClose(t *testing.T) {
	server := startServer(t)
	server.SetExpectedCredentials("user", "pass")

	c := newTestClient(t, server)
	startClient(t, c)

	first := waitSubscribeEvent(t, server)
	require.NoError(t, server.SendUpdate(first.StreamID, fakeserver.InterfaceInOctetsUpdate("eth0", 1)))

	require.Eventually(t, func() bool {
		_, ok := c.Get("/openconfig/interfaces/interface/state/counters/in-octets", map[string]string{"name": "eth0"})
		return ok
	}, 2*time.Second, 10*time.Millisecond)

	require.NoError(t, server.CloseStream(first.StreamID))

	second := waitSubscribeEvent(t, server)
	require.NotEqual(t, first.StreamID, second.StreamID)

	require.NoError(t, server.SendUpdate(second.StreamID, fakeserver.InterfaceInOctetsUpdate("eth0", 99)))

	require.Eventually(t, func() bool {
		entry, ok := c.Get("/openconfig/interfaces/interface/state/counters/in-octets", map[string]string{"name": "eth0"})
		return ok && entry.Value == uint64(99)
	}, 2*time.Second, 10*time.Millisecond)
}

func TestCancelCleansUp(t *testing.T) {
	server := startServer(t)
	server.SetExpectedCredentials("user", "pass")

	host, port, err := hostPort(server.Addr())
	require.NoError(t, err)

	c, err := client.New(client.Config{
		Address:  host,
		Port:     port,
		Username: "user",
		Password: "pass",
		Profile:  testProfile(),
		Encoding: config.DefaultEncoding,
	}, client.WithReconnectDelays(50*time.Millisecond, 200*time.Millisecond))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, c.Start(ctx))
	waitSubscribeEvent(t, server)

	require.Eventually(t, func() bool {
		return server.ConnectionCount() >= 1
	}, 2*time.Second, 10*time.Millisecond)

	cancel()
	require.NoError(t, c.Close())

	require.Eventually(t, func() bool {
		return server.ActiveStreamCount() == 0
	}, 2*time.Second, 10*time.Millisecond)
}

func TestDeleteRemovesCacheEntry(t *testing.T) {
	server := startServer(t)
	c := newTestClient(t, server)
	startClient(t, c)

	event := waitSubscribeEvent(t, server)
	require.NoError(t, server.SendUpdate(event.StreamID, fakeserver.InterfaceInOctetsUpdate("eth1", 100)))

	require.Eventually(t, func() bool {
		_, ok := c.Get("/openconfig/interfaces/interface/state/counters/in-octets", map[string]string{"name": "eth1"})
		return ok
	}, 2*time.Second, 10*time.Millisecond)

	deletePath := &gnmipb.Path{
		Elem: []*gnmipb.PathElem{
			{Name: "openconfig"},
			{Name: "interfaces"},
			{Name: "interface", Key: map[string]string{"name": "eth1"}},
			{Name: "state"},
			{Name: "counters"},
			{Name: "in-octets"},
		},
	}
	require.NoError(t, server.SendDelete(event.StreamID, deletePath))

	require.Eventually(t, func() bool {
		_, ok := c.Get("/openconfig/interfaces/interface/state/counters/in-octets", map[string]string{"name": "eth1"})
		return !ok
	}, 2*time.Second, 10*time.Millisecond)
}

func TestDeleteRemovesKeyedSubtree(t *testing.T) {
	server := startServer(t)
	c := newTestClient(t, server)
	startClient(t, c)

	event := waitSubscribeEvent(t, server)
	require.NoError(t, server.SendUpdate(event.StreamID, fakeserver.InterfaceInOctetsUpdate("eth1", 100)))
	require.Eventually(t, func() bool {
		_, ok := c.Get("/openconfig/interfaces/interface/state/counters/in-octets", map[string]string{"name": "eth1"})
		return ok
	}, 2*time.Second, 10*time.Millisecond)

	require.NoError(t, server.SendDelete(event.StreamID, &gnmipb.Path{
		Elem: []*gnmipb.PathElem{
			{Name: "openconfig"},
			{Name: "interfaces"},
			{Name: "interface", Key: map[string]string{"name": "eth1"}},
		},
	}))
	require.Eventually(t, func() bool {
		_, ok := c.Get("/openconfig/interfaces/interface/state/counters/in-octets", map[string]string{"name": "eth1"})
		return !ok
	}, 2*time.Second, 10*time.Millisecond)
}

func TestNotificationPrefix(t *testing.T) {
	server := startServer(t)
	c := newTestClient(t, server)
	startClient(t, c)

	event := waitSubscribeEvent(t, server)
	require.NoError(t, server.SendReplace(event.StreamID, &gnmipb.Notification{
		Timestamp: time.Now().UnixNano(),
		Prefix: &gnmipb.Path{Elem: []*gnmipb.PathElem{
			{Name: "interfaces"},
			{Name: "interface", Key: map[string]string{"name": "eth1"}},
		}},
		Update: []*gnmipb.Update{{
			Path: &gnmipb.Path{Elem: []*gnmipb.PathElem{
				{Name: "state"},
				{Name: "counters"},
				{Name: "in-octets"},
			}},
			Val: fakeserver.ScalarUint64(100),
		}},
	}))

	require.Eventually(t, func() bool {
		entry, ok := c.Get("/interfaces/interface/state/counters/in-octets", map[string]string{"name": "eth1"})
		return ok && entry.Value == uint64(100)
	}, 2*time.Second, 10*time.Millisecond)
}

func TestReconnectReplacesInitialSnapshot(t *testing.T) {
	server := startServer(t)
	c := newTestClient(t, server)
	startClient(t, c)

	first := waitSubscribeEvent(t, server)
	require.NoError(t, server.SendUpdate(first.StreamID, fakeserver.InterfaceInOctetsUpdate("eth1", 100)))
	require.Eventually(t, func() bool {
		_, ok := c.Get("/openconfig/interfaces/interface/state/counters/in-octets", map[string]string{"name": "eth1"})
		return ok
	}, 2*time.Second, 10*time.Millisecond)

	require.NoError(t, server.CloseStream(first.StreamID))
	waitSubscribeEvent(t, server)
	require.Eventually(t, func() bool {
		_, ok := c.Get("/openconfig/interfaces/interface/state/counters/in-octets", map[string]string{"name": "eth1"})
		return !ok
	}, 2*time.Second, 10*time.Millisecond)
}

func TestReplaceUpdatesCache(t *testing.T) {
	server := startServer(t)
	c := newTestClient(t, server)
	startClient(t, c)

	event := waitSubscribeEvent(t, server)
	replace := &gnmipb.Notification{
		Timestamp: time.Now().UnixNano(),
		Update: []*gnmipb.Update{
			fakeserver.InterfaceInOctetsUpdate("eth2", 10),
			fakeserver.InterfaceOutOctetsUpdate("eth2", 20),
		},
	}
	require.NoError(t, server.SendReplace(event.StreamID, replace))

	require.Eventually(t, func() bool {
		inEntry, inOK := c.Get("/openconfig/interfaces/interface/state/counters/in-octets", map[string]string{"name": "eth2"})
		outEntry, outOK := c.Get("/openconfig/interfaces/interface/state/counters/out-octets", map[string]string{"name": "eth2"})
		return inOK && outOK && inEntry.Value == uint64(10) && outEntry.Value == uint64(20)
	}, 2*time.Second, 10*time.Millisecond)
}

func TestNoTightReconnectLoopOnFailure(t *testing.T) {
	server := startServer(t)
	server.SetExpectedCredentials("user", "pass")
	server.SetRejectCredentials(true)

	clk := clock.NewMock()
	c := newTestClient(t, server,
		client.WithReconnectDelays(100*time.Millisecond, 500*time.Millisecond),
		client.WithClock(clk),
	)
	startClient(t, c)

	require.Eventually(t, func() bool {
		return c.ReconnectAttempts() == 1
	}, time.Second, time.Millisecond)
	advanceClockUntil(t, clk, func() bool { return c.ReconnectAttempts() >= 2 })
	advanceClockUntil(t, clk, func() bool { return c.ReconnectAttempts() >= 3 })

	require.Eventually(t, func() bool {
		status := c.ConnectionStatus()
		return status.LastError != "" && !status.LastErrorAt.IsZero() && !status.NextReconnectAt.IsZero()
	}, 2*time.Second, 10*time.Millisecond)
}

func TestReconnectBackoffResetsAfterSuccessfulStream(t *testing.T) {
	server := startServer(t)
	server.SetExpectedCredentials("user", "pass")
	server.SetRejectCredentials(true)

	clk := clock.NewMock()
	c := newTestClient(t, server, client.WithClock(clk))
	startClient(t, c)
	require.Eventually(t, func() bool {
		return c.ReconnectAttempts() == 1
	}, time.Second, time.Millisecond)

	server.SetRejectCredentials(false)
	advanceClockUntil(t, clk, func() bool { return server.SubscriptionCount() > 0 })
	event := waitSubscribeEvent(t, server)
	require.Eventually(t, func() bool {
		return c.ReconnectAttempts() == 0
	}, time.Second, time.Millisecond)

	require.NoError(t, server.CloseStream(event.StreamID))
	require.Eventually(t, func() bool {
		return c.ReconnectAttempts() == 1
	}, time.Second, time.Millisecond)
}

func TestClientCannotRestartAfterClose(t *testing.T) {
	server := startServer(t)
	c := newTestClient(t, server)
	startClient(t, c)
	waitSubscribeEvent(t, server)
	require.NoError(t, c.Close())
	require.Error(t, c.Start(context.Background()))
}

func TestConcurrentClose(t *testing.T) {
	server := startServer(t)
	c := newTestClient(t, server)
	startClient(t, c)
	waitSubscribeEvent(t, server)

	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { errs <- c.Close() })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

func advanceClockUntil(t *testing.T, clk *clock.Mock, condition func() bool) {
	t.Helper()
	require.Eventually(t, func() bool {
		clk.Add(time.Second)
		return condition()
	}, time.Second, time.Millisecond)
}

func hostPort(addr string) (string, int, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", 0, err
	}
	return host, port, nil
}

func TestReportMatchesGetAfterEquivalentOpenConfigUpdates(t *testing.T) {
	qualified := "openconfig:/openconfig-interfaces:interfaces/interface/state/counters/in-octets"
	unqualified := "openconfig:/interfaces/interface/state/counters/in-octets"
	for _, selector := range []string{qualified, unqualified} {
		for _, lastPath := range []string{qualified, unqualified} {
			t.Run(selector+"/last="+lastPath, func(t *testing.T) {
				server := startServer(t)
				c := newTestClient(t, server)
				startClient(t, c)
				event := waitSubscribeEvent(t, server)
				send := func(path string, value int64) {
					wire, err := config.CompilePath(path, map[string]string{"interface": "name"})
					require.NoError(t, err)
					wire.Elem[1].Key["name"] = "eth0"
					require.NoError(t, server.SendUpdate(event.StreamID, &gnmipb.Update{
						Path: wire, Val: &gnmipb.TypedValue{Value: &gnmipb.TypedValue_IntVal{IntVal: value}},
					}))
				}
				send(strings.Replace(qualified, "openconfig:", "native:", 1), 99)
				send(strings.Replace(unqualified, "openconfig:", "native:", 1), 98)
				firstPath := qualified
				if lastPath == qualified {
					firstPath = unqualified
				}
				send(firstPath, 1)
				send(lastPath, 2)
				// Observing the final value synchronizes with all earlier messages on
				// this stream; no fixed sleep or virtual-time socket wait is needed.
				require.Eventually(t, func() bool {
					entry, ok := c.Get(selector, map[string]string{"name": "eth0"})
					return ok && entry.Value == int64(2)
				}, 2*time.Second, time.Millisecond)
				entry, ok := c.Get(selector, map[string]string{"name": "eth0"})
				require.True(t, ok)
				snapshot := c.Snapshot()
				require.Len(t, snapshot, 3, "equivalent OpenConfig updates replace one sample; native names stay distinct")
				capture := report.NewCaptureSender()
				cfg := &config.CheckConfig{Profile: config.ProfileDefinition{Metrics: []config.MetricConfig{{
					Path: selector, Metric: "snmp.counter", Type: config.MetricTypeGauge,
				}}}}
				require.NoError(t, report.ReportMetrics(capture, cfg, snapshot, nil))
				require.Len(t, capture.Metrics(), 1, "alias traversal must not duplicate a sample or borrow native data")
				require.Equal(t, float64(entry.Value.(int64)), capture.Metrics()[0].Value)
			})
		}
	}
}

// Exercise admission and reporting together: a selector accepted from disk must
// retain its origin and ordered literal predicates through the real stream cache.
func TestLoadedProfileSelectorsReachReporting(t *testing.T) {
	for _, tt := range []struct {
		name     string
		selector string
		matching string
		wrongKey string
		foreign  string
	}{
		{
			name:     "qualified OpenConfig selector with literal interface",
			selector: "openconfig:/openconfig-interfaces:interfaces/interface[name=eth0]/state/counters/in-octets",
			matching: "openconfig:/interfaces/interface[name=eth0]/state/counters/in-octets",
			wrongKey: "openconfig:/interfaces/interface[name=eth1]/state/counters/in-octets",
			foreign:  "native:/openconfig-interfaces:interfaces/interface[name=eth0]/state/counters/in-octets",
		},
		{
			name:     "native selector with repeated ordered key names",
			selector: "native:/root/item[name=outer]/child/item[name=inner]/state/value",
			matching: "native:/root/item[name=outer]/child/item[name=inner]/state/value",
			wrongKey: "native:/root/item[name=other]/child/item[name=inner]/state/value",
			foreign:  "foreign:/root/item[name=outer]/child/item[name=inner]/state/value",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			profilePath := filepath.Join(t.TempDir(), "admitted.yaml")
			require.NoError(t, os.WriteFile(profilePath, []byte(fmt.Sprintf(`metrics:
  - path: %q
    metric: snmp.admitted
    type: gauge
`, tt.selector)), 0o600))
			server := startServer(t)
			host, port, err := hostPort(server.Addr())
			require.NoError(t, err)
			cfg, err := config.NewCheckConfig([]byte(fmt.Sprintf(`address: %q
port: %d
username: user
password: pass
use_tls: false
profile: %q
`, host, port, profilePath)))
			require.NoError(t, err)
			require.Equal(t, tt.selector, cfg.Profile.Metrics[0].Path)
			encoding, err := config.ParseEncoding(cfg.Instance.Encoding)
			require.NoError(t, err)
			c, err := client.New(client.Config{
				Address: cfg.Instance.Address, Port: cfg.Instance.Port,
				Username: cfg.Instance.Username, Password: cfg.Instance.Password,
				Profile: cfg.Profile, Encoding: encoding,
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, c.Close()) })
			startClient(t, c)
			event := waitSubscribeEvent(t, server)
			for i, path := range []string{tt.wrongKey, tt.foreign, tt.matching} {
				wire, err := config.CompilePath(path, nil)
				require.NoError(t, err)
				require.NoError(t, server.SendUpdate(event.StreamID, &gnmipb.Update{
					Path: wire, Val: &gnmipb.TypedValue{Value: &gnmipb.TypedValue_IntVal{IntVal: int64(i + 1)}},
				}))
			}
			// The final sample synchronizes with the preceding negative controls.
			require.Eventually(t, func() bool {
				entry, ok := c.Get(tt.selector, nil)
				return ok && entry.Value == int64(3)
			}, 2*time.Second, time.Millisecond)
			snapshot := c.Snapshot()
			require.Len(t, snapshot, 3, "foreign origins and ordered keys must remain distinct")
			capture := report.NewCaptureSender()
			require.NoError(t, report.ReportMetrics(capture, cfg, snapshot, nil))
			require.Len(t, capture.Metrics(), 1, "only the admitted origin and literal predicates may match")
			require.Equal(t, "snmp.admitted", capture.Metrics()[0].Name)
			require.Equal(t, float64(3), capture.Metrics()[0].Value)
		})
	}
}

func TestRejectedQualifiedPathKeepsHealthyHostname(t *testing.T) {
	const rejected = "/openconfig-system:system/state/hostname"
	const accepted = "/openconfig/system/state/hostname"
	qualifiedWire, err := config.CompilePath(rejected, nil)
	require.NoError(t, err)
	acceptedWire, err := config.CompilePath(accepted, nil)
	require.NoError(t, err)
	require.False(t, proto.Equal(qualifiedWire, acceptedWire), "the two spellings must stay distinct on the wire")
	for _, inBand := range []bool{false, true} {
		t.Run("inband="+strconv.FormatBool(inBand), func(t *testing.T) {
			server := startServer(t)
			server.SetDelaySync(true)
			server.SetSubscribeErrorHandler(func(request *gnmipb.SubscribeRequest) error {
				for _, sub := range request.GetSubscribe().GetSubscription() {
					if len(sub.GetPath().GetElem()) > 0 && sub.GetPath().GetElem()[0].GetName() == "openconfig-system:system" {
						return status.Error(codes.NotFound, "qualified spelling unsupported")
					}
				}
				return nil
			}, inBand)
			host, port, err := hostPort(server.Addr())
			require.NoError(t, err)
			profile := config.ProfileDefinition{
				Metrics:  []config.MetricConfig{{Path: rejected}},
				Metadata: config.MetadataConfig{Device: config.DeviceMetadataConfig{Hostname: accepted}},
			}
			c, err := client.New(client.Config{Address: host, Port: port, Username: "user", Password: "pass", Profile: profile}, client.WithReconnectDelays(time.Hour, time.Hour))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, c.Close()) })
			startClient(t, c)
			initial := waitSubscribeEvent(t, server)
			subs := initial.Request.GetSubscribe().GetSubscription()
			require.Len(t, subs, 2)
			require.True(t, proto.Equal(qualifiedWire, subs[0].GetPath()))
			require.True(t, proto.Equal(acceptedWire, subs[1].GetPath()))
			// The qualified and legacy OpenConfig spellings compile to different wire
			// paths (see config.CompilePath); only the rejected one may be excluded.
			for i, wire := range []*gnmipb.Path{qualifiedWire, acceptedWire} {
				probe := waitSubscribeEvent(t, server)
				subs := probe.Request.GetSubscribe().GetSubscription()
				require.Len(t, subs, 1)
				require.True(t, proto.Equal(wire, subs[0].GetPath()))
				if i == 1 {
					require.NoError(t, server.SendUpdate(probe.StreamID, &gnmipb.Update{
						Path: acceptedWire, Val: &gnmipb.TypedValue{Value: &gnmipb.TypedValue_StringVal{StringVal: "diagnostic-only"}},
					}))
					require.NoError(t, server.SendSyncResponse(probe.StreamID))
				}
			}
			recovered := waitSubscribeEvent(t, server)
			require.Empty(t, c.Snapshot(), "probe samples must never enter the reporting cache")
			subs = recovered.Request.GetSubscribe().GetSubscription()
			require.Len(t, subs, 1)
			require.True(t, proto.Equal(acceptedWire, subs[0].GetPath()), "only the rejected spelling may be excluded")
			require.NoError(t, server.SendUpdate(recovered.StreamID, &gnmipb.Update{
				Path: acceptedWire, Val: &gnmipb.TypedValue{Value: &gnmipb.TypedValue_StringVal{StringVal: "healthy-control"}},
			}))
			require.NoError(t, server.SendSyncResponse(recovered.StreamID))
			require.Eventually(t, func() bool {
				entry, ok := c.Get(accepted, nil)
				return ok && entry.Value == "healthy-control" && c.Synchronized() && c.StreamState() == client.StreamStateConnected
			}, 5*time.Second, time.Millisecond)
			snapshot := c.Snapshot()
			require.Len(t, snapshot, 1)
			require.Equal(t, "openconfig:/system/state/hostname", snapshot[0].Key.Path, "legacy /openconfig spelling is canonicalized to an explicit origin")
			require.Equal(t, "healthy-control", snapshot[0].Entry.Value)
			capture := report.NewCaptureSender()
			sent, err := report.ReportMetadata(capture, &config.CheckConfig{Profile: profile}, snapshot, time.Now())
			require.NoError(t, err)
			require.True(t, sent)
			require.Len(t, capture.MetadataEvents(), 1)
			require.Contains(t, string(capture.MetadataEvents()[0].Payload), `"os_hostname":"healthy-control"`)
			diagnostics := c.ConnectionStatus().RejectedSubscriptions
			require.Len(t, diagnostics, 1)
			require.Contains(t, diagnostics[rejected], "qualified spelling unsupported")
			require.NotContains(t, diagnostics, accepted)
			require.Empty(t, c.ConnectionStatus().LastError, "recovered stream clears its connection error, not path diagnostics")
			require.NoError(t, c.Close())
			require.Eventually(t, func() bool { return server.ActiveStreamCount() == 0 && server.ConnectionCount() == 0 }, 5*time.Second, time.Millisecond)
		})
	}
}

func TestConnectionCountersAreMonotonic(t *testing.T) {
	server := startServer(t)
	c := newTestClient(t, server)
	startClient(t, c)

	first := waitSubscribeEvent(t, server)
	require.Eventually(t, func() bool {
		return c.StreamState() == client.StreamStateConnected
	}, 5*time.Second, time.Millisecond)
	status := c.ConnectionStatus()
	assert.Equal(t, uint64(1), status.AttemptsTotal)
	assert.Zero(t, status.FailuresTotal)
	assert.Zero(t, status.ConsecutiveFailures)

	require.NoError(t, server.SendUpdate(first.StreamID, fakeserver.InterfaceInOctetsUpdate("eth0", 1)))
	require.Eventually(t, func() bool {
		return !c.ConnectionStatus().LastUpdate.IsZero()
	}, 5*time.Second, time.Millisecond)

	// Breaking a synchronized stream is a failed attempt, but the streak is
	// reset because that attempt reached the initial sync.
	require.NoError(t, server.CloseStream(first.StreamID))
	waitSubscribeEvent(t, server)
	require.Eventually(t, func() bool {
		return c.ConnectionStatus().FailuresTotal == 1 && c.ConnectionStatus().AttemptsTotal >= 2
	}, 5*time.Second, time.Millisecond)
	assert.Zero(t, c.ConnectionStatus().ConsecutiveFailures)
	attempts, failures := c.ConnectionCounters()
	assert.GreaterOrEqual(t, attempts, uint64(2))
	assert.Equal(t, uint64(1), failures)
}

func TestAttemptTimesOutWithoutInitialSync(t *testing.T) {
	server := startServer(t)
	server.SetDelaySync(true)
	c := newTestClient(t, server, client.WithAttemptTimeout(100*time.Millisecond))
	startClient(t, c)

	waitSubscribeEvent(t, server)
	require.Eventually(t, func() bool {
		return c.ConnectionStatus().FailuresTotal >= 1
	}, 5*time.Second, time.Millisecond)
	status := c.ConnectionStatus()
	assert.Contains(t, status.LastError, "waiting for initial sync")
	assert.GreaterOrEqual(t, status.ConsecutiveFailures, 1)
	assert.Equal(t, client.StreamStateNotReady, c.StreamState())
}

func TestConsecutiveFailuresClearOnRecoveryWhileConnected(t *testing.T) {
	server := startServer(t)
	server.SetDelaySync(true)
	c := newTestClient(t, server, client.WithAttemptTimeout(100*time.Millisecond))
	startClient(t, c)

	require.Eventually(t, func() bool {
		return c.ConnectionStatus().ConsecutiveFailures >= 1
	}, 5*time.Second, time.Millisecond)

	server.SetDelaySync(false)
	require.Eventually(t, func() bool {
		return c.StreamState() == client.StreamStateConnected
	}, 5*time.Second, time.Millisecond)
	// The stream is still up: the streak must already be cleared.
	assert.Zero(t, c.ConnectionStatus().ConsecutiveFailures)
	assert.GreaterOrEqual(t, c.ConnectionStatus().FailuresTotal, uint64(1))
}

func TestNewRejectsNonPositiveAttemptTimeout(t *testing.T) {
	_, err := client.New(client.Config{Address: "127.0.0.1", Port: 1, Username: "u", Password: "p", Profile: testProfile()}, client.WithAttemptTimeout(0))
	require.ErrorContains(t, err, "attempt timeout")
}
