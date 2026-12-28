// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build oracle

package oracle

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProcedureAttributionActivityPayload(t *testing.T) {
	for _, mode := range []string{"direct", "view", "ash"} {
		t.Run(mode, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			c, sender := statementMetricsTestCheck(t, sqlx.NewDb(db, "sqlmock"))
			c.sqlSubstringLength = 4000
			c.config.QuerySamples.ForceDirectQuery = mode == "direct"
			c.config.QuerySamples.ActiveSessionHistory = mode == "ash"
			c.hostingType = selfManaged
			c.lastSampleID = 1
			rows := sqlmock.NewRows([]string{"NOW", "SID", "SERIAL#", "STATUS", "SQL_ID", "SQL_FULLTEXT", "PLSQL_ENTRY_OBJECT_ID", "PLSQL_ENTRY_SUBPROGRAM_ID", "SQL_PROGRAM_ID", "SQL_PROGRAM_LINE", "FIXED_TABLE_SEQUENCE"}).
				AddRow("2026-12-04T10:00:01Z", 10, 20, "ACTIVE", "sql1", "select 42 from dual", 123, 1, 456, 9, 27).
				AddRow("2026-12-04T10:00:01Z", 10, 20, "ACTIVE", "sql2", "update t set n=42", 123, 1, 456, 10, 27).
				AddRow("2026-12-04T10:00:01Z", 11, 21, "ACTIVE", "sql3", "select 42 from dual", nil, nil, nil, nil, nil)
			query := "DD_ACTIVITY_SAMPLING"
			if mode == "view" {
				query = "(?s)SELECT a.*LEFT JOIN v\\$session p"
			}
			mock.ExpectQuery(query).WillReturnRows(rows)
			mock.ExpectQuery(regexp.QuoteMeta(procedureObjectQuery)).WithArgs(uint64(123)).WillReturnRows(
				sqlmock.NewRows([]string{"OWNER", "OBJECT_NAME", "OBJECT_TYPE"}).AddRow("APP", "PARENT", "PROCEDURE"))
			mock.ExpectQuery(regexp.QuoteMeta(procedureSourceQuery)).WithArgs("APP", "PARENT", "PROCEDURE").WillReturnRows(sqlmock.NewRows([]string{"TEXT"}))
			mock.ExpectQuery("FROM dba_source").WillReturnError(errors.New("ORA-00942"))
			require.NoError(t, c.SampleSession())
			require.NoError(t, mock.ExpectationsWereMet())
			require.Len(t, c.lastOracleActivityRows, 3)
			for _, row := range c.lastOracleActivityRows[:2] {
				assert.Equal(t, `"APP"."PARENT"`, row.ProcedureName)
				assert.NotEmpty(t, row.ProcedureSignature)
				require.NotNil(t, row.SQLProgramID)
				assert.Equal(t, uint64(456), *row.SQLProgramID)
				assert.NotContains(t, row.Statement, "42")
			}
			assert.Equal(t, c.lastOracleActivityRows[0].ProcedureSignature, c.lastOracleActivityRows[1].ProcedureSignature)
			assert.Empty(t, c.lastOracleActivityRows[2].ProcedureSignature)
			found := false
			for _, call := range sender.Calls {
				if call.Method != "EventPlatformEvent" || call.Arguments.Get(1) != "dbm-activity" {
					continue
				}
				var payload ActivitySnapshot
				require.NoError(t, json.Unmarshal(call.Arguments.Get(0).([]byte), &payload))
				require.Len(t, payload.OracleActivityRows, 3)
				assert.Equal(t, `"APP"."PARENT"`, payload.OracleActivityRows[0].ProcedureName)
				found = true
			}
			require.True(t, found, "attributed activity must reach the event sender")
		})
	}
}

