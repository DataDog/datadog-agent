// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package analyzelogs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/cmd/agent/command"
	"github.com/DataDog/datadog-agent/comp/core"
	autodiscovery "github.com/DataDog/datadog-agent/comp/core/autodiscovery/def"
	adcmock "github.com/DataDog/datadog-agent/comp/core/autodiscovery/mock"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/scheduler"
	"github.com/DataDog/datadog-agent/comp/core/config"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	secretsmock "github.com/DataDog/datadog-agent/comp/core/secrets/mock"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	taggermock "github.com/DataDog/datadog-agent/comp/core/tagger/mock"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadfilterfxmock "github.com/DataDog/datadog-agent/comp/core/workloadfilter/fx-mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	"github.com/DataDog/datadog-agent/comp/logs-library/processor"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

func TestCommand(t *testing.T) {
	fxutil.TestOneShotSubcommand(t,
		Commands(&command.GlobalParams{}),
		[]string{"analyze-logs", "-t", "5s", "path/to/log/config.yaml"},
		runAnalyzeLogs,
		func(params core.BundleParams, cliParams *CliParams) {
			require.Equal(t, "path/to/log/config.yaml", cliParams.LogConfigPath)
			require.Equal(t, time.Duration(5)*time.Second, cliParams.inactivityTimeout)
			require.Empty(t, cliParams.CoreConfigPath)
			// Without --core-config, the core configuration is found as for the other subcommands.
			require.Empty(t, params.ConfigParams.ConfFilePath)
		})
}

func TestCommandCfgpathWithoutCoreConfig(t *testing.T) {
	// The app built by TestOneShotSubcommand loads the config component, which fails when an explicit
	// --cfgpath holds no datadog.yaml, so the directory must not depend on the host's Agent install.
	confDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(confDir, "datadog.yaml"), []byte("{}"), 0o600))

	fxutil.TestOneShotSubcommand(t,
		Commands(&command.GlobalParams{ConfFilePath: confDir}),
		[]string{"analyze-logs", "path/to/log/config.yaml"},
		runAnalyzeLogs,
		func(params core.BundleParams) {
			require.Equal(t, confDir, params.ConfigParams.ConfFilePath)
		})
}

// writeCoreConfigTestFiles writes a log file with one line to drop, a logs configuration that tails
// it, and returns them with the content of a core configuration whose global processing rule drops
// that line.
func writeCoreConfigTestFiles(t *testing.T) (logConfigPath string, coreConfig string) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "app.log")
	require.NoError(t, os.WriteFile(logPath, []byte("first kept line\nDROP_ME by the core config\nsecond kept line\n"), 0o600))
	logConfigPath = filepath.Join(dir, "logs.yaml")
	logConfig := fmt.Sprintf("logs:\n  - type: file\n    path: %s\n    service: analyze-logs-test\n    source: test\n", logPath)
	require.NoError(t, os.WriteFile(logConfigPath, []byte(logConfig), 0o600))
	coreConfig = `logs_config:
  processing_rules:
    - type: exclude_at_match
      name: drop_marked_lines
      pattern: DROP_ME
`
	return logConfigPath, coreConfig
}

// requireCoreConfigRuleApplied runs the logs configuration with the loaded core configuration and
// checks that the global processing rule of the core configuration dropped the marked line.
func requireCoreConfigRuleApplied(t *testing.T, cliParams *CliParams, cfg config.Component) {
	outputChan, launchers, pipelineProvider, err := runAnalyzeLogsHelper(cliParams, cfg, nil)
	require.NoError(t, err)
	defer pipelineProvider.Stop()
	defer launchers.Stop()

	// The lines come out in order, so a second message other than the second kept line means that
	// the core configuration rule did not drop the marked line.
	for _, want := range []string{"first kept line", "second kept line"} {
		select {
		case msg := <-outputChan:
			parsedMessage := processor.JSONPayload
			require.NoError(t, json.Unmarshal(msg.GetContent(), &parsedMessage))
			require.Equal(t, want, parsedMessage.Message.String())
		case <-time.After(10 * time.Second):
			require.FailNow(t, "timed out waiting for log line", want)
		}
	}
}

