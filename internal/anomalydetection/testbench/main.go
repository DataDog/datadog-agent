// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package main provides the entry point for the observer test bench.
// The test bench is a standalone tool for iterating on observer components
// by loading scenarios and visualizing analysis results.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/pprof"
	"strings"
	"syscall"
	"time"

	"go.uber.org/fx"

	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	observerfx "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/fx"
	observerimpl "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/impl"
	recordernoop "github.com/DataDog/datadog-agent/comp/anomalydetection/recorder/fx-noop"
	reportertestbenchfx "github.com/DataDog/datadog-agent/comp/anomalydetection/reporter/fx-testbench"
	testbenchimpl "github.com/DataDog/datadog-agent/comp/anomalydetection/reporter/impl-testbench"
	"github.com/DataDog/datadog-agent/comp/core"
	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	taggerdef "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	workloadfilterdef "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadmetadef "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/internal/anomalydetection/scorer/scoring"
	"github.com/DataDog/datadog-agent/internal/anomalydetection/testbench/bench"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

type CLIParams struct {
	ScenariosDir      string
	HTTPAddr          string
	ComponentSettings observerimpl.ComponentSettings
	StorageOverride   json.RawMessage
	AllowedTypes      []string

	// Headless mode: run a scenario and exit (no HTTP server)
	Headless                 string // scenario name to run (empty = interactive mode)
	Output                   string // path for observer JSON output
	Verbose                  bool   // include full detail in JSON output (headless mode only)
	IncludeDetectorAnomalies bool   // include all pre-pipeline detector outputs in JSON (headless mode only)
	MemProfile               string // path to write heap profile after headless run (empty = disabled)
	CPUProfile               string // path to write CPU profile during headless run (empty = disabled)

	// SendAnomalyEvent mode: run scenario and send one Datadog event per correlation
	SendAnomalyEvent string // scenario name to run (empty = disabled)

	SkipDroppedMetrics bool // skip metrics marked as dropped during parquet load

	// LogsOnly skips ingesting parquet metrics and trace stats; only log rows are loaded.
	LogsOnly bool

	// ParquetFormat selects the parquet file layout. Empty string = auto-detect.
	ParquetFormat bench.ParquetFormat

	// RetainParquet retains and sorts raw metric and log rows in headless mode.
	RetainParquet bool

	ScopedScorer          bool
	ScopedHostAndWorkload bool
	ScopedHostMaxSeverity string
}

func main() {
	cliParams, err := parseCLIParams(os.Args[1:], os.Stdin)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("Metric workflow: %s\n", metricWorkflowName(cliParams.ComponentSettings.UseMetricPipeline))

	if cliParams.Headless == "" {
		fmt.Printf("Observer Test Bench\n")
		fmt.Printf("  Scenarios dir: %s\n", cliParams.ScenariosDir)
		fmt.Printf("  HTTP address:  %s\n", cliParams.HTTPAddr)
		if cliParams.LogsOnly {
			fmt.Printf("  Logs-only:     true (parquet metrics and trace stats are not loaded)\n")
		}
		b := cliParams.ComponentSettings.Baseline
		if b.Enabled {
			mode := "mute"
			if !b.MuteNoisyMetrics {
				mode = "observe"
			}
			fmt.Printf("  Baseline:      %dm window, mode=%s\n", b.DurationSec/60, mode)
		} else {
			fmt.Printf("  Baseline:      disabled\n")
		}
		fmt.Println()
	}

	err = fxutil.OneShot(run,
		recordernoop.Module(),
		observerfx.Module(),
		reportertestbenchfx.Module(),
		// Observer optional deps not needed by the testbench.
		fx.Supply(option.None[workloadmetadef.Component]()),
		fx.Supply(option.None[workloadfilterdef.Component]()),
		fx.Supply(option.None[taggerdef.Component]()),
		core.Bundle(),
		// The testbench drives the engine directly via DebugView, so it needs the
		// full observerImpl, not the disabled stub that NewComponent returns when
		// no observer gate is active. Force scorer dry-run on; replay is driven by
		// DebugView.Reset with the testbench's own ComponentSettings, so this does
		// not change scenario results. Keep the agent-internal log tap off so
		// pkg/util/log messages (e.g. from parquet loading) are never ingested as
		// scenario data — the testbench feeds the engine exclusively via DebugView.
		fx.Decorate(func(c config.Component) config.Component {
			c.Set("anomaly_detection.anomaly_scorer.dry_run.enabled", true, pkgconfigmodel.SourceAgentRuntime)
			c.Set("anomaly_detection.logs.internal.enabled", false, pkgconfigmodel.SourceAgentRuntime)
			c.Set("anomaly_detection.metric_pipeline.enabled", cliParams.ComponentSettings.UseMetricPipeline, pkgconfigmodel.SourceAgentRuntime)
			if len(cliParams.AllowedTypes) > 0 {
				c.Set("anomaly_detection.metrics.allowed_types", cliParams.AllowedTypes, pkgconfigmodel.SourceAgentRuntime)
			}
			return c
		}),
		fx.Supply(core.BundleParams{
			ConfigParams: config.NewAgentParams(""),
			LogParams:    log.ForOneShot("", "off", true),
		}),
		fx.Supply(cliParams),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to run observer test bench: %v\n", err)
		os.Exit(1)
	}
}

