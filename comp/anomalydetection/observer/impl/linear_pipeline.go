// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/logging"
	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
)

const defaultLinearMinRelativeChange = 0.25

// LinearScanMWConfig configures the slope ScanMW detector for linear series.
// Zero values keep the default ScanMWDetector settings.
type LinearScanMWConfig struct {
	MinPoints  int `json:"min_points"`
	MaxPoints  int `json:"max_points"`
	MinSegment int `json:"min_segment"`
}

// LinearHoltResidualConfig configures the HoltResidual detector for linear series.
// Zero values keep the default HoltResidualDetector settings.
type LinearHoltResidualConfig struct {
	WarmupPoints   int `json:"warmup_points"`
	ResidualWindow int `json:"residual_window"`
}

// LinearPipelineConfig holds construction-time linear pipeline parameters.
type LinearPipelineConfig struct {
	// Enabled activates the LINEAR metric route in MetricPipeline.
	Enabled bool `json:"enabled"`
	// MinRelativeChange is the minimum relative change between the before and
	// after slope medians required to emit a slope ScanMW anomaly.
	// Zero disables the gate. Ignored when HoltResidual is selected.
	MinRelativeChange float64 `json:"min_relative_change"`
	// ScanMW selects and configures slope ScanMW when non-nil.
	// When no detector block is specified, slope ScanMW is used by default.
	ScanMW *LinearScanMWConfig `json:"scanmw,omitempty"`
	// HoltResidual selects and configures HoltResidualDetector when non-nil.
	// An empty block uses defaults.
	HoltResidual *LinearHoltResidualConfig `json:"holt_residual,omitempty"`
}

// DefaultLinearPipelineConfig disables linear routing by default and configures
// a 25% minimum relative slope change gate for slope ScanMW when enabled.
func DefaultLinearPipelineConfig() LinearPipelineConfig {
	return LinearPipelineConfig{
		Enabled:           false,
		MinRelativeChange: defaultLinearMinRelativeChange,
	}
}

// validateLinearPipelineConfig checks linear pipeline and detector bounds.
func validateLinearPipelineConfig(cfg LinearPipelineConfig) error {
	if math.IsNaN(cfg.MinRelativeChange) || math.IsInf(cfg.MinRelativeChange, 0) || cfg.MinRelativeChange < 0 {
		return fmt.Errorf("linear pipeline min_relative_change must be a non-negative finite number, got %v", cfg.MinRelativeChange)
	}
	if cfg.ScanMW != nil && cfg.HoltResidual != nil {
		return errors.New("linear pipeline accepts at most one detector block")
	}
	if cfg.ScanMW != nil {
		if cfg.ScanMW.MinPoints < 0 {
			return fmt.Errorf("linear scanmw min_points must be > 0, got %d", cfg.ScanMW.MinPoints)
		}
		if cfg.ScanMW.MaxPoints < 0 {
			return fmt.Errorf("linear scanmw max_points must be > 0, got %d", cfg.ScanMW.MaxPoints)
		}
		if cfg.ScanMW.MinSegment < 0 {
			return fmt.Errorf("linear scanmw min_segment must be > 0, got %d", cfg.ScanMW.MinSegment)
		}
	}
	if cfg.HoltResidual != nil {
		if cfg.HoltResidual.WarmupPoints < 0 {
			return fmt.Errorf("linear holt_residual warmup_points must be > 0, got %d", cfg.HoltResidual.WarmupPoints)
		}
		if cfg.HoltResidual.ResidualWindow < 0 {
			return fmt.Errorf("linear holt_residual residual_window must be > 0, got %d", cfg.HoltResidual.ResidualWindow)
		}
	}
	return nil
}

// ParseLinearPipelineConfigJSON decodes linear pipeline JSON configuration.
func ParseLinearPipelineConfigJSON(raw []byte) (*LinearPipelineConfig, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	linear := DefaultLinearPipelineConfig()
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&linear); err != nil {
		return nil, fmt.Errorf("parse linear pipeline config: %w", err)
	}
	if err := validateLinearPipelineConfig(linear); err != nil {
		return nil, err
	}
	return &linear, nil
}

// linearDetector is the detector contract LinearPipeline composes.
type linearDetector interface {
	pipelineDetector
	observer.DetectorPointWindowRequirement
}

