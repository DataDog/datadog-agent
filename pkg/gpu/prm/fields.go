// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

// Package prm defines GPU Performance Resource Metrics query metadata.
package prm

import "github.com/NVIDIA/go-nvml/pkg/nvml"

const (
	PPCNTGroupPLR = 0x22
)

// PLRCounterFields defines the counters returned by PPCNT group 0x22.
var PLRCounterFields = []string{
	"nvlink.plr.rx.codes",
	"nvlink.plr.rx.code_err",
	"nvlink.plr.rx.uncorrectable_code",
	"nvlink.plr.tx.codes",
	"nvlink.plr.tx.retry_codes",
	"nvlink.plr.tx.retry_events",
	"nvlink.plr.tx.sync_events",
	"nvlink.plr.codes_loss",
	"nvlink.plr.tx.retry_events_within_t_sec_max",
}

// Typed PRM counter IDs for the NVLink recovery timing counters (PPCNT group 0x1A).
const (
	CounterIDTimeSinceLastRecovery        = int(nvml.PRM_COUNTER_ID_PPCNT_RECOVERY_CTRS_TIME_SINCE_LAST_RECOVERY)
	CounterIDTimeBetweenLastTwoRecoveries = int(nvml.PRM_COUNTER_ID_PPCNT_RECOVERY_CTRS_TIME_BETWEEN_LAST_TWO_RECOVERIES)
)

// RecoveryCounterIDs are the typed counters read for the NVLink recovery timing metrics.
var RecoveryCounterIDs = []int{
	CounterIDTimeSinceLastRecovery,
	CounterIDTimeBetweenLastTwoRecoveries,
}

// RecoveryCounterSaturated is the value the hardware reports when the elapsed time exceeds
// its 16-bit range (mlxlink shows it as "More than 1 min"). It is not a real measurement.
const RecoveryCounterSaturated = 65535
