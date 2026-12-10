// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build jmx

//nolint:revive // TODO(AML) Fix revive linter
package jmxfetch

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"go.yaml.in/yaml/v3"

	jmxlogger "github.com/DataDog/datadog-agent/comp/agent/jmxlogger/def"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	dogstatsdConfig "github.com/DataDog/datadog-agent/comp/dogstatsd/config"
	dogstatsdServer "github.com/DataDog/datadog-agent/comp/dogstatsd/server/def"
	pkgconfighelper "github.com/DataDog/datadog-agent/pkg/config/helper"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/status/health"
	jmxStatus "github.com/DataDog/datadog-agent/pkg/status/jmx"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	netutil "github.com/DataDog/datadog-agent/pkg/util/net"
)

const (
	jmxJarName                        = "jmxfetch.jar"
	jmxMainClass                      = "org.datadog.jmxfetch.App"
	defaultJmxCommand                 = "collect"
	defaultJvmMaxMemoryAllocation     = " -Xmx200m"
	defaultJvmInitialMemoryAllocation = " -Xms50m"
	jvmCgroupMemoryAwareness          = " -XX:+UnlockExperimentalVMOptions -XX:+UseCGroupMemoryLimitForHeap"
	jvmContainerSupport               = " -XX:+UseContainerSupport"
	defaultJavaBinPath                = "java"
	defaultLogLevel                   = "info"

	// serialFilterOption accepts the classes JMX over RMI, Open MBean data and common JDK exceptions use. Proxy
	// stubs are checked by generated class name: com.sun.proxy on JDK 8-15, jdk.proxyN on JDK 16+.
	serialFilterOption = "-Djdk.serialFilter=" +
		"java.lang.*;java.lang.reflect.Proxy;com.sun.proxy.$Proxy*;jdk.proxy*;" +
		"java.lang.reflect.InvocationTargetException;java.lang.reflect.UndeclaredThrowableException;" +
		"java.math.*;java.util.*;java.util.concurrent.**;java.io.*;java.sql.*;" +
		"java.rmi.*;java.rmi.dgc.*;java.rmi.server.RemoteObject;java.rmi.server.RemoteStub;" +
		"java.rmi.server.RemoteObjectInvocationHandler;java.rmi.server.UID;java.rmi.server.ObjID;" +
		"javax.management.**;javax.rmi.ssl.*;javax.net.ssl.*;" +
		"java.security.GeneralSecurityException;javax.security.auth.login.*;" +
		"!*"
)

var (
	jmxLogLevelMap = map[string]string{
		"trace":    "TRACE",
		"debug":    "DEBUG",
		"info":     "INFO",
		"warn":     "WARN",
		"warning":  "WARN",
		"error":    "ERROR",
		"err":      "ERROR",
		"critical": "FATAL",
		"off":      "OFF",
	}
	jvmCgroupMemoryIncompatOptions = []string{
		"Xmx",
		"XX:MaxHeapSize",
		"Xms",
		"XX:InitialHeapSize",
	}
)

// JMXFetch represent a jmxfetch instance.
type JMXFetch struct {
	JavaBinPath        string
	JavaOptions        string
	JavaToolsJarPath   string
	JavaCustomJarPaths []string
	LogLevel           string
	Command            string
	Reporter           JMXReporter
	Checks             []string
	DSD                dogstatsdServer.Component
	IPCPort            int
	IPCHost            string
	Output             func(...interface{})
	cmd                *exec.Cmd
	managed            bool
	shutdown           chan struct{}
	stopped            chan struct{}
	logger             jmxlogger.Component
	ipcComp            ipc.Component
}

// JMXReporter supports different way of reporting the data it has fetched.
type JMXReporter string

var (
	// ReporterStatsd reports the output to statsd.
	ReporterStatsd JMXReporter = "statsd" // default one
	// ReporterConsole reports the output into the console as plain text
	ReporterConsole JMXReporter = "console"
	// ReporterJSON reports the output into the console as json
	ReporterJSON JMXReporter = "json"
)

// checkInstanceCfg lists the config options on the instance against which we make some sanity checks
// on how they're configured. All the other options should be checked on JMXFetch's side.
type checkInstanceCfg struct {
	JavaBinPath      string `yaml:"java_bin_path,omitempty"`
	JavaOptions      string `yaml:"java_options,omitempty"`
	ToolsJarPath     string `yaml:"tools_jar_path,omitempty"`
	ProcessNameRegex string `yaml:"process_name_regex,omitempty"`
}

