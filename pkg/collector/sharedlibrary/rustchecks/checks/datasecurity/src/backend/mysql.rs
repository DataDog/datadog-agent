// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! MySQL scan engine.

use std::collections::HashMap;
use std::time::Duration;

use anyhow::{Context, Result, bail};
use mysql::consts::{ColumnFlags, ColumnType};
use mysql::prelude::Queryable;
use mysql::{Column, Conn, Error, OptsBuilder, Row, SslOpts, Value};

use crate::backend::{ScanData, ScanEngine, ScannedColumn};
use crate::config::{Connection, SslMode, SubTask};

mod error;

use error::MysqlError;

const DEFAULT_PORT: u16 = 3306;

/// Upper bound of the TCP connect timeout.
const MAX_CONNECT_TIMEOUT: Duration = Duration::from_secs(10);

/// Added to the client read and write timeouts, so the server's statement timeout fires first
/// and is the one reported.
const CLIENT_TIMEOUT_MARGIN: Duration = Duration::from_secs(5);

pub struct MysqlEngine;
pub const ENGINE: MysqlEngine = MysqlEngine;

impl ScanEngine for MysqlEngine {
    fn name(&self) -> &'static str {
        "mysql"
    }

    fn fetch_data(&self, sub_task: &SubTask) -> Result<ScanData> {
        // Scanning stays read-only because both hold: one connection per query, read-only for the
        // whole session (`START TRANSACTION READ ONLY` is not enough: DDL commits it), and one
        // statement via `prep`/`exec` (`query*` would run piggy-backed statements; clippy refuses
        // it).
        let mut conn = connect(sub_task)?;
        let stmt = conn
            .prep(sub_task.query.as_str())
            .map_err(map_error)
            .context("preparing mysql query")?;
        let rows: Vec<Row> = conn
            .exec(&stmt, ())
            .map_err(map_error)
            .context("running mysql query")?;
        let rows = rows.into_iter().map(Row::unwrap).collect();
        Ok(rows_to_scan_data(&stmt.columns(), rows))
    }
}

/// Opens a mysql connection for the sub task and sets up its session.
fn connect(sub_task: &SubTask) -> Result<Conn> {
    let mut conn = Conn::new(connection_opts(sub_task)?)
        .map_err(map_error)
        .context("connecting to mysql")?;
    for statement in init_statements(sub_task.timeout) {
        conn.exec_drop(statement, ())
            .map_err(map_error)
            .context("setting up the mysql session")?;
    }
    Ok(conn)
}

/// Options to reach the sub task's database over TCP, with bounded client timeouts.
fn connection_opts(sub_task: &SubTask) -> Result<OptsBuilder> {
    let conn = &sub_task.connection;
    if conn.host.is_empty() {
        bail!("mysql connection host is required");
    }
    let client_timeout = sub_task.timeout + CLIENT_TIMEOUT_MARGIN;
    Ok(OptsBuilder::new()
        .ip_or_hostname(Some(conn.host.as_str()))
        .tcp_port(conn.port.unwrap_or(DEFAULT_PORT))
        .db_name(Some(conn.dbname.as_str()))
        .user(Some(conn.username.as_str()))
        .pass(Some(conn.password.as_str()))
        // Stay on the configured TCP endpoint instead of switching to `@@socket`.
        .prefer_socket(false)
        .tcp_connect_timeout(Some(sub_task.timeout.min(MAX_CONNECT_TIMEOUT)))
        .read_timeout(Some(client_timeout))
        .write_timeout(Some(client_timeout))
        // Shown in `performance_schema.session_connect_attrs`.
        .connect_attrs(Some(HashMap::from([(
            "program_name",
            conn.application_name.as_str(),
        )])))
        .ssl_opts(ssl_opts(conn)?))
}

/// Session setup run after connecting: read-only, and the server stops a SELECT after `timeout`.
fn init_statements(timeout: Duration) -> Vec<String> {
    vec![
        "SET SESSION TRANSACTION READ ONLY".to_string(),
        format!("SET SESSION max_execution_time = {}", timeout.as_millis()),
    ]
}

/// The error reported for a failed mysql call: codes and fixed text only.
fn map_error(err: Error) -> anyhow::Error {
    anyhow::Error::new(MysqlError::from(err))
}

