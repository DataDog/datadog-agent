// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build oracle

package oracle

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/godror/godror"
	"github.com/jmoiron/sqlx"
	"github.com/sijms/go-ora/v2/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	doqueryactions "github.com/DataDog/datadog-agent/comp/dataobs/queryactions/def"
	inventorychecksmock "github.com/DataDog/datadog-agent/comp/metadata/inventorychecks/mock"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/oracle/config"
)

func newDataObservabilityTestSender(t *testing.T, c *Check) *mocksender.MockSender {
	t.Helper()
	manager := mocksender.CreateDefaultDemultiplexer(t)
	require.NoError(t, c.CommonConfigure(manager, nil, nil, "file", "file"))
	sender := mocksender.NewMockSenderWithSenderManager(c.ID(), manager)
	sender.SetupAcceptAll()
	return sender
}

func TestDataObservabilityDatabaseInstanceMetadata(t *testing.T) {
	for _, tt := range []struct {
		name             string
		hostname         string
		template         string
		reportedHostname string
		excludeHostname  bool
		want             string
	}{
		{name: "production alias", hostname: "orders-production.example.com", template: "$resolved_hostname", want: "orders-production.example.com"},
		{name: "same alias for testing", hostname: "orders-testing.example.com", template: "$resolved_hostname", want: "orders-testing.example.com"},
		{name: "custom identifier", hostname: "db-host", template: "$cdb_name-$resolved_hostname", reportedHostname: "Reported-Host", want: "orcl-Reported-Host"},
		{name: "excluded hostname", hostname: "db-host", template: "$resolved_hostname", excludeHostname: true, want: "db-host"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			invChecks := inventorychecksmock.NewMock().Comp
			check.InitializeInventoryChecksContext(invChecks)
			t.Cleanup(check.ReleaseContext)

			c, _ := newDataObservabilityWorkerCheck(t)
			c.config.TnsAlias = "MY_DATABASE"
			c.config.DatabaseIdentifier.Template = tt.template
			c.config.ReportedHostname = tt.reportedHostname
			c.config.ExcludeHostname = tt.excludeHostname
			db, dbMock, err := sqlmock.New()
			require.NoError(t, err)
			c.db = sqlx.NewDb(db, "sqlmock")
			t.Cleanup(func() {
				dbMock.ExpectClose()
				assert.NoError(t, db.Close())
				assert.NoError(t, dbMock.ExpectationsWereMet())
			})
			dbMock.ExpectQuery(`SELECT /\* DD \*/ host_name, instance_name, version version_full FROM v\$instance`).
				WillReturnRows(sqlmock.NewRows([]string{"HOST_NAME", "INSTANCE_NAME", "VERSION_FULL"}).AddRow(tt.hostname, "orcl", "12.1.0.2"))
			dbMock.ExpectQuery(`SELECT /\* DD \*/ lower\(name\) name, cdb FROM v\$database`).
				WillReturnRows(sqlmock.NewRows([]string{"NAME", "CDB"}).AddRow("orcl", "YES"))
			dbMock.ExpectQuery(`select decode\(sys_context\('USERENV','CON_ID'\),1,'CDB','PDB'\) TYPE from DUAL`).
				WillReturnRows(sqlmock.NewRows([]string{"TYPE"}).AddRow("CDB"))

			require.NoError(t, c.init())

			metadata := invChecks.GetInstanceMetadata(string(c.ID()))
			require.NotNil(t, metadata)
			assert.Equal(t, tt.want, metadata["database_instance"])
			assert.Equal(t, c.dbInstanceIdentifier, metadata["database_instance"])
		})
	}
}

func TestDataObservabilityEventPayload(t *testing.T) {
	query := dataObservabilityTestQuery("orcl.SALES", `SELECT * FROM "APP"."ORDERS"`)
	query.MonitorID = 123
	query.Entity = &config.DataObservabilityEntity{Platform: "oracle", Account: "account", Database: "orcl.SALES", Schema: "APP", Table: "ORDERS"}
	metricID, entityID := int64(0), ""
	query.CustomSQLSelectFields = &config.DataObservabilityCustomSQLSelectFields{MetricConfigID: &metricID, EntityID: &entityID}
	c, dbMock := newDataObservabilityExecutionCheck(t, query)
	c.connectedToPdb = true
	c.dbHostname, c.config.Port = "db-host", 1521
	c.config.DataObservability.ConfigID = "remote-id"
	c.tags = []string{"env:test", "dd.internal.resource:test", "dd.internal.other"}
	sender := newDataObservabilityTestSender(t, c)
	var err error
	c.dataObservabilityEmitter, _, err = c.newDataObservabilityEmitter()
	require.NoError(t, err)
	c.tags[0] = "changed"
	c.dbHostname, c.config.Port, c.config.DataObservability.ConfigID = "changed", 999, "changed"
	expectDataObservabilityConnection(dbMock, "SALES")
	rows := sqlmock.NewRowsWithColumnDefinition(
		sqlmock.NewColumn("N").OfType("NUMBER", ""),
		sqlmock.NewColumn("TEXT").OfType("CLOB", ""),
		sqlmock.NewColumn("BYTES").OfType("BLOB", []byte{}),
		sqlmock.NewColumn("NULL").OfType("VARCHAR2", ""),
		sqlmock.NewColumn("DATE").OfType("DATE", time.Time{}),
	).AddRow("42.25", "value", []byte("café"), nil, time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("server", 3600)))
	dbMock.ExpectQuery(regexp.QuoteMeta(query.Query)).WillReturnRows(rows).RowsWillBeClosed()
	require.NoError(t, c.collectDataObservability(context.Background()))
	var payload []byte
	for _, call := range sender.Calls {
		if call.Method == "EventPlatformEvent" {
			assert.Equal(t, "do-query-results", call.Arguments.String(1))
			payload = call.Arguments.Get(0).([]byte)
		} else if call.Method == "Count" || call.Method == "Gauge" {
			for _, tag := range call.Arguments.Get(3).([]string) {
				assert.NotContains(t, tag, "dd.internal")
				assert.NotEqual(t, "changed", tag)
			}
		}
	}
	require.NotEmpty(t, payload)
	assert.JSONEq(t, `{
		"timestamp":1767268800000,"config_id":"remote-id","db_type":"oracle","db_host":"db-host","db_port":1521,
		"db_name":"orcl.SALES","monitor_id":123,"query":"SELECT * FROM \"APP\".\"ORDERS\"",
		"entity":{"platform":"oracle","account":"account","database":"orcl.SALES","schema":"APP","table":"ORDERS"},
		"custom_sql_select_fields":{"metric_config_id":0,"entity_id":""},
		"status":"success","columns":["N","TEXT","BYTES","NULL","DATE"],
		"rows":[[42.25,"value","café",null,"2026-01-02T03:04:05"]],"row_count":1,"duration_s":0,"error":null
	}`, string(payload))
	sender.AssertMetric(t, "Count", "dd.oracle.data_observability.query_executions", 1, "db-host", []string{"env:test", "config_id:remote-id", "db_type:oracle", "monitor_id:123", "status:success"})
	sender.AssertNotCalled(t, "Commit")
}

