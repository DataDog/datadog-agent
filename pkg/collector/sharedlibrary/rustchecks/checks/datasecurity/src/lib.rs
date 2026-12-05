// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use shlib_core::generate_ffi;

mod backend;
mod check;
use check::check;

mod config;
mod constants;
mod proto;
mod result;
mod scanning;
mod version;
use version::VERSION;

generate_ffi!(check, VERSION);