// loadCommandConfig parses the analyze-logs command line and returns its parameters and the config
// component that the config component loads from the command's bundle parameters. The checks run
// after the app has stopped, so that a failed check does not leave its components registered.
func loadCommandConfig(t *testing.T, globalParams *command.GlobalParams, args ...string) (*CliParams, config.Component) {
	var cliParams *CliParams
	var cfg config.Component
	fxutil.TestOneShotSubcommand(t,
		Commands(globalParams),
		append([]string{"analyze-logs"}, args...),
		runAnalyzeLogs,
		func(p *CliParams, c config.Component) {
			cliParams, cfg = p, c
		})
	return cliParams, cfg
}

// TestCoreConfigSelectsLoadedConfig checks that the configuration selected by --core-config, or by
// --cfgpath when --core-config is omitted, is the one the config component loads and that
// analyze-logs applies.
func TestCoreConfigSelectsLoadedConfig(t *testing.T) {
	t.Run("core-config file", func(t *testing.T) {
		logConfigPath, coreConfig := writeCoreConfigTestFiles(t)
		coreConfigPath := filepath.Join(t.TempDir(), "alternate-datadog.yaml")
		require.NoError(t, os.WriteFile(coreConfigPath, []byte(coreConfig), 0o600))

		cliParams, cfg := loadCommandConfig(t, &command.GlobalParams{}, "--core-config", coreConfigPath, logConfigPath)
		requireCoreConfigRuleApplied(t, cliParams, cfg)
		require.Equal(t, coreConfigPath, cfg.ConfigFileUsed())
	})

	t.Run("cfgpath directory without core-config", func(t *testing.T) {
		logConfigPath, coreConfig := writeCoreConfigTestFiles(t)
		confDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(confDir, "datadog.yaml"), []byte(coreConfig), 0o600))

		cliParams, cfg := loadCommandConfig(t, &command.GlobalParams{ConfFilePath: confDir}, logConfigPath)
		requireCoreConfigRuleApplied(t, cliParams, cfg)
		require.Equal(t, filepath.Join(confDir, "datadog.yaml"), cfg.ConfigFileUsed())
	})
}

// executeAnalyzeLogs runs the analyze-logs command line and returns its error.
func executeAnalyzeLogs(globalParams *command.GlobalParams, args ...string) error {
	root := &cobra.Command{Use: "agent", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(Commands(globalParams)...)
	root.SetArgs(append([]string{"analyze-logs", "--inactivity-timeout", "100ms"}, args...))
	return root.Execute()
}

func TestCoreConfigInvalidPathFails(t *testing.T) {
	logConfigPath, _ := writeCoreConfigTestFiles(t)

	t.Run("nonexistent file", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "does-not-exist-datadog.yaml")
		err := executeAnalyzeLogs(&command.GlobalParams{}, "--core-config", missing, logConfigPath)
		require.ErrorIs(t, err, fs.ErrNotExist)
		require.ErrorContains(t, err, "--core-config")
		require.ErrorContains(t, err, missing)
	})

	t.Run("empty value", func(t *testing.T) {
		// An empty variable in --core-config="$CONFIG" must not fall back to another configuration.
		err := executeAnalyzeLogs(&command.GlobalParams{}, "--core-config=", logConfigPath)
		require.ErrorContains(t, err, "--core-config requires the path")
	})

	t.Run("unreadable file", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("file modes do not deny reads on Windows")
		}
		if os.Geteuid() == 0 {
			t.Skip("root can read files without read permission")
		}
		unreadable := filepath.Join(t.TempDir(), "unreadable-datadog.yaml")
		require.NoError(t, os.WriteFile(unreadable, []byte("{}"), 0o000))
		err := executeAnalyzeLogs(&command.GlobalParams{}, "--core-config", unreadable, logConfigPath)
		require.ErrorIs(t, err, fs.ErrPermission)
		require.ErrorContains(t, err, "--core-config")
		require.ErrorContains(t, err, unreadable)
	})

	t.Run("directory", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "conf.yaml")
		require.NoError(t, os.Mkdir(dir, 0o700))
		err := executeAnalyzeLogs(&command.GlobalParams{}, "--core-config", dir, logConfigPath)
		require.ErrorContains(t, err, "is a directory")
		require.ErrorContains(t, err, "--cfgpath")
	})

	t.Run("not a yaml file name", func(t *testing.T) {
		// The config component would search such a path as a directory and could load another file.
		name := "datadog.conf"
		if runtime.GOOS != "windows" {
			// A backslash, as in every Windows path, is escaped when the error quotes the path.
			name = `back\slash-datadog.conf`
		}
		notYAML := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.WriteFile(notYAML, []byte("{}"), 0o600))
		err := executeAnalyzeLogs(&command.GlobalParams{}, "--core-config", notYAML, logConfigPath)
		require.ErrorContains(t, err, ".yaml or .yml")
		require.ErrorContains(t, err, fmt.Sprintf("%q", notYAML))
	})
}

