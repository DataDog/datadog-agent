// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! MySQL scan engine.

use std::future::Future;
use std::time::Duration;

use anyhow::{Context, Result, bail};
use mysql_async::prelude::Queryable;
use mysql_async::{Column, Conn, OptsBuilder, Row, SslOpts, Value};

use crate::backend::{ScanData, ScanEngine, ScannedColumn};
use crate::config::{SslMode, SubTask};

mod error;
mod text;
mod tls;

use error::{ClientError, MysqlError};
use text::{cell, data_type};

const DEFAULT_PORT: u16 = 3306;

pub struct MysqlEngine;
pub const ENGINE: MysqlEngine = MysqlEngine;

impl ScanEngine for MysqlEngine {
    fn name(&self) -> &'static str {
        "mysql"
    }

    fn fetch_data(&self, sub_task: &SubTask) -> Result<ScanData> {
        // The client is async; each sub task runs it to completion on its own runtime.
        tokio::runtime::Builder::new_current_thread()
            .enable_io()
            .enable_time()
            .build()
            .context("starting the mysql client runtime")?
            .block_on(fetch_data(sub_task))
    }
}

async fn fetch_data(sub_task: &SubTask) -> Result<ScanData> {
    // WARNING: scanning stays read-only because:
    // 1. Each query gets its own connection.
    // 2. The session is read-only (`SET SESSION TRANSACTION READ ONLY`).
    // 3. The query runs as one prepared statement (`prep`/`exec`); the crate negotiates
    //    CLIENT_MULTI_STATEMENTS, so `query*` would run piggy-backed statements.
    let timeout = sub_task.timeout;
    let mut conn = connect(sub_task).await?;
    let stmt = bounded(timeout, conn.prep(sub_task.query.as_str()))
        .await
        .context("preparing mysql query")?;
    let rows: Vec<Row> = bounded(timeout, conn.exec(&stmt, ()))
        .await
        .context("running mysql query")?;
    // Best effort: the rows are already read.
    let _ = bounded(timeout, conn.disconnect()).await;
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

/// Runs one client request, failing with a client timeout after `timeout`.
async fn bounded<T>(
    timeout: Duration,
    request: impl Future<Output = mysql_async::Result<T>>,
) -> std::result::Result<T, MysqlError> {
    match tokio::time::timeout(timeout, request).await {
        Ok(result) => result.map_err(MysqlError::from),
        Err(_) => Err(MysqlError::Client(ClientError::Timeout)),
    }
}

/// Opens a mysql connection for the sub task and sets up its session.
async fn connect(sub_task: &SubTask) -> Result<Conn> {
    let opts = connection_opts(sub_task)?;
    let mut conn = match bounded(sub_task.timeout, Conn::new(opts.clone())).await {
        // The crate has no opportunistic mode: `ssl_opts` always requires TLS. For `allow` and
        // `prefer` reconnect in clear when the server doesn't offer TLS or the TLS handshake
        // fails. Both happen before the crate sends credentials.
        Err(MysqlError::Client(ClientError::Tls))
            if matches!(sub_task.connection.ssl, SslMode::Allow | SslMode::Prefer) =>
        {
            bounded(sub_task.timeout, Conn::new(opts.ssl_opts(None::<SslOpts>))).await
        }
        result => result,
    }
    .context("connecting to mysql")?;
    let version: Option<String> =
        bounded(sub_task.timeout, conn.exec_first("SELECT VERSION()", ()))
            .await
            .context("reading the mysql server version")?;
    let flavor = Flavor::from_version(version.as_deref().unwrap_or_default());
    for statement in init_statements(flavor, sub_task.timeout) {
        bounded(sub_task.timeout, conn.exec_drop(statement, ()))
            .await
            .context("setting up the mysql session")?;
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
    use std::net::TcpListener;
    use std::sync::Arc;
    use std::sync::atomic::{AtomicUsize, Ordering};

    use mysql_async::{Error, Opts, ServerError};
    use tokio::io::{AsyncReadExt, AsyncWriteExt};

    use super::*;
    use crate::config::Connection;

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

    /// Runs `connect` to completion, as `fetch_data` does.
    fn connect_now(sub_task: &SubTask) -> Result<Conn> {
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(connect(sub_task))
    }

    #[test]
    fn connection_opts_target_the_tcp_endpoint() {
        let opts = Opts::from(connection_opts(&sub_task(Duration::from_secs(30))).unwrap());
        assert_eq!(opts.ip_or_hostname(), "db.local");
        assert_eq!(opts.tcp_port(), DEFAULT_PORT);
        assert!(!opts.prefer_socket());
        assert_eq!(
            opts.connect_attributes()
                .and_then(|attrs| attrs.get("program_name"))
                .map(String::as_str),
            Some("datadog-agent")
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

    /// Initial handshake packet of a server offering TLS.
    fn handshake_offering_tls() -> Vec<u8> {
        // CLIENT_PROTOCOL_41 | CLIENT_SSL | CLIENT_SECURE_CONNECTION | CLIENT_PLUGIN_AUTH
        let capabilities: u32 = 0x0200 | 0x0800 | 0x8000 | 0x0008_0000;
        let mut payload = vec![10];
        payload.extend_from_slice(b"8.4.0\0");
        payload.extend_from_slice(&1u32.to_le_bytes());
        payload.extend_from_slice(b"12345678\0");
        payload.extend_from_slice(&(capabilities as u16).to_le_bytes());
        payload.push(255);
        payload.extend_from_slice(&2u16.to_le_bytes());
        payload.extend_from_slice(&((capabilities >> 16) as u16).to_le_bytes());
        payload.push(21);
        payload.extend_from_slice(&[0; 10]);
        payload.extend_from_slice(b"123456789012\0");
        payload.extend_from_slice(b"mysql_native_password\0");
        let mut packet = (payload.len() as u32).to_le_bytes()[..3].to_vec();
        packet.push(0);
        packet.extend(payload);
        packet
    }

    /// Aborts the task when dropped, so a test server never outlives its test.
    struct AbortOnDrop(tokio::task::JoinHandle<()>);

    impl Drop for AbortOnDrop {
        fn drop(&mut self) {
            self.0.abort();
        }
    }

    /// Connects to a server that offers TLS and then breaks the TLS handshake. Later connections
    /// are closed at once. Returns the error and the number of connections the server accepted.
    fn connect_to_broken_tls(ssl: SslMode) -> (String, usize) {
        let mut sub_task = sub_task(Duration::from_secs(5));
        sub_task.connection.host = "127.0.0.1".to_string();
        sub_task.connection.ssl = ssl;
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        runtime.block_on(async {
            let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
            sub_task.connection.port = Some(listener.local_addr().unwrap().port());
            let accepted = Arc::new(AtomicUsize::new(0));
            let server_accepted = Arc::clone(&accepted);
            // The task owns the listener; aborting it closes the listener.
            let _server = AbortOnDrop(tokio::spawn(async move {
                while let Ok((mut stream, _)) = listener.accept().await {
                    if server_accepted.fetch_add(1, Ordering::SeqCst) == 0 {
                        stream.write_all(&handshake_offering_tls()).await.unwrap();
                        // The client's SSL request, then a reply that isn't TLS.
                        let mut ssl_request = [0; 36];
                        let _ = stream.read_exact(&mut ssl_request).await;
                        let _ = stream.write_all(b"not a TLS record\n").await;
                    }
                }
            }));
            let err = format!("{:#}", connect(&sub_task).await.err().unwrap());
            (err, accepted.load(Ordering::SeqCst))
        })
    }

    #[test]
    fn failed_tls_handshake_reconnects_in_clear_for_allow_and_prefer() {
        for mode in [SslMode::Allow, SslMode::Prefer] {
            let (err, accepted) = connect_to_broken_tls(mode);
            assert_eq!(accepted, 2, "{mode:?}: {err}");
            assert!(!err.contains("TLS"), "{mode:?}: {err}");
        }
        let (err, accepted) = connect_to_broken_tls(SslMode::Require);
        assert_eq!(accepted, 1, "{err}");
        assert_eq!(
            err,
            "connecting to mysql: mysql client error: TLS failure (handshake, certificate, or no \
             TLS on the server)"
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
    fn client_errors_keep_only_the_kind() {
        // A server that accepts the connection and never answers.
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let mut silent = sub_task(Duration::from_millis(200));
        silent.connection.host = "127.0.0.1".to_string();
        silent.connection.port = Some(listener.local_addr().unwrap().port());
        assert_eq!(
            format!("{:#}", connect_now(&silent).err().unwrap()),
            "connecting to mysql: mysql client error: timeout waiting for server"
        );
        drop(listener);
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
            format!("{:#}", connect_now(&sub_task).err().unwrap()),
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
