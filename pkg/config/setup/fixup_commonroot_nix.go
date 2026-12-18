// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build netbsd || openbsd || solaris || dragonfly || linux || aix

package setup

import (
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
)

func fixupCommonRootPaths(config pkgconfigmodel.Config) {
	if !defaultpaths.CommonRootEnabled() {
		return
	}
	config.Set("anomaly_detection.recording.output_dir", defaultpaths.GetDefaultAnomalyDetectionRecordingDir(), pkgconfigmodel.SourceDefault)
}
