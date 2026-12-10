// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package kindprovisioner

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
)

func setOptionalEnv(t *testing.T, key string, val *string) {
	t.Helper()
	t.Setenv(key, "")
	if val == nil {
		require.NoError(t, os.Unsetenv(key))
		return
	}
	t.Setenv(key, *val)
}

func ptr(s string) *string { return &s }

func TestProvisionerSelection(t *testing.T) {
	store := parameters.NewEnvStore(runner.EnvPrefix)

	tests := []struct {
		name           string
		provisionerEnv *string
		devLocalEnv    *string
		wantIDPrefix   string
		wantPanicSub   string
	}{
		{
			name:         "unset defaults to aws kind",
			wantIDPrefix: "aws-kind-",
		},
		{
			name:           "empty string defaults to aws kind",
			provisionerEnv: ptr(""),
			wantIDPrefix:   "aws-kind-",
		},
		{
			name:           "explicit kind selects aws kind",
			provisionerEnv: ptr("kind"),
			wantIDPrefix:   "aws-kind-",
		},
		{
			name:           "uppercase kind selects aws kind",
			provisionerEnv: ptr("KIND"),
			devLocalEnv:    ptr("false"),
			wantIDPrefix:   "aws-kind-",
		},
		{
			name:         "unset with dev local selects local kind",
			devLocalEnv:  ptr("true"),
			wantIDPrefix: "local-kind-",
		},
		{
			name:           "kind with dev local selects local kind",
			provisionerEnv: ptr("kind"),
			devLocalEnv:    ptr("true"),
			wantIDPrefix:   "local-kind-",
		},
		{
			name:           "kind-local selects local kind",
			provisionerEnv: ptr("kind-local"),
			wantIDPrefix:   "local-kind-",
		},
		{
			name:           "uppercase kind-local selects local kind",
			provisionerEnv: ptr("KIND-LOCAL"),
			devLocalEnv:    ptr("false"),
			wantIDPrefix:   "local-kind-",
		},
		{
			name:           "eks panics",
			provisionerEnv: ptr("eks"),
			wantPanicSub:   `unsupported E2E_PROVISIONER "eks"`,
		},
		{
			name:           "aks panics",
			provisionerEnv: ptr("aks"),
			wantPanicSub:   `unsupported E2E_PROVISIONER "aks"`,
		},
		{
			name:           "gke panics",
			provisionerEnv: ptr("gke"),
			wantPanicSub:   `unsupported E2E_PROVISIONER "gke"`,
		},
		{
			name:           "gke-autopilot panics",
			provisionerEnv: ptr("gke-autopilot"),
			wantPanicSub:   `unsupported E2E_PROVISIONER "gke-autopilot"`,
		},
		{
			name:           "openshift panics",
			provisionerEnv: ptr("openshift"),
			wantPanicSub:   `unsupported E2E_PROVISIONER "openshift"`,
		},
		{
			name:           "openshift with dev local still panics",
			provisionerEnv: ptr("openshift"),
			devLocalEnv:    ptr("true"),
			wantPanicSub:   `unsupported E2E_PROVISIONER "openshift"`,
		},
		{
			name:           "openshift-local panics",
			provisionerEnv: ptr("openshift-local"),
			wantPanicSub:   `unsupported E2E_PROVISIONER "openshift-local"`,
		},
		{
			name:           "whitespace-only provisioner panics",
			provisionerEnv: ptr(" "),
			wantPanicSub:   `unsupported E2E_PROVISIONER " "`,
		},
		{
			name:           "unknown provisioner panics",
			provisionerEnv: ptr("unknown"),
			wantPanicSub:   `unsupported E2E_PROVISIONER "unknown"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setOptionalEnv(t, "E2E_PROVISIONER", tc.provisionerEnv)
			setOptionalEnv(t, "E2E_DEV_LOCAL", tc.devLocalEnv)
			setOptionalEnv(t, "E2E_STACK_PARAMS", nil)

			if tc.wantPanicSub != "" {
				var recovered any
				func() {
					defer func() { recovered = recover() }()
					_ = provisionerForStore(Options{}, store)
				}()
				require.NotNil(t, recovered, "expected panic for unsupported E2E_PROVISIONER")
				err, ok := recovered.(error)
				require.True(t, ok, "expected error panic, got %T: %v", recovered, recovered)
				require.ErrorContains(t, err, tc.wantPanicSub)
				return
			}

			prov := provisionerForStore(Options{}, store)
			require.NotNil(t, prov)
			require.True(t, strings.HasPrefix(prov.ID(), tc.wantIDPrefix),
				"expected provisioner ID with prefix %q, got %q", tc.wantIDPrefix, prov.ID())
		})
	}
}
