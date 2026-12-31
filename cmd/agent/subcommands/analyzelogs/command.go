// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package analyzelogs implements 'agent analyze-logs'.
package analyzelogs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/cmd/agent/command"
	"github.com/DataDog/datadog-agent/cmd/agent/common"
	"github.com/DataDog/datadog-agent/comp/core"
	autodiscovery "github.com/DataDog/datadog-agent/comp/core/autodiscovery/def"
	adfx "github.com/DataDog/datadog-agent/comp/core/autodiscovery/fx"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/names"
	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/hostname/hostnameimpl"
	ipcfx "github.com/DataDog/datadog-agent/comp/core/ipc/fx"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	dualTaggerfx "github.com/DataDog/datadog-agent/comp/core/tagger/fx-dual"
	workloadfilterfx "github.com/DataDog/datadog-agent/comp/core/workloadfilter/fx"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/defaults"
	workloadmetafx "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx"
	healthplatform "github.com/DataDog/datadog-agent/comp/healthplatform"
	"github.com/DataDog/datadog-agent/comp/logs-library/pipeline"
	"github.com/DataDog/datadog-agent/comp/logs-library/processor"
	"github.com/DataDog/datadog-agent/comp/logs-library/processor/ottl"
	agentimpl "github.com/DataDog/datadog-agent/comp/logs/agent/impl"
	"github.com/DataDog/datadog-agent/pkg/logs/launchers"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/schedulers/ad"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

// CliParams holds the command-line argument and dependencies for the analyze-logs subcommand.
type CliParams struct {
	*command.GlobalParams

	// LogConfigPath represents the path to the logs configuration file.
	LogConfigPath string

	// CoreConfigPath is the core Agent configuration file given by --core-config. When empty, the
	// core configuration is found from the global --cfgpath option or in the default location.
	CoreConfigPath string

	// inactivityTimeout represents the time in seconds that the program will wait for new logs before exiting
	inactivityTimeout time.Duration
}

// Commands returns a slice of subcommands for the 'agent' command.
func Commands(globalParams *command.GlobalParams) []*cobra.Command {
	cliParams := &CliParams{
		GlobalParams: globalParams,
	}

	cmd := &cobra.Command{
		Use:   "analyze-logs",
		Short: "Analyze logs configuration in isolation",
		Long:  `Run a Datadog agent logs configuration and print the results to stdout`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) < 1 {
				return errors.New("log config file path is required")
			}
			cliParams.LogConfigPath = args[0]
			// --cfgpath is a persistent flag of the agent command; it may also be given empty.
			cfgpathSet := globalParams.ConfFilePath != "" || cmd.Flags().Changed("cfgpath")
			configParams, err := coreConfigParams(globalParams, cmd.Flags().Changed("core-config"), cliParams.CoreConfigPath, cfgpathSet)
			if err != nil {
				return err
			}
			return fxutil.OneShot(runAnalyzeLogs,
				core.Bundle(),
				fx.Supply(cliParams),
				fx.Supply(core.BundleParams{
					ConfigParams: configParams,
					LogParams:    log.ForOneShot("", "off", true)}),
				dualTaggerfx.Module(common.DualTaggerParams()),
				workloadmetafx.Module(defaults.DefaultParams()),
				workloadfilterfx.Module(),
				hostnameimpl.Module(),
				adfx.Module(),
				healthplatform.Bundle(),
				ipcfx.ModuleReadOnly(),
			)
		},
	}
	defaultInactivityTimeout := time.Duration(1) * time.Second
	// Add flag for core config (optional)
	cmd.Flags().StringVarP(&cliParams.CoreConfigPath, "core-config", "C", "", "Path to the core Agent configuration file (datadog.yaml) to use instead of the one found from --cfgpath or in the default location; cannot be combined with --cfgpath (optional)")
	// Add flag for inactivity timeout (optional)
	cmd.Flags().DurationVarP(&cliParams.inactivityTimeout, "inactivity-timeout", "t", defaultInactivityTimeout, "Time that the program will wait for new logs before exiting (optional)")

	return []*cobra.Command{cmd}
}

// coreConfigParams returns the parameters of the config component. The core configuration is the
// file given by --core-config when that flag is set, and otherwise the one found from the global
// --cfgpath option or in the default location, as for the other agent subcommands. Both options
// select the core configuration, so they cannot be combined, even when one of them is empty.
func coreConfigParams(globalParams *command.GlobalParams, coreConfigSet bool, coreConfigPath string, cfgpathSet bool) (config.Params, error) {
	confFilePath := globalParams.ConfFilePath
	if coreConfigSet {
		if coreConfigPath == "" {
			return config.Params{}, errors.New("--core-config requires the path of a core configuration file")
		}
		if cfgpathSet {
			return config.Params{}, errors.New("--core-config and --cfgpath both select the core Agent configuration: use only one of them")
		}
		if err := validateCoreConfigPath(coreConfigPath); err != nil {
			return config.Params{}, err
		}
		confFilePath = coreConfigPath
	}
	return config.NewAgentParams(confFilePath, config.WithFleetPoliciesDirPath(globalParams.FleetPoliciesDirPath)), nil
}