func TestDataObservabilityRemotePlanChanges(t *testing.T) {
	c, _ := newDataObservabilityWorkerCheck(t)
	sender := newDataObservabilityTestSender(t, c)
	emit, _, err := c.newDataObservabilityEmitter()
	require.NoError(t, err)
	now := c.clock.Now()
	c.dataObservabilityQueries = newDataObservabilityScheduledQueries([]config.DataObservabilityQuery{{MonitorID: 9, IntervalSeconds: 60}})
	firstCtx, cancelFirst := context.WithCancel(t.Context())
	defer cancelFirst()
	secondCtx, cancelSecond := context.WithCancel(t.Context())
	defer cancelSecond()
	plans := []doqueryactions.OracleQueryPlan{{
		Context:     firstCtx,
		ConfigID:    "remote-a",
		QueriesYAML: "- monitor_id: 1\n  interval_seconds: 60\n  query_timeout: 120000\n",
	}}
	clearLookup := doqueryactions.SetOracleQueryPlanLookup(func(uint64, [32]byte) []doqueryactions.OracleQueryPlan {
		return plans
	})
	t.Cleanup(clearLookup)

	first := c.dataObservabilityDueQueries(c.dataObservabilityQueryPlans(), now)
	require.Len(t, first, 1)
	assert.EqualValues(t, 1, first[0].scheduledQuery.query.MonitorID)
	assert.Equal(t, 2*time.Minute, c.dataObservabilitySocketQueryTimeout())
	first[0].complete(now)
	emit(first[0], dataObservabilityQueryResult{Status: "success"})
	sender.AssertMetric(t, "Count", "dd.oracle.data_observability.query_executions", 1, "",
		[]string{"config_id:remote-a", "db_type:oracle", "monitor_id:1", "status:success"})

	plans = append(plans, doqueryactions.OracleQueryPlan{
		Context:     secondCtx,
		ConfigID:    "remote-b",
		QueriesYAML: "- monitor_id: 2\n  interval_seconds: 60\n",
	})
	second := c.dataObservabilityDueQueries(c.dataObservabilityQueryPlans(), now.Add(time.Second))
	require.Len(t, second, 1)
	assert.EqualValues(t, 2, second[0].scheduledQuery.query.MonitorID)
	assert.True(t, c.dataObservabilityQueryCurrent(first[0].scheduledQuery))

	cancelFirst()
	cancelSecond()
	plans = nil
	assert.False(t, c.dataObservabilityQueryCurrent(first[0].scheduledQuery))
	fallback := c.dataObservabilityDueQueries(c.dataObservabilityQueryPlans(), now.Add(2*time.Second))
	require.Len(t, fallback, 1)
	assert.EqualValues(t, 9, fallback[0].scheduledQuery.query.MonitorID)
}

func TestDataObservabilityRemotePlanRemovalCancelsInFlightQuery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, mock := newDataObservabilityExecutionCheck(t)
		c.connectedToPdb = true
		planCtx, cancelPlan := context.WithCancel(t.Context())
		defer cancelPlan()
		clearLookup := doqueryactions.SetOracleQueryPlanLookup(func(uint64, [32]byte) []doqueryactions.OracleQueryPlan {
			return []doqueryactions.OracleQueryPlan{{
				Context:     planCtx,
				ConfigID:    "remote",
				QueriesYAML: "- dbname: orcl.SALES\n  query: SELECT 1 FROM dual\n  interval_seconds: 60\n  query_timeout: 1000\n",
			}}
		})
		t.Cleanup(clearLookup)
		expectDataObservabilityConnection(mock, "SALES")
		mock.ExpectQuery("SELECT 1 FROM dual").WillDelayFor(time.Minute).WillReturnRows(sqlmock.NewRows([]string{"N"}).AddRow(1))
		mock.ExpectClose()
		emitted := false
		c.dataObservabilityEmitter = func(dataObservabilityDueQuery, dataObservabilityQueryResult) { emitted = true }
		done := make(chan error, 1)
		go func() { done <- c.collectDataObservability(t.Context()) }()
		synctest.Wait()
		cancelPlan()
		require.NoError(t, <-done)
		assert.False(t, emitted)
		assert.Nil(t, c.dataObservabilityConn)
	})
}

