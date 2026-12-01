// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datasecurity

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	yaml "go.yaml.in/yaml/v3"

	autodiscovery "github.com/DataDog/datadog-agent/comp/core/autodiscovery/def"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	noopautoconfig "github.com/DataDog/datadog-agent/comp/core/autodiscovery/noopimpl"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/types"
	rcmock "github.com/DataDog/datadog-agent/pkg/config/remote/client/mock"
	"github.com/DataDog/datadog-agent/pkg/config/remote/data"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

type mockedAutodiscovery struct {
	autodiscovery.Component
	configs []integration.Config
}

func (m *mockedAutodiscovery) GetUnresolvedConfigs() []integration.Config {
	return m.configs
}

func (m *mockedAutodiscovery) GetAllConfigs() []integration.Config {
	return m.configs
}

func getMockedAutodiscovery(t *testing.T, configs []integration.Config) autodiscovery.Component {
	return &mockedAutodiscovery{
		Component: fxutil.Test[autodiscovery.Component](t, noopautoconfig.Module()),
		configs:   configs,
	}
}

// postgresInstanceConfig is a postgres integration instance the provider resolves
// the scan connection from.
const postgresInstanceConfig = `
host: db-host
port: 5678
username: datadog
password: secret
ssl: verify-full
ssl_root_cert: /etc/ssl/root.crt
`

// scanTaskConfig is a valid Data Security scan task RC payload (JSON, which is
// also valid YAML). The scanning rule carries a license so we can assert it is
// forwarded downstream.
const scanTaskConfig = `{
  "task_id": "task-1",
  "scanning_rules": [
    {"id": "rule-1", "license": "proprietary", "pattern": "\\d+"}
  ],
  "scan_data": [
    {
      "sub_task_id": "sub-1",
      "query": "SELECT * FROM users",
      "timeout_seconds": 30,
      "entity": {
        "platform": "postgres",
        "database_cluster_name": "cluster",
        "database_instance_name": "instance",
        "database_host_name": "db-host",
        "database": "app",
        "schema": "public",
        "table": "users"
      }
    }
  ]
}`

// scanTaskUnknownHostConfig is a valid scan task whose entity host does not match any configured
// postgres instance, so the connection cannot be resolved.
const scanTaskUnknownHostConfig = `{
  "task_id": "task-1",
  "scanning_rules": [
    {"id": "rule-1", "license": "proprietary", "pattern": "\\d+"}
  ],
  "scan_data": [
    {
      "sub_task_id": "sub-1",
      "query": "SELECT * FROM users",
      "timeout_seconds": 30,
      "entity": {
        "platform": "postgres",
        "database_cluster_name": "cluster",
        "database_instance_name": "instance",
        "database_host_name": "unknown-host",
        "database": "app",
        "schema": "public",
        "table": "users"
      }
    }
  ]
}`

// scanTaskPartialConfig has one buildable sub task (identical to the one in scanTaskConfig) and two
// that are not: one with an unknown host and one with an unsupported platform.
const scanTaskPartialConfig = `{
  "task_id": "task-1",
  "scanning_rules": [
    {"id": "rule-1", "license": "proprietary", "pattern": "\\d+"}
  ],
  "scan_data": [
    {
      "sub_task_id": "sub-1",
      "query": "SELECT * FROM users",
      "timeout_seconds": 30,
      "entity": {
        "platform": "postgres",
        "database_cluster_name": "cluster",
        "database_instance_name": "instance",
        "database_host_name": "db-host",
        "database": "app",
        "schema": "public",
        "table": "users"
      }
    },
    {
      "sub_task_id": "sub-bad-host",
      "query": "SELECT * FROM orders",
      "timeout_seconds": 30,
      "entity": {"platform": "postgres", "database_host_name": "unknown-host", "database": "app", "schema": "public", "table": "orders"}
    },
    {
      "sub_task_id": "sub-bad-platform",
      "query": "SELECT 1",
      "timeout_seconds": 30,
      "entity": {"platform": "oracle", "database_host_name": "db-host", "database": "app", "schema": "public", "table": "t"}
    }
  ]
}`

