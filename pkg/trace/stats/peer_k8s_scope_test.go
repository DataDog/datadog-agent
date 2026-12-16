// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package stats

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/trace/config"
	"github.com/DataDog/datadog-agent/pkg/trace/semantics"
)

const testClusterUID = "d3b07384-d9a7-4e1c-8b6f-6e2a1c7f0a11"

func TestPeerK8sNamespace(t *testing.T) {
	for _, tc := range []struct {
		host      string
		caller    string
		namespace string // "" means no tags
	}{
		// <service>.<namespace>.svc.<cluster domain>
		{host: "orders.shop.svc.cluster.local", caller: "caller", namespace: "shop"},
		{host: "orders.shop.svc.cluster.local.", caller: "caller", namespace: "shop"},
		{host: "Orders.Shop.SVC.Cluster.Local", caller: "caller", namespace: "shop"},
		{host: "orders.shop.svc.example.org", caller: "caller"},
		{host: "shop.svc.cluster.local", caller: "caller"},
		// <service>.<namespace>.svc
		{host: "orders.shop.svc", caller: "caller", namespace: "shop"},
		// headless service pods
		{host: "pod-0.orders.shop.svc.cluster.local", caller: "caller", namespace: "shop"},
		{host: "pod-0.orders.shop.svc.cluster.local.", namespace: "shop"},
		{host: "pod-0.orders.shop.svc", namespace: "shop"},
		{host: "x.pod-0.orders.shop.svc", caller: "caller"},
		{host: "x.pod-0.orders.shop.svc.cluster.local", caller: "caller"},
		{host: "pod_0.orders.shop.svc", caller: "caller"},
		// ports
		{host: "orders:8080", caller: "caller", namespace: "caller"},
		{host: "orders.shop:8080", caller: "caller"},
		{host: "orders.shop.svc:8080", namespace: "shop"},
		{host: "orders.shop.svc.cluster.local:5432", namespace: "shop"},
		{host: "orders.shop:http", caller: "caller"},
		{host: "orders.shop.svc:http", caller: "caller"},
		{host: "orders:", caller: "caller"},
		{host: "orders.shop.svc:", caller: "caller"},
		{host: "orders:80:80", caller: "caller"},
		{host: "orders.shop.svc:80:80", caller: "caller"},
		// schemes
		{host: "dns:///orders.shop", caller: "caller"},
		{host: "dns:///orders.shop.svc", caller: "caller"},
		{host: "dns:///orders", caller: "caller"},
		{host: "xds://orders", caller: "caller"},
		{host: "xds:///orders.shop.svc.cluster.local:443", caller: "caller"},
		{host: "http://orders.shop:80", caller: "caller"},
		{host: "http://orders.shop.svc:80", caller: "caller"},
		{host: "orders.shop.svc.", caller: "caller"},
		// "a.b" first resolves to pod a of headless service b in the caller's namespace,
		// and only then to service a in namespace b: no tags
		{host: "orders.shop", caller: "caller"},
		{host: "kafka-0.kafka-headless", caller: "caller"},
		{host: "orders.shop."},
		{host: "orders.svc", caller: "caller"},
		{host: "example.com", caller: "caller"},
		{host: "db.internal", caller: "caller"},
		// bare service names resolve in the caller's namespace
		{host: "orders", caller: "caller", namespace: "caller"},
		{host: "ORDERS", caller: "caller", namespace: "caller"},
		{host: "orders"}, // caller namespace unknown
		{host: "orders.", caller: "caller"},
		{host: "orders", caller: "Bad_Namespace"},
		{host: "localhost", caller: "caller"},
		// service names are DNS-1035 labels, which start with a letter
		{host: "8080", caller: "caller"},
		{host: "1orders", caller: "caller"},
		{host: "0x7f000001", caller: "caller"},
		// IP addresses, raw and quantized
		{host: "10.1.2.3", caller: "caller"},
		{host: "127.0.0.1", caller: "caller"},
		{host: "::1", caller: "caller"},
		{host: "2001:db8::1", caller: "caller"},
		{host: "blocked-ip-address", caller: "caller"},
		{host: "blocked-ip-address:5432", caller: "caller"},
		{host: "ip-blocked-ip-address", caller: "caller"},
		{host: "blocked-ip-address.shop", caller: "caller"},
		{host: "blocked-ip-address.shop.svc", caller: "caller"},
		{host: "blocked-ip-address.orders.shop.svc", caller: "caller"},
		{host: "[::1]:8080", caller: "caller"},
		{host: "10.1.2.3:8080", caller: "caller"},
		// anything else
		{host: "", caller: "caller"},
		{host: ".", caller: "caller"},
		{host: "db.us-east-1.rds.amazonaws.com", caller: "caller"},
		{host: "orders_v2", caller: "caller"},
		{host: "orders_v2.shop.svc", caller: "caller"},
		{host: "orders.shop_ns", caller: "caller"},
		{host: "orders.shop_ns.svc", caller: "caller"},
		{host: "-orders", caller: "caller"},
		{host: "-orders.shop.svc", caller: "caller"},
		{host: "orders-", caller: "caller"},
		{host: "orders-.shop.svc", caller: "caller"},
		{host: ".shop", caller: "caller"},
		{host: ".shop.svc", caller: "caller"},
		{host: "orders.", caller: "caller"},
		{host: "orders..svc", caller: "caller"},
		{host: "a,b", caller: "caller"},
		{host: "a,b.shop.svc", caller: "caller"},
		{host: strings.Repeat("a", 64), caller: "caller"},
		{host: strings.Repeat("a", 64) + ".shop.svc", caller: "caller"},
		{host: "orders." + strings.Repeat("a", 64), caller: "caller"},
		{host: "orders." + strings.Repeat("a", 64) + ".svc", caller: "caller"},
		{host: strings.Repeat("a", 63), caller: "caller", namespace: "caller"},
		{host: strings.Repeat("a", 63) + ".shop.svc", caller: "caller", namespace: "shop"},
	} {
		name := tc.host
		if tc.caller != "" {
			name += " from " + tc.caller
		}
		t.Run(name, func(t *testing.T) {
			namespace, ok := peerK8sNamespace(tc.host, tc.caller)
			assert.Equal(t, tc.namespace, namespace)
			assert.Equal(t, tc.namespace != "", ok)
		})
	}
}

