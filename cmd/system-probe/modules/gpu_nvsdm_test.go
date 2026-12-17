// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf && nvml

package modules

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/model"
	gpuconfig "github.com/DataDog/datadog-agent/pkg/gpu/config"
	ddnvml "github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
	nvmltestutil "github.com/DataDog/datadog-agent/pkg/gpu/safenvml/testutil"
	"github.com/DataDog/datadog-agent/pkg/gpu/topology/nvsdm"
	"github.com/DataDog/datadog-agent/pkg/system-probe/api/module"
)

func TestGPUModuleNVSDMTopologyDisabledReturns501(t *testing.T) {
	router := http.NewServeMux()
	moduleRouter := module.NewRouter("gpu", router)
	gpuModule := &GPUMonitoringModule{cfg: &gpuconfig.Config{NVSDMTopologyEnabled: false}}
	require.NoError(t, gpuModule.Register(moduleRouter))

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/gpu/nvlink-switch-topology", nil))
	assert.Equal(t, http.StatusNotImplemented, w.Code)
}

func TestGPUModuleNVSDMTopologyNeverSucceededReturns503(t *testing.T) {
	cache := newNVSDMTopologyCache(func() (*nvsdm.Topology, error) {
		return nil, errors.New("umad init failed")
	}, time.Minute)
	cache.refreshOnce()

	router := http.NewServeMux()
	moduleRouter := module.NewRouter("gpu", router)
	gpuModule := &GPUMonitoringModule{
		cfg:        &gpuconfig.Config{NVSDMTopologyEnabled: true},
		nvsdmCache: cache,
	}
	require.NoError(t, gpuModule.Register(moduleRouter))

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/gpu/nvlink-switch-topology", nil))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestGPUModuleNVSDMTopology200FromCacheWithPartialErrors(t *testing.T) {
	calls := 0
	discovered := make(chan struct{})
	cache := newNVSDMTopologyCache(func() (*nvsdm.Topology, error) {
		calls++
		if calls == 1 {
			close(discovered)
		}
		return &nvsdm.Topology{
			CAName: "mlx5_0",
			CAPort: 1,
			Switches: []nvsdm.Switch{
				{
					GUID:            "0x3c6d6603002f6800",
					FirmwareVersion: "1.2.3",
					Links: []nvsdm.Link{
						{LocalPort: 12, RemoteType: "gpu", RemoteDeviceGUID: "0x1234", RemotePort: 0},
					},
				},
				{
					GUID:  "0x3c6d6603002f6801",
					Error: "get ports: failed",
				},
			},
		}, nil
	}, time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		cache.Wait()
	})
	cache.Start(ctx)
	select {
	case <-discovered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial NVSDM discovery")
	}
	cancel()
	cache.Wait()

	router := http.NewServeMux()
	moduleRouter := module.NewRouter("gpu", router)
	gpuModule := &GPUMonitoringModule{
		cfg:        &gpuconfig.Config{NVSDMTopologyEnabled: true},
		nvsdmCache: cache,
	}
	require.NoError(t, gpuModule.Register(moduleRouter))

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/gpu/nvlink-switch-topology", nil))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, 1, calls, "HTTP request must serve from cache, never run discovery")

	var resp model.NVSDMSwitchTopologyResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Switches, 2)
	assert.Equal(t, "0x3c6d6603002f6800", resp.Switches[0].GUID)
	assert.Equal(t, "1.2.3", resp.Switches[0].FirmwareVersion)
	assert.Empty(t, resp.Switches[0].Error)
	assert.Equal(t, "get ports: failed", resp.Switches[1].Error)
}

func TestGPUModuleNVSDMTopology503WhenNVMLReleased(t *testing.T) {
	mockNvml := nvmltestutil.SetupMockNVML(t)
	mockNvml.ShutdownFunc = func() nvml.Return { return nvml.SUCCESS }
	require.NoError(t, ddnvml.ReleaseNVML())
	t.Cleanup(ddnvml.ReacquireNVML)

	cache := newNVSDMTopologyCache(func() (*nvsdm.Topology, error) {
		return &nvsdm.Topology{}, nil
	}, time.Hour)
	cache.mu.Lock()
	cache.cached = &model.NVSDMSwitchTopologyResponse{}
	cache.mu.Unlock()

	router := http.NewServeMux()
	moduleRouter := module.NewRouter("gpu", router)
	gpuModule := &GPUMonitoringModule{
		cfg:        &gpuconfig.Config{NVSDMTopologyEnabled: true},
		nvsdmCache: cache,
	}
	require.NoError(t, gpuModule.Register(moduleRouter))

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/gpu/nvlink-switch-topology", nil))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
}
