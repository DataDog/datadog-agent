// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package queryactionsimpl

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/scheduler"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	doqueryactions "github.com/DataDog/datadog-agent/comp/dataobs/queryactions/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	rcmock "github.com/DataDog/datadog-agent/pkg/config/remote/client/mock"
	"github.com/DataDog/datadog-agent/pkg/config/remote/data"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

// newMockRCClient returns a fake rcclient.Component.
func newMockRCClient() *rcmock.Component {
	return rcmock.NewComponent()
}

// waitSubscribe blocks until the component subscribes to RC or the test times out.
// It returns a function that delivers an update to the subscription.
func waitSubscribe(t *testing.T, rc *rcmock.Component) func(map[string]state.RawConfig, func(string, state.ApplyStatus)) {
	t.Helper()
	require.Eventually(t, func() bool { return rc.Subscribers(string(data.ProductDOQueryActions)) > 0 },
		time.Second, 5*time.Millisecond, "timed out waiting for RC Subscribe call")
	return func(update map[string]state.RawConfig, applyStatus func(string, state.ApplyStatus)) {
		rc.Update(string(data.ProductDOQueryActions), update, applyStatus)
	}
}

func newStreamComponent(t *testing.T, configs []integration.Config) (*component, *rcmock.Component) {
	t.Helper()
	rc := newMockRCClient()
	lifecycle := compdef.NewTestLifecycle(t)
	provided, err := NewComponent(Requires{
		Lc:       lifecycle,
		Log:      logmock.New(t),
		Ac:       newMockAutodiscovery(t, configs),
		RcClient: rc,
	})
	require.NoError(t, err)
	c, ok := provided.Comp.(*component)
	require.True(t, ok)
	t.Cleanup(func() { require.NoError(t, lifecycle.Stop(context.Background())) })
	c.oracle.Schedule(configs)
	return c, rc
}

// buildPayloadJSON marshals a DOQueryPayload with the given parameters.
func buildPayloadJSON(t *testing.T, configID, host string, queries []QuerySpec) []byte {
	t.Helper()
	b, err := json.Marshal(DOQueryPayload{
		ConfigID:     configID,
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: host},
		Queries:      queries,
	})
	require.NoError(t, err)
	return b
}

var singleQuery = []QuerySpec{{Type: "run_query", Query: "SELECT 1", IntervalSeconds: 60, TimeoutSeconds: 10}}

func TestHasSupportedIntegration(t *testing.T) {
	tests := []struct {
		name            string
		integrationName string
		want            bool
	}{
		{name: "PostgreSQL", integrationName: "postgres", want: true},
		{name: "MySQL", integrationName: "mysql", want: true},
		{name: "SAP HANA", integrationName: "sap_hana", want: true},
		{name: "SQL Server", integrationName: "sqlserver", want: true},
		{name: "Oracle", integrationName: "oracle", want: true},
		{name: "unsupported integration", integrationName: "redisdb", want: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := integration.Config{
				Name:      test.integrationName,
				Instances: []integration.Data{integration.Data("data_observability:\n  enabled: true\n")},
			}
			c, _ := newStreamComponent(t, []integration.Config{cfg})
			assert.Equal(t, test.want, c.hasSupportedIntegration())
		})
	}
}

// --- Stream() lifecycle tests ---

