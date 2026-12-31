// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubelet

package kubelet

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/config/env"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

// The host metadata payload (also built for flares) asks for the kubelet version.
// A Cluster Checks Runner has no local Kubelet, so it must not try to reach one.
func TestGetMetadataSkippedOnCLCRunner(t *testing.T) {
	env.SetFeatures(t, env.Kubernetes)
	cfg := configmock.New(t)
	cfg.SetInTest("clc_runner_enabled", true)
	cfg.SetInTest("config_providers", []map[string]interface{}{{"name": "clusterchecks"}})

	_, err := GetMetadata()
	require.ErrorIs(t, err, errCLCRunner)
}
