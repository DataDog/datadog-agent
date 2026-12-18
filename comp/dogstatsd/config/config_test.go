// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package config

import (
	"testing"

	"github.com/stretchr/testify/assert"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

// ptr is a small helper that returns a pointer to the given value. Used below
// to express the tri-state (true, false, unset) of each config key in the
// truth table.
//
// TestTruthTable exhaustively verifies the DogStatsD routing truth table from
// https://github.com/DataDog/saluki/issues/1334#issuecomment-4292253054.
//
// Each test row expresses the three inputs as *bool, where nil means "not
// set by the user".
func TestTruthTable(t *testing.T) {
	cases := []struct {
		name          string
		useDogstatsd  *bool
		dpEnabled     *bool
		dpDogstatsd   *bool
		wantEnabled   bool
		wantInternal  bool
		wantDataPlane bool
	}{
		{"true_true_true", new(true), new(true), new(true), true, false, true},
		{"true_true_false", new(true), new(true), new(false), true, true, false},
		{"true_true_null", new(true), new(true), nil, true, false, true},
		{"true_false_null", new(true), new(false), nil, true, true, false},
		{"true_null_true", new(true), nil, new(true), true, true, false},
		{"true_null_false", new(true), nil, new(false), true, true, false},
		{"true_null_null", new(true), nil, nil, true, true, false},
		{"false_true_true", new(false), new(true), new(true), false, false, false},
		{"false_true_false", new(false), new(true), new(false), false, false, false},
		{"false_true_null", new(false), new(true), nil, false, false, false},
		{"false_false_null", new(false), new(false), nil, false, false, false},
		{"false_null_true", new(false), nil, new(true), false, false, false},
		{"false_null_false", new(false), nil, new(false), false, false, false},
		{"false_null_null", new(false), nil, nil, false, false, false},
		{"null_true_true", nil, new(true), new(true), true, false, true},
		{"null_true_false", nil, new(true), new(false), true, true, false},
		{"null_true_null", nil, new(true), nil, true, false, true},
		{"null_false_null", nil, new(false), nil, true, true, false},
		{"null_null_true", nil, nil, new(true), true, true, false},
		{"null_null_false", nil, nil, new(false), true, true, false},
		{"null_null_null", nil, nil, nil, true, true, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := configmock.New(t)
			if tc.useDogstatsd != nil {
				cfg.SetInTest("use_dogstatsd", *tc.useDogstatsd)
			}
			// Pin data_plane.enabled off unless a row sets it, so the rows that
			// leave it unset are deterministic.
			dpEnabled := false
			if tc.dpEnabled != nil {
				dpEnabled = *tc.dpEnabled
			}
			cfg.SetInTest("data_plane.enabled", dpEnabled)
			if tc.dpDogstatsd != nil {
				cfg.SetInTest("data_plane.dogstatsd.enabled", *tc.dpDogstatsd)
			}

			c := NewConfig(cfg)
			assert.Equal(t, tc.wantEnabled, c.Enabled(), "Enabled()")
			assert.Equal(t, tc.wantInternal, c.EnabledInternal(), "EnabledInternal()")
			assert.Equal(t, tc.wantDataPlane, c.EnabledDataPlane(), "EnabledDataPlane()")
		})
	}
}
