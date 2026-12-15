// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package localinfra

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)


func TestParsePublishedPort(t *testing.T) {
	for _, tc := range []struct {
		out  string
		want int
	}{
		{"80/tcp -> 0.0.0.0:32768\n", 32768},
		{"80/tcp -> [::]:32769\n", 32769},
		{"80/tcp -> 0.0.0.0:32768\n80/tcp -> [::]:32768\n", 32768},
	} {
		port, err := parsePublishedPort(tc.out)
		require.NoError(t, err, tc.out)
		assert.Equal(t, tc.want, port, tc.out)
	}

	for _, out := range []string{"", "no mapping\n", "80/tcp -> not-a-port\n"} {
		_, err := parsePublishedPort(out)
		require.Error(t, err, "output %q", out)
	}
}

func TestFakeintakeContainerName(t *testing.T) {
	// The name is deterministic from the environment name, so teardown never
	// needs bookkeeping.
	assert.Equal(t, "dev-fakeintake", FakeintakeContainer("dev"))
}
