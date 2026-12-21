// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

pub mod server;
pub mod service;

mod caller_auth;

pub mod proto {
    pub use dd_procmgr_client::proto::*;
}

#[cfg(all(test, unix))]
mod tests {
    use super::caller_auth::{CallerPolicy, peer_uid};
    use super::proto;
    use super::proto::process_manager_client::ProcessManagerClient;
    use super::service::ProcessManagerService;
    use crate::command::Command;
    use crate::config::{
        InvalidConfigEntry, LoadedCatalog, ProcessConfig, ProcessDefinition, RestartPolicy,
        StaticConfigLoader,
    };
    use crate::manager::ProcessManager;
    use std::path::PathBuf;
    use std::sync::Arc;
    use tokio::net::UnixListener;
    use tokio::sync::mpsc;
    use tokio_stream::wrappers::UnixListenerStream;
    use tonic::transport::Channel;

    use crate::test_helpers;

    async fn start_test_server(
        defs: Vec<ProcessDefinition>,
    ) -> (
        ProcessManagerClient<Channel>,
        tokio::sync::oneshot::Sender<()>,
    ) {
        start_test_server_with_catalog(
            LoadedCatalog::valid(defs),
            CallerPolicy::from_enforce(false),
        )
        .await
    }

    async fn start_test_server_with_catalog(
        catalog: LoadedCatalog,
        policy: CallerPolicy,
    ) -> (
        ProcessManagerClient<Channel>,
        tokio::sync::oneshot::Sender<()>,
    ) {
        let (cmd_tx, mut cmd_rx) = mpsc::channel::<Command>(64);
        let dir = tempfile::tempdir().unwrap();
        let sock_path = dir.path().join("test.sock");
        let uds = UnixListener::bind(&sock_path).unwrap();
        let uds_stream = UnixListenerStream::new(uds);

        let mgr = ProcessManager::new(
            Arc::new(StaticConfigLoader::with_catalog(catalog)),
            Arc::new(crate::uuid_gen::V4UuidGenerator),
        );
        let svc = ProcessManagerService::with_caller_policy(mgr.clone(), cmd_tx, policy);

        let (shutdown_tx, shutdown_rx) = tokio::sync::oneshot::channel::<()>();

        tokio::spawn(async move {
            let pm_service = proto::process_manager_server::ProcessManagerServer::new(svc);

            #[cfg(not(bazel))]
            let router = {
                let reflection = tonic_reflection::server::Builder::configure()
                    .register_encoded_file_descriptor_set(proto::FILE_DESCRIPTOR_SET)
                    .build_v1()
                    .unwrap();
                tonic::transport::Server::builder()
                    .add_service(reflection)
                    .add_service(pm_service)
            };

            #[cfg(bazel)]
            let router = tonic::transport::Server::builder().add_service(pm_service);

            router
                .serve_with_incoming_shutdown(uds_stream, async {
                    let _ = shutdown_rx.await;
                })
                .await
                .unwrap();
            drop(dir);
        });

        let (exit_tx, mut exit_rx) = mpsc::channel::<crate::process::ExitEvent>(256);
        let mgr_loop = mgr.clone();
        let exit_tx_loop = exit_tx.clone();
        tokio::spawn(async move {
            loop {
                tokio::select! {
                    Some(cmd) = cmd_rx.recv() => {
                        match cmd {
                            Command::Create { name, config, reply } => {
                                let _ = reply.send(
                                    mgr_loop.handle_create(name, *config, &exit_tx_loop).await,
                                );
                            }
                            Command::Start { name_or_uuid, reply } => {
                                let _ = reply.send(
                                    mgr_loop.handle_start(&name_or_uuid, &exit_tx_loop).await,
                                );
                            }
                            Command::Stop { name_or_uuid, reply } => {
                                let _ = reply.send(mgr_loop.handle_stop(&name_or_uuid).await);
                            }
                            Command::ReloadConfig { reply } => {
                                let _ = reply.send(
                                    mgr_loop.handle_reload_config(&exit_tx_loop).await,
                                );
                            }
                        }
                    }
                    Some(event) = exit_rx.recv() => {
                        let restart_tx = mpsc::channel::<(String, u64)>(256).0;
                        mgr_loop.handle_exit(event, &restart_tx).await;
                    }
                    else => break,
                }
            }
        });

        let channel = dd_procmgr_client::connect(&sock_path).await.unwrap();

        let client = ProcessManagerClient::new(channel);
        (client, shutdown_tx)
    }

    fn sleep_process_def(name: &str) -> ProcessDefinition {
        ProcessDefinition {
            name: name.to_string(),
            config: test_helpers::sleep_test_config(test_helpers::TEST_SLEEP_SECS),
        }
    }