func parseCLIParams(args []string, stdin io.Reader) (CLIParams, error) {
	var params CLIParams
	fs := flag.NewFlagSet("testbench", flag.ContinueOnError)
	fs.StringVar(&params.ScenariosDir, "scenarios-dir", "./comp/anomalydetection/observer/scenarios", "Directory containing scenario subdirectories")
	fs.StringVar(&params.HTTPAddr, "http", ":8080", "HTTP server address for the API")
	enableStr := fs.String("enable", "", "Comma-separated components to enable (overrides defaults)")
	disableStr := fs.String("disable", "", "Comma-separated components to disable (overrides defaults)")
	onlyStr := fs.String("only", "", "Enable ONLY these components (plus extractors); disable everything else. Mutually exclusive with --enable/--disable.")
	useMetricPipeline := fs.Bool("use-metric-pipeline", true, "Use the kind-routed metric workflow (default true; legacy detectors are deprecated)")
	configFile := fs.String("config", "", "JSON config source: file path, '-' for stdin, or inline JSON object '{...}'. Overrides --enable/--disable/--only; explicit CLI flags override config values.")
	fs.StringVar(&params.Headless, "headless", "", "Run scenario in headless mode (no HTTP server) and exit")
	fs.StringVar(&params.Output, "output", "", "Path for eval JSON output (headless mode only)")
	fs.BoolVar(&params.Verbose, "verbose", false, "Include full detail in JSON output (headless mode only)")
	fs.BoolVar(&params.IncludeDetectorAnomalies, "include-detector-anomalies", false, "Include every pre-pipeline detector anomaly in JSON output (headless mode only)")
	fs.StringVar(&params.MemProfile, "memprofile", "", "Write heap profile to this file after headless run (headless mode only)")
	fs.StringVar(&params.CPUProfile, "cpuprofile", "", "Write CPU profile during headless run (headless mode only)")
	fs.StringVar(&params.SendAnomalyEvent, "send-anomaly-event", "", "Run scenario and send one Datadog event per correlation, then exit")
	fs.BoolVar(&params.SkipDroppedMetrics, "skip-dropped", true, "Skip metrics marked as dropped by the live observer's channel during parquet load")
	fs.BoolVar(&params.LogsOnly, "logs-only", false, "Load only log rows from scenarios; skip parquet metrics and trace stats (interactive and headless)")
	parquetFormat := fs.String("parquet-format", "", "Parquet layout: v1 (observer-metrics-*/observer-logs-*), v2 (contexts.parquet + metrics-*/logs-*), or empty to auto-detect")
	fs.BoolVar(&params.RetainParquet, "retain-parquet", false, "Retain and sort all parquet rows instead of streaming them (headless mode only)")
	baselineDuration := fs.String("baseline-duration", "", "Baseline analysis window duration (e.g. \"7m\", \"0\" to disable). Default: enabled with 2m window.")
	muteNoisyMetrics := fs.Bool("mute-noisy-metrics", true, "Mute metrics that fire anomalies during the baseline window")
	allowedTypes := fs.String("allowed_types", "", "Comma-separated allowed metric types (e.g. \"Gauge,Count,Unknown\"); empty allows all types")
	fs.BoolVar(&params.ScopedScorer, "scoped-scorer", false, "Enable per-service scoped anomaly scorer and emit scoped_output in headless JSON")
	fs.BoolVar(&params.ScopedHostAndWorkload, "scoped-host-and-workload", true, "Enable host and workload scopes in the replay scoped anomaly scorer")
	fs.StringVar(&params.ScopedHostMaxSeverity, "scoped-host-max-severity", "high", "Maximum host severity cap recorded in scoped_output (low, medium, high)")

	if err := fs.Parse(args); err != nil {
		return CLIParams{}, err
	}
	params.ParquetFormat = bench.ParquetFormat(*parquetFormat)

	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	var (
		componentSettings observerimpl.ComponentSettings
		loaded            bench.LoadedTestbenchParams
		err               error
	)
	if *configFile != "" {
		loaded, err = bench.LoadTestbenchParamsSpec(*configFile, stdin)
		if err != nil {
			return CLIParams{}, fmt.Errorf("load component config: %w", err)
		}
		componentSettings = loaded.ComponentSettings
		if visited["use-metric-pipeline"] {
			componentSettings.UseMetricPipeline = *useMetricPipeline
		}
	} else {
		componentSettings, err = loadCLIComponentSettings("", *enableStr, *disableStr, *onlyStr, *useMetricPipeline)
		if err != nil {
			return CLIParams{}, err
		}
	}

	baseline := bench.DefaultTestbenchBaselineConfig()
	if loaded.HasBaseline {
		baseline = loaded.ComponentSettings.Baseline
	}
	if visited["baseline-duration"] {
		if *baselineDuration == "0" || *baselineDuration == "disabled" {
			baseline = observerimpl.BaselineConfig{Enabled: false}
		} else if *baselineDuration != "" {
			dur, parseErr := time.ParseDuration(*baselineDuration)
			if parseErr != nil {
				return CLIParams{}, fmt.Errorf("invalid --baseline-duration %q: %w", *baselineDuration, parseErr)
			}
			baseline.Enabled = true
			baseline.DurationSec = int64(dur.Seconds())
		} else {
			baseline.Enabled = true
			baseline.DurationSec = bench.DefaultTestbenchBaselineDurationSec
		}
	}
	if visited["mute-noisy-metrics"] {
		baseline.MuteNoisyMetrics = *muteNoisyMetrics
	}
	componentSettings.Baseline = baseline

	if loaded.Replay != nil {
		if loaded.Replay.SkipDroppedMetrics != nil && !visited["skip-dropped"] {
			params.SkipDroppedMetrics = *loaded.Replay.SkipDroppedMetrics
		}
		if loaded.Replay.LogsOnly != nil && !visited["logs-only"] {
			params.LogsOnly = *loaded.Replay.LogsOnly
		}
		// Interactive mode always retains parquet, whereas validateCLIParams
		// rejects RetainParquet=true without --headless. Only inherit
		// replay.retain_parquet from --config in headless mode so an exported
		// interactive effective_config.json can be passed back into either mode.
		if loaded.Replay.RetainParquet != nil && !visited["retain-parquet"] && params.Headless != "" {
			params.RetainParquet = *loaded.Replay.RetainParquet
		}
		if loaded.Replay.AllowedTypes != nil && !visited["allowed_types"] {
			params.AllowedTypes = append([]string(nil), (*loaded.Replay.AllowedTypes)...)
		}
		if loaded.Replay.ParquetFormat != nil && !visited["parquet-format"] {
			params.ParquetFormat = *loaded.Replay.ParquetFormat
		}
	}

	if visited["allowed_types"] {
		if *allowedTypes == "" {
			params.AllowedTypes = nil
		} else {
			rawTypes, parseErr := parseAllowedTypesFlag(*allowedTypes)
			if parseErr != nil {
				return CLIParams{}, fmt.Errorf("invalid --allowed_types: %w", parseErr)
			}
			if valErr := observerimpl.ValidateAllowedMetricTypes(rawTypes); valErr != nil {
				return CLIParams{}, fmt.Errorf("invalid --allowed_types: %w", valErr)
			}
			params.AllowedTypes = rawTypes
		}
	}

	if params.ScopedScorer {
		if _, valErr := scoring.ParseSeverityLevel(params.ScopedHostMaxSeverity); valErr != nil {
			return CLIParams{}, fmt.Errorf("invalid --scoped-host-max-severity: %w", valErr)
		}
		componentSettings.ScopedScorer = &observerimpl.ScopedAnomalyScorerConfig{
			HostScoringEnabled:     params.ScopedHostAndWorkload,
			WorkloadScoringEnabled: params.ScopedHostAndWorkload,
		}
	}

	params.ComponentSettings = observerimpl.ApplyTestbenchDefaults(componentSettings)
	params.StorageOverride = loaded.Storage
	return params, nil
}

