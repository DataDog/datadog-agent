// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package setup

import (
	"testing"

	"github.com/stretchr/testify/assert"

	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
)

func TestFixupCommonRootPaths(t *testing.T) {
	const recordingDir = "anomaly_detection.recording.output_dir"

	t.Run("without common root keeps schema defaults", func(t *testing.T) {
		defaultpaths.SetCommonRootForTest(t, "")
		config := newTestConf(t)
		fixupCommonRootPaths(config)
		assert.Equal(t, "/var/run/datadog/anomaly_detection", config.GetString(recordingDir))
	})

	t.Run("with common root moves defaults under the root", func(t *testing.T) {
		defaultpaths.SetCommonRootForTest(t, "/opt/datadog-agent")
		config := newTestConf(t)
		fixupCommonRootPaths(config)
		assert.Equal(t, "/opt/datadog-agent/run/anomaly_detection", config.GetString(recordingDir))
		assert.Equal(t, pkgconfigmodel.SourceDefault, config.GetSource(recordingDir))
	})

	t.Run("with common root keeps user settings", func(t *testing.T) {
		defaultpaths.SetCommonRootForTest(t, "/opt/datadog-agent")
		config := newTestConf(t)
		config.Set(recordingDir, "/custom/recordings", pkgconfigmodel.SourceFile)
		fixupCommonRootPaths(config)
		assert.Equal(t, "/custom/recordings", config.GetString(recordingDir))
	})
}
