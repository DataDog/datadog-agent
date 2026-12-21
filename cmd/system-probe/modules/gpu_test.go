// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux && bpf && nvml

package modules

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/gpuenvironment"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/model"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	gpuconfig "github.com/DataDog/datadog-agent/pkg/gpu/config"
	"github.com/DataDog/datadog-agent/pkg/gpu/prm"
	ddnvml "github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
	nvmltestutil "github.com/DataDog/datadog-agent/pkg/gpu/safenvml/testutil"
	gputestutil "github.com/DataDog/datadog-agent/pkg/gpu/testutil"
	"github.com/DataDog/datadog-agent/pkg/system-probe/api/module"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

func newGPUHealthTestConfig(t *testing.T) coreconfig.Component {
	t.Helper()
	return coreconfig.NewMockWithOverrides(t, map[string]interface{}{"gpu.enabled": true})
}

func gpuReportedFailures(t *testing.T, reports []module.HealthReport) []gpuenvironment.SystemProbeSourceFailure {
	t.Helper()
	if len(reports) == 0 {
		return nil
	}
	require.Len(t, reports, 1)
	require.Equal(t, gpuenvironment.SystemProbeDataIssueName, reports[0].IssueName)
	failures, err := gpuenvironment.DecodeSourceFailures(reports[0].Context)
	require.NoError(t, err)
	return failures
}

func TestGPUModuleOrder(t *testing.T) {
	allModules := All()
	assert.Less(t, slices.Index(allModules, EventMonitor), slices.Index(allModules, GPUMonitoring))
}

