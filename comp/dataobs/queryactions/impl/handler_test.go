// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package queryactionsimpl

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"testing"
	"time"

	autodiscovery "github.com/DataDog/datadog-agent/comp/core/autodiscovery/def"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	noopautoconfig "github.com/DataDog/datadog-agent/comp/core/autodiscovery/noopimpl"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

const defaultTestIntegration = "postgres"

// mockAutodiscovery wraps a noop autodiscovery Component and overrides GetUnresolvedConfigs
// to return a fixed set of configs. This follows the same pattern as kafka_actions_test.go.
type mockAutodiscovery struct {
	autodiscovery.Component
	configs []integration.Config
}

func (m *mockAutodiscovery) GetUnresolvedConfigs() []integration.Config {
	return m.configs
}

func newMockAutodiscovery(t *testing.T, configs []integration.Config) autodiscovery.Component {
	t.Helper()
	return &mockAutodiscovery{
		Component: fxutil.Test[autodiscovery.Component](t, noopautoconfig.Module()),
		configs:   configs,
	}
}

func newTestComponentWithAC(t *testing.T, configs []integration.Config) *component {
	t.Helper()
	return &component{
		log:           logmock.New(t),
		ac:            newMockAutodiscovery(t, configs),
		activeConfigs: make(map[string]activeConfigEntry),
		managedBases:  make(map[string]*managedBaseEntry),
	}
}

func TestIsSupportedIntegration(t *testing.T) {
	for _, integrationName := range []string{"mysql", defaultTestIntegration, "sap_hana", "sqlserver", "oracle"} {
		t.Run(integrationName, func(t *testing.T) {
			assert.True(t, isSupportedIntegration(integrationName))
		})
	}

	for _, integrationName := range []string{"", "redis"} {
		t.Run(integrationName, func(t *testing.T) {
			assert.False(t, isSupportedIntegration(integrationName))
		})
	}
}

func TestIntegrationForConfigID(t *testing.T) {
	testCases := []struct {
		configID    string
		integration string
		matched     bool
	}{
		{configID: "do-0123456789abcdef", integration: "postgres", matched: true},
		{configID: "do-mysql-0123456789abcdef", integration: "mysql", matched: true},
		{configID: "do-mssql-0123456789abcdef", integration: "sqlserver", matched: true},
		{configID: "do-hana-0123456789abcdef", integration: "sap_hana", matched: true},
		{configID: "do-oracle-0123456789abcdef", integration: "oracle", matched: true},
		{configID: "manual-config", matched: false},
	}

	for _, testCase := range testCases {
		t.Run(testCase.configID, func(t *testing.T) {
			integrationName, ok := integrationForConfigID(testCase.configID)
			assert.Equal(t, testCase.matched, ok)
			assert.Equal(t, testCase.integration, integrationName)
		})
	}
}

func TestInstanceHasDOEnabled(t *testing.T) {
	assert.False(t, instanceHasDOEnabled(map[string]any{}))
	assert.False(t, instanceHasDOEnabled(map[string]any{"data_observability": "not-a-map"}))
	assert.False(t, instanceHasDOEnabled(map[string]any{"data_observability": map[string]any{}}))
	assert.False(t, instanceHasDOEnabled(map[string]any{"data_observability": map[string]any{"enabled": false}}))
	assert.True(t, instanceHasDOEnabled(map[string]any{"data_observability": map[string]any{"enabled": true}}))
}

func TestMatchesIdentifier_HostOnly(t *testing.T) {
	instance := map[string]any{"host": "localhost", "dbname": "production"}

	t.Run("matching host", func(t *testing.T) {
		dbID := &DBIdentifier{Type: "self-hosted", Host: "localhost"}
		assert.True(t, matchesIdentifier(instance, dbID))
	})

	t.Run("mismatching host", func(t *testing.T) {
		dbID := &DBIdentifier{Type: "self-hosted", Host: "otherhost"}
		assert.False(t, matchesIdentifier(instance, dbID))
	})

	t.Run("default identifier uses agent hostname for local host", func(t *testing.T) {
		dbID := &DBIdentifier{
			Type:          "self-hosted",
			Host:          "do-test-postgres-staging",
			AgentHostname: "do-test-postgres-staging",
		}
		assert.True(t, matchesIdentifier(instance, dbID))
	})
}

func TestInstanceMatchesIdentifier_MySQL(t *testing.T) {
	t.Run("host", func(t *testing.T) {
		instance := map[string]any{"host": "mysql.internal", "port": 3306}
		identifier := DBIdentifier{Type: "self-hosted", Host: "mysql.internal"}
		assert.True(t, instanceMatchesIdentifier(instance, identifier, "mysql"))
	})

	t.Run("host and port", func(t *testing.T) {
		instance := map[string]any{"host": "mysql.internal", "port": 3307}
		identifier := DBIdentifier{Type: "self-hosted", Host: "mysql.internal:3307"}
		assert.True(t, instanceMatchesIdentifier(instance, identifier, "mysql"))
	})

	testCases := []struct {
		name     string
		instance map[string]any
		target   string
	}{
		{
			name: "database identifier uses zero when port is absent",
			instance: map[string]any{
				"host": "localhost",
				"database_identifier": map[string]any{
					"template": "$resolved_hostname:$port",
				},
			},
			target: "do-test-mysql:0",
		},
		{
			name: "socket database identifier still uses zero when port is absent",
			instance: map[string]any{
				"host": "localhost",
				"sock": "/var/run/mysqld/mysqld.sock",
				"database_identifier": map[string]any{
					"template": "$resolved_hostname:$port",
				},
			},
			target: "do-test-mysql:0",
		},
		{
			name: "database identifier maps sock to mysql_sock",
			instance: map[string]any{
				"host": "localhost",
				"sock": "/var/run/mysqld/mysqld.sock",
				"database_identifier": map[string]any{
					"template": "$resolved_hostname:$mysql_sock",
				},
			},
			target: "do-test-mysql:/var/run/mysqld/mysqld.sock",
		},
		{
			name: "database identifier uses explicit port",
			instance: map[string]any{
				"host": "localhost",
				"port": 3307,
				"database_identifier": map[string]any{
					"template": "$resolved_hostname:$port",
				},
			},
			target: "do-test-mysql:3307",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			identifier := DBIdentifier{
				Type:          "self-hosted",
				Host:          testCase.target,
				AgentHostname: "do-test-mysql",
			}

			match := evaluateInstanceIdentifier(testCase.instance, identifier, "mysql", nil)
			require.True(t, match.matched)
			assert.Equal(t, "database_identifier", match.strategy)
			assert.Equal(t, testCase.target, match.renderedIdentifier)
			assert.True(t, match.renderable)
		})
	}

	t.Run("database identifier substitutes empty mysql_sock when sock is absent", func(t *testing.T) {
		identifier, ok := renderMySQLDatabaseIdentifierWithLookup(
			map[string]any{
				"host": "localhost",
				"database_identifier": map[string]any{
					"template": "$mysql_sock",
				},
			},
			"do-test-mysql",
			func(string) ([]string, error) {
				t.Fatal("local database hosts should not require a DNS lookup")
				return nil, nil
			},
		)

		require.True(t, ok)
		assert.Empty(t, identifier)
	})

}

func TestMatchesIdentifier_DatabaseIdentifierTemplate(t *testing.T) {
	instance := map[string]any{
		"host": "localhost",
		"port": 5432,
		"database_identifier": map[string]any{
			"template": "$resolved_hostname:$port",
		},
	}

	t.Run("uses agent hostname for local host", func(t *testing.T) {
		dbID := &DBIdentifier{
			Type:          "self-hosted",
			Host:          "do-test-postgres-staging:5432",
			AgentHostname: "do-test-postgres-staging",
		}
		assert.True(t, matchesIdentifier(instance, dbID))
	})

	t.Run("does not match a different port", func(t *testing.T) {
		dbID := &DBIdentifier{
			Type:          "self-hosted",
			Host:          "do-test-postgres-staging:5433",
			AgentHostname: "do-test-postgres-staging",
		}
		assert.False(t, matchesIdentifier(instance, dbID))
	})

	t.Run("uses default Postgres port", func(t *testing.T) {
		instanceWithoutPort := map[string]any{
			"host": "localhost",
			"database_identifier": map[string]any{
				"template": "$resolved_hostname:$port",
			},
		}
		dbID := &DBIdentifier{
			Type:          "self-hosted",
			Host:          "do-test-postgres-staging:5432",
			AgentHostname: "do-test-postgres-staging",
		}
		match := evaluateInstanceIdentifier(instanceWithoutPort, *dbID, "postgres", nil)
		require.True(t, match.matched)
		assert.Equal(t, "database_identifier", match.strategy)
		assert.Equal(t, "do-test-postgres-staging:5432", match.renderedIdentifier)
	})
}

func TestMatchesIdentifier_DatabaseIdentifierTemplateUsesTags(t *testing.T) {
	testCases := []struct {
		name string
		tags any
	}{
		{name: "YAML-decoded tags", tags: []any{"env:staging", "env:prod", "team:data-observability"}},
		{name: "typed tags", tags: []string{"env:staging", "env:prod", "team:data-observability"}},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			instance := map[string]any{
				"host": "db.internal",
				"port": 5432,
				"tags": testCase.tags,
				"database_identifier": map[string]any{
					"template": "${team}-$env-$host:$port",
				},
			}
			dbID := &DBIdentifier{Type: "self-hosted", Host: "data-observability-prod,staging-db.internal:5432"}

			assert.True(t, matchesIdentifier(instance, dbID))
		})
	}
}

func TestInstanceMatchesIdentifier_SapHanaDoesNotRenderDatabaseIdentifier(t *testing.T) {
	instance := map[string]any{
		"server": "sap.internal",
		"port":   39041,
		"database_identifier": map[string]any{
			"template": "rendered-sap-identifier",
		},
	}

	assert.False(t, instanceMatchesIdentifier(
		instance,
		DBIdentifier{Host: "rendered-sap-identifier"},
		"sap_hana",
	))
	assert.True(t, instanceMatchesIdentifier(
		instance,
		DBIdentifier{Host: "sap.internal:39041"},
		"sap_hana",
	))
}

func TestRenderDatabaseIdentifier_UsesAgentHostnameForSameResolvedIPv4(t *testing.T) {
	instance := map[string]any{
		"host": "postgres.internal",
		"database_identifier": map[string]any{
			"template": "$resolved_hostname:$port",
		},
	}
	lookup := func(host string) ([]string, error) {
		addresses := map[string][]string{
			"postgres.internal": {"10.20.30.40"},
			"agent.internal":    {"10.20.30.40"},
		}
		return addresses[host], nil
	}

	identifier, ok := renderDatabaseIdentifierWithLookup(
		instance,
		"agent.internal",
		"$resolved_hostname",
		postgresPortFallback,
		nil,
		lookup,
	)

	require.True(t, ok)
	assert.Equal(t, "agent.internal:5432", identifier)
}

func TestRenderDatabaseIdentifier_UsesDefaultPostgresTemplate(t *testing.T) {
	identifier, ok := renderDatabaseIdentifierWithLookup(
		map[string]any{"host": "localhost"},
		"agent.internal",
		"$resolved_hostname:$port",
		postgresPortFallback,
		nil,
		func(string) ([]string, error) {
			t.Fatal("local database hosts should not require a DNS lookup")
			return nil, nil
		},
	)

	require.True(t, ok)
	assert.Equal(t, "agent.internal:5432", identifier)
}

func TestMatchesIdentifier_RDS(t *testing.T) {
	instance := map[string]any{"host": "mydb.cluster-xxx.us-east-1.rds.amazonaws.com"}
	dbID := &DBIdentifier{Type: "rds", Host: "mydb.cluster-xxx.us-east-1.rds.amazonaws.com"}
	assert.True(t, matchesIdentifier(instance, dbID))

	dbID = &DBIdentifier{Type: "rds", Host: "otherdb.cluster-xxx.us-east-1.rds.amazonaws.com"}
	assert.False(t, matchesIdentifier(instance, dbID))
}

