// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build clusterchecks && test

package clusterchecks_test

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	v1 "github.com/DataDog/datadog-agent/cmd/cluster-agent/api/v1"
	autodiscovery "github.com/DataDog/datadog-agent/comp/core/autodiscovery/def"
	autodiscoveryimpl "github.com/DataDog/datadog-agent/comp/core/autodiscovery/impl"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/names"
	providertypes "github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/types"
	"github.com/DataDog/datadog-agent/comp/core/config"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	secretsmock "github.com/DataDog/datadog-agent/comp/core/secrets/mock"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadfilterfxmock "github.com/DataDog/datadog-agent/comp/core/workloadfilter/fx-mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	hpnoopimpl "github.com/DataDog/datadog-agent/comp/healthplatform/store/noop-impl"
	pkgapiutil "github.com/DataDog/datadog-agent/pkg/api/util"
	"github.com/DataDog/datadog-agent/pkg/clusteragent"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	dcaclient "github.com/DataDog/datadog-agent/pkg/util/clusteragent"
	"github.com/DataDog/datadog-agent/pkg/util/common"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/version"
)

// team: container-platform

const clusterAgentAddress = "cluster-agent.pipe:5005"

const clusterAgentAuthToken = "01234567890123456789012345678901"

// dispatchedCheck is the check of every cluster check config of the tests: they are told apart by their instance name
const dispatchedCheck = "http_check"