func TestStream_InitialEmptyChangesSentImmediately(t *testing.T) {
	c, _ := newStreamComponent(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	outCh := c.Stream(ctx)

	select {
	case changes, ok := <-outCh:
		require.True(t, ok, "channel should be open")
		assert.True(t, changes.IsEmpty(), "first message should be an empty ConfigChanges to unblock LoadAndRun")
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial empty ConfigChanges")
	}
}

func TestStream_ContextCancel_ClosesChannel(t *testing.T) {
	c, _ := newStreamComponent(t, nil)
	ctx, cancel := context.WithCancel(context.Background())

	outCh := c.Stream(ctx)
	<-outCh // drain initial empty

	cancel()

	select {
	case _, ok := <-outCh:
		assert.False(t, ok, "channel must be closed after context cancellation")
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for channel to close after context cancellation")
	}
}

func TestStream_SubscribesImmediatelyWhenPostgresAvailable(t *testing.T) {
	// When postgres is already configured with data_observability.enabled, Stream() must
	// subscribe to RC without waiting for the 10-second polling ticker.
	postgresCfg := integration.Config{
		Name:      "postgres",
		Instances: []integration.Data{integration.Data("host: localhost\ndbname: mydb\ndata_observability:\n  enabled: true\n")},
	}
	c, rc := newStreamComponent(t, []integration.Config{postgresCfg})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c.Stream(ctx)

	fn := waitSubscribe(t, rc)
	assert.NotNil(t, fn)
}

func TestStream_NoPostgresAvailable_DoesNotSubscribeImmediately(t *testing.T) {
	// Without postgres, Subscribe must not be called before the first ticker tick (10s).
	synctest.Test(t, func(t *testing.T) {
		c, rc := newStreamComponent(t, nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		c.Stream(ctx)

		// Wait until every goroutine is blocked, so the stream had its chance to subscribe.
		synctest.Wait()
		assert.Zero(t, rc.Subscribers(string(data.ProductDOQueryActions)),
			"Subscribe should not be called immediately when no postgres integration is configured")
	})
}

// --- RC callback delivery tests ---

func TestStream_RCCallback_DeliverChangesToChannel(t *testing.T) {
	postgresCfg := integration.Config{
		Name:      "postgres",
		Instances: []integration.Data{integration.Data("host: localhost\ndbname: mydb\ndata_observability:\n  enabled: true\n")},
	}
	c, rc := newStreamComponent(t, []integration.Config{postgresCfg})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	outCh := c.Stream(ctx)
	<-outCh // drain initial empty

	triggerRC := waitSubscribe(t, rc)

	payload := buildPayloadJSON(t, "cfg-1", "localhost", singleQuery)
	triggerRC(
		map[string]state.RawConfig{"path/cfg-1": {Config: payload, Metadata: state.Metadata{ID: "rc-id-1"}}},
		func(string, state.ApplyStatus) {},
	)

	select {
	case changes := <-outCh:
		require.Len(t, changes.Schedule, 1)
		assert.Equal(t, "postgres", changes.Schedule[0].Name)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for ConfigChanges from RC callback")
	}
}

// TestStream_ChannelReplace_PreservesUnschedule covers this capacity-one channel sequence:
//
//	update 1 (consumed by autodiscovery)
//	  Schedule:   cfg-A(db-a + query), remainder-b(db-b without queries)
//	  Active now: cfg-A, remainder-b
//
//	update 2 (left buffered in outCh)
//	  Unschedule: cfg-A, remainder-b
//	  Schedule:   original base config
//
//	update 3 arrives while update 2 occupies outCh
//	  Unschedule: original base config
//	  Schedule:   remainder-a(db-a without queries), cfg-B(db-b + query)
//
// sendChanges removes update 2 from the full channel. It prepends update 2's Unschedules to
// update 3 so autodiscovery still removes cfg-A and remainder-b, which it activated from
// update 1. It discards update 2's Schedule because restoring the original base config is
// stale once update 3 applies cfg-B.
func TestStream_ChannelReplace_PreservesUnschedule(t *testing.T) {
	// Use two instances because applying one query action splits the base config into two
	// scheduled configs: the matched instance with its query and the unmatched remainder.
	postgresCfg := integration.Config{
		Name: "postgres",
		Instances: []integration.Data{
			integration.Data("host: db-a.internal\ndbname: db-a\ndata_observability:\n  enabled: true\n"),
			integration.Data("host: db-b.internal\ndbname: db-b\ndata_observability:\n  enabled: true\n"),
		},
	}
	c, rc := newStreamComponent(t, []integration.Config{postgresCfg})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	outCh := c.Stream(ctx)
	<-outCh // drain initial empty

	triggerRC := waitSubscribe(t, rc)
	noStatus := func(string, state.ApplyStatus) {}

	// Update 1 targets db-a. Consume the update to simulate autodiscovery applying both
	// scheduled configs. Their digests are their identities in Unschedule: saving them here
	// lets the final assertion prove that sendChanges carried forward the exact two removals
	// from buffered update 2, rather than merely returning two Unschedule entries.
	payload1 := buildPayloadJSON(t, "cfg-A", "db-a.internal", singleQuery)
	triggerRC(map[string]state.RawConfig{"path/cfg-A": {Config: payload1}}, noStatus)
	update1 := <-outCh
	require.Len(t, update1.Schedule, 2, "update 1 should schedule cfg-A and the db-b remainder")
	update1ScheduleDigests := make([]string, 0, len(update1.Schedule))
	for _, cfg := range update1.Schedule {
		update1ScheduleDigests = append(update1ScheduleDigests, cfg.Digest())
	}

	// Update 2 removes cfg-A. It therefore unschedules both configs applied in update 1 and
	// schedules the original two-instance base config as their replacement. Leave this update
	// unread so it occupies the channel when update 3 arrives.
	removeA, _ := json.Marshal(DOQueryPayload{ConfigID: "cfg-A"})
	triggerRC(map[string]state.RawConfig{"path/cfg-A": {Config: removeA}}, noStatus)
	// Do not read outCh: update 2 must remain buffered for this regression scenario.

	// Update 3 targets db-b while update 2 is buffered. The latest snapshot schedules cfg-B
	// for db-b plus the db-a remainder, and unschedules the original base config. sendChanges
	// must also carry forward update 2's two Unschedules, but must discard update 2's now-stale
	// base restoration.
	payload3 := buildPayloadJSON(t, "cfg-B", "db-b.internal", singleQuery)
	triggerRC(map[string]state.RawConfig{"path/cfg-B": {Config: payload3}}, noStatus)

	select {
	case changes := <-outCh:
		require.Len(t, changes.Schedule, 2, "should contain cfg-B and its remainder (dropped base restoration is discarded)")

		// Assert the identities and roles of the two latest configs, not only their count. This
		// catches the regression where update 2's stale base restoration survives replacement.
		scheduledHosts := make(map[string]bool, len(changes.Schedule))
		for _, cfg := range changes.Schedule {
			assert.NotEqual(t, postgresCfg.Digest(), cfg.Digest(), "dropped base restoration must not be scheduled")
			require.Len(t, cfg.Instances, 1)
			var instance map[string]any
			require.NoError(t, yaml.Unmarshal(cfg.Instances[0], &instance))
			host, _ := instance["host"].(string)
			scheduledHosts[host] = true
			doConfig, _ := instance["data_observability"].(map[string]any)
			_, hasQueries := doConfig["queries"]
			switch host {
			case "db-a.internal":
				assert.False(t, hasQueries, "db-a should be the plain remainder instance")
			case "db-b.internal":
				assert.True(t, hasQueries, "db-b should be the latest DO check")
			default:
				t.Errorf("unexpected scheduled host %q", host)
			}
		}
		assert.Equal(t, map[string]bool{"db-a.internal": true, "db-b.internal": true}, scheduledHosts)

		// The final update must remove exactly three configs: cfg-A and remainder-b (identified
		// by the update-1 digests), carried forward from dropped update 2, plus the original base
		// removed by update 3. Without the first two exact digests, autodiscovery would keep one
		// or both update-1 configs active alongside cfg-B.
		expectedUnscheduleDigests := append(append([]string(nil), update1ScheduleDigests...), postgresCfg.Digest())
		actualUnscheduleDigests := make([]string, 0, len(changes.Unschedule))
		for _, cfg := range changes.Unschedule {
			actualUnscheduleDigests = append(actualUnscheduleDigests, cfg.Digest())
		}
		assert.ElementsMatch(t, expectedUnscheduleDigests, actualUnscheduleDigests)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for merged ConfigChanges")
	}
}

// TestStream_NoPanicAfterContextCancel verifies that an RC callback firing after
// context cancellation does not panic by writing to the closed outCh.
func TestStream_NoPanicAfterContextCancel(t *testing.T) {
	postgresCfg := integration.Config{
		Name:      "postgres",
		Instances: []integration.Data{integration.Data("host: localhost\ndbname: mydb\ndata_observability:\n  enabled: true\n")},
	}
	c, rc := newStreamComponent(t, []integration.Config{postgresCfg})
	ctx, cancel := context.WithCancel(context.Background())

	outCh := c.Stream(ctx)
	<-outCh // drain initial empty

	triggerRC := waitSubscribe(t, rc)

	// Cancel and wait for outCh to close (signals the goroutine has exited and closed=true).
	cancel()
	for ch := range outCh { //nolint:revive
		_ = ch
	}

	// Trigger RC callback after shutdown — must not panic (write to closed channel).
	assert.NotPanics(t, func() {
		payload := buildPayloadJSON(t, "cfg-post-cancel", "localhost", singleQuery)
		triggerRC(
			map[string]state.RawConfig{"path/cfg-post-cancel": {Config: payload}},
			func(string, state.ApplyStatus) {},
		)
	})
}

func TestOracleStreamFollowsScheduledConfig(t *testing.T) {
	base := oracleTestConfig()
	reloaded := base
	reloaded.Instances = []integration.Data{
		integration.Data(string(base.Instances[0]) + "after_reload: true\n"),
		base.Instances[1],
	}
	c, rc := newStreamComponent(t, []integration.Config{base})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	out := c.Stream(ctx)
	<-out
	trigger := waitSubscribe(t, rc)

	target := "db:1521/sales"
	configID := "manual-oracle"
	valid := oracleTestQuery("orcl.SALES")
	apply := func(payload []byte, want state.ApplyState) state.ApplyStatus {
		t.Helper()
		var result state.ApplyStatus
		called := false
		trigger(map[string]state.RawConfig{
			"path": {Config: payload, Metadata: state.Metadata{ID: "remote-id"}},
		}, func(path string, status state.ApplyStatus) {
			called = true
			assert.Equal(t, "path", path)
			assert.Equal(t, want, status.State, status.Error)
			result = status
		})
		require.True(t, called)
		require.Empty(t, out, "Oracle must never schedule config replacements")
		return result
	}
	lookup := func(cfg integration.Config, index int) []string {
		t.Helper()
		plans := c.oracle.lookup(cfg.FastDigest(), identifyInstanceConfig(cfg.Instances[index]))
		var ids []string
		for _, plan := range plans {
			var queries []map[string]any
			require.NoError(t, yaml.Unmarshal([]byte(plan.QueriesYAML), &queries))
			require.Len(t, queries, 1)
			require.Equal(t, valid.Query, queries[0]["query"])
			ids = append(ids, plan.ConfigID)
		}
		return ids
	}

	apply(buildPayloadJSON(t, configID, target, []QuerySpec{valid}), state.ApplyStateAcknowledged)
	require.Equal(t, []string{"remote-id"}, lookup(base, 0))
	require.Empty(t, lookup(base, 1))
	basePlan := c.oracle.lookup(base.FastDigest(), identifyInstanceConfig(base.Instances[0]))[0]
	apply(buildPayloadJSON(t, configID, target, []QuerySpec{valid}), state.ApplyStateAcknowledged)
	require.Same(t, basePlan.Context, c.oracle.lookup(base.FastDigest(), identifyInstanceConfig(base.Instances[0]))[0].Context)
	require.NoError(t, basePlan.Context.Err())

	for _, tc := range []struct {
		field  string
		change func(*QuerySpec)
	}{
		{"dbname", func(q *QuerySpec) { q.DBName = " " }},
		{"query", func(q *QuerySpec) { q.Query = "\n" }},
		{"timeout_seconds", func(q *QuerySpec) { q.TimeoutSeconds = 0 }},
		{"schedule", func(q *QuerySpec) { q.Schedule = "@daily" }},
	} {
		invalid := valid
		tc.change(&invalid)
		status := apply(buildPayloadJSON(t, configID, target, []QuerySpec{valid, invalid}), state.ApplyStateError)
		require.Contains(t, status.Error, tc.field)
		require.Equal(t, []string{"remote-id"}, lookup(base, 0))
		plans := c.oracle.lookup(base.FastDigest(), identifyInstanceConfig(base.Instances[0]))
		require.Same(t, basePlan.Context, plans[0].Context)
		require.NoError(t, basePlan.Context.Err())
	}

	// Keep the established target when another integration starts matching the manual ID.
	postgres := integration.Config{Name: "postgres", Instances: []integration.Data{
		integration.Data("host: db:1521/sales\ndata_observability:\n  enabled: true\n"),
	}}
	c.ac.(*mockAutodiscovery).configs = []integration.Config{postgres, base}
	apply(buildPayloadJSON(t, configID, target, []QuerySpec{valid}), state.ApplyStateAcknowledged)
	require.Equal(t, []string{"remote-id"}, lookup(base, 0))

	clusterOnly := reloaded
	clusterOnly.ClusterCheck = true
	clusterBase := base
	clusterBase.ClusterCheck = true
	require.Equal(t, base.FastDigest(), clusterBase.FastDigest())
	c.oracle.Schedule([]integration.Config{base, clusterOnly, clusterBase})
	require.Empty(t, lookup(clusterOnly, 0))
	require.Equal(t, base, c.oracle.configs[base.FastDigest()])
	c.oracle.Unschedule([]integration.Config{clusterBase})
	require.Equal(t, []string{"remote-id"}, lookup(base, 0))
	require.NoError(t, basePlan.Context.Err())

	excluded := reloaded
	excluded.MetricsExcluded = true
	c.oracle.Schedule([]integration.Config{excluded})
	require.Equal(t, []string{"remote-id"}, lookup(base, 0))
	require.NoError(t, basePlan.Context.Err())

	c.oracle.Schedule([]integration.Config{reloaded})
	require.ErrorIs(t, basePlan.Context.Err(), context.Canceled)
	require.Empty(t, lookup(base, 0), "ambiguity must clear the old plan")
	require.Empty(t, lookup(reloaded, 0))

	c.oracle.Unschedule([]integration.Config{base})
	require.Empty(t, lookup(base, 0))
	require.Equal(t, []string{"remote-id"}, lookup(reloaded, 0))
	require.Empty(t, lookup(reloaded, 1))

	reloadedPlan := c.oracle.lookup(reloaded.FastDigest(), identifyInstanceConfig(reloaded.Instances[0]))[0]
	apply(buildPayloadJSON(t, configID, target, nil), state.ApplyStateAcknowledged)
	require.ErrorIs(t, reloadedPlan.Context.Err(), context.Canceled)
	require.Empty(t, lookup(reloaded, 0))

	apply(buildPayloadJSON(t, "do-oracle-test", target, []QuerySpec{valid}), state.ApplyStateAcknowledged)
	require.Equal(t, []string{"remote-id"}, lookup(reloaded, 0))
	c.oracle.Stop()
	require.Empty(t, lookup(reloaded, 0))
}

func TestOracleStreamFollowsMetricsExclusion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, rc := newStreamComponent(t, nil)
		controller := scheduler.NewControllerAndStart()
		defer controller.Stop()
		controller.Register(c.String(), c.oracle, true)

		base := oracleTestConfig()
		controller.ApplyChanges(integration.ConfigChanges{Schedule: []integration.Config{base}})
		synctest.Wait()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		out := c.Stream(ctx)
		<-out
		payload := buildPayloadJSON(t, "do-oracle-sales", "db:1521/sales", []QuerySpec{oracleTestQuery("orcl.SALES")})
		waitSubscribe(t, rc)(map[string]state.RawConfig{"path": {Config: payload}}, func(_ string, status state.ApplyStatus) {
			require.Equal(t, state.ApplyStateAcknowledged, status.State, status.Error)
		})

		lookup := func() []doqueryactions.OracleQueryPlan {
			return c.oracle.lookup(base.FastDigest(), identifyInstanceConfig(base.Instances[0]))
		}
		changeExclusion := func(before, after integration.Config) {
			controller.ApplyChanges(integration.ConfigChanges{
				Unschedule: []integration.Config{before},
				Schedule:   []integration.Config{after},
			})
			synctest.Wait()
		}

		plans := lookup()
		require.Len(t, plans, 1)
		original := plans[0]

		logsExcluded := base
		logsExcluded.LogsExcluded = true
		changeExclusion(base, logsExcluded)
		plans = lookup()
		require.Len(t, plans, 1)
		require.Same(t, original.Context, plans[0].Context)
		require.NoError(t, original.Context.Err())

		metricsExcluded := logsExcluded
		metricsExcluded.MetricsExcluded = true
		changeExclusion(logsExcluded, metricsExcluded)
		require.Empty(t, lookup())
		require.ErrorIs(t, original.Context.Err(), context.Canceled)

		changeExclusion(metricsExcluded, logsExcluded)
		plans = lookup()
		require.Len(t, plans, 1)
		require.Equal(t, original.ConfigID, plans[0].ConfigID)
		require.NoError(t, plans[0].Context.Err())
	})
}

