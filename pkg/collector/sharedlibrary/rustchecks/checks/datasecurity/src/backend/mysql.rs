// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! MySQL scan engine.

use anyhow::{Context, Result, bail};
use mysql::consts::ColumnType;
use mysql::prelude::Queryable;
use mysql::{Column, Conn, OptsBuilder, Row, Value};

use crate::backend::{ScanData, ScanEngine, ScannedColumn};
use crate::config::{SslMode, SubTask};

const DEFAULT_PORT: u16 = 3306;

/// MySQL `binary` collation id: string and blob columns with it hold bytes, not text.
const BINARY_CHARSET: u16 = 63;

pub struct MysqlEngine;
pub const ENGINE: MysqlEngine = MysqlEngine;

impl ScanEngine for MysqlEngine {
    fn name(&self) -> &'static str {
        "mysql"
    }

    fn fetch_data(&self, sub_task: &SubTask) -> Result<ScanData> {
        // WARNING: do not replace `prep`/`exec` with `query*` nor share the connection
        // unless you know what you are doing.
        //
        // As for postgres, two properties held together keep scanning read-only:
        //   - a single connection per query, forced read-only for the whole session
        //     by `SET SESSION TRANSACTION READ ONLY` (`START TRANSACTION READ ONLY`
        //     is not enough: DDL commits it implicitly);
        //   - a single statement via `prep`/`exec`. The crate always negotiates
        //     CLIENT_MULTI_STATEMENTS, so the text protocol (`query*`) would run
        //     piggy-backed statements; only a prepared statement rejects them.
        let mut conn = connect(sub_task)?;
        let stmt = conn
            .prep(sub_task.query.as_str())
            .context("preparing mysql query")?;
        let rows: Vec<Row> = conn.exec(&stmt, ()).context("running mysql query")?;
        let rows = rows.into_iter().map(Row::unwrap).collect();
        Ok(rows_to_scan_data(&stmt.columns(), rows))
    }
}

/// Opens a read-only mysql connection for the sub task using its connection settings.
fn connect(sub_task: &SubTask) -> Result<Conn> {
    let conn = &sub_task.connection;
    if conn.host.is_empty() {
        bail!("mysql connection host is required");
    }
    check_ssl(conn.ssl)?;
    let timeout = sub_task.timeout;

    let opts = OptsBuilder::new()
        .ip_or_hostname(Some(conn.host.as_str()))
        .tcp_port(conn.port.unwrap_or(DEFAULT_PORT))
        .db_name(Some(conn.dbname.as_str()))
        .user(Some(conn.username.as_str()))
        .pass(Some(conn.password.as_str()))
        // Stay on the configured TCP endpoint instead of switching to `@@socket`.
        .prefer_socket(false)
        .tcp_connect_timeout(Some(timeout))
        .read_timeout(Some(timeout))
        .write_timeout(Some(timeout))
        .init(init_statements(timeout.as_millis()));
    Conn::new(opts).context("connecting to mysql")
}

/// Session setup run on every new connection: read-only, and `timeout_ms` per SELECT.
fn init_statements(timeout_ms: u128) -> Vec<String> {
    vec![
        "SET SESSION TRANSACTION READ ONLY".to_string(),
        format!("SET SESSION max_execution_time = {timeout_ms}"),
    ]
}

/// Fails closed on any mode that asks for TLS: the engine connects in clear only.
// shortcut: no TLS support, add it (native-tls over the Agent's OpenSSL) before customers need it.
fn check_ssl(mode: SslMode) -> Result<()> {
    match mode {
        SslMode::Disable | SslMode::Allow => Ok(()),
        SslMode::Prefer | SslMode::Require | SslMode::VerifyCa | SslMode::VerifyFull => {
            bail!("TLS not supported for mysql (ssl: {mode:?})")
        }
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
        let Some(data_type) = data_type(column.column_type(), column.character_set()) else {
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

/// SQL type name of a column the scanner can read, `None` for unsupported types.
// shortcut: character strings only (char, varchar, text); add the other types when a
// scan needs them.
fn data_type(ty: ColumnType, character_set: u16) -> Option<&'static str> {
    use ColumnType::*;
    // Binary strings and blobs hold bytes, not text.
    if character_set == BINARY_CHARSET {
        return None;
    }
    let name = match ty {
        MYSQL_TYPE_VARCHAR | MYSQL_TYPE_VAR_STRING => "varchar",
        MYSQL_TYPE_STRING => "char",
        MYSQL_TYPE_TINY_BLOB | MYSQL_TYPE_MEDIUM_BLOB | MYSQL_TYPE_LONG_BLOB | MYSQL_TYPE_BLOB => {
            "text"
        }
        _ => return None,
    };
    Some(name)
}

/// Reads a string value as text, replacing invalid UTF-8. The binary protocol
/// returns every scanned (string) column as bytes, so anything else is NULL.
fn cell(value: &Value) -> Option<String> {
    match value {
        Value::Bytes(bytes) => Some(String::from_utf8_lossy(bytes).into_owned()),
        _ => None,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn refuses_tls_modes() {
        assert!(check_ssl(SslMode::Disable).is_ok());
        assert!(check_ssl(SslMode::Allow).is_ok());
        for mode in [
            SslMode::Prefer,
            SslMode::Require,
            SslMode::VerifyCa,
            SslMode::VerifyFull,
        ] {
            let err = check_ssl(mode).unwrap_err().to_string();
            assert!(err.starts_with("TLS not supported for mysql"), "{err}");
        }
    }

    #[test]
    fn init_statements_set_read_only_and_timeout() {
        assert_eq!(
            init_statements(30_000),
            [
                "SET SESSION TRANSACTION READ ONLY",
                "SET SESSION max_execution_time = 30000",
            ]
        );
    }

    #[test]
    fn scans_character_strings_only() {
        let utf8mb4 = 255;
        let columns = [
            Column::new(ColumnType::MYSQL_TYPE_VAR_STRING)
                .with_name(b"owner")
                .with_character_set(utf8mb4),
            Column::new(ColumnType::MYSQL_TYPE_STRING)
                .with_name(b"code")
                .with_character_set(utf8mb4),
            Column::new(ColumnType::MYSQL_TYPE_BLOB)
                .with_name(b"notes")
                .with_character_set(utf8mb4),
            Column::new(ColumnType::MYSQL_TYPE_BLOB)
                .with_name(b"raw")
                .with_character_set(BINARY_CHARSET),
            Column::new(ColumnType::MYSQL_TYPE_LONG)
                .with_name(b"id")
                .with_character_set(BINARY_CHARSET),
            Column::new(ColumnType::MYSQL_TYPE_GEOMETRY).with_name(b"shape"),
        ];
        let rows = vec![
            vec![
                Value::Bytes(b"owner_1".to_vec()),
                Value::Bytes(b"FR".to_vec()),
                Value::Bytes(vec![0xff, b'a']),
                Value::Bytes(vec![0]),
                Value::Int(7),
                Value::Bytes(vec![0]),
            ],
            vec![Value::NULL; 6],
        ];

        let data = rows_to_scan_data(&columns, rows);

        let names: Vec<(&str, &str)> = data
            .scanned_columns
            .iter()
            .map(|c| (c.name.as_str(), c.data_type.as_str()))
            .collect();
        assert_eq!(
            names,
            [("owner", "varchar"), ("code", "char"), ("notes", "text")]
        );
        assert_eq!(
            data.rows,
            [
                vec![
                    Some("owner_1".to_string()),
                    Some("FR".to_string()),
                    Some("\u{fffd}a".to_string()),
                ],
                vec![None, None, None],
            ]
        );
    }
}