type checkInitCfg struct {
	CustomJarPaths []string `yaml:"custom_jar_paths,omitempty"`
	ToolsJarPath   string   `yaml:"tools_jar_path,omitempty"`
	JavaBinPath    string   `yaml:"java_bin_path,omitempty"`
	JavaOptions    string   `yaml:"java_options,omitempty"`
}

func NewJMXFetch(logger jmxlogger.Component, ipc ipc.Component) *JMXFetch {
	return &JMXFetch{
		logger:  logger,
		ipcComp: ipc,
	}
}

// Monitor monitors this JMXFetch instance, waiting for JMX to stop. Gracefully handles restarting the JMXFetch process.
func (j *JMXFetch) Monitor() {
	limiter := newRestartLimiter(pkgconfigsetup.Datadog().GetInt("jmx_max_restarts"), float64(pkgconfigsetup.Datadog().GetInt("jmx_restart_interval")))
	ticker := time.NewTicker(500 * time.Millisecond)

	defer ticker.Stop()
	defer close(j.stopped)

	go j.heartbeat(ticker)

	for {
		err := j.Wait()
		if err == nil {
			log.Infof("JMXFetch stopped and exited sanely.")
			break
		}

		if !limiter.canRestart(time.Now()) {
			msg := fmt.Sprintf("Too many JMXFetch restarts (%v) in time interval (%vs) - giving up", limiter.maxRestarts, limiter.interval)
			log.Errorf("%s", msg)
			s := jmxStatus.StartupError{LastError: msg, Timestamp: time.Now().Unix()}
			jmxStatus.SetStartupError(s)
			return
		}

		select {
		case <-j.shutdown:
			return
		default:
			// restart
			log.Warnf("JMXFetch process had to be restarted.")
			j.Start(false) //nolint:errcheck
		}
	}

	<-j.shutdown
}

func (j *JMXFetch) setDefaults() {
	if j.JavaBinPath == "" {
		j.JavaBinPath = defaultJavaBinPath
	}
	if j.JavaCustomJarPaths == nil {
		j.JavaCustomJarPaths = []string{}
	}
	if j.LogLevel == "" {
		j.LogLevel = defaultLogLevel
	}
	if j.Command == "" {
		j.Command = defaultJmxCommand
	}
	if j.Checks == nil {
		j.Checks = []string{}
	}
	if j.Output == nil {
		j.Output = j.logger.JMXInfo
	}
}