    #[tokio::test]
    async fn test_list_returns_processes() {
        let defs = vec![
            ProcessDefinition {
                name: "alpha".to_string(),
                config: ProcessConfig {
                    command: "/usr/bin/alpha".to_string(),
                    args: vec!["--flag".to_string()],
                    ..Default::default()
                },
            },
            ProcessDefinition {
                name: "beta".to_string(),
                config: ProcessConfig {
                    command: "/usr/bin/beta".to_string(),
                    ..Default::default()
                },
            },
        ];

        let (mut client, _shutdown) = start_test_server(defs).await;
        let resp = client
            .list(proto::ListRequest {})
            .await
            .unwrap()
            .into_inner();

        assert_eq!(resp.processes.len(), 2);
        assert_eq!(resp.processes[0].name, "alpha");
        assert_eq!(resp.processes[0].command, "/usr/bin/alpha");
        assert_eq!(resp.processes[0].args, vec!["--flag"]);
        assert_eq!(resp.processes[0].state, proto::ProcessState::Created as i32);
        assert_eq!(resp.processes[1].name, "beta");
        assert_eq!(resp.processes[1].command, "/usr/bin/beta");
        assert_eq!(resp.processes[1].state, proto::ProcessState::Created as i32);
    }

    #[tokio::test]
    async fn test_describe_found() {
        let mut env = std::collections::HashMap::new();
        env.insert("FOO".to_string(), "bar".to_string());
        env.insert("BAZ".to_string(), "qux".to_string());

        let defs = vec![ProcessDefinition {
            name: "my-service".to_string(),
            config: ProcessConfig {
                command: "/bin/myservice".to_string(),
                args: vec!["--port".to_string(), "8080".to_string()],
                description: Some("A test service".to_string()),
                working_dir: Some("/opt/service".to_string()),
                auto_start: false,
                env,
                restart: RestartPolicy::OnFailure,
                stdout: "/var/log/out.log".to_string(),
                stderr: "/var/log/err.log".to_string(),
                condition_path_exists: Some("/opt/bin/myservice".to_string()),
                after: vec!["dep-a".to_string()],
                before: vec!["dep-b".to_string()],
                ..Default::default()
            },
        }];

        let (mut client, _shutdown) = start_test_server(defs).await;
        let resp = client
            .describe(proto::DescribeRequest {
                name_or_uuid: "my-service".to_string(),
            })
            .await
            .unwrap()
            .into_inner();

        let detail = resp.detail.unwrap();
        assert_eq!(detail.name, "my-service");
        assert_eq!(detail.description, "A test service");
        assert_eq!(detail.command, "/bin/myservice");
        assert_eq!(detail.args, vec!["--port", "8080"]);
        assert_eq!(detail.working_dir, "/opt/service");
        assert!(!detail.auto_start);
        assert_eq!(detail.env.get("FOO").unwrap(), "bar");
        assert_eq!(detail.env.get("BAZ").unwrap(), "qux");
        assert_eq!(detail.env.len(), 2);
        assert_eq!(detail.restart_policy, "on-failure");
        assert_eq!(detail.stdout, "/var/log/out.log");
        assert_eq!(detail.stderr, "/var/log/err.log");
        assert_eq!(detail.condition_path_exists, "/opt/bin/myservice");
        assert_eq!(detail.after, vec!["dep-a"]);
        assert_eq!(detail.before, vec!["dep-b"]);
        assert_eq!(detail.state, proto::ProcessState::Created as i32);
        assert_eq!(detail.pid, 0);
    }

    #[tokio::test]
    async fn test_describe_not_found() {
        let (mut client, _shutdown) = start_test_server(vec![]).await;
        let status = client
            .describe(proto::DescribeRequest {
                name_or_uuid: "nonexistent".to_string(),
            })
            .await
            .unwrap_err();

        assert_eq!(status.code(), tonic::Code::NotFound);
        assert_eq!(status.message(), "process 'nonexistent' not found");
    }

    #[tokio::test]
    async fn test_get_status() {
        let defs = vec![
            ProcessDefinition {
                name: "running-proc".to_string(),
                config: ProcessConfig {
                    command: "/bin/true".to_string(),
                    ..Default::default()
                },
            },
            ProcessDefinition {
                name: "another-proc".to_string(),
                config: ProcessConfig {
                    command: "/bin/false".to_string(),
                    ..Default::default()
                },
            },
        ];

        let (mut client, _shutdown) = start_test_server(defs).await;
        let resp = client
            .get_status(proto::GetStatusRequest {})
            .await
            .unwrap()
            .into_inner();

        assert!(resp.ready);
        assert_eq!(resp.version, env!("CARGO_PKG_VERSION"));
        assert_eq!(resp.total_processes, 2);
        assert_eq!(resp.running_processes, 0);
        assert_eq!(resp.created_processes, 2);
        assert_eq!(resp.exited_processes, 0);
    }

    #[tokio::test]
    async fn test_get_config() {
        let defs = vec![
            ProcessDefinition {
                name: "svc-a".to_string(),
                config: ProcessConfig {
                    command: "/bin/true".to_string(),
                    ..Default::default()
                },
            },
            ProcessDefinition {
                name: "svc-b".to_string(),
                config: ProcessConfig {
                    command: "/bin/false".to_string(),
                    ..Default::default()
                },
            },
        ];

        let (mut client, _shutdown) = start_test_server(defs).await;
        let resp = client
            .get_config(proto::GetConfigRequest {})
            .await
            .unwrap()
            .into_inner();

        assert_eq!(resp.source, "static");
        assert_eq!(resp.location, "in-memory (test)");
        assert_eq!(resp.loaded_processes, 2);
        assert_eq!(resp.runtime_processes, 0);
    }