func TestGPUModuleRegistersPRMEndpointWhenEnabled(t *testing.T) {
	router := http.NewServeMux()
	moduleRouter := module.NewRouter("gpu", router)
	gpuModule := &GPUMonitoringModule{
		cfg:        &gpuconfig.Config{PRMEndpointEnabled: true},
		prmHandler: &prm.Handler{},
	}

	err := gpuModule.Register(moduleRouter)
	assert.NoError(t, err)

	req := httptest.NewRequest("POST", "/gpu/prm-metrics", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	assert.NotContains(t, []int{http.StatusNotFound, http.StatusNotImplemented}, w.Code)
}

func TestGPUModulePRMEndpointDisabledReturnsNotImplemented(t *testing.T) {
	router := http.NewServeMux()
	moduleRouter := module.NewRouter("gpu", router)
	gpuModule := &GPUMonitoringModule{cfg: &gpuconfig.Config{PRMEndpointEnabled: false}}
	require.NoError(t, gpuModule.Register(moduleRouter))

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/gpu/prm-metrics", nil))
	assert.Equal(t, http.StatusNotImplemented, w.Code)
}

func TestGPUModulePRMReleaseWindowIsHealthy(t *testing.T) {
	lib := gputestutil.NewMockNVML()
	lib.ShutdownFunc = func() nvml.Return { return nvml.SUCCESS }
	ddnvml.WithMockNVML(t, lib)
	require.NoError(t, ddnvml.ReleaseNVML())
	t.Cleanup(ddnvml.ReacquireNVML)

	m := &GPUMonitoringModule{coreConfig: newGPUHealthTestConfig(t), cfg: &gpuconfig.Config{Enabled: true, PRMEndpointEnabled: true}, prmHandler: &prm.Handler{}}
	router := http.NewServeMux()
	require.NoError(t, m.Register(module.NewRouter("gpu", router)))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/gpu/prm-metrics", nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.Contains(t, w.Body.String(), "release window active")
	require.Empty(t, m.HealthReports(time.Now()), "a short release window is below the failure threshold")

	ddnvml.ReacquireNVML()
	// The release shut the mocked library down; reinstall it so reacquiring doesn't load a real NVML.
	ddnvml.WithMockNVML(t, lib)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/gpu/prm-metrics", nil))
	require.NotEqual(t, http.StatusServiceUnavailable, w.Code)
	require.Empty(t, m.HealthReports(time.Now().Add(gpuenvironment.SourceFailureThreshold)), "NVML coming back clears the PRM failure")
}

func TestGPUModuleReportsPersistentPRMUnavailability(t *testing.T) {
	m := &GPUMonitoringModule{coreConfig: newGPUHealthTestConfig(t), cfg: &gpuconfig.Config{Enabled: true, PRMEndpointEnabled: true}}
	start := time.Now()
	for elapsed := time.Duration(0); elapsed <= gpuenvironment.SourceFailureThreshold; elapsed += time.Minute {
		m.healthMu.Lock()
		m.recordLocked(gpuenvironment.SystemProbeSourcePRM, errors.New("NVML unavailable"), start.Add(elapsed))
		m.healthMu.Unlock()
	}
	reports := m.HealthReports(start.Add(gpuenvironment.SourceFailureThreshold))
	require.Len(t, reports, 1)
	failures, err := gpuenvironment.DecodeSourceFailures(reports[0].Context)
	require.NoError(t, err)
	require.Equal(t, []gpuenvironment.SystemProbeSourceFailure{{
		Source: gpuenvironment.SystemProbeSourcePRM, ErrorClass: gpuenvironment.SystemProbeErrorSourceUnavailable, Error: "NVML unavailable",
	}}, failures)
}

func TestGPUModuleDriverEventsDisabledDoesNotPanic(t *testing.T) {
	cfg := configmock.NewSystemProbe(t)
	cfg.SetInTest("gpu_monitoring.enabled", true)
	cfg.SetInTest("gpu_monitoring.enable_ebpf_probes", false)
	cfg.SetInTest("gpu_monitoring.driver_events_enabled", false)

	created, err := GPUMonitoring.Fn(nil, module.FactoryDependencies{CoreConfig: newGPUHealthTestConfig(t)})
	require.NoError(t, err)
	t.Cleanup(created.Close)

	router := http.NewServeMux()
	moduleRouter := module.NewRouter("gpu", router)
	require.NoError(t, created.Register(moduleRouter))

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/gpu/driver-events", nil))
	require.Equal(t, http.StatusNotImplemented, w.Code)
	require.Empty(t, created.(module.HealthReporter).HealthReports(time.Now().Add(gpuenvironment.SourceFailureThreshold)))

	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/gpu/check", nil))
	require.Equal(t, http.StatusNotImplemented, w.Code)
}

func TestGPUModuleSurvivesDriverEventStartupError(t *testing.T) {
	ddnvml.WithMockNVML(t, gputestutil.NewMockNVML(gputestutil.WithDeviceCount(1)))
	cfg := configmock.NewSystemProbe(t)
	cfg.SetInTest("gpu_monitoring.enabled", true)
	cfg.SetInTest("gpu_monitoring.enable_ebpf_probes", false)
	cfg.SetInTest("gpu_monitoring.driver_events_enabled", true)

	created, err := GPUMonitoring.Fn(nil, module.FactoryDependencies{CoreConfig: newGPUHealthTestConfig(t)})
	require.NoError(t, err)
	t.Cleanup(created.Close)

	reporter := created.(module.HealthReporter)
	now := time.Now()
	require.Empty(t, reporter.HealthReports(now))
	failures := gpuReportedFailures(t, reporter.HealthReports(now.Add(gpuenvironment.SourceFailureThreshold)))
	require.Len(t, failures, 1)
	require.Equal(t, gpuenvironment.SystemProbeSourceDriverEvents, failures[0].Source)
	require.Equal(t, gpuenvironment.SystemProbeErrorSourceUnavailable, failures[0].ErrorClass)
	require.NotEmpty(t, failures[0].Error)

	router := http.NewServeMux()
	moduleRouter := module.NewRouter("gpu", router)
	require.NoError(t, created.Register(moduleRouter))

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/gpu/driver-events", nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.Equal(t, failures, gpuReportedFailures(t, reporter.HealthReports(now.Add(gpuenvironment.SourceFailureThreshold))))
}

type testDriverEventSubscriber struct {
	err            error
	bufferedEvents []model.DriverEvent
}

func (s *testDriverEventSubscriber) GetAndFlush() ([]model.DriverEvent, error) {
	if len(s.bufferedEvents) > 0 {
		events := s.bufferedEvents
		s.bufferedEvents = nil
		return events, nil
	}
	return nil, s.err
}
func (s *testDriverEventSubscriber) Err() error { return s.err }
func (*testDriverEventSubscriber) Stop()        {}

func TestGPUModuleDriverEventHealthRecovery(t *testing.T) {
	subscriber := &testDriverEventSubscriber{err: errors.New("reader stopped")}
	m := &GPUMonitoringModule{coreConfig: newGPUHealthTestConfig(t), cfg: &gpuconfig.Config{Enabled: true, DriverEventsEnabled: true}, driverEventSubscriber: subscriber}
	router := http.NewServeMux()
	require.NoError(t, m.Register(module.NewRouter("gpu", router)))
	poll := func() int {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/gpu/driver-events", nil))
		return w.Code
	}

	require.Equal(t, http.StatusServiceUnavailable, poll())
	now := time.Now()
	require.Empty(t, m.HealthReports(now))
	require.Equal(t, []gpuenvironment.SystemProbeSourceFailure{{
		Source: gpuenvironment.SystemProbeSourceDriverEvents, ErrorClass: gpuenvironment.SystemProbeErrorSourceUnavailable, Error: subscriber.err.Error(),
	}}, gpuReportedFailures(t, m.HealthReports(now.Add(gpuenvironment.SourceFailureThreshold))))
	subscriber.err = nil
	require.Equal(t, http.StatusOK, poll())
	require.Empty(t, m.HealthReports(now.Add(gpuenvironment.SourceFailureThreshold)))
}

func TestGPUModuleDriverEventHealthWithoutPolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		subscriber := &testDriverEventSubscriber{}
		m := &GPUMonitoringModule{coreConfig: newGPUHealthTestConfig(t), cfg: &gpuconfig.Config{Enabled: true, DriverEventsEnabled: true}, driverEventSubscriber: subscriber}
		now := time.Now()
		require.Empty(t, m.HealthReports(now))
		subscriber.err = errors.New("reader stopped")
		require.Empty(t, m.HealthReports(now))
		require.Empty(t, m.HealthReports(now.Add(gpuenvironment.SourceFailureThreshold-time.Nanosecond)))
		require.Equal(t, []gpuenvironment.SystemProbeSourceFailure{{
			Source: gpuenvironment.SystemProbeSourceDriverEvents, ErrorClass: gpuenvironment.SystemProbeErrorSourceUnavailable, Error: subscriber.err.Error(),
		}}, gpuReportedFailures(t, m.HealthReports(now.Add(gpuenvironment.SourceFailureThreshold))))
		subscriber.err = nil
		require.Empty(t, m.HealthReports(now.Add(2*gpuenvironment.SourceFailureThreshold)))
	})
}

