// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

// Package configstreambootstrap holds the global-config-builder helpers the configstreamconsumer
// component delegates to. Lives outside comp/ because the pkgconfigusage depguard blocks
// pkg/config/setup imports from comp/.
package configstreambootstrap

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	pkgtoken "github.com/DataDog/datadog-agent/pkg/api/security"
	"github.com/DataDog/datadog-agent/pkg/api/security/cert"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	pkglog "github.com/DataDog/datadog-agent/pkg/util/log"
)

// Settings is the bounded set of values resolved from env+YAML before dial.
// Everything else comes from the streamed snapshot.
type Settings struct {
	AuthTokenFilePath  string
	IPCCertFilePath    string
	CmdHost            string
	CmdPort            int
	VSockAddr          string
	RARRegistryEnabled bool
}

// ReadBaseSettings returns the bootstrap settings from the global config (defaults + env layer).
func ReadBaseSettings() Settings {
	b := pkgconfigsetup.Datadog()
	return Settings{
		AuthTokenFilePath:  b.GetString("auth_token_file_path"),
		IPCCertFilePath:    b.GetString("ipc_cert_file_path"),
		CmdHost:            b.GetString("cmd_host"),
		CmdPort:            b.GetInt("cmd_port"),
		VSockAddr:          b.GetString("vsock_addr"),
		RARRegistryEnabled: b.GetBool("remote_agent.registry.enabled"),
	}
}

// SeedGlobalBuilder writes bootstrap values to the global builder. configFile is recorded
// as ConfigFileUsed so pkg/api/security[/cert] fallback paths resolve next to datadog.yaml.
func SeedGlobalBuilder(s Settings, configFile string) {
	b := pkgconfigsetup.GlobalConfigBuilder()
	if configFile != "" {
		b.SetConfigFile(configFile)
	}
	if s.AuthTokenFilePath != "" {
		b.Set("auth_token_file_path", s.AuthTokenFilePath, pkgconfigmodel.SourceFile)
	}
	if s.IPCCertFilePath != "" {
		b.Set("ipc_cert_file_path", s.IPCCertFilePath, pkgconfigmodel.SourceFile)
	}
	b.Set("cmd_host", s.CmdHost, pkgconfigmodel.SourceFile)
	b.Set("cmd_port", s.CmdPort, pkgconfigmodel.SourceFile)
	if s.VSockAddr != "" {
		b.Set("vsock_addr", s.VSockAddr, pkgconfigmodel.SourceFile)
	}
	b.Set("remote_agent.registry.enabled", s.RARRegistryEnabled, pkgconfigmodel.SourceFile)

	// Resolve fallback paths (next-to-datadog.yaml or next-to-auth_token) and persist them
	// so subsequent GetString calls return concrete paths instead of empty strings.
	pkgtoken.PersistAuthTokenFilepath(b)
	cert.PersistCertFilepath(b)
}

var (
	// Captured on the startup goroutine, read on the consumer's stream goroutine.
	ignoredEnvVarsMu        sync.Mutex
	capturedEnvVars         []string
	capturedEnvVarKeys      []string
	lastIgnoredEnvVarReport []string
)

// DisableLocalEnvLayer drops the env layer so local DD_* vars can't override streamed values,
// recording what it held so the settings can be named in a warning afterwards.
func DisableLocalEnvLayer(clientName string) {
	control, ok := pkgconfigsetup.Datadog().(pkgconfigmodel.EnvVarControl)
	if !ok {
		pkglog.Errorf("configstreamconsumer[%s]: config does not implement EnvVarControl, so local DD_* env vars will keep overriding streamed values", clientName)
		return
	}
	envSettings := control.EnvVarSettings()
	ignoredEnvVarsMu.Lock()
	capturedEnvVars = describeEnvSettings(envSettings)
	capturedEnvVarKeys = slices.Sorted(maps.Keys(envSettings))
	ignoredEnvVarsMu.Unlock()
	control.ClearEnvVars()
	pkglog.Infof("configstreamconsumer[%s]: local env-var layer disabled", clientName)
}

// describeEnvSettings renders each setting as "key (DD_VAR)", sorted. Names only, never values:
// several of these settings are credentials.
func describeEnvSettings(envSettings map[string][]string) []string {
	described := make([]string, 0, len(envSettings))
	for key, envVars := range envSettings {
		described = append(described, fmt.Sprintf("%s (%s)", key, strings.Join(envVars, " or ")))
	}
	slices.Sort(described)
	return described
}

// ReportIgnoredEnvVars warns about the settings a local DD_* var tried to set, consuming the
// captured state so it reports at most once, and returns their keys, sorted.
func ReportIgnoredEnvVars(clientName string) []string {
	ignoredEnvVarsMu.Lock()
	ignored, keys := capturedEnvVars, capturedEnvVarKeys
	capturedEnvVars, capturedEnvVarKeys = nil, nil
	lastIgnoredEnvVarReport = ignored
	ignoredEnvVarsMu.Unlock()

	if len(ignored) == 0 {
		return nil
	}
	pkglog.Warnf("configstreamconsumer[%s]: these settings were set by DD_* env vars on this process, which config streaming ignores; set them on the core Agent instead: %s",
		clientName, strings.Join(ignored, ", "))
	return keys
}

// IPCCertFilepath returns the configured ipc_cert_file_path.
func IPCCertFilepath() string {
	return pkgconfigsetup.Datadog().GetString("ipc_cert_file_path")
}

// Config returns the global config builder the streamed settings are written to.
func Config() pkgconfigmodel.Config {
	return pkgconfigsetup.Datadog()
}

// SystemProbeConfig returns the system-probe config object. The stream never writes to it: it holds
// the system-probe schema, which the core Agent does not know.
func SystemProbeConfig() pkgconfigmodel.Config {
	return pkgconfigsetup.SystemProbe()
}
