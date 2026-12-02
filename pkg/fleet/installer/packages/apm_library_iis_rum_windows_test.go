// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package packages

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIISRumToolsCommand(t *testing.T) {
	cmd := iisRumToolsCommand(`C:\Program Files\O'Brien\datadog-apm-library-iis-rum\1.0.0`, "Install-Datadog-RUMModule")
	assert.Equal(t,
		`$ErrorActionPreference = 'Stop'; . 'C:\Program Files\O''Brien\datadog-apm-library-iis-rum\1.0.0\installer\RUMTools.ps1'; Install-Datadog-RUMModule -PackagePath 'C:\Program Files\O''Brien\datadog-apm-library-iis-rum\1.0.0'`,
		cmd)
}

func TestIISConfigReferencesIISRumVersion(t *testing.T) {
	const pkgPath = `C:\ProgramData\Datadog\Installer\packages\datadog-apm-library-iis-rum\1.0.0`
	tests := []struct {
		name   string
		config string
		want   bool
	}{
		{"referenced", `<add name="DatadogRumModule" image="C:\ProgramData\Datadog\Installer\packages\datadog-apm-library-iis-rum\1.0.0\library\injector_IIS.dll" />`, true},
		{"different case", `<add image="c:\programdata\datadog\installer\packages\DATADOG-APM-LIBRARY-IIS-RUM\1.0.0\Library\Injector_IIS.dll" />`, true},
		{"other version", `<add image="C:\ProgramData\Datadog\Installer\packages\datadog-apm-library-iis-rum\1.1.0\library\injector_IIS.dll" />`, false},
		{"no reference", `<globalModules><add name="UriCacheModule" image="%windir%\System32\inetsrv\cachuri.dll" /></globalModules>`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, iisConfigReferencesIISRumVersion(tt.config, pkgPath))
		})
	}
}

func TestPreRemoveAPMLibraryIISRumSkipsUpgrade(t *testing.T) {
	assert.NoError(t, preRemoveAPMLibraryIISRum(HookContext{Context: context.Background(), Upgrade: true}))
}
