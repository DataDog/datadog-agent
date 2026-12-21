// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build jmx

package standalone

import (
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"

	jmxlogger "github.com/DataDog/datadog-agent/comp/agent/jmxlogger/def"
	internalAPI "github.com/DataDog/datadog-agent/comp/api/api/def"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	"github.com/DataDog/datadog-agent/pkg/jmxfetch"
	"github.com/DataDog/datadog-agent/pkg/util/log/scrub"
)

// ExecJMXCommandConsole runs the provided JMX command name on the selected checks, and
// reports with the ConsoleReporter to the agent's `log.Info`.
// The common utils, including AutoConfig, must have already been initialized.
func ExecJMXCommandConsole(command string, selectedChecks []string, logLevel string, configs []integration.Config, agentAPI internalAPI.Component, jmxLogger jmxlogger.Component, ipc ipc.Component) error {
	return execJmxCommand(command, selectedChecks, jmxfetch.ReporterConsole, jmxLogger.JMXInfo, logLevel, configs, agentAPI, jmxLogger, ipc)
}

// escapedPrinter prints like fmt.Println with control characters escaped, as the
// logger does for output that goes through it.
func escapedPrinter(w io.Writer) func(...interface{}) {
	return func(a ...interface{}) {
		fmt.Fprint(w, scrub.EscapeControlChars(fmt.Sprintln(a...)))
	}
}

// ExecJmxListWithMetricsJSON runs the JMX command with "with-metrics", reporting
// the data as a JSON on the console. It is used by the `check jmx` cli command
// of the Agent.
// The common utils, including AutoConfig, must have already been initialized.
func ExecJmxListWithMetricsJSON(selectedChecks []string, logLevel string, configs []integration.Config, agentAPI internalAPI.Component, jmxLogger jmxlogger.Component, ipc ipc.Component) error {
	// don't pollute the JSON with the log pattern.
	out := escapedPrinter(os.Stdout)
	return execJmxCommand("list_with_metrics", selectedChecks, jmxfetch.ReporterJSON, out, logLevel, configs, agentAPI, jmxLogger, ipc)
}

// ExecJmxListWithRateMetricsJSON runs the JMX command with "with-rate-metrics", reporting
// the data as a JSON on the console. It is used by the `check jmx --rate` cli command
// of the Agent.
// The common utils, including AutoConfig, must have already been initialized.
func ExecJmxListWithRateMetricsJSON(selectedChecks []string, logLevel string, configs []integration.Config, agentAPI internalAPI.Component, jmxLogger jmxlogger.Component, ipc ipc.Component) error {
	// don't pollute the JSON with the log pattern.
	out := escapedPrinter(os.Stdout)
	return execJmxCommand("list_with_rate_metrics", selectedChecks, jmxfetch.ReporterJSON, out, logLevel, configs, agentAPI, jmxLogger, ipc)
}

// execJmxCommand runs the provided JMX command name on the selected checks.
// The common utils, including AutoConfig, must have already been initialized.
func execJmxCommand(command string,
	selectedChecks []string,
	reporter jmxfetch.JMXReporter,
	output func(...interface{}),
	logLevel string,
	configs []integration.Config,
	agentAPI internalAPI.Component,
	logger jmxlogger.Component,
	ipc ipc.Component) error {

	runner := jmxfetch.NewJMXFetch(logger, ipc)

	runner.Reporter = reporter
	runner.Command = command

	_, ipcPortStr, err := net.SplitHostPort(agentAPI.CMDServerAddress().String())
	if err != nil {
		return fmt.Errorf("invalid CMD server address: %v", err)
	}
	ipcPort, err := strconv.ParseUint(ipcPortStr, 10, 16)
	if err != nil {
		return fmt.Errorf("invalid port for IPC listener: %v", err)
	}
	runner.IPCPort = int(ipcPort)

	runner.Output = output
	runner.LogLevel = logLevel

	loadJMXConfigs(runner, selectedChecks, configs)

	if err := runner.Start(false); err != nil {
		return err
	}

	if err := runner.Wait(); err != nil {
		return err
	}

	fmt.Printf(
		"JMXFetch exited successfully. If nothing was displayed please check your configuration and flags, "+
			"or re-run the command with a more verbose log level (current log level: '%s').\n",
		logLevel,
	)
	return nil
}

func loadJMXConfigs(runner *jmxfetch.JMXFetch, selectedChecks []string, configs []integration.Config) {
	fmt.Println("Loading configs...")

	includeEverything := len(selectedChecks) == 0

	for _, c := range configs {
		if check.IsJMXConfig(c) && (includeEverything || configIncluded(c, selectedChecks)) {
			fmt.Println("Config ", c.Name, " was loaded.")
			instances := []integration.Data{}

			// Retain only JMX instances
			for _, instance := range c.Instances {
				if !check.IsJMXInstance(c.Name, instance, c.InitConfig) {
					continue
				}
				instances = append(instances, instance)
			}
			c.Instances = instances

			jmxfetch.AddScheduledConfig(c)
			runner.ConfigureFromInitConfig(c.InitConfig) //nolint:errcheck
			for _, instance := range c.Instances {
				runner.ConfigureFromInstance(instance) //nolint:errcheck
			}
		}
	}
}

func configIncluded(config integration.Config, selectedChecks []string) bool {
	for _, c := range selectedChecks {
		if strings.EqualFold(config.Name, c) {
			return true
		}
	}
	return false
}
