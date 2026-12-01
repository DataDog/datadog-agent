// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package installer

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	winawshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host/windows"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/installer/windows/consts"
	windowscommon "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common"
)

//go:embed fixtures/msi_registration_snapshot.ps1
var msiRegistrationSnapshotScript []byte

type agentRegistrationRecoverySuite struct{ BaseSuite }

func TestAgentRegistrationRecovery(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &agentRegistrationRecoverySuite{},
		e2e.WithProvisioner(winawshost.ProvisionerNoAgentNoFakeIntake()))
}

// This intentionally removes registration for an installed MSI. Run only on a
// disposable VM; the retained recovery artifact is needed even if an assertion fails.
func (s *agentRegistrationRecoverySuite) TestRestoreInstalledAgentRegistration() {
	host := s.Env().RemoteHost
	s.Require().NoError(s.Installer().Install(WithMSIArg("DD_INSTALL_ONLY=1")))
	productCode, err := windowscommon.GetProductCodeByName(host, "Datadog Agent")
	s.Require().NoError(err)
	assertInstalled := func() {
		state, stateErr := host.Execute(fmt.Sprintf("(New-Object -ComObject WindowsInstaller.Installer).ProductState('%s')", productCode))
		s.Require().NoError(stateErr)
		s.Require().Equal("5", strings.TrimSpace(state), "Agent should be MSI-installed")
	}
	assertInstalled()
	root := fmt.Sprintf(`C:\msi-registration-recovery-%d`, time.Now().UnixNano())
	script := root + `\snapshot.ps1`
	_, err = host.Execute(fmt.Sprintf("New-Item -ItemType Directory -Force -Path '%s' | Out-Null", root))
	s.Require().NoError(err)
	_, err = host.WriteFile(script, msiRegistrationSnapshotScript)
	s.Require().NoError(err)
	runSnapshot := func(mode string) (string, error) {
		return host.Execute(fmt.Sprintf("& '%s' -Mode %s -Directory '%s'", script, mode, root))
	}
	output, err := runSnapshot("Save")
	s.Require().NoErrorf(err, "save and load-verify MSI registration: %s", output)

	backupPath := s.cleanAgentRegistration()
	output, err = runSnapshot("Changed")
	s.Require().NoErrorf(err, "cleanup did not alter installed registration: %s", output)
	// Restore the saved product registration and verify that a normal MSI
	// uninstall still works afterward. A failed assertion leaves this disposable
	// VM for investigation rather than trying another registry mutation.
	restore := fmt.Sprintf("& powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File '%s'", strings.TrimSuffix(backupPath, "registration.json")+"restore.ps1")
	output, err = host.Execute(restore)
	s.Require().NoErrorf(err, "restore from retained product-scoped backup: %s", output)
	output, err = runSnapshot("Compare")
	s.Require().NoErrorf(err, "Installer and Uninstall trees differ from original snapshot: %s", output)
	assertInstalled()
	s.Require().NoError(s.Installer().Uninstall())
}

// TestReinstallAgentAfterRegistrationCleanup checks that an MSI can register
// and start the Agent again after cleanup removed its previous registration.
// This intentionally exercises a disposable host, not Fleet's upgrade handoff.
func (s *agentRegistrationRecoverySuite) TestReinstallAgentAfterRegistrationCleanup() {
	host := s.Env().RemoteHost
	s.Require().NoError(s.Installer().Install(
		WithMSIArg("DD_INSTALL_ONLY=1"),
		WithMSILogFile("install-before-registration-cleanup.log"),
	))
	productCode, err := windowscommon.GetProductCodeByName(host, "Datadog Agent")
	s.Require().NoError(err)
	s.cleanAgentRegistration()
	state, err := host.Execute(fmt.Sprintf("(New-Object -ComObject WindowsInstaller.Installer).ProductState('%s')", productCode))
	s.Require().NoError(err)
	s.Require().Equal("-1", strings.TrimSpace(state), "the original Agent registration should be absent")

	s.Require().NoError(s.Installer().Install(WithMSILogFile("reinstall-after-registration-cleanup.log")))
	reinstalledCode, err := windowscommon.GetProductCodeByName(host, "Datadog Agent")
	s.Require().NoError(err)
	s.Require().Equal(productCode, reinstalledCode)
	state, err = host.Execute(fmt.Sprintf("(New-Object -ComObject WindowsInstaller.Installer).ProductState('%s')", reinstalledCode))
	s.Require().NoError(err)
	s.Require().Equal("5", strings.TrimSpace(state), "the reinstalled Agent should be MSI-installed")
	s.Require().NoError(s.WaitForAgentService("Running"))
	s.Require().Host(host).HasARunningDatadogAgentService()
	s.Require().NoError(s.Installer().Uninstall(WithMSILogFile("uninstall-after-registration-cleanup.log")))
}

// cleanAgentRegistration exercises the test-only command in the current MSI.
// It returns the retained product-scoped backup for the restore test.
func (s *agentRegistrationRecoverySuite) cleanAgentRegistration() string {
	s.T().Helper()
	command := fmt.Sprintf("$env:DD_TEST_MSI_REGISTRATION_RECOVERY='1'; & '%s' clean-agent-registration --confirm", consts.BinaryPath)
	output, err := s.Env().RemoteHost.Execute(command)
	var result struct {
		Detected    int
		Repaired    int
		BackupPaths []string
		Phase       string
	}
	parseErr := json.Unmarshal([]byte(strings.SplitN(output, "\n", 2)[0]), &result)
	s.Require().NoErrorf(err, "clean Agent registration: %s", output)
	s.Require().NoError(parseErr, "cleanup result: %s", output)
	s.Require().Equal("completed", result.Phase)
	s.Require().Positive(result.Repaired)
	s.Require().Equal(result.Detected, result.Repaired)
	s.Require().Len(result.BackupPaths, 1)
	return result.BackupPaths[0]
}
