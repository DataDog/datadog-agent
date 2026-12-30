// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package installtest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	windowsCommon "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common"
	windowsAgent "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common/agent"
)

// TestInstallCrossVolume verifies Agent install, uninstall rollback,
// and clean uninstall when PROJECTLOCATION, APPLICATIONDATADIRECTORY, and %SystemTemp%
// reside on separate NTFS volumes (mounted via diskpart-backed VHDX files).
func TestInstallCrossVolume(t *testing.T) {
	s := &testInstallCrossVolumeSuite{}
	Run(t, s)
}

type testInstallCrossVolumeSuite struct {
	baseAgentMSISuite
}

func mountTestVHDX(t *testing.T, vm *components.RemoteHost, vhdPath string, sizeMB int, driveLetter string) {
	t.Helper()
	cmd := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$dir = Split-Path -Parent '%s'
New-Item -ItemType Directory -Force -Path $dir | Out-Null
if (Test-Path '%s') { Remove-Item -Force '%s' }
$script = @"
create vdisk file="%s" maximum=%d type=expandable
select vdisk file="%s"
attach vdisk
create partition primary
format fs=ntfs quick label=DDTEST_%s
assign letter=%s
"@
$sf = Join-Path $dir "dp_mount_%s.txt"
$script | Set-Content -Encoding ascii $sf
diskpart /s $sf | Out-Null
if ($LASTEXITCODE -ne 0) { throw "diskpart mount failed with exit code $LASTEXITCODE" }
`, vhdPath, vhdPath, vhdPath, vhdPath, sizeMB, vhdPath, driveLetter, driveLetter, driveLetter)
	_, err := vm.Execute(cmd)
	if err != nil {
		t.Fatalf("failed to mount test VHDX %s as %s:: %v", vhdPath, driveLetter, err)
	}
}

func detachTestVHDX(vm *components.RemoteHost, vhdPath string) {
	cmd := fmt.Sprintf(`if (Test-Path '%s') {
  $dir = Split-Path -Parent '%s'
  $sf = Join-Path $dir "dp_detach_$([guid]::NewGuid().ToString('N')).txt"
  @("select vdisk file=`+"`"+`"%s`+"`"+`"", "detach vdisk") | Set-Content -Encoding ascii $sf
  diskpart /s $sf | Out-Null
  Remove-Item -Force '%s' -ErrorAction SilentlyContinue
  Remove-Item -Force $sf -ErrorAction SilentlyContinue
}`, vhdPath, vhdPath, vhdPath, vhdPath)
	_, _ = vm.Execute(cmd)
}

func (s *testInstallCrossVolumeSuite) TestInstallCrossVolume() {
	vm := s.Env().RemoteHost

	vhdInstall := `C:\ddtest-vhds\install.vhdx`
	vhdConfig := `C:\ddtest-vhds\config.vhdx`

	mountTestVHDX(s.T(), vm, vhdInstall, 4096, "R")
	defer detachTestVHDX(vm, vhdInstall)
	mountTestVHDX(s.T(), vm, vhdConfig, 1024, "S")
	defer detachTestVHDX(vm, vhdConfig)

	// Remove Users write permission from the install drive root so PROJECTLOCATION does not inherit writable permissions.
	_, err := vm.Execute(`icacls.exe R:\ /remove Users ; icacls.exe R:\ /grant Users:"(OI)(CI)(RX)"`)
	s.Require().NoError(err)

	installPath := `R:\Datadog Agent`
	configRoot := `S:\Datadog`

	tester := s.newTester(vm,
		WithExpectedInstallPath(installPath),
		WithExpectedConfigRoot(configRoot),
	)

	// Install Agent across separate volumes (C: temp, R: install, S: config).
	_ = s.installAgentPackage(vm, s.AgentPackage,
		windowsAgent.WithProjectLocation(installPath),
		windowsAgent.WithApplicationDataDirectory(configRoot),
	)

	if !tester.TestInstallExpectations(s.T()) {
		s.Require().FailNow("stopping test after a required install expectation failed")
	}

	// Verify uninstall rollback restores embedded3 on the alternate install volume (WINA-140 / WINA-2538).
	s.Run("uninstall rollback restores embedded3 on alternate volume", func() {
		productCode, err := windowsAgent.GetDatadogAgentProductCode(vm)
		s.Require().NoError(err)
		logFile := filepath.Join(s.SessionOutputDir(), "uninstall-rollback.log")
		err = windowsCommon.UninstallMSI(vm, productCode, "WIXFAILWHENDEFERRED=1", logFile)
		s.Require().Error(err, "expected uninstall with WIXFAILWHENDEFERRED=1 to fail and roll back")

		logBytes, err := os.ReadFile(logFile)
		s.Require().NoError(err)
		logBytes, err = windowsCommon.ConvertUTF16ToUTF8(logBytes)
		s.Require().NoError(err)
		logText := string(logBytes)
		s.Require().True(strings.Contains(logText, "FailWhenDeferred"), "expected injected deferred failure to be reached")
		s.Require().True(strings.Contains(logText, "StageEmbeddedPythonRollback"), "expected StageEmbeddedPythonRollback to run")
		s.Require().True(strings.Contains(logText, "Restoring \""), "expected staged embedded3 to be restored during rollback")

		out, err := vm.Execute(fmt.Sprintf(`& "%s\embedded3\python.exe" -c "import datadog_checks.base; print('ok')"`, installPath))
		s.Require().NoError(err, "embedded3 Python should remain usable after uninstall rollback")
		s.Require().Contains(out, "ok")
	})

	// Clean uninstall must remove the staged embedded3 and empty install directory on R:.
	s.uninstallAgentAndRunUninstallTests(tester)
}