// wantCheckInstance is the check instance the provider is expected to emit for
// scanTaskConfig once the local postgres connection has been resolved. The
// scanning rule (with its license) is forwarded verbatim.
const wantCheckInstance = `
min_collection_interval: 0
task_id: task-1
scanning_rules:
  - id: rule-1
    license: proprietary
    pattern: '\d+'
scan_data:
  - sub_task_id: sub-1
    query: SELECT * FROM users
    timeout_seconds: 30
    entity:
      platform: postgres
      database_cluster_name: cluster
      database_instance_name: instance
      database_host_name: db-host
      database: app
      schema: public
      table: users
    connection:
      host: db-host
      port: 5678
      dbname: app
      username: datadog
      password: secret
      ssl: verify-full
      ssl_root_cert: /etc/ssl/root.crt
`

// rawScanTask builds the RC payload for a scan task delivered at the given path/id.
func rawScanTask(id, scanTask string) state.RawConfig {
	return state.RawConfig{Config: []byte(scanTask), Metadata: state.Metadata{ID: id}}
}

func postgresIntegration() integration.Config {
	return integration.Config{
		Name:      postgresIntegrationName,
		Instances: []integration.Data{integration.Data(postgresInstanceConfig)},
	}
}

const mysqlInstanceConfig = `
host: localhost
username: datadog
password: secret
ssl:
  ca: /etc/mysql/ca.pem
`

func mysqlIntegration() integration.Config {
	return integration.Config{
		Name:      mysqlIntegrationName,
		Instances: []integration.Data{integration.Data(mysqlInstanceConfig)},
	}
}

// newTestController builds a controller with the given autodiscovery configs and returns the mock
// RC client it subscribes through along with the provider.
func newTestController(t *testing.T, adConfigs []integration.Config) (*rcmock.Component, types.ConfigProvider) {
	rc := rcmock.NewComponent()
	provider := NewController(getMockedAutodiscovery(t, adConfigs), rc, false)
	return rc, provider
}

