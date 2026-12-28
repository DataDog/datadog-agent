// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package dogtelextensionimpl

import (
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

func newTestWorkloadmeta(t *testing.T) workloadmetamock.Mock {
	return fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Supply(config.Params{}),
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
}

func setPod(wmeta workloadmetamock.Mock, uid, ip string, hostNetwork bool, containers map[string][]int) {
	pod := &workloadmeta.KubernetesPod{
		EntityID:    workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: uid},
		IP:          ip,
		HostNetwork: hostNetwork,
	}
	for id, ports := range containers {
		pod.Containers = append(pod.Containers, workloadmeta.OrchestratorContainer{ID: id})
		c := &workloadmeta.Container{
			EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: id},
			Owner:    &pod.EntityID,
		}
		for _, p := range ports {
			c.Ports = append(c.Ports, workloadmeta.ContainerPort{Port: p})
		}
		wmeta.Set(c)
	}
	wmeta.Set(pod)
}

func TestContainerForEndpoint(t *testing.T) {
	wmeta := newTestWorkloadmeta(t)
	setPod(wmeta, "server", "10.42.0.5", false, map[string][]int{"c-server": {8080}})
	setPod(wmeta, "multi", "10.42.0.7", false, map[string][]int{"c-app": {8080}, "c-sidecar": {9090}})
	setPod(wmeta, "hostnet", "192.168.2.2", true, map[string][]int{"c-hostnet": {9100}})
	wmeta.Set(&workloadmeta.Container{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "c-docker"},
		NetworkIPs: map[string]string{"bridge": "172.17.0.2"},
	})
	e := &dogtelExtension{workloadmeta: wmeta}

	for ep, want := range map[string]string{
		"10.42.0.5:8080":   "c-server", // a single-container pod owns every port
		"10.42.0.5:45000":  "c-server",
		"10.42.0.7:8080":   "c-app",
		"10.42.0.7:9090":   "c-sidecar",
		"10.42.0.7:51000":  "", // a client end of a multi-container pod is ambiguous
		"192.168.2.2:9100": "", // host-network pods share the node's address
		"172.17.0.2:80":    "c-docker",
		"10.9.9.9:80":      "",
	} {
		got, ok := e.ContainerForEndpoint(netip.MustParseAddrPort(ep))
		assert.Equal(t, want, got, ep)
		assert.Equal(t, want != "", ok, ep)
	}
}

func TestContainerForEndpointSkipsCompletedPods(t *testing.T) {
	wmeta := newTestWorkloadmeta(t)
	// workloadmeta still lists a finished job pod whose IP the cluster gave to a new pod.
	setPod(wmeta, "job", "10.42.0.9", false, map[string][]int{"c-job": {8080}})
	job, err := wmeta.GetKubernetesPod("job")
	require.NoError(t, err)
	job.Phase = "Succeeded"
	wmeta.Set(job)
	setPod(wmeta, "web", "10.42.0.9", false, map[string][]int{"c-web": nil})
	e := &dogtelExtension{workloadmeta: wmeta}

	for _, ep := range []string{"10.42.0.9:8080", "10.42.0.9:45000"} {
		got, ok := e.ContainerForEndpoint(netip.MustParseAddrPort(ep))
		assert.True(t, ok, ep)
		assert.Equal(t, "c-web", got, ep)
	}
}

func TestContainerIndexRefreshesAfterTTL(t *testing.T) {
	wmeta := newTestWorkloadmeta(t)
	synctest.Test(t, func(t *testing.T) {
		x := newContainerIndex(wmeta)
		ep := netip.MustParseAddrPort("10.42.0.9:80")

		_, ok := x.lookup(ep)
		assert.False(t, ok)
		setPod(wmeta, "late", "10.42.0.9", false, map[string][]int{"c-late": nil})
		_, ok = x.lookup(ep)
		assert.False(t, ok, "the index is reused within its TTL")

		time.Sleep(containerIndexTTL)
		got, ok := x.lookup(ep)
		assert.True(t, ok)
		assert.Equal(t, "c-late", got)
	})
}

func TestContainerTags(t *testing.T) {
	tagger := taggerfxmock.SetupFakeTagger(t)
	tagger.SetTags(types.NewEntityID(types.ContainerID, "c-server"), "test", []string{"kube_namespace:cnm"}, nil, []string{"container_id:c-server"}, nil)
	e := &dogtelExtension{tagger: tagger}

	assert.ElementsMatch(t, []string{"kube_namespace:cnm", "container_id:c-server"}, e.ContainerTags("c-server"))
	assert.Empty(t, e.ContainerTags("c-unknown"))
	assert.Empty(t, (&dogtelExtension{}).ContainerTags("c-server"))
}