// TestClusterChecksDispatching runs a Cluster Agent and node agents in the test process, each with its real
// Autodiscovery component: the Cluster Agent with the cluster checks handler and its v1 API, the node agents with the
// clusterchecks config provider and the Cluster Agent client. They talk over HTTP on an in-memory connection, so every
// scenario runs in a testing/synctest bubble: warmup, heartbeats and node expiration take no real time, and
// synctest.Wait tells when the node agents scheduled what the Cluster Agent dispatched.
//
// What isn't covered: TLS (the in-memory connection is plain HTTP), the Cluster Agent API server assembly in
// cmd/cluster-agent/api (only its token validation of external paths is reproduced), leader election and advanced
// dispatching, which needs the node agents' CLC runner API.
func TestClusterChecksDispatching(t *testing.T) {
	initProcessGlobals()

	t.Run("dispatches every check to exactly one node agent", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newDispatchingEnv(t, checkConfigs("svc-1", "svc-2", "svc-3", "svc-4"))
			nodeA := env.startNodeAgent("node-a")
			nodeB := env.startNodeAgent("node-b")

			env.waitForWarmup()

			a, b := nodeA.scheduled(), nodeB.scheduled()
			assert.ElementsMatch(t, []string{"svc-1", "svc-2", "svc-3", "svc-4"}, append(a, b...), "every check must run on exactly one node agent")
			assert.Len(t, a, 2, "the checks must be spread evenly")
			assert.Len(t, b, 2, "the checks must be spread evenly")
			env.assertClusterAgentState(map[string][]string{"node-a": a, "node-b": b})
		})
	})

	t.Run("does not dispatch before the warmup ends", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newDispatchingEnv(t, checkConfigs("svc-1"))
			node := env.startNodeAgent("node-a")

			time.Sleep(env.warmup - time.Second)
			synctest.Wait()
			assert.Empty(t, node.scheduled(), "checks must not be dispatched during the warmup")

			env.waitForWarmup()
			assert.Equal(t, []string{"svc-1"}, node.scheduled())
		})
	})

	t.Run("re-dispatches the checks of an expired node agent", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newDispatchingEnv(t, checkConfigs("svc-1", "svc-2", "svc-3", "svc-4"))
			nodeA := env.startNodeAgent("node-a")
			nodeB := env.startNodeAgent("node-b")
			env.waitForWarmup()
			require.ElementsMatch(t, []string{"svc-1", "svc-2", "svc-3", "svc-4"}, append(nodeA.scheduled(), nodeB.scheduled()...))
			require.Len(t, nodeB.scheduled(), 2)

			nodeB.stop()
			// expired after node_expiration_timeout without a heartbeat, then re-dispatched at the next cleanup, every
			// half timeout, and collected at the next poll
			time.Sleep(env.nodeExpiration + env.nodeExpiration/2 + env.pollInterval)
			synctest.Wait()

			assert.ElementsMatch(t, []string{"svc-1", "svc-2", "svc-3", "svc-4"}, nodeA.scheduled(), "the checks of the expired node agent must move to the remaining one")
			env.assertClusterAgentState(map[string][]string{"node-a": nodeA.scheduled()})
		})
	})

	t.Run("keeps the checks in place while the node agents report", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newDispatchingEnv(t, checkConfigs("svc-1", "svc-2"))
			// only the extra heartbeats keep the node agents registered between their polls
			nodePollInterval := 3 * env.nodeExpiration
			nodeA := env.startNodeAgentWithPollInterval("node-a", nodePollInterval)
			nodeB := env.startNodeAgentWithPollInterval("node-b", nodePollInterval)
			time.Sleep(env.warmup + nodePollInterval)
			synctest.Wait()
			a, b := nodeA.scheduled(), nodeB.scheduled()
			require.ElementsMatch(t, []string{"svc-1", "svc-2"}, append(a, b...))
			require.Len(t, a, 1)
			require.Len(t, b, 1)

			time.Sleep(nodePollInterval)
			synctest.Wait()

			assert.ElementsMatch(t, a, nodeA.scheduled(), "checks must not move while both node agents report")
			assert.ElementsMatch(t, b, nodeB.scheduled(), "checks must not move while both node agents report")
			env.assertClusterAgentState(map[string][]string{"node-a": a, "node-b": b})
		})
	})

	t.Run("dispatches the checks added and unschedules the ones removed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newDispatchingEnv(t, checkConfigs("svc-1", "svc-2"))
			nodeA := env.startNodeAgent("node-a")
			nodeB := env.startNodeAgent("node-b")
			env.waitForWarmup()
			require.ElementsMatch(t, []string{"svc-1", "svc-2"}, append(nodeA.scheduled(), nodeB.scheduled()...))

			env.source.set(checkConfigs("svc-2", "svc-3", "svc-4"))
			// collected by the Cluster Agent at its next poll, then by the node agents at theirs
			time.Sleep(2 * env.pollInterval)
			synctest.Wait()

			a, b := nodeA.scheduled(), nodeB.scheduled()
			assert.ElementsMatch(t, []string{"svc-2", "svc-3", "svc-4"}, append(a, b...), "every check must run on exactly one node agent")
			assert.NotContains(t, append(a, b...), "svc-1", "a removed check must be unscheduled")
			env.assertClusterAgentState(map[string][]string{"node-a": a, "node-b": b})
		})
	})
}

// initProcessGlobals creates, outside any testing/synctest bubble, the process-wide state the components create
// lazily: created in a scenario bubble, it would be bound to it and break the following scenarios.
func initProcessGlobals() {
	mainCtx, _ := common.GetMainCtxCancel()
	_ = mainCtx.Done()
	// the config files reader of Autodiscovery is created once per process, with a cache cleaned up in a goroutine. It
	// reads no directory: the cluster check configs of the tests come from clusterCheckSource.
	providers.InitConfigFilesReader(nil)
}

type dispatchingEnv struct {
	t              *testing.T
	cfg            config.Component
	tagger         tagger.Component
	filter         workloadfilter.Component
	handler        *clusterchecks.Handler
	source         *clusterCheckSource
	warmup         time.Duration
	nodeExpiration time.Duration
	pollInterval   time.Duration
}