func TestOracleStreamMatchingScopeAndOptIn(t *testing.T) {
	base := oracleTestConfig()
	disabled := base
	disabled.Instances = []integration.Data{
		integration.Data("server: db\nservice_name: sales\ndata_observability:\n  enabled: false\n"),
	}
	postgres := integration.Config{Name: "postgres", Instances: []integration.Data{
		integration.Data("host: db:1521/sales\ndata_observability:\n  enabled: true\n"),
	}}
	for _, tc := range []struct {
		name     string
		configID string
		configs  []integration.Config
		want     string
	}{
		{"disabled Oracle", "do-oracle-sales", []integration.Config{postgres, disabled}, ""},
		{"scoped Oracle", "do-oracle-sales", []integration.Config{postgres, disabled, base}, "oracle"},
		{"scoped Postgres", "do-sales", []integration.Config{base, postgres}, "postgres"},
		{"manual Oracle first", "manual-sales", []integration.Config{base, postgres}, "oracle"},
		{"manual Postgres first", "manual-sales", []integration.Config{postgres, base}, "postgres"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rc := newStreamComponent(t, tc.configs)
			out := c.Stream(t.Context())
			require.Equal(t, integration.ConfigChanges{}, <-out)
			trigger := waitSubscribe(t, rc)
			statuses := map[string]state.ApplyStatus{}
			trigger(map[string]state.RawConfig{
				"sales": {Config: buildPayloadJSON(t, tc.configID, "db:1521/sales", []QuerySpec{oracleTestQuery("orcl.SALES")})},
			}, func(path string, status state.ApplyStatus) { statuses[path] = status })
			require.Contains(t, statuses, "sales")
			status := statuses["sales"]
			plans := c.oracle.lookup(base.FastDigest(), identifyInstanceConfig(base.Instances[0]))
			assert.Empty(t, c.oracle.lookup(disabled.FastDigest(), identifyInstanceConfig(disabled.Instances[0])))
			switch tc.want {
			case "":
				assert.Equal(t, state.ApplyStateError, status.State)
				assert.Empty(t, plans)
				assert.Empty(t, out)
			case "oracle":
				assert.Equal(t, state.ApplyStateAcknowledged, status.State, status.Error)
				require.Len(t, plans, 1)
				assert.Equal(t, tc.configID, plans[0].ConfigID)
				assert.Empty(t, out)
			case "postgres":
				assert.Equal(t, state.ApplyStateAcknowledged, status.State, status.Error)
				assert.Empty(t, plans)
				require.Len(t, out, 1)
				changes := <-out
				require.Len(t, changes.Schedule, 1)
				assert.Equal(t, "postgres", changes.Schedule[0].Name)
				assert.Equal(t, []integration.Config{postgres}, changes.Unschedule)
			}
		})
	}
}