func run(
	obs observerdef.Component,
	sseAccess testbenchimpl.SSEAccess,
	cfg config.Component,
	logger log.Component,
	params CLIParams,
) error {
	if err := validateCLIParams(params); err != nil {
		return err
	}

	debug, ok := obs.(observerimpl.DebugView)
	if !ok {
		return fmt.Errorf("observer does not implement DebugView")
	}

	tb, err := bench.New(obs, debug, sseAccess, bench.Config{
		ScenariosDir:             params.ScenariosDir,
		HTTPAddr:                 params.HTTPAddr,
		Cfg:                      cfg,
		Logger:                   logger,
		ComponentSettings:        params.ComponentSettings,
		StorageOverride:          params.StorageOverride,
		SkipDroppedMetrics:       params.SkipDroppedMetrics,
		LogsOnly:                 params.LogsOnly,
		ParquetFormat:            params.ParquetFormat,
		StreamParquet:            params.Headless != "" && !params.RetainParquet,
		IncludeDetectorAnomalies: params.IncludeDetectorAnomalies,
		TrackScorerHistory:       params.Headless == "",
		ScopedScorer:             params.ScopedScorer,
		ScopedHostAndWorkload:    params.ScopedHostAndWorkload,
		ScopedHostMaxSeverity:    params.ScopedHostMaxSeverity,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to create test bench: %v\n", err)
		return err
	}

	// SendAnomalyEvent mode: run scenario and send one Datadog event per correlation, then exit.
	if params.SendAnomalyEvent != "" {
		return tb.RunSendAnomalyEvents(params.SendAnomalyEvent)
	}

	// Headless mode: run scenario, write output, exit (no HTTP server)
	if params.Headless != "" {
		var stopCPUProfile func()
		if params.CPUProfile != "" {
			f, err := os.Create(params.CPUProfile)
			if err != nil {
				return fmt.Errorf("could not create CPU profile: %w", err)
			}
			if err := pprof.StartCPUProfile(f); err != nil {
				_ = f.Close()
				return fmt.Errorf("could not start CPU profile: %w", err)
			}
			stopCPUProfile = func() {
				pprof.StopCPUProfile()
				_ = f.Close()
				fmt.Printf("CPU profile written to %s\n", params.CPUProfile)
			}
			defer func() {
				if stopCPUProfile != nil {
					stopCPUProfile()
				}
			}()
		}
		if err := tb.RunHeadless(params.Headless, params.Output, params.Verbose); err != nil {
			return err
		}
		if stopCPUProfile != nil {
			stopCPUProfile()
			stopCPUProfile = nil
		}
		if params.MemProfile != "" {
			f, err := os.Create(params.MemProfile)
			if err != nil {
				return fmt.Errorf("could not create mem profile: %w", err)
			}
			defer f.Close()
			if err := pprof.WriteHeapProfile(f); err != nil {
				return fmt.Errorf("could not write mem profile: %w", err)
			}
			fmt.Printf("Heap profile written to %s\n", params.MemProfile)
		}
		return nil
	}

	if err := tb.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to start test bench: %v\n", err)
		return err
	}

	fmt.Printf("API server running at http://localhost%s\n", params.HTTPAddr)

	components := tb.GetComponents()
	fmt.Print("Detectors: ")
	var detectors []string
	for _, c := range components {
		if c.Category == "detector" {
			status := c.DisplayName
			if !c.Enabled {
				status += " (disabled)"
			}
			detectors = append(detectors, status)
		}
	}
	fmt.Println(strings.Join(detectors, ", "))

	fmt.Print("Correlators: ")
	var correlators []string
	for _, c := range components {
		if c.Category == "correlator" {
			status := c.DisplayName
			if !c.Enabled {
				status += " (disabled)"
			}
			correlators = append(correlators, status)
		}
	}
	fmt.Println(strings.Join(correlators, ", "))

	fmt.Print("Processing: ")
	var processing []string
	for _, c := range components {
		if c.Category == "processing" && c.Enabled {
			processing = append(processing, c.DisplayName)
		}
	}
	if len(processing) == 0 {
		fmt.Println("default")
	} else {
		fmt.Println(strings.Join(processing, ", "))
	}

	fmt.Println("\nEndpoints:")
	fmt.Println("  GET  /api/status                          - Server status")
	fmt.Println("  GET  /api/scenarios                       - List scenarios")
	fmt.Println("  POST /api/scenarios/{name}/load            - Load a scenario")
	fmt.Println("  GET  /api/components                      - List components")
	fmt.Println("  POST /api/components/{name}/toggle         - Toggle component")
	fmt.Println("  GET  /api/series                          - List all series")
	fmt.Println("  GET  /api/series/{ns}/{name}              - Get series data")
	fmt.Println("  GET  /api/anomalies                       - Get anomalies")
	fmt.Println("  GET  /api/correlations                    - Get correlations")
	fmt.Println("  GET  /api/reports                         - Get Datadog-style report events")
	fmt.Println("  GET  /api/components/{name}/data           - Get component data")
	fmt.Println("  GET  /api/stats                           - Correlator stats")
	fmt.Println()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	fmt.Println("\nShutting down...")
	if err := tb.Stop(); err != nil {
		fmt.Fprintf(os.Stderr, "Error during shutdown: %v\n", err)
	}

	return nil
}