    #[tokio::test]
    async fn test_get_config_empty() {
        let (mut client, _shutdown) = start_test_server(vec![]).await;
        let resp = client
            .get_config(proto::GetConfigRequest {})
            .await
            .unwrap()
            .into_inner();

        assert_eq!(resp.source, "static");
        assert_eq!(resp.location, "in-memory (test)");
        assert_eq!(resp.loaded_processes, 0);
        assert_eq!(resp.runtime_processes, 0);
    }

    #[tokio::test]
    async fn test_get_config_excludes_invalid_entries() {
        let catalog = LoadedCatalog {
            processes: vec![sleep_process_def("sleeper")],
            invalid: vec![InvalidConfigEntry {
                name: "broken".to_string(),
                path: PathBuf::from("/tmp/broken.yaml"),
                error: "bad yaml".to_string(),
            }],
        };
        let (mut client, _shutdown) =
            start_test_server_with_catalog(catalog, CallerPolicy::from_enforce(false)).await;
        let resp = client
            .get_config(proto::GetConfigRequest {})
            .await
            .unwrap()
            .into_inner();

        assert_eq!(resp.loaded_processes, 1);
        assert_eq!(resp.runtime_processes, 0);

        let status = client
            .get_status(proto::GetStatusRequest {})
            .await
            .unwrap()
            .into_inner();
        assert_eq!(status.invalid_config_processes, 1);
        assert_eq!(status.total_processes, 2);
    }

    #[tokio::test]
    async fn test_get_config_reflects_runtime_creates() {
        let (cmd, args) = test_helpers::true_cmd();
        let (mut client, _shutdown) = start_test_server(vec![ProcessDefinition {
            name: "svc-a".to_string(),
            config: ProcessConfig {
                command: "/bin/true".to_string(),
                ..Default::default()
            },
        }])
        .await;

        let resp = client
            .get_config(proto::GetConfigRequest {})
            .await
            .unwrap()
            .into_inner();
        assert_eq!(resp.loaded_processes, 1);
        assert_eq!(resp.runtime_processes, 0);

        client
            .create(proto::CreateRequest {
                name: "dynamic-svc".to_string(),
                command: cmd.to_string(),
                args,
                ..Default::default()
            })
            .await
            .unwrap();

        let resp = client
            .get_config(proto::GetConfigRequest {})
            .await
            .unwrap()
            .into_inner();
        assert_eq!(resp.loaded_processes, 1);
        assert_eq!(resp.runtime_processes, 1);
    }

    #[tokio::test]
    async fn test_list_empty() {
        let (mut client, _shutdown) = start_test_server(vec![]).await;
        let resp = client
            .list(proto::ListRequest {})
            .await
            .unwrap()
            .into_inner();
        assert!(resp.processes.is_empty());
    }

    #[tokio::test]
    async fn test_describe_picks_correct_process() {
        let defs = vec![
            ProcessDefinition {
                name: "alpha".to_string(),
                config: ProcessConfig {
                    command: "/usr/bin/alpha".to_string(),
                    ..Default::default()
                },
            },
            ProcessDefinition {
                name: "beta".to_string(),
                config: ProcessConfig {
                    command: "/usr/bin/beta".to_string(),
                    description: Some("The beta service".to_string()),
                    ..Default::default()
                },
            },
            ProcessDefinition {
                name: "gamma".to_string(),
                config: ProcessConfig {
                    command: "/usr/bin/gamma".to_string(),
                    ..Default::default()
                },
            },
        ];

        let (mut client, _shutdown) = start_test_server(defs).await;

        let resp = client
            .describe(proto::DescribeRequest {
                name_or_uuid: "beta".to_string(),
            })
            .await
            .unwrap()
            .into_inner();
        let detail = resp.detail.unwrap();
        assert_eq!(detail.name, "beta");
        assert_eq!(detail.command, "/usr/bin/beta");
        assert_eq!(detail.description, "The beta service");

        let resp = client
            .describe(proto::DescribeRequest {
                name_or_uuid: "gamma".to_string(),
            })
            .await
            .unwrap()
            .into_inner();
        assert_eq!(resp.detail.unwrap().name, "gamma");
    }

    #[tokio::test]
    async fn test_get_status_empty() {
        let (mut client, _shutdown) = start_test_server(vec![]).await;
        let resp = client
            .get_status(proto::GetStatusRequest {})
            .await
            .unwrap()
            .into_inner();

        assert!(resp.ready);
        assert_eq!(resp.total_processes, 0);
        assert_eq!(resp.running_processes, 0);
        assert_eq!(resp.stopped_processes, 0);
        assert_eq!(resp.failed_processes, 0);
        assert_eq!(resp.created_processes, 0);
        assert_eq!(resp.exited_processes, 0);
    }