func newDispatchingEnv(t *testing.T, configs []integration.Config) *dispatchingEnv {
	// the mocks install their own configuration: create them before the one of the test
	taggerComp := taggerfxmock.SetupFakeTagger(t)
	filter := workloadfilterfxmock.SetupMockFilter(t)
	// One configuration for the Cluster Agent and the node agents: it is global, and the process holds all of them. The
	// settings of a node agent are set before it starts, see startNodeAgent.
	cfg := config.NewMockWithOverrides(t, map[string]interface{}{
		"autoconfig_from_environment": false,
		"secret_backend_skip_checks":  true,
		"confd_path":                  t.TempDir(),
		"container_image.enabled":     false,
		"container_lifecycle.enabled": false,
		"sbom.enabled":                false,
		"hostname":                    "cluster-agent",
		"cluster_name":                "dispatching-test",
		"cluster_checks.enabled":      true,
		"cluster_agent.enabled":       true,
		"cluster_agent.url":           "https://" + clusterAgentAddress,
		"cluster_agent.auth_token":    clusterAgentAuthToken,
		// the client reconnection runs forever: the scenarios must end with all their goroutines
		"cluster_agent.client_reconnect_period_seconds": 0,
	})
	// the dispatcher tags the checks with the cluster ID, which it would otherwise ask the Cluster Agent for
	t.Setenv("DD_ORCHESTRATOR_CLUSTER_ID", "dispatching-test-id")

	env := &dispatchingEnv{
		t:              t,
		cfg:            cfg,
		tagger:         taggerComp,
		filter:         filter,
		source:         &clusterCheckSource{},
		warmup:         cfg.GetDuration("cluster_checks.warmup_duration") * time.Second,
		nodeExpiration: time.Duration(cfg.GetInt64("cluster_checks.node_expiration_timeout")) * time.Second,
		pollInterval:   providers.GetPollInterval(clusterChecksProviderConfig()),
	}
	env.source.set(configs)

	ac, _ := env.startAutodiscovery()
	ac.AddConfigProvider(env.source, true, env.pollInterval)

	handler, err := clusterchecks.NewHandler(ac, taggerComp)
	require.NoError(t, err)
	env.handler = handler
	env.serveClusterAgentAPI()

	ctx, cancel := context.WithCancel(context.Background())
	handlerDone := make(chan struct{})
	go func() {
		defer close(handlerDone)
		handler.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-handlerDone
		// the dispatcher leaves Autodiscovery in its own goroutine: let it finish before Autodiscovery stops
		synctest.Wait()
	})
	require.NoError(t, ac.LoadAndRun(ctx))
	return env
}

func (e *dispatchingEnv) startAutodiscovery() (autodiscovery.Component, func()) {
	lc := compdef.NewTestLifecycle(e.t)
	ac := autodiscoveryimpl.NewComponent(autodiscoveryimpl.Requires{
		Lc:             lc,
		Config:         e.cfg,
		Log:            logmock.New(e.t),
		TaggerComp:     e.tagger,
		Secrets:        secretsmock.New(e.t),
		WMeta:          option.None[workloadmeta.Component](),
		FilterStore:    e.filter,
		Telemetry:      telemetrymock.New(e.t),
		HealthPlatform: hpnoopimpl.NewNoopComponent(),
	}).Comp
	require.NoError(e.t, lc.Start(context.Background()))
	// Autodiscovery can't be stopped twice
	stop := sync.OnceFunc(func() { require.NoError(e.t, lc.Stop(context.Background())) })
	e.t.Cleanup(stop)
	return ac, stop
}

func (e *dispatchingEnv) serveClusterAgentAPI() {
	require.NoError(e.t, pkgapiutil.InitDCAAuthToken(e.cfg))
	pkgapiutil.SetCrossNodeClientTLSConfig(&tls.Config{InsecureSkipVerify: true})
	e.t.Cleanup(pkgapiutil.TestOnlyResetCrossNodeClientTLSConfig)

	apiRouter := http.NewServeMux()
	v1.InstallChecksEndpoints(apiRouter, clusteragent.ServerContext{ClusterCheckHandler: e.handler})
	router := http.NewServeMux()
	router.Handle("/api/v1/", http.StripPrefix("/api/v1", apiRouter))
	router.HandleFunc("GET /version", func(w http.ResponseWriter, _ *http.Request) {
		av, err := version.Agent()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(av)
	})
	// as cmd/cluster-agent/api validates the node agent endpoints
	validateToken := pkgapiutil.TokenValidator(pkgapiutil.GetDCAAuthToken)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := validateToken(w, r); err != nil {
			return
		}
		router.ServeHTTP(w, r)
	})}

	listener := newPipeListener()
	go func() { _ = server.Serve(listener) }()
	e.t.Cleanup(func() { _ = server.Close() })

	transport := listener.transport()
	e.t.Cleanup(transport.CloseIdleConnections)
	dcaclient.SetTransport(e.t, transport)
}

