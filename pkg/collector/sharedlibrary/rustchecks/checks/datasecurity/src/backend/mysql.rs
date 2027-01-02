// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! MySQL scan engine.

use std::future::Future;
use std::io;
use std::time::Duration;

use anyhow::{Context, Result, bail};
use mysql_async::prelude::Queryable;
use mysql_async::{Column, Conn, OptsBuilder, Row, Value};

use crate::backend::{ScanData, ScanEngine, ScannedColumn};
use crate::config::SubTask;

mod error;
mod text;
mod tls;

use error::MysqlError;
use text::{cell, data_type};

const DEFAULT_PORT: u16 = 3306;

/// Added to the client timeout of each statement, so the server's statement timeout fires first
/// and is the one reported.
const CLIENT_TIMEOUT_MARGIN: Duration = Duration::from_secs(5);

pub struct MysqlEngine;
pub const ENGINE: MysqlEngine = MysqlEngine;

impl ScanEngine for MysqlEngine {
    fn name(&self) -> &'static str {
        "mysql"
    }

    fn fetch_data(&self, sub_task: &SubTask) -> Result<ScanData> {
        tokio::runtime::Builder::new_current_thread()
            .enable_io()
            .enable_time()
            .build()
            .context("starting the mysql client runtime")?
            .block_on(fetch_data(sub_task))
    }
}

async fn fetch_data(sub_task: &SubTask) -> Result<ScanData> {
    let mut conn = connect(sub_task).await?;
    let result = query(&mut conn, sub_task).await;
    quit(conn, sub_task).await;
    result
}

/// Runs the sub task's query and returns its scanned columns and rows.
///
/// WARNING: scanning stays read-only because:
/// 1. Each query gets its own connection.
/// 2. The session is read-only (`SET SESSION TRANSACTION READ ONLY`).
/// 3. The query runs as one prepared statement (`prep`/`exec`); the crate negotiates
///    CLIENT_MULTI_STATEMENTS, so `query*` would run piggy-backed statements.
async fn query(conn: &mut Conn, sub_task: &SubTask) -> Result<ScanData> {
    let limit = sub_task.timeout + CLIENT_TIMEOUT_MARGIN;
    let stmt = bounded(limit, conn.prep(sub_task.query.as_str()))
        .await
        .map_err(MysqlError::from)
        .context("preparing mysql query")?;
    let rows: Vec<Row> = bounded(limit, conn.exec(&stmt, ()))
        .await
        .map_err(MysqlError::from)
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

/// Sends COM_QUIT, best effort: dropping the connection on the runtime that is about to stop
/// would close the socket without it.
async fn quit(conn: Conn, sub_task: &SubTask) {
    let _ = bounded(sub_task.timeout + CLIENT_TIMEOUT_MARGIN, conn.disconnect()).await;
}

/// Runs one client request; after `limit` it fails with a timed out I/O error.
async fn bounded<T>(
    limit: Duration,
    request: impl Future<Output = mysql_async::Result<T>>,
) -> mysql_async::Result<T> {
    tokio::time::timeout(limit, request)
        .await
        .unwrap_or_else(|_| Err(io::Error::from(io::ErrorKind::TimedOut).into()))
}

/// Opens a mysql connection for the sub task and sets up its session.
async fn connect(sub_task: &SubTask) -> Result<Conn> {
    let opts = connection_opts(sub_task)?;
    // Bounds the connection, handshake and authentication.
    let mut conn = bounded(sub_task.timeout, Conn::new(opts))
        .await
        .map_err(MysqlError::from)
        .context("connecting to mysql")?;
    let limit = sub_task.timeout + CLIENT_TIMEOUT_MARGIN;
    let version: Option<String> =
        match bounded(limit, conn.exec_first("SELECT VERSION()", ())).await {
            Ok(version) => version,
            Err(err) => {
                quit(conn, sub_task).await;
                return Err(MysqlError::from(err)).context("reading the mysql server version");
            }
        };
    let flavor = Flavor::from_version(version.as_deref().unwrap_or_default());
    for statement in init_statements(flavor, sub_task.timeout) {
        let result = bounded(
            sub_task.timeout + CLIENT_TIMEOUT_MARGIN,
            conn.exec_drop(statement, ()),
        )
        .await;
        if let Err(err) = result {
            quit(conn, sub_task).await;
            return Err(MysqlError::from(err)).context("setting up the mysql session");
        }
    }
    Ok(conn)
}

/// Options to reach the sub task's database over TCP.
fn connection_opts(sub_task: &SubTask) -> Result<OptsBuilder> {
    let conn = &sub_task.connection;
    if conn.host.is_empty() {
        bail!("mysql connection host is required");
    }
    Ok(OptsBuilder::default()
        .ip_or_hostname(conn.host.as_str())
        .tcp_port(conn.port.unwrap_or(DEFAULT_PORT))
        .db_name(Some(conn.dbname.as_str()))
        .user(Some(conn.username.as_str()))
        .pass(Some(conn.password.as_str()))
        // Stay on the configured TCP endpoint instead of switching to `@@socket`.
        .prefer_socket(false)
        // Shown in `performance_schema.session_connect_attrs`.
        .connect_attribute("program_name", conn.application_name.as_str())
        .ssl_opts(tls::ssl_opts(conn)?))
}

/// The server family, which decides the statement timeout variable.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Flavor {
    Mysql,
    Mariadb,
}

impl Flavor {
    /// From `SELECT VERSION()`, e.g. `8.4.3` or `11.4.4-MariaDB-ubu2404`.
    fn from_version(version: &str) -> Self {
        if version.contains("MariaDB") {
            Self::Mariadb
        } else {
            Self::Mysql
        }
    }
}

