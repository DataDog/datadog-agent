// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build oracle_test

package oracle

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func expectSchemaSession(mock sqlmock.Sqlmock, id int64, name string) {
	mock.ExpectQuery(regexp.QuoteMeta(schemaSessionContainerQuery)).WillReturnRows(
		sqlmock.NewRows([]string{"CON_ID", "CON_NAME"}).AddRow(id, name))
}

func expectSchemaSwitch(mock sqlmock.Sqlmock, id int64, name string) {
	expectSchemaSession(mock, 1, "CDB$ROOT")
	mock.ExpectQuery("SELECT name FROM v\\$containers").WithArgs(id).WillReturnRows(
		sqlmock.NewRows([]string{"NAME"}).AddRow(name))
	mock.ExpectExec(regexp.QuoteMeta(schemaSwitchContainerSQL(name))).WillReturnResult(sqlmock.NewResult(0, 0))
	expectSchemaSession(mock, id, name)
}

func expectSchemaRestore(mock sqlmock.Sqlmock) {
	mock.ExpectExec(regexp.QuoteMeta(schemaSwitchContainerSQL("CDB$ROOT"))).WillReturnResult(sqlmock.NewResult(0, 0))
	expectSchemaSession(mock, 1, "CDB$ROOT")
}

func TestSchemaConnectionMetadataSurvivesContainerSwitch(t *testing.T) {
	c, pool, mock, cleanup := newSchemaCheck(t)
	defer cleanup()
	conn, err := pool.Connx(context.Background())
	require.NoError(t, err)
	defer conn.Close()
	c.schemaQueryer = conn
	c.cdbName = "sales"
	mock.ExpectQuery(regexp.QuoteMeta(schemaConnectionQuery)).WillReturnRows(
		sqlmock.NewRows([]string{"SERVICE_NAME", "CON_ID", "CON_NAME"}).AddRow("agent.example", 1, "CDB$ROOT"))
	mock.ExpectQuery(regexp.QuoteMeta(schemaServicesQuery)).WillReturnRows(
		sqlmock.NewRows([]string{"CON_ID", "NAME", "NETWORK_NAME"}).AddRow(3, "airflow", "airflow.example"))
	var inventory schemaServicesEvent
	require.NoError(t, c.sendSchemaServicesMetadata(context.Background(), map[int64]string{3: "PDB1"}, func(payload []byte) {
		require.NoError(t, json.Unmarshal(payload, &inventory))
	}))
	expectSchemaSwitch(mock, 3, "PDB1")
	expectSchemaRestore(mock)
	require.NoError(t, c.withSchemaContainer(context.Background(), 3, func() error {
		require.Equal(t, "sales.PDB1", inventory.Metadata[0].Name)
		require.Equal(t, "sales.CDB$ROOT", inventory.Connection.ContainerName)
		require.Equal(t, "1", inventory.Connection.ContainerID)
		require.Equal(t, "agent.example", inventory.Connection.ServiceName)
		return nil
	}))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestSchemaContainerRestoredAfterCollection(t *testing.T) {
	for _, scenario := range []string{"success", "query error", "panic", "canceled"} {
		t.Run(scenario, func(t *testing.T) {
			c, pool, mock, cleanup := newSchemaCheck(t)
			defer cleanup()
			pool.SetMaxOpenConns(1)
			conn, err := pool.Connx(context.Background())
			require.NoError(t, err)
			defer conn.Close()
			c.schemaQueryer = conn
			expectSchemaSwitch(mock, 3, "PDB1")
			expectSchemaRestore(mock)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			called := false
			run := func() error {
				return c.withSchemaContainer(ctx, 3, func() error {
					called = true
					switch scenario {
					case "query error":
						return errors.New("metadata unavailable")
					case "panic":
						panic("metadata panic")
					case "canceled":
						cancel()
						return ctx.Err()
					}
					return nil
				})
			}
			if scenario == "panic" {
				require.PanicsWithValue(t, "metadata panic", func() { _ = run() })
			} else if scenario == "success" {
				require.NoError(t, run())
			} else {
				require.Error(t, run())
			}
			require.True(t, called)
			require.Same(t, conn, c.schemaQueryer)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestSchemaContainerReusesReservedSession(t *testing.T) {
	c, pool, mock, cleanup := newSchemaCheck(t)
	defer cleanup()
	pool.SetMaxOpenConns(1)
	conn, err := pool.Connx(context.Background())
	require.NoError(t, err)
	defer conn.Close()
	c.schemaQueryer = conn
	expectSchemaSession(mock, 3, "PDB1")
	calls := 0
	for range 2 {
		require.NoError(t, c.withSchemaContainer(context.Background(), 3, func() error {
			calls++
			return nil
		}))
	}
	require.Equal(t, 2, calls)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, c.withSchemaContainer(ctx, 3, func() error {
		t.Fatal("canceled collection must not use the cached session")
		return nil
	}), context.Canceled)
	c.schemaQueryError = nil
	require.NoError(t, conn.Close())
	replacement, err := pool.Connx(context.Background())
	require.NoError(t, err)
	defer replacement.Close()
	c.schemaQueryer = replacement
	expectSchemaSession(mock, 3, "PDB1")
	require.NoError(t, c.withSchemaContainer(context.Background(), 3, func() error { return nil }))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestSchemaContainerRechecksAfterSwitch(t *testing.T) {
	c, pool, mock, cleanup := newSchemaCheck(t)
	defer cleanup()
	conn, err := pool.Connx(context.Background())
	require.NoError(t, err)
	defer conn.Close()
	c.schemaQueryer = conn
	expectSchemaSession(mock, 1, "CDB$ROOT")
	require.NoError(t, c.withSchemaContainer(context.Background(), 1, func() error { return nil }))
	expectSchemaSwitch(mock, 3, "PDB1")
	expectSchemaRestore(mock)
	require.NoError(t, c.withSchemaContainer(context.Background(), 3, func() error { return nil }))
	expectSchemaSession(mock, 1, "CDB$ROOT")
	require.NoError(t, c.withSchemaContainer(context.Background(), 1, func() error { return nil }))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestSchemaContainerDiscardedWhenRestoreFails(t *testing.T) {
	c, pool, mock, cleanup := newSchemaCheck(t)
	defer cleanup()
	conn, err := pool.Connx(context.Background())
	require.NoError(t, err)
	defer conn.Close()
	c.schemaQueryer = conn
	expectSchemaSwitch(mock, 3, "PDB1")
	mock.ExpectExec(regexp.QuoteMeta(schemaSwitchContainerSQL("CDB$ROOT"))).WillReturnError(errors.New("connection lost"))
	mock.ExpectClose()
	err = c.withSchemaContainer(context.Background(), 3, func() error { return nil })
	require.ErrorContains(t, err, "restore schema connection")
	require.Error(t, c.schemaQueryError)
	require.ErrorIs(t, conn.Raw(func(any) error { return nil }), sql.ErrConnDone)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestSchemaContainerRejectsChangedIdentity(t *testing.T) {
	c, _, mock, cleanup := newSchemaCheck(t)
	defer cleanup()
	expectSchemaSession(mock, 1, "CDB$ROOT")
	mock.ExpectQuery("SELECT name FROM v\\$containers").WithArgs(int64(3)).WillReturnRows(sqlmock.NewRows([]string{"NAME"}).AddRow("PDB1"))
	mock.ExpectExec(regexp.QuoteMeta(schemaSwitchContainerSQL("PDB1"))).WillReturnResult(sqlmock.NewResult(0, 0))
	expectSchemaSession(mock, 4, "PDB1")
	expectSchemaRestore(mock)
	err := c.withSchemaContainer(context.Background(), 3, func() error {
		t.Fatal("must not collect from a replacement PDB")
		return nil
	})
	require.ErrorContains(t, err, "expected 3, got 4")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestSchemaLegacyColumnValuesUseCorrectContainer(t *testing.T) {
	for _, version := range []string{"12.2.0.1.0", "19.0.0.0.0", "21.3.0.0.0"} {
		t.Run(version, func(t *testing.T) {
			c, _, mock, cleanup := newSchemaCheck(t)
			defer cleanup()
			c.dbVersion = version
			columns := make(map[columnKey]struct{})
			details := make(map[tableKey]*tableDetails)
			for _, id := range []int64{3, 4} {
				key := tableKey{conID: id, owner: "APP", table: "T"}
				columns[columnKey{tableKey: key, column: "C"}] = struct{}{}
				details[key] = &tableDetails{Indexes: []*indexInfo{{Name: "IDX", Columns: []indexKeyPart{{Column: "C"}, {Column: "SYS_NC00002$"}}}}}
				expectSchemaSwitch(mock, id, "PDB")
				mock.ExpectQuery(`(?s)SELECT TO_NUMBER.*c\.data_default.*FROM dba_tab_cols`).WithArgs(schemaColumnArgs(id, "APP", "T", "C", "SYS_NC00002$")...).WillReturnRows(
					sqlmock.NewRows([]string{"CON_ID", "OWNER", "TABLE_NAME", "COLUMN_NAME", "EXPRESSION_COLUMN", "DATA_DEFAULT"}).
						AddRow(id, "APP", "T", "C", "NO", "'DEFAULT'").AddRow(id, "APP", "T", "SYS_NC00002$", "YES", "UPPER(C)"))
				expectSchemaRestore(mock)
			}
			c.enrichSchemaColumnValues(context.Background(), details, columns)
			for _, detail := range details {
				require.Equal(t, "'DEFAULT'", detail.ColumnDefaults["C"])
				require.Equal(t, []indexKeyPart{{Column: "C"}, {Expression: "UPPER(C)"}}, detail.Indexes[0].Columns)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestSchemaLegacyColumnValueFailureTruncatesOnlyItsContainer(t *testing.T) {
	c, _, mock, cleanup := newSchemaCheck(t)
	defer cleanup()
	c.dbVersion = "12.2.0.1.0"
	views := false
	c.config.Schemas.CollectViews = &views
	mock.ExpectQuery(regexp.QuoteMeta(containerNamesQuery)).WillReturnRows(
		sqlmock.NewRows([]string{"CON_ID", "NAME"}).AddRow(3, "PDB1").AddRow(4, "PDB2"))
	mock.ExpectQuery("cdb_users").WillReturnRows(
		sqlmock.NewRows([]string{"CON_ID", "USERNAME", "USER_ID"}).AddRow(3, "APP", 104).AddRow(4, "APP", 104))
	for _, id := range []int64{3, 4} {
		key := tableKey{conID: id, owner: "APP", table: "ORDERS"}
		mock.ExpectQuery("SELECT con_id, owner, table_name").WillReturnRows(identityRows(key))
		mock.ExpectQuery("FROM cdb_constraints").WillReturnRows(emptyConstraintRows())
		expectSchemaHydrationRows(mock, []tableKey{key}, nil)
		for _, view := range []string{"cdb_mviews", "cdb_tab_comments", "cdb_col_comments", "cdb_indexes"} {
			mock.ExpectQuery("FROM " + view).WillReturnRows(sqlmock.NewRows([]string{"UNUSED"}))
		}
		expectSchemaSession(mock, id, "PDB")
		query := mock.ExpectQuery("FROM dba_tab_cols")
		if id == 3 {
			query.WillReturnError(errors.New("column defaults unavailable"))
		} else {
			query.WillReturnRows(sqlmock.NewRows([]string{"CON_ID", "OWNER", "TABLE_NAME", "COLUMN_NAME", "EXPRESSION_COLUMN", "DATA_DEFAULT"}).
				AddRow(id, "APP", "ORDERS", "C1", "NO", "42"))
		}
		expectSchemaContainerAvailable(mock, id)
	}
	var events []schemaEvent
	c.schemaEmitter = func(payload []byte) {
		var event schemaEvent
		require.NoError(t, json.Unmarshal(payload, &event))
		events = append(events, event)
	}
	require.NoError(t, c.SchemaCollection())
	require.NoError(t, mock.ExpectationsWereMet())
	require.Len(t, events, 2)
	for _, event := range events {
		require.Equal(t, 1, event.CollectionPayloadsCount)
		require.Equal(t, event.Metadata[0].ID == "3", event.Truncated)
	}
	require.Equal(t, "3", events[0].Metadata[0].ID)
	require.Empty(t, events[0].Metadata[0].Schemas[0].Tables[0].Columns[0].Default)
	require.Equal(t, "4", events[1].Metadata[0].ID)
	require.Equal(t, "42", events[1].Metadata[0].Schemas[0].Tables[0].Columns[0].Default)
}

func TestSchemaExpressionFailurePreservesIndexes(t *testing.T) {
	for _, version := range []string{"12.2.0.1.0", "23.0.0.0.0"} {
		t.Run(version, func(t *testing.T) {
			c, _, mock, cleanup := newSchemaCheck(t)
			defer cleanup()
			c.dbVersion = version
			key := tableKey{conID: 3, owner: "APP", table: "T"}
			mock.MatchExpectationsInOrder(false)
			mock.ExpectQuery("FROM cdb_indexes").WillReturnRows(sqlmock.NewRows([]string{"CON_ID", "TABLE_OWNER", "TABLE_NAME", "OWNER", "INDEX_NAME", "UNIQUENESS", "INDEX_TYPE", "COLUMN_NAME"}).
				AddRow(3, "APP", "T", "APP", "NORMAL", "NONUNIQUE", "NORMAL", "C").
				AddRow(3, "APP", "T", "APP", "FUNCTION", "NONUNIQUE", "FUNCTION-BASED NORMAL", "SYS_NC00002$"))
			if version == "12.2.0.1.0" {
				expectSchemaSession(mock, 3, "PDB1")
			}
			mock.ExpectQuery("tab_cols").WillReturnError(errors.New("ORA-00904: invalid identifier"))
			details := c.tableDetails(context.Background(), map[tableKey]struct{}{key: {}}, nil)
			require.Contains(t, details, key)
			require.Len(t, details[key].Indexes, 2)
			require.Equal(t, "C", details[key].Indexes[0].Columns[0].Column)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
	require.NotContains(t, indexesQuery, "tab_cols")
	require.NotContains(t, indexesQuery, "data_default")
}

func TestSchemaIndexExpressionsPreserveOrdinaryHiddenColumns(t *testing.T) {
	for _, version := range []string{"12.2.0.1.0", "23.0.0.0.0"} {
		t.Run(version, func(t *testing.T) {
			c, _, mock, cleanup := newSchemaCheck(t)
			defer cleanup()
			c.dbVersion = version
			key := tableKey{conID: 3, owner: "APP", table: "T"}
			details := map[tableKey]*tableDetails{key: {Indexes: []*indexInfo{
				{Name: "OID_PK", Type: "NORMAL", Columns: []indexKeyPart{{Column: "SYS_NC_OID$"}}},
				{Name: "MIXED", Type: "FUNCTION-BASED NORMAL", Columns: []indexKeyPart{
					{Column: "SYS_NC_OID$"}, {Column: "SYS_NC00002$"}, {Column: "SYS_NC_USER"},
				}},
			}}}
			columns := map[columnKey]struct{}{{tableKey: key, column: "SYS_NC_USER"}: {}}
			if version == "12.2.0.1.0" {
				expectSchemaSession(mock, 3, "PDB1")
				mock.ExpectQuery(regexp.QuoteMeta("CASE WHEN " + schemaIndexExpressionColumn + " THEN 'YES' ELSE 'NO' END")).
					WillReturnRows(sqlmock.NewRows([]string{"CON_ID", "OWNER", "TABLE_NAME", "COLUMN_NAME", "EXPRESSION_COLUMN", "DATA_DEFAULT"}).
						AddRow(3, "APP", "T", "SYS_NC_OID$", "NO", "SYS_OP_GUID()").
						AddRow(3, "APP", "T", "SYS_NC00002$", "YES", "UPPER(C)").
						AddRow(3, "APP", "T", "SYS_NC_USER", "NO", "42"))
			} else {
				mock.ExpectQuery(regexp.QuoteMeta("AND " + schemaIndexExpressionColumn)).
					WillReturnRows(sqlmock.NewRows([]string{"CON_ID", "OWNER", "TABLE_NAME", "COLUMN_NAME", "DATA_DEFAULT"}).
						AddRow(3, "APP", "T", "SYS_NC00002$", "UPPER(C)"))
			}
			c.enrichSchemaColumnValues(context.Background(), details, columns)
			require.Equal(t, []indexKeyPart{{Column: "SYS_NC_OID$"}}, details[key].Indexes[0].Columns)
			require.Equal(t, []indexKeyPart{{Column: "SYS_NC_OID$"}, {Expression: "UPPER(C)"}, {Column: "SYS_NC_USER"}}, details[key].Indexes[1].Columns)
			if version == "12.2.0.1.0" {
				require.Equal(t, "42", details[key].ColumnDefaults["SYS_NC_USER"])
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestSchemaContainerNameIsQuoted(t *testing.T) {
	require.Equal(t, `ALTER SESSION SET CONTAINER = "PDB""1"`, schemaSwitchContainerSQL(`PDB"1`))
}

func TestSchemaLocalColumnValuesKeepStableBoundSQL(t *testing.T) {
	build := func(id int64, owner, table, column string) schemaSQL {
		keys := map[columnKey]struct{}{{tableKey: tableKey{conID: id, owner: owner, table: table}, column: column}: {}}
		filters := columnFilterChunks(keys, schemaObjectColumns{conID: schemaCurrentContainerID, owner: "c.owner", name: "c.table_name"}, "c.column_name")
		require.Len(t, filters, 1)
		return filters[0]
	}
	first := build(3, "APP", "T1", "COL1")
	second := build(4, "O'WNER", "T'2", "C'OL2")
	require.Equal(t, first.text, second.text)
	require.NotContains(t, second.text, "O'WNER")
	require.NotContains(t, second.text, "T'2")
	require.NotContains(t, second.text, "C'OL2")
	require.Equal(t, sql.Named("col0con", int64(4)), second.args[0])
	require.Equal(t, sql.Named("col0owner", "O'WNER"), second.args[1])
	require.Equal(t, sql.Named("col0table", "T'2"), second.args[2])
	require.Equal(t, sql.Named("col0name0", sql.NullString{String: "C'OL2", Valid: true}), second.args[3])
	for _, arg := range second.args[4:] {
		require.Equal(t, sql.NullString{}, arg.(sql.NamedArg).Value)
	}
}

func TestSchemaSparseDefaultsPreserveNullVirtualAndHiddenColumns(t *testing.T) {
	for _, version := range []string{"12.2.0.1.0", "19.0.0.0.0", "21.3.0.0.0", "23.0.0.0.0"} {
		t.Run(version, func(t *testing.T) {
			c, _, mock, cleanup := newSchemaCheck(t)
			defer cleanup()
			c.dbVersion = version
			key := tableKey{conID: 3, owner: "APP", table: "T"}
			columns := make(map[columnKey]struct{})
			for _, name := range []string{"DEFAULT_NULL", "LONG_DEFAULT", "NO_DEFAULT", "SYS_NC_USER", "VIRTUAL_VALUE"} {
				columns[columnKey{tableKey: key, column: name}] = struct{}{}
			}
			longDefault := strings.Repeat("界", 4001)
			for _, view := range []string{"cdb_blockchain_tables", "cdb_immutable_tables", "cdb_mviews", "cdb_tab_comments", "cdb_col_comments"} {
				if (view == "cdb_blockchain_tables" && isDbVersionLessThan(&c, "19.10")) || (view == "cdb_immutable_tables" && isDbVersionLessThan(&c, "19.11")) {
					continue
				}
				mock.ExpectQuery("FROM " + view).WillReturnRows(sqlmock.NewRows([]string{"UNUSED"}))
			}
			if version == "23.0.0.0.0" {
				mock.ExpectQuery(`(?s)FROM cdb_tab_cols c WHERE .*AND c.default_length > 0$`).
					WithArgs(schemaColumnArgs(3, "APP", "T", "DEFAULT_NULL", "LONG_DEFAULT", "NO_DEFAULT", "SYS_NC_USER", "VIRTUAL_VALUE")...).
					WillReturnRows(sqlmock.NewRows([]string{"CON_ID", "OWNER", "TABLE_NAME", "COLUMN_NAME", "DATA_DEFAULT"}).
						AddRow(3, "APP", "T", "DEFAULT_NULL", "NULL").
						AddRow(3, "APP", "T", "LONG_DEFAULT", longDefault).
						AddRow(3, "APP", "T", "SYS_NC_USER", "42").
						AddRow(3, "APP", "T", "VIRTUAL_VALUE", "ID * 2"))
			}
			mock.ExpectQuery("FROM cdb_indexes").WithArgs(schemaObjectArgs(3, "APP", "T")...).WillReturnRows(
				sqlmock.NewRows([]string{"CON_ID", "TABLE_OWNER", "TABLE_NAME", "INDEX_OWNER", "INDEX_NAME", "UNIQUENESS", "INDEX_TYPE", "COLUMN_NAME"}).
					AddRow(3, "APP", "T", "APP", "A_OID", "UNIQUE", "NORMAL", "SYS_NC_OID$").
					AddRow(3, "APP", "T", "APP", "B_FUNCTION", "NONUNIQUE", "FUNCTION-BASED NORMAL", "SYS_NC00002$").
					AddRow(3, "APP", "T", "APP", "C_USER", "NONUNIQUE", "NORMAL", "SYS_NC_USER"))
			if version == "23.0.0.0.0" {
				mock.ExpectQuery(`(?s)FROM cdb_tab_cols.*AND c.default_length > 0 AND ` + regexp.QuoteMeta(schemaIndexExpressionColumn)).
					WithArgs(schemaColumnArgs(3, "APP", "T", "SYS_NC00002$", "SYS_NC_OID$", "SYS_NC_USER")...).
					WillReturnRows(sqlmock.NewRows([]string{"CON_ID", "OWNER", "TABLE_NAME", "COLUMN_NAME", "DATA_DEFAULT"}).
						AddRow(3, "APP", "T", "SYS_NC00002$", "UPPER(ID)"))
			} else {
				expectSchemaSession(mock, 3, "APP_PDB")
				mock.ExpectQuery(`(?s)` + regexp.QuoteMeta("CASE WHEN "+schemaIndexExpressionColumn+" THEN 'YES' ELSE 'NO' END") + `.*FROM dba_tab_cols.*AND c.default_length > 0$`).
					WithArgs(schemaColumnArgs(3, "APP", "T", "DEFAULT_NULL", "LONG_DEFAULT", "NO_DEFAULT", "SYS_NC00002$", "SYS_NC_OID$", "SYS_NC_USER", "VIRTUAL_VALUE")...).
					WillReturnRows(sqlmock.NewRows([]string{"CON_ID", "OWNER", "TABLE_NAME", "COLUMN_NAME", "EXPRESSION_COLUMN", "DATA_DEFAULT"}).
						AddRow(3, "APP", "T", "DEFAULT_NULL", "NO", "NULL").
						AddRow(3, "APP", "T", "LONG_DEFAULT", "NO", longDefault).
						AddRow(3, "APP", "T", "SYS_NC00002$", "YES", "UPPER(ID)").
						AddRow(3, "APP", "T", "SYS_NC_OID$", "NO", "SYS_OP_GUID()").
						AddRow(3, "APP", "T", "SYS_NC_USER", "NO", "42").
						AddRow(3, "APP", "T", "VIRTUAL_VALUE", "NO", "ID * 2"))
			}
			for _, view := range []string{"cdb_external_tables", "cdb_part_tables"} {
				mock.ExpectQuery("FROM " + view).WillReturnRows(sqlmock.NewRows([]string{"UNUSED"}))
			}
			details := c.tableDetailsForPage(context.Background(), map[tableKey]struct{}{key: {}}, columns)
			require.NoError(t, mock.ExpectationsWereMet())
			require.NotNil(t, details[key])
			require.Equal(t, "NULL", details[key].ColumnDefaults["DEFAULT_NULL"])
			require.Equal(t, strings.Repeat("界", 4000), details[key].ColumnDefaults["LONG_DEFAULT"])
			require.Equal(t, "42", details[key].ColumnDefaults["SYS_NC_USER"])
			require.Equal(t, "ID * 2", details[key].ColumnDefaults["VIRTUAL_VALUE"])
			require.NotContains(t, details[key].ColumnDefaults, "NO_DEFAULT")
			require.NotContains(t, details[key].ColumnDefaults, "SYS_NC_OID$")
			require.Len(t, details[key].Indexes, 3)
			require.Equal(t, []indexKeyPart{{Column: "SYS_NC_OID$"}}, details[key].Indexes[0].Columns)
			require.Equal(t, []indexKeyPart{{Expression: "UPPER(ID)"}}, details[key].Indexes[1].Columns)
			require.Equal(t, []indexKeyPart{{Column: "SYS_NC_USER"}}, details[key].Indexes[2].Columns)
		})
	}
}
