// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! MySQL scan engine.

use std::path::PathBuf;

use anyhow::{Context, Result, bail};
use mysql::consts::{ColumnFlags, ColumnType};
use mysql::prelude::Queryable;
use mysql::{Column, Conn, DriverError, Error, OptsBuilder, Row, SslOpts, Value};

use crate::backend::{ScanData, ScanEngine, ScannedColumn};
use crate::config::{Connection, SslMode, SubTask};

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
    let ssl_opts = ssl_opts(conn)?;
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
    match Conn::new(opts.clone().ssl_opts(ssl_opts)) {
        // The crate has no opportunistic mode: `ssl_opts` always requires TLS. For `allow` and
        // `prefer` (encrypt when the server offers TLS, like postgres) reconnect in clear when
        // the server doesn't offer it. The crate fails before sending credentials.
        Err(Error::DriverError(DriverError::TlsNotSupported))
            if matches!(conn.ssl, SslMode::Allow | SslMode::Prefer) =>
        {
            Conn::new(opts)
        }
        result => result,
    }
    .context("connecting to mysql")
}

/// Session setup run on every new connection: read-only, and `timeout_ms` per SELECT.
fn init_statements(timeout_ms: u128) -> Vec<String> {
    vec![
        "SET SESSION TRANSACTION READ ONLY".to_string(),
        format!("SET SESSION max_execution_time = {timeout_ms}"),
    ]
}