func TestPeerK8sScopeAppendTags(t *testing.T) {
	uidTag := peerK8sClusterUIDTagPrefix + testClusterUID
	scope := newPeerK8sScope(uidTag, "caller")

	t.Run("cluster-local hostname", func(t *testing.T) {
		in := []string{"peer.service:orders", "peer.hostname:orders.shop.svc", "db.system:postgres"}
		out := scope.appendTagsCopy(in)
		assert.Equal(t, []string{
			"db.system:postgres",
			"peer.hostname:orders.shop.svc",
			"peer.k8s.cluster.uid:" + testClusterUID,
			"peer.k8s.namespace:shop",
			"peer.service:orders",
		}, out)
		assert.Equal(t, []string{"peer.service:orders", "peer.hostname:orders.shop.svc", "db.system:postgres"}, in, "appendTagsCopy must not modify its input")
		assert.Equal(t, out, scope.appendTags(in))
	})
	t.Run("in place", func(t *testing.T) {
		in := make([]string, 1, 3)
		in[0] = "peer.hostname:orders.shop.svc"
		out := scope.appendTags(in)
		assert.Equal(t, []string{"peer.hostname:orders.shop.svc", uidTag, "peer.k8s.namespace:shop"}, out)
		assert.Same(t, &in[0], &out[0], "appendTags reuses the backing array")
	})
	t.Run("hostname sources by precedence", func(t *testing.T) {
		for _, tc := range []struct {
			in        []string
			namespace string // "" means unchanged
		}{
			{in: []string{"out.host:orders.shop.svc"}, namespace: "shop"},
			{in: []string{"network.destination.name:orders.shop.svc"}, namespace: "shop"},
			{in: []string{"server.address:orders.shop.svc.cluster.local"}, namespace: "shop"},
			{in: []string{"grpc.host:orders.shop.svc:50051"}, namespace: "shop"},
			{in: []string{"db.hostname:orders.shop.svc"}, namespace: "shop"},
			{in: []string{"network.destination.ip:blocked-ip-address"}},
			// the highest precedence source decides, even when it is not in-cluster
			{in: []string{"out.host:orders.shop.svc", "server.address:api.example.org"}},
			{in: []string{"peer.hostname:api.example.org", "out.host:orders.shop.svc"}},
			{in: []string{"peer.hostname:api.example.org", "out.host:orders.shop"}},
			{in: []string{"out.host:orders.shop.svc", "dns.hostname:api.example.org"}, namespace: "shop"},
			{in: []string{"peer.hostname:orders.shop.svc", "out.host:other.ns.svc"}, namespace: "shop"},
			// empty values are skipped, like the backend does
			{in: []string{"peer.hostname:", "out.host:orders.shop.svc"}, namespace: "shop"},
			{in: []string{"peer.hostname:"}},
			// bare service names resolve in the caller's namespace, also when they take
			// precedence over a fully qualified name
			{in: []string{"grpc.host:orders:50051"}, namespace: "caller"},
			{in: []string{"peer.hostname:", "out.host:svc"}, namespace: "caller"},
			{in: []string{"peer.hostname:orders", "out.host:orders.shop.svc"}, namespace: "caller"},
			// every peer.hostname source counts, like in the backend: a bare host name in the
			// hostname tag is a hint too, which no service may match
			{in: []string{"hostname:ip-10-0-1-2"}, namespace: "caller"},
			// "a.b" names get no tags, also when they take precedence over a fully qualified name
			{in: []string{"out.host:orders.shop"}},
			{in: []string{"peer.hostname:orders.other", "out.host:orders.shop.svc"}},
		} {
			out := scope.appendTagsCopy(tc.in)
			if tc.namespace == "" {
				assert.Equal(t, tc.in, out)
				continue
			}
			assert.Contains(t, out, uidTag, tc.in)
			assert.Contains(t, out, "peer.k8s.namespace:"+tc.namespace, tc.in)
			assert.Len(t, out, len(tc.in)+2)
		}
	})
	t.Run("unchanged", func(t *testing.T) {
		for _, in := range [][]string{
			nil,
			{"peer.service:orders"},
			{"peer.hostname:blocked-ip-address"},
			{"peer.hostname:db.example.org"},
			{"peer.hostname:dns:///orders.shop.svc"},
			{"peer.hostname:dns:///orders.shop"},
			{"peer.hostname:orders.shop"},
			{"peer.hostname:8080"},
			{"peer.hostname:orders.shop", "peer.k8s.namespace:other"},
			{"peer.hostname:orders.shop.svc", "peer.k8s.namespace:other"},
		} {
			out := scope.appendTags(in)
			assert.Equal(t, in, out)
			if len(in) > 0 {
				assert.Same(t, &in[0], &out[0])
			}
		}
	})
	t.Run("bare hostname without caller namespace", func(t *testing.T) {
		in := []string{"peer.hostname:orders"}
		assert.Equal(t, in, newPeerK8sScope(uidTag, "").appendTags(in))
	})
	t.Run("inactive", func(t *testing.T) {
		in := []string{"peer.hostname:orders.shop.svc"}
		assert.Equal(t, in, newPeerK8sScope("", "caller").appendTags(in))
		assert.False(t, newPeerK8sScope("", "caller").needsCallerNamespace([]string{"peer.hostname:orders"}))
	})
	t.Run("no allocation when not applicable", func(t *testing.T) {
		in := []string{"peer.hostname:db.example.org", "peer.service:db"}
		assert.Zero(t, testing.AllocsPerRun(100, func() { scope.appendTags(in) }))
		assert.Zero(t, testing.AllocsPerRun(100, func() { newPeerK8sScope(uidTag, "caller") }))
	})
}