func (e *dispatchingEnv) startNodeAgent(nodeName string) *nodeAgent {
	e.cfg.Set("extra_config_providers", []string{names.ClusterChecksRegisterName}, model.SourceAgentRuntime)
	defer e.cfg.Set("extra_config_providers", []string{}, model.SourceAgentRuntime)
	return e.runNodeAgent(nodeName)
}

func (e *dispatchingEnv) startNodeAgentWithPollInterval(nodeName string, pollInterval time.Duration) *nodeAgent {
	e.cfg.Set("config_providers", []map[string]interface{}{
		{"name": names.ClusterChecksRegisterName, "polling": true, "poll_interval": pollInterval.String()},
	}, model.SourceAgentRuntime)
	defer e.cfg.Set("config_providers", []map[string]interface{}{}, model.SourceAgentRuntime)
	return e.runNodeAgent(nodeName)
}

func (e *dispatchingEnv) runNodeAgent(nodeName string) *nodeAgent {
	// read when the node agent Autodiscovery creates its providers, in LoadAndRun
	e.cfg.Set("clc_runner_id", nodeName, model.SourceAgentRuntime)

	heartbeatCtx, stopHeartbeats := context.WithCancel(context.Background())
	e.t.Cleanup(stopHeartbeats)
	providers.SetClusterChecksHeartbeatContext(heartbeatCtx, e.t)

	ac, stopAutodiscovery := e.startAutodiscovery()
	node := &nodeAgent{scheduler: newRecordingScheduler(), stopHeartbeats: stopHeartbeats, stopAutodiscovery: stopAutodiscovery}
	ac.AddScheduler("check", node.scheduler, true)
	ctx, cancel := context.WithCancel(context.Background())
	e.t.Cleanup(cancel)
	require.NoError(e.t, ac.LoadAndRun(ctx))
	return node
}

func (e *dispatchingEnv) waitForWarmup() {
	time.Sleep(e.warmup + e.pollInterval)
	synctest.Wait()
}

func (e *dispatchingEnv) assertClusterAgentState(expected map[string][]string) {
	e.t.Helper()
	state, err := e.handler.GetState(false)
	require.NoError(e.t, err)
	actual := map[string][]string{}
	for _, node := range state.Nodes {
		instances := []string{}
		for _, c := range node.Configs {
			instances = append(instances, instanceNames(c.Config)...)
		}
		actual[node.Name] = instances
	}
	require.ElementsMatch(e.t, slices.Collect(maps.Keys(expected)), slices.Collect(maps.Keys(actual)), "unexpected node agents in the Cluster Agent state")
	for node, checks := range expected {
		assert.ElementsMatch(e.t, checks, actual[node], "checks dispatched to %s", node)
	}
	assert.Empty(e.t, state.Dangling, "no check must be left undispatched")
}

type nodeAgent struct {
	scheduler         *recordingScheduler
	stopHeartbeats    context.CancelFunc
	stopAutodiscovery func()
}

func (n *nodeAgent) scheduled() []string {
	return n.scheduler.instances()
}

// stop makes the node agent stop polling the Cluster Agent and sending heartbeats, as if it was gone
func (n *nodeAgent) stop() {
	n.stopHeartbeats()
	n.stopAutodiscovery()
}

func clusterChecksProviderConfig() constants.ConfigurationProviders {
	return constants.ConfigurationProviders{Name: names.ClusterChecksRegisterName, Polling: true}
}