func TestBuildCheckConfig_MultipleQueries(t *testing.T) {
	c := &component{
		log: logmock.New(t),
	}

	payload := &DOQueryPayload{
		ConfigID:     "test-config-1",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: "localhost"},
		Queries: []QuerySpec{
			{
				MonitorID:       100,
				Type:            "run_query",
				Query:           "SELECT count(*) FROM orders",
				IntervalSeconds: 60,
				TimeoutSeconds:  10,
				Entity: EntityMetadata{
					Platform: defaultTestIntegration,
					Account:  "my-account",
					Database: "shop",
					Schema:   "public",
					Table:    "orders",
				},
			},
			{
				MonitorID:       200,
				Type:            "run_query",
				Query:           "SELECT avg(price) FROM products",
				IntervalSeconds: 300,
				TimeoutSeconds:  30,
				Entity: EntityMetadata{
					Platform: defaultTestIntegration,
					Account:  "my-account",
					Database: "shop",
					Schema:   "public",
					Table:    "products",
				},
			},
		},
	}

	baseCfg := &integration.Config{
		Name:     defaultTestIntegration,
		Provider: "file",
		NodeName: "node1",
	}

	pgInstance := map[string]any{
		"host":     "localhost",
		"port":     5432,
		"username": "datadog",
		"password": "secret",
		"data_observability": map[string]any{
			"enabled": true,
		},
	}

	checkCfg, err := c.buildCheckConfig(payload, baseCfg, pgInstance, "rc-id-1")
	require.NoError(t, err)

	assert.Equal(t, defaultTestIntegration, checkCfg.Name)
	assert.Equal(t, "file", checkCfg.Provider)
	assert.Equal(t, "node1", checkCfg.NodeName)
	require.Len(t, checkCfg.Instances, 1)

	var instance map[string]any
	err = yaml.Unmarshal(checkCfg.Instances[0], &instance)
	require.NoError(t, err)

	// Verify full postgres instance fields are preserved
	assert.Equal(t, "localhost", instance["host"])
	assert.Equal(t, 5432, instance["port"])
	assert.Equal(t, "datadog", instance["username"])
	assert.Equal(t, "secret", instance["password"])

	// Verify data_observability section
	doConfig, ok := instance["data_observability"].(map[string]any)
	require.True(t, ok, "data_observability should be a map")
	assert.Equal(t, true, doConfig["enabled"])
	assert.Equal(t, "rc-id-1", doConfig["config_id"])
	assert.Equal(t, 10, doConfig["collection_interval"])

	queries, ok := doConfig["queries"].([]any)
	require.True(t, ok, "queries should be a list")
	require.Len(t, queries, 2)

	q1, ok := queries[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, 100, q1["monitor_id"])
	assert.Equal(t, "run_query", q1["type"])
	assert.Equal(t, "SELECT count(*) FROM orders", q1["query"])
	assert.Equal(t, 60, q1["interval_seconds"])
	assert.Equal(t, 10000, q1["query_timeout"])

	entity1, ok := q1["entity"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, defaultTestIntegration, entity1["platform"])
	assert.Equal(t, "my-account", entity1["account"])
	assert.Equal(t, "shop", entity1["database"])
	assert.Equal(t, "public", entity1["schema"])
	assert.Equal(t, "orders", entity1["table"])

	q2, ok := queries[1].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, 200, q2["monitor_id"])
	assert.Equal(t, "SELECT avg(price) FROM products", q2["query"])
}

func TestBuildCheckConfig_CustomSQLSelectFields(t *testing.T) {
	c := &component{log: logmock.New(t)}

	payload := &DOQueryPayload{
		ConfigID: "test-config-custom",
		Queries: []QuerySpec{
			{
				Type:            "run_query",
				Query:           "SELECT dd_value FROM my_custom_metric",
				IntervalSeconds: 60,
				TimeoutSeconds:  10,
				Entity:          EntityMetadata{Platform: defaultTestIntegration, Account: "acct", Database: "db", Schema: "s", Table: "t"},
				CustomSQLSelectFields: &CustomSQLSelectFields{
					MetricConfigID: 42,
					EntityID:       "entity-abc",
				},
			},
		},
	}

	baseCfg := &integration.Config{Name: defaultTestIntegration}
	pgInstance := map[string]any{"host": "localhost", "port": 5432, "data_observability": map[string]any{"enabled": true}}

	checkCfg, err := c.buildCheckConfig(payload, baseCfg, pgInstance, "rc-id-custom")
	require.NoError(t, err)

	var instance map[string]any
	require.NoError(t, yaml.Unmarshal(checkCfg.Instances[0], &instance))

	doConfig, ok := instance["data_observability"].(map[string]any)
	require.True(t, ok)
	queries, ok := doConfig["queries"].([]any)
	require.True(t, ok)
	require.Len(t, queries, 1)

	q, ok := queries[0].(map[string]any)
	require.True(t, ok)

	csf, ok := q["custom_sql_select_fields"].(map[string]any)
	require.True(t, ok, "custom_sql_select_fields should be present")
	assert.Equal(t, 42, csf["metric_config_id"])
	assert.Equal(t, "entity-abc", csf["entity_id"])
}

func TestBuildCheckConfig_NoCustomSQLSelectFields(t *testing.T) {
	c := &component{log: logmock.New(t)}

	payload := &DOQueryPayload{
		ConfigID: "test-config",
		Queries: []QuerySpec{
			{
				Type:            "run_query",
				Query:           "SELECT count(*) FROM orders",
				IntervalSeconds: 60,
				TimeoutSeconds:  10,
				Entity:          EntityMetadata{Platform: defaultTestIntegration, Account: "acct", Database: "db", Schema: "s", Table: "t"},
			},
		},
	}

	baseCfg := &integration.Config{Name: defaultTestIntegration}
	pgInstance := map[string]any{"host": "localhost", "port": 5432, "data_observability": map[string]any{"enabled": true}}

	checkCfg, err := c.buildCheckConfig(payload, baseCfg, pgInstance, "rc-id")
	require.NoError(t, err)

	var instance map[string]any
	require.NoError(t, yaml.Unmarshal(checkCfg.Instances[0], &instance))

	doConfig, ok := instance["data_observability"].(map[string]any)
	require.True(t, ok)
	queries, ok := doConfig["queries"].([]any)
	require.True(t, ok)
	q, ok := queries[0].(map[string]any)
	require.True(t, ok)

	_, hasCsf := q["custom_sql_select_fields"]
	assert.False(t, hasCsf, "custom_sql_select_fields should be absent when nil")
}

// --- onRCUpdate tests ---

func newTestComponent(t *testing.T) *component {
	t.Helper()
	return &component{
		log:           logmock.New(t),
		activeConfigs: make(map[string]activeConfigEntry),
		managedBases:  make(map[string]*managedBaseEntry),
	}
}

// collectStatuses calls onRCUpdate and returns the apply statuses and the resulting ConfigChanges.
func collectStatuses(c *component, updates map[string]state.RawConfig) (map[string]state.ApplyStatus, integration.ConfigChanges) {
	statuses := map[string]state.ApplyStatus{}
	changes := c.onRCUpdate(updates, func(path string, s state.ApplyStatus) {
		statuses[path] = s
	})
	return statuses, changes
}

func TestOnRCUpdate_InvalidJSON(t *testing.T) {
	c := newTestComponent(t)
	updates := map[string]state.RawConfig{
		"path/bad": {Config: []byte(`{not valid json`)},
	}
	statuses, _ := collectStatuses(c, updates)
	assert.Equal(t, state.ApplyStateError, statuses["path/bad"].State)
	assert.Empty(t, c.activeConfigs)
}

func TestOnRCUpdate_EmptyConfigID(t *testing.T) {
	c := newTestComponent(t)
	updates := map[string]state.RawConfig{
		"path/config": {Config: []byte(`{"config_id": ""}`)},
	}
	statuses, _ := collectStatuses(c, updates)
	assert.Equal(t, state.ApplyStateError, statuses["path/config"].State)
	assert.Empty(t, c.activeConfigs)
}

func TestOnRCUpdate_EmptyQueriesDisables(t *testing.T) {
	postgresCfg := integration.Config{
		Name:      defaultTestIntegration,
		Provider:  "file",
		NodeName:  "node1",
		Instances: []integration.Data{integration.Data("host: localhost\ndbname: mydb\ndata_observability:\n  enabled: true\n")},
	}
	c := newTestComponentWithAC(t, []integration.Config{postgresCfg})

	// First: schedule a DO config so the base config becomes managed.
	enable := DOQueryPayload{
		ConfigID:     "cfg-1",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: "localhost"},
		Queries:      []QuerySpec{{Type: "run_query", Query: "SELECT 1", IntervalSeconds: 60, TimeoutSeconds: 10}},
	}
	enableJSON, err := json.Marshal(enable)
	require.NoError(t, err)
	collectStatuses(c, map[string]state.RawConfig{"path/config": {Config: enableJSON}})
	require.Contains(t, c.activeConfigs, "cfg-1")

	// Now: empty queries disables the DO config and the original base config must be restored.
	statuses, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/config": {Config: []byte(`{"config_id": "cfg-1", "queries": []}`)},
	})

	assert.Equal(t, state.ApplyStateAcknowledged, statuses["path/config"].State)
	assert.Empty(t, c.activeConfigs)
	require.Len(t, changes.Unschedule, 1, "should unschedule the DO config")
	require.Len(t, changes.Schedule, 1, "should re-schedule original base config")
	assert.Equal(t, postgresCfg, changes.Schedule[0], "scheduled config should be the original base config")
}

func TestOnRCUpdate_ReconcileDisablesStaleConfigs(t *testing.T) {
	postgresCfg := integration.Config{
		Name:      defaultTestIntegration,
		Provider:  "file",
		Instances: []integration.Data{integration.Data("host: localhost\ndbname: mydb\ndata_observability:\n  enabled: true\n")},
	}
	c := newTestComponentWithAC(t, []integration.Config{postgresCfg})

	// First: schedule a DO config so the base config becomes managed.
	enable := DOQueryPayload{
		ConfigID:     "stale-config",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: "localhost"},
		Queries:      []QuerySpec{{Type: "run_query", Query: "SELECT 1", IntervalSeconds: 60, TimeoutSeconds: 10}},
	}
	enableJSON, err := json.Marshal(enable)
	require.NoError(t, err)
	collectStatuses(c, map[string]state.RawConfig{"path/stale": {Config: enableJSON}})
	require.Contains(t, c.activeConfigs, "stale-config")

	// Update snapshot contains only a config without config_id — stale-config should be disabled
	// and the original base config restored.
	_, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/other": {Config: []byte(`{"some_field": true}`)},
	})

	assert.Empty(t, c.activeConfigs)
	require.Len(t, changes.Unschedule, 1, "should unschedule the DO config")
	require.Len(t, changes.Schedule, 1, "should re-schedule original base config")
	assert.Equal(t, postgresCfg, changes.Schedule[0])
}

// --- removeActiveConfig tests ---

func TestRemoveActiveConfig_NotFound(t *testing.T) {
	c := newTestComponent(t)
	changes := integration.ConfigChanges{}
	c.removeActiveConfig("nonexistent", &changes)
	assert.Empty(t, changes.Schedule)
	assert.Empty(t, changes.Unschedule)
}

func TestRemoveActiveConfig_Found(t *testing.T) {
	baseCfg := &integration.Config{Name: defaultTestIntegration, Provider: "file"}
	doCheckConfig := integration.Config{Name: defaultTestIntegration, Provider: "do_query_actions"}
	c := newTestComponent(t)
	c.activeConfigs["my-config"] = activeConfigEntry{
		checkConfig:   doCheckConfig,
		baseCfg:       baseCfg,
		matchInstance: identifyInstanceConfig(integration.Data("host: localhost\n")),
	}
	changes := integration.ConfigChanges{}

	c.removeActiveConfig("my-config", &changes)

	assert.Empty(t, c.activeConfigs, "config should be removed from activeConfigs")
	require.Len(t, changes.Unschedule, 1, "should unschedule previous DO config")
	assert.Equal(t, doCheckConfig, changes.Unschedule[0])
	assert.Empty(t, changes.Schedule, "removeActiveConfig should NOT re-schedule base config")
}

// --- Happy-path integration tests (require mocked autodiscovery) ---

// TestOnRCUpdate_ValidConfig_SchedulesCheck verifies the primary use-case: a valid RC config
// whose db_identifier matches a configured integration instance results in a scheduled check.
func TestOnRCUpdate_ValidConfig_SchedulesCheck(t *testing.T) {
	for _, testCase := range []struct {
		integrationName string
		port            int
	}{
		{integrationName: defaultTestIntegration, port: 5432},
		{integrationName: "mysql", port: 3306},
	} {
		t.Run(testCase.integrationName, func(t *testing.T) {
			integrationCfg := integration.Config{
				Name:     testCase.integrationName,
				Provider: "file",
				NodeName: "node1",
				Instances: []integration.Data{
					integration.Data(fmt.Sprintf("host: localhost\nport: %d\nusername: datadog\npassword: secret\ndbname: mydb\ndata_observability:\n  enabled: true\n", testCase.port)),
				},
			}
			c := newTestComponentWithAC(t, []integration.Config{integrationCfg})

			payload := DOQueryPayload{
				ConfigID:     "cfg-happy",
				DBIdentifier: DBIdentifier{Type: "self-hosted", Host: "localhost"},
				Queries: []QuerySpec{
					{
						MonitorID:       42,
						Type:            "run_query",
						Query:           "SELECT count(*) FROM orders",
						IntervalSeconds: 60,
						TimeoutSeconds:  10,
						Entity:          EntityMetadata{Platform: testCase.integrationName, Database: "mydb", Table: "orders"},
					},
				},
			}
			payloadJSON, err := json.Marshal(payload)
			require.NoError(t, err)

			updates := map[string]state.RawConfig{
				"path/cfg-happy": {Config: payloadJSON, Metadata: state.Metadata{ID: "rc-id-happy"}},
			}
			statuses, changes := collectStatuses(c, updates)

			require.Equal(t, state.ApplyStateAcknowledged, statuses["path/cfg-happy"].State)
			require.Len(t, changes.Schedule, 1, "expected one scheduled DO check")
			require.Len(t, changes.Unschedule, 1, "should unschedule base file-provider config to prevent duplicate")
			assert.Equal(t, testCase.integrationName, changes.Schedule[0].Name)
			assert.Equal(t, "file", changes.Schedule[0].Provider)
			assert.Equal(t, "node1", changes.Schedule[0].NodeName)

			require.Len(t, changes.Schedule[0].Instances, 1)
			var instance map[string]any
			require.NoError(t, yaml.Unmarshal(changes.Schedule[0].Instances[0], &instance))
			assert.Equal(t, "localhost", instance["host"])
			assert.Equal(t, "datadog", instance["username"])

			doConfig, ok := instance["data_observability"].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, true, doConfig["enabled"])
			assert.Equal(t, "rc-id-happy", doConfig["config_id"])

			queries, ok := doConfig["queries"].([]any)
			require.True(t, ok)
			require.Len(t, queries, 1)
			q := queries[0].(map[string]any)
			assert.Equal(t, "SELECT count(*) FROM orders", q["query"])

			require.Contains(t, c.activeConfigs, "cfg-happy")
		})
	}
}

