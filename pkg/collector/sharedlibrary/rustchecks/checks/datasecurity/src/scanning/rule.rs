// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use dd_sds::{RegexRuleConfig, RootRuleConfig};
use serde::Deserialize;

#[derive(Debug, Deserialize, PartialEq)]
pub struct ScanningRule {
    pub id: String,
    /// Optional license/copyright notice attached to the rule. Defaults to empty
    /// when the config omits it.
    #[serde(default)]
    pub license: String,
    #[serde(flatten)]
    pub config: RootRuleConfig<RegexRuleConfig>,
}
