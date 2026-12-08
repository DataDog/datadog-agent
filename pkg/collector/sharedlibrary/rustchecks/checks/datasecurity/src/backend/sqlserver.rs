// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! DO NOT MERGE: minimal SQL Server engine, only to measure the size of `tiberius`.

use anyhow::{Context, Result};
use tiberius::{AuthMethod, Client, Config, EncryptionLevel};
use tokio::net::TcpStream;
use tokio_util::compat::TokioAsyncWriteCompatExt;

use crate::backend::{ScanData, ScanEngine, ScannedColumn};
use crate::config::SubTask;

pub struct SqlServerEngine;
pub const ENGINE: SqlServerEngine = SqlServerEngine;

impl ScanEngine for SqlServerEngine {
    fn name(&self) -> &'static str {
        "sqlserver"
    }

    fn fetch_data(&self, sub_task: &SubTask) -> Result<ScanData> {
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()?
            .block_on(fetch(sub_task))
    }
}

async fn fetch(sub_task: &SubTask) -> Result<ScanData> {
    let conn = &sub_task.connection;
    let mut config = Config::new();
    config.host(&conn.host);
    config.port(conn.port);
    config.database(&conn.dbname);
    config.authentication(AuthMethod::sql_server(&conn.username, &conn.password));
    // TLS on every connection, through native-tls (OpenSSL on Linux).
    config.encryption(EncryptionLevel::Required);
    config.trust_cert();
    let tcp = TcpStream::connect(config.get_addr()).await?;
    let mut client = Client::connect(config, tcp.compat_write())
        .await
        .context("connecting to sqlserver")?;
    let rows = client
        .query(sub_task.query.as_str(), &[])
        .await?
        .into_first_result()
        .await?;
    let scanned_columns = rows
        .first()
        .map(|row| {
            row.columns()
                .iter()
                .map(|c| ScannedColumn {
                    name: c.name().to_string(),
                    data_type: format!("{:?}", c.column_type()),
                })
                .collect()
        })
        .unwrap_or_default();
    let rows = rows
        .into_iter()
        .map(|row| row.into_iter().map(|v| Some(format!("{v:?}"))).collect())
        .collect();
    Ok(ScanData {
        scanned_columns,
        rows,
    })
}
