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

// fixupCommonRootPaths rewrites full-agent schema defaults that point at
// writable state so they follow DD_COMMON_ROOT. Without a common root the
// schema defaults are left untouched.
func fixupCommonRootPaths(config pkgconfigmodel.Config) {
	if !defaultpaths.CommonRootEnabled() {
		return
	}
	config.Set("anomaly_detection.recording.output_dir", defaultpaths.GetDefaultAnomalyDetectionRecordingDir(), pkgconfigmodel.SourceDefault)
	config.Set("private_action_runner.restricted_shell.privileged.socket", defaultpaths.GetDefaultRShellPrivilegedSocket(), pkgconfigmodel.SourceDefault)
}
