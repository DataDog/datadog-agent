// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package process

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"testing"
	"time"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/benbjohnson/clock"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/comp/core"
	"github.com/DataDog/datadog-agent/comp/core/hostname/hostnameimpl"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	taggermock "github.com/DataDog/datadog-agent/comp/core/tagger/mock"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadfilterfxmock "github.com/DataDog/datadog-agent/comp/core/workloadfilter/fx-mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	gpusubscriberfxmock "github.com/DataDog/datadog-agent/comp/process/gpusubscriber/fx-mock"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/process/checks"
	"github.com/DataDog/datadog-agent/pkg/process/hostinfo"
	"github.com/DataDog/datadog-agent/pkg/process/metadata"
	"github.com/DataDog/datadog-agent/pkg/process/metadata/parser"
	"github.com/DataDog/datadog-agent/pkg/process/procutil"
	"github.com/DataDog/datadog-agent/pkg/process/procutil/mocks"
	proccontainers "github.com/DataDog/datadog-agent/pkg/process/util/containers"
	metricsmock "github.com/DataDog/datadog-agent/pkg/util/containers/metrics/mock"
	"github.com/DataDog/datadog-agent/pkg/util/containers/metrics/provider"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

// processCheckWithMocks returns a ProcessCheck along with the mocked probe and workloadmeta component.
func processCheckWithMocks(t *testing.T) (*ProcessCheck, *mocks.Probe, workloadmetamock.Mock) {
	t.Helper()
	probe := mocks.NewProbe(t)
	sysInfo := &model.SystemInfo{
		Cpus: []*model.CPUInfo{
			{CoreId: "1"},
			{CoreId: "2"},
			{CoreId: "3"},
			{CoreId: "4"},
		},
	}
	hostInfo := &hostinfo.HostInfo{
		SystemInfo: sysInfo,
	}
	serviceExtractorEnabled := true
	useWindowsServiceName := true
	useImprovedAlgorithm := false
	serviceExtractor := parser.NewServiceExtractor(serviceExtractorEnabled, useWindowsServiceName, useImprovedAlgorithm)

	mockGpuSubscriber := gpusubscriberfxmock.SetupMockGpuSubscriber(t)

	mockWLM := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		core.MockBundle(),
		hostnameimpl.MockModule(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	return &ProcessCheck{
		probe:             probe,
		scrubber:          procutil.NewDefaultDataScrubber(),
		hostInfo:          hostInfo,
		containerProvider: mockContainerProvider(t),
		sysProbeConfig:    &checks.SysProbeConfig{},
		checkCount:        0,
		skipAmount:        2,
		serviceExtractor:  serviceExtractor,
		extractors:        []metadata.Extractor{serviceExtractor},
		gpuSubscriber:     mockGpuSubscriber,
		statsd:            &statsd.NoOpClient{},
		clock:             clock.NewMock(),
		wmeta:             mockWLM,
	}, probe, mockWLM
}

// TODO: create a centralized, easy way to mock this
func mockContainerProvider(t *testing.T) proccontainers.ContainerProvider {
	t.Helper()

	// Metrics provider
	metricsCollector := metricsmock.NewCollector("foo")
	metricsProvider := metricsmock.NewMetricsProvider()
	metricsProvider.RegisterConcreteCollector(provider.NewRuntimeMetadata(string(provider.RuntimeNameContainerd), ""), metricsCollector)
	metricsProvider.RegisterConcreteCollector(provider.NewRuntimeMetadata(string(provider.RuntimeNameGarden), ""), metricsCollector)

	// Workload meta + tagger
	metadataProvider := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		core.MockBundle(),
		hostnameimpl.MockModule(),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	fakeTagger := taggerfxmock.SetupFakeTagger(t)

	// Workload filter
	filterStore := workloadfilterfxmock.SetupMockFilter(t)
	filter := filterStore.GetContainerPausedFilters()

	// Finally, container provider
	return proccontainers.NewContainerProvider(metricsProvider, metadataProvider, filter, fakeTagger)
}

func procToWLMProc(proc *procutil.Process) *workloadmeta.Process {
	return &workloadmeta.Process{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindProcess,
			ID:   strconv.Itoa(int(proc.Pid)),
		},
		Name:           proc.Name,
		Pid:            proc.Pid,
		Ppid:           proc.Ppid,
		NsPid:          proc.NsPid,
		Cwd:            proc.Cwd,
		Exe:            proc.Exe,
		Comm:           proc.Comm,
		Cmdline:        proc.Cmdline,
		Uids:           proc.Uids,
		Gids:           proc.Gids,
		CreationTime:   time.UnixMilli(proc.Stats.CreateTime),
		Language:       proc.Language,
		InjectionState: workloadmeta.InjectionState(proc.InjectionState),
	}
}

// mockProcesses sets up process mocks for either WLM or probe-based collection
func mockProcesses(wlmEnabled bool, probe *mocks.Probe, wmeta workloadmetamock.Mock, processesByPid map[int32]*procutil.Process, statsByPid map[int32]*procutil.Stats) {
	if wlmEnabled {
		for _, p := range processesByPid {
			wmeta.Set(procToWLMProc(p))
		}
		probe.On("StatsForPIDs", mock.Anything, mock.Anything).Return(statsByPid, nil)
	} else {
		probe.On("ProcessesByPID", mock.Anything, mock.Anything).Return(processesByPid, nil)
	}
}

func TestProcessCheckDeferredNetworkID(t *testing.T) {
	for _, found := range []bool{true, false} {
		t.Run(fmt.Sprintf("found=%t", found), func(t *testing.T) {
			check, probe, wmeta := processCheckWithMocks(t)
			check.sysprobeClient = &http.Client{}
			calls := 0
			check.initializeNetworkID = check.deferredNetworkIDLookup(func(client *http.Client) (string, error) {
				calls++
				require.Same(t, check.sysprobeClient, client)
				if found {
					return "test-network", nil
				}
				return "", errors.New("metadata unavailable after retries")
			})
			require.Zero(t, calls, "creating the initializer must not query metadata")
			require.Empty(t, check.networkID)

			proc := checks.MakeProcessWithCreateTime(1, "example", time.Now().Unix())
			mockProcesses(check.WLMProcessCollectionEnabled(), probe, wmeta,
				map[int32]*procutil.Process{1: proc}, map[int32]*procutil.Stats{1: proc.Stats})
			first, err := check.Run(checks.GetTestGroupID(0), nil)
			require.NoError(t, err)
			require.Empty(t, first.Payloads()) // First sample establishes rates.
			require.Equal(t, 1, calls)
			second, err := check.Run(checks.GetTestGroupID(0), nil)
			require.NoError(t, err)
			require.Equal(t, 1, calls, "both successful and exhausted lookups are cached")
			require.NotEmpty(t, second.Payloads())
			for _, payload := range second.Payloads() {
				if found {
					require.Equal(t, "test-network", payload.(*model.CollectorProc).NetworkId)
				} else {
					require.Empty(t, payload.(*model.CollectorProc).NetworkId)
				}
			}
		})
	}
}

