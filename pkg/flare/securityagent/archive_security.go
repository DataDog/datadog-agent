// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package securityagent contains flare logic for the security agent
package securityagent

import (
	"context"
	"os"

	flarehelpers "github.com/DataDog/datadog-agent/comp/core/flare/helpers"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	"github.com/DataDog/datadog-agent/comp/core/status"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/flare/common"
	"github.com/DataDog/datadog-agent/pkg/util/hostname"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// CreateSecurityAgentArchive packages up the files
func CreateSecurityAgentArchive(cfg, syscfg model.Reader, local bool, logFilePath string, statusComponent status.Component, client ipc.HTTPClient) (string, error) {
	flareHostname, _ := hostname.Get(context.Background())
	fb, err := flarehelpers.NewFlareBuilder(flareHostname, local, flaretypes.FlareArgs{})
	if err != nil {
		return "", err
	}
	createSecurityAgentArchive(cfg, syscfg, fb, logFilePath, statusComponent, client)

	return fb.Save()
}

// createSecurityAgentArchive packages up the files
func createSecurityAgentArchive(cfg, syscfg model.Reader, fb flaretypes.FlareBuilder, logFilePath string, statusComponent status.Component, client ipc.HTTPClient) {
	ctx := context.Background()
	// If the request against the API does not go through we don't collect the status log.
	if fb.IsLocal() {
		fb.AddFile("local", []byte("")) //nolint:errcheck
	} else {
		// The Status will be unavailable unless the agent is running.
		// Only zip it up if the agent is running
		err := fb.AddFileFromFunc("security-agent-status.log", func() ([]byte, error) {
			return statusComponent.GetStatus("text", false)
		})
		if err != nil {
			log.Infof("Error getting the status of the Security Agent, %q", err)
			return
		}
	}

	common.GetDefaultLogFiles(fb, logFilePath)
	common.GetConfigFiles(cfg, fb, map[string]string{})
	getComplianceFiles(ctx, cfg, fb)                                                            //nolint:errcheck
	getRuntimeFiles(ctx, syscfg, fb)                                                            //nolint:errcheck
	common.GetExpVar(ctx, cfg, fb, client)                                                      //nolint:errcheck
	fb.AddFileFromFunc("envvars.log", func() ([]byte, error) { return common.GetEnvVars(cfg) }) //nolint:errcheck

	addSecurityAgentPlatformSpecificEntries(ctx, syscfg, fb)
}

func getComplianceFiles(_ context.Context, cfg model.Reader, fb flaretypes.FlareBuilder) error {
	compDir := cfg.GetString("compliance_config.dir")

	return fb.CopyDirTo(compDir, "compliance.d", func(path string) bool {
		f, err := os.Lstat(path)
		if err != nil {
			return false
		}
		return f.Mode()&os.ModeSymlink == 0
	})
}

func getRuntimeFiles(_ context.Context, syscfg model.Reader, fb flaretypes.FlareBuilder) error {
	runtimeDir := syscfg.GetString("runtime_security_config.policies.dir")

	return fb.CopyDirTo(runtimeDir, "runtime-security.d", func(path string) bool {
		f, err := os.Lstat(path)
		if err != nil {
			return false
		}
		return f.Mode()&os.ModeSymlink == 0
	})
}