/// TLS options for the connection's `ssl` mode.
// shortcut: no TLS yet, modes that ask for it fail the sub task; add TLS before release.
fn ssl_opts(conn: &Connection) -> Result<Option<SslOpts>> {
    match conn.ssl {
        SslMode::Disable | SslMode::Allow => Ok(None),
        mode => bail!("TLS not supported for mysql (ssl: {mode:?})"),
    }
}

/// Turns query rows into scanned columns plus one `ScanRow` per result row.
/// Empty results still report column metadata from the statement.
fn rows_to_scan_data(columns: &[Column], rows: Vec<Vec<Value>>) -> ScanData {
    let (indices, scanned_columns) = scanned_columns(columns);
    let rows = rows
        .into_iter()
        .map(|values| {
            indices
                .iter()
                .map(|&i| values.get(i).and_then(cell))
                .collect()
        })
        .collect();
    ScanData {
        scanned_columns,
        rows,
    }
}

fn scanned_columns(columns: &[Column]) -> (Vec<usize>, Vec<ScannedColumn>) {
    let mut indices = Vec::new();
    let mut scanned_columns = Vec::new();
    for (i, column) in columns.iter().enumerate() {
        let Some(data_type) = data_type(column) else {
            continue;
        };
        indices.push(i);
        scanned_columns.push(ScannedColumn {
            name: column.name_str().into_owned(),
            data_type: data_type.to_string(),
        });
    }
    (indices, scanned_columns)
}

/// SQL type name of a scannable column, from its wire type; `None` for unsupported types.
/// Binary strings and blobs share the wire types of character strings and are read the same way.
fn data_type(column: &Column) -> Option<&'static str> {
    use ColumnType::*;
    // The server sends `enum` and `set` columns as strings with a flag.
    if column
        .flags()
        .intersects(ColumnFlags::ENUM_FLAG | ColumnFlags::SET_FLAG)
    {
        return None;
    }
    let name = match column.column_type() {
        MYSQL_TYPE_TINY => "tinyint",
        MYSQL_TYPE_SHORT => "smallint",
        MYSQL_TYPE_INT24 => "mediumint",
        MYSQL_TYPE_LONG => "int",
        MYSQL_TYPE_LONGLONG => "bigint",
        MYSQL_TYPE_FLOAT => "float",
        MYSQL_TYPE_DOUBLE => "double",
        MYSQL_TYPE_JSON => "json",
        MYSQL_TYPE_VARCHAR | MYSQL_TYPE_VAR_STRING => "varchar",
        MYSQL_TYPE_STRING => "char",
        MYSQL_TYPE_TINY_BLOB | MYSQL_TYPE_MEDIUM_BLOB | MYSQL_TYPE_LONG_BLOB | MYSQL_TYPE_BLOB => {
            "text"
        }
        _ => return None,
    };
    Some(name)
}

/// Reads a binary-protocol value as text (`None` when the value is NULL).
fn cell(value: &Value) -> Option<String> {
    let text = match *value {
        Value::NULL => return None,
        // Invalid UTF-8 is replaced.
        Value::Bytes(ref bytes) => String::from_utf8_lossy(bytes).into_owned(),
        Value::Int(v) => v.to_string(),
        Value::UInt(v) => v.to_string(),
        Value::Float(v) => v.to_string(),
        Value::Double(v) => v.to_string(),
        // Only temporal columns return these, and they are not scanned.
        Value::Date(..) | Value::Time(..) => return None,
    };
    Some(text)
}

#[cfg(test)]
mod tests {
    use std::net::TcpListener;

    use mysql::{DriverError, MySqlError, Opts};

    use super::*;

    fn sub_task(timeout: Duration) -> SubTask {
        SubTask {
            connection: Connection {
                host: "db.local".to_string(),
                application_name: "datadog-agent".to_string(),
                ..Default::default()
            },
            timeout,
            ..Default::default()
        }
    }