// TestOnRCUpdate_UpdateReplacesExistingCheck verifies that two sequential onRCUpdate calls
// with the same config_id correctly unschedule the previous check and schedule the updated one.
func TestOnRCUpdate_UpdateReplacesExistingCheck(t *testing.T) {
	postgresCfg := integration.Config{
		Name:      defaultTestIntegration,
		Instances: []integration.Data{integration.Data("host: localhost\ndbname: mydb\ndata_observability:\n  enabled: true\n")},
	}
	c := newTestComponentWithAC(t, []integration.Config{postgresCfg})

	mkPayload := func(query string) []byte {
		b, err := json.Marshal(DOQueryPayload{
			ConfigID:     "cfg-update",
			DBIdentifier: DBIdentifier{Type: "self-hosted", Host: "localhost"},
			Queries:      []QuerySpec{{Type: "run_query", Query: query, IntervalSeconds: 60, TimeoutSeconds: 10}},
		})
		require.NoError(t, err)
		return b
	}

	// First update: schedule initial version. Unschedules the base file-provider config.
	_, changes1 := collectStatuses(c, map[string]state.RawConfig{
		"path/cfg": {Config: mkPayload("SELECT 1")},
	})
	require.Len(t, changes1.Schedule, 1, "first update should schedule the DO check")
	require.Len(t, changes1.Unschedule, 1, "first update should unschedule base config")
	require.Contains(t, c.activeConfigs, "cfg-update")

	// Second update: same config_id, different query. The base config is already managed
	// (unscheduled on the first update), so only the previous DO config is unscheduled and the
	// new one scheduled — the base config is not touched again.
	_, changes2 := collectStatuses(c, map[string]state.RawConfig{
		"path/cfg": {Config: mkPayload("SELECT 2")},
	})
	require.Len(t, changes2.Unschedule, 1, "should unschedule only the previous DO config")
	require.Len(t, changes2.Schedule, 1, "should schedule only the new DO check")

	var instance map[string]any
	require.NoError(t, yaml.Unmarshal(changes2.Schedule[0].Instances[0], &instance))
	doConfig, ok := instance["data_observability"].(map[string]any)
	require.True(t, ok)
	queries, ok := doConfig["queries"].([]any)
	require.True(t, ok)
	require.Len(t, queries, 1)
	assert.Equal(t, "SELECT 2", queries[0].(map[string]any)["query"])
}

// hostsOf parses every instance of a config and returns the set of host values, for asserting
// which postgres instances a scheduled config covers.
func hostsOf(t *testing.T, cfg integration.Config) map[string]bool {
	t.Helper()
	hosts := make(map[string]bool, len(cfg.Instances))
	for _, instanceData := range cfg.Instances {
		var instance map[string]any
		require.NoError(t, yaml.Unmarshal(instanceData, &instance))
		host, _ := instance["host"].(string)
		hosts[host] = true
	}
	return hosts
}

// findScheduledWithHost returns the scheduled config that contains an instance with the given
// host, failing the test if none is found.
func findScheduledWithHost(t *testing.T, changes integration.ConfigChanges, host string) integration.Config {
	t.Helper()
	for _, cfg := range changes.Schedule {
		if hostsOf(t, cfg)[host] {
			return cfg
		}
	}
	t.Fatalf("no scheduled config contains host %q", host)
	return integration.Config{}
}

// TestOnRCUpdate_PreservesUnrelatedInstances is the regression test for the bug where a
// do-query-actions config replaced the whole file-provider postgres config, dropping sibling
// instances. A base config with two instances (localhost + an RDS endpoint) receives a DO config
// targeting only localhost; the RDS instance must stay scheduled, and only localhost may carry
// the DO queries.
func TestOnRCUpdate_PreservesUnrelatedInstances(t *testing.T) {
	const rdsHost = "iceberg-test-postgres-demo-rds.c0lma4q6o85w.us-east-1.rds.amazonaws.com"
	postgresCfg := integration.Config{
		Name:     defaultTestIntegration,
		Provider: "file",
		Instances: []integration.Data{
			integration.Data("host: localhost\nport: 5432\ndbname: testdb\ndata_observability:\n  enabled: true\ntags:\n  - env:demo\n"),
			integration.Data("host: " + rdsHost + "\nport: 5432\ndbname: testdb\ndata_observability:\n  enabled: true\ntags:\n  - env:rds\n"),
		},
	}
	c := newTestComponentWithAC(t, []integration.Config{postgresCfg})

	payload := DOQueryPayload{
		ConfigID:     "cfg-local",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: "localhost"},
		Queries:      []QuerySpec{{Type: "run_query", Query: "SELECT 1", IntervalSeconds: 60, TimeoutSeconds: 10}},
	}
	payloadJSON, err := json.Marshal(payload)
	require.NoError(t, err)

	statuses, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/cfg-local": {Config: payloadJSON},
	})

	require.Equal(t, state.ApplyStateAcknowledged, statuses["path/cfg-local"].State)

	// The original two-instance base config is unscheduled.
	require.Len(t, changes.Unschedule, 1)
	assert.Equal(t, map[string]bool{"localhost": true, rdsHost: true}, hostsOf(t, changes.Unschedule[0]))

	// Two configs scheduled: the DO check for localhost and the remainder holding the RDS instance.
	require.Len(t, changes.Schedule, 2)

	doCfg := findScheduledWithHost(t, changes, "localhost")
	require.Len(t, doCfg.Instances, 1, "DO config should carry only the targeted localhost instance")
	var doInstance map[string]any
	require.NoError(t, yaml.Unmarshal(doCfg.Instances[0], &doInstance))
	_, hasDO := doInstance["data_observability"].(map[string]any)["queries"]
	assert.True(t, hasDO, "localhost instance should carry DO queries")

	remainder := findScheduledWithHost(t, changes, rdsHost)
	require.Len(t, remainder.Instances, 1, "remainder should hold only the untargeted RDS instance")
	assert.Equal(t, "file", remainder.Provider, "remainder keeps the base config provider")
	var rdsInstance map[string]any
	require.NoError(t, yaml.Unmarshal(remainder.Instances[0], &rdsInstance))
	assert.Equal(t, rdsHost, rdsInstance["host"])
	_, rdsHasQueries := rdsInstance["data_observability"].(map[string]any)["queries"]
	assert.False(t, rdsHasQueries, "RDS instance must remain a plain DBM instance with no DO queries")
}

// TestBuildRemainder_SapHanaServerKey is a focused regression test for buildRemainder using the
// "server" key and the "host:port" identifier form sap_hana backends actually send. sap_hana
// instances key the host under "server" (not "host") with a separate "port", while the RC
// identifier arrives as "server:port" (e.g. "172.17.128.2:39041"). buildRemainder must recognize
// the targeted server as DO-managed and drop it from the remainder. Before the fix it compared the
// absent "host" key against the "host:port" identifier, so no sap_hana instance ever matched and
// the targeted one was wrongly kept, duplicating collection.
func TestBuildRemainder_SapHanaServerKey(t *testing.T) {
	const targetedServer = "172.17.128.2"
	const siblingServer = "172.17.128.3"
	const port = 39041
	base := &integration.Config{
		Name:     "sap_hana",
		Provider: "file",
		Instances: []integration.Data{
			integration.Data(fmt.Sprintf("server: %s\nport: %d\n", targetedServer, port)),
			integration.Data(fmt.Sprintf("server: %s\nport: %d\n", siblingServer, port)),
		},
	}
	t.Run("targeted server excluded, sibling kept", func(t *testing.T) {
		remainder := buildRemainder(base, map[instanceConfigIdentity]bool{
			identifyInstanceConfig(base.Instances[0]): true,
		})
		require.NotNil(t, remainder, "sibling instance must keep the remainder alive")
		require.Len(t, remainder.Instances, 1, "targeted server must be excluded from the remainder")
		var instance map[string]any
		require.NoError(t, yaml.Unmarshal(remainder.Instances[0], &instance))
		assert.Equal(t, siblingServer, instance["server"], "remainder should hold only the untargeted sibling")
	})

	t.Run("all servers targeted yields nil remainder", func(t *testing.T) {
		remainder := buildRemainder(base, map[instanceConfigIdentity]bool{
			identifyInstanceConfig(base.Instances[0]): true,
			identifyInstanceConfig(base.Instances[1]): true,
		})
		assert.Nil(t, remainder, "no instances should remain when every sap_hana server is DO-managed")
	})
}

func TestFindMatchingConfig_TemplatedIdentifiersDistinguishPorts(t *testing.T) {
	postgresCfg := integration.Config{
		Name:     defaultTestIntegration,
		Provider: "file",
		Instances: []integration.Data{
			integration.Data("host: localhost\nport: 5432\ndatabase_identifier:\n  template: '$resolved_hostname:$port'\ndata_observability:\n  enabled: true\n"),
			integration.Data("host: localhost\nport: 5433\ndatabase_identifier:\n  template: '$resolved_hostname:$port'\ndata_observability:\n  enabled: true\n"),
		},
	}
	c := newTestComponentWithAC(t, []integration.Config{postgresCfg})

	for _, port := range []int{5432, 5433} {
		t.Run(strconv.Itoa(port), func(t *testing.T) {
			_, instance, _, err := c.findMatchingConfig("do-0123456789abcdef", &DBIdentifier{
				Type:          "self-hosted",
				Host:          fmt.Sprintf("do-test-postgres-staging:%d", port),
				AgentHostname: "do-test-postgres-staging",
			}, nil)
			require.NoError(t, err)
			assert.Equal(t, port, instance["port"])
		})
	}
}

func TestFindMatchingConfig_ConfigIDScopesIntegration(t *testing.T) {
	const sharedHost = "shared-db.example.com"
	configs := map[string]integration.Config{
		"postgres": {
			Name:      "postgres",
			Instances: []integration.Data{integration.Data("host: " + sharedHost + "\ndata_observability:\n  enabled: true\n")},
		},
		"mysql": {
			Name:      "mysql",
			Instances: []integration.Data{integration.Data("host: " + sharedHost + "\ndata_observability:\n  enabled: true\n")},
		},
		"sqlserver": {
			Name:      "sqlserver",
			Instances: []integration.Data{integration.Data("host: " + sharedHost + "\ndata_observability:\n  enabled: true\n")},
		},
		"sap_hana": {
			Name:      "sap_hana",
			Instances: []integration.Data{integration.Data("server: " + sharedHost + "\ndata_observability:\n  enabled: true\n")},
		},
	}

	for _, testCase := range []struct {
		name                string
		configID            string
		expectedIntegration string
		wrongIntegration    string
	}{
		{name: "postgres", configID: "do-0123456789abcdef", expectedIntegration: "postgres", wrongIntegration: "mysql"},
		{name: "mysql", configID: "do-mysql-0123456789abcdef", expectedIntegration: "mysql", wrongIntegration: "postgres"},
		{name: "mssql", configID: "do-mssql-0123456789abcdef", expectedIntegration: "sqlserver", wrongIntegration: "postgres"},
		{name: "sap hana", configID: "do-hana-0123456789abcdef", expectedIntegration: "sap_hana", wrongIntegration: "postgres"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			c := newTestComponentWithAC(t, []integration.Config{
				configs[testCase.wrongIntegration],
				configs[testCase.expectedIntegration],
			})

			matchedConfig, _, _, err := c.findMatchingConfig(
				testCase.configID,
				&DBIdentifier{Type: "self-hosted", Host: sharedHost},
				nil,
			)

			require.NoError(t, err)
			assert.Equal(t, testCase.expectedIntegration, matchedConfig.Name)
		})
	}
}

