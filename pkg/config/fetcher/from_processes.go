// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package fetcher is a collection of high level helpers to pull the configuration from other agent processes
package fetcher

import (
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/config"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	ipchttp "github.com/DataDog/datadog-agent/comp/core/ipc/httphelpers"
	pkgconfighelper "github.com/DataDog/datadog-agent/pkg/config/helper"
	"github.com/DataDog/datadog-agent/pkg/config/settings"
	settingshttp "github.com/DataDog/datadog-agent/pkg/config/settings/http"
)

// securityAgentClient returns a client for the security-agent process's HTTPS settings API
func securityAgentClient(config config.Reader, client ipc.HTTPClient) (settings.Client, error) {
	port := config.GetInt("security_agent.cmd_port")
	if port <= 0 {
		return nil, fmt.Errorf("invalid security_agent.cmd_port -- %d", port)
	}

	timeout := config.GetDuration("server_timeout") * time.Second

	apiConfigURL := fmt.Sprintf("https://localhost:%v/agent/config", port)

	return settingshttp.NewSecureClient(client, apiConfigURL, "security-agent", ipchttp.WithTimeout(timeout)), nil
}

// SecurityAgentConfig fetch the configuration from the security-agent process by querying its HTTPS API
func SecurityAgentConfig(config config.Reader, client ipc.HTTPClient) (string, error) {
	settingsClient, err := securityAgentClient(config, client)
	if err != nil {
		return "", err
	}
	return settingsClient.FullConfig()
}

// SecurityAgentConfigBySource fetch all configuration layers from the security-agent process by querying its HTTPS API
func SecurityAgentConfigBySource(config config.Reader, client ipc.HTTPClient) (string, error) {
	settingsClient, err := securityAgentClient(config, client)
	if err != nil {
		return "", err
	}
	return settingsClient.FullConfigBySource()
}

// SecurityAgentSetting fetch the value of a single setting from the security-agent process by querying its HTTPS API.
// Only runtime settings, booleans and numbers are served.
func SecurityAgentSetting(config config.Reader, client ipc.HTTPClient, key string) (interface{}, error) {
	settingsClient, err := securityAgentClient(config, client)
	if err != nil {
		return nil, err
	}
	return settingsClient.Get(key)
}

// TraceAgentConfig fetch the configuration from the trace-agent process by querying its HTTPS API
func TraceAgentConfig(config config.Reader, client ipc.HTTPClient) (string, error) {
	port := config.GetInt("apm_config.debug.port")
	if port <= 0 {
		return "", fmt.Errorf("invalid apm_config.debug.port -- %d", port)
	}

	timeout := config.GetDuration("server_timeout") * time.Second

	ipcAddressWithPort := "https://" + net.JoinHostPort(pkgconfighelper.APMDebugHost(config), strconv.Itoa(port)) + "/config"

	settingsClient := settingshttp.NewSecureClient(client, ipcAddressWithPort, "trace-agent", ipchttp.WithTimeout(timeout))
	return settingsClient.FullConfig()
}

// processAgentClient returns a client for the process-agent process's HTTPS settings API
func processAgentClient(config config.Reader, client ipc.HTTPClient, path string) (settings.Client, error) {
	ipcAddress, err := pkgconfighelper.GetIPCAddress(config)
	if err != nil {
		return nil, err
	}

	port := config.GetInt("process_config.cmd_port")
	if port <= 0 {
		return nil, fmt.Errorf("invalid process_config.cmd_port -- %d", port)
	}

	ipcAddressWithPort := fmt.Sprintf("https://%s%s", net.JoinHostPort(ipcAddress, strconv.Itoa(port)), path)

	timeout := config.GetDuration("server_timeout") * time.Second

	return settingshttp.NewSecureClient(client, ipcAddressWithPort, "process-agent", ipchttp.WithTimeout(timeout)), nil
}

// ProcessAgentConfig fetch the configuration from the process-agent process by querying its HTTPS API
func ProcessAgentConfig(config config.Reader, client ipc.HTTPClient, getEntireConfig bool) (string, error) {
	path := "/config"
	if getEntireConfig {
		path += "/all"
	}
	settingsClient, err := processAgentClient(config, client, path)
	if err != nil {
		return "", err
	}
	return settingsClient.FullConfig()
}

// ProcessAgentSetting fetch the value of a single setting from the process-agent process by querying its HTTPS API.
// Only runtime settings, booleans and numbers are served.
func ProcessAgentSetting(config config.Reader, client ipc.HTTPClient, key string) (interface{}, error) {
	settingsClient, err := processAgentClient(config, client, "/config")
	if err != nil {
		return nil, err
	}
	return settingsClient.Get(key)
}