func checkConfigs(instances ...string) []integration.Config {
	configs := make([]integration.Config, 0, len(instances))
	for _, name := range instances {
		configs = append(configs, integration.Config{
			Name:         dispatchedCheck,
			ClusterCheck: true,
			InitConfig:   integration.Data("{}"),
			Instances:    []integration.Data{integration.Data(fmt.Sprintf("name: %s\nurl: http://%s.default.svc\n", name, name))},
			Source:       "dispatching-test",
		})
	}
	return configs
}

func instanceNames(c integration.Config) []string {
	if c.Name != dispatchedCheck {
		return nil
	}
	var instances []string
	for _, instance := range c.Instances {
		var parsed struct {
			Name string `yaml:"name"`
		}
		if err := yaml.Unmarshal(instance, &parsed); err != nil {
			instances = append(instances, "invalid instance: "+err.Error())
			continue
		}
		instances = append(instances, parsed.Name)
	}
	return instances
}

// clusterCheckSource is the config provider of the Cluster Agent Autodiscovery
type clusterCheckSource struct {
	m       sync.Mutex
	configs []integration.Config
	changed bool
}

func (s *clusterCheckSource) set(configs []integration.Config) {
	s.m.Lock()
	defer s.m.Unlock()
	s.configs = configs
	s.changed = true
}

func (*clusterCheckSource) String() string { return "dispatching-test" }

func (*clusterCheckSource) GetConfigErrors() map[string]providertypes.ErrorMsgSet { return nil }

func (s *clusterCheckSource) IsUpToDate(context.Context) (bool, error) {
	s.m.Lock()
	defer s.m.Unlock()
	return !s.changed, nil
}

func (s *clusterCheckSource) Collect(context.Context) ([]integration.Config, error) {
	s.m.Lock()
	defer s.m.Unlock()
	s.changed = false
	return slices.Clone(s.configs), nil
}

// recordingScheduler stands for the check scheduler of a node agent
type recordingScheduler struct {
	m       sync.Mutex
	configs map[string]integration.Config
}

func newRecordingScheduler() *recordingScheduler {
	return &recordingScheduler{configs: map[string]integration.Config{}}
}

func (s *recordingScheduler) Schedule(configs []integration.Config) {
	s.m.Lock()
	defer s.m.Unlock()
	for _, c := range configs {
		s.configs[c.Digest()] = c
	}
}

func (s *recordingScheduler) Unschedule(configs []integration.Config) {
	s.m.Lock()
	defer s.m.Unlock()
	for _, c := range configs {
		delete(s.configs, c.Digest())
	}
}

func (*recordingScheduler) Stop() {}

func (s *recordingScheduler) instances() []string {
	s.m.Lock()
	defer s.m.Unlock()
	instances := []string{}
	for _, c := range s.configs {
		if c.Provider == names.ClusterChecks {
			instances = append(instances, instanceNames(c)...)
		}
	}
	slices.Sort(instances)
	return instances
}

// pipeListener is an in-memory net.Listener: a goroutine blocked on network I/O isn't durably blocked, so it would
// keep the testing/synctest bubble clock from advancing, while net.Pipe connections are made of bubbled channels.
type pipeListener struct {
	conns     chan net.Conn
	closed    chan struct{}
	closeOnce sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

// transport returns an HTTP transport connecting to the listener. The node agents reach the Cluster Agent with
// https URLs: the in-memory connection is returned as if past the TLS handshake, so the requests are sent unencrypted.
// Requests to any other address fail as if it were unreachable.
func (l *pipeListener) transport() *http.Transport {
	return &http.Transport{DialContext: l.dial, DialTLSContext: l.dial}
}

func (l *pipeListener) dial(ctx context.Context, network, address string) (net.Conn, error) {
	if address != clusterAgentAddress {
		return nil, &net.OpError{Op: "dial", Net: network, Err: fmt.Errorf("%s is unreachable: only %s is", address, clusterAgentAddress)}
	}
	serverConn, clientConn := net.Pipe()
	select {
	case l.conns <- serverConn:
		return clientConn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }

func (pipeAddr) String() string { return clusterAgentAddress }