func TestBuildRemainder_TemplatedIdentifierExcludesOnlyTargetPort(t *testing.T) {
	base := &integration.Config{
		Name:     defaultTestIntegration,
		Provider: "file",
		Instances: []integration.Data{
			integration.Data("host: localhost\nport: 5432\ndatabase_identifier:\n  template: '$resolved_hostname:$port'\n"),
			integration.Data("host: localhost\nport: 5433\ndatabase_identifier:\n  template: '$resolved_hostname:$port'\n"),
		},
	}
	remainder := buildRemainder(base, map[instanceConfigIdentity]bool{
		identifyInstanceConfig(base.Instances[0]): true,
	})
	require.NotNil(t, remainder)
	require.Len(t, remainder.Instances, 1)
	var instance map[string]any
	require.NoError(t, yaml.Unmarshal(remainder.Instances[0], &instance))
	assert.Equal(t, 5433, instance["port"])
}

// TestOnRCUpdate_SapHana_ExcludesTargetedInstanceFromRemainder is the end-to-end regression test
// for the "3 parallel sap_hana check instances" bug, using the real "host:port" identifier form.
// A base config bundles two sap_hana instances (keyed by "server"); a DO config targets only the
// first via a "server:port" identifier. The targeted server must run solely as the DO check while
// the sibling stays in the remainder. Before the fix the remainder wrongly kept the targeted
// server too, so it ran both as the DO check and in the remainder alongside the original
// file-provider config.
func TestOnRCUpdate_SapHana_ExcludesTargetedInstanceFromRemainder(t *testing.T) {
	const targetedServer = "172.17.128.2"
	const siblingServer = "172.17.128.3"
	const port = 39041
	sapHanaCfg := integration.Config{
		Name:     "sap_hana",
		Provider: "file",
		Instances: []integration.Data{
			integration.Data(fmt.Sprintf("server: %s\nport: %d\ndata_observability:\n  enabled: true\n", targetedServer, port)),
			integration.Data(fmt.Sprintf("server: %s\nport: %d\ndata_observability:\n  enabled: true\n", siblingServer, port)),
		},
	}
	c := newTestComponentWithAC(t, []integration.Config{sapHanaCfg})

	payload := DOQueryPayload{
		ConfigID:     "cfg-saphana",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: fmt.Sprintf("%s:%d", targetedServer, port)},
		Queries:      []QuerySpec{{Type: "run_query", Query: "SELECT 1", IntervalSeconds: 60, TimeoutSeconds: 10}},
	}
	payloadJSON, err := json.Marshal(payload)
	require.NoError(t, err)

	statuses, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/cfg-saphana": {Config: payloadJSON},
	})

	require.Equal(t, state.ApplyStateAcknowledged, statuses["path/cfg-saphana"].State)

	// The original two-instance base config is unscheduled.
	require.Len(t, changes.Unschedule, 1)

	// Exactly two configs scheduled: the DO check for the targeted server and the remainder holding
	// only the untargeted sibling. A third scheduled instance would be the regression.
	require.Len(t, changes.Schedule, 2)

	serversOf := func(cfg integration.Config) []string {
		servers := make([]string, 0, len(cfg.Instances))
		for _, instanceData := range cfg.Instances {
			var instance map[string]any
			require.NoError(t, yaml.Unmarshal(instanceData, &instance))
			servers = append(servers, instance["server"].(string))
		}
		return servers
	}

	var doCfg, remainder *integration.Config
	for i := range changes.Schedule {
		var instance map[string]any
		require.NoError(t, yaml.Unmarshal(changes.Schedule[i].Instances[0], &instance))
		if _, hasQueries := instance["data_observability"].(map[string]any)["queries"]; hasQueries {
			doCfg = &changes.Schedule[i]
		} else {
			remainder = &changes.Schedule[i]
		}
	}
	require.NotNil(t, doCfg, "a DO check config should be scheduled")
	require.NotNil(t, remainder, "a remainder config should be scheduled")

	assert.Equal(t, []string{targetedServer}, serversOf(*doCfg), "DO check should carry only the targeted sap_hana server")
	assert.Equal(t, []string{siblingServer}, serversOf(*remainder), "remainder must exclude the targeted server and keep only the sibling")
}

// TestOnRCUpdate_SameHostDifferentPorts_KeepsSiblingPortInRemainder is a regression test for a
// bare-host DBIdentifier (as postgres backends send) matching more than one instance on the same
// base config. Two postgres instances share host "dbhost" but differ by port; the DO payload
// targets the bare host, which findMatchingConfig resolves to the first instance (port 5432).
// buildRemainder must exclude only that resolved instance from the remainder — matching against
// the bare payload host directly would also match the sibling on port 5433 and wrongly drop it,
// silently stopping its normal DBM collection.
func TestOnRCUpdate_SameHostDifferentPorts_KeepsSiblingPortInRemainder(t *testing.T) {
	const sharedHost = "dbhost"
	const targetedPort = 5432
	const siblingPort = 5433
	postgresCfg := integration.Config{
		Name:     defaultTestIntegration,
		Provider: "file",
		Instances: []integration.Data{
			integration.Data(fmt.Sprintf("host: %s\nport: %d\ndata_observability:\n  enabled: true\n", sharedHost, targetedPort)),
			integration.Data(fmt.Sprintf("host: %s\nport: %d\ndata_observability:\n  enabled: true\n", sharedHost, siblingPort)),
		},
	}
	c := newTestComponentWithAC(t, []integration.Config{postgresCfg})

	payload := DOQueryPayload{
		ConfigID:     "cfg-samehost",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: sharedHost},
		Queries:      []QuerySpec{{Type: "run_query", Query: "SELECT 1", IntervalSeconds: 60, TimeoutSeconds: 10}},
	}
	payloadJSON, err := json.Marshal(payload)
	require.NoError(t, err)

	statuses, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/cfg-samehost": {Config: payloadJSON},
	})

	require.Equal(t, state.ApplyStateAcknowledged, statuses["path/cfg-samehost"].State)

	// Exactly two configs scheduled: the DO check for the targeted port and the remainder holding
	// only the untargeted sibling port. A remainder with zero instances (or none scheduled) would
	// mean the sibling on port 5433 was wrongly dropped.
	require.Len(t, changes.Schedule, 2)

	portsOf := func(cfg integration.Config) []int {
		ports := make([]int, 0, len(cfg.Instances))
		for _, instanceData := range cfg.Instances {
			var instance map[string]any
			require.NoError(t, yaml.Unmarshal(instanceData, &instance))
			ports = append(ports, instance["port"].(int))
		}
		return ports
	}

	var doCfg, remainder *integration.Config
	for i := range changes.Schedule {
		var instance map[string]any
		require.NoError(t, yaml.Unmarshal(changes.Schedule[i].Instances[0], &instance))
		if _, hasQueries := instance["data_observability"].(map[string]any)["queries"]; hasQueries {
			doCfg = &changes.Schedule[i]
		} else {
			remainder = &changes.Schedule[i]
		}
	}
	require.NotNil(t, doCfg, "a DO check config should be scheduled")
	require.NotNil(t, remainder, "a remainder config should be scheduled")

	assert.Equal(t, []int{targetedPort}, portsOf(*doCfg), "DO check should carry only the targeted port")
	assert.Equal(t, []int{siblingPort}, portsOf(*remainder), "remainder must keep the untargeted sibling port")
}

// Two instances can share host and port while custom templates and tags give them distinct
// database identifiers. Selecting one must not prune the other from the base remainder.
func TestOnRCUpdate_SameEndpointDifferentIdentifiers_KeepsSiblingInRemainder(t *testing.T) {
	const sharedHost = "dbhost"
	postgresCfg := integration.Config{
		Name:     defaultTestIntegration,
		Provider: "file",
		Instances: []integration.Data{
			integration.Data("host: dbhost\nport: 5432\ntags:\n  - env:staging\ndatabase_identifier:\n  template: '$env-$host:$port'\ndata_observability:\n  enabled: true\n"),
			integration.Data("host: dbhost\nport: 5432\ntags:\n  - env:prod\ndatabase_identifier:\n  template: '$env-$host:$port'\ndata_observability:\n  enabled: true\n"),
		},
	}
	c := newTestComponentWithAC(t, []integration.Config{postgresCfg})
	payloadJSON, err := json.Marshal(DOQueryPayload{
		ConfigID:     "cfg-prod",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: "prod-" + sharedHost + ":5432"},
		Queries:      []QuerySpec{{Type: "run_query", Query: "SELECT 1", IntervalSeconds: 60, TimeoutSeconds: 10}},
	})
	require.NoError(t, err)

	statuses, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/cfg-prod": {Config: payloadJSON},
	})

	require.Equal(t, state.ApplyStateAcknowledged, statuses["path/cfg-prod"].State)
	require.Len(t, changes.Schedule, 2)

	var remainder *integration.Config
	for i := range changes.Schedule {
		var instance map[string]any
		require.NoError(t, yaml.Unmarshal(changes.Schedule[i].Instances[0], &instance))
		if _, hasQueries := instance["data_observability"].(map[string]any)["queries"]; !hasQueries {
			remainder = &changes.Schedule[i]
		}
	}
	require.NotNil(t, remainder)
	require.Len(t, remainder.Instances, 1)
	var sibling map[string]any
	require.NoError(t, yaml.Unmarshal(remainder.Instances[0], &sibling))
	assert.Equal(t, []any{"env:staging"}, sibling["tags"])
}

// TestOnRCUpdate_PortlessMatchedInstance_KeepsPortedSiblingInRemainder is a regression test for a
// matched instance that omits "port" (e.g. relying on the default) while a sibling instance on the
// same host has an explicit, different port. The resolved identity of the portless matched
// instance falls back to the bare host, which a naive host-or-host:port match against the sibling
// would still hit (the sibling's bare host is identical), wrongly excluding the ported sibling
// from the remainder. Exact instanceIdentity equality must not match the sibling, since the
// sibling's own identity includes its port.
func TestOnRCUpdate_PortlessMatchedInstance_KeepsPortedSiblingInRemainder(t *testing.T) {
	const sharedHost = "dbhost"
	const siblingPort = 5433
	postgresCfg := integration.Config{
		Name:     defaultTestIntegration,
		Provider: "file",
		Instances: []integration.Data{
			integration.Data(fmt.Sprintf("host: %s\ndata_observability:\n  enabled: true\n", sharedHost)),
			integration.Data(fmt.Sprintf("host: %s\nport: %d\ndata_observability:\n  enabled: true\n", sharedHost, siblingPort)),
		},
	}
	c := newTestComponentWithAC(t, []integration.Config{postgresCfg})

	payload := DOQueryPayload{
		ConfigID:     "cfg-portless",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: sharedHost},
		Queries:      []QuerySpec{{Type: "run_query", Query: "SELECT 1", IntervalSeconds: 60, TimeoutSeconds: 10}},
	}
	payloadJSON, err := json.Marshal(payload)
	require.NoError(t, err)

	statuses, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/cfg-portless": {Config: payloadJSON},
	})

	require.Equal(t, state.ApplyStateAcknowledged, statuses["path/cfg-portless"].State)

	// Exactly two configs scheduled: the DO check for the portless instance and the remainder
	// holding only the ported sibling. A remainder with zero instances would mean the sibling on
	// port 5433 was wrongly dropped.
	require.Len(t, changes.Schedule, 2)

	var doCfg, remainder *integration.Config
	for i := range changes.Schedule {
		var instance map[string]any
		require.NoError(t, yaml.Unmarshal(changes.Schedule[i].Instances[0], &instance))
		if _, hasQueries := instance["data_observability"].(map[string]any)["queries"]; hasQueries {
			doCfg = &changes.Schedule[i]
		} else {
			remainder = &changes.Schedule[i]
		}
	}
	require.NotNil(t, doCfg, "a DO check config should be scheduled")
	require.NotNil(t, remainder, "a remainder config should be scheduled")

	var remainderInstance map[string]any
	require.NoError(t, yaml.Unmarshal(remainder.Instances[0], &remainderInstance))
	assert.Equal(t, sharedHost, remainderInstance["host"])
	assert.Equal(t, siblingPort, remainderInstance["port"], "remainder must keep the ported sibling, not drop it via the portless matched identity")
}

// TestOnRCUpdate_SameHostDifferentPorts_RejectsAmbiguousMatch verifies that a literal SQL Server
// host cannot silently select the first of two enabled local instances that differ only by port.
func TestOnRCUpdate_SameHostDifferentPorts_RejectsAmbiguousMatch(t *testing.T) {
	const sharedHost = "sqlserver.internal"
	sqlserverCfg := integration.Config{
		Name:     "sqlserver",
		Provider: "file",
		Instances: []integration.Data{
			integration.Data("host: " + sharedHost + "\nport: 1433\ndata_observability:\n  enabled: true\n"),
			integration.Data("host: " + sharedHost + "\nport: 1434\ndata_observability:\n  enabled: true\n"),
		},
	}
	c := newTestComponentWithAC(t, []integration.Config{sqlserverCfg})

	payloadJSON, err := json.Marshal(DOQueryPayload{
		ConfigID:     "cfg-same-host",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: sharedHost},
		Queries:      []QuerySpec{{DBName: "master", Type: "run_query", Query: "SELECT 1", IntervalSeconds: 60, TimeoutSeconds: 10}},
	})
	require.NoError(t, err)

	statuses, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/cfg-same-host": {Config: payloadJSON},
	})

	require.Equal(t, state.ApplyStateError, statuses["path/cfg-same-host"].State)
	assert.Contains(t, statuses["path/cfg-same-host"].Error, "ambiguous SQL Server instance match")
	assert.Empty(t, changes.Schedule)
	assert.Empty(t, changes.Unschedule)
	assert.Empty(t, c.activeConfigs)
}