func TestPostgresSSLMode(t *testing.T) {
	tests := []struct {
		name       string
		instance   map[string]any
		enforceSSL bool
		want       string
		wantErr    bool
	}{
		{name: "not enforcing keeps unset", instance: map[string]any{"host": "db"}, want: ""},
		{name: "not enforcing keeps allow", instance: map[string]any{"host": "db", "ssl": "allow"}, want: "allow"},
		{name: "unset is elevated", instance: map[string]any{"host": "db"}, enforceSSL: true, want: "require"},
		{name: "empty is elevated", instance: map[string]any{"host": "db", "ssl": ""}, enforceSSL: true, want: "require"},
		{name: "disable is elevated", instance: map[string]any{"host": "db", "ssl": "disable"}, enforceSSL: true, want: "require"},
		{name: "allow is elevated", instance: map[string]any{"host": "db", "ssl": "allow"}, enforceSSL: true, want: "require"},
		{name: "prefer is elevated", instance: map[string]any{"host": "db", "ssl": "prefer"}, enforceSSL: true, want: "require"},
		{name: "invalid value is elevated", instance: map[string]any{"host": "db", "ssl": "bogus"}, enforceSSL: true, want: "require"},
		{name: "non-string value is elevated", instance: map[string]any{"host": "db", "ssl": true}, enforceSSL: true, want: "require"},
		{name: "require is kept", instance: map[string]any{"host": "db", "ssl": "require"}, enforceSSL: true, want: "require"},
		{name: "verify-ca is kept", instance: map[string]any{"host": "db", "ssl": "verify-ca"}, enforceSSL: true, want: "verify-ca"},
		{name: "verify-full is kept", instance: map[string]any{"host": "db", "ssl": "verify-full"}, enforceSSL: true, want: "verify-full"},
		{name: "not enforcing accepts unix socket", instance: map[string]any{"host": "/var/run/postgresql", "ssl": "allow"}, want: "allow"},
		{name: "enforcing rejects unix socket", instance: map[string]any{"host": "/var/run/postgresql", "ssl": "require"}, enforceSSL: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := instanceString(tt.instance, "host")
			got, err := postgresSSLMode(tt.instance, host, tt.enforceSSL)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestControllerDoesNotSubscribeWithoutPostgres asserts the controller does not subscribe to RC
// until a postgres integration is configured.
func TestControllerDoesNotSubscribeWithoutPostgres(t *testing.T) {
	rc, _ := newTestController(t, nil)

	assert.Zero(t, rc.Subscribers(string(data.ProductDataSecurityDBScanTasks)), "controller should not subscribe without a postgres integration")
}

func TestBuildMySQLConnection(t *testing.T) {
	e := entity{Platform: mysqlPlatform, Database: "shop", Table: "users"}
	tests := []struct {
		name       string
		instance   map[string]any
		enforceSSL bool
		want       connection
		wantErr    string
	}{
		{
			name:     "default port and no TLS mapping",
			instance: map[string]any{"host": "db", "username": "datadog", "password": "secret"},
			want:     connection{Host: "db", Port: 3306, DBName: "shop", Username: "datadog", Password: "secret", SSLMode: "disable"},
		},
		{
			name:     "instance port",
			instance: map[string]any{"host": "db", "port": 3307},
			want:     connection{Host: "db", Port: 3307, DBName: "shop", SSLMode: "disable"},
		},
		{
			name:     "legacy user and pass",
			instance: map[string]any{"host": "db", "user": "legacy", "pass": "legacy-pw"},
			want:     connection{Host: "db", Port: 3306, DBName: "shop", Username: "legacy", Password: "legacy-pw", SSLMode: "disable"},
		},
		{
			name:     "empty TLS mapping is no mapping",
			instance: map[string]any{"host": "db", "ssl": map[string]any{}},
			want:     connection{Host: "db", Port: 3306, DBName: "shop", SSLMode: "disable"},
		},
		{
			name:       "enforcing requires TLS with an empty mapping",
			instance:   map[string]any{"host": "db", "ssl": map[string]any{}},
			enforceSSL: true,
			want:       connection{Host: "db", Port: 3306, DBName: "shop", SSLMode: "require"},
		},
		{
			name:     "CA verifies the host name by default",
			instance: map[string]any{"host": "db", "ssl": map[string]any{"ca": "/ca.pem"}},
			want:     connection{Host: "db", Port: 3306, DBName: "shop", SSLMode: "verify-full", SSLRootCert: "/ca.pem"},
		},
		{
			name:     "CA named system is a file path",
			instance: map[string]any{"host": "db", "ssl": map[string]any{"ca": "system"}},
			want:     connection{Host: "db", Port: 3306, DBName: "shop", SSLMode: "verify-full", SSLRootCert: "system"},
		},
		{
			name:     "empty CA verifies against the default CAs",
			instance: map[string]any{"host": "db", "ssl": map[string]any{"ca": ""}},
			want:     connection{Host: "db", Port: 3306, DBName: "shop", SSLMode: "verify-full"},
		},
		{
			name:     "non-string CA fails",
			instance: map[string]any{"host": "db", "ssl": map[string]any{"ca": 123}},
			wantErr:  `mysql host "db": ssl ca must be a file path`,
		},
		{
			name:     "non-mapping ssl fails",
			instance: map[string]any{"host": "db", "ssl": true},
			wantErr:  `mysql host "db": ssl must be a mapping`,
		},
		{
			name:     "null ssl is no mapping",
			instance: map[string]any{"host": "db", "ssl": nil},
			want:     connection{Host: "db", Port: 3306, DBName: "shop", SSLMode: "disable"},
		},
		{
			name:     "CA without host name check",
			instance: map[string]any{"host": "db", "ssl": map[string]any{"ca": "/ca.pem", "check_hostname": false}},
			want:     connection{Host: "db", Port: 3306, DBName: "shop", SSLMode: "verify-ca", SSLRootCert: "/ca.pem"},
		},
		{
			name:     "client certificate is forwarded",
			instance: map[string]any{"host": "db", "ssl": map[string]any{"cert": "/c.pem", "key": "/k.pem", "password": "pw"}},
			want:     connection{Host: "db", Port: 3306, DBName: "shop", SSLMode: "require", SSLCert: "/c.pem", SSLKey: "/k.pem", SSLPassword: "pw"},
		},
		{
			name:       "enforcing requires TLS without a mapping",
			instance:   map[string]any{"host": "db"},
			enforceSSL: true,
			want:       connection{Host: "db", Port: 3306, DBName: "shop", SSLMode: "require"},
		},
		{
			name:       "enforcing keeps a verifying mode",
			instance:   map[string]any{"host": "db", "ssl": map[string]any{"ca": "/ca.pem"}},
			enforceSSL: true,
			want:       connection{Host: "db", Port: 3306, DBName: "shop", SSLMode: "verify-full", SSLRootCert: "/ca.pem"},
		},
		{
			name:     "verify_mode true without CA verifies against the default CAs",
			instance: map[string]any{"host": "db", "ssl": map[string]any{"verify_mode": true}},
			want:     connection{Host: "db", Port: 3306, DBName: "shop", SSLMode: "verify-ca"},
		},
		{
			name:     "verify_mode strings are case-insensitive, optional verifies",
			instance: map[string]any{"host": "db", "ssl": map[string]any{"verify_mode": "Required"}},
			want:     connection{Host: "db", Port: 3306, DBName: "shop", SSLMode: "verify-ca"},
		},
		{
			name:     "verify_mode optional verifies",
			instance: map[string]any{"host": "db", "ssl": map[string]any{"verify_mode": "optional"}},
			want:     connection{Host: "db", Port: 3306, DBName: "shop", SSLMode: "verify-ca"},
		},
		{
			name:     "verify_mode true keeps the CA mapping",
			instance: map[string]any{"host": "db", "ssl": map[string]any{"ca": "/ca.pem", "verify_mode": "yes"}},
			want:     connection{Host: "db", Port: 3306, DBName: "shop", SSLMode: "verify-full", SSLRootCert: "/ca.pem"},
		},
		{
			name:     "verify_mode false with CA and no host name check requires TLS only",
			instance: map[string]any{"host": "db", "ssl": map[string]any{"ca": "/ca.pem", "check_hostname": false, "verify_mode": "NONE"}},
			want:     connection{Host: "db", Port: 3306, DBName: "shop", SSLMode: "require"},
		},
		{
			name:     "verify_mode false with CA and host name check fails",
			instance: map[string]any{"host": "db", "ssl": map[string]any{"ca": "/ca.pem", "verify_mode": false}},
			wantErr:  "ssl verify_mode disables certificate verification, which requires check_hostname false",
		},
		{
			name:     "verify_mode false without CA requires TLS only, check_hostname needs a CA",
			instance: map[string]any{"host": "db", "ssl": map[string]any{"check_hostname": true, "verify_mode": "0"}},
			want:     connection{Host: "db", Port: 3306, DBName: "shop", SSLMode: "require"},
		},
		{
			name:     "verify_mode int is ignored",
			instance: map[string]any{"host": "db", "ssl": map[string]any{"verify_mode": 1}},
			want:     connection{Host: "db", Port: 3306, DBName: "shop", SSLMode: "require"},
		},
		{
			name:     "unknown verify_mode is ignored",
			instance: map[string]any{"host": "db", "ssl": map[string]any{"ca": "/ca.pem", "verify_mode": "CERT_NONE"}},
			want:     connection{Host: "db", Port: 3306, DBName: "shop", SSLMode: "verify-full", SSLRootCert: "/ca.pem"},
		},
		{
			name:     "capath fails",
			instance: map[string]any{"host": "db", "ssl": map[string]any{"ca": "/ca.pem", "capath": "/certs"}},
			wantErr:  `mysql host "db": capath is not supported, use ca`,
		},
		{
			name:     "cipher fails",
			instance: map[string]any{"host": "db", "ssl": map[string]any{"ca": "/ca.pem", "cipher": "ECDHE-RSA-AES256-GCM-SHA384"}},
			wantErr:  `mysql host "db": cipher is not supported: the scan cannot restrict TLS ciphers`,
		},
		{
			name:     "non-string cipher fails",
			instance: map[string]any{"host": "db", "ssl": map[string]any{"ca": "/ca.pem", "cipher": []any{"ECDHE-RSA-AES256-GCM-SHA384"}}},
			wantErr:  `mysql host "db": cipher is not supported: the scan cannot restrict TLS ciphers`,
		},
		{
			name:     "empty cipher is unset",
			instance: map[string]any{"host": "db", "ssl": map[string]any{"ca": "/ca.pem", "cipher": ""}},
			want:     connection{Host: "db", Port: 3306, DBName: "shop", SSLMode: "verify-full", SSLRootCert: "/ca.pem"},
		},
		{
			name:     "defaults_file fails",
			instance: map[string]any{"host": "db", "defaults_file": "/etc/my.cnf"},
			wantErr:  `mysql host "db": defaults_file is not supported: set connection and TLS settings in the instance`,
		},
		{
			name:     "empty defaults_file is unset",
			instance: map[string]any{"host": "db", "defaults_file": ""},
			want:     connection{Host: "db", Port: 3306, DBName: "shop", SSLMode: "disable"},
		},
		{
			name:     "socket-only instance fails",
			instance: map[string]any{"sock": "/var/run/mysqld/mysqld.sock"},
			wantErr:  "the scan connects over TCP only",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			instance, err := yaml.Marshal(tt.instance)
			require.NoError(t, err)
			c := &controller{
				ac:         getMockedAutodiscovery(t, []integration.Config{{Name: "mysql", Instances: []integration.Data{instance}}}),
				enforceSSL: tt.enforceSSL,
			}
			te := e
			te.DatabaseHostName = instanceString(tt.instance, "host")
			got, err := c.resolveConnection(te)
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestControllerSubscribesWithMySQLOnly(t *testing.T) {
	rc, _ := newTestController(t, []integration.Config{mysqlIntegration()})

	assert.Positive(t, rc.Subscribers(string(data.ProductDataSecurityDBScanTasks)), "controller should subscribe when a mysql integration is present")
}

func TestControllerSchedulesMySQLSubTasks(t *testing.T) {
	const scanTask = `{
  "task_id": "task-1",
  "scanning_rules": [{"id": "rule-1", "pattern": "x"}],
  "scan_data": [
    {"sub_task_id": "sub-pg", "query": "SELECT 1", "timeout_seconds": 30,
     "entity": {"platform": "postgres", "database_host_name": "db-host", "database": "app", "schema": "public", "table": "users"}},
    {"sub_task_id": "sub-mysql", "query": "SELECT * FROM ` + "`shop`.`users`" + `", "timeout_seconds": 30,
     "entity": {"platform": "mysql", "database_cluster_name": "localhost:3306", "database_instance_name": "localhost:3306", "database_host_name": "localhost", "database": "shop", "schema": "shop", "table": "users"}},
    {"sub_task_id": "sub-mysql-miss", "query": "SELECT 1", "timeout_seconds": 30,
     "entity": {"platform": "mysql", "database_host_name": "127.0.0.1", "database": "shop", "schema": "shop", "table": "users"}}
  ]
}`
	const want = `
min_collection_interval: 0
task_id: task-1
scanning_rules:
  - id: rule-1
    pattern: x
scan_data:
  - sub_task_id: sub-pg
    query: SELECT 1
    timeout_seconds: 30
    entity: {platform: postgres, database_cluster_name: "", database_instance_name: "", database_host_name: db-host, database: app, schema: public, table: users}
    connection: {host: db-host, port: 5678, dbname: app, username: datadog, password: secret, ssl: verify-full, ssl_root_cert: /etc/ssl/root.crt}
  - sub_task_id: sub-mysql
    query: SELECT * FROM ` + "`shop`.`users`" + `
    timeout_seconds: 30
    entity: {platform: mysql, database_cluster_name: "localhost:3306", database_instance_name: "localhost:3306", database_host_name: localhost, database: shop, schema: shop, table: users}
    connection: {host: localhost, port: 3306, dbname: shop, username: datadog, password: secret, ssl: verify-full, ssl_root_cert: /etc/mysql/ca.pem}
`
	rc, provider := newTestController(t, []integration.Config{postgresIntegration(), mysqlIntegration()})
	changes := provider.(types.StreamingConfigProvider).Stream(context.Background())
	receiveChanges(t, changes)

	statuses := map[string]state.ApplyStatus{}
	rc.Update(string(data.ProductDataSecurityDBScanTasks), map[string]state.RawConfig{"rc-1": rawScanTask("rc-1", scanTask)},
		func(path string, status state.ApplyStatus) { statuses[path] = status })

	assertConfigChangesEqual(t, integration.ConfigChanges{Schedule: []integration.Config{{
		Name:      dataSecurityCheckName,
		Instances: []integration.Data{integration.Data(want)},
	}}}, receiveChanges(t, changes))
	assert.Equal(t, map[string]state.ApplyStatus{"rc-1": {
		State: state.ApplyStateError,
		Error: `failed to build sub task "sub-mysql-miss": mysql integration with host="127.0.0.1" not found`,
	}}, statuses)
}

func TestControllerUpdate(t *testing.T) {
	// wantScheduledConfig is the datasecurity check config the provider is expected to schedule
	// for scanTaskConfig.
	wantScheduledConfig := integration.Config{
		Name:      dataSecurityCheckName,
		Instances: []integration.Data{integration.Data(wantCheckInstance)},
	}
	wantScheduledConfigTask2 := integration.Config{
		Name:      dataSecurityCheckName,
		Instances: []integration.Data{integration.Data(strings.Replace(wantCheckInstance, "task-1", "task-2", 1))},
	}
	tests := []struct {
		name          string
		remoteConfigs []map[string]state.RawConfig // successive RC updates, each keyed by path
		wantStatus    map[string]state.ApplyStatus // expected apply status per path
		wantChanges   []integration.ConfigChanges  // expected ConfigChanges, one per RC update
	}{
		{
			name:          "matching scan task schedules check",
			remoteConfigs: []map[string]state.RawConfig{{"rc-1": rawScanTask("rc-1", scanTaskConfig)}},
			wantStatus:    map[string]state.ApplyStatus{"rc-1": {State: state.ApplyStateAcknowledged}},
			wantChanges:   []integration.ConfigChanges{{Schedule: []integration.Config{wantScheduledConfig}}},
		},
		{
			name:          "scan task with unknown host returns error",
			remoteConfigs: []map[string]state.RawConfig{{"rc-1": rawScanTask("rc-1", scanTaskUnknownHostConfig)}},
			wantStatus: map[string]state.ApplyStatus{"rc-1": {
				State: state.ApplyStateError,
				Error: `failed to build sub task "sub-1": postgres integration with host="unknown-host" not found`,
			}},
			wantChanges: []integration.ConfigChanges{{}},
		},
		{
			name:          "failed sub tasks do not block the buildable ones and are named in the error",
			remoteConfigs: []map[string]state.RawConfig{{"rc-1": rawScanTask("rc-1", scanTaskPartialConfig)}},
			wantStatus: map[string]state.ApplyStatus{"rc-1": {
				State: state.ApplyStateError,
				Error: `failed to build sub task "sub-bad-host": postgres integration with host="unknown-host" not found; ` +
					`failed to build sub task "sub-bad-platform": unsupported platform "oracle"`,
			}},
			// only sub-1 is scheduled
			wantChanges: []integration.ConfigChanges{{Schedule: []integration.Config{wantScheduledConfig}}},
		},
		{
			name:          "re-delivery at the same RC path unschedules the previous check",
			remoteConfigs: []map[string]state.RawConfig{{"rc-1": rawScanTask("rc-1", scanTaskConfig)}, {"rc-1": rawScanTask("rc-1", scanTaskConfig)}},
			wantStatus:    map[string]state.ApplyStatus{"rc-1": {State: state.ApplyStateAcknowledged}},
			wantChanges: []integration.ConfigChanges{
				{Schedule: []integration.Config{wantScheduledConfig}},
				{Schedule: []integration.Config{wantScheduledConfig}, Unschedule: []integration.Config{wantScheduledConfig}},
			},
		},
		{
			name: "modified task at the same RC path unschedules the previous check",
			remoteConfigs: []map[string]state.RawConfig{
				{"rc-1": rawScanTask("rc-1", scanTaskConfig)},
				{"rc-1": rawScanTask("rc-1", strings.Replace(scanTaskConfig, "task-1", "task-2", 1))},
			},
			wantStatus: map[string]state.ApplyStatus{"rc-1": {State: state.ApplyStateAcknowledged}},
			wantChanges: []integration.ConfigChanges{
				{Schedule: []integration.Config{wantScheduledConfig}},
				{Schedule: []integration.Config{wantScheduledConfigTask2}, Unschedule: []integration.Config{wantScheduledConfig}},
			},
		},
		{
			name: "all sub tasks failing at the same RC path unschedules the previous check",
			remoteConfigs: []map[string]state.RawConfig{
				{"rc-1": rawScanTask("rc-1", scanTaskConfig)},
				{"rc-1": rawScanTask("rc-1", scanTaskUnknownHostConfig)},
			},
			wantStatus: map[string]state.ApplyStatus{"rc-1": {
				State: state.ApplyStateError,
				Error: `failed to build sub task "sub-1": postgres integration with host="unknown-host" not found`,
			}},
			wantChanges: []integration.ConfigChanges{{Schedule: []integration.Config{wantScheduledConfig}}, {Unschedule: []integration.Config{wantScheduledConfig}}},
		},
		{
			name: "undecodable payload at the same RC path unschedules the previous check",
			remoteConfigs: []map[string]state.RawConfig{
				{"rc-1": rawScanTask("rc-1", scanTaskConfig)},
				{"rc-1": rawScanTask("rc-1", "{")},
			},
			wantStatus:  map[string]state.ApplyStatus{"rc-1": {State: state.ApplyStateError, Error: "unexpected end of JSON input"}},
			wantChanges: []integration.ConfigChanges{{Schedule: []integration.Config{wantScheduledConfig}}, {Unschedule: []integration.Config{wantScheduledConfig}}},
		},
		{
			name: "deleted RC path unschedules its check",
			remoteConfigs: []map[string]state.RawConfig{
				{"rc-1": rawScanTask("rc-1", scanTaskConfig), "rc-2": rawScanTask("rc-2", scanTaskConfig)},
				{"rc-2": rawScanTask("rc-2", scanTaskConfig)},
			},
			wantStatus: map[string]state.ApplyStatus{
				"rc-1": {State: state.ApplyStateAcknowledged},
				"rc-2": {State: state.ApplyStateAcknowledged},
			},
			wantChanges: []integration.ConfigChanges{
				{Schedule: []integration.Config{wantScheduledConfig, wantScheduledConfig}},
				// rc-1 is unscheduled as deleted; rc-2 is re-delivered so it is rescheduled.
				{Schedule: []integration.Config{wantScheduledConfig}, Unschedule: []integration.Config{wantScheduledConfig, wantScheduledConfig}},
			},
		},
		{
			name:          "empty update after the last task is deleted unschedules its check",
			remoteConfigs: []map[string]state.RawConfig{{"rc-1": rawScanTask("rc-1", scanTaskConfig)}, {}},
			wantStatus:    map[string]state.ApplyStatus{"rc-1": {State: state.ApplyStateAcknowledged}},
			wantChanges: []integration.ConfigChanges{
				{Schedule: []integration.Config{wantScheduledConfig}},
				{Unschedule: []integration.Config{wantScheduledConfig}},
			},
		},
		{
			name:          "distinct RC paths in one update schedule independently",
			remoteConfigs: []map[string]state.RawConfig{{"rc-1": rawScanTask("rc-1", scanTaskConfig), "rc-2": rawScanTask("rc-2", scanTaskConfig)}},
			wantStatus: map[string]state.ApplyStatus{
				"rc-1": {State: state.ApplyStateAcknowledged},
				"rc-2": {State: state.ApplyStateAcknowledged},
			},
			wantChanges: []integration.ConfigChanges{{Schedule: []integration.Config{wantScheduledConfig, wantScheduledConfig}}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A postgres integration is present, so the controller subscribes immediately and we
			// can drive the update through the callback it registered.
			rc, provider := newTestController(t, []integration.Config{postgresIntegration()})

			// check if the controller subscribes to the correct product
			require.Positive(t, rc.Subscribers(string(data.ProductDataSecurityDBScanTasks)), "controller should subscribe when a postgres integration is present")

			streaming, ok := provider.(types.StreamingConfigProvider)
			require.True(t, ok, "controller should be a streaming config provider")
			changes := streaming.Stream(context.Background())

			// drain the initial empty snapshot pushed on creation
			receiveChanges(t, changes)

			require.Len(t, tt.wantChanges, len(tt.remoteConfigs), "each RC update needs an expected ConfigChanges")

			updateStatus := map[string]state.ApplyStatus{}
			for i, remoteConfig := range tt.remoteConfigs {
				// simulate an RC update carrying the full set of active scan tasks
				rc.Update(string(data.ProductDataSecurityDBScanTasks), remoteConfig, func(path string, status state.ApplyStatus) {
					updateStatus[path] = status
				})

				// An update that schedules or unschedules at least one config emits one
				// ConfigChanges; an error-only or unchanged update emits none.
				want := tt.wantChanges[i]
				if len(want.Schedule) == 0 && len(want.Unschedule) == 0 {
					// update sends synchronously, so anything emitted is already buffered.
					select {
					case got := <-changes:
						t.Fatalf("update %d: unexpected config changes %+v", i, got)
					default:
					}
					continue
				}
				assertConfigChangesEqual(t, want, receiveChanges(t, changes))
			}

			// Every path should reach the expected apply status.
			assert.Equal(t, tt.wantStatus, updateStatus)
		})
	}
}

// assertConfigChangesEqual asserts got matches want, comparing scheduled and unscheduled configs
// by name and instance. Instances are compared as YAML so the emitted JSON matches regardless of
// key order or formatting.
func assertConfigChangesEqual(t *testing.T, want, got integration.ConfigChanges) {
	t.Helper()
	require.Len(t, got.Schedule, len(want.Schedule))
	require.Len(t, got.Unschedule, len(want.Unschedule))
	for i := range want.Schedule {
		assertConfigEqual(t, want.Schedule[i], got.Schedule[i])
	}
	for i := range want.Unschedule {
		assertConfigEqual(t, want.Unschedule[i], got.Unschedule[i])
	}
}

// assertConfigEqual asserts two configs share the same name and YAML-equivalent instances.
func assertConfigEqual(t *testing.T, want, got integration.Config) {
	t.Helper()
	assert.Equal(t, want.Name, got.Name)
	require.Len(t, got.Instances, len(want.Instances))
	for i := range want.Instances {
		assert.Equal(t, asYAML(t, string(want.Instances[i])), asYAML(t, string(got.Instances[i])))
	}
}

// receiveChanges reads one ConfigChanges from the stream, failing the test instead of blocking
// indefinitely if nothing is emitted.
func receiveChanges(t *testing.T, changes <-chan integration.ConfigChanges) integration.ConfigChanges {
	t.Helper()
	select {
	case cfg := <-changes:
		return cfg
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for config changes")
		return integration.ConfigChanges{}
	}
}

// asYAML decodes a JSON/YAML document into a generic map so two configs can be
// compared regardless of key order or formatting.
func asYAML(t *testing.T, doc string) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(doc), &out))
	return out
}
