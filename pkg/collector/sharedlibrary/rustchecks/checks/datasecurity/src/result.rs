// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use std::time::{Duration, SystemTime, UNIX_EPOCH};

use crate::backend::ScannedColumn;
use crate::config::{CheckConfig, SubTask};
use crate::proto::{
    self, MysqlScannedColumn, PostgresScannedColumn, ScanMetadata, ScanResult, ScanTaskMetadata,
    SdsResultPayload, Status, TableMatch, Timestamp,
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
    // One builder per platform. An unknown platform (its sub task fails) gets an
    // empty resource and no scan location.
    let (resource, scan_location) = match sub_task.entity.platform.as_str() {
        "postgres" => postgres_table(sub_task, scanned_columns, scanned_row_count),
        "mysql" => mysql_table(sub_task, scanned_columns, scanned_row_count),
        _ => unknown_table(),
    };

    let scan_result = ScanResult {
        table_matches: matches,
        location: Some(proto::ScanLocation {
            scan_location,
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
) -> (proto::Resource, Option<proto::scan_location::ScanLocation>) {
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
    (resource, Some(location))
}

/// Resource of a sub task whose platform has no builder: empty (no type, no
/// name), and no scan location.
fn unknown_table() -> (proto::Resource, Option<proto::scan_location::ScanLocation>) {
    (proto::Resource::default(), None)
}

/// Resource (type and name) and scan location of a MySQL table. MySQL has no
/// schema level, so the schema is the database.
fn mysql_table(
    sub_task: &SubTask,
    scanned_columns: Vec<ScannedColumn>,
    scanned_row_count: i64,
) -> (proto::Resource, Option<proto::scan_location::ScanLocation>) {
    let entity = &sub_task.entity;
    let resource = proto::Resource {
        r#type: "mysql_table".to_string(),
        // `<instance_name>.<database>.<schema>.<table>`
        name: format!(
            "{}.{}.{}.{}",
            entity.database_instance_name, entity.database, entity.schema, entity.table
        ),
    };
    let location = proto::scan_location::ScanLocation::MysqlTable(proto::MysqlTable {
        database_cluster_name: entity.database_cluster_name.clone(),
        database_instance_name: entity.database_instance_name.clone(),
        database_host_name: sub_task.connection.host.clone(),
        database_name: entity.database.clone(),
        schema_name: entity.schema.clone(),
        table_name: entity.table.clone(),
        scanned_row_count,
        scanned_columns: scanned_columns
            .into_iter()
            .map(|column| MysqlScannedColumn {
                name: column.name,
                data_type: column.data_type,
            })
            .collect(),
        ..Default::default()
    });
    (resource, Some(location))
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

#[cfg(test)]
mod tests {
    use super::*;
    use crate::config::Entity;

    #[test]
    fn unknown_platform_reports_empty_resource_without_location() {
        let sub_task = SubTask {
            sub_task_id: "sub-1".to_string(),
            entity: Entity {
                platform: "unknown".to_string(),
                database_cluster_name: "cluster".to_string(),
                database_instance_name: "inst".to_string(),
                database: "shop".to_string(),
                table: "users".to_string(),
                ..Default::default()
            },
            ..Default::default()
        };
        let config = CheckConfig {
            task_id: "task-1".to_string(),
            ..Default::default()
        };
        let timing = ScanTiming {
            started_at: UNIX_EPOCH,
            duration: Duration::ZERO,
        };
        let reason = r#"fetching sub task data: unsupported platform "unknown""#;
        let payload = build_sds_result(
            &config,
            &sub_task,
            Status::Error,
            reason,
            ScanOutcome::default(),
            timing,
        );

        assert_eq!(payload.resource, Some(proto::Resource::default()));
        let scan_result = &payload.scan_results[0];
        assert_eq!(
            scan_result.location,
            Some(proto::ScanLocation::default()),
            "the scan location oneof must be unset"
        );
        let metadata = scan_result
            .scan_metadata
            .as_ref()
            .and_then(|m| m.scan_task_metadata.as_ref())
            .expect("task metadata");
        assert_eq!(metadata.status, Status::Error as i32);
        assert_eq!(metadata.failure_reason.as_deref(), Some(reason));
        assert_eq!(metadata.task_id, "task-1");
        assert_eq!(metadata.sub_task_id, "sub-1");
    }

    #[test]
    fn mysql_builds_mysql_table() {
        let sub_task = SubTask {
            connection: crate::config::Connection {
                host: "db.local".to_string(),
                ..Default::default()
            },
            entity: Entity {
                platform: "mysql".to_string(),
                database_cluster_name: "cluster".to_string(),
                database_instance_name: "inst".to_string(),
                database: "shop".to_string(),
                // Always sent for MySQL and equal to the database, so the name repeats it.
                schema: "shop".to_string(),
                table: "users".to_string(),
            },
            ..Default::default()
        };
        let outcome = ScanOutcome {
            scanned_columns: vec![ScannedColumn {
                name: "email".to_string(),
                data_type: "varchar".to_string(),
            }],
            scanned_row_count: 3,
            ..Default::default()
        };
        let timing = ScanTiming {
            started_at: UNIX_EPOCH,
            duration: Duration::ZERO,
        };
        let payload = build_sds_result(
            &CheckConfig::default(),
            &sub_task,
            Status::Success,
            "",
            outcome,
            timing,
        );

        assert_eq!(
            payload.resource,
            Some(proto::Resource {
                r#type: "mysql_table".to_string(),
                name: "inst.shop.shop.users".to_string(),
            })
        );
        assert_eq!(
            payload.scan_results[0].location,
            Some(proto::ScanLocation {
                scan_location: Some(proto::scan_location::ScanLocation::MysqlTable(
                    proto::MysqlTable {
                        database_cluster_name: "cluster".to_string(),
                        database_instance_name: "inst".to_string(),
                        database_host_name: "db.local".to_string(),
                        database_name: "shop".to_string(),
                        schema_name: "shop".to_string(),
                        table_name: "users".to_string(),
                        scanned_row_count: 3,
                        scanned_columns: vec![MysqlScannedColumn {
                            name: "email".to_string(),
                            data_type: "varchar".to_string(),
                        }],
                        ..Default::default()
                    }
                )),
                ..Default::default()
            })
        );
    }
}