// Start starts the JMXFetch process
func (j *JMXFetch) Start(manage bool) error {
	j.setDefaults()

	classpath := filepath.Join(defaultpaths.GetDistPath(), "jmx", jmxJarName)
	if j.JavaToolsJarPath != "" {
		classpath = fmt.Sprintf("%s%s%s", j.JavaToolsJarPath, string(os.PathListSeparator), classpath)
	}

	globalCustomJars := pkgconfigsetup.Datadog().GetStringSlice("jmx_custom_jars")
	if len(globalCustomJars) > 0 {
		classpath = fmt.Sprintf("%s%s%s", strings.Join(globalCustomJars, string(os.PathListSeparator)), string(os.PathListSeparator), classpath)
	}

	if len(j.JavaCustomJarPaths) > 0 {
		classpath = fmt.Sprintf("%s%s%s", strings.Join(j.JavaCustomJarPaths, string(os.PathListSeparator)), string(os.PathListSeparator), classpath)
	}

	var reporter string
	switch j.Reporter {
	case ReporterConsole:
		reporter = "console"
	case ReporterJSON:
		reporter = "json"
	default:
		reporter = j.getPreferredDSDEndpoint()
	}

	//TODO : support auto discovery

	subprocessArgs := []string{}

	// Specify a maximum memory allocation pool for the JVM
	javaOptions := j.JavaOptions

	useContainerSupport := pkgconfigsetup.Datadog().GetBool("jmx_use_container_support")
	useCgroupMemoryLimit := pkgconfigsetup.Datadog().GetBool("jmx_use_cgroup_memory_limit")

	if useContainerSupport && useCgroupMemoryLimit {
		return fmt.Errorf("incompatible options %q and %q", jvmContainerSupport, jvmCgroupMemoryAwareness)
	} else if useContainerSupport {
		javaOptions += jvmContainerSupport
		maxHeapSizeAsPercentRAM := pkgconfigsetup.Datadog().GetFloat64("jmx_max_ram_percentage")
		passOption := true
		// These options overwrite the -XX:MaxRAMPercentage option, log a warning if they are found in the javaOptions
		if strings.Contains(javaOptions, "Xmx") || strings.Contains(javaOptions, "XX:MaxHeapSize") {
			log.Warnf("Java option -XX:MaxRAMPercentage will not take effect since either -Xmx or XX:MaxHeapSize is already present. These options override MaxRAMPercentage.")
			passOption = false
		}
		if maxHeapSizeAsPercentRAM < 0.00 || maxHeapSizeAsPercentRAM > 100.0 {
			log.Warnf("The value for MaxRAMPercentage must be between 0.0 and 100.0 for the option to take effect")
			passOption = false
		}
		if passOption {
			maxRAMPercentOption := fmt.Sprintf(" -XX:MaxRAMPercentage=%.4f", maxHeapSizeAsPercentRAM)
			javaOptions += maxRAMPercentOption
		}
	} else if useCgroupMemoryLimit {
		passOption := true
		// This option is incompatible with the Xmx and Xms options, log a warning if there are found in the javaOptions
		for _, option := range jvmCgroupMemoryIncompatOptions {
			if strings.Contains(javaOptions, option) {
				log.Warnf("Java option %q is incompatible with cgroup_memory_limit, disabling cgroup mode", option)
				passOption = false
			}
		}
		if passOption {
			javaOptions += jvmCgroupMemoryAwareness
		}
	} else {
		// Specify a maximum memory allocation pool for the JVM
		if !strings.Contains(javaOptions, "Xmx") && !strings.Contains(javaOptions, "XX:MaxHeapSize") {
			javaOptions += defaultJvmMaxMemoryAllocation
		}
		// Specify the initial memory allocation pool for the JVM
		if !strings.Contains(javaOptions, "Xms") && !strings.Contains(javaOptions, "XX:InitialHeapSize") {
			javaOptions += defaultJvmInitialMemoryAllocation
		}
	}

	if !strings.Contains(javaOptions, "java.io.tmpdir") {
		javaTmpDir := filepath.Join(pkgconfigsetup.Datadog().GetString("run_path"), "jmxfetch")
		if err := os.MkdirAll(javaTmpDir, 0755); err != nil {
			log.Warnf("Failed to create jmxfetch temporary directory %s: %v", javaTmpDir, err)
		} else {
			javaTmpDirOpt := " -Djava.io.tmpdir=" + javaTmpDir
			javaOptions += javaTmpDirOpt
		}
	}

	subprocessArgs = append(subprocessArgs, strings.Fields(javaOptions)...)

	// An argv filter would override one the operator set in JAVA_TOOL_OPTIONS or JDK_JAVA_OPTIONS.
	javaToolOptions := pkgconfigsetup.Datadog().GetString("jmx_java_tool_options")
	effectiveToolOptions := javaToolOptions
	if effectiveToolOptions == "" {
		effectiveToolOptions = os.Getenv("JAVA_TOOL_OPTIONS")
	}
	if !setsSerialFilter(javaOptions, true) && !setsSerialFilter(effectiveToolOptions, false) &&
		!setsSerialFilter(os.Getenv("JDK_JAVA_OPTIONS"), true) {
		subprocessArgs = append(subprocessArgs, serialFilterOption)
	}

	jmxLogLevel, ok := jmxLogLevelMap[strings.ToLower(j.LogLevel)]
	if !ok {
		jmxLogLevel = "INFO"
	}

	ipcHost, err := pkgconfighelper.GetIPCAddress(pkgconfigsetup.Datadog())
	if err != nil {
		return err
	}
	ipcPort := pkgconfigsetup.Datadog().GetInt("cmd_port")
	if j.IPCHost != "" {
		ipcHost = j.IPCHost
	}
	if j.IPCPort != 0 {
		ipcPort = j.IPCPort
	}

	// checks are now enabled via IPC on JMXFetch
	subprocessArgs = append(subprocessArgs,
		"-classpath", classpath,
		jmxMainClass,
		"--ipc_host", ipcHost,
		"--ipc_port", strconv.Itoa(ipcPort),
		"--check_period", strconv.Itoa(pkgconfigsetup.Datadog().GetInt("jmx_check_period")), // Period of the main loop of jmxfetch in ms
		"--thread_pool_size", strconv.Itoa(pkgconfigsetup.Datadog().GetInt("jmx_thread_pool_size")), // Size for the JMXFetch thread pool
		"--collection_timeout", strconv.Itoa(pkgconfigsetup.Datadog().GetInt("jmx_collection_timeout")), // Timeout for metric collection in seconds
		"--reconnection_timeout", strconv.Itoa(pkgconfigsetup.Datadog().GetInt("jmx_reconnection_timeout")), // Timeout for instance reconnection in seconds
		"--reconnection_thread_pool_size", strconv.Itoa(pkgconfigsetup.Datadog().GetInt("jmx_reconnection_thread_pool_size")), // Size for the JMXFetch reconnection thread pool
		"--log_level", jmxLogLevel,
		"--reporter", reporter, // Reporter to use
		"--statsd_queue_size", strconv.Itoa(pkgconfigsetup.Datadog().GetInt("jmx_statsd_client_queue_size")), // Dogstatsd client queue size to use
	)

	if pkgconfigsetup.Datadog().GetBool("jmx_statsd_telemetry_enabled") {
		subprocessArgs = append(subprocessArgs, "--statsd_telemetry")
	}

	if pkgconfigsetup.Datadog().GetBool("jmx_telemetry_enabled") {
		subprocessArgs = append(subprocessArgs, "--jmxfetch_telemetry")
	}

	if pkgconfigsetup.Datadog().GetBool("jmx_statsd_client_use_non_blocking") {
		subprocessArgs = append(subprocessArgs, "--statsd_nonblocking")
	}

	if bufSize := pkgconfigsetup.Datadog().GetInt("jmx_statsd_client_buffer_size"); bufSize != 0 {
		subprocessArgs = append(subprocessArgs, "--statsd_buffer_size", strconv.Itoa(bufSize))
	}

	if socketTimeout := pkgconfigsetup.Datadog().GetInt("jmx_statsd_client_socket_timeout"); socketTimeout != 0 {
		subprocessArgs = append(subprocessArgs, "--statsd_socket_timeout", strconv.Itoa(socketTimeout))
	}

	if pkgconfigsetup.Datadog().GetBool("log_format_rfc3339") {
		subprocessArgs = append(subprocessArgs, "--log_format_rfc3339")
	}

	subprocessArgs = append(subprocessArgs, j.Command)

	j.cmd = exec.Command(j.JavaBinPath, subprocessArgs...)

	// set environment + token
	j.cmd.Env = append(
		os.Environ(),
		"SESSION_TOKEN="+j.ipcComp.GetAuthToken(),
	)

	// append JAVA_TOOL_OPTIONS to cmd Env
	if len(javaToolOptions) > 0 {
		j.cmd.Env = append(j.cmd.Env, "JAVA_TOOL_OPTIONS="+javaToolOptions)
	}

	// forward the standard output to the Agent logger
	stdout, err := j.cmd.StdoutPipe()
	if err != nil {
		return err
	}

	go func() {
	scan:
		in := bufio.NewScanner(stdout)
		for in.Scan() {
			j.Output(in.Text())
		}
		if errors.Is(in.Err(), bufio.ErrTooLong) {
			goto scan
		}
	}()

	// forward the standard error to the Agent logger
	stderr, err := j.cmd.StderrPipe()
	if err != nil {
		return err
	}
	go func() {
	scan:
		in := bufio.NewScanner(stderr)
		for in.Scan() {
			_ = j.logger.JMXError(in.Text())
		}
		if errors.Is(in.Err(), bufio.ErrTooLong) {
			goto scan
		}
	}()

	log.Debugf("Args: %v", subprocessArgs)

	err = j.cmd.Start()

	// start synchronization channels
	if err == nil && manage {
		j.managed = true
		j.shutdown = make(chan struct{})
		j.stopped = make(chan struct{})

		go j.Monitor()
	}

	return err
}

