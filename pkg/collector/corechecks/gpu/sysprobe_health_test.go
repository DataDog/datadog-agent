// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package gpu

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	healthplatform "github.com/DataDog/agent-payload/v5/healthplatform"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/gpuenvironment"
	healthplatformmock "github.com/DataDog/datadog-agent/comp/healthplatform/store/mock"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/gpu/containers"
	ddnvml "github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
	nvmltestutil "github.com/DataDog/datadog-agent/pkg/gpu/safenvml/testutil"
	"github.com/DataDog/datadog-agent/pkg/gpu/testutil"
	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
	sysprobetestutil "github.com/DataDog/datadog-agent/pkg/system-probe/api/server/testutil"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	gpuutil "github.com/DataDog/datadog-agent/pkg/util/gpu"
)

func TestClassifySysprobeError(t *testing.T) {
	tests := []struct {
		name                    string
		err                     error
		ebpf, driverEvents, prm string
	}{
		{"module not loaded", fmt.Errorf("refresh: %w", &sysprobeclient.StatusCodeError{StatusCode: http.StatusNotFound}), gpuenvironment.SystemProbeErrorModuleNotLoaded, gpuenvironment.SystemProbeErrorModuleNotLoaded, gpuenvironment.SystemProbeErrorModuleNotLoaded},
		{"source disabled", &sysprobeclient.StatusCodeError{StatusCode: http.StatusNotImplemented}, gpuenvironment.SystemProbeErrorSourceDisabled, gpuenvironment.SystemProbeErrorSourceDisabled, gpuenvironment.SystemProbeErrorSourceDisabled},
		{"source unavailable", fmt.Errorf("refresh: %w", &sysprobeclient.StatusCodeError{StatusCode: http.StatusServiceUnavailable}), "", "", ""},
		{"server error", fmt.Errorf("refresh: %w", &sysprobeclient.StatusCodeError{StatusCode: http.StatusInternalServerError}), "", gpuenvironment.SystemProbeErrorOther, gpuenvironment.SystemProbeErrorOther},
		{"other HTTP error", &sysprobeclient.StatusCodeError{StatusCode: http.StatusBadGateway}, gpuenvironment.SystemProbeErrorOther, gpuenvironment.SystemProbeErrorOther, gpuenvironment.SystemProbeErrorOther},
		{"deadline exceeded", fmt.Errorf("get: %w", context.DeadlineExceeded), gpuenvironment.SystemProbeErrorTimeout, gpuenvironment.SystemProbeErrorTimeout, gpuenvironment.SystemProbeErrorTimeout},
		{"network timeout", &net.OpError{Op: "read", Net: "unix", Err: os.ErrDeadlineExceeded}, gpuenvironment.SystemProbeErrorTimeout, gpuenvironment.SystemProbeErrorTimeout, gpuenvironment.SystemProbeErrorTimeout},
		{"socket missing", &net.OpError{Op: "dial", Net: "unix", Err: syscall.ENOENT}, gpuenvironment.SystemProbeErrorUnreachable, gpuenvironment.SystemProbeErrorUnreachable, gpuenvironment.SystemProbeErrorUnreachable},
		{"connection refused", fmt.Errorf("dial: %w", syscall.ECONNREFUSED), gpuenvironment.SystemProbeErrorUnreachable, gpuenvironment.SystemProbeErrorUnreachable, gpuenvironment.SystemProbeErrorUnreachable},
		{"other", errors.New("invalid JSON"), gpuenvironment.SystemProbeErrorOther, gpuenvironment.SystemProbeErrorOther, gpuenvironment.SystemProbeErrorOther},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for source, expected := range map[string]string{
				gpuenvironment.SystemProbeSourceEBPF:         tt.ebpf,
				gpuenvironment.SystemProbeSourceDriverEvents: tt.driverEvents,
				gpuenvironment.SystemProbeSourcePRM:          tt.prm,
			} {
				t.Run(source, func(t *testing.T) {
					assert.Equal(t, expected, classifySysprobeError(source, tt.err))
				})
			}
		})
	}
}