func TestDataObservabilityEventOptionalMetadataAndQueryError(t *testing.T) {
	for _, tt := range []struct {
		name   string
		entity *config.DataObservabilityEntity
		fields *config.DataObservabilityCustomSQLSelectFields
		want   string
	}{
		{"absent", nil, nil, `{"entity":{},"custom_sql_select_fields":null}`},
		{"empty", &config.DataObservabilityEntity{}, &config.DataObservabilityCustomSQLSelectFields{}, `{"entity":{"platform":"","account":"","database":"","schema":"","table":""},"custom_sql_select_fields":{}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := newDataObservabilityWorkerCheck(t)
			sender := newDataObservabilityTestSender(t, c)
			emit, _, err := c.newDataObservabilityEmitter()
			require.NoError(t, err)
			message := "ORA-00942: table or view does not exist"
			due := dataObservabilityDueQuery{scheduledQuery: &dataObservabilityScheduledQuery{query: config.DataObservabilityQuery{Entity: tt.entity, CustomSQLSelectFields: tt.fields}}}
			emit(due, dataObservabilityQueryResult{Status: "error", Columns: []string{}, Rows: [][]any{}, Error: &message})
			for _, call := range sender.Calls {
				if call.Method != "EventPlatformEvent" {
					continue
				}
				var payload map[string]any
				require.NoError(t, json.Unmarshal(call.Arguments.Get(0).([]byte), &payload))
				assert.Equal(t, "", payload["config_id"])
				assert.Equal(t, "error", payload["status"])
				assert.Equal(t, message, payload["error"])
				assert.Equal(t, []any{}, payload["columns"])
				assert.Equal(t, []any{}, payload["rows"])
				assert.Equal(t, float64(0), payload["row_count"])
				metadata, err := json.Marshal(map[string]any{"entity": payload["entity"], "custom_sql_select_fields": payload["custom_sql_select_fields"]})
				require.NoError(t, err)
				assert.JSONEq(t, tt.want, string(metadata))
			}
			sender.AssertNumberOfCalls(t, "EventPlatformEvent", 1)
			sender.AssertMetric(t, "Count", "dd.oracle.data_observability.query_executions", 1, "", []string{"status:error"})
			sender.AssertMetricNotTaggedWith(t, "Count", "dd.oracle.data_observability.query_executions", []string{"config_id:"})
		})
	}
}

func TestNormalizeDataObservabilityValues(t *testing.T) {
	timestamp := time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.FixedZone("offset", -5*3600))
	for _, tt := range []struct {
		name, databaseType string
		value, want        any
	}{
		{"null", "NUMBER", nil, nil},
		{"integer", "NUMBER", int64(42), int64(42)},
		{"large integer godror", "NUMBER", godror.Number("9007199254740993"), json.RawMessage("9007199254740993")},
		{"precise decimal go-ora", "NUMBER", "0.12345678901234567890123456789", json.RawMessage("0.12345678901234567890123456789")},
		{"fraction without leading zero", "NUMBER", ".12345678901234567890123456789", json.RawMessage("0.12345678901234567890123456789")},
		{"negative fraction without leading zero", "NUMBER", godror.Number("-.12345678901234567890123456789"), json.RawMessage("-0.12345678901234567890123456789")},
		{"positive fraction without leading zero", "NUMBER", "+.12345678901234567890123456789", json.RawMessage("0.12345678901234567890123456789")},
		{"empty number text", "NUMBER", "", nil},
		{"empty number godror", "NUMBER", godror.Number(""), nil},
		{"nan number text", "NUMBER", "NaN", nil},
		{"infinity number text", "NUMBER", "+Inf", nil},
		{"negative infinity number text", "NUMBER", godror.Number("-Inf"), nil},
		{"numeric text", "VARCHAR2", "42.25", "42.25"},
		{"null varchar godror", "VARCHAR2", "", nil},
		{"null nvarchar godror", "NVARCHAR2", "", nil},
		{"null char godror", "CHAR", "", nil},
		{"null nchar godror", "NCHAR", "", nil},
		{"null long godror", "LONG", "", nil},
		{"null varchar go-ora", "NCHAR", nil, nil},
		{"whitespace", "CHAR", " ", " "},
		{"empty clob", "CLOB", "", ""},
		{"empty nclob", "NCLOB", "", ""},
		{"bytes", "RAW", []byte("café"), "café"},
		{"empty bytes", "RAW", []byte{}, ""},
		{"boolean", "BOOLEAN", true, true},
		{"nan", "BINARY_DOUBLE", math.NaN(), nil},
		{"infinity", "BINARY_DOUBLE", math.Inf(1), nil},
		{"negative infinity", "BINARY_FLOAT", float32(math.Inf(-1)), nil},
		{"date", "DATE", timestamp.Truncate(time.Second), "2026-01-02T03:04:05"},
		{"timestamp", "TIMESTAMP", timestamp, "2026-01-02T03:04:05.123456"},
		{"timestamp go-ora", "TimeStampDTY", timestamp, "2026-01-02T03:04:05.123456"},
		{"timezone godror", "TIMESTAMP WITH TIME ZONE", timestamp, "2026-01-02T03:04:05.123456-05:00"},
		{"timezone go-ora", "TimeStampTZ", timestamp, "2026-01-02T03:04:05.123456-05:00"},
		{"timezone go-ora dty", "TimeStampTZ_DTY", timestamp, "2026-01-02T03:04:05.123456-05:00"},
		{"local timezone godror", "TIMESTAMP WITH LOCAL TIME ZONE", timestamp, "2026-01-02T03:04:05.123456-05:00"},
		{"local timezone go-ora", "TimeStampeLTZ", timestamp, "2026-01-02T03:04:05.123456-05:00"},
		{"local timezone go-ora dty", "TimeStampLTZ_DTY", timestamp, "2026-01-02T03:04:05.123456-05:00"},
		{"utc offset", "TIMESTAMP WITH TIME ZONE", timestamp.UTC(), "2026-01-02T08:04:05.123456+00:00"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, size, err := normalizeAndSizeDataObservabilityValue(tt.value, tt.databaseType)
			require.NoError(t, err)
			encoded, err := json.Marshal(got)
			require.NoError(t, err)
			if wantJSON, ok := tt.want.(json.RawMessage); ok {
				assert.Equal(t, string(wantJSON), string(encoded))
			} else {
				assert.Equal(t, tt.want, got)
			}
			assert.Len(t, encoded, size)
		})
	}
	for _, value := range []any{
		[]byte{0xff}, godror.Number("invalid"), godror.Number("."), godror.Number("-.e1"), godror.Number("+."),
		time.Second, struct{ Value string }{"object"},
	} {
		_, _, err := normalizeAndSizeDataObservabilityValue(value, "")
		require.Error(t, err)
	}
}

func TestDataObservabilityJSONStringSize(t *testing.T) {
	for _, value := range []string{"", "text", "\"\\\b\f\n\r\t\x00\x1f<>&", "café 日本語 \u2028\u2029\ufffd", "\xff\xf0\x9f"} {
		encoded, err := json.Marshal(value)
		require.NoError(t, err)
		assert.Equal(t, len(encoded), dataObservabilityJSONStringSize(value), "%q", value)
	}
}

type borrowedTestLob struct {
	io.Reader
	size    int64
	sizeErr error
	closed  bool
}

func (lob *borrowedTestLob) Size() (int64, error) { return lob.size, lob.sizeErr }

func (lob *borrowedTestLob) Close() error {
	lob.closed = true
	return nil
}

func TestDataObservabilityLobFetching(t *testing.T) {
	readErr := errors.New("LOB fetch failed")
	sizeErr := errors.New("LOB size unavailable")
	for _, tt := range []struct {
		name    string
		isClob  bool
		size    int64
		sizeErr error
		reader  io.Reader
		want    any
		wantErr error
	}{
		{"clob", true, 4, godror.ErrCLOB, strings.NewReader("café"), "café", nil},
		{"nclob", true, 3, godror.ErrCLOB, strings.NewReader("日本語"), "日本語", nil},
		{"empty clob", true, 0, godror.ErrCLOB, iotest.ErrReader(readErr), "", nil},
		{"blob", false, 1, nil, strings.NewReader("\xff"), []byte{0xff}, nil},
		{"empty blob", false, 0, nil, iotest.ErrReader(readErr), []byte{}, nil},
		{"read failure", true, 3, godror.ErrCLOB, iotest.ErrReader(readErr), nil, readErr},
		{"size failure", true, 0, sizeErr, iotest.ErrReader(readErr), nil, sizeErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reader := &borrowedTestLob{Reader: tt.reader, size: tt.size, sizeErr: tt.sizeErr}
			got, err := readDataObservabilityLob(context.Background(), &godror.Lob{Reader: reader, IsClob: tt.isClob}, 10)
			require.ErrorIs(t, err, tt.wantErr)
			assert.Equal(t, tt.want, got)
			assert.False(t, reader.closed)
		})
	}
}

func TestDataObservabilityLobSizeLimit(t *testing.T) {
	reader := strings.NewReader("日本語 remainder")
	lob := &godror.Lob{
		Reader: &borrowedTestLob{Reader: reader, size: 13, sizeErr: godror.ErrCLOB},
		IsClob: true,
	}
	_, err := readDataObservabilityLob(context.Background(), lob, 13)
	require.ErrorIs(t, err, errDataObservabilityResultTooLarge)
	assert.Equal(t, reader.Size()-14, int64(reader.Len()))

	reader = strings.NewReader("oversized")
	lob = &godror.Lob{Reader: &borrowedTestLob{Reader: reader, size: reader.Size()}}
	_, err = readDataObservabilityLob(context.Background(), lob, 2)
	require.ErrorIs(t, err, errDataObservabilityResultTooLarge)
	assert.EqualValues(t, reader.Size(), reader.Len())
}

func TestDataObservabilityLobCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		reader, writer := io.Pipe()
		defer reader.Close()
		defer writer.Close()
		done := make(chan error, 1)
		go func() {
			stop := watchDataObservabilityFetch(ctx, func() error {
				return writer.CloseWithError(ctx.Err())
			})
			lob := &godror.Lob{Reader: &borrowedTestLob{Reader: reader, size: 1}}
			_, err := readDataObservabilityLob(ctx, lob, 10)
			stop()
			done <- err
		}()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	})
}

func TestDataObservabilityEmissionFailureCompletesAndContinues(t *testing.T) {
	queries := []config.DataObservabilityQuery{
		dataObservabilityTestQuery("orcl.SALES", "SELECT BAD_BYTES FROM T"),
		dataObservabilityTestQuery("orcl.SALES", "SELECT 1 FROM dual"),
	}
	queries[0].MonitorID, queries[1].MonitorID = 1, 2
	c, dbMock := newDataObservabilityExecutionCheck(t, queries...)
	c.connectedToPdb = true
	clk := c.clock.(*dataObservabilityWorkerTestClock)
	start := clk.Now()
	for _, entry := range c.dataObservabilityQueries {
		entry.lastExecution = start.Add(-90 * time.Second)
	}
	sender := newDataObservabilityTestSender(t, c)
	emit, _, err := c.newDataObservabilityEmitter()
	require.NoError(t, err)
	c.dataObservabilityEmitter = func(due dataObservabilityDueQuery, result dataObservabilityQueryResult) {
		assert.Equal(t, clk.Now(), due.scheduledQuery.lastExecution)
		if due.scheduledQuery.query.MonitorID == queries[0].MonitorID {
			assert.Empty(t, result.Rows)
			assert.Zero(t, result.RowCount)
		}
		clk.Add(2 * time.Second)
		emit(due, result)
	}
	expectDataObservabilityConnection(dbMock, "SALES")
	dbMock.ExpectQuery(queries[0].Query).WillReturnRows(sqlmock.NewRows([]string{"BAD_BYTES"}).AddRow([]byte("valid")).AddRow([]byte{0xff}).AddRow(nil).
		RowError(2, errors.New("fetched after an encoding failure"))).RowsWillBeClosed()
	dbMock.ExpectQuery(queries[1].Query).WillReturnRows(sqlmock.NewRows([]string{"N"}).AddRow(1))
	require.NoError(t, c.collectDataObservability(context.Background()))
	require.NoError(t, c.collectDataObservability(context.Background()))
	sender.AssertNumberOfCalls(t, "EventPlatformEvent", 1)
	sender.AssertMetric(t, "Count", "dd.oracle.data_observability.emit_failures", 1, "", []string{"monitor_id:1", "exc_class:UnsupportedValueError"})
	sender.AssertMetric(t, "Count", "dd.oracle.data_observability.query_executions", 1, "", []string{"monitor_id:1", "status:success"})
	sender.AssertMetric(t, "Gauge", "dd.oracle.data_observability.query_fire_lateness_seconds", 30, "", []string{"monitor_id:1", "mode:interval"})
	sender.AssertMetric(t, "Gauge", "dd.oracle.data_observability.query_fire_lateness_seconds", 32, "", []string{"monitor_id:2", "mode:interval"})
	sender.AssertMetric(t, "Gauge", "dd.oracle.data_observability.query_execution_time", 0, "", []string{"monitor_id:2"})
	assert.Equal(t, start, c.dataObservabilityQueries[0].lastExecution)
	assert.Equal(t, start.Add(2*time.Second), c.dataObservabilityQueries[1].lastExecution)
}

func TestDataObservabilityCronLateness(t *testing.T) {
	for _, delay := range []time.Duration{-time.Second, 25 * time.Second} {
		t.Run(delay.String(), func(t *testing.T) {
			c, _ := newDataObservabilityWorkerCheck(t)
			sender := newDataObservabilityTestSender(t, c)
			emit, _, err := c.newDataObservabilityEmitter()
			require.NoError(t, err)
			queries := newDataObservabilityScheduledQueries([]config.DataObservabilityQuery{{Schedule: "* * * * *"}})
			due := dataObservabilityDueQuery{scheduledQuery: queries[0], scheduledTime: c.clock.Now().Add(-delay)}
			emit(due, dataObservabilityQueryResult{Status: "success", startedAt: c.clock.Now(), Duration: 5})
			sender.AssertMetric(t, "Gauge", "dd.oracle.data_observability.query_fire_lateness_seconds", max(0, delay.Seconds()), "", []string{"mode:cron"})
			sender.AssertMetric(t, "Gauge", "dd.oracle.data_observability.query_execution_time", 5, "", []string{"monitor_id:0"})
		})
	}
}

func newDataObservabilityExecutionCheck(t *testing.T, queries ...config.DataObservabilityQuery) (*Check, sqlmock.Sqlmock) {
	t.Helper()
	c, _ := newDataObservabilityWorkerCheck(t)
	db, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
	require.NoError(t, err)
	c.dataObservabilityDB = sqlx.NewDb(db, "sqlmock")
	c.dataObservabilityDB.SetMaxOpenConns(1)
	c.cdbName = "orcl"
	c.multitenant = true
	c.config.DataObservability.Queries = queries
	c.dataObservabilityQueries = newDataObservabilityScheduledQueries(queries)
	t.Cleanup(func() {
		if c.dataObservabilityDB != nil {
			mock.ExpectClose()
		}
		c.Cancel()
		c.closeDataObservabilityConnection()
		assert.NoError(t, mock.ExpectationsWereMet())
	})
	return c, mock
}

func dataObservabilityTestQuery(dbname, query string) config.DataObservabilityQuery {
	return config.DataObservabilityQuery{
		DBName: dbname, Query: query, IntervalSeconds: 60, QueryTimeout: 1000,
		Entity: &config.DataObservabilityEntity{Schema: "METADATA_ONLY"},
	}
}

type dataObservabilityTestOracleError int

func (e dataObservabilityTestOracleError) Code() int { return int(e) }

func (e dataObservabilityTestOracleError) Error() string {
	return fmt.Sprintf("ORA-%05d", e.Code())
}

type dataObservabilityTestOCIError struct {
	dataObservabilityTestOracleError
	message string
}

func (e dataObservabilityTestOCIError) Message() string { return e.message }

func (e dataObservabilityTestOCIError) Error() string {
	return e.dataObservabilityTestOracleError.Error() + ": " + e.message
}

func expectDataObservabilityConnection(mock sqlmock.Sqlmock, container string) {
	mock.ExpectPing()
	mock.ExpectQuery(regexp.QuoteMeta(dataObservabilityCurrentContainerQuery)).
		WillReturnRows(sqlmock.NewRows([]string{"CON_NAME"}).AddRow(container)).RowsWillBeClosed()
}

func expectDataObservabilityContainers(mock sqlmock.Sqlmock, containers ...string) {
	rows := sqlmock.NewRows([]string{"NAME"})
	for _, container := range containers {
		rows.AddRow(container)
	}
	mock.ExpectQuery(regexp.QuoteMeta(dataObservabilityContainersQuery)).WillReturnRows(rows).RowsWillBeClosed()
}

func TestDataObservabilityRoutesCatalogIdentities(t *testing.T) {
	queries := []config.DataObservabilityQuery{
		dataObservabilityTestQuery(`orcl.SALES.West"1`, `SELECT COUNT(*) FROM "APP"."ORDERS"`),
		dataObservabilityTestQuery("orcl.CDB$ROOT", "SELECT 1 FROM dual"),
		dataObservabilityTestQuery(`orcl.SALES.West"1`, "SELECT 2 FROM dual"),
	}
	c, mock := newDataObservabilityExecutionCheck(t, queries...)
	expectDataObservabilityConnection(mock, "CDB$ROOT")
	expectDataObservabilityContainers(mock, "CDB$ROOT", `SALES.West"1`)
	mock.ExpectQuery(regexp.QuoteMeta(queries[1].Query)).WillReturnRows(sqlmock.NewRows([]string{"N"}).AddRow(1)).RowsWillBeClosed()
	mock.ExpectExec(regexp.QuoteMeta(`ALTER SESSION SET CONTAINER = "SALES.West""1"`)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta(queries[0].Query)).WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(42)).RowsWillBeClosed()
	mock.ExpectQuery(regexp.QuoteMeta(queries[2].Query)).WillReturnRows(sqlmock.NewRows([]string{"N"}).AddRow(2)).RowsWillBeClosed()
	var results []dataObservabilityQueryResult
	c.dataObservabilityEmitter = func(due dataObservabilityDueQuery, result dataObservabilityQueryResult) {
		assert.False(t, due.scheduledQuery.lastExecution.IsZero())
		results = append(results, result)
	}
	require.NoError(t, c.collectDataObservability(context.Background()))
	require.Len(t, results, 3)
	assert.Equal(t, [][]any{{int64(42)}}, results[1].Rows)
	assert.Equal(t, "success", results[1].Status)
	assert.Equal(t, 1, results[1].RowCount)
	assert.Nil(t, results[1].Error)
	assert.Equal(t, [][]any{{int64(2)}}, results[2].Rows)
	require.NoError(t, c.collectDataObservability(context.Background()), "no due queries must not touch the connection")

	c.clock.(*dataObservabilityWorkerTestClock).Add(time.Minute)
	mock.ExpectPing()
	mock.ExpectExec(regexp.QuoteMeta(`ALTER SESSION SET CONTAINER = "CDB$ROOT"`)).WillReturnResult(sqlmock.NewResult(0, 0))
	expectDataObservabilityContainers(mock, "CDB$ROOT")
	mock.ExpectQuery(regexp.QuoteMeta(queries[1].Query)).WillReturnRows(sqlmock.NewRows([]string{"N"}).AddRow(1)).RowsWillBeClosed()
	require.NoError(t, c.collectDataObservability(context.Background()))
	require.Len(t, results, 6)
	assert.Equal(t, "success", results[3].Status)
	for _, result := range results[4:] {
		require.NotNil(t, result.Error)
		assert.Contains(t, *result.Error, "not reachable")
	}
}

