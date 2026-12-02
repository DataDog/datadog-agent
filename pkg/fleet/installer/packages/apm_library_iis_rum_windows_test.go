// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package packages

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIISRumToolsCommand(t *testing.T) {
	cmd := iisRumToolsCommand(`C:\Program Files\O'Brien\datadog-apm-library-iis-rum\1.0.0`, "Install-Datadog-RUMModule")
	assert.Equal(t,
		`$ErrorActionPreference = 'Stop'; try { . 'C:\Program Files\O''Brien\datadog-apm-library-iis-rum\1.0.0\installer\RUMTools.ps1'; Install-Datadog-RUMModule -PackagePath 'C:\Program Files\O''Brien\datadog-apm-library-iis-rum\1.0.0' } catch { Write-Error $_; exit 1 }`,
		cmd)
}
