// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build oracle

package oracle

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProcedureMetricsConserveEveryCounter(t *testing.T) {
	key := StatementMetricsKeyDB{SQLID: "shared"}
	a, b := procedureKey{ObjectID: 1}, procedureKey{ObjectID: 2}
	row := OracleRow{SQLProgramName: "", OracleRowGauge: OracleRowGauge{VersionCount: 3, SharableMem: 999, TypecheckMem: 111}}
	first, second := OracleRowMonotonicCount{}, OracleRowMonotonicCount{}
	values := reflect.ValueOf(&row.OracleRowMonotonicCount).Elem()
	require.Len(t, procedureCounterValues(&row.OracleRowMonotonicCount), values.NumField())
	for i := 0; i < values.NumField(); i++ {
		values.Field(i).SetFloat(float64(100 + i))
	}
	for _, v := range procedureCounterValues(&first) {
		*v = 20
	}
	for _, v := range procedureCounterValues(&second) {
		*v = 30
	}
	rows := partitionProcedureMetrics(row, key, map[StatementMetricsKeyDB][]procedureMetricDelta{key: {{a, first}, {b, second}}}, map[procedureKey]procedureMetadata{a: {Name: "A", Signature: "a"}, b: {Name: "B", Signature: "b"}})
	require.Len(t, rows, 3)
	assert.Equal(t, "A", rows[0].SQLProgramName)
	assert.Equal(t, "B", rows[1].SQLProgramName)
	assert.Empty(t, rows[2].SQLProgramName)
	totals := OracleRowMonotonicCount{}
	for _, r := range rows {
		for i, v := range procedureCounterValues(&r.OracleRowMonotonicCount) {
			*procedureCounterValues(&totals)[i] += *v
		}
	}
	assert.Equal(t, row.OracleRowMonotonicCount, totals, "unfiltered metrics must not grow or lose counters when SQL has multiple origins")
	assert.Empty(t, rows[0].OracleRowGauge)
	assert.Empty(t, rows[1].OracleRowGauge)
	assert.Equal(t, row.OracleRowGauge, rows[2].OracleRowGauge)
	for _, part := range []OracleRowMonotonicCount{{Executions: 1000}, {CPUTime: -1}} {
		assert.Equal(t, []OracleRow{row}, partitionProcedureMetrics(row, key, map[StatementMetricsKeyDB][]procedureMetricDelta{key: {{a, part}}}, map[procedureKey]procedureMetadata{a: {Name: "A", Signature: "a"}}))
	}
}

var procedureCursorColumns = []string{"CON_ID", "PDB_NAME", "SQL_ID", "FORCE_MATCHING_SIGNATURE", "PLAN_HASH_VALUE", "PROGRAM_ID", "CHILD_ADDRESS", "LAST_LOAD_TIME", "EXECUTIONS", "CPU_TIME", "ELAPSED_TIME"}