func TestPeerK8sScopeNeedsCallerNamespace(t *testing.T) {
	scope := newPeerK8sScope(peerK8sClusterUIDTagPrefix+testClusterUID, "")
	assert.True(t, scope.needsCallerNamespace([]string{"db.system:redis", "peer.hostname:orders"}))
	assert.True(t, scope.needsCallerNamespace([]string{"out.host:orders:6379"}))
	assert.True(t, scope.needsCallerNamespace([]string{"out.host:orders", "dns.hostname:api.example.org"}))
	assert.False(t, scope.needsCallerNamespace([]string{"out.host:orders.shop"}))
	assert.False(t, scope.needsCallerNamespace([]string{"out.host:orders.shop.svc"}))
	assert.False(t, scope.needsCallerNamespace([]string{"server.address:api.example.org", "out.host:orders"}))
	assert.False(t, scope.needsCallerNamespace([]string{"peer.hostname:"}))
	assert.True(t, scope.needsCallerNamespace([]string{"peer.hostname:", "out.host:svc"}))
	assert.True(t, scope.needsCallerNamespace([]string{"peer.hostname:ORDERS"}))
	assert.False(t, scope.needsCallerNamespace([]string{"peer.hostname:localhost"}))
	assert.False(t, scope.needsCallerNamespace([]string{"peer.hostname:blocked-ip-address"}))
	assert.False(t, scope.needsCallerNamespace([]string{"peer.hostname:blocked-ip-address:5432"}))
	assert.False(t, scope.needsCallerNamespace([]string{"peer.hostname:orders_v2"}))
	assert.False(t, scope.needsCallerNamespace([]string{"peer.hostname:::1"}))
	assert.False(t, scope.needsCallerNamespace([]string{"peer.hostname:xds://orders"}))
	assert.False(t, scope.needsCallerNamespace([]string{"peer.hostname:orders."}))
	assert.False(t, scope.needsCallerNamespace([]string{"peer.service:orders"}))
	assert.False(t, scope.needsCallerNamespace(nil))
}