    #[tokio::test]
    async fn test_get_status_mixed_states() {
        let sleep_cfg = test_helpers::sleep_test_config(test_helpers::TEST_SLEEP_SECS);
        let (fail_cmd, fail_args) = test_helpers::exit_cmd(1);
        let (exit_cmd, exit_args) = test_helpers::exit_cmd(0);
        let (true_cmd, true_args) = test_helpers::true_cmd();
        let defs = vec![
            ProcessDefinition {
                name: "running-svc".to_string(),
                config: sleep_cfg,
            },
            ProcessDefinition {
                name: "failed-svc".to_string(),
                config: ProcessConfig {
                    command: fail_cmd.to_string(),
                    args: fail_args,
                    ..Default::default()
                },
            },
            ProcessDefinition {
                name: "stopped-svc".to_string(),
                config: test_helpers::sleep_test_config(test_helpers::TEST_SLEEP_SECS),
            },
            ProcessDefinition {
                name: "exited-svc".to_string(),
                config: ProcessConfig {
                    command: exit_cmd.to_string(),
                    args: exit_args,
                    ..Default::default()
                },
            },
            ProcessDefinition {
                name: "created-svc".to_string(),
                config: ProcessConfig {
                    command: true_cmd.to_string(),
                    args: true_args,
                    ..Default::default()
                },
            },
        ];
        let (mut client, _shutdown) = start_test_server(defs).await;

        // Running: start a long-lived process
        client
            .start(proto::StartRequest {
                name_or_uuid: "running-svc".to_string(),
            })
            .await
            .unwrap();

        // Failed: start a process that exits non-zero (watcher delivers the exit event)
        client
            .start(proto::StartRequest {
                name_or_uuid: "failed-svc".to_string(),
            })
            .await
            .unwrap();

        // Stopped: start then stop
        client
            .start(proto::StartRequest {
                name_or_uuid: "stopped-svc".to_string(),
            })
            .await
            .unwrap();
        client
            .stop(proto::StopRequest {
                name_or_uuid: "stopped-svc".to_string(),
            })
            .await
            .unwrap();

        // Exited: start a process that exits cleanly
        client
            .start(proto::StartRequest {
                name_or_uuid: "exited-svc".to_string(),
            })
            .await
            .unwrap();

        // Wait for the fast processes to exit and their events to flow. The timeout
        // covers the whole loop, including an in-flight GetStatus call that stalls.
        let mut last_resp = None;
        let settled = tokio::time::timeout(std::time::Duration::from_secs(10), async {
            loop {
                let resp = client
                    .get_status(proto::GetStatusRequest {})
                    .await
                    .unwrap()
                    .into_inner();
                let is_settled = resp.running_processes == 1
                    && resp.failed_processes == 1
                    && resp.exited_processes == 1;
                if is_settled {
                    return resp;
                }
                last_resp = Some(resp);
                tokio::time::sleep(std::time::Duration::from_millis(20)).await;
            }
        })
        .await;
        let resp = settled.unwrap_or_else(|_| {
            panic!("processes did not settle within 10s, last status: {last_resp:?}")
        });

        assert_eq!(resp.total_processes, 5);
        assert_eq!(resp.running_processes, 1);
        assert_eq!(resp.failed_processes, 1);
        assert_eq!(
            resp.crashed_processes, 0,
            "a non-zero exit returned a value, so nothing here crashed"
        );
        assert_eq!(resp.stopped_processes, 1);
        assert_eq!(resp.exited_processes, 1);
        assert_eq!(resp.created_processes, 1);

        // Clean up running-svc
        let list = client
            .list(proto::ListRequest {})
            .await
            .unwrap()
            .into_inner();
        if let Some(p) = list.processes.iter().find(|p| p.name == "running-svc") {
            test_helpers::cleanup_process(p.pid);
        }
    }

    #[tokio::test]
    async fn test_list_shows_running_pid() {
        let (mut client, _shutdown) = start_test_server(vec![sleep_process_def("live-proc")]).await;

        client
            .start(proto::StartRequest {
                name_or_uuid: "live-proc".to_string(),
            })
            .await
            .unwrap();

        let resp = client
            .list(proto::ListRequest {})
            .await
            .unwrap()
            .into_inner();

        assert_eq!(resp.processes.len(), 1);
        assert_eq!(resp.processes[0].name, "live-proc");
        assert_eq!(resp.processes[0].state, proto::ProcessState::Running as i32);
        assert!(
            resp.processes[0].pid > 0,
            "running process should report a non-zero pid"
        );

        test_helpers::cleanup_process(resp.processes[0].pid);
    }

    // -- Write RPC tests --

    #[tokio::test]
    async fn test_start_rpc_success() {
        let (mut client, _shutdown) = start_test_server(vec![sleep_process_def("sleeper")]).await;

        let start_resp = client
            .start(proto::StartRequest {
                name_or_uuid: "sleeper".to_string(),
            })
            .await
            .unwrap()
            .into_inner();

        assert_eq!(
            start_resp.state,
            proto::ProcessState::Running as i32,
            "start response should report actual Running state"
        );
        assert!(start_resp.pid > 0, "start response should include pid");
        assert!(
            !start_resp.uuid.is_empty(),
            "start response should include uuid"
        );

        // Cross-check via list
        let resp = client
            .list(proto::ListRequest {})
            .await
            .unwrap()
            .into_inner();
        assert_eq!(resp.processes[0].state, proto::ProcessState::Running as i32);
        assert_eq!(resp.processes[0].pid, start_resp.pid);

        // Clean up
        test_helpers::cleanup_process(start_resp.pid);
    }