/// TLS options for the connection's `ssl` mode, or `None` for `disable`.
///
/// Same modes and root certificate rules as the postgres engine, except that there is no default
/// root certificate file (libpq's `~/.postgresql/root.crt`). native-tls adds `ssl_root_cert` to
/// the system CA store instead of replacing it, so `verify-ca` and `verify-full` also accept
/// certificates from public CAs. Client certificates are refused: the crate takes PKCS#12 only.
fn ssl_opts(conn: &Connection) -> Result<Option<SslOpts>> {
    let ssl_root_cert = conn
        .ssl_root_cert
        .as_deref()
        .filter(|path| !path.is_empty());
    let system = ssl_root_cert == Some("system");
    if system && conn.ssl != SslMode::VerifyFull {
        bail!("ssl_root_cert `system` requires ssl `verify-full`, as weaker modes are insecure");
    }
    if conn.ssl == SslMode::Disable {
        return Ok(None);
    }
    if conn.ssl_cert.is_some() || conn.ssl_key.is_some() {
        bail!("ssl_cert and ssl_key are not supported for mysql");
    }
    let root_cert = ssl_root_cert
        .filter(|_| !system)
        .map(PathBuf::from)
        .filter(|path| path.exists());
    let opts = SslOpts::default();
    let opts = match (conn.ssl, root_cert) {
        (SslMode::Allow | SslMode::Prefer, _) | (SslMode::Require, None) => opts
            .with_danger_accept_invalid_certs(true)
            .with_danger_skip_domain_validation(true),
        (SslMode::Require | SslMode::VerifyCa, Some(path)) => opts
            .with_root_cert_path(Some(path))
            .with_danger_skip_domain_validation(true),
        (SslMode::VerifyFull, Some(path)) => opts.with_root_cert_path(Some(path)),
        (SslMode::VerifyFull, None) if system => opts,
        _ => bail!(
            "root certificate file {} does not exist: set ssl_root_cert (`system` for the \
             system CA store with verify-full) or use another ssl mode",
            ssl_root_cert.unwrap_or("(unset)")
        ),
    };
    Ok(Some(opts))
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

/// SQL type name of a column the scanner can read, `None` for unsupported types.
/// Matches the Postgres engine: decimal, temporal, enum, set, bit and spatial
/// types are skipped.
fn data_type(column: &Column) -> Option<&'static str> {
    use ColumnType::*;
    // String and blob columns with the binary character set hold bytes, not text.
    let binary = column.character_set() == BINARY_CHARSET;
    let flags = column.flags();
    let name = match column.column_type() {
        MYSQL_TYPE_TINY => "tinyint",
        MYSQL_TYPE_SHORT => "smallint",
        MYSQL_TYPE_INT24 => "mediumint",
        MYSQL_TYPE_LONG => "int",
        MYSQL_TYPE_LONGLONG => "bigint",
        MYSQL_TYPE_FLOAT => "float",
        MYSQL_TYPE_DOUBLE => "double",
        MYSQL_TYPE_JSON => "json",
        // The server sends `enum` and `set` columns as strings with a flag.
        MYSQL_TYPE_STRING if flags.intersects(ColumnFlags::ENUM_FLAG | ColumnFlags::SET_FLAG) => {
            return None;
        }
        MYSQL_TYPE_VARCHAR | MYSQL_TYPE_VAR_STRING if binary => "varbinary",
        MYSQL_TYPE_VARCHAR | MYSQL_TYPE_VAR_STRING => "varchar",
        MYSQL_TYPE_STRING if binary => "binary",
        MYSQL_TYPE_STRING => "char",
        MYSQL_TYPE_TINY_BLOB | MYSQL_TYPE_MEDIUM_BLOB | MYSQL_TYPE_LONG_BLOB | MYSQL_TYPE_BLOB
            if binary =>
        {
            "blob"
        }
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
        // Strings, json, binary strings and blobs. Like Postgres `bytea`, invalid
        // UTF-8 is replaced.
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
    use super::*;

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

    const UTF8MB4: u16 = 255;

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
    fn reads_character_strings() {
        use ColumnType::*;
        let bytes = |s: &str| Value::Bytes(s.as_bytes().to_vec());
        expect(
            column(MYSQL_TYPE_VAR_STRING, UTF8MB4),
            bytes("owner_1"),
            "varchar",
            "owner_1",
        );
        expect(
            column(MYSQL_TYPE_STRING, UTF8MB4),
            bytes("FR"),
            "char",
            "FR",
        );
        expect(
            column(MYSQL_TYPE_BLOB, UTF8MB4),
            bytes("notes"),
            "text",
            "notes",
        );
    }

    #[test]
    fn reads_numeric_types() {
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
        ];
        for (ty, value, data_type, text) in cases {
            expect(column(ty, BINARY_CHARSET), value, data_type, text);
        }
    }

    #[test]
    fn reads_binary_blob_and_json_as_utf8() {
        use ColumnType::*;
        let invalid = || Value::Bytes(vec![0xff, b'a']);
        expect(
            column(MYSQL_TYPE_VAR_STRING, BINARY_CHARSET),
            invalid(),
            "varbinary",
            "\u{fffd}a",
        );
        expect(
            column(MYSQL_TYPE_STRING, BINARY_CHARSET),
            invalid(),
            "binary",
            "\u{fffd}a",
        );
        expect(
            column(MYSQL_TYPE_BLOB, BINARY_CHARSET),
            invalid(),
            "blob",
            "\u{fffd}a",
        );
        expect(
            column(MYSQL_TYPE_JSON, BINARY_CHARSET),
            Value::Bytes(br#"{"email":"a@b.io"}"#.to_vec()),
            "json",
            r#"{"email":"a@b.io"}"#,
        );
    }

    #[test]
    fn skips_types_postgres_skips_and_keeps_nulls() {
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
        let mut columns: Vec<Column> = skipped
            .iter()
            .map(|&ty| column(ty, BINARY_CHARSET))
            .collect();
        // `enum` and `set` as the server sends them: strings with a flag.
        for flag in [ColumnFlags::ENUM_FLAG, ColumnFlags::SET_FLAG] {
            columns.push(column(MYSQL_TYPE_STRING, UTF8MB4).with_flags(flag));
        }
        columns.push(column(MYSQL_TYPE_LONG, BINARY_CHARSET));

        let data = rows_to_scan_data(&columns, vec![vec![Value::NULL; columns.len()]]);

        let types: Vec<&str> = data
            .scanned_columns
            .iter()
            .map(|c| c.data_type.as_str())
            .collect();
        assert_eq!(types, ["int"]);
        assert_eq!(data.rows, [vec![None]]);
    }
}