func TestGPUModuleBufferedDriverEventsPreserveStoppedHealth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		subscriber := &testDriverEventSubscriber{
			err:            errors.New("reader stopped"),
			bufferedEvents: []model.DriverEvent{{DeviceUUID: "GPU-queued"}},
		}
		m := &GPUMonitoringModule{coreConfig: newGPUHealthTestConfig(t), cfg: &gpuconfig.Config{Enabled: true, DriverEventsEnabled: true}, driverEventSubscriber: subscriber}
		router := http.NewServeMux()
		require.NoError(t, m.Register(module.NewRouter("gpu", router)))
		now := time.Now()
		require.Empty(t, m.HealthReports(now))
		failures := gpuReportedFailures(t, m.HealthReports(now.Add(gpuenvironment.SourceFailureThreshold)))
		require.Equal(t, []gpuenvironment.SystemProbeSourceFailure{{
			Source: gpuenvironment.SystemProbeSourceDriverEvents, ErrorClass: gpuenvironment.SystemProbeErrorSourceUnavailable, Error: subscriber.err.Error(),
		}}, failures)

		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/gpu/driver-events", nil))
		require.Equal(t, http.StatusOK, w.Code)
		require.Contains(t, w.Body.String(), "GPU-queued")
		require.Equal(t, failures, gpuReportedFailures(t, m.HealthReports(now.Add(gpuenvironment.SourceFailureThreshold))))
	})
}

type testGPUProbe struct {
	gpuProbe
	err error
}