const testHostname = "test-host"

func TestScopedIssueID(t *testing.T) {
	id := scopedIssueID(gpuenvironment.DRACDIIssueID, "host-a")
	assert.Regexp(t, "^"+gpuenvironment.DRACDIIssueID+":[0-9a-f]{16}$", id)
	assert.Equal(t, gpuenvironment.DRACDIIssueID+":66fb977456191da5", id)
	assert.NotEqual(t, id, scopedIssueID(gpuenvironment.DRACDIIssueID, "host-b"))
}

// reportStaleIssue reports an issue named issueName under an ID with a
// different scope, as reported before a restart or a scope change.
func reportStaleIssue(t *testing.T, healthStore *healthplatformmock.Mock, issueName, issueID string) {
	require.NoError(t, healthStore.ReportIssue(&healthplatform.Issue{Id: issueID, IssueName: issueName}))
}

func TestSyncSysprobeDataHealthIssue(t *testing.T) {
	healthStore := healthplatformmock.New(t)
	check := &Check{sysprobeData: gpuenvironment.NewSourceFailureTracker(), hostname: testHostname}
	check.SetIssueReporter(healthStore)
	issueID := scopedIssueID(gpuenvironment.SystemProbeDataIssueID, testHostname)
	staleID := scopedIssueID(gpuenvironment.SystemProbeDataIssueID, "previous-host")
	reportStaleIssue(t, healthStore, gpuenvironment.SystemProbeDataIssueName, staleID)
	start := time.Now()

	check.sysprobeData.Record(gpuenvironment.SystemProbeSourceDriverEvents, &sysprobeclient.StatusCodeError{StatusCode: http.StatusNotFound}, start)
	check.syncSysprobeDataHealthIssue(start)
	assert.Nil(t, healthStore.GetIssue(issueID))

	check.syncSysprobeDataHealthIssue(start.Add(gpuenvironment.SourceFailureThreshold))
	issue := healthStore.GetIssue(issueID)
	require.NotNil(t, issue)
	assert.Equal(t, gpuenvironment.SystemProbeDataIssueName, issue.IssueName)
	assert.Contains(t, issue.Title, gpuenvironment.SystemProbeSourceDriverEvents)
	assert.Nil(t, healthStore.GetIssue(staleID), "issues with a different scope must be resolved")

	check.sysprobeData.Record(gpuenvironment.SystemProbeSourceDriverEvents, nil, start.Add(gpuenvironment.SourceFailureThreshold+time.Minute))
	check.syncSysprobeDataHealthIssue(start.Add(gpuenvironment.SourceFailureThreshold + time.Minute))
	assert.Nil(t, healthStore.GetIssue(issueID))
}

func TestSyncSysprobeDataHealthIssuePreservesRemoteIssues(t *testing.T) {
	for _, failing := range []bool{false, true} {
		t.Run(fmt.Sprintf("failing=%t", failing), func(t *testing.T) {
			store := healthplatformmock.New(t)
			check := &Check{sysprobeData: gpuenvironment.NewSourceFailureTracker(), hostname: testHostname}
			check.SetIssueReporter(store)
			remoteID := issues.RemoteIssueID(gpuenvironment.SystemProbeDataIssueID, flavor.SystemProbe, testHostname)
			reportStaleIssue(t, store, gpuenvironment.SystemProbeDataIssueName, remoteID)
			localID := scopedIssueID(gpuenvironment.SystemProbeDataIssueID, testHostname)
			now := time.Now()
			if failing {
				check.sysprobeData.Record(gpuenvironment.SystemProbeSourcePRM, context.DeadlineExceeded, now)
			}
			check.syncSysprobeDataHealthIssue(now.Add(gpuenvironment.SourceFailureThreshold))
			require.NotNil(t, store.GetIssue(remoteID))
			require.Empty(t, store.ResolvedIDs())
			require.Equal(t, failing, store.GetIssue(localID) != nil)

			check.sysprobeData.Record(gpuenvironment.SystemProbeSourcePRM, nil, now)
			check.syncSysprobeDataHealthIssue(now.Add(gpuenvironment.SourceFailureThreshold + time.Minute))
			require.NotNil(t, store.GetIssue(remoteID))
			require.Nil(t, store.GetIssue(localID))
			require.NotContains(t, store.ResolvedIDs(), remoteID)
		})
	}
}