func TestProcedureMetadataMissingPrivilegesPreservesSamples(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	c, _ := statementMetricsTestCheck(t, sqlx.NewDb(db, "sqlmock"))
	c.sqlSubstringLength = 4000
	c.config.QuerySamples.ForceDirectQuery = true
	mock.ExpectQuery("DD_ACTIVITY_SAMPLING").WillReturnRows(sqlmock.NewRows([]string{"NOW", "SID", "STATUS", "SQL_ID", "SQL_FULLTEXT", "PLSQL_ENTRY_OBJECT_ID"}).
		AddRow("2026-12-04T10:00:01Z", 10, "ACTIVE", "sql1", "select 42 from dual", 123))
	mock.ExpectQuery(regexp.QuoteMeta(procedureObjectQuery)).WillReturnError(errors.New("ORA-00942: table or view does not exist"))
	require.NoError(t, c.SampleSession())
	require.Len(t, c.lastOracleActivityRows, 1)
	assert.Equal(t, uint64(123), *c.lastOracleActivityRows[0].PLSQLEntryObjectID)
	assert.NotEmpty(t, c.lastOracleActivityRows[0].QuerySignature)
	assert.NotEmpty(t, c.lastOracleActivityRows[0].ProcedureSignature)
	assert.Contains(t, c.lastOracleActivityRows[0].ProcedureName, "OBJECT#123")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestProcedurePackageNameFallback(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	c, _ := statementMetricsTestCheck(t, sqlx.NewDb(db, "sqlmock"))
	mock.ExpectQuery(regexp.QuoteMeta(procedureObjectQuery)).WithArgs(uint64(123)).WillReturnRows(
		sqlmock.NewRows([]string{"OWNER", "OBJECT_NAME", "OBJECT_TYPE"}).AddRow(`App"Owner`, "PKG", "PACKAGE"))
	mock.ExpectQuery(regexp.QuoteMeta(procedureSubprogramQuery)).WithArgs(uint64(123), uint64(7)).WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery("FROM dba_procedures").WillReturnError(errors.New("ORA-00942"))
	mock.ExpectQuery(regexp.QuoteMeta(procedureSourceQuery)).WithArgs(`App"Owner`, "PKG", "PACKAGE BODY").WillReturnRows(sqlmock.NewRows([]string{"TEXT"}))
	mock.ExpectQuery("FROM dba_source").WillReturnError(errors.New("ORA-00942"))
	metadata, err := c.getProcedureMetadata(context.Background(), procedureKey{ObjectID: 123, SubprogramID: 7}, "")
	require.NoError(t, err)
	assert.Equal(t, `"App""Owner"."PKG".#7`, metadata.Name)
	assert.NotEmpty(t, metadata.Signature)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestProcedureSourceObfuscated(t *testing.T) {
	db, _, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	c, sender := statementMetricsTestCheck(t, sqlx.NewDb(db, "sqlmock"))
	signature := c.sendProcedureSource(procedureMetadata{Name: "APP.PARENT", Signature: "parent-signature"}, "PDB1", "PROCEDURE parent AS BEGIN INSERT INTO t VALUES ('customer-secret'); END;", 1)
	found := false
	for _, call := range sender.Calls {
		if call.Method != "EventPlatformEvent" || call.Arguments.Get(1) != "dbm-samples" {
			continue
		}
		var payload FQTPayload
		encoded := call.Arguments.Get(0).([]byte)
		require.NoError(t, json.Unmarshal(encoded, &payload))
		assert.NotContains(t, string(encoded), "customer-secret")
		assert.Equal(t, signature, payload.FQTDB.ProcedureSignature)
		assert.NotEmpty(t, signature)
		assert.Equal(t, signature, payload.FQTDB.QuerySignature)
		assert.NotEmpty(t, payload.FQTDB.Statement)
		found = true
	}
	require.True(t, found, "accessible source must be emitted after obfuscation")
	other := c.sendProcedureSource(procedureMetadata{Name: "APP.PARENT"}, "PDB1", "PROCEDURE parent AS BEGIN INSERT INTO t VALUES ('customer-secret'); END;", 2)
	assert.NotEmpty(t, other)
	assert.NotEqual(t, signature, other, "overloaded package subprograms must retain distinct signatures")
}

func TestProcedureMetadataBudgetKeepsNumericAttribution(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	c, _ := statementMetricsTestCheck(t, sqlx.NewDb(db, "sqlmock"))
	var samples []OracleActivityRowDB
	for i := 0; i < maxProcedureMetadataLookups+1; i++ {
		id := uint64(i + 1)
		samples = append(samples, OracleActivityRowDB{PLSQLEntryObjectID: &id})
		if i < maxProcedureMetadataLookups {
			mock.ExpectQuery(regexp.QuoteMeta(procedureObjectQuery)).WithArgs(id).WillReturnError(errors.New("ORA-00942"))
		}
	}
	metadata := c.collectProcedureMetadata(samples)
	require.Len(t, metadata, len(samples))
	for _, sample := range samples {
		require.NotEmpty(t, metadata[procedureKeyForSample(sample)].Name)
		require.NotEmpty(t, metadata[procedureKeyForSample(sample)].Signature)
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestProcedureActivityDoesNotChargePreviousSQL(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	c, _ := statementMetricsTestCheck(t, sqlx.NewDb(db, "sqlmock"))
	c.config.QuerySamples.ForceDirectQuery = true
	c.sqlSubstringLength = 4000
	mock.ExpectQuery("DD_ACTIVITY_SAMPLING").WillReturnRows(sqlmock.NewRows([]string{"NOW", "SID", "STATUS", "SQL_ID", "PREV_SQL_ID", "PREV_SQL_FULLTEXT", "PREV_SQL_EXEC_START", "PLSQL_ENTRY_OBJECT_ID", "PLSQL_ENTRY_SUBPROGRAM_ID"}).AddRow("2026-12-04T10:20:00Z", 10, "ACTIVE", nil, "mutex", "select id from mutex where id = 1 for update", "2026-12-04T10:00:00Z", 123, 1))
	mock.ExpectQuery(regexp.QuoteMeta(procedureObjectQuery)).WithArgs(uint64(123)).WillReturnRows(sqlmock.NewRows([]string{"OWNER", "OBJECT_NAME", "OBJECT_TYPE"}).AddRow("APP", "PARENT", "PROCEDURE"))
	mock.ExpectQuery(regexp.QuoteMeta(procedureSourceQuery)).WillReturnRows(sqlmock.NewRows([]string{"TEXT"}))
	mock.ExpectQuery("FROM dba_source").WillReturnError(errors.New("ORA-00942"))
	require.NoError(t, c.SampleSession())
	require.Len(t, c.lastOracleActivityRows, 1)
	row := c.lastOracleActivityRows[0]
	assert.Equal(t, "PL/SQL execution", row.Statement)
	assert.NotEmpty(t, row.ProcedureSignature)
	assert.Equal(t, row.ProcedureSignature, row.QuerySignature)
	assert.Empty(t, row.SQLID)
	assert.Empty(t, row.SQLExecStart)
	assert.False(t, row.PreviousSQL)
	require.NoError(t, mock.ExpectationsWereMet())
}
