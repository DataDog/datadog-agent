// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use std::time::{Duration, Instant, SystemTime};

use anyhow::{Context, Result, anyhow};
use shlib_core::*;

use crate::backend;
use crate::config::{CheckConfig, SubTask};
use crate::constants::SDS_RESULT_EVENT_TYPE;
use crate::proto::{self, Status as ScanStatus};
use crate::result::{ScanOutcome, ScanTiming, build_sds_result};
use crate::scanning::Scanner;

/// Check entrypoint.
///
/// Flattens the full error chain into one message (`{e:#}`) so the reason is
/// shown before leaving the check.
pub fn check(check: &AgentCheck) -> Result<()> {
    run(check).map_err(|e| anyhow!("{e:#}"))
}

/// Check implementation.
fn run(check: &AgentCheck) -> Result<()> {
    let ids = CheckConfig::ids_from_instance(check)?;
    let config = CheckConfig::from_instance(check)
        .map_err(|err| report_failure(check, &ids, &ids.scan_data, err))?;
    check.log(
        LogLevel::Info,
        &format!(
            "datasecurity: check started (task_id={}, {} rule(s), {} sub task(s))",
            config.task_id,
            config.scanning_rules.len(),
            config.scan_data.len()
        ),
    );

    let mut reported = 0;
    run_sub_tasks(check, &config, &mut reported)
        .map_err(|err| report_failure(check, &config, &config.scan_data[reported..], err))?;

    check.log(LogLevel::Info, "datasecurity: check completed");
    Ok(())
}

/// Runs every sub task in order; `reported` counts those that sent their result.
fn run_sub_tasks(check: &AgentCheck, config: &CheckConfig, reported: &mut usize) -> Result<()> {
    let scanner = Scanner::new(&config.scanning_rules).context("failed to create sds scanner")?;
    for sub_task in &config.scan_data {
        run_sub_task(check, config, &scanner, sub_task)?;
        *reported += 1;
    }
    Ok(())
}

/// Sends a status=ERROR result with `err` for each of `sub_tasks`; returns `err`, or the first
/// send error.
fn report_failure(
    check: &AgentCheck,
    config: &CheckConfig,
    sub_tasks: &[SubTask],
    err: anyhow::Error,
) -> anyhow::Error {
    let reason = format!("{err:#}");
    for sub_task in sub_tasks {
        let payload = build_sds_result(
            config,
            sub_task,
            ScanStatus::Error,
            &reason,
            ScanOutcome::default(),
            ScanTiming {
                started_at: SystemTime::now(),
                duration: Duration::ZERO,
            },
        );
        if let Err(send_err) =
            check.event_platform_event_bytes(&proto::encode(&payload), SDS_RESULT_EVENT_TYPE)
        {
            return send_err;
        }
    }
    err
}

fn run_sub_task(
    check: &AgentCheck,
    config: &CheckConfig,
    scanner: &Scanner,
    sub_task: &SubTask,
) -> Result<()> {
    check.log(
        LogLevel::Info,
        &format!(
            "datasecurity: running sub task (sub_task_id={}, platform={})",
            sub_task.sub_task_id, sub_task.entity.platform
        ),
    );

    let started_at = SystemTime::now();
    let started = Instant::now();
    // A sub task failure is reported inside the payload (status=ERROR) rather
    // than aborting the check, so every sub task produces exactly one event.
    let (status, failure_reason, outcome) = match run_scan(scanner, sub_task) {
        Ok(outcome) => {
            check.log(
                LogLevel::Info,
                &format!(
                    "datasecurity: sub task succeeded ({} match(es))",
                    outcome.matches.len()
                ),
            );
            (ScanStatus::Success, String::new(), outcome)
        }
        Err(err) => {
            let reason = format!("{err:#}");
            check.log(
                LogLevel::Error,
                &format!(
                    "datasecurity: sub task {} failed: {reason}",
                    sub_task.sub_task_id
                ),
            );
            (ScanStatus::Error, reason, ScanOutcome::default())
        }
    };

    // Build the SDS result protobuf for this sub task.
    let payload = build_sds_result(
        config,
        sub_task,
        status,
        &failure_reason,
        outcome,
        ScanTiming {
            started_at,
            duration: started.elapsed(),
        },
    );

    // Emit the protobuf on the `sds-result` event platform track.
    check.event_platform_event_bytes(&proto::encode(&payload), SDS_RESULT_EVENT_TYPE)?;

    Ok(())
}

/// Fetches the sub task's data and scans it, returning the matches and the
/// scanned-table statistics.
fn run_scan(scanner: &Scanner, sub_task: &SubTask) -> Result<ScanOutcome> {
    let mut data = backend::fetch_data(sub_task).context("fetching sub task data")?;
    let scanned_row_count = data.rows.len() as i64;
    let matches = scanner.scan(&mut data).context("scanning sub task data")?;
    Ok(ScanOutcome {
        matches,
        scanned_columns: data.scanned_columns,
        scanned_row_count,
    })
}

#[cfg(test)]
mod tests {
    use prost::Message;
    use shlib_core::stubs::AggregatorStub;

    use crate::backend::{ScanData, ScannedColumn, mock};
    use crate::constants::SDS_RESULT_EVENT_TYPE;
    use crate::proto::{
        PostgresScannedColumn, PostgresTable, Resource, ScanLocation, ScanMetadata, ScanResult,
        ScanTaskMetadata, ScanningSource, SdsResultPayload, Status, TableMatch, Timestamp,
        scan_location, scanning_source,
    };

    use super::check;

    /// Whole milliseconds from `started_at` to `ended_at`, which must both be set.
    fn scan_millis(metadata: &ScanTaskMetadata) -> i64 {
        millis_between(
            metadata.started_at.as_ref().expect("started_at missing"),
            metadata.ended_at.as_ref().expect("ended_at missing"),
        )
    }

