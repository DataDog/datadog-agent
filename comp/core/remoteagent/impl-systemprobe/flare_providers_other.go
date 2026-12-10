// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !linux

package systemprobeimpl

import (
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	sysprobeconfig "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"
)

// linuxSystemProbeFlareProviders returns the Linux-only system-probe flare
// providers.
func linuxSystemProbeFlareProviders(_ sysprobeconfig.Component, _ string) []*flaretypes.FlareFiller {
	return nil
}