func TestOracleStreamMatchesConfigScheduledAfterRCUpdate(t *testing.T) {
	postgres := integration.Config{Name: "postgres", Instances: []integration.Data{
		integration.Data("host: db:1521/sales\ndata_observability:\n  enabled: true\n"),
	}}
	c, rc := newStreamComponent(t, []integration.Config{postgres})
	out := c.Stream(t.Context())
	require.Equal(t, integration.ConfigChanges{}, <-out)

	base := oracleTestConfig()
	lookup := func() []doqueryactions.OracleQueryPlan {
		return c.oracle.lookup(base.FastDigest(), identifyInstanceConfig(base.Instances[0]))
	}
	payload := buildPayloadJSON(t, "do-oracle-sales", "db:1521/sales", []QuerySpec{oracleTestQuery("orcl.SALES")})
	statuses := map[string]state.ApplyStatus{}
	waitSubscribe(t, rc)(map[string]state.RawConfig{
		"sales": {Config: payload, Metadata: state.Metadata{ID: "rc-sales"}},
	}, func(path string, status state.ApplyStatus) { statuses[path] = status })
	require.Contains(t, statuses, "sales")
	assert.Equal(t, state.ApplyStateError, statuses["sales"].State)
	assert.Contains(t, statuses["sales"].Error, "no supported integration config found")
	require.Empty(t, lookup())
	require.Empty(t, out)

	c.oracle.Schedule([]integration.Config{base})
	plans := lookup()
	require.Len(t, plans, 1)
	assert.Equal(t, "rc-sales", plans[0].ConfigID)
}

