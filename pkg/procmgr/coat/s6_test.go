// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package coat

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Outputs captured from s6-svstat in a published Agent image.
func TestS6SvstatReportsUp(t *testing.T) {
	tests := []struct {
		name string
		out  string
		want bool
	}{
		{"up", "up (pid 453) 25 seconds\n", true},
		{"down after a clean exit", "down (exitcode 0) 25 seconds, normally up, ready 25 seconds\n", false},
		{"empty", "", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, s6SvstatReportsUp(test.out))
		})
	}
}
