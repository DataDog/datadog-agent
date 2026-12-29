// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package schedulergoodput

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/comp/core/config"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	"github.com/DataDog/datadog-agent/pkg/util/cache"
)

// newTestCheck returns a check wired to a mock sender, a Kueue collector and
// the given leader answer, as Configure leaves it without a subscription.
func newTestCheck(t *testing.T, leader func() (bool, error)) (*Check, *mocksender.MockSender, *time.Time) {
	t.Helper()
	sender := mocksender.NewMockSender(t, CheckName)
	sender.SetupAcceptAll()

	now := start
	c := &Check{
		CheckBase: core.NewCheckBase(CheckName),
		kueue:     newKueueGoodput(newFakeWmeta(), nil),
		workloads: map[string]*workloadmeta.KubernetesKueueWorkload{},
		podGroups: map[string]*workloadmeta.KubernetesKAIPodGroup{},
		tags:      []string{"kube_cluster_name:prod"},
		leader:    leader,
		now:       func() time.Time { return now },
	}
	require.NoError(t, c.CommonConfigure(sender.GetSenderManager(), nil, nil, "", ""))
	return c, sender, &now
}

func setWorkload(c *Check, w *workloadmeta.KubernetesKueueWorkload) {
	c.apply(workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: w})
}

func TestRunSubmitsOneSeriesPerWorkloadWithoutHostWhenLeader(t *testing.T) {
	c, sender, now := newTestCheck(t, func() (bool, error) { return true, nil })
	setWorkload(c, kueueWorkload("run", "running", 8, 1))
	setWorkload(c, kueueWorkload("wait", "pending_quota", 4, 1))

	require.NoError(t, c.Run())
	sender.AssertNumberOfCalls(t, "Count", 0)

	*now = at(15)
	require.NoError(t, c.Run())
	runTags := []string{"job_scheduler:kueue", "kube_namespace:team-a", "kueue_local_queue:gpu", "kueue_cluster_queue:a100-cq",
		"job_scheduler_queue:a100-cq", "kueue_workload:run", "job_scheduler_workload:run", "kube_cluster_name:prod"}
	waitTags := []string{"job_scheduler:kueue", "kube_namespace:team-a", "kueue_local_queue:gpu", "kueue_workload:wait",
		"job_scheduler_workload:wait", "kube_cluster_name:prod"}
	sender.AssertMetric(t, "Count", fullyAdmittedMetric, 8*15/secondsPerHour, "", runTags)
	sender.AssertMetric(t, "Count", waitingMetric, 0, "", runTags)
	sender.AssertMetric(t, "Count", waitingMetric, 4*15/secondsPerHour, "", append(waitTags, "reason:quota_or_capacity", "scheduler_reason:WaitingForQuota"))
	sender.AssertMetric(t, "Count", fullyAdmittedMetric, 0, "", waitTags)
	sender.AssertNumberOfCalls(t, "Count", 4)
	sender.AssertCalled(t, "DisableDefaultHostname", true)
}

func TestRunSendsNothingAndForgetsTheBaselineWhenNotLeader(t *testing.T) {
	leader, leaderErr := true, error(nil)
	c, sender, now := newTestCheck(t, func() (bool, error) { return leader, leaderErr })
	setWorkload(c, kueueWorkload("w", "running", 1, 1))
	require.NoError(t, c.Run())

	leader = false
	*now = at(10)
	require.NoError(t, c.Run())
	sender.AssertNumberOfCalls(t, "Count", 0)

	// When it takes the lead, the time it did not observe is not attributed.
	leader = true
	*now = at(20)
	require.NoError(t, c.Run())
	sender.AssertNumberOfCalls(t, "Count", 0)
	*now = at(30)
	require.NoError(t, c.Run())
	sender.AssertMetric(t, "Count", fullyAdmittedMetric, 10/secondsPerHour, "", nil)

	leaderErr = errors.New("no leader election")
	assert.ErrorIs(t, c.Run(), leaderErr, "the run fails when the leader is unknown")
}