    fn same_timestamp(t: &Option<Timestamp>) -> Option<Timestamp> {
        t.as_ref().map(|t| Timestamp {
            seconds: t.seconds,
            nanos: t.nanos,
        })
    }

    fn millis_between(start: &Timestamp, end: &Timestamp) -> i64 {
        let nanos = |t: &Timestamp| t.seconds * 1_000_000_000 + i64::from(t.nanos);
        (nanos(end) - nanos(start)) / 1_000_000
    }

    const INSTANCE: &str = r#"
task_id: task-1
scanning_rules:
  - id: email
    pattern: '[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]+'
scan_data:
  - sub_task_id: sub-1
    query: SELECT email FROM users
    timeout_seconds: 5
    connection:
      host: mock
      dbname: app
    entity:
      platform: postgres
      database_cluster_name: cluster
      database_instance_name: inst
      database: app
      schema: public
      table: users
"#;

    #[test]
    fn invalid_sub_task_config() {
        let instance = INSTANCE.replace("timeout_seconds: 5", "timeout_seconds: 0")
            + "  - sub_task_id: sub-2\n";

        let aggregator = AggregatorStub::new();
        let err = check(&aggregator.agent_check("{}", &instance)).expect_err("check should fail");

        let reason =
            "failed to read scan_data from instance config: timeout_seconds must be greater than 0";
        assert_eq!(err.to_string(), reason);
        let failures: Vec<_> = aggregator
            .event_platform_events()
            .iter()
            .map(|e| {
                let payload = SdsResultPayload::decode(e.raw_event.as_slice()).unwrap();
                let m = payload.scan_results[0]
                    .scan_metadata
                    .clone()
                    .and_then(|m| m.scan_task_metadata)
                    .unwrap();
                (m.task_id, m.sub_task_id, m.status, m.failure_reason)
            })
            .collect();
        let failure = |id: &str| {
            let error = Status::Error as i32;
            ("task-1".into(), id.into(), error, Some(reason.into()))
        };
        assert_eq!(failures, [failure("sub-1"), failure("sub-2")]);
    }

    #[test]
    fn scans_data_and_emits_sds_result() {
        // The mock engine returns this in place of a real query: two scanned
        // columns, `email` (which matches) and `name` (which does not).
        mock::set_data(ScanData {
            scanned_columns: vec![
                ScannedColumn {
                    name: "email".to_string(),
                    data_type: "text".to_string(),
                },
                ScannedColumn {
                    name: "name".to_string(),
                    data_type: "varchar".to_string(),
                },
            ],
            rows: vec![
                vec![Some("alice@corp.io".to_string()), Some("alice".to_string())],
                vec![
                    Some("bob@corp.io hatem@corp.io".to_string()),
                    Some("bob".to_string()),
                ],
            ],
        });

        let aggregator = AggregatorStub::new();
        check(&aggregator.agent_check("{}", INSTANCE)).expect("check run failed");

        // Exactly one sds-result event platform event is emitted.
        let events = aggregator.event_platform_events();
        assert_eq!(events.len(), 1);
        assert_eq!(events[0].event_type, SDS_RESULT_EVENT_TYPE);

        // The decoded payload matches in full (timestamp aside, it is clock-based).
        let payload =
            SdsResultPayload::decode(events[0].raw_event.as_slice()).expect("payload decodes");
        assert!(payload.timestamp > 0, "timestamp should be populated");
        let metadata = payload.scan_results[0]
            .scan_metadata
            .as_ref()
            .and_then(|m| m.scan_task_metadata.as_ref())
            .expect("task metadata");

        assert_eq!(
            payload,
            SdsResultPayload {
                timestamp: payload.timestamp,
                resource: Some(Resource {
                    r#type: "postgres_table".to_string(),
                    name: "inst.app.public.users".to_string(),
                }),
                rule_ids: vec!["email".to_string()],
                scanning_source: Some(ScanningSource {
                    source: Some(scanning_source::Source::Agent(
                        scanning_source::Agent::default()
                    )),
                }),
                scan_results: vec![ScanResult {
                    table_matches: vec![TableMatch {
                        rule_id: "email".to_string(),
                        column_name: "email".to_string(),
                        count_matched_rows: 2,
                        count_matches: 3,
                        ..Default::default()
                    }],
                    location: Some(ScanLocation {
                        scan_location: Some(scan_location::ScanLocation::PostgresTable(
                            PostgresTable {
                                database_cluster_name: "cluster".to_string(),
                                database_instance_name: "inst".to_string(),
                                database_host_name: "mock".to_string(),
                                database_name: "app".to_string(),
                                schema_name: "public".to_string(),
                                table_name: "users".to_string(),
                                scanned_row_count: 2,
                                scanned_columns: vec![
                                    PostgresScannedColumn {
                                        name: "email".to_string(),
                                        data_type: "text".to_string(),
                                    },
                                    PostgresScannedColumn {
                                        name: "name".to_string(),
                                        data_type: "varchar".to_string(),
                                    },
                                ],
                                ..Default::default()
                            }
                        )),
                        ..Default::default()
                    }),
                    scan_metadata: Some(ScanMetadata {
                        scan_task_metadata: Some(ScanTaskMetadata {
                            task_id: "task-1".to_string(),
                            sub_task_id: "sub-1".to_string(),
                            started_at: same_timestamp(&metadata.started_at),
                            ended_at: same_timestamp(&metadata.ended_at),
                            status: Status::Success as i32,
                            ..Default::default()
                        }),
                    }),
                    duration: scan_millis(metadata),
                    ..Default::default()
                }],
                ..Default::default()
            }
        );
    }
}