func (p *testGPUProbe) GetAndFlush() (*model.GPUStats, error) { return &model.GPUStats{}, p.err }

func TestGPUModuleEBPFHealthRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		probe := &testGPUProbe{err: errors.New("stats unavailable")}
		m := &GPUMonitoringModule{coreConfig: newGPUHealthTestConfig(t), cfg: &gpuconfig.Config{Enabled: true, EnableEBPFProbes: true}, Probe: probe}
		router := http.NewServeMux()
		require.NoError(t, m.Register(module.NewRouter("gpu", router)))
		poll := func() int {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/gpu/check", nil))
			return w.Code
		}

		now := time.Now()
		require.Equal(t, http.StatusInternalServerError, poll())
		require.Empty(t, m.HealthReports(now.Add(gpuenvironment.SourceFailureThreshold-time.Nanosecond)))
		require.Equal(t, []gpuenvironment.SystemProbeSourceFailure{{
			Source: gpuenvironment.SystemProbeSourceEBPF, ErrorClass: gpuenvironment.SystemProbeErrorSourceUnavailable, Error: probe.err.Error(),
		}}, gpuReportedFailures(t, m.HealthReports(now.Add(gpuenvironment.SourceFailureThreshold))))
		probe.err = nil
		require.Equal(t, http.StatusOK, poll())
		require.Empty(t, m.HealthReports(now.Add(2*gpuenvironment.SourceFailureThreshold)))
	})
}

func TestGPUModuleEBPFHealthExpiresWithoutPolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		probe := &testGPUProbe{err: errors.New("stats unavailable")}
		m := &GPUMonitoringModule{coreConfig: newGPUHealthTestConfig(t), cfg: &gpuconfig.Config{Enabled: true, EnableEBPFProbes: true}, Probe: probe}
		router := http.NewServeMux()
		require.NoError(t, m.Register(module.NewRouter("gpu", router)))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/gpu/check", nil))
		require.Equal(t, http.StatusInternalServerError, w.Code)
		require.Empty(t, m.HealthReports(time.Now()))

		<-time.After(gpuenvironment.SourceFailureThreshold)
		require.Len(t, gpuReportedFailures(t, m.HealthReports(time.Now())), 1)
		<-time.After(time.Nanosecond)
		require.Empty(t, m.HealthReports(time.Now()))
	})
}

func TestGPUModuleHealthRestartsAfterPollingGap(t *testing.T) {
	for _, tt := range []struct {
		source string
		path   string
		status int
	}{
		{source: gpuenvironment.SystemProbeSourceEBPF, path: "/gpu/check", status: http.StatusInternalServerError},
	} {
		for _, healthPollDuringGap := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/health_poll_during_gap=%t", tt.source, healthPollDuringGap), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					err := errors.New("source unavailable")
					m := &GPUMonitoringModule{
						coreConfig: newGPUHealthTestConfig(t),
						cfg: &gpuconfig.Config{
							Enabled:             true,
							EnableEBPFProbes:    tt.source == gpuenvironment.SystemProbeSourceEBPF,
							DriverEventsEnabled: tt.source == gpuenvironment.SystemProbeSourceDriverEvents,
						},
						Probe:                 &testGPUProbe{err: err},
						driverEventSubscriber: &testDriverEventSubscriber{err: err},
					}
					router := http.NewServeMux()
					require.NoError(t, m.Register(module.NewRouter("gpu", router)))
					poll := func() {
						w := httptest.NewRecorder()
						router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tt.path, nil))
						require.Equal(t, tt.status, w.Code)
					}

					poll()
					require.Empty(t, m.HealthReports(time.Now()))
					<-time.After(gpuenvironment.SourceFailureThreshold + time.Nanosecond)
					if healthPollDuringGap {
						require.Empty(t, m.HealthReports(time.Now()))
					}
					poll()
					require.Empty(t, m.HealthReports(time.Now()))
					for elapsed := time.Minute; elapsed < gpuenvironment.SourceFailureThreshold; elapsed += time.Minute {
						<-time.After(time.Minute)
						poll()
						require.Empty(t, m.HealthReports(time.Now()))
					}
					<-time.After(time.Minute)
					poll()
					require.Equal(t, []gpuenvironment.SystemProbeSourceFailure{{
						Source: tt.source, ErrorClass: gpuenvironment.SystemProbeErrorSourceUnavailable, Error: err.Error(),
					}}, gpuReportedFailures(t, m.HealthReports(time.Now())))
				})
			})
		}
	}
}

