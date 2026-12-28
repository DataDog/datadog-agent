// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package install

import (
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/packages"
	windowscommon "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common"
	windowsagent "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common/agent"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common/pipeline"
)

func agentWindows(host *components.RemoteHost, p *params) error {
	env := p.env()
	installerURL := "https://s3.amazonaws.com/dd-agent/datadog-installer-x86_64.exe"
	if p.pipelinePackages() {
		artifactURL, err := pipeline.GetPipelineArtifact(p.pipelineID, pipeline.AgentS3BucketTesting, pipeline.DefaultMajorVersion, func(artifact string) bool {
			return strings.Contains(artifact, "datadog-installer") && strings.HasSuffix(artifact, ".exe")
		})
		if err != nil {
			return err
		}
		installerURL = artifactURL
		maps.Copy(env, packages.PipelineEnv(p.pipelineID, host.Architecture))
	} else if p.stagingPackages != "" {
		version := strings.ReplaceAll(p.stagingPackages, "~", "-")
		installerURL = fmt.Sprintf("https://install.datad0g.com/builds/beta/datadog-installer-%s-1-x86_64.exe", version)
		env["DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_AGENT"] = version + "-1"
		env["DD_INSTALLER_REGISTRY_URL_AGENT_PACKAGE"] = packages.BetaRegistry
	}
	maps.Copy(env, p.pinnedStableEnvironment())
	if p.stablePackageVersion != nil {
		installerURL = p.stableInstallerURL()
	}
	_, err := SetupExe(host, installerURL, env)
	return err
}

func (p *params) stableInstallerURL() string {
	return fmt.Sprintf("https://s3.amazonaws.com/dd-agent/datadog-installer-%s-x86_64.exe", *p.stablePackageVersion)
}

func uninstallWindows(t *testing.T, host *components.RemoteHost) error {
	if err := windowsagent.UninstallAgent(host, filepath.Join(t.TempDir(), "uninstall.log")); err != nil {
		return err
	}
	_, err := host.Execute(`cmd /c rmdir /s /q "C:\ProgramData\Datadog"`)
	return err
}

// SetupExe runs the Datadog installer exe at installerURL, an https or file:// URL, with env.
func SetupExe(host *components.RemoteHost, installerURL string, env map[string]string) (string, error) {
	if localPath, ok := strings.CutPrefix(installerURL, "file://"); ok {
		remotePath, err := windowscommon.GetTemporaryFile(host)
		if err != nil {
			return "", err
		}
		remotePath += filepath.Ext(localPath)
		host.CopyFile(localPath, remotePath)
		return host.Execute(fmt.Sprintf(`& "%s"`, remotePath), client.WithEnvVariables(env))
	}
	// TLS 1.2 must be enabled explicitly on Windows Server 2016. The proxy is set on the WebClient
	// because the system proxy is not applied in the SSH session.
	return host.Execute(fmt.Sprintf(`[System.Net.ServicePointManager]::SecurityProtocol = [System.Net.ServicePointManager]::SecurityProtocol -bor 3072;
		$tempFile = [System.IO.Path]::GetTempFileName() + ".exe";
		$wc = New-Object System.Net.WebClient;
		if ($env:DD_PROXY_HTTPS) { $wc.Proxy = [System.Net.WebProxy]::new($env:DD_PROXY_HTTPS) }
		elseif ($env:DD_PROXY_HTTP) { $wc.Proxy = [System.Net.WebProxy]::new($env:DD_PROXY_HTTP) };
		for ($i=0; $i -lt 3; $i++) {
			try {
				$wc.DownloadFile("%s", $tempFile);
				break
			} catch {
				if ($i -eq 2) { throw }
				Start-Sleep -Seconds 5
			}
		};
		& $tempFile`, installerURL), client.WithEnvVariables(env))
}
