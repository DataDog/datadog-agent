// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! DO NOT MERGE: minimal MongoDB engine, only to measure the size of `mongodb`.

use anyhow::{Context, Result};
use mongodb::Client;
use mongodb::bson::{Document, doc};
use mongodb::options::{ClientOptions, Tls, TlsOptions};

use crate::backend::{ScanData, ScanEngine, ScannedColumn};
use crate::config::SubTask;

pub struct MongodbEngine;
pub const ENGINE: MongodbEngine = MongodbEngine;

impl ScanEngine for MongodbEngine {
    fn name(&self) -> &'static str {
        "mongodb"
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
    let uri = format!(
        "mongodb://{}:{}@{}:{}/",
        conn.username, conn.password, conn.host, conn.port
    );
    let mut options = ClientOptions::parse(uri)
        .await
        .context("parsing mongodb options")?;
    // TLS on every connection, through the openssl-tls feature.
    options.tls = Some(Tls::Enabled(TlsOptions::default()));
    let client = Client::with_options(options).context("connecting to mongodb")?;
    let collection = client
        .database(&conn.dbname)
        .collection::<Document>(&sub_task.entity.table);
    let mut cursor = collection.find(doc! {}).limit(100).await?;
    let mut rows = Vec::new();
    while cursor.advance().await? {
        rows.push(vec![Some(cursor.deserialize_current()?.to_string())]);
    }
    Ok(ScanData {
        scanned_columns: vec![ScannedColumn {
            name: "document".to_string(),
            data_type: "document".to_string(),
        }],
        rows,
    })
}
