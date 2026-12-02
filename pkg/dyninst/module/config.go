// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package module

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"

	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/dyninst/actuator"
	"github.com/DataDog/datadog-agent/pkg/dyninst/dispatcher"
	"github.com/DataDog/datadog-agent/pkg/dyninst/eventbuf"
	"github.com/DataDog/datadog-agent/pkg/dyninst/loader"
	"github.com/DataDog/datadog-agent/pkg/dyninst/module/tombstone"
	"github.com/DataDog/datadog-agent/pkg/dyninst/object"
	"github.com/DataDog/datadog-agent/pkg/ebpf"
	sysconfig "github.com/DataDog/datadog-agent/pkg/system-probe/config"
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Config is the configuration for the dynamic instrumentation module.
type Config struct {
	ebpf.Config
	// Opportunistic enables prerequisite checks for automatically enabled DI.
	Opportunistic bool
	// The URL to upload logs (with or without snapshots) to.
	LogUploaderURL     string
	DiagsUploaderURL   string
	SymDBUploadEnabled bool
	SymDBUploaderURL   string
	// ProbeTombstoneFilePath is the path to the tombstone file used to detect
	// if we crashed while loading programs. Empty means don't use tombstone
	// file.
	ProbeTombstoneFilePath string
	// The directory for the persistent cache tracking SymDB uploads. If empty,
	// no cache will be used.
	SymDBCacheDir string

	// DiskCacheEnabled enables the disk cache for debug info.  If this is
	// false, no disk cache will be used and the debug info will be stored in
	// memory.
	DiskCacheEnabled bool
	// DiskCacheConfig is the configuration for the disk cache for debug info.
	DiskCacheConfig object.DiskCacheConfig

	// ActuatorConfig is the configuration for the actuator.
	ActuatorConfig actuator.Config

	TestingKnobs struct {
		NewLoader                 func(...loader.Option) (*loader.Loader, error)
		LoaderOptions             []loader.Option
		IRGeneratorOverride       func(IRGenerator) IRGenerator
		ProcessSubscriberOverride func(ProcessSubscriber) ProcessSubscriber
		TombstoneSleepKnobs       tombstone.WaitTestingKnobs
		// SinkOverride, if set, is invoked once per program load. It receives
		// the production sink along with handles to the eventbuf state owned
		// by that sink, so tests can both forward events and assert on
		// userspace-side invariants (Buffer.Len/Bytes, Budget.Used). The
		// returned dispatcher.Sink is registered in place of the production
		// sink.
		SinkOverride func(
			real dispatcher.Sink,
			buffer *eventbuf.Buffer,
			budget *eventbuf.Budget,
		) dispatcher.Sink
		// OnLoaderReady, if set, is invoked once during module construction
		// after the loader has been created (and before the dispatcher takes
		// ownership of its readers). Tests use this to observe
		// OutputReader().AvailableBytes().
		OnLoaderReady func(l *loader.Loader)
		// OnProgramLoaded, if set, is invoked once per program load with the
		// loaded *loader.Program, before the sink is registered. Tests use
		// this to observe DropNotifyLostAt().
		OnProgramLoaded func(prog *loader.Program)
	}
}

// NewConfig creates a new Config object.
func NewConfig(agentConfig *sysconfigtypes.Config) (*Config, error) {
	traceAgentURL := getTraceAgentURL(os.Getenv)
	cacheConfig, cacheEnabled, err := getDebugInfoDiskCacheConfig()
	if err != nil {
		return nil, err
	}

	stateDir := dynamicInstrumentationStateDir()
	c := &Config{
		Config:                 *ebpf.NewConfig(),
		Opportunistic:          agentConfig != nil && agentConfig.DynamicInstrumentationAutoEnabled,
		LogUploaderURL:         withPath(traceAgentURL, logUploaderPath),
		DiagsUploaderURL:       withPath(traceAgentURL, diagsUploaderPath),
		SymDBUploadEnabled:     pkgconfigsetup.SystemProbe().GetBool("dynamic_instrumentation.symdb_upload_enabled"),
		SymDBUploaderURL:       withPath(traceAgentURL, symdbUploaderPath),
		SymDBCacheDir:          filepath.Join(stateDir, "symdb-uploads"),
		ProbeTombstoneFilePath: filepath.Join(stateDir, "debugger-probes-tombstone.json"),
		DiskCacheEnabled:       cacheEnabled,
		DiskCacheConfig:        cacheConfig,
		ActuatorConfig: actuator.Config{
			CircuitBreakerConfig: getCircuitBreakerConfig(),
		},
	}
	return c, nil
}