func TestGPUModuleDriverEventTerminalErrorKeepsFailureTimeAcrossPollingGaps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		err := errors.New("reader stopped")
		m := &GPUMonitoringModule{
			coreConfig: newGPUHealthTestConfig(t), cfg: &gpuconfig.Config{Enabled: true, DriverEventsEnabled: true},
			driverEventSubscriber: &testDriverEventSubscriber{err: err},
		}
		start := time.Now()
		require.Empty(t, m.HealthReports(start))
		// A health poll after a gap longer than the threshold must not restart the timer of a terminal error.
		require.Equal(t, []gpuenvironment.SystemProbeSourceFailure{{
			Source: gpuenvironment.SystemProbeSourceDriverEvents, ErrorClass: gpuenvironment.SystemProbeErrorSourceUnavailable, Error: err.Error(),
		}}, gpuReportedFailures(t, m.HealthReports(start.Add(2*gpuenvironment.SourceFailureThreshold))))
	})
}

func TestGPUModuleDriverEventHandlerKeepsFailureTimeAfterPollingGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		err := errors.New("reader stopped")
		m := &GPUMonitoringModule{
			coreConfig: newGPUHealthTestConfig(t), cfg: &gpuconfig.Config{Enabled: true, DriverEventsEnabled: true},
			driverEventSubscriber: &testDriverEventSubscriber{err: err},
		}
		router := http.NewServeMux()
		require.NoError(t, m.Register(module.NewRouter("gpu", router)))
		poll := func() {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/gpu/driver-events", nil))
			require.Equal(t, http.StatusServiceUnavailable, w.Code)
		}
		poll()
		<-time.After(gpuenvironment.SourceFailureThreshold + time.Nanosecond)
		// The handler running first after the gap must not restart the failure time either.
		poll()
		require.Equal(t, []gpuenvironment.SystemProbeSourceFailure{{
			Source: gpuenvironment.SystemProbeSourceDriverEvents, ErrorClass: gpuenvironment.SystemProbeErrorSourceUnavailable, Error: err.Error(),
		}}, gpuReportedFailures(t, m.HealthReports(time.Now())))
	})
}

func TestGPUModuleHealthOnlyReportsConsumedSources(t *testing.T) {
	for _, agentEnabled := range []bool{false, true} {
		for _, moduleEnabled := range []bool{false, true} {
			for flags := range 8 {
				for _, moduleFailed := range []bool{false, true} {
					name := fmt.Sprintf("agent=%t/module=%t/sources=%03b/module_failed=%t", agentEnabled, moduleEnabled, flags, moduleFailed)
					t.Run(name, func(t *testing.T) {
						agentCfg := newGPUHealthTestConfig(t)
						agentCfg.SetInTest("gpu.enabled", agentEnabled)
						cfg := configmock.NewSystemProbe(t)
						cfg.SetInTest("gpu_monitoring.enabled", moduleEnabled)
						cfg.SetInTest("gpu_monitoring.enable_ebpf_probes", flags&1 != 0)
						cfg.SetInTest("gpu_monitoring.prm_endpoint_enabled", flags&2 != 0)
						cfg.SetInTest("gpu_monitoring.driver_events_enabled", flags&4 != 0)
						err := errors.New("source stopped")
						now := time.Now()
						m := &GPUMonitoringModule{
							cfg: gpuconfig.New(), coreConfig: agentCfg, driverEventSubscriber: &testDriverEventSubscriber{err: err},
						}
						for _, source := range gpuEnabledHealthSources(m.cfg) {
							m.recordLocked(source, err, now.Add(-gpuenvironment.SourceFailureThreshold))
						}
						reports := m.HealthReports(now)
						errorClass := gpuenvironment.SystemProbeErrorSourceUnavailable
						if moduleFailed {
							reports = GPUMonitoring.LoadErrorHealthReports(err)
							errorClass = gpuenvironment.SystemProbeErrorModuleNotLoaded
						}
						if !agentEnabled || !moduleEnabled || flags == 0 {
							require.Empty(t, reports)
							return
						}
						var expected []gpuenvironment.SystemProbeSourceFailure
						for i, source := range []string{gpuenvironment.SystemProbeSourceEBPF, gpuenvironment.SystemProbeSourcePRM, gpuenvironment.SystemProbeSourceDriverEvents} {
							if flags&(1<<i) != 0 {
								expected = append(expected, gpuenvironment.SystemProbeSourceFailure{
									Source: source, ErrorClass: errorClass, Error: err.Error(),
								})
							}
						}
						require.ElementsMatch(t, expected, gpuReportedFailures(t, reports))
					})
				}
			}
		}
	}
}

