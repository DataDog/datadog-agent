// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build oracle

package oracle

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProcedureMetricsAgainstOracle(t *testing.T) {
	dsn, appDSN := os.Getenv("ORACLE_PROCEDURE_TEST_DSN"), os.Getenv("ORACLE_PROCEDURE_TEST_APP_DSN")
	if dsn == "" || appDSN == "" {
		t.Skip("requires the disposable Oracle procedure fixture and monitoring/application DSNs")
	}
	app, err := sqlx.Open("oracle", appDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = app.Close() })
	_, err = app.Exec(`BEGIN EXECUTE IMMEDIATE 'CREATE TABLE DBM_METRIC_ROWS (id NUMBER PRIMARY KEY, value NUMBER)'; EXCEPTION WHEN OTHERS THEN IF SQLCODE != -955 THEN RAISE; END IF; END;`)
	require.NoError(t, err)
	_, err = app.Exec(`MERGE INTO DBM_METRIC_ROWS t USING (SELECT 1 id FROM dual) s ON (t.id=s.id) WHEN NOT MATCHED THEN INSERT (id,value) VALUES(1,10)`)
	require.NoError(t, err)
	_, err = app.Exec(`CREATE OR REPLACE PROCEDURE DBM_METRIC_FAST AS n NUMBER; BEGIN SELECT SUM(value) INTO n FROM DBM_METRIC_ROWS WHERE id > 0; END;`)
	require.NoError(t, err)
	_, err = app.Exec(`CREATE OR REPLACE PROCEDURE DBM_METRIC_FAST_B AS n NUMBER; BEGIN SELECT SUM(value) INTO n FROM DBM_METRIC_ROWS WHERE id > 0; END;`)
	require.NoError(t, err)
	_, err = app.Exec(`BEGIN DBM_METRIC_FAST; END;`)
	require.NoError(t, err)
	db, err := sqlx.Open("oracle", dsn)
	require.NoError(t, err)
	c, _ := statementMetricsTestCheck(t, db)
	c.multitenant = true
	c.dbVersion = "26.0"
	c.cdbName = "free"
	enabled := true
	c.config.QueryMetrics.CollectProcedureContext = &enabled
	c.config.ExecutionPlans.Enabled = false
	c.config.QueryMetrics.DBRowsLimit = 10000
	_, err = c.StatementMetrics()
	require.NoError(t, err)
	_, err = app.Exec(`BEGIN FOR i IN 1..50 LOOP DBM_METRIC_FAST; DBM_METRIC_FAST_B; END LOOP; END;`)
	require.NoError(t, err)
	c.statementsLastRun = time.Time{}
	_, err = c.StatementMetrics()
	require.NoError(t, err)
	var executions, originExecutions float64
	for _, row := range c.lastOracleRows {
		if strings.Contains(row.SQLText, "SELECT SUM(VALUE) FROM DBM_METRIC_ROWS") {
			executions += row.Executions
			if row.SQLProgramID != "" {
				originExecutions += row.Executions
				assert.NotEmpty(t, row.SQLProgramName)
				assert.NotEmpty(t, row.SQLProgramSignature)
			}
		}
	}
	assert.Equal(t, float64(100), executions, "original query totals must survive code-origin partitioning")
	assert.Equal(t, float64(100), originExecutions, "fast statements must be counted without any activity sampling")
	t.Logf("100 fast executions across two procedures sharing SQL, collected without activity sampling; recorded-origin counters=%g; total counters=%g", originExecutions, executions)
}
