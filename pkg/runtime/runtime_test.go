// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package runtime

import (
	"errors"
	"os"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAutoMaxProcs(t *testing.T) {

	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(0))

	// let's change at runtime to 2 threads
	runtime.GOMAXPROCS(2)
	assert.Equal(t, 2, runtime.GOMAXPROCS(0))

	tests := []struct {
		maxProcsValue string
		expected      int
	}{
		{
			maxProcsValue: "500m",
			expected:      2,
		},
		{
			maxProcsValue: "1000m",
			expected:      2,
		},
		{
			maxProcsValue: "1500m",
			expected:      2,
		},
		{
			maxProcsValue: "1999m",
			expected:      2,
		},
		{
			maxProcsValue: "2000m",
			expected:      2,
		},
		{
			maxProcsValue: "3000m",
			expected:      3,
		},
	}
	for _, test := range tests {
		t.Run(test.maxProcsValue, func(t *testing.T) {
			t.Setenv("GOMAXPROCS", test.maxProcsValue)
			// set new limit
			SetMaxProcs()
			assert.Equal(t, test.expected, runtime.GOMAXPROCS(0))
		})
	}
}

// unsetGOMAXPROCSEnv removes GOMAXPROCS from the environment for the duration of
// the test, restoring it afterwards. The CI runner may export GOMAXPROCS even
// though the tests below need it unset.
func unsetGOMAXPROCSEnv(t *testing.T) {
	t.Helper()
	value, wasSet := os.LookupEnv("GOMAXPROCS")
	if wasSet {
		os.Unsetenv("GOMAXPROCS")
	}
	t.Cleanup(func() {
		if wasSet {
			_ = os.Setenv("GOMAXPROCS", value)
		}
	})
}

func TestSetMaxProcsCapWithoutCPULimit(t *testing.T) {
	originalAutoSetMaxProcs := autoSetMaxProcs
	defer func() { autoSetMaxProcs = originalAutoSetMaxProcs }()

	tests := []struct {
		name string
		// quotaDetected is what the stubbed automaxprocs reports. When true, the
		// stub also sets GOMAXPROCS to quotaProcs, mimicking a quota-derived value;
		// when false, it leaves GOMAXPROCS alone like automaxprocs does without a
		// quota.
		quotaDetected bool
		quotaProcs    int
		autoSetErr    error
		// envGOMAXPROCS, when non-empty, is exported as GOMAXPROCS for the test.
		envGOMAXPROCS string
		// initialProcs simulates the host CPU count (the value GOMAXPROCS holds
		// when SetMaxProcs is called).
		initialProcs int
		// capProcs is passed to WithMaxProcsWithoutCPULimit; 0 also covers the
		// "cap disabled" case when useCap is false.
		useCap      bool
		capProcs    int
		expected    int
		expectedSet bool
	}{
		{
			name:          "cpu quota detected: GOMAXPROCS unchanged",
			quotaDetected: true,
			quotaProcs:    4,
			initialProcs:  16,
			useCap:        true,
			capProcs:      2,
			expected:      4,
			expectedSet:   true,
		},
		{
			name:         "no quota, no env var: capped",
			initialProcs: 16,
			useCap:       true,
			capProcs:     8,
			expected:     8,
			expectedSet:  true,
		},
		{
			// The Go runtime parses an integer GOMAXPROCS at process start, so
			// this test simulates that by presetting the runtime to the env
			// value; SetMaxProcs itself must leave it alone and not apply the
			// cap.
			name:          "no quota, integer env var set: env var wins",
			envGOMAXPROCS: "12",
			initialProcs:  12,
			useCap:        true,
			capProcs:      8,
			expected:      12,
			expectedSet:   true,
		},
		{
			name:          "no quota, millicpu env var set: env var wins",
			envGOMAXPROCS: "3000m",
			initialProcs:  16,
			useCap:        true,
			capProcs:      8,
			expected:      3,
			expectedSet:   true,
		},
		{
			// An integer env var is not applied here (the Go runtime parses it at
			// startup), so a millicpu value is used to make the precedence
			// observable: the env var overrides both the quota-derived value and
			// the cap.
			name:          "cpu quota detected, env var set: env var wins over quota",
			quotaDetected: true,
			quotaProcs:    4,
			envGOMAXPROCS: "3000m",
			initialProcs:  16,
			useCap:        true,
			capProcs:      8,
			expected:      3,
			expectedSet:   true,
		},
		{
			name:          "no quota, unparsable env var set: no cap applied",
			envGOMAXPROCS: "abc",
			initialProcs:  16,
			useCap:        true,
			capProcs:      8,
			expected:      16,
			expectedSet:   true,
		},
		{
			name:         "no quota, cap of 0: disabled",
			initialProcs: 16,
			useCap:       true,
			capProcs:     0,
			expected:     16,
			expectedSet:  true,
		},
		{
			name:         "no quota, cap below floor: clamped to floor",
			initialProcs: 16,
			useCap:       true,
			capProcs:     1,
			expected:     2,
			expectedSet:  true,
		},
		{
			name:         "no quota, GOMAXPROCS below cap: never raised",
			initialProcs: 4,
			useCap:       true,
			capProcs:     8,
			expected:     4,
			expectedSet:  true,
		},
		{
			name:         "no cap configured: unchanged",
			initialProcs: 16,
			expected:     16,
			expectedSet:  true,
		},
		{
			name:         "automaxprocs error: no cap applied",
			autoSetErr:   errors.New("cgroup read failed"),
			initialProcs: 16,
			useCap:       true,
			capProcs:     8,
			expected:     16,
			expectedSet:  false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			unsetGOMAXPROCSEnv(t)
			if test.envGOMAXPROCS != "" {
				t.Setenv("GOMAXPROCS", test.envGOMAXPROCS)
			}

			autoSetMaxProcs = func(int) (bool, error) {
				if test.quotaDetected {
					runtime.GOMAXPROCS(test.quotaProcs)
				}
				return test.quotaDetected, test.autoSetErr
			}

			defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(0))
			runtime.GOMAXPROCS(test.initialProcs)

			var set bool
			if test.useCap {
				set = SetMaxProcs(WithMaxProcsWithoutCPULimit(test.capProcs))
			} else {
				set = SetMaxProcs()
			}

			assert.Equal(t, test.expected, runtime.GOMAXPROCS(0))
			assert.Equal(t, test.expectedSet, set)
		})
	}
}