func TestDataObservabilityFailedContainerSwitchInvalidatesActiveContainer(t *testing.T) {
	sales := dataObservabilityTestQuery("orcl.SALES", "SELECT 1 FROM dual")
	root := dataObservabilityTestQuery("orcl.CDB$ROOT", "SELECT 2 FROM dual")
	c, mock := newDataObservabilityExecutionCheck(t, sales, root)
	expectDataObservabilityConnection(mock, "CDB$ROOT")
	require.NoError(t, c.connectDataObservability(context.Background()))

	failure := dataObservabilityTestOracleError(1031)
	mock.ExpectExec(regexp.QuoteMeta(`ALTER SESSION SET CONTAINER = "SALES"`)).WillReturnError(failure)
	_, err := c.executeDataObservabilityQuery(context.Background(), sales, "SALES")
	require.ErrorIs(t, err, failure)

	mock.ExpectExec(regexp.QuoteMeta(`ALTER SESSION SET CONTAINER = "CDB$ROOT"`)).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta(root.Query)).WillReturnRows(sqlmock.NewRows([]string{"N"}).AddRow(2)).RowsWillBeClosed()
	result, err := c.executeDataObservabilityQuery(context.Background(), root, "CDB$ROOT")
	require.NoError(t, err)
	assert.Equal(t, "success", result.Status)
}

