// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !serverless

package agentimpl

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	autodiscovery "github.com/DataDog/datadog-agent/comp/core/autodiscovery/def"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/names"
	adscheduler "github.com/DataDog/datadog-agent/comp/core/autodiscovery/scheduler"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	logsad "github.com/DataDog/datadog-agent/pkg/logs/schedulers/ad"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	"github.com/DataDog/datadog-agent/pkg/logs/tailers"
	fakeintakeclient "github.com/DataDog/datadog-agent/test/fakeintake/client"
	fakeintakeserver "github.com/DataDog/datadog-agent/test/fakeintake/server"
)

const (
	adExclusionService = "ad-exclusion"
	adCanaryService    = "ad-exclusion-canary"
	adBarrierService   = "ad-exclusion-barrier"
)

// controllerAutodiscovery registers the logs AD scheduler with a real
// autodiscovery scheduler controller.
type controllerAutodiscovery struct {
	autodiscovery.Component
	controller *adscheduler.Controller
}

func (ac *controllerAutodiscovery) AddScheduler(name string, s adscheduler.Scheduler, replay bool) {
	ac.controller.Register(name, s, replay)
}

func (ac *controllerAutodiscovery) RemoveScheduler(name string) {
	ac.controller.Deregister(name)
}

type adExclusionTest struct {
	t          *testing.T
	dir        string
	fakeintake *fakeintakeclient.Client
	controller *adscheduler.Controller
	sources    *sources.LogSources
	barriers   int
	canaries   int
}

func (a *adExclusionTest) logsConfig(name, service, containerID string) integration.Config {
	return integration.Config{
		Name:       name,
		Provider:   names.Kubernetes,
		ServiceID:  "containerd://" + containerID,
		LogsConfig: integration.Data(fmt.Sprintf(`[{"type":"file","path":%q,"service":%q,"source":"test"}]`, a.dir+"/"+service+".log", service)),
	}
}