func TestLosingTheLeadStopsThePodSource(t *testing.T) {
	leader := true
	c, _, _ := newTestCheck(t, func() (bool, error) { return leader, nil })
	pods := &fakeKAI{}
	c.kai = newKAIGoodput(pods, pods)

	leader = false
	require.NoError(t, c.Run())
	assert.Equal(t, 1, pods.stops)
}

func TestRunForgetsUnsetWorkloads(t *testing.T) {
	c, sender, now := newTestCheck(t, func() (bool, error) { return true, nil })
	w := kueueWorkload("w", "running", 1, 1)
	setWorkload(c, w)
	require.NoError(t, c.Run())

	c.apply(workloadmeta.Event{Type: workloadmeta.EventTypeUnset, Entity: w})
	*now = at(10)
	require.NoError(t, c.Run())
	sender.AssertNumberOfCalls(t, "Count", 0)
}

func TestConfigureSkipsTheInstanceWhenBothSchedulersAreOff(t *testing.T) {
	sender := mocksender.NewMockSender(t, CheckName)
	cfg := configmock.NewMockWithOverrides(t, map[string]interface{}{
		"cluster_agent.kueue.goodput.enabled":         true,
		"cluster_agent.kai_scheduler.goodput.enabled": true,
	})
	option := Factory(nil, nil, cfg)
	factory, ok := option.Get()
	require.True(t, ok)
	c := factory()

	err := c.Configure(sender.GetSenderManager(), 0, nil, nil, "test", "provider")

	assert.ErrorIs(t, err, check.ErrSkipCheckInstance, "goodput needs its scheduler to be enabled")
}

// TestConfigureFeedsTheSubscriptionIntoRuns checks that the Workloads the store
// sends after Configure are the ones the runs count.
func TestConfigureFeedsTheSubscriptionIntoRuns(t *testing.T) {
	wmeta := newFakeWmeta()
	cfg := configmock.NewMockWithOverrides(t, map[string]interface{}{
		"cluster_agent.kueue.enabled":         true,
		"cluster_agent.kueue.goodput.enabled": true,
	})
	sender := mocksender.NewMockSender(t, CheckName)
	option := Factory(wmeta, taggerfxmock.SetupFakeTagger(t), cfg)
	factory, ok := option.Get()
	require.True(t, ok)
	c := factory().(*Check)
	now := start
	c.leader = func() (bool, error) { return true, nil }
	c.now = func() time.Time { return now }

	require.NoError(t, c.Configure(sender.GetSenderManager(), 0, nil, nil, "test", "provider"))
	// Configure gave the check its ID: the mock sender must be registered under it.
	sender = mocksender.NewMockSender(t, c.ID())
	sender.SetupAcceptAll()
	require.NoError(t, c.CommonConfigure(sender.GetSenderManager(), nil, nil, "test", "provider"))
	assert.ElementsMatch(t, []workloadmeta.Kind{workloadmeta.KindKubernetesKueueWorkload}, wmeta.filter.Kinds())
	assert.Nil(t, c.kai, "KAI is off")

	ack := make(chan struct{})
	wmeta.updates <- workloadmeta.EventBundle{Ch: ack, Events: []workloadmeta.Event{
		{Type: workloadmeta.EventTypeSet, Entity: kueueWorkload("w", "running", 2, 1)},
	}}
	<-ack
	require.NoError(t, c.Run())
	now = at(30)
	require.NoError(t, c.Run())
	sender.AssertMetric(t, "Count", fullyAdmittedMetric, 2*30/secondsPerHour, "", []string{"kueue_workload:w"})

	c.Cancel()
	assert.True(t, wmeta.unsubscribed)
}

func TestGlobalTagsHaveTheClusterID(t *testing.T) {
	key := cache.BuildAgentKey(constants.ClusterIDCacheKey)
	cache.Cache.Set(key, "d801b2b1-4811-11ea-8618-121d4d0938a3", cache.NoExpiration)
	t.Cleanup(func() { cache.Cache.Delete(key) })
	cfg := configmock.NewMockWithOverrides(t, map[string]interface{}{"tags": []string{"team:gpu"}})

	got := globalTags(cfg)
	assert.Contains(t, got, "orch_cluster_id:d801b2b1-4811-11ea-8618-121d4d0938a3")
	assert.Contains(t, got, "team:gpu")
}
