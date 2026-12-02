// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build cel && test

package containers

import (
	"context"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/DataDog/datadog-agent/comp/core"
	"github.com/DataDog/datadog-agent/comp/core/config"
	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadfilterimpl "github.com/DataDog/datadog-agent/comp/core/workloadfilter/impl"
	"github.com/DataDog/datadog-agent/comp/core/workloadfilter/remoteimpl"
	workloadfilterserver "github.com/DataDog/datadog-agent/comp/core/workloadfilter/server"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	metricsmock "github.com/DataDog/datadog-agent/pkg/util/containers/metrics/mock"
	"github.com/DataDog/datadog-agent/pkg/util/containers/metrics/provider"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	grpcutil "github.com/DataDog/datadog-agent/pkg/util/grpc"
)

// TestRemoteWorkloadFilterContainers checks which containers the process agent reports, and which containers it links
// processes to, under the workload exclusion settings of the process and containers e2e tests. The process agent is
// built without CEL, so its workload filter (remoteimpl) has the core agent evaluate the CEL rules over the IPC gRPC API,
// while it evaluates the legacy ones itself. Both sides are real: the core agent workload filter behind its gRPC
// handler, with mutual TLS, and the process agent remote filter used by its container provider, over a loopback TCP
// connection. They read the same configuration, like the agents read the same datadog.yaml.
func TestRemoteWorkloadFilterContainers(t *testing.T) {
	const celGlobalExclude = `[{"products": ["global"], "rules": {"containers": [
		"container.name == \"redis\"",
		"container.pod.namespace == \"filtered-ns\"",
		"container.pod.labels[\"app\"] == \"redis\""
	]}}]`
	const celMetricsExclude = `[{"products":["metrics"],"rules":{"containers":["container.name.matches('nginx')"]}}]`
	const legacyExclude = "kube_namespace:filtered-ns name:redis*"

	scenarios := []struct {
		name string
		env  map[string]string
		// stopCoreAgent stops the core agent before the process agent collects the containers
		stopCoreAgent bool
		expected      []string
		// remote is whether the process agent asks the core agent to evaluate the containers
		remote bool
	}{
		{
			name:     "reports every container without exclusions",
			expected: []string{"default/redis", "filtered-ns/nginx", "workload-nginx/nginx", "workload-stress/stress-ng"},
		},
		{
			// test/new-e2e/tests/process/config/helm-template.tmpl
			name:     "CEL metrics exclusion of the process e2e test",
			env:      map[string]string{"DD_CEL_WORKLOAD_EXCLUDE": celMetricsExclude},
			expected: []string{"default/redis", "workload-stress/stress-ng"},
			remote:   true,
		},
		{
			// test/new-e2e/tests/containers/fixtures/datadog-agent-cel-exclude.yml
			name:     "CEL global exclusion of the containers e2e test",
			env:      map[string]string{"DD_CEL_WORKLOAD_EXCLUDE": celGlobalExclude},
			expected: []string{"workload-nginx/nginx", "workload-stress/stress-ng"},
			remote:   true,
		},
		{
			// test/new-e2e/tests/containers/fixtures/datadog-agent-legacy-exclude.yml
			name:     "legacy exclusion of the containers e2e test, evaluated by the process agent",
			env:      map[string]string{"DD_CONTAINER_EXCLUDE": legacyExclude},
			expected: []string{"workload-nginx/nginx", "workload-stress/stress-ng"},
		},
		{
			name:     "legacy and CEL exclusions together",
			env:      map[string]string{"DD_CONTAINER_EXCLUDE": legacyExclude, "DD_CEL_WORKLOAD_EXCLUDE": celMetricsExclude},
			expected: []string{"workload-stress/stress-ng"},
			remote:   true,
		},
		{
			name:          "excludes every container while the core agent is unreachable",
			env:           map[string]string{"DD_CEL_WORKLOAD_EXCLUDE": celMetricsExclude},
			stopCoreAgent: true,
			expected:      []string{},
			remote:        true,
		},
	}

	for _, tt := range scenarios {
		t.Run(tt.name, func(t *testing.T) {
			setScenarioEnv(t, tt.env)
			env := newRemoteFilterEnv(t)
			env.addContainer("workload-nginx", "nginx", nil)
			env.addContainer("workload-stress", "stress-ng", nil)
			env.addContainer("filtered-ns", "nginx", nil)
			env.addContainer("default", "redis", map[string]string{"app": "redis"})
			if tt.stopCoreAgent {
				env.stopCoreAgent()
			}

			reported, linked := env.collect()
			assert.ElementsMatch(t, tt.expected, reported, "reported containers")
			assert.ElementsMatch(t, tt.expected, linked, "containers the processes are linked to")
			if !tt.remote {
				assert.Zero(t, env.coreAgent.evaluations.Load(), "the core agent must not be asked")
				return
			}
			if tt.stopCoreAgent {
				return
			}
			evaluations := env.coreAgent.evaluations.Load()
			assert.Positive(t, evaluations, "the core agent must evaluate the CEL rules")
			// the process agent caches the results of the core agent
			reported, _ = env.collect()
			assert.ElementsMatch(t, tt.expected, reported)
			assert.Equal(t, evaluations, env.coreAgent.evaluations.Load(), "the results must come from the cache")
		})
	}
}

// setScenarioEnv clears the DD_* environment variables of the test process, which the configuration reads, and sets the
// scenario ones
func setScenarioEnv(t *testing.T, scenarioEnv map[string]string) {
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(strings.ToUpper(key), "DD_") {
			t.Setenv(key, "") // restores the variable at the end of the test
			require.NoError(t, os.Unsetenv(key))
		}
	}
	for key, value := range scenarioEnv {
		t.Setenv(key, value)
	}
}

