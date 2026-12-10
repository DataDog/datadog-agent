// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! MySQL scan engine.

use std::collections::HashMap;
use std::time::Duration;

use anyhow::{Context, Result, bail};
use mysql::prelude::Queryable;
use mysql::{Column, Conn, DriverError, Error, OptsBuilder, Row, SslOpts, Value};

use crate::backend::{ScanData, ScanEngine, ScannedColumn};
use crate::config::{SslMode, SubTask};

mod error;
mod text;
mod tls;

use error::MysqlError;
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
            .map_err(MysqlError::from)
            .context("preparing mysql query")?;
        let rows: Vec<Row> = conn
            .exec(&stmt, ())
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
}

/// Opens a mysql connection for the sub task and sets up its session.
fn connect(sub_task: &SubTask) -> Result<Conn> {
    // The client identity file is only read during the TLS handshake.
    let (opts, _identity_file) = connection_opts(sub_task)?;
    let mut conn = match Conn::new(opts.clone()) {
        // The crate has no opportunistic mode: `ssl_opts` always requires TLS. For `allow` and
        // `prefer` reconnect in clear when the server doesn't offer TLS or the TLS handshake
        // fails. Both happen before the crate sends credentials.
        Err(Error::DriverError(DriverError::TlsNotSupported) | Error::TlsError(_))
            if matches!(sub_task.connection.ssl, SslMode::Allow | SslMode::Prefer) =>
        {
            Conn::new(opts.ssl_opts(None::<SslOpts>))
        }
        result => result,
    }
    .map_err(MysqlError::from)
    .context("connecting to mysql")?;
    let version: Option<String> = conn
        .exec_first("SELECT VERSION()", ())
        .map_err(MysqlError::from)
        .context("reading the mysql server version")?;
    let flavor = Flavor::from_version(version.as_deref().unwrap_or_default());
    for statement in init_statements(flavor, sub_task.timeout) {
        conn.exec_drop(statement, ())
            .map_err(MysqlError::from)
            .context("setting up the mysql session")?;
    }
    Ok(conn)
}

/// Options to reach the sub task's database over TCP, with bounded client timeouts, and the
/// guard of the client identity file.
fn connection_opts(sub_task: &SubTask) -> Result<(OptsBuilder, Option<tls::RemoveOnDrop>)> {
    let conn = &sub_task.connection;
    if conn.host.is_empty() {
        bail!("mysql connection host is required");
    }
    let client_timeout = sub_task.timeout + CLIENT_TIMEOUT_MARGIN;
    let (ssl_opts, identity_file) = tls::ssl_opts(conn)?;
    let opts = OptsBuilder::new()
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
        .ssl_opts(ssl_opts);
    Ok((opts, identity_file))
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
    use std::io::{Read, Write};
    use std::net::TcpListener;
    use std::sync::Arc;
    use std::sync::atomic::{AtomicUsize, Ordering};

    use mysql::{DriverError, Error, MySqlError, Opts};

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

    #[test]
    fn connection_opts_bound_the_client_timeouts() {
        let opts = Opts::from(
            connection_opts(&sub_task(Duration::from_secs(30)))
                .unwrap()
                .0,
        );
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

        let opts = Opts::from(
            connection_opts(&sub_task(Duration::from_secs(2)))
                .unwrap()
                .0,
        );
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

    /// Connects to a server that offers TLS and then breaks the TLS handshake. Later connections
    /// are closed at once. Returns the error and the number of connections the server accepted.
    fn connect_to_broken_tls(ssl: SslMode) -> (String, usize) {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let port = listener.local_addr().unwrap().port();
        let accepted = Arc::new(AtomicUsize::new(0));
        let server_accepted = Arc::clone(&accepted);
        std::thread::spawn(move || {
            for mut stream in listener.incoming().flatten() {
                if server_accepted.fetch_add(1, Ordering::SeqCst) == 0 {
                    stream.write_all(&handshake_offering_tls()).unwrap();
                    // The client's SSL request, then a reply that isn't TLS.
                    let mut ssl_request = [0; 36];
                    let _ = stream.read_exact(&mut ssl_request);
                    let _ = stream.write_all(b"not a TLS record\n");
                }
            }
        });
        let mut sub_task = sub_task(Duration::from_secs(5));
        sub_task.connection.host = "127.0.0.1".to_string();
        sub_task.connection.port = Some(port);
        sub_task.connection.ssl = ssl;
        let err = format!("{:#}", connect(&sub_task).err().unwrap());
        (err, accepted.load(Ordering::SeqCst))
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
        Error::MySqlError(MySqlError {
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