// newLinearDetector constructs the configured linear-route detector.
// Slope ScanMW is selected by default when no detector block is set.
func newLinearDetector(cfg LinearPipelineConfig) (linearDetector, error) {
	if err := validateLinearPipelineConfig(cfg); err != nil {
		return nil, err
	}
	if cfg.HoltResidual != nil {
		holtCfg := DefaultHoltResidualConfig()
		if cfg.HoltResidual.WarmupPoints > 0 {
			holtCfg.WarmupPoints = cfg.HoltResidual.WarmupPoints
		}
		if cfg.HoltResidual.ResidualWindow > 0 {
			holtCfg.ResidualWindow = cfg.HoltResidual.ResidualWindow
		}
		return NewHoltResidualDetector(holtCfg), nil
	}
	scanmwCfg := DefaultScanMWConfig()
	if cfg.ScanMW != nil {
		if cfg.ScanMW.MinPoints > 0 {
			scanmwCfg.MinPoints = cfg.ScanMW.MinPoints
		}
		if cfg.ScanMW.MaxPoints > 0 {
			scanmwCfg.MaxPoints = cfg.ScanMW.MaxPoints
		}
		if cfg.ScanMW.MinSegment > 0 {
			scanmwCfg.MinSegment = cfg.ScanMW.MinSegment
		}
	}
	return NewSlopeScanMWDetector(scanmwCfg), nil
}

// LinearPipeline wraps a linear-series detector under the MetricPipeline
// linear route naming contract and optional relative-change gate.
type LinearPipeline struct {
	detector              linearDetector
	gate                  *relativeChangeGate // nil when disabled or when using HoltResidual
	warnedMissingEvidence bool
}

// newLinearPipeline wraps detector with the validated linear pipeline config.
func newLinearPipeline(detector linearDetector, cfg LinearPipelineConfig) (*LinearPipeline, error) {
	if detector == nil {
		return nil, errors.New("linear pipeline requires a detector")
	}
	if err := validateLinearPipelineConfig(cfg); err != nil {
		return nil, err
	}
	var gate *relativeChangeGate
	if cfg.HoltResidual == nil && cfg.MinRelativeChange > 0 {
		gate = &relativeChangeGate{minChange: cfg.MinRelativeChange}
	}
	return &LinearPipeline{detector: detector, gate: gate}, nil
}

// effectiveConfig builds the post-normalization LinearPipelineConfig lazily from
// the live detector. Kept alongside newLinearDetector so detector selection and
// effective-config resolution stay in sync.
func (p *LinearPipeline) effectiveConfig() LinearPipelineConfig {
	cfg := LinearPipelineConfig{Enabled: true}
	if p.gate != nil {
		cfg.MinRelativeChange = p.gate.minChange
	}
	switch d := p.detector.(type) {
	case *ScanMWDetector:
		cfg.ScanMW = &LinearScanMWConfig{
			MinPoints:  d.config.MinPoints,
			MaxPoints:  d.config.MaxPoints,
			MinSegment: d.config.MinSegment,
		}
	case *HoltResidualDetector:
		cfg.HoltResidual = &LinearHoltResidualConfig{
			WarmupPoints:   d.config.WarmupPoints,
			ResidualWindow: d.config.ResidualWindow,
		}
	}
	return cfg
}

// Name identifies the composed workflow and its detector, e.g.
// "linear_pipeline:scanmw".
func (p *LinearPipeline) Name() string {
	return "linear_pipeline:" + p.detector.Name()
}

// Ready reports the detector readiness, independent of gating outcomes.
func (p *LinearPipeline) Ready() bool { return p.detector.Ready() }

// DetectorPointWindow forwards the detector history requirement.
func (p *LinearPipeline) DetectorPointWindow() observer.DetectorPointWindow {
	return p.detector.DetectorPointWindow()
}

// Detect forwards detection to the wrapped linear detector and applies any
// configured relative-change gate.
func (p *LinearPipeline) Detect(
	storage observer.StorageReader,
	dataTime int64,
	filter observer.DetectionFilter,
) observer.DetectionResult {
	result := p.detector.Detect(storage, dataTime, filter)
	if p.gate == nil || len(result.Anomalies) == 0 {
		return result
	}
	accepted := make([]observer.Anomaly, 0, len(result.Anomalies))
	for _, anomaly := range result.Anomalies {
		if anomaly.LevelChange == nil && !p.warnedMissingEvidence {
			p.warnedMissingEvidence = true
			logging.Warnf("linear pipeline %s: anomaly without level-change evidence; the gate mutes such candidates", p.Name())
		}
		if p.gate.passes(anomaly) {
			accepted = append(accepted, anomaly)
		} else {
			p.gate.rejected++
		}
	}
	return observer.DetectionResult{Anomalies: accepted}
}

// RemoveSeries forwards series eviction to the detector.
func (p *LinearPipeline) RemoveSeries(refs []observer.SeriesRef) {
	p.detector.RemoveSeries(refs)
}

// Reset clears detector state and pending gate rejection counts.
func (p *LinearPipeline) Reset() {
	p.detector.Reset()
	if p.gate != nil {
		p.gate.clear()
	}
}

// drainGatedRejections returns and clears the number of candidates muted by
// the gate since the last drain. Zero when the gate is disabled.
func (p *LinearPipeline) drainGatedRejections() uint64 {
	if p.gate == nil {
		return 0
	}
	return p.gate.drain()
}