    #[tokio::test]
    async fn test_start_rpc_not_found() {
        let (mut client, _shutdown) = start_test_server(vec![]).await;

        let err = client
            .start(proto::StartRequest {
                name_or_uuid: "nonexistent".to_string(),
            })
            .await
            .unwrap_err();
        assert_eq!(err.code(), tonic::Code::NotFound);
    }

    #[tokio::test]
    async fn test_start_rpc_already_running() {
        let (mut client, _shutdown) = start_test_server(vec![sleep_process_def("running")]).await;

        client
            .start(proto::StartRequest {
                name_or_uuid: "running".to_string(),
            })
            .await
            .unwrap();

        let err = client
            .start(proto::StartRequest {
                name_or_uuid: "running".to_string(),
            })
            .await
            .unwrap_err();
        assert_eq!(err.code(), tonic::Code::FailedPrecondition);

        let resp = client
            .list(proto::ListRequest {})
            .await
            .unwrap()
            .into_inner();
        test_helpers::cleanup_process(resp.processes[0].pid);
    }

    #[tokio::test]
    async fn test_stop_rpc_success() {
        let (mut client, _shutdown) = start_test_server(vec![sleep_process_def("to-stop")]).await;

        // Start via RPC so the watcher is wired
        client
            .start(proto::StartRequest {
                name_or_uuid: "to-stop".to_string(),
            })
            .await
            .unwrap();

        let stop_resp = client
            .stop(proto::StopRequest {
                name_or_uuid: "to-stop".to_string(),
            })
            .await
            .unwrap()
            .into_inner();

        assert_eq!(
            stop_resp.state,
            proto::ProcessState::Stopped as i32,
            "stop response should report actual Stopped state"
        );
        assert!(
            !stop_resp.uuid.is_empty(),
            "stop response should include uuid"
        );

        // Cross-check via describe
        tokio::time::sleep(std::time::Duration::from_millis(200)).await;

        let resp = client
            .describe(proto::DescribeRequest {
                name_or_uuid: "to-stop".to_string(),
            })
            .await
            .unwrap()
            .into_inner();
        assert_eq!(
            resp.detail.unwrap().state,
            proto::ProcessState::Stopped as i32
        );
    }

    #[tokio::test]
    async fn test_stop_rpc_not_found() {
        let (mut client, _shutdown) = start_test_server(vec![]).await;

        let err = client
            .stop(proto::StopRequest {
                name_or_uuid: "nonexistent".to_string(),
            })
            .await
            .unwrap_err();
        assert_eq!(err.code(), tonic::Code::NotFound);
    }

    #[tokio::test]
    async fn test_stop_rpc_not_running() {
        let (mut client, _shutdown) = start_test_server(vec![ProcessDefinition {
            name: "idle".to_string(),
            config: ProcessConfig {
                command: "/bin/true".to_string(),
                ..Default::default()
            },
        }])
        .await;

        let err = client
            .stop(proto::StopRequest {
                name_or_uuid: "idle".to_string(),
            })
            .await
            .unwrap_err();
        assert_eq!(err.code(), tonic::Code::FailedPrecondition);
    }

    #[tokio::test]
    async fn test_start_then_stop_round_trip() {
        let (mut client, _shutdown) = start_test_server(vec![sleep_process_def("lifecycle")]).await;

        // Start
        client
            .start(proto::StartRequest {
                name_or_uuid: "lifecycle".to_string(),
            })
            .await
            .unwrap();

        let resp = client
            .get_status(proto::GetStatusRequest {})
            .await
            .unwrap()
            .into_inner();
        assert_eq!(resp.running_processes, 1);

        // Stop
        client
            .stop(proto::StopRequest {
                name_or_uuid: "lifecycle".to_string(),
            })
            .await
            .unwrap();

        tokio::time::sleep(std::time::Duration::from_millis(200)).await;

        let resp = client
            .get_status(proto::GetStatusRequest {})
            .await
            .unwrap()
            .into_inner();
        assert_eq!(resp.running_processes, 0);
        assert_eq!(resp.stopped_processes, 1);
    }

    // -- Create RPC tests --

    #[tokio::test]
    async fn test_create_then_start() {
        let (cmd, args) = test_helpers::sleep_cmd(test_helpers::TEST_SLEEP_SECS);
        let (mut client, _shutdown) = start_test_server(vec![]).await;

        client
            .create(proto::CreateRequest {
                name: "new-svc".to_string(),
                command: cmd.to_string(),
                args,
                auto_start: Some(false),
                ..Default::default()
            })
            .await
            .unwrap();

        let resp = client
            .get_status(proto::GetStatusRequest {})
            .await
            .unwrap()
            .into_inner();
        assert_eq!(resp.total_processes, 1);
        assert_eq!(resp.skipped_processes, 1);
        assert_eq!(resp.created_processes, 0);

        client
            .start(proto::StartRequest {
                name_or_uuid: "new-svc".to_string(),
            })
            .await
            .unwrap();

        let resp = client
            .list(proto::ListRequest {})
            .await
            .unwrap()
            .into_inner();
        assert_eq!(resp.processes[0].state, proto::ProcessState::Running as i32);
        assert!(resp.processes[0].pid > 0);

        test_helpers::cleanup_process(resp.processes[0].pid);
    }