func TestGPUModuleHealthFollowsAgentEnablementUpdates(t *testing.T) {
	for _, initiallyEnabled := range []bool{false, true} {
		for _, moduleFailed := range []bool{false, true} {
			name := fmt.Sprintf("initially_enabled=%t/module_failed=%t", initiallyEnabled, moduleFailed)
			t.Run(name, func(t *testing.T) {
				agentCfg := newGPUHealthTestConfig(t)
				agentCfg.SetInTest("gpu.enabled", initiallyEnabled)
				cfg := configmock.NewSystemProbe(t)
				cfg.SetInTest("gpu_monitoring.enabled", true)
				cfg.SetInTest("gpu_monitoring.enable_ebpf_probes", true)
				cfg.SetInTest("gpu_monitoring.prm_endpoint_enabled", false)
				cfg.SetInTest("gpu_monitoring.driver_events_enabled", false)
				m := &GPUMonitoringModule{cfg: gpuconfig.New(), coreConfig: agentCfg}
				err := errors.New("source stopped")
				now := time.Now()
				m.recordLocked(gpuenvironment.SystemProbeSourceEBPF, err, now.Add(-gpuenvironment.SourceFailureThreshold))
				for _, enabled := range []bool{initiallyEnabled, !initiallyEnabled, initiallyEnabled} {
					agentCfg.SetInTest("gpu.enabled", enabled)
					reports := m.HealthReports(now)
					errorClass := gpuenvironment.SystemProbeErrorSourceUnavailable
					if moduleFailed {
						reports = GPUMonitoring.LoadErrorHealthReports(err)
						errorClass = gpuenvironment.SystemProbeErrorModuleNotLoaded
					}
					if !enabled {
						require.Empty(t, reports)
						continue
					}
					require.Equal(t, []gpuenvironment.SystemProbeSourceFailure{{
						Source: gpuenvironment.SystemProbeSourceEBPF, ErrorClass: errorClass, Error: err.Error(),
					}}, gpuReportedFailures(t, reports))
				}
			})
		}
	}
}

func TestGPUModuleHealthReturnsIndependentSnapshots(t *testing.T) {
	for _, moduleFailed := range []bool{false, true} {
		t.Run(fmt.Sprintf("module_failed=%t", moduleFailed), func(t *testing.T) {
			agentCfg := newGPUHealthTestConfig(t)
			cfg := configmock.NewSystemProbe(t)
			cfg.SetInTest("gpu_monitoring.enabled", true)
			cfg.SetInTest("gpu_monitoring.enable_ebpf_probes", true)
			cfg.SetInTest("gpu_monitoring.prm_endpoint_enabled", false)
			cfg.SetInTest("gpu_monitoring.driver_events_enabled", false)
			m := &GPUMonitoringModule{cfg: gpuconfig.New(), coreConfig: agentCfg}
			err := errors.New("source stopped")
			now := time.Now()
			m.recordLocked(gpuenvironment.SystemProbeSourceEBPF, err, now.Add(-gpuenvironment.SourceFailureThreshold))
			const calls = 8
			results := make(chan []module.HealthReport, calls)
			start := make(chan struct{})
			for range calls {
				go func() {
					<-start
					if moduleFailed {
						results <- GPUMonitoring.LoadErrorHealthReports(err)
					} else {
						results <- m.HealthReports(now)
					}
				}()
			}
			close(start)
			for range calls {
				reports := <-results
				failures := gpuReportedFailures(t, reports)
				require.Len(t, failures, 1)
				require.Equal(t, err.Error(), failures[0].Error)
				clear(reports[0].Context)
				reports[0].IssueName = ""
			}
		})
	}
}