func TestProcessCheckStatusName(t *testing.T) {
	tests := []struct {
		name                     string
		processCollectionEnabled bool
		serviceDiscoveryEnabled  bool
		expected                 []string
	}{
		{name: "neither enabled", expected: []string{}},
		{name: "process collection enabled", processCollectionEnabled: true, expected: []string{checks.ProcessCheckName}},
		{name: "service discovery enabled", serviceDiscoveryEnabled: true, expected: []string{checks.ServiceDiscoveryCheckName}},
		{name: "both enabled", processCollectionEnabled: true, serviceDiscoveryEnabled: true, expected: []string{checks.ProcessCheckName, checks.ServiceDiscoveryCheckName}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			config := configmock.New(t)
			config.SetInTest("process_config.process_collection.enabled", tc.processCollectionEnabled)
			sysConfig := configmock.New(t)
			sysConfig.SetInTest("discovery.enabled", tc.serviceDiscoveryEnabled)
			check := &ProcessCheck{config: config, sysConfig: sysConfig}

			assert.Equal(t, tc.expected, check.StatusNames())
		})
	}
}

func TestProcessCheckFirstRunWithProbe(t *testing.T) {
	processCheck, probe, wmeta := processCheckWithMocks(t)

	now := time.Now().Unix()
	proc1 := checks.MakeProcessWithCreateTime(1, "git clone google.com", now)
	proc2 := checks.MakeProcessWithCreateTime(2, "mine-bitcoins -all -x", now+1)
	proc3 := checks.MakeProcessWithCreateTime(3, "foo --version", now+2)
	proc4 := checks.MakeProcessWithCreateTime(4, "foo -bar -bim", now+3)
	proc5 := checks.MakeProcessWithCreateTime(5, "datadog-process-agent --cfgpath datadog.conf", now+2)
	processesByPid := map[int32]*procutil.Process{1: proc1, 2: proc2, 3: proc3, 4: proc4, 5: proc5}
	statsByPid := map[int32]*procutil.Stats{
		1: proc1.Stats, 2: proc2.Stats, 3: proc3.Stats, 4: proc4.Stats, 5: proc5.Stats,
	}

	mockProcesses(processCheck.WLMProcessCollectionEnabled(), probe, wmeta, processesByPid, statsByPid)

	// The first run returns nothing because processes must be observed on two consecutive runs
	expected := checks.CombinedRunResult{}

	actual, err := processCheck.run(0, false)
	require.NoError(t, err)
	assert.Equal(t, expected, actual)
}

func TestProcessCheckSecondRunWithProbe(t *testing.T) {
	processCheck, probe, wmeta := processCheckWithMocks(t)

	now := time.Now().Unix()
	proc1 := checks.MakeProcessWithCreateTime(1, "git clone google.com", now)
	proc2 := checks.MakeProcessWithCreateTime(2, "mine-bitcoins -all -x", now+1)
	proc3 := checks.MakeProcessWithCreateTime(3, "foo --version", now+2)
	proc4 := checks.MakeProcessWithCreateTime(4, "foo -bar -bim", now+3)
	proc5 := checks.MakeProcessWithCreateTime(5, "datadog-process-agent --cfgpath datadog.conf", now+2)

	processesByPid := map[int32]*procutil.Process{1: proc1, 2: proc2, 3: proc3, 4: proc4, 5: proc5}
	statsByPid := map[int32]*procutil.Stats{
		1: proc1.Stats, 2: proc2.Stats, 3: proc3.Stats, 4: proc4.Stats, 5: proc5.Stats,
	}

	mockProcesses(processCheck.WLMProcessCollectionEnabled(), probe, wmeta, processesByPid, statsByPid)

	// The first run returns nothing because processes must be observed on two consecutive runs
	first, err := processCheck.run(0, false)
	require.NoError(t, err)
	assert.Equal(t, checks.CombinedRunResult{}, first)

	expected := []model.MessageBody{
		&model.CollectorProc{
			Processes: []*model.Process{makeProcessModel(t, proc1, []string{"process_context:git"})},
			GroupSize: int32(len(processesByPid)),
			Info:      processCheck.hostInfo.SystemInfo,
			Hints:     &model.CollectorProc_HintMask{HintMask: 0b1},
		},
		&model.CollectorProc{
			Processes: []*model.Process{makeProcessModel(t, proc2, []string{"process_context:mine-bitcoins"})},
			GroupSize: int32(len(processesByPid)),
			Info:      processCheck.hostInfo.SystemInfo,
			Hints:     &model.CollectorProc_HintMask{HintMask: 0b1},
		},
		&model.CollectorProc{
			Processes: []*model.Process{makeProcessModel(t, proc3, []string{"process_context:foo"})},
			GroupSize: int32(len(processesByPid)),
			Info:      processCheck.hostInfo.SystemInfo,
			Hints:     &model.CollectorProc_HintMask{HintMask: 0b1},
		},
		&model.CollectorProc{
			Processes: []*model.Process{makeProcessModel(t, proc4, []string{"process_context:foo"})},
			GroupSize: int32(len(processesByPid)),
			Info:      processCheck.hostInfo.SystemInfo,
			Hints:     &model.CollectorProc_HintMask{HintMask: 0b1},
		},
		&model.CollectorProc{
			Processes: []*model.Process{makeProcessModel(t, proc5, []string{"process_context:datadog-process-agent"})},
			GroupSize: int32(len(processesByPid)),
			Info:      processCheck.hostInfo.SystemInfo,
			Hints:     &model.CollectorProc_HintMask{HintMask: 0b1},
		},
	}
	actual, err := processCheck.run(0, false)
	require.NoError(t, err)
	assert.ElementsMatch(t, expected, actual.Payloads()) // ordering is not guaranteed
	assert.Nil(t, actual.RealtimePayloads())
}