    #[tokio::test]
    async fn test_create_auto_start() {
        let (cmd, args) = test_helpers::sleep_cmd(test_helpers::TEST_SLEEP_SECS);
        let (mut client, _shutdown) = start_test_server(vec![]).await;

        client
            .create(proto::CreateRequest {
                name: "auto-svc".to_string(),
                command: cmd.to_string(),
                args,
                auto_start: Some(true),
                ..Default::default()
            })
            .await
            .unwrap();

        tokio::time::sleep(std::time::Duration::from_millis(200)).await;

        let resp = client
            .list(proto::ListRequest {})
            .await
            .unwrap()
            .into_inner();
        assert_eq!(resp.processes.len(), 1);
        assert_eq!(resp.processes[0].state, proto::ProcessState::Running as i32);
        assert!(
            resp.processes[0].pid > 0,
            "auto-started process should have a PID"
        );

        test_helpers::cleanup_process(resp.processes[0].pid);
    }

    #[tokio::test]
    async fn test_create_auto_start_false_is_skipped() {
        let (mut client, _shutdown) = start_test_server(vec![]).await;

        client
            .create(proto::CreateRequest {
                name: "manual-svc".to_string(),
                command: "/bin/sleep".to_string(),
                args: vec!["60".to_string()],
                auto_start: Some(false),
                ..Default::default()
            })
            .await
            .unwrap();

        let resp = client
            .get_status(proto::GetStatusRequest {})
            .await
            .unwrap()
            .into_inner();
        assert_eq!(resp.total_processes, 1);
        assert_eq!(
            resp.skipped_processes, 1,
            "auto_start=false should leave process in skipped state"
        );
        assert_eq!(resp.created_processes, 0);
        assert_eq!(resp.running_processes, 0);
    }

    #[tokio::test]
    async fn test_create_auto_start_bad_command() {
        let (mut client, _shutdown) = start_test_server(vec![]).await;

        let resp = client
            .create(proto::CreateRequest {
                name: "bad-cmd".to_string(),
                command: "/nonexistent/binary".to_string(),
                auto_start: Some(true),
                ..Default::default()
            })
            .await
            .unwrap()
            .into_inner();
        assert!(!resp.uuid.is_empty(), "process should still be created");

        let status = client
            .get_status(proto::GetStatusRequest {})
            .await
            .unwrap()
            .into_inner();
        assert_eq!(status.total_processes, 1);
        assert_eq!(
            status.running_processes, 0,
            "process with bad command should not be running"
        );
    }

    #[tokio::test]
    async fn test_create_duplicate_name() {
        let (mut client, _shutdown) = start_test_server(vec![ProcessDefinition {
            name: "existing".to_string(),
            config: ProcessConfig {
                command: "/bin/true".to_string(),
                ..Default::default()
            },
        }])
        .await;

        let err = client
            .create(proto::CreateRequest {
                name: "existing".to_string(),
                command: "/bin/sleep".to_string(),
                ..Default::default()
            })
            .await
            .unwrap_err();
        assert_eq!(err.code(), tonic::Code::AlreadyExists);
    }

    #[tokio::test]
    async fn test_create_empty_command() {
        let (mut client, _shutdown) = start_test_server(vec![]).await;

        let err = client
            .create(proto::CreateRequest {
                name: "bad".to_string(),
                command: "".to_string(),
                ..Default::default()
            })
            .await
            .unwrap_err();
        assert_eq!(err.code(), tonic::Code::InvalidArgument);
    }

    #[tokio::test]
    async fn test_create_defaults_applied() {
        let (cmd, args) = test_helpers::true_cmd();
        let (mut client, _shutdown) = start_test_server(vec![]).await;

        client
            .create(proto::CreateRequest {
                name: "defaults-svc".to_string(),
                command: cmd.to_string(),
                args: args.clone(),
                ..Default::default()
            })
            .await
            .unwrap();

        let resp = client
            .describe(proto::DescribeRequest {
                name_or_uuid: "defaults-svc".to_string(),
            })
            .await
            .unwrap()
            .into_inner();

        let detail = resp.detail.unwrap();
        assert_eq!(detail.command, cmd);
        assert!(detail.auto_start, "auto_start should default to true");
        assert_eq!(detail.stdout, "inherit");
        assert_eq!(detail.stderr, "inherit");
        assert_eq!(detail.restart_policy, "never");
        assert_eq!(detail.args, args);
        assert!(detail.env.is_empty());
    }

