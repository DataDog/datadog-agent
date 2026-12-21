// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package nvidia

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/names"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

const (
	// CheckName is the name of the check
	CheckName = "jetson"

	// The interval to run tegrastats at, in seconds
	tegraStatsInterval = 500 * time.Millisecond
	// The grace period for sudo to clean up after the sampling deadline.
	tegraStatsWaitDelay = time.Second
	// The bound for the privileged `tegrastats --stop` fallback.
	tegraStatsStopTimeout = time.Second

	kb = 1024
	mb = kb * 1024
	gb = mb * 1024

	defaultTegraStatsPath = "/usr/bin/tegrastats"
)

// allowedCharsInPathRegex matches the only characters allowed for `tegrastats_path`, given by the user through the config
var allowedCharsInPathRegex = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

// The configuration for the jetson check
type checkCfg struct {
	TegraStatsPath string `yaml:"tegrastats_path,omitempty"`
	UseSudo        bool   `yaml:"use_sudo,omitempty"`
}

// JetsonCheck contains the field for the JetsonCheck
type JetsonCheck struct {
	core.CheckBase
	metrics.Gauge
	// The path to the tegrastats binary. Defaults to /usr/bin/tegrastats
	tegraStatsPath string

	// The command line options for tegrastats
	commandOpts []string

	metricsSenders []metricsSender
	useSudo        bool
}

// regexFindStringSubmatchMap returns a map of strings where the keys are the name
// of the submatch groups defined in its expressions and the values are the matches,
// if any, of that group.
// A return value of nil indicates no match.
// The map will contain an empty key that holds the full match, if any. E.g.
// map[""] = fullMatch
func regexFindStringSubmatchMap(regex *regexp.Regexp, str string) map[string]string {
	matches := regex.FindStringSubmatch(str)
	if matches == nil {
		return nil
	}
	result := make(map[string]string)
	names := regex.SubexpNames()
	for i, match := range matches {
		result[names[i]] = match
	}
	return result
}

// Only available in Go 15, so implement it here for now
func regexSubexpIndex(regex *regexp.Regexp, name string) int {
	if name != "" {
		for i, s := range regex.SubexpNames() {
			if name == s {
				return i
			}
		}
	}
	return -1
}

// getSizeMultiplier returns a multiplier for a given unit, i.e. kb = 1024, mb = 1024*1024 etc...
// If the unit is not one of "kb", "mb" or "gb", it returns 1
func getSizeMultiplier(unit string) float64 {
	switch strings.ToLower(unit) {
	case "kb":
		return kb
	case "mb":
		return mb
	case "gb":
		return gb
	default:
		return 1
	}
}

// validateTegraStatsPath verifies that the path is absolute and doesn't contain invalid characters
func validateTegraStatsPath(path string) error {
	// check if any character of the path is not in the allowed list
	if !allowedCharsInPathRegex.MatchString(path) {
		return fmt.Errorf("tegrastats_path contains invalid characters: %q", path)
	}

	// Reject non-absolute path
	if !filepath.IsAbs(path) {
		return fmt.Errorf("tegrastats_path should be absolute: %q", path)
	}

	return nil
}

// Parses the output of tegrastats
func (c *JetsonCheck) processTegraStatsOutput(tegraStatsOuptut string) error {
	sender, err := c.GetSender()
	if err != nil {
		return err
	}

	for _, metricSender := range c.metricsSenders {
		if err := metricSender.SendMetrics(sender, tegraStatsOuptut); err != nil {
			// A single metric sender failing to parse its fields (e.g. a power rail
			// that isn't present on this device) shouldn't prevent every other
			// metric from being reported.
			log.Warnf("error sending jetson metric: %s", err)
		}
	}
	sender.Commit()
	return nil
}

func sudoTegraStatsCommand(ctx context.Context, sudoPath, binary string, args []string) *exec.Cmd {
	// Do not prompt for a password. Run sudo directly, without a shell.
	cmd := exec.CommandContext(ctx, sudoPath, append([]string{"-n", binary}, args...)...)
	// Older sudo versions can suppress signals from sudo's original process group.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Killing sudo outright can leave tegrastats running with the output pipe open.
	// Let sudo forward SIGTERM to the privileged command instead.
	cmd.Cancel = func() error {
		return stopTegraStats(
			func() error { return cmd.Process.Signal(syscall.SIGTERM) },
			func() error { return runSudoTegraStatsStop(sudoPath, binary) },
		)
	}
	// Bound the wait on inherited output pipes if sudo exits or can be killed.
	cmd.WaitDelay = tegraStatsWaitDelay
	return cmd
}

