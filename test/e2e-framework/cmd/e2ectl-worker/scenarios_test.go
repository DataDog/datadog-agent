// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"strings"
	"testing"

	ec2config "github.com/DataDog/datadog-agent/test/e2e-framework/cmd/internal/envconfig/ec2host"
	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/internal/envconfig/fixtures"
	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/workerclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEC2SharedSchemaValidation(t *testing.T) {
	for _, params := range []string{"", "os: unknown", "os: ubuntu-22.04\narch: unknown", "os: ubuntu-22.04\nextra: x", "os: ubuntu-22.04\nfakeintake: true"} {
		if _, err := buildEC2Host(params, fixtures.Config{FakeIntake: true}); err == nil {
			t.Fatalf("executor should reject invalid parameters: %q", params)
		}
	}
	for _, enabled := range []bool{false, true} {
		// Construction only: no Pulumi execution, credentials or cloud calls.
		exec, err := buildEC2Host("os: ubuntu-22.04\narch: amd64", fixtures.Config{FakeIntake: enabled})
		require.NoError(t, err)
		assert.NotNil(t, exec.Provision)
		assert.NotNil(t, exec.Destroy)
	}
}

func TestExecutorRejectsOldProtocolBeforeProvisioning(t *testing.T) {
	err := runJob(workerclient.Job{Base: workerclient.BaseEC2Host, Action: workerclient.ActionProvision})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "incompatible", "old requests must fail before using defaults or creating infrastructure")
}

// The executor's OS mapping and the shared config list must stay in lockstep:
// a value the CLI accepts must have an AMI mapping here, and a mapping without
// a config entry is dead code.
func TestOSMappingCoversSharedList(t *testing.T) {
	for _, os := range ec2config.OSes {
		if _, err := osDescriptor(os); err != nil {
			t.Errorf("config lists %q but the executor cannot map it: %v", os, err)
		}
	}
	if _, err := osDescriptor("unknown"); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Fatal("unknown OS must not silently become Ubuntu")
	}
}
