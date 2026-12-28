// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build clusterchecks

package queryactionsimpl

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	autodiscoveryimpl "github.com/DataDog/datadog-agent/comp/core/autodiscovery/impl"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/scheduler"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetrynoop "github.com/DataDog/datadog-agent/comp/core/telemetry/fx-noop"
	workloadfilterfxmock "github.com/DataDog/datadog-agent/comp/core/workloadfilter/fx-mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks"
	clustercheckstypes "github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/version"
)

func TestClusterAgentHandlerAndQueryActionsEndToEnd(t *testing.T) {
	globalCfg := configmock.New(t)
	globalCfg.Set("cluster_checks.warmup_duration", 0, model.SourceAgentRuntime)
	globalCfg.Set("leader_election", false, model.SourceAgentRuntime)
	globalCfg.Set("cluster_checks.enabled", true, model.SourceAgentRuntime)
	globalCfg.Set("cluster_checks.advanced_dispatching_enabled", true, model.SourceAgentRuntime)
	globalCfg.Set(ClusterQueryActionsEnabledConfigKey, true, model.SourceAgentRuntime)

	logger := logmock.New(t)
	tagger := taggerfxmock.SetupFakeTagger(t)
	filterStore := workloadfilterfxmock.SetupMockFilter(t)
	tel := fxutil.Test[telemetry.Component](t, telemetrynoop.Module())

	sc := scheduler.NewController()
	sc.Start()
	t.Cleanup(sc.Stop)

	ac := autodiscoveryimpl.NewAutoConfigFromDeps(
		sc,
		sdos8NoopSecrets{},
		option.None[workloadmeta.Component](),
		tagger,
		logger,
		tel,
		filterStore,
		nil,
	)

	pgBase := integration.Config{
		Name:         "postgres",
		ClusterCheck: true,
		Source:       "kube_services:default/pg",
		InitConfig:   integration.Data("service: pg\n"),
		Instances: []integration.Data{
			integration.Data("host: pg-prod.example.internal\nport: 5432\nusername: dd\ndata_observability:\n  enabled: true\n"),
		},
	}
	mysqlBase := integration.Config{
		Name:         "mysql",
		ClusterCheck: true,
		Source:       "kube_services:default/mysql",
		InitConfig:   integration.Data("service: mysql\n"),
		Instances: []integration.Data{
			integration.Data("host: mysql-prod.example.internal\nusername: dd\ndata_observability:\n  enabled: true\n"),
		},
	}
	provider := newSDOS8PolledProvider([]integration.Config{pgBase, mysqlBase})
	ac.AddConfigProvider(provider, false, 0)
	require.NoError(t, ac.LoadAndRun(context.Background()))

	// Wire real clusterchecks.Handler + ClusterRuntime with 2 eligible runners and 1 ineligible runner.
	handler, err := clusterchecks.NewHandler(ac, tagger, nil)
	require.NoError(t, err)

	getter := &fakeVersionGetter{
		versions: map[string]version.Version{
			"10.0.0.10": {Major: 7, Minor: 82, Patch: 3}, // ineligible
			"10.0.0.11": {Major: 7, Minor: 84, Patch: 0}, // eligible
			"10.0.0.12": {Major: 7, Minor: 86, Patch: 2}, // eligible
		},
	}
	rt := NewClusterRuntime(logger, globalCfg, tel, ClusterRuntimeOptions{
		RunnerClientFactory: func() (RunnerVersionGetter, error) { return getter, nil },
		ProbeRetryPeriod:    time.Hour,
	})
	defer rt.Stop()

	ok, reason := rt.CheckPrerequisites("cluster-e2e", true)
	require.True(t, ok, reason)

	rcSub := &fakeClusterRCSubscriber{}
	rt.Subscribe(rcSub)

	handler.SetSchedulerWrapperFactory(rt.SchedulerWrapperFactory())
	handler.SetPlacementPredicate(rt.PlacementPredicate())
	handler.SetRunnerChangeCallback(rt.OnRunnersChanged)
	rt.AttachRunnerSnapshots(handler.GetRunnerSnapshots)

	// Register runners before Handler.Run finishes warmup.
	handler.PostStatus("runner-old", "10.0.0.10", clustercheckstypes.NodeStatus{NodeType: clustercheckstypes.NodeTypeCLCRunner})
	handler.PostStatus("runner-a", "10.0.0.11", clustercheckstypes.NodeStatus{NodeType: clustercheckstypes.NodeTypeCLCRunner})
	handler.PostStatus("runner-b", "10.0.0.12", clustercheckstypes.NodeStatus{NodeType: clustercheckstypes.NodeTypeCLCRunner})

	require.Eventually(t, func() bool {
		counts := rt.Status().EligibleRunners
		return counts["postgres"] == 2 && counts["mysql"] == 2
	}, 5*time.Second, 10*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		handler.Run(ctx)
	}()
	defer func() {
		cancel()
		<-runDone
	}()

	require.Eventually(t, func() bool {
		return rt.Status().Leader
	}, 5*time.Second, 10*time.Millisecond)

	// Push recurring RC configs for both Postgres and MySQL.
	statuses := newStatusRecorder()
	pgPath := "datadog/2/DO_QUERY_ACTIONS/do-pg-prod/v1"
	mysqlPath := "datadog/2/DO_QUERY_ACTIONS/do-mysql-prod/v1"
	rcSub.push(map[string]state.RawConfig{
		pgPath:    makeRawDOConfig(t, "do-pg-prod", "", "pg-prod.example.internal", 1, []QuerySpec{sampleQuery("adi", "SELECT COUNT(*) AS dd_value FROM orders")}),
		mysqlPath: makeRawDOConfig(t, "do-mysql-prod", "", "mysql-prod.example.internal:3306", 1, []QuerySpec{sampleQuery("inventory", "SELECT COUNT(*) AS dd_value FROM brands")}),
	}, statuses.record)

	require.Eventually(t, func() bool {
		s1, ok1 := statuses.get(pgPath)
		s2, ok2 := statuses.get(mysqlPath)
		return ok1 && s1.State == state.ApplyStateAcknowledged && ok2 && s2.State == state.ApplyStateAcknowledged
	}, 5*time.Second, 10*time.Millisecond)

	// Verify runners poll overlaid configs: runner-old (7.82.3) MUST NEVER receive DO-enriched configs,
	// while runner-a / runner-b receive both overlaid configs with queries intact!
	oldResp, err := handler.GetConfigs("runner-old")
	require.NoError(t, err)
	for _, cfg := range oldResp.Configs {
		_, hasDO := configRequiresDOExecution(cfg)
		assert.False(t, hasDO, "ineligible 7.82.3 runner must never receive DO-enriched cluster check")
	}

	aResp, err := handler.GetConfigs("runner-a")
	require.NoError(t, err)
	bResp, err := handler.GetConfigs("runner-b")
	require.NoError(t, err)

	foundPG, foundMySQL := false, false
	for _, cfg := range append(aResp.Configs, bResp.Configs...) {
		var inst map[string]any
		require.Len(t, cfg.Instances, 1)
		require.NoError(t, yaml.Unmarshal(cfg.Instances[0], &inst))
		doSec, _ := inst["data_observability"].(map[string]any)
		if doSec == nil || len(doSec["queries"].([]any)) == 0 {
			continue
		}
		if cfg.Name == "postgres" {
			foundPG = true
			assert.Equal(t, "do-pg-prod", doSec["config_id"])
		}
		if cfg.Name == "mysql" {
			foundMySQL = true
			assert.Equal(t, "do-mysql-prod", doSec["config_id"])
		}
	}
	assert.True(t, foundPG, "overlaid postgres config must be dispatched to an eligible runner")
	assert.True(t, foundMySQL, "overlaid mysql config must be dispatched to an eligible runner")

	// Empty-query drain removes overlays and restores canonical configs.
	drainStatuses := newStatusRecorder()
	rcSub.push(map[string]state.RawConfig{
		pgPath:    makeRawDOConfig(t, "do-pg-prod", "", "pg-prod.example.internal", 2, []QuerySpec{}),
		mysqlPath: makeRawDOConfig(t, "do-mysql-prod", "", "mysql-prod.example.internal", 2, []QuerySpec{}),
	}, drainStatuses.record)

	require.Eventually(t, func() bool {
		s1, ok1 := drainStatuses.get(pgPath)
		s2, ok2 := drainStatuses.get(mysqlPath)
		return ok1 && s1.State == state.ApplyStateAcknowledged && ok2 && s2.State == state.ApplyStateAcknowledged
	}, 5*time.Second, 10*time.Millisecond)

	// Confirm zero DO-enriched configs remain across all runners, while ordinary DBM configs stay dispatched.
	totalDispatched := 0
	for _, name := range []string{"runner-old", "runner-a", "runner-b"} {
		resp, err := handler.GetConfigs(name)
		require.NoError(t, err)
		for _, cfg := range resp.Configs {
			totalDispatched++
			_, hasDO := configRequiresDOExecution(cfg)
			assert.False(t, hasDO, "no DO queries should remain after empty-query drain")
		}
	}
	assert.Equal(t, 2, totalDispatched, "both canonical DBM checks must remain scheduled after drain")
}