/// Session setup run after connecting: read-only, and the server stops a SELECT after `timeout`.
fn init_statements(flavor: Flavor, timeout: Duration) -> Vec<String> {
    let statement_timeout = match flavor {
        Flavor::Mysql => format!("SET SESSION max_execution_time = {}", timeout.as_millis()),
        // MariaDB has no `max_execution_time`; `max_statement_time` is in seconds.
        Flavor::Mariadb => format!("SET SESSION max_statement_time = {}", timeout.as_secs_f64()),
    };
    vec![
        "SET SESSION TRANSACTION READ ONLY".to_string(),
        statement_timeout,
    ]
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
    use std::collections::HashMap;
    use std::net::TcpListener;

    use mysql_async::{Error, Opts, ServerError};

    use super::*;
    use crate::config::{Connection, SslMode};

    fn sub_task(timeout: Duration) -> SubTask {
        SubTask {
            connection: Connection {
                host: "db.local".to_string(),
                application_name: "datadog-agent".to_string(),
                ssl: SslMode::Disable,
                ..Default::default()
            },
            timeout,
            ..Default::default()
        }
    }

    #[test]
    fn connection_opts_target_the_tcp_endpoint() {
        let opts = Opts::from(connection_opts(&sub_task(Duration::from_secs(30))).unwrap());
        assert_eq!(opts.ip_or_hostname(), "db.local");
        assert!(opts.resolved_ips().is_none());
        assert_eq!(opts.tcp_port(), DEFAULT_PORT);
        assert!(!opts.prefer_socket());
        assert_eq!(
            opts.connect_attributes(),
            Some(&HashMap::from([(
                "program_name".to_string(),
                "datadog-agent".to_string()
            )]))
        );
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
            init_statements(Flavor::Mysql, Duration::from_secs(30)),
            [
                "SET SESSION TRANSACTION READ ONLY",
                "SET SESSION max_execution_time = 30000",
            ]
        );
    }

    /// What a failed sub task reports for `err`, as the check formats it.
    fn report(err: Error, context: &'static str) -> String {
        format!(
            "{:#}",
            anyhow::Error::new(MysqlError::from(err)).context(context)
        )
    }

    fn server_error(code: u16, state: &str, message: &str) -> Error {
        Error::Server(ServerError {
            code,
            state: state.to_string(),
            message: message.to_string(),
        })
    }

    #[test]
    fn server_errors_keep_only_the_code() {
        // The server echoes part of the query back.
        let syntax = server_error(
            1064,
            "42000",
            "You have an error in your SQL syntax; check the manual that corresponds to your \
             MySQL server version for the right syntax to use near 'DELETE FROM accounts' at line 1",
        );
        let reported = report(syntax, "preparing mysql query");
        assert_eq!(
            reported,
            "preparing mysql query: mysql server error: ERROR 1064 (42000)"
        );
        assert!(!reported.contains("DELETE FROM accounts"));
        let timeout = server_error(
            3024,
            "HY000",
            "Query execution was interrupted, maximum statement execution time exceeded",
        );
        assert_eq!(
            report(timeout, "running mysql query"),
            "running mysql query: mysql server error: ERROR 3024 (HY000)"
        );
    }

    /// What `fetch_data` reports for a sub task on a local `port`.
    fn fetch_error(port: u16, timeout: Duration) -> String {
        let mut sub_task = sub_task(timeout);
        sub_task.connection.host = "127.0.0.1".to_string();
        sub_task.connection.port = Some(port);
        format!("{:#}", ENGINE.fetch_data(&sub_task).err().unwrap())
    }

    #[test]
    fn mariadb_sets_max_statement_time_in_seconds() {
        assert_eq!(
            init_statements(Flavor::Mariadb, Duration::from_secs(30)),
            [
                "SET SESSION TRANSACTION READ ONLY",
                "SET SESSION max_statement_time = 30",
            ]
        );
        assert_eq!(
            init_statements(Flavor::Mariadb, Duration::from_millis(1500))[1],
            "SET SESSION max_statement_time = 1.5"
        );
    }

    #[test]
    fn flavor_from_server_version() {
        for (version, flavor) in [
            ("8.4.13", Flavor::Mysql),
            // Percona Server and Aurora MySQL behave like MySQL.
            ("8.0.42-33", Flavor::Mysql),
            ("8.0.mysql_aurora.3.08.0", Flavor::Mysql),
            ("11.4.14-MariaDB-ubu2404", Flavor::Mariadb),
            ("5.5.5-10.11.6-MariaDB-log", Flavor::Mariadb),
            ("", Flavor::Mysql),
        ] {
            assert_eq!(Flavor::from_version(version), flavor, "{version}");
        }
    }

    #[test]
    fn server_that_never_answers_times_out() {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let port = listener.local_addr().unwrap().port();
        assert_eq!(
            fetch_error(port, Duration::from_millis(200)),
            "connecting to mysql: mysql client error: timeout waiting for server"
        );
    }

    #[test]
    fn closed_port_is_a_connection_failure() {
        let port = TcpListener::bind("127.0.0.1:0")
            .unwrap()
            .local_addr()
            .unwrap()
            .port();
        assert_eq!(
            fetch_error(port, Duration::from_secs(5)),
            "connecting to mysql: mysql client error: connection failure"
        );
    }

    #[test]
    fn rows_keep_scanned_columns_only() {
        use mysql_async::consts::ColumnType::*;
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
