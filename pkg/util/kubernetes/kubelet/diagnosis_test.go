// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build docker && kubelet

package kubelet

import (
	"testing"

	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

// The "Kubelet availability" diagnosis runs in every flare. A Cluster Checks Runner
// has no local Kubelet, so it must report that instead of trying to reach one.
func TestDiagnoseSkippedOnCLCRunner(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("clc_runner_enabled", true)
	cfg.SetInTest("config_providers", []map[string]interface{}{{"name": "clusterchecks"}})

	require.ErrorIs(t, diagnose(), errCLCRunner)
}