func TestDataObservabilityDirectPDBRejectsOtherTargets(t *testing.T) {
	queries := []config.DataObservabilityQuery{
		dataObservabilityTestQuery("OTHER", "SELECT 0 FROM dual"),
		dataObservabilityTestQuery("orcl.OTHER", "SELECT 2 FROM dual"),
		dataObservabilityTestQuery("orcl.SALES", "SELECT 1 FROM dual"),
		dataObservabilityTestQuery("wrong.SALES", "SELECT 3 FROM dual"),
	}
	c, mock := newDataObservabilityExecutionCheck(t, queries...)
	c.connectedToPdb = true
	expectDataObservabilityConnection(mock, "SALES")
	mock.ExpectQuery(regexp.QuoteMeta(queries[2].Query)).WillReturnRows(sqlmock.NewRows([]string{"N"}).AddRow(1)).RowsWillBeClosed()
	results := make(map[string]dataObservabilityQueryResult)
	c.dataObservabilityEmitter = func(due dataObservabilityDueQuery, result dataObservabilityQueryResult) {
		results[due.scheduledQuery.query.DBName] = result
	}
	require.NoError(t, c.collectDataObservability(context.Background()))
	assert.Equal(t, "success", results["orcl.SALES"].Status)
	for _, dbname := range []string{"OTHER", "orcl.OTHER", "wrong.SALES"} {
		result := results[dbname]
		require.NotNil(t, result.Error)
		assert.Contains(t, *result.Error, "not reachable")
		assert.Empty(t, result.Rows)
	}
}

func TestDataObservabilitySelectStatements(t *testing.T) {
	for _, tt := range []struct {
		query string
		valid bool
	}{
		{"-- monitor\n(/* summary */ SeLeCt /*+ NO_MERGE */ q'[a;b]' FROM dual)", true},
		{`SELECT"DUMMY" FROM dual`, true},
		{"SELECT dummy/* author's note */ FROM dual", true},
		{"WITH a(n) AS (SELECT 1 FROM dual), b AS (SELECT n FROM a) SELECT n FROM b", true},
		{"WITH merge AS (SELECT 1 n FROM dual) SELECT n FROM merge", true},
		{"WITH functioné AS (SELECT 1 n FROM dual) SELECT n FROM functioné", true},
		{`WITH"sample" AS (SELECT 1 n FROM dual) SELECT n FROM "sample"`, true},
		{"/* monitor */ ALTER SESSION SET NLS_DATE_FORMAT = 'YYYY-MM-DD'", false},
		{"UPDATE t SET n = 1", false},
		{"WITH /* monitor */ FUNCTION f RETURN NUMBER IS BEGIN RETURN 1; END; SELECT f FROM dual", false},
		{"WITH PROCEDURE", false},
		{"/* SELECT */", false},
	} {
		t.Run(tt.query, func(t *testing.T) {
			query := dataObservabilityTestQuery("orcl.SALES", tt.query)
			c, mock := newDataObservabilityExecutionCheck(t, query)
			c.connectedToPdb = true
			expectDataObservabilityConnection(mock, "SALES")
			require.NoError(t, c.connectDataObservability(context.Background()))
			if tt.valid {
				mock.ExpectQuery(regexp.QuoteMeta(query.Query)).WillReturnRows(sqlmock.NewRows([]string{"N"})).RowsWillBeClosed()
			}
			result, err := c.executeDataObservabilityQuery(context.Background(), query, "SALES")
			if tt.valid {
				require.NoError(t, err)
				assert.Equal(t, "success", result.Status)
			} else {
				require.EqualError(t, err, "only SELECT statements are supported")
				assert.Equal(t, "error", result.Status)
			}
		})
	}
}

func TestDataObservabilityQueryResults(t *testing.T) {
	for _, tt := range []struct {
		name    string
		rows    *sqlmock.Rows
		failure error
		wantErr string
		wantLen int
	}{
		{"empty", sqlmock.NewRows([]string{"N"}), nil, "", 0},
		{"values", sqlmock.NewRows([]string{"N", "TEXT", "BYTES", "NULL", "DATE"}).AddRow(42, "value", []byte{1, 2}, nil, time.Unix(0, 0).UTC()), nil, "", 1},
		{"no result set", sqlmock.NewRows(nil), nil, "only SELECT statements are supported", 0},
		{"object column", sqlmock.NewRowsWithColumnDefinition(
			sqlmock.NewColumn("N").OfType("NUMBER", 0),
			sqlmock.NewColumn("O").OfType("OBJECT", nil),
		).AddRow(1, nil).RowError(0, errors.New("unexpected fetch")), nil, `unsupported Oracle result column "O" of type OBJECT`, 0},
		{"empty cursor column", sqlmock.NewRowsWithColumnDefinition(
			sqlmock.NewColumn("C").OfType("SYS_REFCURSOR", nil),
		), nil, `unsupported Oracle result column "C" of type SYS_REFCURSOR`, 0},
		{"go-ora cursor column", sqlmock.NewRowsWithColumnDefinition(
			sqlmock.NewColumn("C").OfType("REFCURSOR", nil),
		).AddRow(nil).RowError(0, errors.New("unexpected fetch")), nil, `unsupported Oracle result column "C" of type REFCURSOR`, 0},
		{"query error", nil, errors.New("ORA-00942: table or view does not exist"), "ORA-00942", 0},
		{"partial fetch error", sqlmock.NewRows([]string{"N"}).AddRow(1).AddRow(2).RowError(1, errors.New("fetch failed")), nil, "fetch failed", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			query := dataObservabilityTestQuery("orcl.SALES", "SELECT * FROM T")
			c, mock := newDataObservabilityExecutionCheck(t, query)
			c.connectedToPdb = true
			expectDataObservabilityConnection(mock, "SALES")
			require.NoError(t, c.connectDataObservability(context.Background()))
			expect := mock.ExpectQuery(regexp.QuoteMeta(query.Query))
			if tt.failure != nil {
				expect.WillReturnError(tt.failure)
			} else {
				expect.WillReturnRows(tt.rows).RowsWillBeClosed()
			}
			result, err := c.executeDataObservabilityQuery(context.Background(), query, "SALES")
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Equal(t, "error", result.Status)
				require.NotNil(t, result.Error)
				assert.Contains(t, *result.Error, tt.wantErr)
				assert.Empty(t, result.Columns)
			} else {
				require.NoError(t, err)
				assert.Equal(t, "success", result.Status)
				assert.Nil(t, result.Error)
			}
			require.Len(t, result.Rows, tt.wantLen)
			assert.Equal(t, tt.wantLen, result.RowCount)
			assert.NotNil(t, result.Rows)
			if tt.name == "values" {
				assert.Equal(t, []any{int64(42), "value", "\x01\x02", nil, "1970-01-01T00:00:00"}, result.Rows[0])
			}
		})
	}
}

func TestDataObservabilityResultRowLimit(t *testing.T) {
	query := dataObservabilityTestQuery("orcl.SALES", "SELECT N FROM T")
	c, mock := newDataObservabilityExecutionCheck(t, query)
	c.connectedToPdb = true
	expectDataObservabilityConnection(mock, "SALES")
	require.NoError(t, c.connectDataObservability(context.Background()))
	rows := sqlmock.NewRows([]string{"N"})
	for i := 0; i <= dataObservabilityMaxResultRows; i++ {
		rows.AddRow(i)
	}
	rows.RowError(dataObservabilityMaxResultRows, errors.New("read beyond the row limit"))
	mock.ExpectQuery(regexp.QuoteMeta(query.Query)).WillReturnRows(rows).RowsWillBeClosed()
	result, err := c.executeDataObservabilityQuery(context.Background(), query, "SALES")
	require.NoError(t, err)
	assert.Equal(t, dataObservabilityMaxResultRows, result.RowCount)
	assert.Len(t, result.Rows, dataObservabilityMaxResultRows)
}