func TestCoreConfigWithCfgpathFails(t *testing.T) {
	logConfigPath, coreConfig := writeCoreConfigTestFiles(t)
	coreConfigPath := filepath.Join(t.TempDir(), "alternate-datadog.yaml")
	require.NoError(t, os.WriteFile(coreConfigPath, []byte(coreConfig), 0o600))

	for name, cfgpath := range map[string]string{
		"cfgpath directory": "--cfgpath=" + t.TempDir(),
		"empty cfgpath":     "--cfgpath=",
	} {
		t.Run(name, func(t *testing.T) {
			// --cfgpath is a persistent flag of the agent root command.
			root := command.MakeCommand([]command.SubcommandFactory{Commands})
			root.SilenceErrors = true
			root.SetArgs([]string{cfgpath, "analyze-logs", "--inactivity-timeout", "100ms", "--core-config", coreConfigPath, logConfigPath})
			err := root.Execute()
			require.ErrorContains(t, err, "--core-config and --cfgpath")
		})
	}
}

type loadRecordingAutoConfig struct {
	autodiscovery.Component
	calls int
	err   error
}

func (ac *loadRecordingAutoConfig) LoadAndRun(context.Context) error {
	ac.calls++
	return ac.err
}

func TestGetSourcesFileDoesNotLoadAutodiscovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("logs:\n  - type: file\n    path: test.log\n"), 0600))
	ac := &loadRecordingAutoConfig{}
	sources, err := getSources(ac, &CliParams{LogConfigPath: path})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	require.Zero(t, ac.calls, "a file-only invocation must not prepare or start autodiscovery")
}

func TestResolveCheckConfigReturnsPreparationError(t *testing.T) {
	failure := errors.New("preparation failed")
	ac := &loadRecordingAutoConfig{err: failure}
	_, err := resolveCheckConfig(ac, &CliParams{LogConfigPath: "test-check"})
	require.ErrorIs(t, err, failure)
	require.Equal(t, 1, ac.calls)
}

func CreateTestFile(tempDir string, fileName string, fileContent string) *os.File {
	if _, err := os.Stat(tempDir); os.IsNotExist(err) {
		err = os.MkdirAll(tempDir, 0755)
		if err != nil {
			return nil
		}
	}

	filePath := fmt.Sprintf("%s/%s", tempDir, fileName)

	tempFile, err := os.Create(filePath)
	if err != nil {
		return nil
	}

	_, err = tempFile.Write([]byte(fileContent))
	if err != nil {
		tempFile.Close() // Close file before returning
		return nil
	}

	tempFile.Close()

	file, err := os.Open(filePath)
	if err != nil {
		return nil
	}
	return file
}

type testDeps struct {
	fx.In
	AC          adcmock.Mock
	WMeta       workloadmeta.Component
	TaggerComp  taggermock.Mock
	FilterStore workloadfilter.Component
}