type remoteFilterEnv struct {
	t          *testing.T
	wmeta      workloadmetamock.Mock
	metrics    *metricsmock.Collector
	provider   ContainerProvider
	coreAgent  *coreAgentFilterServer
	grpcServer *grpc.Server
	// container IDs to their namespace/name
	containers map[string]string
}

func newRemoteFilterEnv(t *testing.T) *remoteFilterEnv {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	// the mocks below reuse this configuration
	cfg := config.NewMockFromYAML(t, "cmd_port: "+strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)+"\n")
	ipc := ipcmock.New(t)
	tagger := taggerfxmock.SetupFakeTagger(t)
	wmeta := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		core.MockBundle(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	logger := logmock.New(t)

	coreAgent := &coreAgentFilterServer{
		filter: workloadfilterserver.NewServer(newCoreAgentFilter(t, cfg, logger, telemetrymock.New(t))),
	}
	grpcServer := grpc.NewServer(append(
		grpcutil.ServerOptionsWithMetricsAndAuth(grpcutil.RequireClientCert, grpcutil.RequireClientCertStream),
		grpc.Creds(credentials.NewTLS(ipc.GetTLSServerConfig())),
	)...)
	pb.RegisterAgentSecureServer(grpcServer, coreAgent)
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)

	lc := compdef.NewTestLifecycle(t)
	remote, err := remoteimpl.NewComponent(remoteimpl.Requires{Lc: lc, Config: cfg, Log: logger, Telemetry: telemetrymock.New(t), IPC: ipc})
	require.NoError(t, err)
	require.NoError(t, lc.Start(context.Background()))
	t.Cleanup(func() { _ = lc.Stop(context.Background()) })

	metricsCollector := metricsmock.NewCollector("remote-filter-test")
	metricsProvider := metricsmock.NewMetricsProvider()
	metricsProvider.RegisterConcreteCollector(provider.NewRuntimeMetadata(string(provider.RuntimeNameContainerd), ""), metricsCollector)

	return &remoteFilterEnv{
		t:       t,
		wmeta:   wmeta,
		metrics: metricsCollector,
		// what NewDefaultContainerProvider builds, with a metrics provider reporting the PIDs of the containers
		provider:   NewContainerProvider(metricsProvider, wmeta, remote.Comp.GetContainerSharedMetricFilters(), tagger),
		coreAgent:  coreAgent,
		grpcServer: grpcServer,
		containers: map[string]string{},
	}
}

func newCoreAgentFilter(t *testing.T, cfg config.Component, logger log.Component, telemetry telemetry.Component) workloadfilter.Component {
	provides, err := workloadfilterimpl.NewComponent(workloadfilterimpl.Requires{Config: cfg, Log: logger, Telemetry: telemetry})
	require.NoError(t, err)
	return provides.Comp
}

func (e *remoteFilterEnv) addContainer(namespace, name string, labels map[string]string) {
	containerID := namespace + "-" + name
	entry := metricsmock.GetFullSampleContainerEntry()
	entry.PIDs = []int{len(e.containers)*10 + 1, len(e.containers)*10 + 2}
	e.metrics.SetContainerEntry(containerID, entry)
	podID := workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: containerID + "-pod-uid"}
	e.containers[containerID] = namespace + "/" + name
	e.wmeta.Set(&workloadmeta.Container{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
		EntityMeta: workloadmeta.EntityMeta{Name: name},
		Owner:      &podID,
		Image:      workloadmeta.ContainerImage{RawName: name, Name: name, ShortName: name},
		Runtime:    workloadmeta.ContainerRuntimeContainerd,
		State:      workloadmeta.ContainerState{Running: true, Status: workloadmeta.ContainerStatusRunning},
	})
	e.wmeta.Set(&workloadmeta.KubernetesPod{
		EntityID:   podID,
		EntityMeta: workloadmeta.EntityMeta{Name: name + "-pod", Namespace: namespace, Labels: labels},
		Containers: []workloadmeta.OrchestratorContainer{{ID: containerID, Name: name}},
	})
}

func (e *remoteFilterEnv) stopCoreAgent() {
	e.grpcServer.Stop()
}

// collect returns the namespace/name of the containers the process agent container provider reports, as the container
// check does, and of the containers it links processes to, as the process check does
func (e *remoteFilterEnv) collect() (reported, linked []string) {
	containers, _, pidToCid, err := e.provider.GetContainers(0, nil)
	require.NoError(e.t, err)
	reported = []string{}
	for _, c := range containers {
		reported = append(reported, e.containers[c.Id])
	}
	linked = []string{}
	for _, containerID := range pidToCid {
		if !slices.Contains(linked, e.containers[containerID]) {
			linked = append(linked, e.containers[containerID])
		}
	}
	slices.Sort(reported)
	slices.Sort(linked)
	return reported, linked
}

// coreAgentFilterServer serves the workload filter evaluations of the core agent IPC gRPC API, like its serverSecure
type coreAgentFilterServer struct {
	pb.UnimplementedAgentSecureServer
	filter      *workloadfilterserver.Server
	evaluations atomic.Int64
}

func (s *coreAgentFilterServer) WorkloadFilterEvaluate(ctx context.Context, req *pb.WorkloadFilterEvaluateRequest) (*pb.WorkloadFilterEvaluateResponse, error) {
	s.evaluations.Add(1)
	return s.filter.WorkloadFilterEvaluate(ctx, req)
}
