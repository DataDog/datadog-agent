// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package config

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
)

func TestParamsDefaultConfPathFollowsCommonRoot(t *testing.T) {
	tests := []struct {
		name     string
		root     string
		expected string
	}{
		{name: "no common root", root: "", expected: "/etc/datadog-agent"},
		{name: "default common root", root: "/opt/datadog-agent", expected: "/opt/datadog-agent/etc"},
		{name: "custom common root", root: "/custom/root", expected: "/custom/root/etc"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defaultpaths.SetCommonRootForTest(t, tt.root)

			require.Equal(t, tt.expected, NewAgentParams("").defaultConfPath)
			require.Equal(t, tt.expected, NewClusterAgentParams("").defaultConfPath)
			require.Equal(t, tt.expected, NewSecurityAgentParams(nil).defaultConfPath)
		})
	}
}