// TestOnRCUpdate_DuplicateLocalInstances_RejectsAmbiguousMatch verifies that duplicate enabled
// local instances are rejected instead of resolving to whichever one appears first.
func TestOnRCUpdate_DuplicateLocalInstances_RejectsAmbiguousMatch(t *testing.T) {
	const instanceYAML = "host: duplicate.example.com\nport: 1433\ndata_observability:\n  enabled: true\n"
	sqlserverCfg := integration.Config{
		Name:      "sqlserver",
		Provider:  "file",
		Instances: []integration.Data{integration.Data(instanceYAML), integration.Data(instanceYAML)},
	}
	c := newTestComponentWithAC(t, []integration.Config{sqlserverCfg})

	payloadJSON, err := json.Marshal(DOQueryPayload{
		ConfigID:     "cfg-duplicate",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: "duplicate.example.com"},
		Queries:      []QuerySpec{{DBName: "master", Type: "run_query", Query: "SELECT 1", IntervalSeconds: 60, TimeoutSeconds: 10}},
	})
	require.NoError(t, err)

	statuses, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/cfg-duplicate": {Config: payloadJSON},
	})

	require.Equal(t, state.ApplyStateError, statuses["path/cfg-duplicate"].State)
	assert.Contains(t, statuses["path/cfg-duplicate"].Error, "ambiguous SQL Server instance match")
	assert.Empty(t, changes.Schedule)
	assert.Empty(t, changes.Unschedule)
	assert.Empty(t, c.activeConfigs)
}

// TestOnRCUpdate_MultipleDOConfigsSameBase verifies that two DO configs targeting two different
// instances of the same base config never leave an instance both in the remainder and as a DO
// check (which would double-run it). With both instances targeted, no remainder is scheduled.
func TestOnRCUpdate_MultipleDOConfigsSameBase(t *testing.T) {
	const rdsHost = "rds.example.com"
	postgresCfg := integration.Config{
		Name:     defaultTestIntegration,
		Provider: "file",
		Instances: []integration.Data{
			integration.Data("host: localhost\ndata_observability:\n  enabled: true\n"),
			integration.Data("host: " + rdsHost + "\ndata_observability:\n  enabled: true\n"),
		},
	}
	c := newTestComponentWithAC(t, []integration.Config{postgresCfg})

	mkPayload := func(configID, host string) []byte {
		b, err := json.Marshal(DOQueryPayload{
			ConfigID:     configID,
			DBIdentifier: DBIdentifier{Type: "self-hosted", Host: host},
			Queries:      []QuerySpec{{Type: "run_query", Query: "SELECT 1", IntervalSeconds: 60, TimeoutSeconds: 10}},
		})
		require.NoError(t, err)
		return b
	}

	_, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/local": {Config: mkPayload("cfg-local", "localhost")},
		"path/rds":   {Config: mkPayload("cfg-rds", rdsHost)},
	})

	// Both instances are DO-targeted, so the base config is unscheduled and there is no remainder.
	require.Len(t, changes.Unschedule, 1, "only the original base config is unscheduled")
	require.Len(t, changes.Schedule, 2, "two DO checks, no remainder")
	for _, cfg := range changes.Schedule {
		require.Len(t, cfg.Instances, 1, "each scheduled config is a single-instance DO check")
	}

	// Disabling one DO config restores a remainder holding the still-targeted other instance.
	_, changes2 := collectStatuses(c, map[string]state.RawConfig{
		"path/local": {Config: mkPayload("cfg-local", "localhost")},
		"path/rds":   {Config: []byte(`{"config_id": "cfg-rds", "queries": []}`)},
	})
	assert.NotContains(t, c.activeConfigs, "cfg-rds")
	require.Contains(t, c.activeConfigs, "cfg-local")
	remainder := findScheduledWithHost(t, changes2, rdsHost)
	require.Len(t, remainder.Instances, 1)
	assert.Equal(t, map[string]bool{rdsHost: true}, hostsOf(t, remainder))
}

// TestOnRCUpdate_NoMatchingPostgres_ReportsError verifies that when no postgres instance
// matches the RC identifier, the apply status is Error and no check is scheduled.
func TestOnRCUpdate_NoMatchingPostgres_ReportsError(t *testing.T) {
	c := newTestComponentWithAC(t, []integration.Config{}) // no postgres configs

	payload := DOQueryPayload{
		ConfigID:     "cfg-nomatch",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: "notfound.example.com"},
		Queries:      []QuerySpec{{Type: "run_query", Query: "SELECT 1", IntervalSeconds: 60, TimeoutSeconds: 10}},
	}
	payloadJSON, err := json.Marshal(payload)
	require.NoError(t, err)

	updates := map[string]state.RawConfig{
		"path/cfg-nomatch": {Config: payloadJSON},
	}
	statuses, changes := collectStatuses(c, updates)

	assert.Equal(t, state.ApplyStateError, statuses["path/cfg-nomatch"].State)
	assert.Empty(t, changes.Schedule)
	assert.Empty(t, c.activeConfigs)
}

// TestOnRCUpdate_HostOnlyMatching verifies that a config matches a postgres instance
// by host only, with per-query dbname routing to different databases.
func TestOnRCUpdate_HostOnlyMatching(t *testing.T) {
	postgresCfg := integration.Config{
		Name:      defaultTestIntegration,
		Provider:  "file",
		Instances: []integration.Data{integration.Data("host: localhost\ndbname: testdb\ndata_observability:\n  enabled: true\n")},
	}
	c := newTestComponentWithAC(t, []integration.Config{postgresCfg})

	payload := DOQueryPayload{
		ConfigID:     "cfg-hostonly",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: "localhost"},
		Queries: []QuerySpec{
			{
				DBName:          "analyticsdb",
				Type:            "run_query",
				Query:           "SELECT count(*) AS dd_value FROM events.page_views",
				IntervalSeconds: 60,
				TimeoutSeconds:  10,
			},
		},
	}
	payloadJSON, err := json.Marshal(payload)
	require.NoError(t, err)

	statuses, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/cfg-hostonly": {Config: payloadJSON},
	})

	assert.Equal(t, state.ApplyStateAcknowledged, statuses["path/cfg-hostonly"].State)
	require.Len(t, changes.Schedule, 1, "should schedule the DO check")
	require.Len(t, changes.Unschedule, 1, "should unschedule base file-provider config")
	require.Contains(t, c.activeConfigs, "cfg-hostonly")
}

// TestBuildCheckConfig_PerQueryDBName verifies that the dbname field from each QuerySpec
// appears in the YAML output for each query entry.
func TestBuildCheckConfig_PerQueryDBName(t *testing.T) {
	c := &component{log: logmock.New(t)}

	payload := &DOQueryPayload{
		ConfigID: "cfg-multidb",
		Queries: []QuerySpec{
			{
				DBName:          "testdb",
				MonitorID:       100,
				Type:            "run_query",
				Query:           "SELECT count(*) AS dd_value FROM shop.orders",
				IntervalSeconds: 60,
				TimeoutSeconds:  10,
				Entity:          EntityMetadata{Platform: defaultTestIntegration, Database: "testdb", Schema: "shop", Table: "orders"},
			},
			{
				DBName:          "analyticsdb",
				MonitorID:       200,
				Type:            "run_query",
				Query:           "SELECT count(*) AS dd_value FROM events.clicks",
				IntervalSeconds: 60,
				TimeoutSeconds:  10,
				Entity:          EntityMetadata{Platform: defaultTestIntegration, Database: "analyticsdb", Schema: "events", Table: "clicks"},
			},
		},
	}

	baseCfg := &integration.Config{Name: defaultTestIntegration}
	pgInstance := map[string]any{"host": "localhost", "dbname": "testdb", "data_observability": map[string]any{"enabled": true}}

	checkCfg, err := c.buildCheckConfig(payload, baseCfg, pgInstance, "rc-multidb")
	require.NoError(t, err)

	var instance map[string]any
	require.NoError(t, yaml.Unmarshal(checkCfg.Instances[0], &instance))

	doConfig, ok := instance["data_observability"].(map[string]any)
	require.True(t, ok)
	queries, ok := doConfig["queries"].([]any)
	require.True(t, ok)
	require.Len(t, queries, 2)

	q1 := queries[0].(map[string]any)
	assert.Equal(t, "testdb", q1["dbname"])
	assert.Equal(t, 100, q1["monitor_id"])

	q2 := queries[1].(map[string]any)
	assert.Equal(t, "analyticsdb", q2["dbname"])
	assert.Equal(t, 200, q2["monitor_id"])
}

// TestOnRCUpdate_MalformedPostgresYAML_SurfacesParseError verifies that when a postgres
// instance's YAML is malformed, the error message from findPostgresConfig mentions
// the parse failure, not just "identifier not found".
func TestOnRCUpdate_MalformedPostgresYAML_SurfacesParseError(t *testing.T) {
	postgresCfg := integration.Config{
		Name:      defaultTestIntegration,
		Instances: []integration.Data{integration.Data("not: [valid: yaml")},
	}
	c := newTestComponentWithAC(t, []integration.Config{postgresCfg})

	payload := DOQueryPayload{
		ConfigID:     "cfg-badyaml",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: "localhost"},
		Queries:      []QuerySpec{{Type: "run_query", Query: "SELECT 1", IntervalSeconds: 60, TimeoutSeconds: 10}},
	}
	payloadJSON, err := json.Marshal(payload)
	require.NoError(t, err)

	updates := map[string]state.RawConfig{
		"path/cfg-badyaml": {Config: payloadJSON},
	}
	statuses, _ := collectStatuses(c, updates)

	require.Equal(t, state.ApplyStateError, statuses["path/cfg-badyaml"].State)
	assert.Contains(t, statuses["path/cfg-badyaml"].Error, "YAML parse error",
		"error message should surface the YAML parse failure, not just 'identifier not found'")
}

// --- validateQuerySpec tests ---

// TestValidateQuerySpec_ValidScheduleOnly verifies that a query with a valid cron schedule
// and no interval_seconds passes validation and flows through to the scheduled check.
func TestValidateQuerySpec_ValidScheduleOnly(t *testing.T) {
	postgresCfg := integration.Config{
		Name:      defaultTestIntegration,
		Provider:  "file",
		NodeName:  "node1",
		Instances: []integration.Data{integration.Data("host: localhost\ndata_observability:\n  enabled: true\n")},
	}
	c := newTestComponentWithAC(t, []integration.Config{postgresCfg})

	payload := DOQueryPayload{
		ConfigID:     "cfg-cron-only",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: "localhost"},
		Queries: []QuerySpec{
			{
				MonitorID:      42,
				Type:           "run_query",
				Query:          "SELECT count(*) FROM orders",
				Schedule:       "20 * * * *",
				TimeoutSeconds: 10,
				Entity:         EntityMetadata{Platform: defaultTestIntegration, Database: "shop", Table: "orders"},
			},
		},
	}
	payloadJSON, err := json.Marshal(payload)
	require.NoError(t, err)

	statuses, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/cfg-cron-only": {Config: payloadJSON},
	})

	require.Equal(t, state.ApplyStateAcknowledged, statuses["path/cfg-cron-only"].State)
	require.Len(t, changes.Schedule, 1, "should schedule the DO check")

	var instance map[string]any
	require.NoError(t, yaml.Unmarshal(changes.Schedule[0].Instances[0], &instance))
	doConfig, ok := instance["data_observability"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, 10, doConfig["collection_interval"], "collection_interval must always be 10")

	queries, ok := doConfig["queries"].([]any)
	require.True(t, ok)
	require.Len(t, queries, 1)
	q := queries[0].(map[string]any)
	assert.Equal(t, "20 * * * *", q["schedule"], "schedule field should be injected into query YAML")
	_, hasInterval := q["interval_seconds"]
	assert.False(t, hasInterval, "interval_seconds should be absent when not set in the RC payload")
}

