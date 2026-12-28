// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package cni

import (
	"go.yaml.in/yaml/v3"
)

// instanceConfig is the per-instance configuration of the check.
type instanceConfig struct {
	FlushIntervalSeconds int `yaml:"flush_interval_seconds"`
}

type configValueRange struct {
	min          int
	max          int
	defaultValue int
}

// flushIntervalSecondsValueRange: drops are flushed at least every 300s, at
// most every 1s.
var flushIntervalSecondsValueRange = &configValueRange{
	min:          1,
	max:          300,
	defaultValue: 15,
}

func validateValue(val *int, valueRange *configValueRange) {
	if *val == 0 {
		*val = valueRange.defaultValue
	} else if *val < valueRange.min {
		*val = valueRange.min
	} else if *val > valueRange.max {
		*val = valueRange.max
	}
}

// Parse parses and validates the instance configuration. The receiver is
// reset first, so that a setting the new configuration omits falls back to
// its default rather than keeping the value of the previous one.
func (c *instanceConfig) Parse(data []byte) error {
	*c = instanceConfig{}
	if err := yaml.Unmarshal(data, c); err != nil {
		return err
	}

	validateValue(&c.FlushIntervalSeconds, flushIntervalSecondsValueRange)

	return nil
}
