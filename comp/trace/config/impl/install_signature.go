// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package configimpl

import (
	"os"
	"path/filepath"

	"github.com/DataDog/datadog-agent/pkg/config/env"
	"github.com/DataDog/datadog-agent/pkg/trace/config"
	"github.com/DataDog/datadog-agent/pkg/util/installinfo"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	defaultInstallType          = "manual"
	defaultDockerInstallType    = "docker_manual"
	dockerSingleStepInstallType = "docker_single_step"
)

// applyOrCreateInstallSignature reads the install signature file next to the configuration file, or creates it when
// it doesn't exist. The core Agent uses the same function, so neither agent replaces a file that the other wrote, and
// both use the same signature.
func applyOrCreateInstallSignature(c *config.AgentConfig) {
	s := &c.InstallSignature
	if s.Found {
		return
	}

	if c.ConfigPath == "" {
		return
	}

	sig, err := installinfo.ReadOrCreateInstallSignature(filepath.Dir(c.ConfigPath), inferInstallTypeFromEnvironment())
	if err != nil {
		// If we can't read or persist it, don't use it
		log.Debugf("Unable to read or create the install signature: %v", err)
		return
	}
	*s = config.InstallSignatureConfig{
		Found:       true,
		InstallID:   sig.InstallID,
		InstallType: sig.InstallType,
		InstallTime: sig.InstallTime,
	}
}

func inferInstallTypeFromEnvironment() string {
	if env.IsContainerized() {
		if os.Getenv("DD_APM_ENABLED") != "" {
			return dockerSingleStepInstallType
		}
		return defaultDockerInstallType
	}
	return defaultInstallType
}