// setsSerialFilter reports whether JVM options set jdk.serialFilter. With argFiles, @path options are read as
// argument files, which the java launcher expands in argv and JDK_JAVA_OPTIONS but not in JAVA_TOOL_OPTIONS.
func setsSerialFilter(options string, argFiles bool) bool {
	for _, opt := range jvmFields(options) {
		if path, ok := strings.CutPrefix(opt, "@"); ok && argFiles {
			content, err := os.ReadFile(path)
			if err == nil && slices.ContainsFunc(strings.Split(string(content), "\n"), func(line string) bool {
				line, _, _ = strings.Cut(line, "#")
				return setsSerialFilter(line, false)
			}) {
				return true
			}
		} else if strings.HasPrefix(opt, "-Djdk.serialFilter=") {
			return true
		}
	}
	return false
}

// jvmFields splits options as the JVM reads environment variables and argument files: quotes group and are dropped.
func jvmFields(options string) []string {
	var fields []string
	var field strings.Builder
	var quote rune
	for _, r := range options + " " {
		switch {
		case r == quote:
			quote = 0
		case quote == 0 && (r == '"' || r == '\''):
			quote = r
		case quote == 0 && unicode.IsSpace(r):
			if field.Len() > 0 {
				fields = append(fields, field.String())
				field.Reset()
			}
		default:
			field.WriteRune(r)
		}
	}
	return fields
}

