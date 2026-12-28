// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubelet

package cilium

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/comp/core"
	"github.com/DataDog/datadog-agent/comp/core/config"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	dderrors "github.com/DataDog/datadog-agent/pkg/errors"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

const podBUID = "uid-b"

func newStore(t *testing.T) workloadmetamock.Mock {
	return fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		core.MockBundle(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
}

// newTestCollector returns a started collector reading the worker2 fixtures,
// whose pod b is in the store.
func newTestCollector(t *testing.T, overrides map[string]http.HandlerFunc) (*collector, workloadmetamock.Mock) {
	store := newStore(t)
	store.Set(&workloadmeta.KubernetesPod{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: podBUID},
		EntityMeta: workloadmeta.EntityMeta{Name: "b-f759d8cf8-xkjk4", Namespace: "cilium-demo"},
		IP:         "10.244.3.104",
	})

	c := newCollector(config.NewMock(t))
	c.store = store
	c.socketPath = newFixtureServer(t, "worker2", overrides)
	c.cilium = newClient(c.socketPath, 5*time.Second)
	return c, store
}

func podB(t *testing.T, store workloadmeta.Component) *workloadmeta.KubernetesPod {
	t.Helper()
	pod, err := store.GetKubernetesPod(podBUID)
	require.NoError(t, err)
	return pod
}

func TestPull(t *testing.T) {
	c, store := newTestCollector(t, nil)

	require.NoError(t, c.Pull(context.Background()))

	assert.Equal(t, "7497", podB(t, store).CiliumIdentity)
}

func TestPullUnsetsGonePods(t *testing.T) {
	endpoints, err := os.ReadFile(filepath.Join("testdata", "worker2", "endpoint.json"))
	require.NoError(t, err)
	var gone atomic.Bool
	c, store := newTestCollector(t, map[string]http.HandlerFunc{
		endpointPath: func(w http.ResponseWriter, _ *http.Request) {
			if gone.Load() {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			_, _ = w.Write(endpoints)
		},
	})

	require.NoError(t, c.Pull(context.Background()))
	require.NotEmpty(t, podB(t, store).CiliumIdentity)

	// b's endpoint is gone from Cilium: the collector's data is removed, the
	// pod itself stays (it comes from another source).
	gone.Store(true)
	require.NoError(t, c.Pull(context.Background()))
	assert.Empty(t, podB(t, store).CiliumIdentity)
}

func TestPullIgnoresPodWithOtherIP(t *testing.T) {
	c, store := newTestCollector(t, nil)
	// The ipcache still maps 10.244.3.104 to b, but b now has another IP.
	store.Set(&workloadmeta.KubernetesPod{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: podBUID},
		EntityMeta: workloadmeta.EntityMeta{Name: "b-f759d8cf8-xkjk4", Namespace: "cilium-demo"},
		IP:         "10.244.3.200",
	})

	require.NoError(t, c.Pull(context.Background()))
	assert.Empty(t, podB(t, store).CiliumIdentity)
}

func TestPullWithoutCilium(t *testing.T) {
	c, store := newTestCollector(t, nil)
	c.socketPath = "/nonexistent/cilium.sock"
	c.cilium = newClient(c.socketPath, time.Second)

	assert.NoError(t, c.Pull(context.Background()), "a node without Cilium is not an error")
	assert.Empty(t, podB(t, store).CiliumIdentity)
}

func TestPullCiliumUnreachable(t *testing.T) {
	c, _ := newTestCollector(t, map[string]http.HandlerFunc{
		endpointPath: func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		},
	})
	assert.ErrorContains(t, c.Pull(context.Background()), "reading the Cilium agent API")
}

func TestStartDisabled(t *testing.T) {
	cfg := config.NewMock(t)
	cfg.SetInTest("cni.enabled", false)
	err := newCollector(cfg).Start(context.Background(), newStore(t))
	assert.True(t, dderrors.IsDisabled(err), "got %v", err)
}