func TestGPUModuleLoadHealthWithoutError(t *testing.T) {
	newGPUHealthTestConfig(t)
	cfg := configmock.NewSystemProbe(t)
	cfg.SetInTest("gpu_monitoring.enabled", true)
	cfg.SetInTest("gpu_monitoring.enable_ebpf_probes", true)
	require.Empty(t, GPUMonitoring.LoadErrorHealthReports(nil))
}

func TestGetAgentPIDs(t *testing.T) {
	procRoot := kernel.CreateFakeProcFS(t, []kernel.FakeProcFSEntry{
		{Pid: 1, Exe: "/opt/datadog-agent/bin/agent/agent"},
		{Pid: 2, Exe: "/opt/datadog-agent/embedded/bin/trace-agent"},
		{Pid: 3, Exe: "/opt/datadog-agent/bin/agent/agent"},
	})

	pids, err := getAgentPIDs(procRoot)

	assert.NoError(t, err)
	assert.ElementsMatch(t, []uint32{1, 3}, pids)
}

func TestAgentsNextToSystemProbe(t *testing.T) {
	cgroups := map[uint32]string{
		10: "/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-podA.slice/cri-containerd-agent.scope",
		11: "/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-podB.slice/cri-containerd-other-agent.scope",
		12: "/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-podA.slice/cri-containerd-trace.scope",
	}
	cgroupOf := func(pid uint32) (string, error) {
		if cgroup, ok := cgroups[pid]; ok {
			return cgroup, nil
		}
		return "", errors.New("gone")
	}
	sysprobe := "/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-podA.slice/cri-containerd-sysprobe.scope"
	pids := func(agents []agentCgroup) []uint32 {
		var result []uint32
		for _, agent := range agents {
			result = append(result, agent.pid)
		}
		return result
	}

	// Only the agents of the system-probe pod; an agent whose cgroup cannot be read (13) is skipped, with a warning
	// under its own key, so that it does not hide a later failure to configure that agent
	t.Cleanup(func() {
		cgroupPermissionWarnings.Delete("agent-cgroup-13")
		cgroupPermissionWarnings.Delete("agent-cgroup-10")
	})
	agents := agentsNextToSystemProbe(sysprobe, []uint32{10, 11, 12, 13}, cgroupOf)
	_, warned := cgroupPermissionWarnings.Load("agent-cgroup-13")
	require.True(t, warned)
	_, warned = cgroupPermissionWarnings.Load("agent-13")
	require.False(t, warned)
	require.Equal(t, []uint32{10, 12}, pids(agents))
	require.Equal(t, cgroups[10], agents[0].cgroup)
	// Host services
	require.Equal(t, []uint32{20}, pids(agentsNextToSystemProbe("/system.slice/datadog-agent-sysprobe.service", []uint32{20},
		func(uint32) (string, error) { return "/system.slice/datadog-agent.service", nil })))
	// The agent of the system-probe pod is restarting: the other agents are not touched
	require.Empty(t, agentsNextToSystemProbe(sysprobe, []uint32{11}, cgroupOf))

	// A transient lookup failure is forgotten once the cgroup can be read again
	warnCgroupPermissionsOnce("agent-cgroup-10", "failed")
	agentsNextToSystemProbe(sysprobe, []uint32{10}, cgroupOf)
	_, warned = cgroupPermissionWarnings.Load("agent-cgroup-10")
	require.False(t, warned)
}