func TestProcessCheckChunking(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		noChunking            bool
		expectedPayloadLength int
	}{
		{
			name:                  "Chunking",
			noChunking:            false,
			expectedPayloadLength: 5,
		},
		{
			name:                  "No chunking",
			noChunking:            true,
			expectedPayloadLength: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			processCheck, probe, wmeta := processCheckWithMocks(t)

			// Set small chunk size to force chunking behavior
			processCheck.maxBatchBytes = 0
			processCheck.maxBatchSize = 0

			// mock processes
			now := time.Now().Unix()
			proc1 := checks.MakeProcessWithCreateTime(1, "git clone google.com", now)
			proc2 := checks.MakeProcessWithCreateTime(2, "mine-bitcoins -all -x", now+1)
			proc3 := checks.MakeProcessWithCreateTime(3, "foo --version", now+2)
			proc4 := checks.MakeProcessWithCreateTime(4, "foo -bar -bim", now+3)
			proc5 := checks.MakeProcessWithCreateTime(5, "datadog-process-agent --cfgpath datadog.conf", now+2)

			processesByPid := map[int32]*procutil.Process{1: proc1, 2: proc2, 3: proc3, 4: proc4, 5: proc5}
			statsByPid := map[int32]*procutil.Stats{
				1: proc1.Stats, 2: proc2.Stats, 3: proc3.Stats, 4: proc4.Stats, 5: proc5.Stats,
			}
			mockProcesses(processCheck.WLMProcessCollectionEnabled(), probe, wmeta, processesByPid, statsByPid)

			// Test second check runs without error and has correct number of chunks
			processCheck.Run(checks.GetTestGroupID(0), checks.GetChunkingOption(tc.noChunking))
			actual, err := processCheck.Run(checks.GetTestGroupID(0), checks.GetChunkingOption(tc.noChunking))
			require.NoError(t, err)
			assert.Len(t, actual.Payloads(), tc.expectedPayloadLength)
		})
	}
}

func TestProcessCheckEmpty(t *testing.T) {
	processCheck, probe, wmeta := processCheckWithMocks(t)

	mockProcesses(processCheck.WLMProcessCollectionEnabled(), probe, wmeta, nil, nil)

	// The first run returns nothing because processes must be observed on two consecutive runs
	first, err := processCheck.run(0, false)
	require.NoError(t, err)
	assert.Equal(t, checks.CombinedRunResult{}, first)

	actual, err := processCheck.run(0, false)
	require.NoError(t, err)
	assert.Equal(t, checks.CombinedRunResult{}, actual)
}

func TestProcessCheckEmptyWithRealtime(t *testing.T) {
	processCheck, probe, wmeta := processCheckWithMocks(t)

	mockProcesses(processCheck.WLMProcessCollectionEnabled(), probe, wmeta, nil, nil)

	// The first run returns nothing because processes must be observed on two consecutive runs
	first, err := processCheck.run(0, true)
	require.NoError(t, err)
	assert.Equal(t, checks.CombinedRunResult{}, first)

	actual, err := processCheck.run(0, true)
	require.NoError(t, err)
	assert.Equal(t, checks.CombinedRunResult{}, actual)
}

func TestProcessCheckWithRealtime(t *testing.T) {
	processCheck, probe, wmeta := processCheckWithMocks(t)
	proc1 := checks.MakeProcess(1, "git clone google.com")
	proc2 := checks.MakeProcess(2, "mine-bitcoins -all -x")
	proc3 := checks.MakeProcess(3, "foo --version")
	proc4 := checks.MakeProcess(4, "foo -bar -bim")
	proc5 := checks.MakeProcess(5, "datadog-process-agent --cfgpath datadog.conf")

	processesByPid := map[int32]*procutil.Process{1: proc1, 2: proc2, 3: proc3, 4: proc4, 5: proc5}
	statsByPid := map[int32]*procutil.Stats{
		1: proc1.Stats, 2: proc2.Stats, 3: proc3.Stats, 4: proc4.Stats, 5: proc5.Stats,
	}

	mockProcesses(processCheck.WLMProcessCollectionEnabled(), probe, wmeta, processesByPid, statsByPid)

	// The first run returns nothing because processes must be observed on two consecutive runs
	first, err := processCheck.run(0, true)
	require.NoError(t, err)
	assert.Equal(t, checks.CombinedRunResult{}, first)

	expectedProcs := []model.MessageBody{
		&model.CollectorProc{
			Processes: []*model.Process{makeProcessModel(t, proc1, []string{"process_context:git"})},
			GroupSize: int32(len(processesByPid)),
			Info:      processCheck.hostInfo.SystemInfo,
			Hints:     &model.CollectorProc_HintMask{HintMask: 0b1},
		},
		&model.CollectorProc{
			Processes: []*model.Process{makeProcessModel(t, proc2, []string{"process_context:mine-bitcoins"})},
			GroupSize: int32(len(processesByPid)),
			Info:      processCheck.hostInfo.SystemInfo,
			Hints:     &model.CollectorProc_HintMask{HintMask: 0b1},
		},
		&model.CollectorProc{
			Processes: []*model.Process{makeProcessModel(t, proc3, []string{"process_context:foo"})},
			GroupSize: int32(len(processesByPid)),
			Info:      processCheck.hostInfo.SystemInfo,
			Hints:     &model.CollectorProc_HintMask{HintMask: 0b1},
		},
		&model.CollectorProc{
			Processes: []*model.Process{makeProcessModel(t, proc4, []string{"process_context:foo"})},
			GroupSize: int32(len(processesByPid)),
			Info:      processCheck.hostInfo.SystemInfo,
			Hints:     &model.CollectorProc_HintMask{HintMask: 0b1},
		},
		&model.CollectorProc{
			Processes: []*model.Process{makeProcessModel(t, proc5, []string{"process_context:datadog-process-agent"})},
			GroupSize: int32(len(processesByPid)),
			Info:      processCheck.hostInfo.SystemInfo,
			Hints:     &model.CollectorProc_HintMask{HintMask: 0b1},
		},
	}

	expectedStats := makeProcessStatModels(t, proc1, proc2, proc3, proc4, proc5)
	actual, err := processCheck.run(0, true)
	require.NoError(t, err)
	assert.ElementsMatch(t, expectedProcs, actual.Payloads()) // ordering is not guaranteed
	require.Len(t, actual.RealtimePayloads(), 1)
	rt := actual.RealtimePayloads()[0].(*model.CollectorRealTime)
	assert.ElementsMatch(t, expectedStats, rt.Stats)
	assert.Equal(t, int32(1), rt.GroupSize)
	assert.Equal(t, int32(len(processCheck.hostInfo.SystemInfo.Cpus)), rt.NumCpus)
}

