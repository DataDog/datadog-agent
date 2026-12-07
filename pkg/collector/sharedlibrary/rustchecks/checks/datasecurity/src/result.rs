// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use std::time::{Duration, SystemTime, UNIX_EPOCH};

use crate::backend::ScannedColumn;
use crate::config::{CheckConfig, SubTask};
use crate::proto::{
    self, PostgresScannedColumn, ScanMetadata, ScanResult, ScanTaskMetadata, SdsResultPayload,
    Status, TableMatch, Timestamp,
};

/// The result of scanning one sub task: the matches plus the statistics
/// reported in the result's scan location.
#[derive(Debug, Default)]
pub(crate) struct ScanOutcome {
    /// One entry per `(column, rule)` that matched.
    pub matches: Vec<TableMatch>,
    /// The columns that were scanned (name + source data type).
    pub scanned_columns: Vec<ScannedColumn>,
    /// Number of rows returned by the query and scanned.
    pub scanned_row_count: i64,
}

/// When a sub task started and how long it ran.
#[derive(Debug, Clone, Copy)]
pub(crate) struct ScanTiming {
    pub started_at: SystemTime,
    pub duration: Duration,
}

impl ScanTiming {
    fn ended_at(&self) -> SystemTime {
        self.started_at + self.duration
    }
}

/// Builds the `SdsResultPayload` protobuf for one sub task.
pub(crate) fn build_sds_result(
    config: &CheckConfig,
    sub_task: &SubTask,
    status: Status,
    failure_reason: &str,
    outcome: ScanOutcome,
    timing: ScanTiming,
) -> SdsResultPayload {
    let ScanOutcome {
        matches,
        scanned_columns,
        scanned_row_count,
    } = outcome;
    // One builder per platform. Every platform, including an unknown one (its
    // sub task fails), reports a Postgres table until another engine adds its own.
    let (resource, location) = postgres_table(sub_task, scanned_columns, scanned_row_count);

    let scan_result = ScanResult {
        table_matches: matches,
        location: Some(proto::ScanLocation {
            scan_location: Some(location),
            ..Default::default()
        }),
        duration: timing.duration.as_millis() as i64,
        scan_metadata: Some(ScanMetadata {
            scan_task_metadata: Some(ScanTaskMetadata {
                task_id: config.task_id.clone(),
                sub_task_id: sub_task.sub_task_id.clone(),
                started_at: Some(to_timestamp(timing.started_at)),
                ended_at: Some(to_timestamp(timing.ended_at())),
                status: status as i32,
                failure_reason: (!failure_reason.is_empty()).then(|| failure_reason.to_string()),
            }),
        }),
        ..Default::default()
    };

    SdsResultPayload {
        timestamp: now_unix_millis(),
        resource: Some(resource),
        rule_ids: config
            .scanning_rules
            .iter()
            .map(|rule| rule.id.clone())
            .collect(),
        // The scanning source is the Agent. TODO(DSEC-228): populate hostname and
        // agent version once the check receives them (not provided via config yet).
        scanning_source: Some(proto::ScanningSource {
            source: Some(proto::scanning_source::Source::Agent(
                proto::scanning_source::Agent::default(),
            )),
        }),
        scan_results: vec![scan_result],
        ..Default::default()
    }
}

/// Resource (type and name) and scan location of a Postgres table.
fn postgres_table(
    sub_task: &SubTask,
    scanned_columns: Vec<ScannedColumn>,
    scanned_row_count: i64,
) -> (proto::Resource, proto::scan_location::ScanLocation) {
    let entity = &sub_task.entity;
    let resource = proto::Resource {
        r#type: "postgres_table".to_string(),
        // `<instance_name>.<database>.<schema>.<table>`
        name: format!(
            "{}.{}.{}.{}",
            entity.database_instance_name, entity.database, entity.schema, entity.table
        ),
    };
    let location = proto::scan_location::ScanLocation::PostgresTable(proto::PostgresTable {
        database_cluster_name: entity.database_cluster_name.clone(),
        database_instance_name: entity.database_instance_name.clone(),
        database_host_name: sub_task.connection.host.clone(),
        database_name: entity.database.clone(),
        schema_name: entity.schema.clone(),
        table_name: entity.table.clone(),
        scanned_row_count,
        // TODO(DATASEC-354): report ignored columns alongside scanned columns.
        scanned_columns: scanned_columns
            .into_iter()
            .map(|column| PostgresScannedColumn {
                name: column.name,
                data_type: column.data_type,
            })
            .collect(),
        // TODO(DSEC-227): populate table_row_count if possible.
        ..Default::default()
    });
    (resource, location)
}

/// Converts to a protobuf timestamp, clamped to the Unix epoch if earlier.
fn to_timestamp(time: SystemTime) -> Timestamp {
    let since_epoch = time.duration_since(UNIX_EPOCH).unwrap_or_default();
    Timestamp {
        seconds: since_epoch.as_secs() as i64,
        nanos: since_epoch.subsec_nanos() as i32,
    }
}

/// Current Unix time in milliseconds, clamped to zero if the system clock is
/// set before the Unix epoch.
fn now_unix_millis() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_millis() as i64)
        .unwrap_or(0)
}
