// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! MySQL scan engine.

use std::collections::HashMap;
use std::time::Duration;

use anyhow::{Context, Result, bail};
use mysql::prelude::Queryable;
use mysql::{Column, Conn, Error, OptsBuilder, Row, SslOpts, Value};

use crate::backend::{ScanData, ScanEngine, ScannedColumn};
use crate::config::{Connection, SslMode, SubTask};

mod text;

use text::{cell, data_type};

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
        // WARNING: scanning stays read-only because:
        // 1. Each query gets its own connection.
        // 2. The session is read-only (`SET SESSION TRANSACTION READ ONLY`).
        // 3. The query runs as one prepared statement (`prep`/`exec`); the crate negotiates
        //    CLIENT_MULTI_STATEMENTS, so `query*` would run piggy-backed statements.
        let mut conn = connect(sub_task)?;
        let stmt = conn
            .prep(sub_task.query.as_str())
            .map_err(map_error)
            .context("preparing mysql query")?;
        let rows: Vec<Row> = conn
            .exec(&stmt, ())
            .map_err(map_error)
            .context("running mysql query")?;
        let rows = rows
            .into_iter()
            .map(|mut row| {
                (0..row.len())
                    // Each index is taken once, so `take` always returns Some; NULL is never used.
                    .map(|i| row.take(i).unwrap_or(Value::NULL))
                    .collect()
            })
            .collect();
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

/// The error reported for a failed mysql call.
// shortcut: passes the driver error through, server message included; scrub it before release.
fn map_error(err: Error) -> anyhow::Error {
    anyhow::Error::new(err)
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
    fn server_errors_keep_the_server_message() {
        // The server echoes part of the query back.
        let syntax = server_error(
            1064,
            "42000",
            "You have an error in your SQL syntax; check the manual that corresponds to your \
             MySQL server version for the right syntax to use near 'DELETE FROM accounts' at line 1",
        );
        assert_eq!(
            report(syntax, "preparing mysql query"),
            "preparing mysql query: MySqlError { ERROR 1064 (42000): You have an error in your SQL \
             syntax; check the manual that corresponds to your MySQL server version for the right \
             syntax to use near 'DELETE FROM accounts' at line 1 }"
        );
        let timeout = server_error(
            3024,
            "HY000",
            "Query execution was interrupted, maximum statement execution time exceeded",
        );
        assert_eq!(
            report(timeout, "running mysql query"),
            "running mysql query: MySqlError { ERROR 3024 (HY000): Query execution was \
             interrupted, maximum statement execution time exceeded }"
        );
    }

    #[test]
    fn client_errors_keep_the_driver_message() {
        assert_eq!(
            report(
                Error::DriverError(DriverError::ConnectTimeout),
                "connecting to mysql"
            ),
            "connecting to mysql: DriverError { Could not connect: connection timeout }"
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
            format!(
                "connecting to mysql: DriverError {{ Could not connect to address \
                 `127.0.0.1:{port}': Connection refused (os error 111) }}"
            )
        );
    }

    #[test]
    fn rows_keep_scanned_columns_only() {
        use mysql::consts::ColumnType::*;
        let columns = [
            Column::new(MYSQL_TYPE_VAR_STRING).with_name(b"owner"),
            Column::new(MYSQL_TYPE_DATE).with_name(b"created"),
            Column::new(MYSQL_TYPE_LONG).with_name(b"id"),
        ];
        let rows = vec![
            vec![
                Value::Bytes(b"owner_1".to_vec()),
                Value::Date(2026, 1, 1, 0, 0, 0, 0),
                Value::Int(1),
            ],
            vec![Value::NULL, Value::NULL, Value::Int(2)],
        ];

        let data = rows_to_scan_data(&columns, rows);

        let scanned: Vec<(&str, &str)> = data
            .scanned_columns
            .iter()
            .map(|c| (c.name.as_str(), c.data_type.as_str()))
            .collect();
        assert_eq!(scanned, [("owner", "varchar"), ("id", "int")]);
        let text = |s: &str| Some(s.to_string());
        assert_eq!(
            data.rows,
            [vec![text("owner_1"), text("1")], vec![None, text("2")]]
        );
    }
}
