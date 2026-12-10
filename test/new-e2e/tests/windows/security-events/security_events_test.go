// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package securityevents contains E2E tests for the Windows Event Log check's dd_security_events presets.
package securityevents

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	scenwindows "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2/windows"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	winawshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host/windows"
	fakeintakeclient "github.com/DataDog/datadog-agent/test/fakeintake/client"
)

// dd_security_events is only handled by the Go check, which requires legacy_mode: false.
const uebaCheckConfig = `init_config:
  legacy_mode: false
instances:
  - dd_security_events: ueba
`

const (
	shareName = "ddsecevents"
	sharePath = `C:\ddsecevents`
	shareFile = "secret.txt"
)

type uebaSecurityEventsSuite struct {
	e2e.BaseSuite[environments.WindowsHost]
}

func TestUEBASecurityEventsWindows(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &uebaSecurityEventsSuite{}, e2e.WithProvisioner(winawshost.Provisioner(
		winawshost.WithRunOptions(
			scenwindows.WithAgentOptions(
				agentparams.WithAgentConfig("logs_enabled: true"),
				agentparams.WithIntegration("win32_event_log.d", uebaCheckConfig),
			),
		),
	)))
}

func (s *uebaSecurityEventsSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	host := s.Env().RemoteHost

	// 5145 is only written when the Detailed File Share audit subcategory is enabled,
	// which it is not by default.
	host.MustExecute(`auditpol /set /subcategory:"Detailed File Share" /success:enable`)
	host.MustExecute(`New-Item -ItemType Directory -Force '` + sharePath + `' | Out-Null; ` +
		`Set-Content '` + sharePath + `\` + shareFile + `' 'dd_security_events e2e'; ` +
		`if (-not (Get-SmbShare -Name ` + shareName + ` -ErrorAction SilentlyContinue)) { ` +
		`New-SmbShare -Name ` + shareName + ` -Path '` + sharePath + `' -ReadAccess 'Everyone' | Out-Null }`)
	s.T().Cleanup(func() {
		host.MustExecute(`Remove-SmbShare -Name ` + shareName + ` -Force -ErrorAction SilentlyContinue; ` +
			`Remove-Item -Recurse -Force '` + sharePath + `' -ErrorAction SilentlyContinue; ` +
			`auditpol /set /subcategory:"Detailed File Share" /success:disable`)
	})
}

// TestFileShareAccessEventReachesIntake checks the event that ueba adds on top of high:
// 5145, detailed file share access.
func (s *uebaSecurityEventsSuite) TestFileShareAccessEventReachesIntake() {
	host := s.Env().RemoteHost
	s.EventuallyWithT(func(c *assert.CollectT) {
		// Access the share on every tick: the check only reads events written after it starts.
		host.MustExecuteOn(c, `Get-Content '\\localhost\`+shareName+`\`+shareFile+`' | Out-Null`)

		// dd_security_events logs carry no service.
		logs, err := s.Env().FakeIntake.Client().FilterLogs("",
			fakeintakeclient.WithMessageContaining(`"EventID":"5145"`),
			fakeintakeclient.WithMessageContaining(shareFile),
		)
		require.NoError(c, err)
		require.NotEmpty(c, logs, "no 5145 event for %s received yet", shareFile)
		assert.Equal(c, "windows.events", logs[0].Source)
	}, 5*time.Minute, 10*time.Second)
}