func TestSyncDRACDIHealthIssue(t *testing.T) {
	original := containers.CDISpecDirs
	t.Cleanup(func() { containers.CDISpecDirs = original })
	specDir := t.TempDir()
	containers.CDISpecDirs = []string{specDir}

	healthStore := healthplatformmock.New(t)
	check := &Check{hostname: testHostname}
	check.SetIssueReporter(healthStore)
	// The mock store uses the hostname as the issue discriminator.
	issueID := scopedIssueID(gpuenvironment.DRACDIIssueID, testHostname)
	start := time.Now()

	// No DRA claims: a directory without specs is not an issue.
	check.syncDRACDIHealthIssue(false, start.Add(draCDISpecsMissingThreshold))
	assert.Nil(t, healthStore.GetIssue(issueID))

	// Below the threshold nothing is reported.
	check.syncDRACDIHealthIssue(true, start)
	check.syncDRACDIHealthIssue(true, start.Add(draCDISpecsMissingThreshold-time.Second))
	assert.Nil(t, healthStore.GetIssue(issueID))

	check.syncDRACDIHealthIssue(true, start.Add(draCDISpecsMissingThreshold))
	issue := healthStore.GetIssue(issueID)
	require.NotNil(t, issue)
	assert.Equal(t, gpuenvironment.DRACDIIssueName, issue.IssueName)
	assert.Contains(t, issue.Title, specDir)

	// An issue reported before a restart under another scope is resolved too.
	staleID := scopedIssueID(gpuenvironment.DRACDIIssueID, "previous-deployment")
	reportStaleIssue(t, healthStore, gpuenvironment.DRACDIIssueName, staleID)

	// NVIDIA DRA claim specs appearing resolve the issue.
	require.NoError(t, os.WriteFile(filepath.Join(specDir, containers.NvidiaDRAClaimSpecFileName("other")), []byte("{}"), 0o644))
	check.syncDRACDIHealthIssue(true, start.Add(2*draCDISpecsMissingThreshold))
	assert.Nil(t, healthStore.GetIssue(issueID))
	assert.Nil(t, healthStore.GetIssue(staleID))
}

type failingDeviceCache struct {
	ddnvml.DeviceCache
}

func (failingDeviceCache) AllPhysicalDevices() ([]ddnvml.Device, error) {
	return nil, errors.New("device cache unavailable")
}

func newDRAContainer(id string) *workloadmeta.Container {
	return &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: id},
		Runtime:  workloadmeta.ContainerRuntimeContainerd,
		State:    workloadmeta.ContainerState{Running: true},
		ResolvedAllocatedResources: []workloadmeta.ContainerAllocatedResource{{
			Name:       string(gpuutil.GpuNvidiaDRA),
			CdiDevices: []string{"k8s.gpu.nvidia.com/claim=" + id + "-gpu-0"},
		}},
	}
}