// TestValidateQuerySpec_BothScheduleAndInterval verifies that when both schedule and
// interval_seconds are set, the config flows through (cron wins downstream in Python).
func TestValidateQuerySpec_BothScheduleAndInterval(t *testing.T) {
	postgresCfg := integration.Config{
		Name:      defaultTestIntegration,
		Provider:  "file",
		Instances: []integration.Data{integration.Data("host: localhost\ndata_observability:\n  enabled: true\n")},
	}
	c := newTestComponentWithAC(t, []integration.Config{postgresCfg})

	payload := DOQueryPayload{
		ConfigID:     "cfg-both",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: "localhost"},
		Queries: []QuerySpec{
			{
				MonitorID:       77,
				Type:            "run_query",
				Query:           "SELECT 1",
				IntervalSeconds: 300,
				Schedule:        "*/15 * * * *",
				TimeoutSeconds:  10,
				Entity:          EntityMetadata{Platform: defaultTestIntegration, Database: "db", Table: "t"},
			},
		},
	}
	payloadJSON, err := json.Marshal(payload)
	require.NoError(t, err)

	statuses, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/cfg-both": {Config: payloadJSON},
	})

	require.Equal(t, state.ApplyStateAcknowledged, statuses["path/cfg-both"].State)
	require.Len(t, changes.Schedule, 1, "should schedule the DO check when both fields are set")

	var instance map[string]any
	require.NoError(t, yaml.Unmarshal(changes.Schedule[0].Instances[0], &instance))
	doConfig, ok := instance["data_observability"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, 10, doConfig["collection_interval"], "collection_interval must always be 10")

	queries, ok := doConfig["queries"].([]any)
	require.True(t, ok)
	require.Len(t, queries, 1)
	q := queries[0].(map[string]any)
	assert.Equal(t, "*/15 * * * *", q["schedule"], "schedule field should be injected")
	assert.Equal(t, 300, q["interval_seconds"], "interval_seconds should be present when set in the RC payload")
}

// TestValidateQuerySpec_NeitherSetRejected verifies that a query with neither schedule nor
// a positive interval_seconds is rejected with ApplyStateError and no check is scheduled.
func TestValidateQuerySpec_NeitherSetRejected(t *testing.T) {
	postgresCfg := integration.Config{
		Name:      defaultTestIntegration,
		Instances: []integration.Data{integration.Data("host: localhost\ndata_observability:\n  enabled: true\n")},
	}
	c := newTestComponentWithAC(t, []integration.Config{postgresCfg})

	payload := DOQueryPayload{
		ConfigID:     "cfg-neither",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: "localhost"},
		Queries: []QuerySpec{
			{
				MonitorID:       55,
				Type:            "run_query",
				Query:           "SELECT 1",
				IntervalSeconds: 0, // zero — invalid when no schedule
				TimeoutSeconds:  10,
				Entity:          EntityMetadata{Platform: defaultTestIntegration, Database: "db", Table: "t"},
			},
		},
	}
	payloadJSON, err := json.Marshal(payload)
	require.NoError(t, err)

	statuses, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/cfg-neither": {Config: payloadJSON},
	})

	require.Equal(t, state.ApplyStateError, statuses["path/cfg-neither"].State)
	assert.Contains(t, statuses["path/cfg-neither"].Error, "interval_seconds must be > 0 when schedule is unset")
	assert.Empty(t, changes.Schedule, "no check should be scheduled for invalid query")
}

// TestValidateQuerySpec_InvalidCronRejected verifies that a query with an invalid cron
// expression is rejected with ApplyStateError before any postgres config lookup occurs.
func TestValidateQuerySpec_InvalidCronRejected(t *testing.T) {
	// No postgres configs at all — if validation fires before findPostgresConfig, this test
	// will still report ApplyStateError (not "no matching postgres config").
	c := newTestComponentWithAC(t, []integration.Config{})

	payload := DOQueryPayload{
		ConfigID:     "cfg-badcron",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: "localhost"},
		Queries: []QuerySpec{
			{
				MonitorID:      33,
				Type:           "run_query",
				Query:          "SELECT 1",
				Schedule:       "not-a-cron",
				TimeoutSeconds: 10,
				Entity:         EntityMetadata{Platform: defaultTestIntegration, Database: "db", Table: "t"},
			},
		},
	}
	payloadJSON, err := json.Marshal(payload)
	require.NoError(t, err)

	statuses, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/cfg-badcron": {Config: payloadJSON},
	})

	require.Equal(t, state.ApplyStateError, statuses["path/cfg-badcron"].State)
	assert.Contains(t, statuses["path/cfg-badcron"].Error, "invalid cron schedule",
		"error should mention the bad cron expression")
	assert.Empty(t, changes.Schedule, "no check should be scheduled for invalid cron")
}

// TestValidateQuerySpec_ValidIntervalOnly verifies that existing behavior is preserved:
// a query with only interval_seconds set (no schedule) flows through correctly and
// does not inject a schedule field into the YAML.
func TestValidateQuerySpec_ValidIntervalOnly(t *testing.T) {
	postgresCfg := integration.Config{
		Name:      defaultTestIntegration,
		Provider:  "file",
		Instances: []integration.Data{integration.Data("host: localhost\ndata_observability:\n  enabled: true\n")},
	}
	c := newTestComponentWithAC(t, []integration.Config{postgresCfg})

	payload := DOQueryPayload{
		ConfigID:     "cfg-interval-only",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: "localhost"},
		Queries: []QuerySpec{
			{
				MonitorID:       99,
				Type:            "run_query",
				Query:           "SELECT count(*) FROM orders",
				IntervalSeconds: 60,
				TimeoutSeconds:  10,
				Entity:          EntityMetadata{Platform: defaultTestIntegration, Database: "shop", Table: "orders"},
			},
		},
	}
	payloadJSON, err := json.Marshal(payload)
	require.NoError(t, err)

	statuses, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/cfg-interval-only": {Config: payloadJSON},
	})

	require.Equal(t, state.ApplyStateAcknowledged, statuses["path/cfg-interval-only"].State)
	require.Len(t, changes.Schedule, 1, "should schedule the DO check")

	var instance map[string]any
	require.NoError(t, yaml.Unmarshal(changes.Schedule[0].Instances[0], &instance))
	doConfig, ok := instance["data_observability"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, 10, doConfig["collection_interval"], "collection_interval must always be 10")

	queries, ok := doConfig["queries"].([]any)
	require.True(t, ok)
	require.Len(t, queries, 1)
	q := queries[0].(map[string]any)
	assert.Equal(t, 60, q["interval_seconds"], "interval_seconds should be present")
	_, hasSchedule := q["schedule"]
	assert.False(t, hasSchedule, "schedule field must be absent when not set on the query")
}

// TestOnRCUpdate_SecondUpdateReusesStoredBase is a regression test for a bug where a SECOND RC
// update for an already-active config_id could resurrect the true original base config alongside
// a new DO check. After the first update, the base config's targeted instance is no longer
// present in GetUnresolvedConfigs() — autodiscovery only reports currently-scheduled configs, and
// reconcileBases has by then unscheduled it in favor of the DO check. Without reusing the stored
// base, a second onRCUpdate call would instead match the DO component's own previously-scheduled
// check as the "base" (it also satisfies matchesIdentifier + instanceHasDOEnabled), corrupting the
// digest reconcileBases tracks and causing it to wrongly restore the true original — exactly the
// "three parallel checks" duplication bug, triggered by a second update instead of the first.
func TestOnRCUpdate_SecondUpdateReusesStoredBase(t *testing.T) {
	const server = "172.17.128.2"
	const port = 39041
	sapHanaCfg := integration.Config{
		Name:     "sap_hana",
		Provider: "file",
		Instances: []integration.Data{
			integration.Data(fmt.Sprintf("server: %s\nport: %d\ndata_observability:\n  enabled: true\n", server, port)),
		},
	}

	mockAC := &mockAutodiscovery{
		Component: fxutil.Test[autodiscovery.Component](t, noopautoconfig.Module()),
		configs:   []integration.Config{sapHanaCfg},
	}
	c := &component{
		log:           logmock.New(t),
		ac:            mockAC,
		activeConfigs: make(map[string]activeConfigEntry),
		managedBases:  make(map[string]*managedBaseEntry),
	}

	dbID := DBIdentifier{Type: "self-hosted", Host: fmt.Sprintf("%s:%d", server, port)}
	makePayload := func(n int) []byte {
		queries := make([]QuerySpec, n)
		for i := range queries {
			queries[i] = QuerySpec{Type: "run_query", Query: fmt.Sprintf("SELECT %d", i), IntervalSeconds: 60, TimeoutSeconds: 10}
		}
		data, err := json.Marshal(DOQueryPayload{ConfigID: "cfg-saphana", DBIdentifier: dbID, Queries: queries})
		require.NoError(t, err)
		return data
	}

	// Update 1: 2 queries. The true original base has no other instances, so it's fully
	// unscheduled (no remainder) in favor of the DO check.
	_, changes1 := collectStatuses(c, map[string]state.RawConfig{"path/cfg-saphana": {Config: makePayload(2)}})
	require.Len(t, changes1.Unschedule, 1, "the true original base should be unscheduled")
	require.Len(t, changes1.Schedule, 1, "only the DO check should be scheduled")

	// Simulate autodiscovery applying changes1: the true original is gone from the active set;
	// only the DO check (which itself satisfies matchesIdentifier + instanceHasDOEnabled) remains.
	mockAC.configs = []integration.Config{changes1.Schedule[0]}

	// Update 2: same config_id, now 3 queries — e.g. a monitor edit changing the query count.
	_, changes2 := collectStatuses(c, map[string]state.RawConfig{"path/cfg-saphana": {Config: makePayload(3)}})

	// Regression check: the true original (0-query) base must never be rescheduled. Every config
	// scheduled by update 2 must carry DO queries.
	for _, cfg := range changes2.Schedule {
		var instance map[string]any
		require.NoError(t, yaml.Unmarshal(cfg.Instances[0], &instance))
		doSection, ok := instance["data_observability"].(map[string]any)
		require.True(t, ok, "scheduled config missing data_observability section — looks like the wrongly-restored original")
		queries, _ := doSection["queries"].([]any)
		assert.NotEmpty(t, queries, "scheduled config has no DO queries — looks like the wrongly-restored original")
	}
}

// --- SQL Server tests ---

// TestOnRCUpdate_SQLServer_SchedulesCheck verifies that a sqlserver integration config
// is matched and scheduled using the correct integration name (not "postgres").
func TestOnRCUpdate_SQLServer_SchedulesCheck(t *testing.T) {
	sqlserverCfg := integration.Config{
		Name:     "sqlserver",
		Provider: "file",
		NodeName: "node1",
		Instances: []integration.Data{
			integration.Data("host: sqlserver.example.com\nport: 1433\nusername: datadog\ndata_observability:\n  enabled: true\n"),
		},
	}
	c := newTestComponentWithAC(t, []integration.Config{sqlserverCfg})

	payload := DOQueryPayload{
		ConfigID:     "cfg-sqlserver",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: "sqlserver.example.com"},
		Queries: []QuerySpec{
			{
				MonitorID:       10,
				Type:            "run_query",
				Query:           "SELECT count(*) FROM sys.tables",
				IntervalSeconds: 60,
				TimeoutSeconds:  10,
				Entity:          EntityMetadata{Platform: "sqlserver", Database: "master", Table: "sys.tables"},
			},
		},
	}
	payloadJSON, err := json.Marshal(payload)
	require.NoError(t, err)

	statuses, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/cfg-sqlserver": {Config: payloadJSON, Metadata: state.Metadata{ID: "rc-sqlserver"}},
	})

	require.Equal(t, state.ApplyStateAcknowledged, statuses["path/cfg-sqlserver"].State)
	require.Len(t, changes.Schedule, 1)
	assert.Equal(t, "sqlserver", changes.Schedule[0].Name, "scheduled check must use sqlserver integration name")
	assert.Equal(t, "file", changes.Schedule[0].Provider)
	assert.Equal(t, "node1", changes.Schedule[0].NodeName)
	require.Contains(t, c.activeConfigs, "cfg-sqlserver")
}

// TestMatchesIdentifier_SQLServer_HostOnly verifies that a self-hosted or Azure VM SQL Server
// instance matches by host only (no Azure SQL DB deployment_type present).
func TestMatchesIdentifier_SQLServer_HostOnly(t *testing.T) {
	instance := map[string]any{
		"host": "sqlserver.internal",
		"port": 1433,
	}

	t.Run("matching host with different query databases", func(t *testing.T) {
		dbID := &DBIdentifier{Type: "self-hosted", Host: "sqlserver.internal"}
		queries := []QuerySpec{{DBName: "master"}, {DBName: "msdb"}}
		assert.True(t, evaluateInstanceIdentifier(instance, *dbID, "sqlserver", queries).matched)
	})

	t.Run("mismatching host", func(t *testing.T) {
		dbID := &DBIdentifier{Type: "self-hosted", Host: "other.internal"}
		assert.False(t, evaluateInstanceIdentifier(instance, *dbID, "sqlserver", nil).matched)
	})
}