func validateCLIParams(params CLIParams) error {
	if err := observerimpl.ValidateAllowedMetricTypes(params.AllowedTypes); err != nil {
		return fmt.Errorf("invalid allowed_types: %w", err)
	}
	if err := bench.ValidateParquetFormat(params.ParquetFormat); err != nil {
		return err
	}
	if params.RetainParquet && params.Headless == "" {
		return fmt.Errorf("--retain-parquet requires --headless")
	}
	if params.IncludeDetectorAnomalies && params.Headless == "" {
		return fmt.Errorf("--include-detector-anomalies requires --headless")
	}
	return nil
}

func parseAllowedTypesFlag(raw string) ([]string, error) {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return nil, nil
	}
	if err := observerimpl.ValidateAllowedMetricTypes(out); err != nil {
		return nil, err
	}
	return out, nil
}

func metricWorkflowName(useMetricPipeline bool) string {
	if useMetricPipeline {
		return "metric_pipeline"
	}
	return "legacy"
}

func loadCLIComponentSettings(configFile, enableStr, disableStr, onlyStr string, useMetricPipeline bool) (observerimpl.ComponentSettings, error) {
	var componentSettings observerimpl.ComponentSettings
	if configFile != "" {
		loaded, err := bench.LoadTestbenchParams(configFile)
		if err != nil {
			return observerimpl.ComponentSettings{}, fmt.Errorf("load component config: %w", err)
		}
		componentSettings = loaded
	} else {
		overrides := make(map[string]bool)
		if onlyStr != "" {
			onlySet := make(map[string]bool)
			for _, name := range strings.Split(onlyStr, ",") {
				name = strings.TrimSpace(name)
				if name != "" {
					onlySet[name] = true
				}
			}
			for _, entry := range observerimpl.TestbenchCatalogEntries() {
				if entry.Kind == "extractor" {
					continue
				}
				overrides[entry.Name] = onlySet[entry.Name]
			}
		} else {
			if enableStr != "" {
				for _, name := range strings.Split(enableStr, ",") {
					name = strings.TrimSpace(name)
					if name != "" {
						overrides[name] = true
					}
				}
			}
			if disableStr != "" {
				for _, name := range strings.Split(disableStr, ",") {
					name = strings.TrimSpace(name)
					if name != "" {
						overrides[name] = false
					}
				}
			}
		}
		componentSettings = observerimpl.ComponentSettings{Enabled: overrides}
	}

	if !componentSettings.UseMetricPipeline {
		fmt.Println("Warning: use_metric_pipeline=false is deprecated and ignored; running the metric pipeline")
	}
	componentSettings.UseMetricPipeline = true
	return componentSettings, nil
}