// stopTegraStats signals sudo to stop tegrastats. When sudo execs tegrastats directly
// (use_pty, pam_session and pam_setcred all disabled), the process is root-owned and
// the signal is not permitted, so fall back to a privileged `tegrastats --stop`.
func stopTegraStats(signal, privilegedStop func() error) error {
	err := signal()
	if !errors.Is(err, os.ErrPermission) {
		return err
	}
	if stopErr := privilegedStop(); stopErr != nil {
		log.Debugf("tegrastats could not be stopped: %v, %v", err, stopErr)
		return err
	}
	return nil
}

// sudoTegraStatsStopCommand stops running tegrastats instances as root. A sudoers rule
// for the tegrastats binary without arguments allows --stop as well.
func sudoTegraStatsStopCommand(ctx context.Context, sudoPath, binary string) *exec.Cmd {
	return exec.CommandContext(ctx, sudoPath, "-n", binary, "--stop")
}

func runSudoTegraStatsStop(sudoPath, binary string) error {
	// The sampling context is already done when this runs, so use a fresh bound.
	ctx, cancel := context.WithTimeout(context.Background(), tegraStatsStopTimeout)
	defer cancel()
	return sudoTegraStatsStopCommand(ctx, sudoPath, binary).Run()
}

// runCommand executes the tegrastats command, optionally with sudo.
func runCommand(ctx context.Context, binary string, args []string, useSudo bool) ([]byte, error) {
	if useSudo {
		return sudoTegraStatsCommand(ctx, "sudo", binary, args).Output()
	}
	return exec.CommandContext(ctx, binary, args...).Output()
}

// checkTegraStatsResult accepts partial output from expected sampling termination.
func checkTegraStatsResult(output []byte, err error) error {
	if err == nil {
		return nil
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		if len(output) == 0 {
			return fmt.Errorf("tegrastats did not produce any output: %w. Stderr: %s", err, exitErr.Stderr)
		}
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, exec.ErrWaitDelay) {
		if len(output) == 0 {
			return fmt.Errorf("tegrastats did not produce any output: %w", err)
		}
		return nil
	}
	return err
}

// Run executes the check
func (c *JetsonCheck) Run() error {
	// Allow two tegrastats intervals to collect a sample before requesting termination.
	ctx, cancel := context.WithTimeout(context.Background(), 2*tegraStatsInterval)
	defer cancel()
	tegrastatsOutput, err := runCommand(ctx, c.tegraStatsPath, c.commandOpts, c.useSudo)
	if err := checkTegraStatsResult(tegrastatsOutput, err); err != nil {
		return err
	}
	log.Debugf("tegrastats output = %s\n", tegrastatsOutput)
	if err := c.processTegraStatsOutput(string(tegrastatsOutput)); err != nil {
		return fmt.Errorf("error processing tegrastats output: %s", err)
	}

	return nil
}

// Configure the GPU check
func (c *JetsonCheck) Configure(senderManager sender.SenderManager, _ uint64, data integration.Data, initConfig integration.Data, source string, provider string) error {
	// Jetson runs a host binary and uses a singleton check id, so a tenant-controlled
	// Autodiscovery config could choose that binary, stop a file-configured instance,
	// or mutate its shared sender. Only a local configuration file is accepted. This
	// gate runs before CommonConfigure so a rejected config cannot touch the sender
	// keyed by the singleton "jetson" id.
	if provider != names.File {
		return fmt.Errorf("the jetson check only accepts configuration from local files, got provider %q", provider)
	}

	err := c.CommonConfigure(senderManager, initConfig, data, source, provider)
	if err != nil {
		return err
	}

	var conf checkCfg
	if err := yaml.Unmarshal(data, &conf); err != nil {
		return err
	}

	// fallback to the default path if none is provided
	if conf.TegraStatsPath != "" {
		c.tegraStatsPath = conf.TegraStatsPath
	} else {
		c.tegraStatsPath = defaultTegraStatsPath
	}

	// Validate tegrastats path
	if err := validateTegraStatsPath(c.tegraStatsPath); err != nil {
		return err
	}

	// We run tegrastats once and then kill the process. However, we set the interval to 500ms
	// because it will take tegrastats <interval> to produce its first output.
	c.commandOpts = []string{
		"--interval",
		strconv.FormatInt(tegraStatsInterval.Milliseconds(), 10),
	}

	c.useSudo = conf.UseSudo

	c.metricsSenders = []metricsSender{
		&cpuMetricSender{},
		&gpuMetricSender{},
		&iramMetricSender{},
		&ramMetricSender{},
		&swapMetricsSender{},
		&temperatureMetricsSender{},
		&voltageMetricsSender{},
	}

	for _, metricSender := range c.metricsSenders {
		err := metricSender.Init()
		if err != nil {
			return err
		}
	}

	return nil
}

// Factory creates a new check factory
func Factory() option.Option[func() check.Check] {
	return option.New(newCheck)
}

func newCheck() check.Check {
	return &JetsonCheck{
		CheckBase: core.NewCheckBase(CheckName),
	}
}
