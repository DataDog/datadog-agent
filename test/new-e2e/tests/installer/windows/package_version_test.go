// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package installer

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestNewVersionFromPackageVersion(t *testing.T) {
	tests := []struct {
		packageVersion string
		version        string
	}{
		{packageVersion: "7.75.0-1", version: "7.75.0"},
		{packageVersion: "7.75.0-2", version: "7.75.0"},
		{packageVersion: "7.75.0-12", version: "7.75.0"},
		{packageVersion: "7.75.0", version: "7.75.0"},
		{packageVersion: "7.75.0-rc.1-1", version: "7.75.0-rc.1"},
		{packageVersion: "0.52.0-dev.b282e14.glci1291404213.g7ff18a26-1", version: "0.52.0-dev.b282e14.glci1291404213.g7ff18a26"},
		{packageVersion: "3.19.0-pipeline.67299728.beta.sha-c05ddfb1-2", version: "3.19.0-pipeline.67299728.beta.sha-c05ddfb1"},
		{packageVersion: "", version: ""},
	}
	for _, tt := range tests {
		t.Run(tt.packageVersion, func(t *testing.T) {
			v := NewVersionFromPackageVersion(tt.packageVersion)
			assert.Equal(t, tt.version, v.Version())
			assert.Equal(t, tt.packageVersion, v.PackageVersion())
		})
	}
}
