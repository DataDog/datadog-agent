// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package installer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	winawshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host/windows"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/installer/windows/consts"
)

type testDDOptionsMSI struct {
	BaseSuite
}

// TestInstallPassesArbitraryDDOptionsAndRedactsSecrets proves that a supported
// non-secret property without a Property-table row reaches setup while secret
// option values remain redacted from a standard verbose MSI log.
func TestInstallPassesArbitraryDDOptionsAndRedactsSecrets(t *testing.T) {
	e2e.Run(t, &testDDOptionsMSI{},
		e2e.WithProvisioner(winawshost.ProvisionerNoAgentNoFakeIntake()))
}

func (s *testDDOptionsMSI) TestDirectOptionsAreForwardedAndSecretsRedacted() {
	const (
		hostnameMarker = "msi-direct-hostname-canary-7f4d2a"
		directAPIKey   = "dd-api-key-canary-direct-7f4d2a"
		legacyAPIKey   = "dd-api-key-canary-legacy-7f4d2a"
		appKeyCanary   = "dd-app-key-canary-7f4d2a"
		rumTokenCanary = "dd-rum-token-canary-7f4d2a"
		installLog     = "dd-options-install.log"
	)

	installer, ok := s.Installer().(*DatadogInstaller)
	s.Require().True(ok, "the MSI log is stored by the DatadogInstaller implementation")
	for _, logFile := range []string{installLog, "dd-options-uninstall.log"} {
		if err := os.Remove(filepath.Join(installer.outputDir, logFile)); err != nil && !os.IsNotExist(err) {
			s.Require().NoError(err, "should remove stale log before retrying")
		}
	}

	installErr := installer.Install(
		WithMSILogFile(installLog),
		WithMSIVerboseLog(),
		WithMSIArg("APIKEY="+legacyAPIKey),
		WithMSIArg("DD_API_KEY="+directAPIKey),
		WithMSIArg("SITE=datadoghq.eu"),
		// Quote the empty value so msiexec does not consume the following property as DD_SITE's value.
		WithMSIArg(`DD_SITE=""`),
		// DD_HOSTNAME is supported but has no Property-table row; it is secure across the client-to-server boundary.
		WithMSIArg("DD_HOSTNAME="+hostnameMarker),
		WithMSIArg("DD_APP_KEY="+appKeyCanary),
		WithMSIArg("DD_RUM_CLIENT_TOKEN="+rumTokenCanary),
	)
	s.T().Cleanup(func() {
		if err := installer.Uninstall(WithMSILogFile("dd-options-uninstall.log")); err != nil {
			if installErr == nil {
				s.T().Errorf("should uninstall Agent after the test: %v", err)
			} else {
				s.T().Logf("could not uninstall after failed MSI install: %v", err)
			}
		}
	})
	s.Require().NoError(installErr)
	s.Require().NoError(s.WaitForAgentService("Running"))

	configBytes, err := s.Env().RemoteHost.ReadFile(consts.ConfigPath)
	s.Require().NoError(err, "should read the generated Agent configuration")
	config := string(configBytes)
	s.Require().Contains(config, hostnameMarker, "the non-secret direct MSI option should reach setup")
	s.Require().Contains(config, "datadoghq.eu", "an empty DD_SITE must not override the legacy SITE property")
	s.Require().Contains(config, legacyAPIKey, "the MSI APIKEY property should be used instead of the exe-only DD_API_KEY option")
	s.Require().NotContains(config, directAPIKey, "DD_API_KEY is not forwarded by the MSI-to-installer setup handoff")

	logBytes, err := os.ReadFile(filepath.Join(installer.outputDir, installLog))
	s.Require().NoError(err, "should collect the standard verbose MSI log")
	msiLog := string(logBytes)
	s.Require().Contains(msiLog, hostnameMarker, "verbose MSI logs should include a non-secret property marker")
	for _, canary := range []string{directAPIKey, legacyAPIKey, appKeyCanary, rumTokenCanary} {
		s.Require().NotContains(msiLog, canary, "MSI logs must redact supplied option values")
	}

}