func TestOnlyEnvConfigArgsScrubbingEnabled(t *testing.T) {
	cfg := configmock.New(t)

	t.Setenv("DD_CUSTOM_SENSITIVE_WORDS", "*password*,consul_token,*api_key")

	scrubber := procutil.NewDefaultDataScrubber()
	checks.InitScrubber(cfg, scrubber)

	assert.True(t, scrubber.Enabled)

	cases := []struct {
		cmdline       []string
		parsedCmdline []string
	}{
		{
			[]string{"spidly", "--mypasswords=123,456", "consul_token", "1234", "--dd_api_key=1234"},
			[]string{"spidly", "--mypasswords=********", "consul_token", "********", "--dd_api_key=********"},
		},
	}

	for i := range cases {
		cases[i].cmdline, _ = scrubber.ScrubCommand(cases[i].cmdline)
		assert.Equal(t, cases[i].parsedCmdline, cases[i].cmdline)
	}
}

func TestOnlyEnvConfigArgsScrubbingDisabled(t *testing.T) {
	cfg := configmock.New(t)

	t.Setenv("DD_SCRUB_ARGS", "false")
	t.Setenv("DD_CUSTOM_SENSITIVE_WORDS", "*password*,consul_token,*api_key")

	scrubber := procutil.NewDefaultDataScrubber()
	checks.InitScrubber(cfg, scrubber)

	assert.False(t, scrubber.Enabled)

	cases := []struct {
		cmdline       []string
		parsedCmdline []string
	}{
		{
			[]string{"spidly", "--mypasswords=123,456", "consul_token", "1234", "--dd_api_key=1234"},
			[]string{"spidly", "--mypasswords=123,456", "consul_token", "1234", "--dd_api_key=1234"},
		},
	}

	for i := range cases {
		fp := &procutil.Process{Cmdline: cases[i].cmdline}
		cases[i].cmdline = scrubber.ScrubProcessCommand(fp)
		assert.Equal(t, cases[i].parsedCmdline, cases[i].cmdline)
	}
}

func TestDisallowList(t *testing.T) {
	testDisallowList := []string{
		"^getty",
		"^acpid",
		"^atd",
		"^upstart-udev-bridge",
		"^upstart-socket-bridge",
		"^upstart-file-bridge",
		"^dhclient",
		"^dhclient3",
		"^rpc",
		"^dbus-daemon",
		"udevd",
		"^/sbin/",
		"^/usr/sbin/",
		"^/var/ossec/bin/ossec",
		"^rsyslogd",
		"^whoopsie$",
		"^cron$",
		"^CRON$",
		"^/usr/lib/postfix/master$",
		"^qmgr",
		"^pickup",
		"^sleep",
		"^/lib/systemd/systemd-logind$",
		"^/usr/local/bin/goshe dnsmasq$",
	}
	disallowList := make([]*regexp.Regexp, 0, len(testDisallowList))
	for _, b := range testDisallowList {
		r, err := regexp.Compile(b)
		if err == nil {
			disallowList = append(disallowList, r)
		}
	}
	cases := []struct {
		cmdline        []string
		disallowListed bool
	}{
		{[]string{"getty", "-foo", "-bar"}, true},
		{[]string{"rpcbind", "-x"}, true},
		{[]string{"my-rpc-app", "-config foo.ini"}, false},
		{[]string{"rpc.statd", "-L"}, true},
		{[]string{"/usr/sbin/irqbalance"}, true},
	}

	for _, c := range cases {
		assert.Equal(t, c.disallowListed, isDisallowListed(c.cmdline, disallowList),
			fmt.Sprintf("Case %v failed", c))
	}
}

func TestProcessCheckHints(t *testing.T) {
	processCheck, probe, wmeta := processCheckWithMocks(t)

	now := time.Now().Unix()
	proc1 := checks.MakeProcessWithCreateTime(1, "git clone google.com", now)
	processesByPid := map[int32]*procutil.Process{1: proc1}
	statsByPid := map[int32]*procutil.Stats{1: proc1.Stats}

	mockProcesses(processCheck.WLMProcessCollectionEnabled(), probe, wmeta, processesByPid, statsByPid)

	// The first run returns nothing because processes must be observed on two consecutive runs
	first, err := processCheck.run(0, false)
	require.NoError(t, err)
	assert.Equal(t, checks.CombinedRunResult{}, first)

	expected := []model.MessageBody{
		&model.CollectorProc{
			Processes: []*model.Process{makeProcessModel(t, proc1, []string{"process_context:git"})},
			GroupSize: int32(len(processesByPid)),
			Info:      processCheck.hostInfo.SystemInfo,
			Hints:     &model.CollectorProc_HintMask{HintMask: 0b1},
		},
	}
	actual, err := processCheck.run(0, false)
	require.NoError(t, err)
	assert.ElementsMatch(t, expected, actual.Payloads()) // ordering is not guaranteed
	assert.Nil(t, actual.RealtimePayloads())

	expectedUnspecified := []model.MessageBody{
		&model.CollectorProc{
			Processes: []*model.Process{makeProcessModel(t, proc1, []string{"process_context:git"})},
			GroupSize: int32(len(processesByPid)),
			Info:      processCheck.hostInfo.SystemInfo,
			Hints:     &model.CollectorProc_HintMask{HintMask: 0},
		},
	}

	actual, err = processCheck.run(0, false)
	require.NoError(t, err)
	assert.ElementsMatch(t, expectedUnspecified, actual.Payloads()) // ordering is not guaranteed
	assert.Nil(t, actual.RealtimePayloads())

	expectedDiscovery := []model.MessageBody{
		&model.CollectorProc{
			Processes: []*model.Process{makeProcessModel(t, proc1, []string{"process_context:git"})},
			GroupSize: int32(len(processesByPid)),
			Info:      processCheck.hostInfo.SystemInfo,
			Hints:     &model.CollectorProc_HintMask{HintMask: 0b1},
		},
	}

	actual, err = processCheck.run(0, false)
	require.NoError(t, err)
	assert.ElementsMatch(t, expectedDiscovery, actual.Payloads()) // ordering is not guaranteed
}