func TestGetGPUToContainersMapSyncsDRACDIHealthIssue(t *testing.T) {
	original := containers.CDISpecDirs
	t.Cleanup(func() { containers.CDISpecDirs = original })
	containers.CDISpecDirs = []string{t.TempDir()}

	nvmltestutil.SetupMockNVML(t, testutil.WithMockAllFunctions())
	wmetaMock := testutil.GetWorkloadMetaMockWithDefaultGPUs(t)
	check := newConfiguredGPUCheck(t, taggerfxmock.SetupFakeTagger(t), wmetaMock, mocksender.CreateDefaultDemultiplexer(t), nil, nil)
	healthStore := healthplatformmock.New(t)
	check.SetIssueReporter(healthStore)
	check.hostname = testHostname
	issueID := scopedIssueID(gpuenvironment.DRACDIIssueID, testHostname)

	agentContainer := newDRAContainer("agent")
	wmetaMock.Set(agentContainer)
	wmetaMock.Set(&workloadmeta.Process{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindProcess, ID: strconv.Itoa(os.Getpid())},
		Pid:      int32(os.Getpid()),
		Owner:    &agentContainer.EntityID,
	})

	// The Agent's own container does not count as a DRA claim.
	start := time.Now()
	check.getGPUToContainersMap(start)
	check.getGPUToContainersMap(start.Add(draCDISpecsMissingThreshold))
	assert.Nil(t, healthStore.GetIssue(issueID))

	workloadContainer := newDRAContainer("workload")
	wmetaMock.Set(workloadContainer)
	check.getGPUToContainersMap(start.Add(draCDISpecsMissingThreshold))
	assert.Nil(t, healthStore.GetIssue(issueID))
	check.getGPUToContainersMap(start.Add(2 * draCDISpecsMissingThreshold))
	assert.NotNil(t, healthStore.GetIssue(issueID))

	// Without the device list the containers are not inspected, so the issue
	// must not be resolved even though no DRA claims remain.
	wmetaMock.Unset(workloadContainer)
	check.deviceCache = failingDeviceCache{DeviceCache: check.deviceCache}
	check.getGPUToContainersMap(start.Add(3 * draCDISpecsMissingThreshold))
	assert.NotNil(t, healthStore.GetIssue(issueID))
}

func TestRunRecordsSysprobeDataSources(t *testing.T) {
	socketPath := sysprobetestutil.SystemProbeSocketPath(t, "gpu-check")
	server, err := sysprobetestutil.NewSystemProbeTestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/debug/stats":
			_, _ = w.Write([]byte(`{}`))
		case "/gpu/driver-events":
			http.Error(w, "GPU driver event subscriber failed to start", http.StatusServiceUnavailable)
		case "/gpu/prm-metrics":
			http.Error(w, "GPU PRM endpoint is disabled", http.StatusNotImplemented)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}), socketPath)
	require.NoError(t, err)
	server.Start()
	t.Cleanup(server.Close)

	spConfig := pkgconfigsetup.SystemProbe()
	for key, value := range map[string]interface{}{
		"system_probe_config.sysprobe_socket":  socketPath,
		"gpu_monitoring.enabled":               true,
		"gpu_monitoring.enable_ebpf_probes":    true,
		"gpu_monitoring.prm_endpoint_enabled":  true,
		"gpu_monitoring.driver_events_enabled": true,
	} {
		original := spConfig.Get(key)
		spConfig.SetInTest(key, value)
		t.Cleanup(func() { spConfig.SetInTest(key, original) })
	}

	nvmltestutil.SetupMockNVML(t, testutil.WithMockAllFunctions(), testutil.WithProcessData(nil, nvml.SUCCESS))
	check := newConfiguredGPUCheck(t, taggerfxmock.SetupFakeTagger(t), testutil.GetWorkloadMetaMockWithDefaultGPUs(t), mocksender.CreateDefaultDemultiplexer(t), nil, nil)
	require.NotNil(t, check.spCache)
	require.NotNil(t, check.prmCache)
	require.True(t, check.driverEventsEnabled)
	// PRM is only requested from system-probe when a collector registered a request.
	check.prmCache.RegisterRequest(model.PRMRequest{DeviceUUID: testutil.DefaultGpuUUID, Port: 1, Group: 34})

	require.NoError(t, check.Run())

	errorClasses := make(map[string]string)
	for _, failure := range check.sysprobeData.Failures(time.Now().Add(gpuenvironment.SourceFailureThreshold), classifySysprobeError) {
		errorClasses[failure.Source] = failure.ErrorClass
	}
	assert.Equal(t, map[string]string{
		gpuenvironment.SystemProbeSourceEBPF: gpuenvironment.SystemProbeErrorModuleNotLoaded,
		gpuenvironment.SystemProbeSourcePRM:  gpuenvironment.SystemProbeErrorSourceDisabled,
	}, errorClasses)
}