// TestMatchesIdentifier_AzureSQLDB_HostAndDatabase verifies that Azure SQL Database instances
// require host equality and case-insensitive database equality for every query.
func TestMatchesIdentifier_AzureSQLDB_HostAndDatabase(t *testing.T) {
	instance := map[string]any{
		"host":     "myserver.database.windows.net",
		"database": "MyDB",
		"azure": map[string]any{
			"deployment_type": "sql_database",
		},
	}
	dbID := &DBIdentifier{Type: "self-hosted", Host: "myserver.database.windows.net"}

	t.Run("host and same-case query databases match", func(t *testing.T) {
		queries := []QuerySpec{{DBName: "MyDB"}, {DBName: "MyDB"}}
		assert.True(t, evaluateInstanceIdentifier(instance, *dbID, "sqlserver", queries).matched)
	})

	t.Run("host matches but query database does not", func(t *testing.T) {
		queries := []QuerySpec{{DBName: "OtherDB"}}
		assert.False(t, evaluateInstanceIdentifier(instance, *dbID, "sqlserver", queries).matched)
	})

	t.Run("database matching is case-insensitive", func(t *testing.T) {
		queries := []QuerySpec{{DBName: "mydb"}}
		assert.True(t, evaluateInstanceIdentifier(instance, *dbID, "sqlserver", queries).matched, "MyDB must match mydb")
	})

	t.Run("mixed query databases do not match", func(t *testing.T) {
		queries := []QuerySpec{{DBName: "MyDB"}, {DBName: "OtherDB"}}
		assert.False(t, evaluateInstanceIdentifier(instance, *dbID, "sqlserver", queries).matched)

		otherInstance := map[string]any{
			"host":     "myserver.database.windows.net",
			"database": "OtherDB",
			"azure": map[string]any{
				"deployment_type": "sql_database",
			},
		}
		assert.False(t, evaluateInstanceIdentifier(otherInstance, *dbID, "sqlserver", queries).matched)
	})

	t.Run("empty queries do not match", func(t *testing.T) {
		assert.False(t, evaluateInstanceIdentifier(instance, *dbID, "sqlserver", nil).matched)
	})

	t.Run("host does not match", func(t *testing.T) {
		otherDBID := &DBIdentifier{Type: "self-hosted", Host: "otherserver.database.windows.net"}
		assert.False(t, evaluateInstanceIdentifier(instance, *otherDBID, "sqlserver", []QuerySpec{{DBName: "MyDB"}}).matched)
	})
}

// TestOnRCUpdate_EmptyIdentifierHost verifies that an empty db_identifier.host is rejected before
// any local instance can be selected.
func TestOnRCUpdate_EmptyIdentifierHost(t *testing.T) {
	sqlserverCfg := integration.Config{
		Name:      "sqlserver",
		Provider:  "file",
		Instances: []integration.Data{integration.Data("host: sqlserver.example.com\ndata_observability:\n  enabled: true\n")},
	}
	c := newTestComponentWithAC(t, []integration.Config{sqlserverCfg})

	payloadJSON, err := json.Marshal(DOQueryPayload{
		ConfigID:     "cfg-empty-host",
		DBIdentifier: DBIdentifier{Type: "self-hosted"},
		Queries:      []QuerySpec{{DBName: "master", Type: "run_query", Query: "SELECT 1", IntervalSeconds: 60, TimeoutSeconds: 10}},
	})
	require.NoError(t, err)

	statuses, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/cfg-empty-host": {Config: payloadJSON},
	})

	require.Equal(t, state.ApplyStateError, statuses["path/cfg-empty-host"].State)
	assert.Equal(t, "empty db_identifier.host", statuses["path/cfg-empty-host"].Error)
	assert.Empty(t, changes.Schedule)
	assert.Empty(t, changes.Unschedule)
}

// TestOnRCUpdate_AzureSQLDB_RejectsCrossDBPayload verifies that an RC payload targeting
// another database cannot be injected into a MyDB instance sharing the same Azure SQL Server host.
func TestOnRCUpdate_AzureSQLDB_RejectsCrossDBPayload(t *testing.T) {
	sqlserverCfg := integration.Config{
		Name:     "sqlserver",
		Provider: "file",
		Instances: []integration.Data{
			integration.Data("host: myserver.database.windows.net\ndatabase: MyDB\nazure:\n  deployment_type: sql_database\ndata_observability:\n  enabled: true\n"),
		},
	}
	c := newTestComponentWithAC(t, []integration.Config{sqlserverCfg})

	payload := DOQueryPayload{
		ConfigID:     "cfg-wrongdb",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: "myserver.database.windows.net"},
		Queries:      []QuerySpec{{DBName: "OtherDB", Type: "run_query", Query: "SELECT 1", IntervalSeconds: 60, TimeoutSeconds: 10}},
	}
	payloadJSON, err := json.Marshal(payload)
	require.NoError(t, err)

	statuses, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/cfg-wrongdb": {Config: payloadJSON},
	})

	assert.Equal(t, state.ApplyStateError, statuses["path/cfg-wrongdb"].State)
	assert.Empty(t, changes.Schedule)
	assert.Empty(t, c.activeConfigs)
}

// TestOnRCUpdate_AzureSQLDB_PreservesSiblingDatabase checks that targeting one Azure SQL
// database does not remove another database that shares the server host.
func TestOnRCUpdate_AzureSQLDB_PreservesSiblingDatabase(t *testing.T) {
	const host = "myserver.database.windows.net"
	sqlserverCfg := integration.Config{
		Name:     "sqlserver",
		Provider: "file",
		Instances: []integration.Data{
			integration.Data("host: " + host + "\ndatabase: MyDB\nazure:\n  deployment_type: sql_database\ndata_observability:\n  enabled: true\n"),
			integration.Data("host: " + host + "\ndatabase: OtherDB\nazure:\n  deployment_type: sql_database\ndata_observability:\n  enabled: true\n"),
		},
	}
	c := newTestComponentWithAC(t, []integration.Config{sqlserverCfg})

	payload := DOQueryPayload{
		ConfigID:     "cfg-my-db",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: host},
		Queries:      []QuerySpec{{DBName: "mydb", Type: "run_query", Query: "SELECT 1", IntervalSeconds: 60, TimeoutSeconds: 10}},
	}
	payloadJSON, err := json.Marshal(payload)
	require.NoError(t, err)

	statuses, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/cfg-my-db": {Config: payloadJSON},
	})

	require.Equal(t, state.ApplyStateAcknowledged, statuses["path/cfg-my-db"].State)
	require.Len(t, changes.Unschedule, 1, "should unschedule the original two-instance config")
	require.Len(t, changes.Schedule, 2, "should schedule the targeted check and the sibling remainder")

	databasesWithQueries := make(map[string]bool)
	for _, cfg := range changes.Schedule {
		for _, instanceData := range cfg.Instances {
			var instance map[string]any
			require.NoError(t, yaml.Unmarshal(instanceData, &instance))
			database, _ := instance["database"].(string)
			dataObservability, ok := instance["data_observability"].(map[string]any)
			require.True(t, ok)
			_, hasQueries := dataObservability["queries"]
			databasesWithQueries[database] = hasQueries
		}
	}

	assert.True(t, databasesWithQueries["MyDB"], "the targeted database must receive queries")
	assert.False(t, databasesWithQueries["OtherDB"], "the sibling must remain unchanged")
}

// TestOnRCUpdate_SQLServer_DisableRestoresOriginalConfig verifies that sending an empty
// queries list for a previously active SQL Server config re-schedules the original config.
func TestOnRCUpdate_SQLServer_DisableRestoresOriginalConfig(t *testing.T) {
	sqlserverCfg := integration.Config{
		Name:     "sqlserver",
		Provider: "file",
		NodeName: "node1",
		Instances: []integration.Data{
			integration.Data("host: sqlserver.example.com\nport: 1433\ndata_observability:\n  enabled: true\n"),
		},
	}
	c := newTestComponentWithAC(t, []integration.Config{sqlserverCfg})

	// First: schedule a DO config so the base config becomes managed.
	enable := DOQueryPayload{
		ConfigID:     "cfg-sqlserver-disable",
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: "sqlserver.example.com"},
		Queries:      []QuerySpec{{Type: "run_query", Query: "SELECT 1", IntervalSeconds: 60, TimeoutSeconds: 10}},
	}
	enableJSON, err := json.Marshal(enable)
	require.NoError(t, err)
	collectStatuses(c, map[string]state.RawConfig{"path/config": {Config: enableJSON}})
	require.Contains(t, c.activeConfigs, "cfg-sqlserver-disable")

	// Now: empty queries disables the DO config and restores the original sqlserver config.
	statuses, changes := collectStatuses(c, map[string]state.RawConfig{
		"path/config": {Config: []byte(`{"config_id": "cfg-sqlserver-disable", "queries": []}`)},
	})

	assert.Equal(t, state.ApplyStateAcknowledged, statuses["path/config"].State)
	assert.Empty(t, c.activeConfigs)
	require.Len(t, changes.Unschedule, 1, "should unschedule the DO sqlserver check")
	require.Len(t, changes.Schedule, 1, "should re-schedule the original base sqlserver config")
	assert.Equal(t, sqlserverCfg, changes.Schedule[0])
	assert.Equal(t, "sqlserver", changes.Schedule[0].Name)
}

var oracleConnectionCases = []struct {
	name     string
	instance string
	target   string
}{
	{"default port", "server: db", "db:1521"},
	{"null port", "server: db\nport: null", "db:1521"},
	{"zero port", "server: db\nport: 0", "db:1521"},
	{"embedded zero port", "server: db:0", "db"},
	{"service", "server: db\nservice_name: sales", "db:1521/sales"},
	{"explicit port", "server: db\nport: 1522\nservice_name: sales", "db:1522/sales"},
	{"embedded port", "server: db:1522\nservice_name: sales", "db:1522/sales"},
	{"embedded port with null port", "server: db:1522\nport: null", "db:1522"},
	{"port override", "server: db:1522\nport: 1523", "db:1523"},
	{"reported hostname", "server: db\nreported_hostname: production\nservice_name: sales", "db[production]:1521/sales"},
	{"TNS alias", "tns_alias: SALES", "SALES"},
	{"TNS precedence", "tns_alias: SALES\nserver: db\nport: 1522\nservice_name: sales\nreported_hostname: production", "SALES"},
	{"custom identity", "server: db\ndatabase_identifier:\n  template: '$resolved_hostname/$cdb_name'", "db:1521"},
	{"uses server", "server: db\nhost: other", "db:1521"},
}

func TestOracleConnectionHost(t *testing.T) {
	for _, tt := range oracleConnectionCases {
		t.Run(tt.name, func(t *testing.T) {
			var instance map[string]any
			require.NoError(t, yaml.Unmarshal([]byte(tt.instance), &instance))
			assert.True(t, instanceMatchesIdentifier(instance, DBIdentifier{Host: tt.target}, "oracle"))
			assert.False(t, instanceMatchesIdentifier(instance, DBIdentifier{Host: tt.target + "-other"}, "oracle"))
		})
	}
	for _, tt := range []struct {
		name, instance, target string
	}{
		{"bare host", "server: db\nservice_name: sales", "db"},
		{"missing service", "server: db\nservice_name: sales", "db:1521"},
		{"different service", "server: db\nservice_name: sales", "db:1521/hr"},
		{"different port", "server: db\nport: 1522", "db:1521"},
		{"empty host", "server: db", ""},
		{"missing server", "port: 1521", ":1521"},
		{"invalid port", "server: db\nport: invalid", "db:1521"},
		{"invalid embedded port", "server: db:invalid", "db:1521"},
		{"custom identifier is not the selector", "server: db\ndatabase_identifier:\n  template: custom", "custom"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var instance map[string]any
			require.NoError(t, yaml.Unmarshal([]byte(tt.instance), &instance))
			assert.False(t, instanceMatchesIdentifier(instance, DBIdentifier{Host: tt.target}, "oracle"))
		})
	}
}

func oracleTestConfig() integration.Config {
	return integration.Config{
		Name: "oracle", Provider: "file", Source: "file:oracle.yaml", NodeName: "node1",
		InitConfig: integration.Data(`use_instant_client: true
propagate_agent_tags: true
global_custom_queries:
  - query: SELECT 1 FROM dual
    columns: [{name: one, type: gauge}]
`),
		Instances: []integration.Data{
			integration.Data("server: db\nservice_name: sales\nusername: datadog\npassword: local-secret\n" +
				"dbm: false\noracle_client: true\ntags: [env:test]\ndatabase_identifier:\n  template: '$resolved_hostname/$cdb_name'\n" +
				"data_observability:\n  enabled: true\n"),
			integration.Data("server: db\nservice_name: hr\nusername: datadog\ndata_observability:\n  enabled: true\n"),
		},
	}
}

func oracleTestQuery(dbname string) QuerySpec {
	return QuerySpec{DBName: dbname, Query: "SELECT 1 FROM dual", IntervalSeconds: 60, TimeoutSeconds: 10}
}

func TestOracleInvalidUpdatePreservesActiveQueries(t *testing.T) {
	valid := oracleTestQuery("orcl.SALES")
	c := newTestComponentWithAC(t, []integration.Config{oracleTestConfig()})
	update := func(queries []QuerySpec) (map[string]state.ApplyStatus, integration.ConfigChanges) {
		return collectStatuses(c, map[string]state.RawConfig{
			"path": {Config: buildPayloadJSON(t, "do-oracle-test", "db:1521/sales", queries)},
		})
	}
	statuses, changes := update([]QuerySpec{valid})
	require.Equal(t, state.ApplyStateAcknowledged, statuses["path"].State)
	applyOracleTestChanges(c, changes)
	active := c.activeConfigs["do-oracle-test"]

	cases := []struct {
		field  string
		change func(*QuerySpec)
	}{
		{"dbname", func(q *QuerySpec) { q.DBName = " " }},
		{"query", func(q *QuerySpec) { q.Query = "\n" }},
		{"timeout_seconds", func(q *QuerySpec) { q.TimeoutSeconds = 0 }},
		{"schedule", func(q *QuerySpec) { q.Schedule = "@daily" }},
	}
	for _, tc := range cases {
		t.Run(tc.field, func(t *testing.T) {
			invalid := valid
			tc.change(&invalid)
			statuses, changes := update([]QuerySpec{valid, invalid})
			require.Equal(t, state.ApplyStateError, statuses["path"].State)
			assert.Contains(t, statuses["path"].Error, tc.field)
			assert.Empty(t, changes.Schedule)
			assert.Empty(t, changes.Unschedule)
			assert.Equal(t, active, c.activeConfigs["do-oracle-test"])
		})
	}
}