    #[tokio::test]
    async fn test_create_with_overrides() {
        let (mut client, _shutdown) = start_test_server(vec![]).await;

        let mut env = std::collections::HashMap::new();
        env.insert("MY_VAR".to_string(), "hello".to_string());

        client
            .create(proto::CreateRequest {
                name: "custom-svc".to_string(),
                command: "/usr/bin/custom".to_string(),
                args: vec!["--verbose".to_string()],
                env,
                working_dir: "/tmp".to_string(),
                stdout: "/var/log/out.log".to_string(),
                stderr: "/var/log/err.log".to_string(),
                restart_policy: "on-failure".to_string(),
                description: "Custom service".to_string(),
                auto_start: Some(false),
                ..Default::default()
            })
            .await
            .unwrap();

        let resp = client
            .describe(proto::DescribeRequest {
                name_or_uuid: "custom-svc".to_string(),
            })
            .await
            .unwrap()
            .into_inner();

        let detail = resp.detail.unwrap();
        assert_eq!(detail.command, "/usr/bin/custom");
        assert_eq!(detail.args, vec!["--verbose"]);
        assert_eq!(detail.env.get("MY_VAR").unwrap(), "hello");
        assert_eq!(detail.working_dir, "/tmp");
        assert_eq!(detail.stdout, "/var/log/out.log");
        assert_eq!(detail.stderr, "/var/log/err.log");
        assert_eq!(detail.restart_policy, "on-failure");
        assert_eq!(detail.description, "Custom service");
        assert!(!detail.auto_start);
    }

    // -- UUID prefix resolution tests --

    #[tokio::test]
    async fn test_describe_by_uuid_prefix() {
        let defs = vec![ProcessDefinition {
            name: "svc-a".to_string(),
            config: ProcessConfig {
                command: "/bin/true".to_string(),
                ..Default::default()
            },
        }];
        let (mut client, _shutdown) = start_test_server(defs).await;

        let list = client
            .list(proto::ListRequest {})
            .await
            .unwrap()
            .into_inner();
        let full_uuid = &list.processes[0].uuid;
        let prefix = &full_uuid[..8];

        let resp = client
            .describe(proto::DescribeRequest {
                name_or_uuid: prefix.to_string(),
            })
            .await
            .unwrap()
            .into_inner();
        assert_eq!(resp.detail.unwrap().name, "svc-a");
    }

    #[tokio::test]
    async fn test_start_stop_by_uuid_prefix() {
        let defs = vec![sleep_process_def("svc-b")];
        let (mut client, _shutdown) = start_test_server(defs).await;

        let list = client
            .list(proto::ListRequest {})
            .await
            .unwrap()
            .into_inner();
        let prefix = list.processes[0].uuid[..8].to_string();

        let start_resp = client
            .start(proto::StartRequest {
                name_or_uuid: prefix.clone(),
            })
            .await
            .unwrap()
            .into_inner();
        assert_eq!(start_resp.state, proto::ProcessState::Running as i32);
        assert!(start_resp.pid > 0);

        let stop_resp = client
            .stop(proto::StopRequest {
                name_or_uuid: prefix,
            })
            .await
            .unwrap()
            .into_inner();
        assert_eq!(stop_resp.state, proto::ProcessState::Stopped as i32);
    }

    #[tokio::test]
    async fn test_describe_by_full_uuid() {
        let defs = vec![ProcessDefinition {
            name: "svc-c".to_string(),
            config: ProcessConfig {
                command: "/bin/true".to_string(),
                ..Default::default()
            },
        }];
        let (mut client, _shutdown) = start_test_server(defs).await;

        let list = client
            .list(proto::ListRequest {})
            .await
            .unwrap()
            .into_inner();
        let full_uuid = list.processes[0].uuid.clone();

        let resp = client
            .describe(proto::DescribeRequest {
                name_or_uuid: full_uuid,
            })
            .await
            .unwrap()
            .into_inner();
        assert_eq!(resp.detail.unwrap().name, "svc-c");
    }

    fn assert_requires_root(status: &tonic::Status) {
        assert_eq!(status.code(), tonic::Code::PermissionDenied);
        assert_eq!(status.message(), "operation requires root");
    }

    #[tokio::test]
    async fn test_server_sees_peer_uid_over_uds() {
        let dir = tempfile::tempdir().unwrap();
        let sock_path = dir.path().join("peer.sock");
        let uds_stream = UnixListenerStream::new(UnixListener::bind(&sock_path).unwrap());
        let mgr = ProcessManager::new(
            Arc::new(StaticConfigLoader::with_catalog(LoadedCatalog::valid(
                vec![],
            ))),
            Arc::new(crate::uuid_gen::V4UuidGenerator),
        );
        let (cmd_tx, _cmd_rx) = mpsc::channel::<Command>(1);
        let svc = ProcessManagerService::with_caller_policy(
            mgr,
            cmd_tx,
            CallerPolicy::from_enforce(false),
        );

        let seen = Arc::new(std::sync::Mutex::new(None));
        let seen_in = seen.clone();
        let pm_service = proto::process_manager_server::ProcessManagerServer::with_interceptor(
            svc,
            move |req: tonic::Request<()>| {
                *seen_in.lock().unwrap() = Some(peer_uid(&req));
                Ok(req)
            },
        );

        let (shutdown_tx, shutdown_rx) = tokio::sync::oneshot::channel::<()>();
        let server = tokio::spawn(async move {
            tonic::transport::Server::builder()
                .add_service(pm_service)
                .serve_with_incoming_shutdown(uds_stream, async {
                    let _ = shutdown_rx.await;
                })
                .await
                .unwrap();
        });

        let channel = dd_procmgr_client::connect(&sock_path).await.unwrap();
        ProcessManagerClient::new(channel)
            .list(proto::ListRequest {})
            .await
            .unwrap();
        let _ = shutdown_tx.send(());
        server.await.unwrap();

        let euid = nix::unistd::Uid::effective().as_raw();
        assert_eq!(*seen.lock().unwrap(), Some(Some(euid)));
    }