func TestRunAnalyzeLogs(t *testing.T) {
	tempDir := "tmp"
	defer os.RemoveAll(tempDir)
	// Write config content to the temp file
	logConfig := `=== apm check ===
Configuration provider: file
Configuration source: file:/opt/datadog-agent/etc/conf.d/apm.yaml.default
Config for instance ID: apm:1234567890abcdef
{}

=== container_image check ===
Configuration provider: file
Configuration source: file:/opt/datadog-agent/etc/conf.d/container_image.d/conf.yaml.default
Config for instance ID: container_image:abcdef1234567890
{}
~
Auto-discovery IDs:
* _container_image
===
`
	// Create a temporary config file
	tempLogFile := CreateTestFile(tempDir, "wack.log", logConfig)
	assert.NotNil(t, tempLogFile)
	defer os.Remove(tempLogFile.Name()) // Cleanup the temp file after the test

	yamlContent := fmt.Sprintf(`logs:
  - type: file
    path: %s
    log_processing_rules:
      - type: exclude_at_match
        name: exclude_random
        pattern: "datadog-agent"

`, tempLogFile.Name())
	tempConfigFile := CreateTestFile(tempDir, "config.yaml", yamlContent)
	assert.NotNil(t, tempConfigFile)
	defer os.Remove(tempConfigFile.Name())
	// Write config content to the temp file
	// Create a mock config
	config := config.NewMock(t)

	adsched := scheduler.NewController()
	deps := fxutil.Test[testDeps](t,
		fx.Supply(adcmock.MockParams{Scheduler: adsched}),
		fx.Provide(func() secrets.Component { return secretsmock.New(t) }),
		adcmock.MockModule(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
		core.MockBundle(),
		taggerfxmock.MockModule(),
		workloadfilterfxmock.MockModule(),
	)

	// Set CLI params
	cliParams := &CliParams{
		LogConfigPath:  tempConfigFile.Name(),
		CoreConfigPath: tempConfigFile.Name(),
	}
	outputChan, launcher, pipelineProvider, err := runAnalyzeLogsHelper(cliParams, config, deps.AC)
	assert.Nil(t, err)
	expectedOutput := []string{
		"=== apm check ===",
		"Configuration provider: file",
		"Config for instance ID: apm:1234567890abcdef",
		"{}",
		"=== container_image check ===",
		"Configuration provider: file",
		"Config for instance ID: container_image:abcdef1234567890",
		"{}",
		"~",
		"Auto-discovery IDs:",
		"* _container_image",
		"===",
	}

	for i := range expectedOutput {
		msg := <-outputChan
		parsedMessage := processor.JSONPayload
		err := json.Unmarshal(msg.GetContent(), &parsedMessage)
		assert.NoError(t, err)

		assert.Equal(t, parsedMessage.Message.String(), expectedOutput[i])
	}

	launcher.Stop()
	pipelineProvider.Stop()
}

func TestRunAnalyzeLogsInvalidConfig(t *testing.T) {
	tempDir := "tmp"
	defer os.RemoveAll(tempDir)
	// Write config content to the temp file
	logConfig := `test log`
	// Create a temporary config file
	tempLogFile := CreateTestFile(tempDir, "test.log", logConfig)
	assert.NotNil(t, tempLogFile)
	defer os.Remove(tempLogFile.Name()) // Cleanup the temp file after the test

	invalidConfig := fmt.Sprintf(`logs:
  - type: ""
    path: %s
    log_processing_rules:
      - type: exclude_at_match
        name: exclude_random
        pattern: "datadog-agent"

`, tempLogFile.Name())
	tempConfigFile := CreateTestFile(tempDir, "config.yaml", invalidConfig)
	assert.NotNil(t, tempConfigFile)
	defer os.Remove(tempConfigFile.Name())
	// Write config content to the temp file
	// Create a mock config
	config := config.NewMock(t)

	adsched := scheduler.NewController()
	deps := fxutil.Test[testDeps](t,
		fx.Supply(adcmock.MockParams{Scheduler: adsched}),
		fx.Provide(func() secrets.Component { return secretsmock.New(t) }),
		adcmock.MockModule(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
		core.MockBundle(),
		taggerfxmock.MockModule(),
		workloadfilterfxmock.MockModule(),
	)

	// Set CLI params
	cliParams := &CliParams{
		LogConfigPath:  tempConfigFile.Name(),
		CoreConfigPath: tempConfigFile.Name(),
	}
	_, _, _, err := runAnalyzeLogsHelper(cliParams, config, deps.AC)
	assert.Error(t, err)
}