func TestOracleQueryDurationBounds(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("all positive int32 seconds fit in a duration")
	}
	maxSeconds := math.MaxInt64 / int64(time.Second)
	q := oracleTestQuery("orcl.SALES")
	q.IntervalSeconds = int(maxSeconds)
	q.TimeoutSeconds = int(maxSeconds)
	require.NoError(t, validateOracleQueries([]QuerySpec{q}))
	q.IntervalSeconds++
	require.ErrorContains(t, validateOracleQueries([]QuerySpec{q}), "interval_seconds")
	q.Schedule = "0 1 * * *"
	require.NoError(t, validateOracleQueries([]QuerySpec{q}))
	q.TimeoutSeconds++
	require.ErrorContains(t, validateOracleQueries([]QuerySpec{q}), "timeout_seconds")
}

func TestOracleMatchingScopeAndOptIn(t *testing.T) {
	base := oracleTestConfig()
	disabled := base
	disabled.Instances = []integration.Data{integration.Data("server: db\nservice_name: sales\ndata_observability:\n  enabled: false\n")}
	postgres := integration.Config{
		Name:      "postgres",
		Instances: []integration.Data{integration.Data("host: db:1521/sales\ndata_observability:\n  enabled: true\n")},
	}
	c := newTestComponentWithAC(t, []integration.Config{postgres, disabled})
	_, _, _, err := c.findMatchingConfig("do-oracle-test", &DBIdentifier{Host: "db:1521/sales"}, nil)
	require.Error(t, err)

	c.ac.(*mockAutodiscovery).configs = []integration.Config{postgres, disabled, base}
	cfg, _, identity, err := c.findMatchingConfig("do-oracle-test", &DBIdentifier{Host: "db:1521/sales"}, nil)
	require.NoError(t, err)
	assert.Equal(t, base, *cfg)
	assert.Equal(t, identifyInstanceConfig(base.Instances[0]), identity)

	cfg, _, _, err = c.findMatchingConfig("do-test", &DBIdentifier{Host: "db:1521/sales"}, nil)
	require.NoError(t, err)
	assert.Equal(t, postgres, *cfg)
}

func TestOracleRemoteConfigRejectsAmbiguousEndpoint(t *testing.T) {
	base := oracleTestConfig()
	second := base
	second.Source = "file:reporting.yaml"
	second.Instances = []integration.Data{integration.Data("server: db\nservice_name: sales\nusername: reporting\ndata_observability:\n  enabled: true\n")}
	combined := base
	combined.Instances = append(combined.Instances, second.Instances...)
	updates := map[string]state.RawConfig{
		"sales": {Config: buildPayloadJSON(t, "do-oracle-sales", "db:1521/sales", []QuerySpec{oracleTestQuery("orcl.SALES")})},
	}
	for name, configs := range map[string][]integration.Config{
		"same file":      {combined},
		"separate files": {base, second},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestComponentWithAC(t, configs)
			statuses, changes := collectStatuses(c, updates)
			require.Equal(t, state.ApplyStateError, statuses["sales"].State)
			assert.Contains(t, statuses["sales"].Error, "ambiguous Oracle instance match")
			assert.True(t, changes.IsEmpty())
		})
	}

	t.Run("second file added after scheduling", func(t *testing.T) {
		c := newTestComponentWithAC(t, []integration.Config{base})
		statuses, changes := collectStatuses(c, updates)
		require.Equal(t, state.ApplyStateAcknowledged, statuses["sales"].State)
		applyOracleTestChanges(c, changes)
		ac := c.ac.(*mockAutodiscovery)
		ac.configs = append(ac.configs, second)
		statuses, changes = collectStatuses(c, updates)
		require.Equal(t, state.ApplyStateError, statuses["sales"].State)
		assert.Contains(t, statuses["sales"].Error, "ambiguous Oracle instance match")
		applyOracleTestChanges(c, changes)
		assert.ElementsMatch(t, []integration.Config{base, second}, ac.configs)
	})
}

func TestOracleUnscopedConfigKeepsMatchedIntegration(t *testing.T) {
	oracle := integration.Config{Name: "oracle", Instances: []integration.Data{integration.Data("tns_alias: sales\ndata_observability:\n  enabled: true\n")}}
	postgres := integration.Config{Name: "postgres", Instances: []integration.Data{integration.Data("host: sales\ndata_observability:\n  enabled: true\n")}}
	c := newTestComponentWithAC(t, []integration.Config{oracle})
	updates := map[string]state.RawConfig{
		"manual": {Config: buildPayloadJSON(t, "manual-sales", "sales", []QuerySpec{oracleTestQuery("orcl.SALES")})},
	}
	statuses, changes := collectStatuses(c, updates)
	require.Equal(t, state.ApplyStateAcknowledged, statuses["manual"].State)
	applyOracleTestChanges(c, changes)
	ac := c.ac.(*mockAutodiscovery)
	ac.configs = append(ac.configs, postgres)
	updates["postgres"] = state.RawConfig{Config: buildPayloadJSON(t, "do-postgres", "sales", singleQuery)}
	statuses, changes = collectStatuses(c, updates)
	require.Equal(t, state.ApplyStateAcknowledged, statuses["postgres"].State)
	applyOracleTestChanges(c, changes)
	require.Len(t, c.managedBases, 2)
	require.Equal(t, oracle, c.baseConfigs("manual-sales")[0])
	statuses, _ = collectStatuses(c, updates)
	require.Equal(t, state.ApplyStateAcknowledged, statuses["manual"].State)
	assert.Equal(t, "oracle", c.activeConfigs["manual-sales"].checkConfig.Name)
}

func applyOracleTestChanges(c *component, changes integration.ConfigChanges) {
	ac := c.ac.(*mockAutodiscovery)
	configs := make(map[string]integration.Config)
	for _, cfg := range ac.configs {
		configs[cfg.Digest()] = cfg
	}
	for _, cfg := range changes.Unschedule {
		delete(configs, cfg.Digest())
	}
	for _, cfg := range changes.Schedule {
		configs[cfg.Digest()] = cfg
	}
	ac.configs = nil
	for _, cfg := range configs {
		ac.configs = append(ac.configs, cfg)
	}
}

func TestOracleRemoteConfigLifecycle(t *testing.T) {
	for _, removeWithEmptyQueries := range []bool{false, true} {
		name := "snapshot removal"
		if removeWithEmptyQueries {
			name = "empty queries removal"
		}
		t.Run(name, func(t *testing.T) {
			base := oracleTestConfig()
			originalDigest := base.Digest()
			c := newTestComponentWithAC(t, []integration.Config{base})
			queries := []QuerySpec{{
				DBName: "CDB.SALES", Type: "run_query", Query: "SELECT COUNT(*) FROM orders",
				IntervalSeconds: 60, TimeoutSeconds: 5, Entity: EntityMetadata{Platform: "oracle", Account: "custom"},
				CustomSQLSelectFields: &CustomSQLSelectFields{MetricConfigID: 42, EntityID: "entity"},
			}}
			updates := map[string]state.RawConfig{
				"path": {Config: buildPayloadJSON(t, "do-oracle-test", "db:1521/sales", queries), Metadata: state.Metadata{ID: "rc-id"}},
			}
			statuses, changes := collectStatuses(c, updates)
			require.Equal(t, state.ApplyStateAcknowledged, statuses["path"].State)
			require.Len(t, changes.Schedule, 2)
			assert.Equal(t, []integration.Config{base}, changes.Unschedule)
			entry := c.activeConfigs["do-oracle-test"]
			assert.Contains(t, changes.Schedule, entry.checkConfig)
			assert.Equal(t, base.InitConfig, entry.checkConfig.InitConfig)
			assert.Equal(t, base.Provider, entry.checkConfig.Provider)
			assert.Equal(t, base.NodeName, entry.checkConfig.NodeName)

			var original, injected map[string]any
			require.NoError(t, yaml.Unmarshal(base.Instances[0], &original))
			require.NoError(t, yaml.Unmarshal(entry.checkConfig.Instances[0], &injected))
			doFields := injected["data_observability"].(map[string]any)
			assert.Equal(t, 10, doFields["collection_interval"])
			assert.Equal(t, "rc-id", doFields["config_id"])
			query := doFields["queries"].([]any)[0].(map[string]any)
			assert.Equal(t, 5000, query["query_timeout"])
			assert.Equal(t, "CDB.SALES", query["dbname"])
			assert.Equal(t, 42, query["custom_sql_select_fields"].(map[string]any)["metric_config_id"])
			delete(doFields, "queries")
			delete(doFields, "config_id")
			delete(doFields, "collection_interval")
			assert.Equal(t, original, injected)
			remainder := c.managedBases[originalDigest].remainder
			require.NotNil(t, remainder)
			assert.Equal(t, []integration.Data{base.Instances[1]}, remainder.Instances)
			assert.Equal(t, base.InitConfig, remainder.InitConfig)
			applyOracleTestChanges(c, changes)

			queries[0].Query = "SELECT 2 FROM dual"
			updates["path"] = state.RawConfig{Config: buildPayloadJSON(t, "do-oracle-test", "db:1521/sales", queries)}
			statuses, changes = collectStatuses(c, updates)
			require.Equal(t, state.ApplyStateAcknowledged, statuses["path"].State)
			require.Len(t, changes.Schedule, 1)
			assert.Equal(t, []integration.Config{entry.checkConfig}, changes.Unschedule)
			assert.Equal(t, base, *c.activeConfigs["do-oracle-test"].baseCfg)
			assert.Equal(t, base.InitConfig, changes.Schedule[0].InitConfig)
			require.NoError(t, yaml.Unmarshal(changes.Schedule[0].Instances[0], &injected))
			query = injected["data_observability"].(map[string]any)["queries"].([]any)[0].(map[string]any)
			assert.Equal(t, queries[0].Query, query["query"])
			applyOracleTestChanges(c, changes)

			updates = nil
			if removeWithEmptyQueries {
				updates = map[string]state.RawConfig{"path": {Config: buildPayloadJSON(t, "do-oracle-test", "db:1521/sales", nil)}}
			}
			_, changes = collectStatuses(c, updates)
			assert.Equal(t, []integration.Config{base}, changes.Schedule)
			require.Len(t, changes.Unschedule, 2)
			applyOracleTestChanges(c, changes)
			assert.Equal(t, []integration.Config{base}, c.ac.(*mockAutodiscovery).configs)
			assert.Empty(t, c.activeConfigs)
			assert.Empty(t, c.managedBases)
			assert.Equal(t, originalDigest, base.Digest())
		})
	}
}

func TestOracleRemoteConfigMultipleTargets(t *testing.T) {
	base := oracleTestConfig()
	c := newTestComponentWithAC(t, []integration.Config{base})
	updates := map[string]state.RawConfig{
		"sales": {Config: buildPayloadJSON(t, "do-oracle-sales", "db:1521/sales", []QuerySpec{oracleTestQuery("orcl.SALES")})},
		"hr":    {Config: buildPayloadJSON(t, "do-oracle-hr", "db:1521/hr", []QuerySpec{oracleTestQuery("orcl.HR")})},
	}
	statuses, changes := collectStatuses(c, map[string]state.RawConfig{"sales": updates["sales"]})
	require.Equal(t, state.ApplyStateAcknowledged, statuses["sales"].State)
	applyOracleTestChanges(c, changes)

	statuses, changes = collectStatuses(c, updates)
	require.Equal(t, state.ApplyStateAcknowledged, statuses["sales"].State)
	require.Equal(t, state.ApplyStateAcknowledged, statuses["hr"].State)
	applyOracleTestChanges(c, changes)
	require.Len(t, c.ac.(*mockAutodiscovery).configs, 2)
	require.Len(t, c.managedBases, 1)
	assert.Nil(t, c.managedBases[base.Digest()].remainder)
	for _, entry := range c.activeConfigs {
		assert.Equal(t, base, *entry.baseCfg)
	}

	delete(updates, "sales")
	_, changes = collectStatuses(c, updates)
	applyOracleTestChanges(c, changes)
	require.Len(t, c.ac.(*mockAutodiscovery).configs, 2)
	assert.Equal(t, []integration.Data{base.Instances[0]}, c.managedBases[base.Digest()].remainder.Instances)

	_, changes = collectStatuses(c, nil)
	applyOracleTestChanges(c, changes)
	assert.Equal(t, []integration.Config{base}, c.ac.(*mockAutodiscovery).configs)
}
