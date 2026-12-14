// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux || darwin

package config

import (
	"fmt"
	"path/filepath"
	"runtime"

	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
)

// system-probe on macOS has always read /etc/datadog-agent, unlike the core agent.
const darwinDefaultConfigDir = "/etc/datadog-agent"

func getDefaultConfigDir() string {
	if runtime.GOOS == "darwin" {
		return darwinDefaultConfigDir
	}
	return defaultpaths.GetDefaultConfPath()
}

// ValidateSocketAddress validates that the sysprobe socket config option is of the correct format.
func ValidateSocketAddress(sockPath string) error {
	if !filepath.IsAbs(sockPath) {
		return fmt.Errorf("socket path must be an absolute file path: `%s`", sockPath)
	}
	return nil
}
