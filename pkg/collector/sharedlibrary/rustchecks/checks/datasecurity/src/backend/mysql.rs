// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! DO NOT MERGE: minimal MySQL engine, only to measure the size of `mysql`.

use anyhow::{Context, Result};
use mysql::prelude::Queryable;
use mysql::{Conn, OptsBuilder, Row, SslOpts};

use crate::backend::{ScanData, ScanEngine, ScannedColumn};
use crate::config::SubTask;

pub struct MysqlEngine;
pub const ENGINE: MysqlEngine = MysqlEngine;

impl ScanEngine for MysqlEngine {
    fn name(&self) -> &'static str {
        "mysql"
    }

    fn fetch_data(&self, sub_task: &SubTask) -> Result<ScanData> {
        let conn = &sub_task.connection;
        let opts = OptsBuilder::new()
            .ip_or_hostname(Some(conn.host.as_str()))
            .tcp_port(conn.port)
            .db_name(Some(conn.dbname.as_str()))
            .user(Some(conn.username.as_str()))
            .pass(Some(conn.password.as_str()))
            // TLS on every connection, through native-tls (OpenSSL on Linux).
            .ssl_opts(Some(SslOpts::default()));
        let mut conn = Conn::new(opts).context("connecting to mysql")?;
        let stmt = conn.prep(sub_task.query.as_str())?;
        let rows: Vec<Row> = conn.exec(&stmt, ())?;
        let scanned_columns = stmt
            .columns()
            .iter()
            .map(|c| ScannedColumn {
                name: c.name_str().to_string(),
                data_type: format!("{:?}", c.column_type()),
            })
            .collect();
        let rows = rows
            .into_iter()
            .map(|row| {
                row.unwrap()
                    .into_iter()
                    .map(|v| Some(format!("{v:?}")))
                    .collect()
            })
            .collect();
        Ok(ScanData {
            scanned_columns,
            rows,
        })
    }
}