func TestHealthIssueSyncWithNilReporter(t *testing.T) {
	check := &Check{sysprobeData: gpuenvironment.NewSourceFailureTracker()}

	require.NotPanics(t, func() {
		check.syncSysprobeDataHealthIssue(time.Now())
		check.syncDRACDIHealthIssue(true, time.Now())
	})
}

func TestSysprobeHealthReportOwnershipAndRecovery(t *testing.T) {
	for _, restored := range []bool{false, true} {
		t.Run(fmt.Sprintf("restored=%t", restored), func(t *testing.T) {
			store := healthplatformmock.New(t)
			check := &Check{sysprobeData: gpuenvironment.NewSourceFailureTracker(), hostname: testHostname}
			check.SetIssueReporter(store)
			id := scopedIssueID(gpuenvironment.SystemProbeDataIssueID, testHostname)
			now := time.Now()
			if restored {
				reportStaleIssue(t, store, gpuenvironment.SystemProbeDataIssueName, id)
			}
			check.sysprobeData.Record(gpuenvironment.SystemProbeSourcePRM, context.DeadlineExceeded, now)
			check.syncSysprobeDataHealthIssue(now)
			require.Equal(t, restored, check.reportedCurrent)
			require.Empty(t, store.ResolvedIDs(), "immature failures cannot confirm recovery")
			if !restored {
				reportStaleIssue(t, store, gpuenvironment.SystemProbeDataIssueName, id)
				check.sysprobeData.Record(gpuenvironment.SystemProbeSourcePRM, nil, now)
				check.syncSysprobeDataHealthIssue(now)
				require.NotNil(t, store.GetIssue(id), "a later remote report must not be adopted")
				require.Empty(t, store.ResolvedIDs())
				check.sysprobeData.Record(gpuenvironment.SystemProbeSourcePRM, context.DeadlineExceeded, now)
				check.syncSysprobeDataHealthIssue(now.Add(gpuenvironment.SourceFailureThreshold))
				require.True(t, check.reportedCurrent)
			}
			check.sysprobeData.Record(gpuenvironment.SystemProbeSourcePRM, nil, now)
			check.sysprobeData.Record(gpuenvironment.SystemProbeSourceEBPF, &sysprobeclient.StatusCodeError{StatusCode: http.StatusInternalServerError}, now)
			check.syncSysprobeDataHealthIssue(now)
			require.Nil(t, store.GetIssue(id), "system-probe-owned failure must not prevent Core recovery")
			require.False(t, check.reportedCurrent)
			require.Equal(t, []string{id}, store.ResolvedIDs())
			check.syncSysprobeDataHealthIssue(now)
			require.Equal(t, []string{id}, store.ResolvedIDs())
		})
	}
}

func TestSysprobeHealthResolvesLegacyIDsByName(t *testing.T) {
	store := healthplatformmock.New(t)
	check := &Check{sysprobeData: gpuenvironment.NewSourceFailureTracker(), hostname: testHostname}
	check.SetIssueReporter(store)
	now := time.Now()
	check.syncSysprobeDataHealthIssue(now)
	currentID := scopedIssueID(gpuenvironment.SystemProbeDataIssueID, testHostname)
	for _, id := range []string{currentID, gpuenvironment.SystemProbeDataIssueID, "old-scope"} {
		reportStaleIssue(t, store, gpuenvironment.SystemProbeDataIssueName, id)
	}
	reportStaleIssue(t, store, gpuenvironment.DRACDIIssueName, "unrelated")
	check.syncSysprobeDataHealthIssue(now)
	require.ElementsMatch(t, []string{gpuenvironment.SystemProbeDataIssueID, "old-scope"}, store.ResolvedIDs())
	require.NotNil(t, store.GetIssue(currentID))
	require.NotNil(t, store.GetIssue("unrelated"))
}