// dynamicInstrumentationStateDir returns the directory under which dynamic
// instrumentation persists its writable state (tombstone and SymDB upload
// cache). It lives under run_path (a root-owned directory) rather than a
// world-writable location like /tmp, so an unprivileged user cannot pre-create
// the path or plant symlinks that root would follow when writing.
func dynamicInstrumentationStateDir() string {
	return filepath.Join(defaultpaths.GetDefaultRunPath(), "system-probe", "dynamic-instrumentation")
}

const diNS = "dynamic_instrumentation"

func getDebugInfoDiskCacheConfig() (
	cacheConfig object.DiskCacheConfig, enabled bool, err error,
) {
	cfg := pkgconfigsetup.SystemProbe()
	sysconfig.Adjust(cfg)
	key := func(k string) string {
		return sysconfig.FullKeyPath(diNS, "debug_info_disk_cache", k)
	}
	getUint64 := func(k string) (uint64, error) {
		kk := key(k)
		v := cfg.GetInt64(kk)
		if v < 0 {
			return 0, fmt.Errorf("%s must be non-negative, got %d", kk, v)
		}
		return uint64(v), nil
	}

	enabled = cfg.GetBool(key("enabled"))
	cacheConfig.DirPath = cfg.GetString(key("dir"))
	maxTotalBytes, err := getUint64("max_total_bytes")
	if err != nil {
		return object.DiskCacheConfig{}, false, err
	}
	cacheConfig.MaxTotalBytes = maxTotalBytes
	requiredDiskSpaceBytes, err := getUint64("required_disk_space_bytes")
	if err != nil {
		return object.DiskCacheConfig{}, false, err
	}
	cacheConfig.RequiredDiskSpaceBytes = requiredDiskSpaceBytes
	cacheConfig.RequiredDiskSpacePercent = cfg.GetFloat64(key("required_disk_space_percent"))
	return
}

func getCircuitBreakerConfig() actuator.CircuitBreakerConfig {
	cfg := pkgconfigsetup.SystemProbe()
	sysconfig.Adjust(cfg)
	key := func(k string) string {
		return sysconfig.FullKeyPath(diNS, "circuit_breaker", k)
	}
	return actuator.CircuitBreakerConfig{
		Interval:          cfg.GetDuration(key("interval")),
		PerProbeCPULimit:  cfg.GetFloat64(key("per_probe_cpu_limit")),
		AllProbesCPULimit: cfg.GetFloat64(key("all_probes_cpu_limit")),
		InterruptOverhead: cfg.GetDuration(key("interrupt_overhead")),
	}
}

func withPath(u url.URL, path string) string {
	u.Path = path
	return u.String()
}

const (
	agentHostEnvVar  = "DD_AGENT_HOST"
	defaultAgentHost = "localhost"

	traceAgentPortEnvVar  = "DD_TRACE_AGENT_PORT"
	defaultTraceAgentPort = "8126"

	traceAgentURLEnvVar = "DD_TRACE_AGENT_URL"

	logUploaderPath   = "/debugger/v2/input"
	diagsUploaderPath = "/debugger/v1/diagnostics"
	symdbUploaderPath = "/symdb/v1/input"
)

var errSchemeRequired = errors.New("scheme is required")

// Parse the trace agent URL from the environment variables, falling back to the
// default.
//
// TODO: Support unix socket via DD_AGENT_UNIX_DOMAIN_SOCKET.
//
// This is inspired by https://github.com/DataDog/dd-trace-java/blob/76639fbb/internal-api/src/main/java/datadog/trace/api/Config.java#L1356-L1429
func getTraceAgentURL(getEnv func(string) string) url.URL {
	if traceAgentURL := getEnv(traceAgentURLEnvVar); traceAgentURL != "" {
		u, err := url.Parse(traceAgentURL)
		if err == nil && u.Scheme == "" {
			err = errSchemeRequired
		}
		if err == nil {
			return *u
		}
		log.Warnf(
			"%s is not properly configured: %v. ignoring",
			traceAgentURLEnvVar, err,
		)
	}
	host := getEnv(agentHostEnvVar)
	if host == "" {
		host = defaultAgentHost
	}
	port := getEnv(traceAgentPortEnvVar)
	if port == "" {
		port = defaultTraceAgentPort
	}
	if _, err := strconv.Atoi(port); err != nil {
		log.Warnf(
			"%s is not a valid port: %v. ignoring",
			traceAgentPortEnvVar, err,
		)
		port = defaultTraceAgentPort
	}
	return url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort(host, port),
	}
}