func TestProcedureMetricCursorIdentityAndFailures(t *testing.T) {
	for _, tc := range []struct {
		name           string
		program        uint64
		address, load  string
		executions     float64
		queryError     bool
		wantAttributed bool
	}{
		{"unchanged cursor", 42, "AB", "load", 13, false, true},
		{"reused address new load", 42, "AB", "new", 13, false, false},
		{"new child address", 42, "CD", "load", 13, false, false},
		{"new code origin", 43, "AB", "load", 13, false, false},
		{"counter reset", 42, "AB", "load", 1, false, false},
		{"query permission failure", 42, "AB", "load", 13, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, mock, err := sqlmock.New()
			require.NoError(t, err)
			c, _ := statementMetricsTestCheck(t, sqlx.NewDb(raw, "sqlmock"))
			enabled := true
			c.config.QueryMetrics.CollectProcedureContext = &enabled
			previous := procedureCursorMetric{StatementMetricsKeyDB: StatementMetricsKeyDB{SQLID: "q", PDBName: "PDB", ConID: 3}, ProgramID: 42, ChildAddress: "AB", LastLoadTime: "load", StatementMetricsMonotonicCountDB: StatementMetricsMonotonicCountDB{Executions: 10}}
			c.procedureCursorMetricsPrevious = map[procedureCursorKey]procedureCursorMetric{previous.cursorKey(): previous}
			c.procedureMetadataCache = newCache(5)
			c.procedureMetadataCache.SetDefault("3:42:0", procedureMetadata{Name: "APP.HELPER", Signature: "helper"})
			query := mock.ExpectQuery("DD_PROCEDURE_METRICS")
			if tc.queryError {
				query.WillReturnError(errors.New("ORA-00942"))
			} else {
				query.WillReturnRows(sqlmock.NewRows(procedureCursorColumns).AddRow(3, "PDB", "q", "", 0, tc.program, tc.address, tc.load, tc.executions, 0, 0))
			}
			deltas, _ := c.collectProcedureMetricDeltas([]StatementMetricsDB{{StatementMetricsKeyDB: previous.StatementMetricsKeyDB}}, 60)
			if tc.wantAttributed {
				require.Len(t, deltas[previous.statementKey()], 1)
				assert.Equal(t, float64(3), deltas[previous.statementKey()][0].Counters.Executions)
			} else {
				assert.Empty(t, deltas)
			}
			if tc.queryError {
				assert.Nil(t, c.procedureCursorMetricsPrevious)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestProcedureMetricSnapshotBaselineAndOverflow(t *testing.T) {
	raw, mock, err := sqlmock.New()
	require.NoError(t, err)
	c, _ := statementMetricsTestCheck(t, sqlx.NewDb(raw, "sqlmock"))
	enabled := true
	c.config.QueryMetrics.CollectProcedureContext = &enabled
	c.config.QueryMetrics.DBRowsLimit = 1
	mock.ExpectQuery("DD_PROCEDURE_METRICS").WithArgs(int64(60), 2).WillReturnRows(sqlmock.NewRows(procedureCursorColumns).AddRow(3, "PDB", "q", "", 0, 42, "AB", "load", 10, 0, 0))
	deltas, _ := c.collectProcedureMetricDeltas(nil, 60)
	assert.Empty(t, deltas)
	require.Len(t, c.procedureCursorMetricsPrevious, 1)
	mock.ExpectQuery("DD_PROCEDURE_METRICS").WillReturnRows(sqlmock.NewRows(procedureCursorColumns).AddRow(3, "PDB", "q", "", 0, 42, "AB", "load", 11, 0, 0).AddRow(3, "PDB", "q2", "", 0, 43, "CD", "load", 11, 0, 0))
	deltas, _ = c.collectProcedureMetricDeltas(nil, 60)
	assert.Empty(t, deltas)
	assert.Nil(t, c.procedureCursorMetricsPrevious)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestProcedureMetricsReachRealPayloadWithNumericFallback(t *testing.T) {
	raw, mock, err := sqlmock.New()
	require.NoError(t, err)
	c, sender := statementMetricsTestCheck(t, sqlx.NewDb(raw, "sqlmock"))
	enabled := true
	c.config.QueryMetrics.CollectProcedureContext = &enabled
	c.config.ExecutionPlans.Enabled = false
	key := StatementMetricsKeyDB{ConID: 1, PDBName: "PDB1", ForceMatchingSignature: "123"}
	c.statementMetricsMonotonicCountsPrevious = map[StatementMetricsKeyDB]StatementMetricsMonotonicCountDB{key: {}}
	previous := procedureCursorMetric{StatementMetricsKeyDB: StatementMetricsKeyDB{ConID: 1, PDBName: "PDB1", ForceMatchingSignature: "123", SQLID: "child"}, ProgramID: 42, ChildAddress: "AB", LastLoadTime: "load"}
	c.procedureCursorMetricsPrevious = map[procedureCursorKey]procedureCursorMetric{previous.cursorKey(): previous}
	mock.ExpectQuery("DD_QM_FMS").WillReturnRows(sqlmock.NewRows(statementMetricsTestColumns).AddRow(1, "PDB1", "child", "123", 0, "SELECT 42 FROM dual", 19, 0, 4, 400, 1, 999, 111))
	mock.ExpectQuery("DD_QM_SQLID").WillReturnRows(sqlmock.NewRows(statementMetricsTestColumns))
	mock.ExpectQuery("DD_PROCEDURE_METRICS").WillReturnRows(sqlmock.NewRows(procedureCursorColumns).AddRow(1, "PDB1", "child", "123", 0, 42, "AB", "load", 3, 0, 300))
	mock.ExpectQuery("FROM dba_objects").WillReturnError(errors.New("ORA-00942"))
	_, err = c.StatementMetrics()
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
	var metrics []OracleRow
	for _, call := range sender.Calls {
		if call.Method == "EventPlatformEvent" && call.Arguments.String(1) == "dbm-metrics" {
			var payload MetricsPayload
			require.NoError(t, json.Unmarshal(call.Arguments.Get(0).([]byte), &payload))
			metrics = payload.OracleRows
		}
	}
	require.Len(t, metrics, 2)
	assert.Contains(t, metrics[0].SQLProgramName, "OBJECT#42")
	assert.NotEmpty(t, metrics[0].SQLProgramSignature)
	assert.Equal(t, float64(3), metrics[0].Executions)
	assert.Equal(t, float64(1), metrics[1].Executions)
	assert.Equal(t, float64(400), metrics[0].ElapsedTime+metrics[1].ElapsedTime)
	assert.Equal(t, float64(999), metrics[1].SharableMem)
}

func TestProcedureMetricPackageOriginDoesNotInventMember(t *testing.T) {
	raw, mock, err := sqlmock.New()
	require.NoError(t, err)
	c, _ := statementMetricsTestCheck(t, sqlx.NewDb(raw, "sqlmock"))
	mock.ExpectQuery("FROM dba_objects").WithArgs(uint64(42)).WillReturnRows(sqlmock.NewRows([]string{"OWNER", "OBJECT_NAME", "OBJECT_TYPE"}).AddRow("APP", "SHARED_PACKAGE", "PACKAGE BODY"))
	mock.ExpectQuery("FROM all_source").WillReturnRows(sqlmock.NewRows([]string{"TEXT"}))
	mock.ExpectQuery("FROM dba_source").WillReturnError(errors.New("ORA-00942"))
	origin, err := c.getProcedureMetadata(context.Background(), procedureKey{ObjectID: 42}, "")
	require.NoError(t, err)
	assert.Equal(t, `"APP"."SHARED_PACKAGE"`, origin.Name)
	require.NoError(t, mock.ExpectationsWereMet())
}