    #[test]
    fn connection_opts_bound_the_client_timeouts() {
        let opts = Opts::from(connection_opts(&sub_task(Duration::from_secs(30))).unwrap());
        assert_eq!(opts.get_ip_or_hostname(), "db.local");
        assert_eq!(opts.get_tcp_port(), DEFAULT_PORT);
        assert!(!opts.get_prefer_socket());
        assert_eq!(opts.get_tcp_connect_timeout(), Some(MAX_CONNECT_TIMEOUT));
        assert_eq!(opts.get_read_timeout(), Some(&Duration::from_secs(35)));
        assert_eq!(opts.get_write_timeout(), Some(&Duration::from_secs(35)));
        assert_eq!(
            opts.get_connect_attrs(),
            Some(&HashMap::from([(
                "program_name".to_string(),
                "datadog-agent".to_string()
            )]))
        );

        let opts = Opts::from(connection_opts(&sub_task(Duration::from_secs(2))).unwrap());
        assert_eq!(opts.get_tcp_connect_timeout(), Some(Duration::from_secs(2)));
    }

    #[test]
    fn connection_opts_require_a_host() {
        let mut sub_task = sub_task(Duration::from_secs(30));
        sub_task.connection.host.clear();
        assert_eq!(
            connection_opts(&sub_task).err().unwrap().to_string(),
            "mysql connection host is required"
        );
    }

    #[test]
    fn init_statements_set_read_only_and_the_statement_timeout() {
        assert_eq!(
            init_statements(Duration::from_secs(30)),
            [
                "SET SESSION TRANSACTION READ ONLY",
                "SET SESSION max_execution_time = 30000",
            ]
        );
    }

    #[test]
    fn ssl_modes_without_tls_only() {
        let connection = |ssl| Connection {
            ssl,
            ..Default::default()
        };
        for mode in [SslMode::Disable, SslMode::Allow] {
            assert!(ssl_opts(&connection(mode)).unwrap().is_none(), "{mode:?}");
        }
        for mode in [
            SslMode::Prefer,
            SslMode::Require,
            SslMode::VerifyCa,
            SslMode::VerifyFull,
        ] {
            assert!(ssl_opts(&connection(mode)).is_err(), "{mode:?}");
        }
    }

    /// What a failed sub task reports for `err`, as the check formats it.
    fn report(err: Error, context: &'static str) -> String {
        format!("{:#}", map_error(err).context(context))
    }

    fn server_error(code: u16, state: &str, message: &str) -> Error {
        Error::MySqlError(MySqlError {
            code,
            state: state.to_string(),
            message: message.to_string(),
        })
    }

    #[test]
    fn server_errors_keep_only_the_code() {
        // The server's message echoes part of the query back.
        let syntax = server_error(
            1064,
            "42000",
            "You have an error in your SQL syntax; check the manual that corresponds to your \
             MySQL server version for the right syntax to use near 'DELETE FROM accounts' at line 1",
        );
        assert_eq!(
            report(syntax, "preparing mysql query"),
            "preparing mysql query: mysql server error: ERROR 1064 (42000) - invalid query (syntax \
             error)"
        );
        let timeout = server_error(
            3024,
            "HY000",
            "Query execution was interrupted, maximum statement execution time exceeded",
        );
        assert_eq!(
            report(timeout, "running mysql query"),
            "running mysql query: mysql server error: ERROR 3024 (HY000) - query canceled \
             (statement timeout)"
        );
        let read_only = server_error(
            1792,
            "25006",
            "Cannot execute statement in a READ ONLY transaction.",
        );
        assert_eq!(
            report(read_only, "running mysql query"),
            "running mysql query: mysql server error: ERROR 1792 (25006) - write attempted in a \
             read-only transaction"
        );
    }

    #[test]
    fn client_errors_keep_only_the_kind() {
        assert_eq!(
            report(
                Error::DriverError(DriverError::ConnectTimeout),
                "connecting to mysql"
            ),
            "connecting to mysql: mysql client error: timeout waiting for server"
        );
        // A port nothing listens on.
        let port = TcpListener::bind("127.0.0.1:0")
            .unwrap()
            .local_addr()
            .unwrap()
            .port();
        let mut sub_task = sub_task(Duration::from_secs(5));
        sub_task.connection.host = "127.0.0.1".to_string();
        sub_task.connection.port = Some(port);
        assert_eq!(
            format!("{:#}", connect(&sub_task).err().unwrap()),
            "connecting to mysql: mysql client error: connection failure"
        );
    }

    const UTF8MB4: u16 = 255;
    const BINARY: u16 = 63;

    fn column(ty: ColumnType, character_set: u16) -> Column {
        Column::new(ty)
            .with_name(b"c")
            .with_character_set(character_set)
    }