func TestForgetDepartedAgentWarnings(t *testing.T) {
	t.Cleanup(func() {
		cgroupPermissionWarnings.Range(func(key, _ any) bool { cgroupPermissionWarnings.Delete(key); return true })
	})
	warnCgroupPermissionsOnce("agent-1", "failed")
	warnCgroupPermissionsOnce("agent-cgroup-1", "failed")
	warnCgroupPermissionsOnce("agent-2", "failed")
	warnCgroupPermissionsOnce("agent-cgroup-2", "failed")
	warnCgroupPermissionsOnce("system-probe", "failed")

	forgetDepartedAgentWarnings([]uint32{2, 3})

	for _, key := range []string{"agent-2", "agent-cgroup-2"} {
		_, kept := cgroupPermissionWarnings.Load(key)
		require.True(t, kept, key)
	}
	for _, key := range []string{"agent-1", "agent-cgroup-1"} {
		_, kept := cgroupPermissionWarnings.Load(key)
		require.False(t, kept, "PID 1 is gone: %s", key)
	}
	_, kept := cgroupPermissionWarnings.Load("system-probe")
	require.True(t, kept)
}

func TestGPUModuleMigGrEndpoint(t *testing.T) {
	nvmltestutil.SetupMockNVML(t,
		gputestutil.WithDefaultMIGDevices(),
		gputestutil.WithGpmSupport(true),
		gputestutil.WithGpmMetricValues(map[nvml.GpmMetricId]gputestutil.MockGpmMetricValue{
			nvml.GPM_METRIC_GRAPHICS_UTIL: {Value: 42, Return: nvml.SUCCESS},
		}),
	)
	cache := ddnvml.NewDeviceCache()
	migDevices, err := cache.AllMigDevices()
	require.NoError(t, err)
	require.NotEmpty(t, migDevices)
	uuid := migDevices[0].GetDeviceInfo().UUID

	newModule := func(enabled bool) (*GPUMonitoringModule, *http.ServeMux) {
		router := http.NewServeMux()
		gpuModule := &GPUMonitoringModule{
			cfg:          &gpuconfig.Config{MigGrEndpointEnabled: enabled},
			deviceCache:  cache,
			migGrSamples: map[string]migGrSample{},
		}
		require.NoError(t, gpuModule.Register(module.NewRouter("gpu", router)))
		return gpuModule, router
	}
	get := func(router *http.ServeMux, query string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/gpu/mig-gr"+query, nil))
		return w
	}
	age := func(m *GPUMonitoringModule, d time.Duration) {
		s := m.migGrSamples[uuid]
		s.at = s.at.Add(-d)
		m.migGrSamples[uuid] = s
	}

	_, disabled := newModule(false)
	assert.Equal(t, http.StatusNotImplemented, get(disabled, "?uuid="+uuid).Code)

	m, router := newModule(true)
	assert.Equal(t, http.StatusBadRequest, get(router, "").Code)
	assert.Equal(t, http.StatusNotFound, get(router, "?uuid=MIG-unknown").Code)

	// The first request stores a baseline, a close second one keeps it
	assert.Equal(t, migGrBaselineStoredStatus, get(router, "?uuid="+uuid).Code)
	baseline := m.migGrSamples[uuid]
	assert.Equal(t, migGrTooRecentStatus, get(router, "?uuid="+uuid).Code)
	assert.Equal(t, baseline, m.migGrSamples[uuid])

	// A request one check interval later returns the value
	age(m, 15*time.Second)
	w := get(router, "?uuid="+uuid)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "42", strings.TrimSpace(w.Body.String()))

	// A baseline older than migGrMaxAge is replaced instead of averaging over the gap
	age(m, migGrMaxAge+time.Minute)
	assert.Equal(t, migGrBaselineStoredStatus, get(router, "?uuid="+uuid).Code)

	// Samples of MIG devices nobody asks about anymore (e.g. removed by a reconfiguration) are freed
	lib, err := ddnvml.GetSafeNvmlLib()
	require.NoError(t, err)
	gone, err := lib.GpmSampleAlloc()
	require.NoError(t, err)
	m.migGrSamples["MIG-gone"] = migGrSample{sample: gone, at: time.Now().Add(-migGrMaxAge - time.Minute)}
	age(m, 15*time.Second)
	require.Equal(t, http.StatusOK, get(router, "?uuid="+uuid).Code)
	assert.NotContains(t, m.migGrSamples, "MIG-gone")

	// An NVML release drops the stored samples
	m.dropMigGrSamples(true)
	assert.Empty(t, m.migGrSamples)
}
