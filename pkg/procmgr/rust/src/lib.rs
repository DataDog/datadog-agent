// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

pub mod agent_yaml;
#[cfg(test)]
mod aio_catalog;
mod clock;
pub mod command;
pub mod config;
pub mod config_gate;
#[cfg(test)]
mod darwin_catalog;
pub mod env;
#[cfg(all(test, windows))]
mod fleet_data_plane_template;
#[cfg(all(test, windows))]
mod fleet_process_template;
#[cfg(all(test, windows))]
mod fleet_security_template;
#[cfg(all(test, windows))]
mod fleet_sysprobe_template;
#[cfg(all(test, windows))]
mod fleet_template_support;
#[cfg(all(test, windows))]
mod fleet_trace_template;
pub mod grpc;
mod handle;
pub mod logging;
pub mod manager;
pub mod ordering;
pub mod platform;
pub mod process;
#[cfg(windows)]
pub mod service;
pub mod shutdown;
mod spawn;
pub mod state;
mod stop;
#[cfg(any(test, feature = "test-helpers"))]
pub mod test_helpers;
pub mod transport;
pub mod uuid_gen;