    /// Data type reported for `column`, and the text of `value` read from it.
    fn scan(column: Column, value: Value) -> (String, Option<String>) {
        let data = rows_to_scan_data(&[column], vec![vec![value]]);
        assert_eq!(data.scanned_columns.len(), 1, "column skipped");
        (
            data.scanned_columns[0].data_type.clone(),
            data.rows[0][0].clone(),
        )
    }

    fn expect(column: Column, value: Value, data_type: &str, text: &str) {
        assert_eq!(
            scan(column, value),
            (data_type.to_string(), Some(text.to_string()))
        );
    }

    #[test]
    fn reads_strings_by_wire_type() {
        use ColumnType::*;
        let bytes = |s: &[u8]| Value::Bytes(s.to_vec());
        let cases = [
            (MYSQL_TYPE_VAR_STRING, "varchar"),
            (MYSQL_TYPE_VARCHAR, "varchar"),
            (MYSQL_TYPE_STRING, "char"),
            (MYSQL_TYPE_TINY_BLOB, "text"),
            (MYSQL_TYPE_BLOB, "text"),
            (MYSQL_TYPE_MEDIUM_BLOB, "text"),
            (MYSQL_TYPE_LONG_BLOB, "text"),
        ];
        for (ty, data_type) in cases {
            expect(column(ty, UTF8MB4), bytes(b"owner_1"), data_type, "owner_1");
            // Binary strings and blobs: invalid UTF-8 is replaced.
            expect(column(ty, BINARY), bytes(b"\xffa"), data_type, "\u{fffd}a");
        }
    }

    #[test]
    fn reads_numeric_and_json_types() {
        use ColumnType::*;
        let cases = [
            (MYSQL_TYPE_TINY, Value::Int(-1), "tinyint", "-1"),
            (MYSQL_TYPE_SHORT, Value::Int(300), "smallint", "300"),
            (MYSQL_TYPE_INT24, Value::Int(70000), "mediumint", "70000"),
            (MYSQL_TYPE_LONG, Value::Int(7), "int", "7"),
            (
                MYSQL_TYPE_LONGLONG,
                Value::UInt(u64::MAX),
                "bigint",
                "18446744073709551615",
            ),
            (MYSQL_TYPE_FLOAT, Value::Float(1.5), "float", "1.5"),
            (MYSQL_TYPE_DOUBLE, Value::Double(-0.25), "double", "-0.25"),
            (
                MYSQL_TYPE_JSON,
                Value::Bytes(br#"{"email":"a@b.io"}"#.to_vec()),
                "json",
                r#"{"email":"a@b.io"}"#,
            ),
        ];
        for (ty, value, data_type, text) in cases {
            expect(column(ty, BINARY), value, data_type, text);
        }
    }

    #[test]
    fn skips_unsupported_types_and_keeps_nulls() {
        use ColumnType::*;
        let skipped = [
            MYSQL_TYPE_DECIMAL,
            MYSQL_TYPE_NEWDECIMAL,
            MYSQL_TYPE_YEAR,
            MYSQL_TYPE_DATE,
            MYSQL_TYPE_NEWDATE,
            MYSQL_TYPE_TIME,
            MYSQL_TYPE_TIME2,
            MYSQL_TYPE_DATETIME,
            MYSQL_TYPE_DATETIME2,
            MYSQL_TYPE_TIMESTAMP,
            MYSQL_TYPE_TIMESTAMP2,
            MYSQL_TYPE_ENUM,
            MYSQL_TYPE_SET,
            MYSQL_TYPE_BIT,
            MYSQL_TYPE_GEOMETRY,
        ];
        let mut columns: Vec<Column> = skipped.iter().map(|&ty| column(ty, BINARY)).collect();
        // `enum` and `set` as the server sends them: strings with a flag.
        for flag in [ColumnFlags::ENUM_FLAG, ColumnFlags::SET_FLAG] {
            columns.push(column(MYSQL_TYPE_STRING, UTF8MB4).with_flags(flag));
        }
        columns.push(column(MYSQL_TYPE_VAR_STRING, UTF8MB4));

        let data = rows_to_scan_data(&columns, vec![vec![Value::NULL; columns.len()]]);

        let types: Vec<&str> = data
            .scanned_columns
            .iter()
            .map(|c| c.data_type.as_str())
            .collect();
        assert_eq!(types, ["varchar"]);
        assert_eq!(data.rows, [vec![None]]);
    }
}