func (a *adExclusionTest) write(service, phase string, lines int) {
	f, err := os.OpenFile(a.dir+"/"+service+".log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	require.NoError(a.t, err)
	defer f.Close()
	for i := 0; i < lines; i++ {
		_, err := fmt.Fprintf(f, "phase=%s line=%d\n", phase, i)
		require.NoError(a.t, err)
	}
}

func (a *adExclusionTest) received(service, phase string) int {
	logs, err := a.fakeintake.FilterLogs(service)
	if err != nil {
		return 0
	}
	count := 0
	for _, l := range logs {
		if strings.HasPrefix(l.Message, "phase="+phase+" ") {
			count++
		}
	}
	return count
}

func (a *adExclusionTest) eventuallyReceived(service, phase string, lines int) {
	require.Eventually(a.t, func() bool {
		return a.received(service, phase) == lines
	}, 15*time.Second, 100*time.Millisecond, "the %d %q lines of %s did not all reach the intake", lines, phase, service)
}

func (a *adExclusionTest) sourcesOf(service string) []*sources.LogSource {
	var found []*sources.LogSource
	for _, source := range a.sources.GetSources() {
		if source.Config.Service == service {
			found = append(found, source)
		}
	}
	return found
}

// controllerBarrier returns once the controller has processed every change
// applied before it: the controller has a single worker that handles configs
// in the order they were queued.
func (a *adExclusionTest) controllerBarrier() {
	a.barriers++
	barrier := a.logsConfig(fmt.Sprintf("barrier-%d", a.barriers), adBarrierService, fmt.Sprintf("barrier%d", a.barriers))
	a.controller.ApplyChanges(integration.ConfigChanges{Schedule: []integration.Config{barrier}})
	require.Eventually(a.t, func() bool {
		return len(a.sourcesOf(adBarrierService)) == 1
	}, 5*time.Second, 10*time.Millisecond, "the controller did not process the barrier config")
	a.controller.ApplyChanges(integration.ConfigChanges{Unschedule: []integration.Config{barrier}})
	require.Eventually(a.t, func() bool {
		return len(a.sourcesOf(adBarrierService)) == 0
	}, 5*time.Second, 10*time.Millisecond, "the controller did not remove the barrier config")
}

// pipelineBarrier returns once a line written to the always-included canary
// file after this call has reached the intake, so that anything read before
// it has had the same time to be delivered.
func (a *adExclusionTest) pipelineBarrier() {
	a.canaries++
	phase := fmt.Sprintf("canary-%d", a.canaries)
	a.write(adCanaryService, phase, 1)
	a.eventuallyReceived(adCanaryService, phase, 1)
}

// A container's logs config goes through the autodiscovery controller, the
// logs AD scheduler and the logs pipeline to an intake. A metrics-only
// exclusion change keeps the logs flowing from the same source, and a logs
// exclusion stops them until the container is included again.
func (suite *AgentTestSuite) TestADExclusionChangeLogDelivery() {
	t := suite.T()
	suite.configOverrides["logs_config.batch_wait"] = 1

	ready := make(chan bool, 1)
	fi := fakeintakeserver.NewServer(
		fakeintakeserver.WithAddress("127.0.0.1:0"),
		fakeintakeserver.WithReadyChannel(ready),
	)
	fi.Start()
	require.True(t, <-ready, "fakeintake did not start")
	defer fi.Stop()

	fiURL, err := url.Parse(fi.URL())
	require.NoError(t, err)
	port, err := strconv.Atoi(fiURL.Port())
	require.NoError(t, err)
	endpoint := config.NewEndpoint("api-key", "", fiURL.Hostname(), port, config.EmptyPathPrefix, false)
	endpoint.Version = config.EPIntakeVersion2
	endpoint.TrackType = "logs"
	endpoint.BackoffFactor = 1
	endpoint.BackoffBase = 0.01
	endpoint.BackoffMax = 10
	endpoint.RecoveryInterval = 1
	endpoints := config.NewEndpoints(endpoint, nil, false, true)

	agent, logSources, _ := createAgent(suite, endpoints)
	agent.startPipeline()
	defer agent.stop(context.TODO())

	controller := adscheduler.NewControllerAndStart()
	defer controller.Stop()
	agent.AddScheduler(logsad.New(&controllerAutodiscovery{controller: controller}))

	a := &adExclusionTest{
		t:          t,
		dir:        suite.testDir,
		fakeintake: fakeintakeclient.NewClient(fi.URL()),
		controller: controller,
		sources:    logSources,
	}
	a.write(adExclusionService, "before", 0)
	a.write(adCanaryService, "before", 0)

	included := a.logsConfig("redisdb", adExclusionService, "a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b")
	metricsExcluded := included
	metricsExcluded.MetricsExcluded = true
	logsExcluded := metricsExcluded
	logsExcluded.LogsExcluded = true
	update := func(old, updated integration.Config) {
		controller.ApplyChanges(integration.ConfigChanges{
			Unschedule: []integration.Config{old},
			Schedule:   []integration.Config{updated},
		})
		a.controllerBarrier()
	}

	controller.ApplyChanges(integration.ConfigChanges{Schedule: []integration.Config{
		included,
		a.logsConfig("canary", adCanaryService, "c0ffee"),
	}})
	a.controllerBarrier()
	scheduled := a.sourcesOf(adExclusionService)
	require.Len(t, scheduled, 1)
	a.write(adExclusionService, "included", 5)
	a.eventuallyReceived(adExclusionService, "included", 5)

	update(included, metricsExcluded)
	afterMetricsExclusion := a.sourcesOf(adExclusionService)
	require.Len(t, afterMetricsExclusion, 1)
	require.Same(t, scheduled[0], afterMetricsExclusion[0], "a metrics-only exclusion change replaced the logs source")
	a.write(adExclusionService, "metrics-excluded", 5)
	a.eventuallyReceived(adExclusionService, "metrics-excluded", 5)

	fileTailers := func() []tailers.Tailer {
		var found []tailers.Tailer
		for _, tailer := range agent.tracker.All() {
			if strings.Contains(tailer.GetID(), adExclusionService+".log") {
				found = append(found, tailer)
			}
		}
		return found
	}
	tailed := fileTailers()
	require.Len(t, tailed, 1)
	excludedTailer, ok := tailed[0].(interface{ IsFinished() bool })
	require.True(t, ok)

	update(metricsExcluded, logsExcluded)
	require.Empty(t, a.sourcesOf(adExclusionService), "the logs-excluded config's source was not removed")
	require.Eventually(t, excludedTailer.IsFinished, 5*time.Second, 50*time.Millisecond, "the logs-excluded config's tailer did not stop")
	require.Empty(t, fileTailers(), "the logs-excluded config is still tailed")
	a.write(adExclusionService, "logs-excluded", 5)
	a.pipelineBarrier()
	a.pipelineBarrier()
	require.Zero(t, a.received(adExclusionService, "logs-excluded"), "logs written while the config was logs-excluded reached the intake")

	update(logsExcluded, metricsExcluded)
	a.write(adExclusionService, "reincluded", 5)
	a.eventuallyReceived(adExclusionService, "reincluded", 5)
}
