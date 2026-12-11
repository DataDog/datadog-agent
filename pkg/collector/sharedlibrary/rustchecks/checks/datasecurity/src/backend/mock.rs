// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! Test-only scan engine returning caller-controlled data. It stands in for
//! Postgres (`platform: postgres`) so check tests get the Postgres result.

use std::cell::RefCell;

use anyhow::Result;

use super::{ScanData, ScanEngine};
use crate::config::SubTask;

thread_local! {
    static DATA: RefCell<ScanData> = RefCell::new(ScanData::default());
}

/// Sets the [`ScanData`] the mock engine returns from `fetch_data`.
pub(crate) fn set_data(data: ScanData) {
    DATA.with(|d| *d.borrow_mut() = data);
}

pub(super) struct MockEngine;
pub(super) const ENGINE: MockEngine = MockEngine;

impl ScanEngine for MockEngine {
    fn name(&self) -> &'static str {
        "postgres"
    }

    fn fetch_data(&self, _sub_task: &SubTask) -> Result<ScanData> {
        Ok(DATA.with(|d| d.borrow().clone()))
    }
}
