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

	// Discover recovery artifacts independently of the cleanup command's output.
	// Its JSON may be truncated or malformed after it has already removed entries.
	backupRoot := `C:\ProgramData\Datadog\Installer\msi-registry-backups`
	listBackups := func() ([]string, error) {
		out, listErr := host.Execute(fmt.Sprintf("if (Test-Path '%s') { Get-ChildItem -LiteralPath '%s' -Directory -Filter 'agent-registration-*' | Select-Object -ExpandProperty FullName }", backupRoot, backupRoot))
		if listErr != nil {
			return nil, listErr
		}
		if strings.TrimSpace(out) == "" {
			return nil, nil
		}
		return strings.Split(strings.TrimSpace(strings.ReplaceAll(out, "\r", "")), "\n"), nil
	}
	before, err := listBackups()
	s.Require().NoError(err)
	known := make(map[string]bool, len(before))
	for _, dir := range before {
		known[dir] = true
	}
	recovered := false
	defer func() {
		if recovered {
			return
		}
		backups, listErr := listBackups()
		if listErr != nil {
			s.T().Errorf("cannot locate MSI registration recovery artifacts: %v; full hive snapshots retained at %s", listErr, root)
			return
		}
		for _, dir := range backups {
			if known[dir] {
				continue
			}
			restore := fmt.Sprintf("& powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File '%s\\restore.ps1'", dir)
			out, restoreErr := host.Execute(restore)
			if restoreErr != nil {
				s.T().Errorf("could not restore MSI registration from %s: %v: %s", dir, restoreErr, out)
			}
		}
		out, compareErr := runSnapshot("Compare")
		if compareErr != nil {
			s.T().Errorf("MSI registration was not fully restored; full hive snapshots retained at %s: %v: %s", root, compareErr, out)
		}
	}()

	// The current-pipeline MSI must contain the installer built from this branch.
	// This test-only command is gated against accidental use outside E2E.
	command := fmt.Sprintf("$env:DD_TEST_MSI_REGISTRATION_RECOVERY='1'; & '%s' clean-agent-registration --confirm", consts.BinaryPath)
	output, err = host.Execute(command)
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
	output, err = runSnapshot("Changed")
	s.Require().NoErrorf(err, "cleanup did not alter installed registration: %s", output)
	// Run the same recovery as the failure path, then verify the full snapshot.
	// Leave the defer armed until restoration and subsequent uninstall succeed.
	backups, err := listBackups()
	s.Require().NoError(err)
	for _, dir := range backups {
		if !known[dir] {
			out, restoreErr := host.Execute(fmt.Sprintf("& powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File '%s\\restore.ps1'", dir))
			s.Require().NoErrorf(restoreErr, "restore from %s: %s", dir, out)
		}
	}
	output, err = runSnapshot("Compare")
	s.Require().NoErrorf(err, "Installer and Uninstall trees differ from original snapshot: %s", output)
	assertInstalled()
	recovered = true
	// Retries reuse infrastructure; don't leave an installed MSI for the next run.
	s.Require().NoError(s.Installer().Uninstall())
}
