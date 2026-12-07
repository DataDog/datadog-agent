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
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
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

// newStreamComponent builds a minimal component wired for Stream() tests.
func newStreamComponent(t *testing.T, postgresConfigs []integration.Config) (*component, *rcmock.Component) {
	t.Helper()
	rc := newMockRCClient()
	c := &component{
		log:           logmock.New(t),
		ac:            newMockAutodiscovery(t, postgresConfigs),
		rcclient:      rc,
		activeConfigs: make(map[string]activeConfigEntry),
		managedBases:  make(map[string]*managedBaseEntry),
	}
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

func TestOracleStreamDeliversRemoteConfig(t *testing.T) {
	c, rc := newStreamComponent(t, []integration.Config{oracleTestConfig()})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := c.Stream(ctx)
	<-out
	trigger := waitSubscribe(t, rc)
	trigger(map[string]state.RawConfig{
		"path": {Config: buildPayloadJSON(t, "do-oracle-test", "db:1521/sales", []QuerySpec{oracleTestQuery("orcl.SALES")})},
	}, func(_ string, status state.ApplyStatus) { assert.Equal(t, state.ApplyStateAcknowledged, status.State) })
	select {
	case changes := <-out:
		assert.Len(t, changes.Schedule, 2)
		assert.Len(t, changes.Unschedule, 1)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for Oracle configuration")
	}
	cancel()
	select {
	case _, ok := <-out:
		assert.False(t, ok)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for stream shutdown")
	}
}

type oracleOwnerTestAD struct {
	*mockAutodiscovery
	configs      map[uint64]integration.Config
	revision     chan struct{}
	replacements map[uint64][]integration.Config
	beforeApply  func()
}

func (ac *oracleOwnerTestAD) GetProviderConfigs(string) (map[uint64]integration.Config, <-chan struct{}) {
	return ac.configs, ac.revision
}

func (ac *oracleOwnerTestAD) ApplyProviderConfigReplacements(_ string, revision <-chan struct{}, replacements map[uint64][]integration.Config) bool {
	if ac.beforeApply != nil {
		ac.beforeApply()
	}
	if revision != ac.revision {
		return false
	}
	ac.replacements = replacements
	return true
}

func (ac *oracleOwnerTestAD) publish(configs map[uint64]integration.Config) {
	ac.configs = configs
	previous := ac.revision
	ac.revision = make(chan struct{})
	close(previous)
}

func TestOracleStreamReconcilesOwnerRevisions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := oracleTestConfig()
		changed := base
		changed.Instances = []integration.Data{integration.Data(string(base.Instances[0]) + "after_reload: true\n"), base.Instances[1]}
		c, rc := newStreamComponent(t, []integration.Config{base})
		owner := &oracleOwnerTestAD{
			mockAutodiscovery: c.ac.(*mockAutodiscovery),
			configs:           map[uint64]integration.Config{1: base},
			revision:          make(chan struct{}),
		}
		c.ac = owner
		lifetime, stop := context.WithCancel(t.Context())
		defer stop()
		c.lifetime = lifetime
		out := c.Stream(t.Context())
		<-out
		synctest.Wait()
		require.Equal(t, 1, rc.Subscribers(string(data.ProductDOQueryActions)))

		apply := func(payload []byte, want state.ApplyState) {
			t.Helper()
			count := 0
			rc.Update(
				string(data.ProductDOQueryActions),
				map[string]state.RawConfig{"path": {Config: payload, Metadata: state.Metadata{ID: "remote-id"}}},
				func(path string, status state.ApplyStatus) {
					require.Equal(t, "path", path)
					require.Equal(t, want, status.State, status.Error)
					count++
				},
			)
			require.Equal(t, 1, count)
			synctest.Wait()
			require.Equal(t, 1, count)
			require.Empty(t, out, "Oracle changes must not use the legacy stream")
		}

		configID := "manual-oracle"
		valid := oracleTestQuery("orcl.SALES")
		apply(buildPayloadJSON(t, configID, "db:1521/sales", []QuerySpec{valid}), state.ApplyStateAcknowledged)
		require.Len(t, owner.replacements[1], 2)
		require.Equal(t, c.String(), owner.replacements[1][0].Provider)
		require.Contains(t, string(owner.replacements[1][0].Instances[0]), "config_id: remote-id")
		require.Equal(t, base.Instances[1:], owner.replacements[1][1].Instances)

		apply([]byte("{"), state.ApplyStateError)
		require.Empty(t, owner.replacements)

		apply(buildPayloadJSON(t, configID, "db:1521/sales", []QuerySpec{valid}), state.ApplyStateAcknowledged)
		invalid := valid
		invalid.TimeoutSeconds = 0
		apply(buildPayloadJSON(t, configID, "db:1521/sales", []QuerySpec{invalid}), state.ApplyStateError)
		require.Len(t, owner.replacements[1], 2)

		postgres := integration.Config{
			Name:      "postgres",
			Instances: []integration.Data{integration.Data("host: db:1521/sales\ndata_observability:\n  enabled: true\n")},
		}
		owner.mockAutodiscovery.configs = []integration.Config{postgres, changed}

		owner.publish(map[uint64]integration.Config{2: changed})
		synctest.Wait()
		require.NotContains(t, owner.replacements, uint64(1))
		require.Len(t, owner.replacements[2], 2)
		require.Contains(t, string(owner.replacements[2][0].Instances[0]), "after_reload: true")
		apply(buildPayloadJSON(t, configID, "db:1521/sales", []QuerySpec{valid}), state.ApplyStateAcknowledged)

		owner.publish(map[uint64]integration.Config{1: base, 2: changed})
		synctest.Wait()
		require.Empty(t, owner.replacements, "two owners with the same source and endpoint are ambiguous")
		owner.publish(map[uint64]integration.Config{2: changed})
		synctest.Wait()
		require.Len(t, owner.replacements[2], 2)

		owner.publish(nil)
		synctest.Wait()
		require.Empty(t, owner.replacements)

		otherQuery := oracleTestQuery("orcl.OTHER")
		apply(buildPayloadJSON(t, configID, "db:1521/other", []QuerySpec{otherQuery}), state.ApplyStateError)
		owner.publish(map[uint64]integration.Config{2: changed})
		synctest.Wait()
		require.Empty(t, owner.replacements, "a valid change to an unmatched target replaces the old intent")

		other := base
		other.Instances = []integration.Data{integration.Data("server: db\nservice_name: other\ndata_observability:\n  enabled: true\n")}
		owner.publish(map[uint64]integration.Config{3: other})
		synctest.Wait()
		require.Len(t, owner.replacements[3], 1)
		require.Contains(t, string(owner.replacements[3][0].Instances[0]), "dbname: orcl.OTHER")

		owner.beforeApply = func() {
			owner.beforeApply = nil
			owner.publish(map[uint64]integration.Config{4: other})
		}
		rc.Update(string(data.ProductDOQueryActions), nil, func(string, state.ApplyStatus) {
			t.Error("empty snapshot has no status to report")
		})
		synctest.Wait()
		require.Empty(t, owner.replacements)
		owner.publish(map[uint64]integration.Config{5: other})
		synctest.Wait()
		require.Empty(t, owner.replacements, "deleted intents are not replayed")

		apply(buildPayloadJSON(t, configID, "db:1521/other", []QuerySpec{otherQuery}), state.ApplyStateAcknowledged)
		warehouse := integration.Config{Name: "postgres", Instances: []integration.Data{
			integration.Data("host: warehouse\ndata_observability:\n  enabled: true\n"),
		}}
		owner.mockAutodiscovery.configs = []integration.Config{warehouse, other}
		rc.Update(string(data.ProductDOQueryActions), map[string]state.RawConfig{
			"path": {Config: buildPayloadJSON(t, configID, "warehouse", singleQuery)},
		}, func(_ string, status state.ApplyStatus) {
			require.Equal(t, state.ApplyStateAcknowledged, status.State, status.Error)
		})
		select {
		case changes := <-out:
			require.Len(t, changes.Schedule, 1)
			require.Equal(t, "postgres", changes.Schedule[0].Name)
		default:
			t.Fatal("explicit retarget to PostgreSQL did not produce stream changes")
		}
		require.Empty(t, owner.replacements)

		stop()
		_, ok := <-out
		require.False(t, ok)
		owner.beforeApply = func() { t.Error("watcher or RC callback ran after cancellation") }
		owner.publish(map[uint64]integration.Config{6: other})
		rc.Update(string(data.ProductDOQueryActions), nil, func(string, state.ApplyStatus) {
			t.Error("canceled callback reported status")
		})
	})
}