// Wait waits for the end of the JMXFetch process and returns the error code
func (j *JMXFetch) Wait() error {
	return j.cmd.Wait()
}

func (j *JMXFetch) heartbeat(beat *time.Ticker) {
	health := health.RegisterLiveness("jmxfetch")
	defer health.Deregister() //nolint:errcheck

	for range beat.C {
		select {
		case <-health.C:
		case <-j.shutdown:
			return
		}
	}
}

// Up returns if JMXFetch is up - used by healthcheck
func (j *JMXFetch) Up() (bool, error) {
	// TODO: write windows implementation
	process, err := os.FindProcess(j.cmd.Process.Pid)
	if err != nil {
		return false, fmt.Errorf("failed to find process: %s", err)
	}

	// from man kill(2):
	// if sig is 0, then no signal is sent, but error checking is still performed
	err = process.Signal(syscall.Signal(0))
	return err == nil, err
}

// ConfigureFromInitConfig configures various options from the init_config
// section of the configuration
func (j *JMXFetch) ConfigureFromInitConfig(initConfig integration.Data) error {
	var initConf checkInitCfg

	// unmarshall init config
	if err := yaml.Unmarshal(initConfig, &initConf); err != nil {
		return err
	}

	if j.JavaBinPath == "" {
		if initConf.JavaBinPath != "" {
			j.JavaBinPath = initConf.JavaBinPath
		}
	}

	if j.JavaOptions == "" {
		if initConf.JavaOptions != "" {
			j.JavaOptions = initConf.JavaOptions
		}
	}

	if j.JavaToolsJarPath == "" {
		if initConf.ToolsJarPath != "" {
			j.JavaToolsJarPath = initConf.ToolsJarPath
		}
	}
	if j.JavaCustomJarPaths == nil {
		if initConf.CustomJarPaths != nil {
			j.JavaCustomJarPaths = initConf.CustomJarPaths
		}
	}

	return nil
}

// ConfigureFromInstance configures various options from the instance
// section of the configuration
func (j *JMXFetch) ConfigureFromInstance(instance integration.Data) error {

	var instanceConf checkInstanceCfg

	// unmarshall instance info
	if err := yaml.Unmarshal(instance, &instanceConf); err != nil {
		return err
	}

	if j.JavaBinPath == "" {
		if instanceConf.JavaBinPath != "" {
			j.JavaBinPath = instanceConf.JavaBinPath
		}
	}
	if j.JavaOptions == "" {
		if instanceConf.JavaOptions != "" {
			j.JavaOptions = instanceConf.JavaOptions
		}
	}
	if j.JavaToolsJarPath == "" {
		if instanceConf.ToolsJarPath != "" {
			j.JavaToolsJarPath = instanceConf.ToolsJarPath
		}
	}

	return nil
}

// getPreferredDSDEndpoint determines the DogStatsD endpoint for JMXFetch to report to.
// It prefers UDS datagram if the configured socket is available, otherwise falls back to UDP.
func (j *JMXFetch) getPreferredDSDEndpoint() string {
	cfg := pkgconfigsetup.Datadog()
	dsdConfig := dogstatsdConfig.NewConfig(cfg)

	// Check UDS datagram first (preferred transport).
	socketPath := cfg.GetString("dogstatsd_socket")
	if dsdConfig.Enabled() && socketPath != "" {
		if netutil.IsUDSAvailable(socketPath) {
			return "statsd:unix://" + socketPath
		}
		log.Warnf("DogStatsD configured to listen on UDS (%q) but not available, falling back to UDP.", socketPath)
	}

	// Fall back to UDP.
	bindHost := configutils.GetBindHost(cfg)
	if bindHost == "" || bindHost == "0.0.0.0" {
		bindHost = "localhost"
	}
	return fmt.Sprintf("statsd:%s:%s", bindHost, cfg.GetString("dogstatsd_port"))
}