func TestDataObservabilityResultSizeLimit(t *testing.T) {
	const limit = 20_000_000
	for _, tt := range []struct {
		name   string
		status string
		rows   func(int) *sqlmock.Rows
	}{
		{"exact event limit", "success", func(overhead int) *sqlmock.Rows {
			return sqlmock.NewRows([]string{"VALUE"}).AddRow(strings.Repeat("a", limit-overhead-len(`[""]`)))
		}},
		{"metadata exceeds event budget", "error", func(overhead int) *sqlmock.Rows {
			return sqlmock.NewRows([]string{"VALUE"}).AddRow(strings.Repeat("a", limit-overhead-len(`[""]`)+1))
		}},
		{"stop fetching when escaped rows exceed budget", "error", func(int) *sqlmock.Rows {
			value := []byte(strings.Repeat("<", 1_700_000))
			return sqlmock.NewRows([]string{"VALUE"}).AddRow(value).AddRow(value).AddRow("unused").RowError(2, errors.New("fetched beyond the byte limit"))
		}},
		{"oversized bytes rejected before UTF-8 validation", "error", func(int) *sqlmock.Rows {
			value := make([]byte, limit+1)
			value[0] = 0xff
			return sqlmock.NewRows([]string{"VALUE"}).AddRow(value)
		}},
	} {
		run := func(t *testing.T) {
			query := dataObservabilityTestQuery("orcl.SALES", "SELECT VALUE FROM T")
			query.MonitorID, query.QueryTimeout = 1, 10_000
			next := dataObservabilityTestQuery("orcl.SALES", "SELECT 1 FROM dual")
			next.MonitorID, next.QueryTimeout = 2, query.QueryTimeout
			c, mock := newDataObservabilityExecutionCheck(t, query, next)
			c.connectedToPdb = true
			sender := newDataObservabilityTestSender(t, c)
			var err error
			c.dataObservabilityEmitter, _, err = c.newDataObservabilityEmitter()
			require.NoError(t, err)
			envelope, err := json.Marshal(dataObservabilityEvent{
				Timestamp: c.clock.Now().UnixMilli(), ConfigID: c.config.DataObservability.ConfigID,
				DBType: "oracle", DBHost: c.dbHostname, DBPort: c.config.Port,
				DBName: query.DBName, MonitorID: query.MonitorID, Query: query.Query, Entity: query.Entity,
				dataObservabilityQueryResult: dataObservabilityQueryResult{
					Status: "success", Columns: []string{"VALUE"}, Rows: [][]any{}, RowCount: 1,
				},
			})
			require.NoError(t, err)
			expectDataObservabilityConnection(mock, "SALES")
			mock.ExpectQuery(query.Query).WillReturnRows(tt.rows(len(envelope))).RowsWillBeClosed()
			mock.ExpectQuery(next.Query).WillReturnRows(sqlmock.NewRows([]string{"N"}).AddRow(1))
			require.NoError(t, c.collectDataObservability(context.Background()))
			sender.AssertNumberOfCalls(t, "EventPlatformEvent", 2)
			for _, call := range sender.Calls {
				if call.Method != "EventPlatformEvent" {
					continue
				}
				payload := call.Arguments.Get(0).([]byte)
				if tt.status == "success" {
					require.Len(t, payload, limit)
				} else {
					var event dataObservabilityEvent
					require.NoError(t, json.Unmarshal(payload, &event))
					assert.Equal(t, query.MonitorID, event.MonitorID)
					assert.Equal(t, "error", event.Status)
					require.NotNil(t, event.Error)
					assert.Equal(t, errDataObservabilityResultTooLarge.Error(), *event.Error)
					assert.Empty(t, event.Columns)
					assert.Empty(t, event.Rows)
					assert.Zero(t, event.RowCount)
				}
				break
			}
			sender.AssertMetric(t, "Count", "dd.oracle.data_observability.query_executions", 1, "", []string{"monitor_id:1", "status:" + tt.status})
			sender.AssertMetric(t, "Count", "dd.oracle.data_observability.query_executions", 1, "", []string{"monitor_id:2", "status:success"})
		}
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, run)
		})
	}
}

func TestDataObservabilityQueryErrorCompletesAndContinues(t *testing.T) {
	for _, tt := range []struct {
		name    string
		failure error
	}{
		{"message", errors.New("ORA-00904: invalid identifier")},
		{"godror", dataObservabilityTestOracleError(904)},
		{"go-ora", network.NewOracleError(904)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			queries := []config.DataObservabilityQuery{
				dataObservabilityTestQuery("orcl.SALES", "SELECT INVALID FROM dual"),
				dataObservabilityTestQuery("orcl.SALES", "SELECT 1 FROM dual"),
			}
			c, mock := newDataObservabilityExecutionCheck(t, queries...)
			c.connectedToPdb = true
			expectDataObservabilityConnection(mock, "SALES")
			mock.ExpectQuery(regexp.QuoteMeta(queries[0].Query)).WillReturnError(tt.failure)
			mock.ExpectQuery(regexp.QuoteMeta(queries[1].Query)).WillReturnRows(sqlmock.NewRows([]string{"N"}).AddRow(1))
			var statuses []string
			c.dataObservabilityEmitter = func(_ dataObservabilityDueQuery, result dataObservabilityQueryResult) {
				statuses = append(statuses, result.Status)
			}
			require.NoError(t, c.collectDataObservability(context.Background()))
			assert.Equal(t, []string{"error", "success"}, statuses)
			assert.Empty(t, getDueDataObservabilityQueries(c.dataObservabilityQueries, c.clock.Now()))
		})
	}
}

func TestDataObservabilityOracleQueryFailureReplacesSessionAndContinues(t *testing.T) {
	for _, code := range []int{1000, 1013, 3156, 12161} {
		failures := []error{network.NewOracleError(code), dataObservabilityTestOracleError(code)}
		if code == 12161 {
			failures = []error{dataObservabilityTestOCIError{
				dataObservabilityTestOracleError: dataObservabilityTestOracleError(code),
				message:                          "DPI-1067: call timeout of 1000 ms exceeded with ORA-12161",
			}}
		}
		for _, failure := range failures {
			t.Run(fmt.Sprintf("%T/%d", failure, code), func(t *testing.T) {
				queries := []config.DataObservabilityQuery{
					dataObservabilityTestQuery("orcl.SALES", "SELECT 1 FROM dual"),
					dataObservabilityTestQuery("orcl.SALES", "SELECT 2 FROM dual"),
				}
				c, mock := newDataObservabilityExecutionCheck(t, queries...)
				expectDataObservabilityConnection(mock, "CDB$ROOT")
				expectDataObservabilityContainers(mock, "CDB$ROOT", "SALES")
				mock.ExpectExec(regexp.QuoteMeta(`ALTER SESSION SET CONTAINER = "SALES"`)).WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectQuery(regexp.QuoteMeta(queries[0].Query)).WillReturnError(failure)
				mock.ExpectClose()
				replacement, second, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
				require.NoError(t, err)
				expectDataObservabilityConnection(second, "CDB$ROOT")
				expectDataObservabilityContainers(second, "CDB$ROOT", "SALES")
				second.ExpectExec(regexp.QuoteMeta(`ALTER SESSION SET CONTAINER = "SALES"`)).WillReturnResult(sqlmock.NewResult(0, 0))
				second.ExpectQuery(regexp.QuoteMeta(queries[1].Query)).WillReturnRows(sqlmock.NewRows([]string{"N"}).AddRow(2))
				var statuses []string
				c.dataObservabilityEmitter = func(due dataObservabilityDueQuery, result dataObservabilityQueryResult) {
					statuses = append(statuses, result.Status)
					if due.scheduledQuery.query.Query == queries[0].Query {
						require.Nil(t, c.dataObservabilityConn)
						require.Nil(t, c.dataObservabilityDB)
						require.Empty(t, c.dataObservabilityActiveContainer)
						require.NoError(t, mock.ExpectationsWereMet())
						c.dataObservabilityDB = sqlx.NewDb(replacement, "sqlmock")
					}
				}
				require.NoError(t, c.collectDataObservability(context.Background()))
				require.Equal(t, []string{"error", "success"}, statuses)
				require.Empty(t, getDueDataObservabilityQueries(c.dataObservabilityQueries, c.clock.Now()))
				second.ExpectClose()
				c.closeDataObservabilityConnection()
				require.NoError(t, second.ExpectationsWereMet())
			})
		}
	}
}