func TestProcessWithNoCommandline(t *testing.T) {
	var procMap = map[int32]*procutil.Process{
		1: checks.MakeProcess(1, ""),
	}
	procMap[1].Cmdline = nil
	procMap[1].Exe = "datadog-process-agent --cfgpath datadog.conf"

	now := time.Now()
	lastRun := time.Now().Add(-5 * time.Second)
	syst1, syst2 := cpu.TimesStat{}, cpu.TimesStat{}

	var disallowList []*regexp.Regexp
	serviceExtractorEnabled := true
	useWindowsServiceName := true
	useImprovedAlgorithm := false
	serviceExtractor := parser.NewServiceExtractor(serviceExtractorEnabled, useWindowsServiceName, useImprovedAlgorithm)
	taggerMock := fxutil.Test[taggermock.Mock](t, core.MockBundle(), hostnameimpl.MockModule(), taggerfxmock.MockModule(), workloadmetafxmock.MockModule(workloadmeta.NewParams()))
	procs := fmtProcesses(procutil.NewDefaultDataScrubber(), disallowList, procMap, procMap, nil, syst2, syst1, lastRun, nil, nil, false, false, serviceExtractor, nil, taggerMock, now)
	assert.Len(t, procs, 1)

	require.Len(t, procs[""], 1)
	proc := procs[""][0]
	assert.Equal(t, procMap[1].Exe, proc.Command.Exe)
	assert.Empty(t, proc.Command.Args)
}

func TestProcessCheckObservationTimestamps(t *testing.T) {
	standard := checks.RunOptions{RunStandard: true}
	combined := checks.RunOptions{RunStandard: true, RunRealtime: true}
	realtime := checks.RunOptions{RunRealtime: true}
	for _, tc := range []struct {
		name string
		runs []checks.RunOptions
	}{
		{"standard", []checks.RunOptions{standard, standard}},
		{"combined", []checks.RunOptions{combined, combined}},
		{"dedicated realtime", []checks.RunOptions{realtime, realtime}},
		{"alternating realtime", []checks.RunOptions{combined, realtime, combined}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check, probe, wmeta := processCheckWithMocks(t)
			clk := check.clock.(*clock.Mock)
			start := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
			var observationTime time.Time
			collectionDelay := func(observed time.Time) {
				assert.Equal(t, observationTime, observed, "probe and rate calculation must use the same timestamp")
				clk.Add(5 * time.Second)
			}
			const pid int32 = 100
			check.lastPIDs = []int32{pid}
			current := checks.MakeProcessWithCreateTime(pid, "parent", 1000)
			var needsStandard, needsDedicatedRealtime bool
			for _, options := range tc.runs {
				needsStandard = needsStandard || options.RunStandard
				needsDedicatedRealtime = needsDedicatedRealtime || !options.RunStandard && options.RunRealtime
			}
			if check.WLMProcessCollectionEnabled() {
				wmeta.Set(procToWLMProc(current))
			} else if needsStandard {
				probe.On("ProcessesByPID", mock.Anything, true).Return(func(observed time.Time, _ bool) (map[int32]*procutil.Process, error) {
					collectionDelay(observed)
					return map[int32]*procutil.Process{pid: current}, nil
				})
			}
			if check.WLMProcessCollectionEnabled() || needsDedicatedRealtime {
				probe.On("StatsForPIDs", []int32{pid}, mock.Anything).Return(func(_ []int32, observed time.Time) (map[int32]*procutil.Stats, error) {
					collectionDelay(observed)
					return map[int32]*procutil.Stats{pid: current.Stats}, nil
				})
			}

			for i, options := range tc.runs {
				observationTime = start.Add(time.Duration(i) * 10 * time.Second)
				clk.Set(observationTime)
				current = checks.MakeProcessWithCreateTime(pid, "parent", 1000)
				n := int64(i + 1)
				current.Stats.IOStat = &procutil.IOCountersStat{ReadCount: 100 * n, WriteCount: 200 * n, ReadBytes: 1000 * n, WriteBytes: 2000 * n}
				result, err := check.Run(func() int32 { return 0 }, &options)
				require.NoError(t, err)
				assert.Equal(t, observationTime.Add(5*time.Second), clk.Now())
				if options.RunStandard {
					assert.Equal(t, observationTime, check.lastRun)
				}
				if options.RunRealtime {
					assert.Equal(t, observationTime, check.realtimeLastRun)
				}
				if i == 0 {
					assert.Equal(t, checks.CombinedRunResult{}, result)
					continue
				}
				wantIO := &model.IOStat{ReadRate: 10, WriteRate: 20, ReadBytesRate: 100, WriteBytesRate: 200}
				if options.RunStandard {
					require.Len(t, result.Payloads(), 1)
					payload := result.Payloads()[0].(*model.CollectorProc)
					require.Len(t, payload.Processes, 1)
					assert.Equal(t, wantIO, payload.Processes[0].IoStat)
				}
				if options.RunRealtime {
					require.Len(t, result.RealtimePayloads(), 1)
					payload := result.RealtimePayloads()[0].(*model.CollectorRealTime)
					require.Len(t, payload.Stats, 1)
					assert.Equal(t, wantIO, payload.Stats[0].IoStat)
				}
			}
		})
	}
}

func BenchmarkProcessCheck(b *testing.B) {
	testingT := &testing.T{}
	processCheck, probe, wmeta := processCheckWithMocks(testingT)

	now := time.Now().Unix()
	proc1 := checks.MakeProcessWithCreateTime(1, "git clone google.com", now)
	proc2 := checks.MakeProcessWithCreateTime(2, "mine-bitcoins -all -x", now+1)
	proc3 := checks.MakeProcessWithCreateTime(3, "foo --version", now+2)
	proc4 := checks.MakeProcessWithCreateTime(4, "foo -bar -bim", now+3)
	proc5 := checks.MakeProcessWithCreateTime(5, "datadog-process-agent --cfgpath datadog.conf", now+2)
	processesByPid := map[int32]*procutil.Process{1: proc1, 2: proc2, 3: proc3, 4: proc4, 5: proc5}
	statsByPid := map[int32]*procutil.Stats{
		1: proc1.Stats, 2: proc2.Stats, 3: proc3.Stats, 4: proc4.Stats, 5: proc5.Stats,
	}

	mockProcesses(processCheck.WLMProcessCollectionEnabled(), probe, wmeta, processesByPid, statsByPid)

	for n := 0; n < b.N; n++ {
		_, err := processCheck.run(0, false)
		require.NoError(b, err)
	}
}