func TestOracleStreamRejectsAmbiguousEndpoint(t *testing.T) {
	base := oracleTestConfig()
	second := base
	second.Source = "file:reporting.yaml"
	second.Instances = []integration.Data{integration.Data("server: db\nservice_name: sales\nusername: reporting\ndata_observability:\n  enabled: true\n")}
	combined := base
	combined.Instances = append([]integration.Data{base.Instances[0], base.Instances[1]}, second.Instances...)
	for name, configs := range map[string][]integration.Config{
		"same file":      {combined},
		"separate files": {base, second},
	} {
		t.Run(name, func(t *testing.T) {
			c, rc := newStreamComponent(t, configs)
			out := c.Stream(t.Context())
			require.Equal(t, integration.ConfigChanges{}, <-out)
			trigger := waitSubscribe(t, rc)
			statuses := map[string]state.ApplyStatus{}
			trigger(map[string]state.RawConfig{
				"sales": {Config: buildPayloadJSON(t, "do-oracle-sales", "db:1521/sales", []QuerySpec{oracleTestQuery("orcl.SALES")})},
			}, func(path string, status state.ApplyStatus) { statuses[path] = status })
			require.Equal(t, state.ApplyStateError, statuses["sales"].State)
			assert.Contains(t, statuses["sales"].Error, "ambiguous Oracle instance match")
			for _, cfg := range configs {
				for _, instance := range cfg.Instances {
					assert.Empty(t, c.oracle.lookup(cfg.FastDigest(), identifyInstanceConfig(instance)))
				}
			}
			assert.Empty(t, out)
		})
	}
}