func TestDataObservabilityConnectionFailureRetriesUnfinishedQueries(t *testing.T) {
	for _, schedule := range []string{"", "0 * * * *"} {
		for _, tt := range []struct {
			name    string
			stage   string
			failure error
		}{
			{"query", "query", network.NewOracleError(1012)},
			{"godror fetch 03113", "fetch", fmt.Errorf("Next: %w", dataObservabilityTestOracleError(3113))},
			{"godror fetch 03114", "fetch", fmt.Errorf("Next: %w", dataObservabilityTestOracleError(3114))},
			{"godror fetch 03135", "fetch", fmt.Errorf("Next: %w", dataObservabilityTestOracleError(3135))},
			{"godror fetch 12161", "fetch", fmt.Errorf("Next: %w", dataObservabilityTestOCIError{
				dataObservabilityTestOracleError: 12161,
				message:                          "TNS:internal error: partial data received",
			})},
			{"go-ora container 03113", "container", network.NewOracleError(3113)},
			{"go-ora container 03114", "container", network.NewOracleError(3114)},
			{"go-ora container 03135", "container", network.NewOracleError(3135)},
		} {
			t.Run(tt.name+"/"+schedule, func(t *testing.T) {
				queries := []config.DataObservabilityQuery{
					dataObservabilityTestQuery("orcl.SALES", "SELECT 1 FROM dual"),
					dataObservabilityTestQuery("orcl.SALES", "SELECT 2 FROM dual"),
					dataObservabilityTestQuery("orcl.SALES", "SELECT 3 FROM dual"),
				}
				for i := range queries {
					queries[i].Schedule = schedule
				}
				if tt.stage == "container" {
					queries[1].DBName = "orcl.WAREHOUSE"
					queries[2].DBName = "orcl.WAREHOUSE"
				}
				c, mock := newDataObservabilityExecutionCheck(t, queries...)
				c.connectedToPdb = tt.stage != "container"
				if c.connectedToPdb {
					expectDataObservabilityConnection(mock, "SALES")
				} else {
					expectDataObservabilityConnection(mock, "CDB$ROOT")
					expectDataObservabilityContainers(mock, "CDB$ROOT", "SALES", "WAREHOUSE")
					mock.ExpectExec(regexp.QuoteMeta(`ALTER SESSION SET CONTAINER = "SALES"`)).WillReturnResult(sqlmock.NewResult(0, 0))
				}
				mock.ExpectQuery(regexp.QuoteMeta(queries[0].Query)).WillReturnRows(sqlmock.NewRows([]string{"N"}).AddRow(1))
				switch tt.stage {
				case "query":
					mock.ExpectQuery(regexp.QuoteMeta(queries[1].Query)).WillReturnError(tt.failure)
				case "fetch":
					mock.ExpectQuery(regexp.QuoteMeta(queries[1].Query)).WillReturnRows(
						sqlmock.NewRows([]string{"N"}).AddRow(1).AddRow(2).RowError(1, tt.failure)).RowsWillBeClosed()
				case "container":
					mock.ExpectExec(regexp.QuoteMeta(`ALTER SESSION SET CONTAINER = "WAREHOUSE"`)).WillReturnError(tt.failure)
				}
				mock.ExpectClose()
				var results []dataObservabilityQueryResult
				c.dataObservabilityEmitter = func(_ dataObservabilityDueQuery, result dataObservabilityQueryResult) {
					results = append(results, result)
				}
				require.ErrorIs(t, c.collectDataObservability(context.Background()), tt.failure)
				assert.Nil(t, c.dataObservabilityConn)
				assert.Nil(t, c.dataObservabilityDB)
				require.Len(t, results, 1)
				assert.Equal(t, "success", results[0].Status)
				assert.Nil(t, c.dataObservabilityQueries[0].pendingRetry)
				for _, pending := range c.dataObservabilityQueries[1:] {
					require.NotNil(t, pending.pendingRetry)
					assert.Equal(t, c.clock.Now(), pending.pendingRetry.scheduledTime)
				}
				due := getDueDataObservabilityQueries(c.dataObservabilityQueries, c.clock.Now().Add(time.Second))
				require.Len(t, due, 2)
				assert.Equal(t, queries[1].Query, due[0].scheduledQuery.query.Query)
				assert.Equal(t, queries[2].Query, due[1].scheduledQuery.query.Query)
			})
		}
	}
}

func TestDataObservabilityConnectionSetupFailureRetriesAllQueries(t *testing.T) {
	query := dataObservabilityTestQuery("orcl.SALES", "SELECT 1 FROM dual")
	query.Schedule = "0 * * * *"
	c, mock := newDataObservabilityExecutionCheck(t, query, query)
	mock.ExpectPing().WillReturnError(driver.ErrBadConn)
	mock.ExpectClose()
	require.Error(t, c.collectDataObservability(context.Background()))
	assert.Nil(t, c.dataObservabilityDB)
	assert.Len(t, getDueDataObservabilityQueries(c.dataObservabilityQueries, c.clock.Now().Add(time.Second)), 2)
}

func TestDataObservabilityReusedConnectionPingFailure(t *testing.T) {
	unexpectedErr := network.NewOracleError(1031)
	for _, tt := range []struct {
		name        string
		pingErr     error
		pingDelay   time.Duration
		cancelAfter time.Duration
		wantErr     error
		wantMessage string
	}{
		{name: "idle session", pingErr: network.NewOracleError(2396), wantMessage: "open data observability connection"},
		{name: "ping timeout", pingDelay: time.Hour, wantMessage: "open data observability connection"},
		{name: "other error", pingErr: unexpectedErr, wantErr: unexpectedErr, wantMessage: "ping data observability connection"},
		{name: "worker canceled", pingDelay: time.Hour, cancelAfter: time.Millisecond, wantErr: context.Canceled, wantMessage: "ping data observability connection"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				query := dataObservabilityTestQuery("orcl.SALES", "SELECT 1 FROM dual")
				c, mock := newDataObservabilityExecutionCheck(t, query, query)
				c.config.QueryTimeout = 1
				c.config.Server = "invalid host"
				expectDataObservabilityConnection(mock, "CDB$ROOT")
				require.NoError(t, c.connectDataObservability(context.Background()))

				mock.ExpectPing().WillDelayFor(tt.pingDelay).WillReturnError(tt.pingErr)
				mock.ExpectClose()
				c.dataObservabilityEmitter = func(dataObservabilityDueQuery, dataObservabilityQueryResult) {
					t.Error("a preflight failure must not emit a monitor result")
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if tt.cancelAfter != 0 {
					timer := time.AfterFunc(tt.cancelAfter, cancel)
					defer timer.Stop()
				}
				err := c.collectDataObservability(ctx)
				require.ErrorContains(t, err, tt.wantMessage)
				if tt.wantErr != nil {
					require.ErrorIs(t, err, tt.wantErr)
				}
				assert.Nil(t, c.dataObservabilityConn)
				assert.Nil(t, c.dataObservabilityDB)
				for _, pending := range c.dataObservabilityQueries {
					assert.NotNil(t, pending.pendingRetry)
				}
			})
		})
	}
}

func TestDataObservabilityQueryDeadline(t *testing.T) {
	query := dataObservabilityTestQuery("orcl.SALES", "SELECT 1 FROM dual")
	query.QueryTimeout = 1
	c, mock := newDataObservabilityExecutionCheck(t, query)
	c.connectedToPdb = true
	expectDataObservabilityConnection(mock, "SALES")
	mock.ExpectQuery(regexp.QuoteMeta(query.Query)).WillDelayFor(time.Hour).
		WillReturnRows(sqlmock.NewRows([]string{"N"}).AddRow(1))
	mock.ExpectClose()
	var result dataObservabilityQueryResult
	c.dataObservabilityEmitter = func(_ dataObservabilityDueQuery, r dataObservabilityQueryResult) { result = r }
	require.NoError(t, c.collectDataObservability(context.Background()))
	assert.Equal(t, "error", result.Status)
	require.NotNil(t, result.Error)
	assert.Contains(t, *result.Error, "context deadline exceeded")
	assert.Empty(t, getDueDataObservabilityQueries(c.dataObservabilityQueries, c.clock.Now()))
	assert.Nil(t, c.dataObservabilityConn)
}

