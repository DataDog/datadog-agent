// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package install

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client"
	windowscommon "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common"
)

// SetupExe runs the Datadog installer exe at installerURL, an https or file:// URL, on a Windows
// host with env.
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