type gpuTagsSubscriber map[int32][]string

func (s gpuTagsSubscriber) GetGPUTags() map[int32][]string {
	return s
}

func TestProcessCheckZombieConfigControlsAggregation(t *testing.T) {
	for _, tc := range []struct {
		ignoreZombies, enableAllZombies, collectRealtime bool
		wantNonGPUZombie                                 bool
	}{
		{
			ignoreZombies:    false,
			enableAllZombies: false,
			collectRealtime:  false,
			wantNonGPUZombie: false,
		},
		{
			ignoreZombies:    true,
			enableAllZombies: false,
			collectRealtime:  false,
			wantNonGPUZombie: false,
		},
		{
			ignoreZombies:    false,
			enableAllZombies: false,
			collectRealtime:  true,
			wantNonGPUZombie: false,
		},
		{
			ignoreZombies:    true,
			enableAllZombies: false,
			collectRealtime:  true,
			wantNonGPUZombie: false,
		},
		{
			ignoreZombies:    false,
			enableAllZombies: true,
			collectRealtime:  false,
			wantNonGPUZombie: true,
		},
		{
			ignoreZombies:    true,
			enableAllZombies: true,
			collectRealtime:  false,
			wantNonGPUZombie: false,
		},
		{
			ignoreZombies:    false,
			enableAllZombies: true,
			collectRealtime:  true,
			wantNonGPUZombie: true,
		},
		{
			ignoreZombies:    true,
			enableAllZombies: true,
			collectRealtime:  true,
			wantNonGPUZombie: false,
		},
	} {
		t.Run(fmt.Sprintf("ignore_zombies=%t/enable_all_zombies=%t/realtime=%t", tc.ignoreZombies, tc.enableAllZombies, tc.collectRealtime), func(t *testing.T) {
			processCheck, probe, wmeta := processCheckWithMocks(t)
			cfg := configmock.New(t)
			cfg.SetInTest(configIgnoreZombies, tc.ignoreZombies)
			cfg.SetInTest(configEnableAllZombies, tc.enableAllZombies)
			processCheck.config = cfg
			processCheck.loadZombieConfig()

			now := processCheck.clock.Now().UnixMilli()
			parent := checks.MakeProcessWithCreateTime(1, "parent", now)
			zombie1 := checks.MakeProcessWithCreateTime(2, "zombie-1", now+1)
			zombie1.Ppid = parent.Pid
			zombie1.Stats.Status = "Z"
			zombie2 := checks.MakeProcessWithCreateTime(3, "zombie-2", now+2)
			zombie2.Ppid = parent.Pid
			zombie2.Stats.Status = "Z"
			emptyTaggedZombie := checks.MakeProcessWithCreateTime(4, "empty-tagged-zombie", now+3)
			emptyTaggedZombie.Ppid = parent.Pid
			emptyTaggedZombie.Stats.Status = "Z"
			processCheck.gpuSubscriber = gpuTagsSubscriber{
				zombie1.Pid:           {"gpu_uuid:gpu-1"},
				emptyTaggedZombie.Pid: {},
			}
			processesByPID := map[int32]*procutil.Process{1: parent, 2: zombie1, 3: zombie2, 4: emptyTaggedZombie}
			statsByPID := map[int32]*procutil.Stats{1: parent.Stats, 2: zombie1.Stats, 3: zombie2.Stats, 4: emptyTaggedZombie.Stats}
			mockProcesses(processCheck.WLMProcessCollectionEnabled(), probe, wmeta, processesByPID, statsByPID)

			wantPIDs := []int32{parent.Pid}
			wantSubmittedPIDs := []int32{parent.Pid}
			var wantRealtimeState map[int32]*procutil.Stats
			if !tc.ignoreZombies {
				wantPIDs = append(wantPIDs, zombie1.Pid, zombie2.Pid, emptyTaggedZombie.Pid)
				wantSubmittedPIDs = append(wantSubmittedPIDs, zombie1.Pid, emptyTaggedZombie.Pid)
			}
			if tc.wantNonGPUZombie {
				wantSubmittedPIDs = append(wantSubmittedPIDs, zombie2.Pid)
			}
			if tc.collectRealtime {
				wantRealtimeState = map[int32]*procutil.Stats{parent.Pid: parent.Stats}
				if !tc.ignoreZombies {
					wantRealtimeState[zombie1.Pid] = zombie1.Stats
					wantRealtimeState[zombie2.Pid] = zombie2.Stats
					wantRealtimeState[emptyTaggedZombie.Pid] = emptyTaggedZombie.Stats
				}
			}
			first, err := processCheck.run(0, tc.collectRealtime)
			require.NoError(t, err)
			assert.Equal(t, checks.CombinedRunResult{}, first)
			assert.ElementsMatch(t, wantPIDs, processCheck.lastPIDs)
			assert.Equal(t, wantRealtimeState, processCheck.realtimeLastProcs)

			processCheck.clock.(*clock.Mock).Add(10 * time.Second)
			actual, err := processCheck.run(0, tc.collectRealtime)
			require.NoError(t, err)
			require.NotEmpty(t, actual.Payloads())
			var payloadProcesses []*model.Process
			for _, body := range actual.Payloads() {
				payload := body.(*model.CollectorProc)
				payloadProcesses = append(payloadProcesses, payload.Processes...)
			}
			require.Len(t, payloadProcesses, len(wantSubmittedPIDs))
			payloadByPID := make(map[int32]*model.Process, len(payloadProcesses))
			for _, process := range payloadProcesses {
				payloadByPID[process.Pid] = process
			}
			parentProcess := payloadByPID[parent.Pid]
			require.NotNil(t, parentProcess)
			assert.Equal(t, !tc.ignoreZombies, parentProcess.HasZombieAggregation)
			wantZombieCount := uint32(3)
			if tc.ignoreZombies {
				wantZombieCount = 0
			}
			assert.Equal(t, wantZombieCount, parentProcess.ZombieChildrenCount)
			assert.Zero(t, parentProcess.ZombieNetRate)
			if tc.wantNonGPUZombie {
				require.NotNil(t, payloadByPID[zombie2.Pid])
				assert.Equal(t, model.ProcessState_Z, payloadByPID[zombie2.Pid].State)
				assert.Empty(t, payloadByPID[zombie2.Pid].Tags)
			} else {
				assert.NotContains(t, payloadByPID, zombie2.Pid)
			}
			if !tc.ignoreZombies {
				require.NotNil(t, payloadByPID[zombie1.Pid])
				require.NotNil(t, payloadByPID[emptyTaggedZombie.Pid])
				assert.Equal(t, model.ProcessState_Z, payloadByPID[zombie1.Pid].State)
				assert.Equal(t, model.ProcessState_Z, payloadByPID[emptyTaggedZombie.Pid].State)
				assert.Contains(t, payloadByPID[zombie1.Pid].Tags, "gpu_uuid:gpu-1")
			}
			assert.Equal(t, wantRealtimeState, processCheck.realtimeLastProcs)

			if !tc.collectRealtime {
				assert.Empty(t, actual.RealtimePayloads())
				return
			}
			require.Len(t, actual.RealtimePayloads(), 1)
			realtimePayload := actual.RealtimePayloads()[0].(*model.CollectorRealTime)
			require.Len(t, realtimePayload.Stats, len(wantSubmittedPIDs))
			realtimeByPID := make(map[int32]*model.ProcessStat, len(realtimePayload.Stats))
			for _, stats := range realtimePayload.Stats {
				realtimeByPID[stats.Pid] = stats
			}
			require.NotNil(t, realtimeByPID[parent.Pid])
			assert.NotEqual(t, model.ProcessState_Z, realtimeByPID[parent.Pid].ProcessState)
			if tc.wantNonGPUZombie {
				require.NotNil(t, realtimeByPID[zombie2.Pid])
				assert.Equal(t, model.ProcessState_Z, realtimeByPID[zombie2.Pid].ProcessState)
			} else {
				assert.NotContains(t, realtimeByPID, zombie2.Pid)
			}
			if !tc.ignoreZombies {
				require.NotNil(t, realtimeByPID[zombie1.Pid])
				require.NotNil(t, realtimeByPID[emptyTaggedZombie.Pid])
				assert.Equal(t, model.ProcessState_Z, realtimeByPID[zombie1.Pid].ProcessState)
				assert.Equal(t, model.ProcessState_Z, realtimeByPID[emptyTaggedZombie.Pid].ProcessState)
			}
		})
	}
}