func TestPeerHostnamePrefixesFollowRegistry(t *testing.T) {
	original, err := semantics.NewEmbeddedRegistry()
	require.NoError(t, err)
	t.Cleanup(func() { semantics.UpdateRegistry(original) })

	prefixes := peerHostnamePrefixes()
	require.NotEmpty(t, prefixes)
	assert.Equal(t, "peer.hostname:", prefixes[0])
	assert.Contains(t, prefixes, "out.host:")
	assert.Contains(t, prefixes, "server.address:")

	custom, err := semantics.NewRegistryFromJSON([]byte(`{"version":"test","metadata":{"content_hash":"h"},"concepts":{"peer.hostname":{"fallbacks":[{"name":"x.host","provider":"datadog","type":"string"},{"name":"out.host","provider":"datadog","type":"string"}]}}}`))
	require.NoError(t, err)
	semantics.UpdateRegistry(custom)
	assert.Equal(t, []string{"x.host:", "out.host:"}, peerHostnamePrefixes())

	scope := newPeerK8sScope(peerK8sClusterUIDTagPrefix+testClusterUID, "")
	assert.Contains(t, scope.appendTags([]string{"x.host:orders.shop.svc", "peer.hostname:api.example.org"}), "peer.k8s.namespace:shop")
}

func TestKubeNamespaceFromTags(t *testing.T) {
	assert.Equal(t, "shop", KubeNamespaceFromTags([]string{"image_tag:1", "kube_namespace:shop", "pod_name:orders-0"}))
	assert.Equal(t, "", KubeNamespaceFromTags([]string{"image_tag:1", "kube_namespace_label:x"}))
	assert.Equal(t, "", KubeNamespaceFromTags(nil))
}

func TestKubeNamespaceFromTagString(t *testing.T) {
	assert.Equal(t, "shop", KubeNamespaceFromTagString("image_tag:1,kube_namespace:shop,pod_name:orders-0"))
	assert.Equal(t, "shop", KubeNamespaceFromTagString("kube_namespace:shop"))
	assert.Equal(t, "shop", KubeNamespaceFromTagString("image_tag:1, kube_namespace:shop"))
	assert.Equal(t, "", KubeNamespaceFromTagString("image_tag:1,kube_namespace_label:x"))
	assert.Equal(t, "", KubeNamespaceFromTagString(""))
}

func TestPeerK8sClusterUIDTag(t *testing.T) {
	uid := testClusterUID
	conf := &config.AgentConfig{
		PeerTagsAggregation: true,
		PeerTagsK8sScope:    true,
		KubeClusterUID:      func() string { return uid },
	}
	var c peerK8sClusterUIDTag
	assert.Equal(t, "peer.k8s.cluster.uid:"+testClusterUID, c.get(conf))
	assert.Zero(t, testing.AllocsPerRun(100, func() { c.get(conf) }))

	uid = "a2b07384-d9a7-4e1c-8b6f-6e2a1c7f0a11"
	assert.Equal(t, "peer.k8s.cluster.uid:"+uid, c.get(conf))

	uid = ""
	assert.Equal(t, "", c.get(conf), "unknown cluster UID")

	uid = testClusterUID
	conf.PeerTagsK8sScope = false
	assert.Equal(t, "", c.get(conf), "opted out")

	conf.PeerTagsK8sScope = true
	conf.PeerTagsAggregation = false
	assert.Equal(t, "", c.get(conf), "peer tags aggregation disabled")

	conf.PeerTagsAggregation = true
	conf.KubeClusterUID = nil
	assert.Equal(t, "", c.get(conf), "not in Kubernetes")
}
