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
        // One statement via `prep`/`exec`: the crate negotiates CLIENT_MULTI_STATEMENTS, so
        // `query*` would run piggy-backed statements.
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

/// Session setup run after connecting: the server stops a SELECT after `timeout`.
fn init_statements(timeout: Duration) -> Vec<String> {
    vec![format!(
        "SET SESSION max_execution_time = {}",
        timeout.as_millis()
    )]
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
