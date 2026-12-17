// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build oracle

package oracle

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Run against the nested dbm_parent/dbm_child workload from the local Oracle
// fixture, with a monitoring account that has only the shipped DBM grants.
func TestProcedureActivityAgainstOracle(t *testing.T) {
	dsn, appDSN := os.Getenv("ORACLE_PROCEDURE_TEST_DSN"), os.Getenv("ORACLE_PROCEDURE_TEST_APP_DSN")
	if dsn == "" || appDSN == "" {
		t.Skip("requires local Oracle procedure fixture and ORACLE_PROCEDURE_TEST_DSN/ORACLE_PROCEDURE_TEST_APP_DSN")
	}
	db, err := sqlx.Open("oracle", dsn)
	require.NoError(t, err)
	app, err := sqlx.Open("oracle", appDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = app.Close() })
	c, sender := statementMetricsTestCheck(t, db)
	c.multitenant = true
	c.hostingType = selfManaged
	c.config.QuerySamples.IncludeAllSessions = true
	c.sqlSubstringLength = 4000
	var entryObjectID uint64
	var appContainerID int64
	var appOwner string
	require.NoError(t, app.QueryRowx("SELECT USER FROM dual").Scan(&appOwner))
	require.NoError(t, app.QueryRowx("SELECT TO_NUMBER(SYS_CONTEXT('USERENV', 'CON_ID')) FROM dual").Scan(&appContainerID))
	require.NoError(t, app.QueryRowx("SELECT object_id FROM user_objects WHERE object_name = 'DBM_PACKAGE' AND object_type = 'PACKAGE'").Scan(&entryObjectID))
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := app.ExecContext(ctx, "begin dbm_package.run; end;"); done <- err }()
	seen := make(map[string]bool)
	var sequence uint64
	for _, direct := range []bool{true, false} {
		c.config.QuerySamples.ForceDirectQuery = direct
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			require.NoError(ct, c.SampleSession())
			found := false
			for _, row := range c.lastOracleActivityRows {
				if row.PLSQLEntryObjectID == nil || *row.PLSQLEntryObjectID != entryObjectID {
					continue
				}
				require.NotNil(ct, row.FixedTableSequence)
				if sequence != 0 {
					require.Equal(ct, sequence, *row.FixedTableSequence)
				}
				sequence = *row.FixedTableSequence
				require.NotEmpty(ct, row.ProcedureSignature)
				require.NotEmpty(ct, row.ProcedureName)
				require.Equal(ct, appContainerID, row.ConID)
				if row.SQLProgramID != nil && *row.SQLProgramID != 0 {
					require.NotNil(ct, row.SQLProgramLine)
					seen[row.QuerySignature] = true
					found = true
				}
			}
			require.True(ct, found, "live child SQL must retain its top-level procedure through direct and legacy-view collection")
		}, 12*time.Second, 250*time.Millisecond)
	}
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		require.NoError(ct, c.SampleSession())
		for _, row := range c.lastOracleActivityRows {
			if row.PLSQLEntryObjectID != nil && *row.PLSQLEntryObjectID == entryObjectID && row.SQLProgramID != nil && *row.SQLProgramID != 0 {
				seen[row.QuerySignature] = true
			}
		}
		require.GreaterOrEqual(ct, len(seen), 2, "both nested SQL statements must be observed")
	}, 20*time.Second, 250*time.Millisecond)
	require.NoError(t, <-done)
	if os.Getenv("ORACLE_PROCEDURE_TEST_EXPECT_SOURCE") == "true" {
		found := false
		for _, call := range sender.Calls {
			if call.Method != "EventPlatformEvent" || call.Arguments.Get(1) != "dbm-samples" {
				continue
			}
			var payload FQTPayload
			encoded := call.Arguments.Get(0).([]byte)
			require.NoError(t, json.Unmarshal(encoded, &payload))
			if payload.FQTDB.ProcedureName == quoteProcedureIdentifier(appOwner)+`."DBM_PACKAGE"."RUN"` {
				require.NotEmpty(t, payload.FQTDB.Statement)
				require.NotContains(t, string(encoded), "application-secret")
				found = true
			}
		}
		require.True(t, found, "readable package source must reach the event sender")
	}
}