    #[tokio::test]
    async fn test_enforced_policy_denies_non_root_mutations() {
        // Root is allowed, so the denial assertions cannot run. A successful
        // ReloadConfig is the enforced allow path over a real socket.
        if nix::unistd::Uid::effective().is_root() {
            let (mut client, _shutdown) = start_test_server_with_catalog(
                LoadedCatalog::valid(vec![]),
                CallerPolicy::from_enforce(true),
            )
            .await;
            client
                .reload_config(proto::ReloadConfigRequest {})
                .await
                .unwrap();
            return;
        }
        let (mut client, _shutdown) = start_test_server_with_catalog(
            LoadedCatalog::valid(vec![sleep_process_def("target")]),
            CallerPolicy::from_enforce(true),
        )
        .await;

        let (cmd, args) = test_helpers::true_cmd();
        let err = client
            .create(proto::CreateRequest {
                name: "injected".to_string(),
                command: cmd.to_string(),
                args,
                auto_start: Some(false),
                ..Default::default()
            })
            .await
            .unwrap_err();
        assert_requires_root(&err);

        // The guard runs before request validation.
        let err = client
            .create(proto::CreateRequest {
                name: "empty".to_string(),
                command: String::new(),
                ..Default::default()
            })
            .await
            .unwrap_err();
        assert_requires_root(&err);

        let err = client
            .start(proto::StartRequest {
                name_or_uuid: "target".to_string(),
            })
            .await
            .unwrap_err();
        assert_requires_root(&err);

        let err = client
            .stop(proto::StopRequest {
                name_or_uuid: "target".to_string(),
            })
            .await
            .unwrap_err();
        assert_requires_root(&err);

        // The guard runs before the not-found lookup.
        let err = client
            .stop(proto::StopRequest {
                name_or_uuid: "missing".to_string(),
            })
            .await
            .unwrap_err();
        assert_requires_root(&err);

        let err = client
            .reload_config(proto::ReloadConfigRequest {})
            .await
            .unwrap_err();
        assert_requires_root(&err);

        let listed = client
            .list(proto::ListRequest {})
            .await
            .unwrap()
            .into_inner();
        assert_eq!(listed.processes.len(), 1);
        assert_eq!(listed.processes[0].name, "target");
        assert_eq!(
            listed.processes[0].state,
            proto::ProcessState::Created as i32
        );
        assert_eq!(listed.processes[0].pid, 0);

        let detail = client
            .describe(proto::DescribeRequest {
                name_or_uuid: "target".to_string(),
            })
            .await
            .unwrap()
            .into_inner()
            .detail
            .unwrap();
        assert_eq!(detail.state, proto::ProcessState::Created as i32);
        assert_eq!(detail.pid, 0);

        let status = client
            .get_status(proto::GetStatusRequest {})
            .await
            .unwrap()
            .into_inner();
        assert_eq!(status.total_processes, 1);
        assert_eq!(status.created_processes, 1);
        assert_eq!(status.running_processes, 0);

        let config = client
            .get_config(proto::GetConfigRequest {})
            .await
            .unwrap()
            .into_inner();
        assert_eq!(config.loaded_processes, 1);
        assert_eq!(config.runtime_processes, 0);
    }

    /// A request with no peer credential is denied while enforcing, whatever
    /// uid runs the test. This keeps every handler's guard covered under root,
    /// where the socket test above skips the denial assertions.
    #[tokio::test]
    async fn test_enforced_policy_denies_requests_without_peer_credential() {
        use super::proto::process_manager_server::ProcessManager as _;

        let mgr = ProcessManager::new(
            Arc::new(StaticConfigLoader::with_catalog(LoadedCatalog::valid(
                vec![],
            ))),
            Arc::new(crate::uuid_gen::V4UuidGenerator),
        );
        // No event loop: a handler missing its guard fails fast instead of
        // waiting for a reply.
        let (cmd_tx, _) = mpsc::channel::<Command>(1);
        let svc = ProcessManagerService::with_caller_policy(
            mgr,
            cmd_tx,
            CallerPolicy::from_enforce(true),
        );

        let err = svc
            .create(tonic::Request::new(proto::CreateRequest::default()))
            .await
            .unwrap_err();
        assert_requires_root(&err);

        let err = svc
            .start(tonic::Request::new(proto::StartRequest::default()))
            .await
            .unwrap_err();
        assert_requires_root(&err);

        let err = svc
            .stop(tonic::Request::new(proto::StopRequest::default()))
            .await
            .unwrap_err();
        assert_requires_root(&err);

        let err = svc
            .reload_config(tonic::Request::new(proto::ReloadConfigRequest {}))
            .await
            .unwrap_err();
        assert_requires_root(&err);
    }

    #[tokio::test]
    async fn test_unenforced_policy_allows_reload_config() {
        let (mut client, _shutdown) = start_test_server_with_catalog(
            LoadedCatalog::valid(vec![]),
            CallerPolicy::from_enforce(false),
        )
        .await;

        client
            .reload_config(proto::ReloadConfigRequest {})
            .await
            .unwrap();
    }
}
