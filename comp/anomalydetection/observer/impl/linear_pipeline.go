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

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
)

// LinearHoltResidualConfig exposes the linear HoltResidual window surface.
// Zero values leave the corresponding HoltResidualDetector default intact.
type LinearHoltResidualConfig struct {
	WarmupPoints   int `json:"warmup_points"`
	ResidualWindow int `json:"residual_window"`
}

// LinearPipelineConfig holds construction-time linear pipeline parameters.
type LinearPipelineConfig struct {
	// Enabled activates the LINEAR metric route in MetricPipeline.
	Enabled bool `json:"enabled"`
	// HoltResidual selects and tunes HoltResidualDetector when non-nil.
	// An empty block uses defaults.
	HoltResidual *LinearHoltResidualConfig `json:"holt_residual,omitempty"`
}

// DefaultLinearPipelineConfig disables linear routing by default.
func DefaultLinearPipelineConfig() LinearPipelineConfig {
	return LinearPipelineConfig{
		Enabled: false,
	}
}

// validateLinearPipelineConfig checks linear pipeline and detector bounds.
func validateLinearPipelineConfig(cfg LinearPipelineConfig) error {
	if cfg.HoltResidual == nil {
		return nil
	}
	if cfg.HoltResidual.WarmupPoints < 0 {
		return fmt.Errorf("linear holt_residual warmup_points must be > 0, got %d", cfg.HoltResidual.WarmupPoints)
	}
	if cfg.HoltResidual.ResidualWindow < 0 {
		return fmt.Errorf("linear holt_residual residual_window must be > 0, got %d", cfg.HoltResidual.ResidualWindow)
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
func newLinearDetector(cfg LinearPipelineConfig) (linearDetector, error) {
	if err := validateLinearPipelineConfig(cfg); err != nil {
		return nil, err
	}
	holtCfg := DefaultHoltResidualConfig()
	if cfg.HoltResidual != nil {
		if cfg.HoltResidual.WarmupPoints > 0 {
			holtCfg.WarmupPoints = cfg.HoltResidual.WarmupPoints
		}
		if cfg.HoltResidual.ResidualWindow > 0 {
			holtCfg.ResidualWindow = cfg.HoltResidual.ResidualWindow
		}
	}
	return NewHoltResidualDetector(holtCfg), nil
}

// LinearPipeline wraps a linear-series detector under the MetricPipeline
// linear route naming contract.
type LinearPipeline struct {
	detector linearDetector
}

// newLinearPipeline wraps detector with the validated linear pipeline config.
func newLinearPipeline(detector linearDetector, cfg LinearPipelineConfig) (*LinearPipeline, error) {
	if detector == nil {
		return nil, errors.New("linear pipeline requires a detector")
	}
	if err := validateLinearPipelineConfig(cfg); err != nil {
		return nil, err
	}
	return &LinearPipeline{detector: detector}, nil
}

// effectiveConfig builds the post-normalization LinearPipelineConfig lazily from
// the live detector. Kept alongside newLinearDetector so detector selection and
// effective-config resolution stay in sync.
func (p *LinearPipeline) effectiveConfig() LinearPipelineConfig {
	cfg := LinearPipelineConfig{Enabled: true}
	if d, ok := p.detector.(*HoltResidualDetector); ok {
		cfg.HoltResidual = &LinearHoltResidualConfig{
			WarmupPoints:   d.config.WarmupPoints,
			ResidualWindow: d.config.ResidualWindow,
		}
	}
	return cfg
}

// Name identifies the composed workflow and its detector, e.g.
// "linear_pipeline:holt_residual".
func (p *LinearPipeline) Name() string {
	return "linear_pipeline:" + p.detector.Name()
}

// Ready reports the detector readiness, independent of gating outcomes.
func (p *LinearPipeline) Ready() bool { return p.detector.Ready() }

// DetectorPointWindow forwards the detector history requirement.
func (p *LinearPipeline) DetectorPointWindow() observer.DetectorPointWindow {
	return p.detector.DetectorPointWindow()
}

// Detect forwards detection to the wrapped linear detector.
func (p *LinearPipeline) Detect(
	storage observer.StorageReader,
	dataTime int64,
	filter observer.DetectionFilter,
) observer.DetectionResult {
	return p.detector.Detect(storage, dataTime, filter)
}

// RemoveSeries forwards series eviction to the detector.
func (p *LinearPipeline) RemoveSeries(refs []observer.SeriesRef) {
	p.detector.RemoveSeries(refs)
}

// Reset clears detector state.
func (p *LinearPipeline) Reset() {
	p.detector.Reset()
}
