// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package client

import (
	"fmt"
	"strings"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/os"

	wincommand "github.com/DataDog/datadog-agent/test/e2e-framework/components/windows/command"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client/agentclientparams"
)

type agentHostExecutor struct {
	baseCommand string
	host        *Host
}

func newAgentHostExecutor(osFamily os.Family, host *Host, params *agentclientparams.Params) agentCommandExecutor {
	var baseCommand string
	switch osFamily {
	case os.WindowsFamily:
		installPath := params.AgentInstallPath
		if len(installPath) == 0 {
			installPath = DefaultWindowsAgentInstallPath(host)
		}
		fmt.Printf("Using default install path: %s\n", installPath)
		baseCommand = fmt.Sprintf(`& "%s\bin\agent.exe"`, installPath)
	case os.LinuxFamily:
		baseCommand = "sudo datadog-agent"
	case os.MacOSFamily:
		// Commands run over SSH use a non-interactive, non-login shell, which never sources
		// /etc/zprofile, so PATH stays at sshd's minimal default and never picks up
		// /usr/local/bin, where the .dmg links the binary. sudo is required for the same reason
		// as on Linux: auth_token is only readable by root.
		baseCommand = "sudo /usr/local/bin/datadog-agent"
	case os.AIXFamily:
		// /usr/bin/datadog-agent is on the default PATH and sessions run as root
		baseCommand = "datadog-agent"
	default:
		panic(fmt.Sprintf("unsupported OS family: %v", osFamily))
	}

	return &agentHostExecutor{
		baseCommand: baseCommand,
		host:        host,
	}
}

func (ae agentHostExecutor) execute(arguments []string) (string, error) {
	parameters := ""
	if len(arguments) > 0 {
		parameters = `"` + strings.Join(arguments, `" "`) + `"`
	}

	return ae.host.Execute(ae.baseCommand + " " + parameters)
}

func (ae agentHostExecutor) restart() error {
	var cmd string
	switch ae.host.osFamily {
	case os.WindowsFamily:
		cmd = "Restart-Service -Name datadogagent"
	case os.AIXFamily:
		// SRC: stopsrc is asynchronous, wait for the subsystem to be down
		// before starting it again, or startsrc refuses with "already active"
		cmd = "stopsrc -s datadog-agent; i=0; while lssrc -s datadog-agent 2>/dev/null | tail -1 | grep -qE 'active|stopping'; do sleep 1; i=`expr $i + 1`; [ $i -gt 30 ] && break; done; startsrc -s datadog-agent"
	default:
		cmd = "sudo systemctl restart datadog-agent"
	}
	_, err := ae.host.Execute(cmd)
	return err
}

// DefaultWindowsAgentInstallPath returns a reasonable default for the AgentInstallPath.
//
// If the Agent is installed, the installPath is read from the registry.
// If the registry key is not found, returns the default install path.
func DefaultWindowsAgentInstallPath(host *Host) string {
	path, err := host.Execute(wincommand.GetInstallPathFromRegistry())
	if err != nil {
		path = wincommand.DefaultInstallPath
	}
	return strings.TrimSpace(path)
}