func TestAggregateZombiesByParent(t *testing.T) {
	const intervalSeconds = 10
	lastRun := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	now := lastRun.Add(intervalSeconds * time.Second)

	process := func(pid, ppid int32, status string, createTime int64) *procutil.Process {
		return &procutil.Process{
			Pid:     pid,
			Ppid:    ppid,
			Cmdline: []string{fmt.Sprintf("process-%d", pid)},
			Stats:   &procutil.Stats{Status: status, CreateTime: createTime},
		}
	}
	newCheck := func(previous map[int32]*procutil.Process) *ProcessCheck {
		return &ProcessCheck{
			lastRun:   lastRun,
			lastProcs: previous,
		}
	}

	t.Run("counts creations and reapings", func(t *testing.T) {
		previous := map[int32]*procutil.Process{
			100: process(100, 1, "S", 1000),
			200: process(200, 100, "Z", 2000),
		}
		check := newCheck(previous)
		current := map[int32]*procutil.Process{
			100: process(100, 1, "S", 1000),
			201: process(201, 100, "Z", 2010),
			202: process(202, 100, "Z", 2020),
		}

		got := check.aggregateZombiesByParent(current, now)
		require.Contains(t, got, int32(100))
		assert.Equal(t, uint32(2), got[100].count)
		assert.InDelta(t, 1.0/intervalSeconds, got[100].netRate, 1e-9)
	})

	t.Run("persistent zombie is not a new creation after scrubbing", func(t *testing.T) {
		previousParent := checks.MakeProcessWithCreateTime(100, "parent --password=********", 1000)
		previousZombie := checks.MakeProcessWithCreateTime(200, "zombie --password=********", 2000)
		previousZombie.Ppid = previousParent.Pid
		previousZombie.Stats.Status = "Z"
		previous := map[int32]*procutil.Process{100: previousParent, 200: previousZombie}
		check := newCheck(previous)

		currentParent := checks.MakeProcessWithCreateTime(100, "parent --password=secret", 1000)
		currentZombie := checks.MakeProcessWithCreateTime(200, "zombie --password=secret", 2000)
		currentZombie.Ppid = currentParent.Pid
		currentZombie.Stats.Status = "Z"
		current := map[int32]*procutil.Process{100: currentParent, 200: currentZombie}

		got := check.aggregateZombiesByParent(current, now)
		assert.Equal(t, uint32(1), got[100].count)
		assert.Zero(t, got[100].netRate)
	})

	t.Run("zombie PID reuse is a reap and a creation", func(t *testing.T) {
		previous := map[int32]*procutil.Process{
			100: process(100, 1, "S", 1000),
			101: process(101, 1, "S", 1010),
			200: process(200, 100, "Z", 2000),
		}
		check := newCheck(previous)
		current := map[int32]*procutil.Process{
			100: process(100, 1, "S", 1000),
			101: process(101, 1, "S", 1010),
			200: process(200, 101, "Z", 3000),
		}

		got := check.aggregateZombiesByParent(current, now)
		assert.Equal(t, uint32(0), got[100].count)
		assert.InDelta(t, -1.0/intervalSeconds, got[100].netRate, 1e-9)
		assert.Equal(t, uint32(1), got[101].count)
		assert.InDelta(t, 1.0/intervalSeconds, got[101].netRate, 1e-9)
	})

	t.Run("reaping uses parent start time after scrubbing", func(t *testing.T) {
		previousParent := checks.MakeProcessWithCreateTime(100, "parent --password=********", 1000)
		previousZombie := process(200, 100, "Z", 2000)
		previous := map[int32]*procutil.Process{100: previousParent, 200: previousZombie}
		check := newCheck(previous)

		currentParent := checks.MakeProcessWithCreateTime(100, "parent --password=secret", 1000)
		current := map[int32]*procutil.Process{100: currentParent}
		got := check.aggregateZombiesByParent(current, now)
		require.Contains(t, got, int32(100))
		assert.InDelta(t, -1.0/intervalSeconds, got[100].netRate, 1e-9)
	})

	t.Run("changed parent command does not affect reaping", func(t *testing.T) {
		previousParent := checks.MakeProcessWithCreateTime(100, "parent --password=old", 1000)
		previousZombie := process(200, 100, "Z", 2000)
		previous := map[int32]*procutil.Process{100: previousParent, 200: previousZombie}
		check := newCheck(previous)

		currentParent := checks.MakeProcessWithCreateTime(100, "parent --password=new", 1000)
		current := map[int32]*procutil.Process{100: currentParent}

		got := check.aggregateZombiesByParent(current, now)
		require.Contains(t, got, int32(100))
		assert.InDelta(t, -1.0/intervalSeconds, got[100].netRate, 1e-9)
	})

	t.Run("reaping is not attributed to a reused parent PID", func(t *testing.T) {
		check := newCheck(map[int32]*procutil.Process{
			100: process(100, 1, "S", 1000),
			200: process(200, 100, "Z", 2000),
		})
		current := map[int32]*procutil.Process{
			100: process(100, 1, "S", 3000),
		}

		got := check.aggregateZombiesByParent(current, now)
		assert.Nil(t, got)
	})

	t.Run("reaping is not attributed to a missing parent", func(t *testing.T) {
		check := newCheck(map[int32]*procutil.Process{
			100: process(100, 1, "S", 1000),
			200: process(200, 100, "Z", 2000),
		})

		got := check.aggregateZombiesByParent(nil, now)
		assert.Nil(t, got)
	})

	t.Run("nil processes and stats are ignored", func(t *testing.T) {
		check := newCheck(map[int32]*procutil.Process{100: {Pid: 100}, 101: nil})
		current := map[int32]*procutil.Process{100: {Pid: 100}, 101: nil}
		got := check.aggregateZombiesByParent(current, now)
		assert.Nil(t, got)
	})
}