func TestDataObservabilityCanceledBeforeSQL(t *testing.T) {
	query := dataObservabilityTestQuery("orcl.SALES", "SELECT 1 FROM dual")
	c, _ := newDataObservabilityExecutionCheck(t, query)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := c.executeDataObservabilityQuery(ctx, query, "SALES")
	require.ErrorIs(t, err, context.Canceled)
}

func TestDataObservabilityIntervalSchedules(t *testing.T) {
	queries := newDataObservabilityScheduledQueries([]config.DataObservabilityQuery{
		{MonitorID: 0, IntervalSeconds: 30},
		{MonitorID: 0, IntervalSeconds: 60},
	})
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	due := getDueDataObservabilityQueries(queries, now)
	require.Len(t, due, 2)
	assert.Equal(t, now, due[0].scheduledTime)
	assert.Equal(t, now, due[1].scheduledTime)
	due[0].complete(now.Add(5 * time.Second))
	due[1].complete(now.Add(10 * time.Second))

	due = getDueDataObservabilityQueries(queries, now.Add(30*time.Second))
	assert.Empty(t, due)
	due = getDueDataObservabilityQueries(queries, now.Add(35*time.Second))
	require.Len(t, due, 1)
	assert.Same(t, queries[0], due[0].scheduledQuery)
	assert.Equal(t, now.Add(35*time.Second), due[0].scheduledTime)
	due[0].retry()
	due = getDueDataObservabilityQueries(queries, now.Add(40*time.Second))
	require.Len(t, due, 1)
	assert.Same(t, queries[0], due[0].scheduledQuery)
	assert.Equal(t, now.Add(35*time.Second), due[0].scheduledTime)
	due[0].complete(now.Add(40 * time.Second))

	due = getDueDataObservabilityQueries(queries, now.Add(70*time.Second))
	require.Len(t, due, 2)
	for _, query := range due {
		assert.Equal(t, now.Add(70*time.Second), query.scheduledTime)
	}
}

func TestDataObservabilityCronStartup(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name  string
		delay time.Duration
		want  bool
	}{
		{"on boundary", 0, true},
		{"within lookback", 299 * time.Second, true},
		{"at lookback minus offset", 300*time.Second - time.Millisecond, true},
		{"outside lookback with offset", 300 * time.Second, false},
		{"outside lookback", 301 * time.Second, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			queries := newDataObservabilityScheduledQueries([]config.DataObservabilityQuery{{Schedule: "0 * * * *", IntervalSeconds: 1}})
			due := getDueDataObservabilityQueries(queries, now.Add(tt.delay))
			if tt.want {
				require.Len(t, due, 1)
				assert.Equal(t, now, due[0].scheduledTime)
				due[0].complete(now.Add(tt.delay))
			} else {
				assert.Empty(t, due)
			}
			due = getDueDataObservabilityQueries(queries, now.Add(tt.delay+time.Second))
			assert.Empty(t, due)
		})
	}
}

func TestDataObservabilityCronStartupKeepsNextTick(t *testing.T) {
	queries := newDataObservabilityScheduledQueries([]config.DataObservabilityQuery{{Schedule: "* * * * *"}})
	tick := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	due := getDueDataObservabilityQueries(queries, tick.Add(-time.Millisecond))
	require.Len(t, due, 1)
	assert.Equal(t, tick.Add(-time.Minute), due[0].scheduledTime)

	due = getDueDataObservabilityQueries(queries, tick)
	require.Len(t, due, 1)
	assert.Equal(t, tick, due[0].scheduledTime)
}

func TestDataObservabilityCronCollapsesMissedTicks(t *testing.T) {
	queries := newDataObservabilityScheduledQueries([]config.DataObservabilityQuery{{Schedule: "* * * * *"}})
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	due := getDueDataObservabilityQueries(queries, now)
	require.Len(t, due, 1)
	due[0].complete(now)
	due = getDueDataObservabilityQueries(queries, now.Add(5*time.Minute+20*time.Second))
	require.Len(t, due, 1)
	assert.Equal(t, now.Add(5*time.Minute), due[0].scheduledTime)
	due = getDueDataObservabilityQueries(queries, now.Add(5*time.Minute+30*time.Second))
	assert.Empty(t, due)
}

func TestDataObservabilityCronUsesUTC(t *testing.T) {
	queries := newDataObservabilityScheduledQueries([]config.DataObservabilityQuery{{Schedule: "0 9 * * *"}})
	now := time.Date(2026, 1, 1, 4, 0, 0, 0, time.FixedZone("EST", -5*60*60))
	due := getDueDataObservabilityQueries(queries, now)
	require.Len(t, due, 1)
	assert.Equal(t, time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC), due[0].scheduledTime)
	assert.Empty(t, getDueDataObservabilityQueries(queries, now.Add(time.Second)))
}

func TestDataObservabilityCronNoNextTick(t *testing.T) {
	for _, tt := range []struct {
		schedule string
		wantDue  int
	}{
		{"0 0 31 2 *", 0},
		{"0 0 29 2 *", 1},
	} {
		t.Run(tt.schedule, func(t *testing.T) {
			queries := newDataObservabilityScheduledQueries([]config.DataObservabilityQuery{{Schedule: tt.schedule}})
			now := time.Date(2096, 2, 29, 0, 0, 10, 0, time.UTC)
			due := getDueDataObservabilityQueries(queries, now)
			require.Len(t, due, tt.wantDue)
			assert.True(t, queries[0].nextTick.IsZero())
			assert.Empty(t, getDueDataObservabilityQueries(queries, now.Add(time.Second)))
		})
	}
}

func TestDataObservabilityRetries(t *testing.T) {
	queries := newDataObservabilityScheduledQueries([]config.DataObservabilityQuery{
		{MonitorID: 42, Schedule: "* * * * *"},
		{MonitorID: 42, Schedule: "0 * * * *"},
		{MonitorID: 42, IntervalSeconds: 60},
	})
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	due := getDueDataObservabilityQueries(queries, now)
	require.Len(t, due, 3)
	for _, query := range due {
		query.retry()
	}
	due = getDueDataObservabilityQueries(queries, now.Add(10*time.Second))
	require.Len(t, due, 3)
	assert.Equal(t, now, due[0].scheduledTime)
	assert.Equal(t, now, due[1].scheduledTime)
	assert.Equal(t, now, due[2].scheduledTime)
	for _, query := range due {
		query.retry()
	}
	due = getDueDataObservabilityQueries(queries, now.Add(time.Minute))
	require.Len(t, due, 3)
	assert.Equal(t, now.Add(time.Minute), due[0].scheduledTime)
	assert.Equal(t, now, due[1].scheduledTime)
	assert.Equal(t, now, due[2].scheduledTime)
	for _, query := range due {
		query.complete(now.Add(time.Minute))
	}
	due = getDueDataObservabilityQueries(queries, now.Add(70*time.Second))
	assert.Empty(t, due)
}

func TestDataObservabilityCompletedQueriesDoNotRetryWithFailedBatch(t *testing.T) {
	queries := newDataObservabilityScheduledQueries([]config.DataObservabilityQuery{
		{Schedule: "0 * * * *"},
		{Schedule: "0 * * * *"},
		{IntervalSeconds: 60},
	})
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	due := getDueDataObservabilityQueries(queries, now)
	require.Len(t, due, 3)
	due[0].complete(now)
	for _, query := range due[1:] {
		query.retry()
	}
	due = getDueDataObservabilityQueries(queries, now.Add(10*time.Second))
	require.Len(t, due, 2)
	assert.Same(t, queries[1], due[0].scheduledQuery)
	assert.Same(t, queries[2], due[1].scheduledQuery)
}