func TestOracleStreamMultipleTargets(t *testing.T) {
	base := oracleTestConfig()
	c, rc := newStreamComponent(t, []integration.Config{base})
	out := c.Stream(t.Context())
	require.Equal(t, integration.ConfigChanges{}, <-out)
	trigger := waitSubscribe(t, rc)
	apply := func(updates map[string]state.RawConfig) {
		t.Helper()
		statuses := map[string]state.ApplyStatus{}
		trigger(updates, func(path string, status state.ApplyStatus) { statuses[path] = status })
		require.Len(t, statuses, len(updates))
		for path := range updates {
			require.Equal(t, state.ApplyStateAcknowledged, statuses[path].State, statuses[path].Error)
		}
		require.Empty(t, out, "Oracle must never schedule config replacements")
	}
	sales := oracleTestQuery("orcl.SALES")
	sales.MonitorID = 123
	sales.TimeoutSeconds = 5
	sales.Entity = EntityMetadata{Platform: "oracle", Account: "custom"}
	sales.CustomSQLSelectFields = &CustomSQLSelectFields{MetricConfigID: 42, EntityID: "entity"}
	updates := map[string]state.RawConfig{
		"sales": {Config: buildPayloadJSON(t, "do-oracle-sales", "db:1521/sales", []QuerySpec{sales}), Metadata: state.Metadata{ID: "rc-sales"}},
		"hr":    {Config: buildPayloadJSON(t, "do-oracle-hr", "db:1521/hr", []QuerySpec{oracleTestQuery("orcl.HR")})},
	}
	lookup := func(index int) []doqueryactions.OracleQueryPlan {
		return c.oracle.lookup(base.FastDigest(), identifyInstanceConfig(base.Instances[index]))
	}

	apply(updates)
	require.Len(t, lookup(0), 1)
	require.Len(t, lookup(1), 1)
	salesPlan, hrPlan := lookup(0)[0], lookup(1)[0]
	assert.Equal(t, "rc-sales", salesPlan.ConfigID)
	assert.Equal(t, "do-oracle-hr", hrPlan.ConfigID)
	var queries []map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(salesPlan.QueriesYAML), &queries))
	require.Len(t, queries, 1)
	assert.Equal(t, "orcl.SALES", queries[0]["dbname"])
	assert.Equal(t, 123, queries[0]["monitor_id"])
	assert.Equal(t, 5000, queries[0]["query_timeout"])
	assert.Equal(t, map[string]any{"metric_config_id": 42, "entity_id": "entity"}, queries[0]["custom_sql_select_fields"])

	sales.Query = "SELECT 2 FROM dual"
	updates["sales"] = state.RawConfig{
		Config: buildPayloadJSON(t, "do-oracle-sales", "db:1521/sales", []QuerySpec{sales}), Metadata: state.Metadata{ID: "rc-sales"},
	}
	apply(updates)
	assert.ErrorIs(t, salesPlan.Context.Err(), context.Canceled)
	require.Len(t, lookup(0), 1)
	replacement := lookup(0)[0]
	require.NoError(t, yaml.Unmarshal([]byte(replacement.QueriesYAML), &queries))
	require.Len(t, queries, 1)
	assert.Equal(t, sales.Query, queries[0]["query"])
	require.Len(t, lookup(1), 1)
	assert.Same(t, hrPlan.Context, lookup(1)[0].Context)
	assert.NoError(t, hrPlan.Context.Err())

	delete(updates, "sales")
	apply(updates)
	assert.Empty(t, lookup(0))
	assert.ErrorIs(t, replacement.Context.Err(), context.Canceled)
	require.Len(t, lookup(1), 1)
	assert.Same(t, hrPlan.Context, lookup(1)[0].Context)

	apply(nil)
	assert.Empty(t, lookup(1))
	assert.ErrorIs(t, hrPlan.Context.Err(), context.Canceled)
}
