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

// BootstrapKeys are read locally before streaming starts, so streaming never replaces their local value.
var BootstrapKeys = map[string]struct{}{
	"auth_token_file_path":          {},
	"ipc_cert_file_path":            {},
	"cmd_host":                      {},
	"cmd_port":                      {},
	"vsock_addr":                    {},
	"remote_agent.registry.enabled": {},
	"remote_agent.configstream.consumer.enabled":        {},
	"remote_agent.configstream.consumer.shadow.enabled": {},
}

var (
	// Captured on the startup goroutine, read on the consumer's stream goroutine.
	ignoredEnvVarsMu        sync.Mutex
	capturedEnvVars         map[string]string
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
	captured := SuppliedEnvVars(control.EnvVarSettings())
	for key := range BootstrapKeys {
		delete(captured, key)
	}
	ignoredEnvVarsMu.Lock()
	capturedEnvVars = captured
	ignoredEnvVarsMu.Unlock()
	control.ClearEnvVars()
	pkglog.Infof("configstreamconsumer[%s]: local env-var layer disabled", clientName)
}

// SuppliedEnvVars returns, by setting, the env var that supplied its value, or all bound ones if unknown.
func SuppliedEnvVars(envVarSettings map[string][]string) map[string]string {
	supplied := make(map[string]string, len(envVarSettings))
	for key, envVars := range envVarSettings {
		supplied[key] = strings.Join(envVars, " or ")
	}
	return supplied
}

// DescribeByEnvVar renders each env var once as "DD_VAR (key, ...)", sorted. Names only, never values.
func DescribeByEnvVar(keys []string, envVarByKey map[string]string) []string {
	keysByEnvVar := make(map[string][]string)
	for _, key := range keys {
		envVar := envVarByKey[key]
		if envVar == "" {
			envVar = "unknown env var"
		}
		keysByEnvVar[envVar] = append(keysByEnvVar[envVar], key)
	}
	described := make([]string, 0, len(keysByEnvVar))
	for envVar, keys := range keysByEnvVar {
		slices.Sort(keys)
		described = append(described, fmt.Sprintf("%s (%s)", envVar, strings.Join(keys, ", ")))
	}
	slices.Sort(described)
	return described
}

// ReportIgnoredEnvVars warns once about the settings local DD_* vars set, and returns their keys, sorted.
func ReportIgnoredEnvVars(clientName string) []string {
	ignoredEnvVarsMu.Lock()
	captured := capturedEnvVars
	capturedEnvVars = nil
	keys := slices.Sorted(maps.Keys(captured))
	described := DescribeByEnvVar(keys, captured)
	lastIgnoredEnvVarReport = described
	ignoredEnvVarsMu.Unlock()

	if len(captured) == 0 {
		return nil
	}
	pkglog.Warnf("configstreamconsumer[%s]: these DD_* env vars on this process are ignored by config streaming; set them on the core Agent instead: %s",
		clientName, strings.Join(described, ", "))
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