func TestOracleStreamRetriesStaleRevisions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := oracleTestConfig()
		c, rc := newStreamComponent(t, []integration.Config{base})
		owner := &oracleOwnerTestAD{
			mockAutodiscovery: c.ac.(*mockAutodiscovery),
			configs:           map[uint64]integration.Config{1: base},
			revision:          make(chan struct{}),
		}
		c.ac = owner
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		out := c.Stream(ctx)
		<-out
		synctest.Wait()

		var attempts uint64
		owner.beforeApply = func() {
			attempts++
			owner.publish(map[uint64]integration.Config{1 + attempts: base})
			if attempts == 3 {
				owner.beforeApply = nil
			}
		}
		statuses := make([]state.ApplyStatus, 0, 1)
		rc.Update(
			string(data.ProductDOQueryActions),
			map[string]state.RawConfig{"path": {Config: buildPayloadJSON(t, "do-oracle-test", "db:1521/sales", []QuerySpec{oracleTestQuery("orcl.SALES")})}},
			func(_ string, status state.ApplyStatus) {
				require.Equal(t, uint64(3), attempts)
				require.Empty(t, owner.replacements)
				statuses = append(statuses, status)
			},
		)
		require.Len(t, statuses, 1)
		require.Equal(t, state.ApplyStateError, statuses[0].State)

		synctest.Wait()
		require.Len(t, owner.replacements[4], 2)
		require.Len(t, statuses, 1, "the watcher replays intent without reporting RC status")
	})
}