func TestProcessContextCollection(t *testing.T) {
	processCheck, probe, wmeta := processCheckWithMocks(t)
	now := time.Now().Unix()
	proc1 := checks.MakeProcessWithCreateTime(1, "/bin/bash/usr/local/bin/cilium-agent-bpf-map-metrics.sh", now)
	processesByPid := map[int32]*procutil.Process{1: proc1}
	statsByPid := map[int32]*procutil.Stats{1: proc1.Stats}
	mockProcesses(processCheck.WLMProcessCollectionEnabled(), probe, wmeta, processesByPid, statsByPid)
	first, err := processCheck.run(0, false)
	require.NoError(t, err)
	assert.Equal(t, checks.CombinedRunResult{}, first)

	expected := []model.MessageBody{
		&model.CollectorProc{
			Processes: []*model.Process{makeProcessModel(t, proc1, []string{"process_context:cilium-agent-bpf-map-metrics"})},
			GroupSize: int32(len(processesByPid)),
			Info:      processCheck.hostInfo.SystemInfo,
			Hints:     &model.CollectorProc_HintMask{HintMask: 0b1},
		},
	}

	actual, err := processCheck.run(0, false)
	require.NoError(t, err)
	assert.ElementsMatch(t, expected, actual.Payloads())
}

func TestProcessTaggerIntegration(t *testing.T) {
	now := time.Now()
	lastRun := now.Add(-5 * time.Second)
	syst1, syst2 := cpu.TimesStat{}, cpu.TimesStat{}

	// Create test processes using the proper helper function
	proc1 := checks.MakeProcessWithCreateTime(1234, "test-process --config server.conf", now.Unix())
	proc2 := checks.MakeProcessWithCreateTime(5678, "another-process --worker", now.Unix())
	proc3 := checks.MakeProcessWithCreateTime(9101, "yet-another-process --worker", now.Unix())

	procs := map[int32]*procutil.Process{
		1234: proc1,
		5678: proc2,
		9101: proc3,
	}

	// Create tagger mock and configure it to return specific tags for our test processes
	taggerMock := fxutil.Test[taggermock.Mock](t, core.MockBundle(), hostnameimpl.MockModule(), taggerfxmock.MockModule(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()))

	// Set up expected tags for process 1234
	proc1Tags := []string{"service:web-server", "env:production", "team:backend"}
	taggerMock.SetTags(taggertypes.NewEntityID(taggertypes.Process, "1234"), "test-source", nil, nil, proc1Tags, nil)

	// Set up expected tags for process 5678 (empty tags to test that case)
	taggerMock.SetTags(taggertypes.NewEntityID(taggertypes.Process, "5678"), "test-source", nil, nil, []string{}, nil)

	// Create service extractor
	serviceExtractorEnabled := true
	useWindowsServiceName := false
	useImprovedAlgorithm := false
	serviceExtractor := parser.NewServiceExtractor(serviceExtractorEnabled, useWindowsServiceName, useImprovedAlgorithm)

	// Call fmtProcesses with the tagger
	procsByCtr := fmtProcesses(
		procutil.NewDefaultDataScrubber(),
		nil, // no disallow list
		procs,
		procs,
		nil, // no container mapping
		syst2,
		syst1,
		lastRun,
		nil,   // no lookup probe
		nil,   // no zombie aggregates
		false, // zombies are not ignored
		false, // non-GPU zombies are not submitted individually
		serviceExtractor,
		nil, // no GPU tags
		taggerMock,
		now,
	)

	// Verify that we have processes in the result
	require.Contains(t, procsByCtr, "", "Expected non-container processes")
	processes := procsByCtr[""]
	require.Len(t, processes, 3, "Expected 3 processes")

	// Find the processes by PID and verify their tags
	var proc1234, proc5678, proc9101 *model.Process
	for _, p := range processes {
		switch p.Pid {
		case 1234:
			proc1234 = p
		case 5678:
			proc5678 = p
		case 9101:
			proc9101 = p
		}
	}

	require.NotNil(t, proc1234, "Process 1234 should be found")
	require.NotNil(t, proc5678, "Process 5678 should be found")
	require.NotNil(t, proc9101, "Process 9101 should be found")

	// Verify that process 1234 has the expected tags from tagger
	assert.Contains(t, proc1234.Tags, "service:web-server", "Process 1234 should have service tag from tagger")
	assert.Contains(t, proc1234.Tags, "env:production", "Process 1234 should have env tag from tagger")
	assert.Contains(t, proc1234.Tags, "team:backend", "Process 1234 should have team tag from tagger")

	// Verify that process 5678 has no tags (empty tags from tagger)
	assert.Empty(t, proc5678.Tags, "Process 5678 should have no tags")

	// Verify that process 9101 has no tags (no tags in tagger)
	assert.Empty(t, proc9101.Tags, "Process 9101 should have no tags")
}