// validateCoreConfigPath checks that the --core-config path is a readable regular YAML file. The
// config component loads a path as a file only when its name ends in .yaml or .yml: it searches any
// other path as a directory and can then fall back to the default configuration, which would
// silently ignore the file given on the command line. The file type is checked before the file is
// opened, because opening a named pipe blocks until a writer opens it.
func validateCoreConfigPath(path string) error {
	if !strings.HasSuffix(path, ".yaml") && !strings.HasSuffix(path, ".yml") {
		return fmt.Errorf("invalid --core-config %q: the core configuration file name must end in .yaml or .yml", path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("cannot read the --core-config file: %w", err)
	}
	if info.IsDir() {
		return fmt.Errorf("invalid --core-config %q: it is a directory, not a file; use --cfgpath to select a configuration directory", path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("invalid --core-config %q: it is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("cannot read the --core-config file: %w", err)
	}
	return f.Close()
}

// runAnalyzeLogs initializes the launcher and sends the log config file path to the source provider.
func runAnalyzeLogs(cliParams *CliParams, config config.Component, ac autodiscovery.Component) error {
	outputChan, launchers, pipelineProvider, err := runAnalyzeLogsHelper(cliParams, config, ac)
	if err != nil {
		return err
	}

	// Set up an inactivity timeout
	inactivityTimeout := cliParams.inactivityTimeout
	idleTimer := time.NewTimer(inactivityTimeout)

	for {
		select {
		case msg := <-outputChan:
			parsedMessage := processor.JSONPayload
			err := json.Unmarshal(msg.GetContent(), &parsedMessage)
			if err != nil {
				fmt.Printf("Failed to parse message: %v\n", err)
				continue
			}

			fmt.Println(parsedMessage.Message)

			// Reset the inactivity timer every time a message is processed
			if !idleTimer.Stop() {
				<-idleTimer.C
			}
			idleTimer.Reset(inactivityTimeout)
		case <-idleTimer.C:
			// Timeout reached, signal quit
			launchers.Stop()
			pipelineProvider.Stop()
			return nil
		}
	}
}

// Used to make testing easier
func runAnalyzeLogsHelper(cliParams *CliParams, config config.Component, ac autodiscovery.Component) (chan *message.Message, *launchers.Launchers, pipeline.Provider, error) {
	configSource := sources.NewConfigSources()
	sources, err := getSources(ac, cliParams)
	if err != nil {
		return nil, nil, nil, err
	}

	for _, source := range sources {
		err := ottl.ValidateLogsConfig(source.Config)
		if err != nil {
			fmt.Println("Error with config: ", err)
			return nil, nil, nil, err
		}
		if source.Config.TailingMode == "" {
			source.Config.TailingMode = "beginning"
		}
		configSource.AddSource(source)
	}
	return agentimpl.SetUpLaunchers(config, configSource)
}

func getSources(ac autodiscovery.Component, cliParams *CliParams) ([]*sources.LogSource, error) {
	sources, err := resolveFileConfig(cliParams)
	if err == nil {
		return sources, nil
	}

	sources, err = resolveCheckConfig(ac, cliParams)
	if err != nil {
		fmt.Println("Invalid check name OR config path, please make sure the check/config is properly set up")
		return nil, err
	}
	return sources, nil
}

func resolveFileConfig(cliParams *CliParams) ([]*sources.LogSource, error) {
	data, err := os.ReadFile(cliParams.LogConfigPath)
	if err != nil {
		return nil, err
	}
	sources, err := ad.CreateSources(integration.Config{
		Provider:   names.File,
		LogsConfig: data,
	})
	if err != nil {
		return nil, err
	}
	return sources, nil
}

func resolveCheckConfig(ac autodiscovery.Component, cliParams *CliParams) ([]*sources.LogSource, error) {
	waitTime := time.Duration(1) * time.Second
	waitCtx, cancelTimeout := context.WithTimeout(
		context.Background(), waitTime)

	defer cancelTimeout()
	if err := ac.LoadAndRun(context.Background()); err != nil {
		return nil, err
	}
	allConfigs, err := common.WaitForConfigsFromAD(waitCtx, []string{cliParams.LogConfigPath}, 1, "", ac)
	if err != nil {
		return nil, err
	}
	for _, config := range allConfigs {
		if len(config.LogsConfig) == 0 {
			fmt.Println("Logs collection is not configured for this check")
		}
		if config.Name != cliParams.LogConfigPath {
			continue
		}
		sources, err := ad.CreateSources(integration.Config{
			Provider:   names.File,
			LogsConfig: config.LogsConfig,
		})
		if err != nil {
			return nil, err
		}
		return sources, nil
	}
	return nil, errors.New("Cannot get source")
}
