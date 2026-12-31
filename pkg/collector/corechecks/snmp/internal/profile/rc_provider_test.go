// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

package profile

import (
	"testing"
	"time"

	"github.com/DataDog/datadog-agent/pkg/networkdevice/profile/profiledefinition"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnpackRawConfigs(t *testing.T) {
	brokenConfig := state.RawConfig{Config: []byte(`{
		"profile_definition": {
			"name": "broken-profile",
			"metrics": [not valid json]
		}
	}`)}

	someProfile := ProfileConfig{
		Definition: profiledefinition.ProfileDefinition{
			Name: "some-profile",
			Metrics: []profiledefinition.MetricsConfig{
				{Symbol: profiledefinition.SymbolConfig{
					OID:  "1.2.3.0",
					Name: "someMetric",
				}},
			},
		},
		IsUserProfile: true,
	}

	someProfileRaw := state.RawConfig{Config: []byte(`{
		"profile_definition": {
			"name": "some-profile",
			"metrics": [{
				"symbol": {
					"OID": "1.2.3.0",
					"name": "someMetric"
				}
			}]
		}
	}`)}

	profileWithStringScaleFactor := ProfileConfig{
		Definition: profiledefinition.ProfileDefinition{
			Name: "some-profile",
			Metrics: []profiledefinition.MetricsConfig{
				{Symbol: profiledefinition.SymbolConfig{
					OID:         "1.2.3.0",
					Name:        "someMetric",
					ScaleFactor: 1.23,
				}},
			},
		},
		IsUserProfile: true,
	}
	profileRawWithStringScaleFactor := state.RawConfig{Config: []byte(`{
		"profile_definition": {
			"name": "some-profile",
			"metrics": [{
				"symbol": {
					"OID": "1.2.3.0",
					"name": "someMetric",
					"scale_factor_string": "1.23"
				}
			}]
		}
	}`)}

	profileRawWithWrongStringScaleFactor := state.RawConfig{Config: []byte(`{
		"profile_definition": {
			"name": "some-profile",
			"metrics": [{
				"symbol": {
					"OID": "1.2.3.0",
					"name": "someMetric",
					"scale_factor_string": "not a float"
				}
			}]
		}
	}`)}

	type testCase struct {
		name             string
		configs          map[string]state.RawConfig
		expectedProfiles ProfileConfigMap
		expectedErrors   map[string]string
	}

	for _, tc := range []testCase{{
		name: "normal profile",
		configs: map[string]state.RawConfig{
			"some-id": someProfileRaw,
		},
		expectedProfiles: ProfileConfigMap{
			"some-profile": someProfile,
		},
		expectedErrors: nil,
	}, {
		name: "broken profile",
		configs: map[string]state.RawConfig{
			"some-id": brokenConfig,
		},
		expectedProfiles: ProfileConfigMap{},
		expectedErrors: map[string]string{
			"some-id": "could not unmarshal",
		},
	}, {
		name: "duplicate profile",
		configs: map[string]state.RawConfig{
			"id-1": someProfileRaw,
			"id-2": someProfileRaw,
		},
		expectedProfiles: ProfileConfigMap{
			"some-profile": someProfile,
		},
		expectedErrors: map[string]string{
			"id-2": "multiple profiles for name: \"some-profile\"",
		},
	}, {
		name: "multiple problems",
		configs: map[string]state.RawConfig{
			"id-1":   someProfileRaw,
			"id-2":   someProfileRaw,
			"broken": brokenConfig,
		},
		expectedProfiles: ProfileConfigMap{
			"some-profile": someProfile,
		},
		expectedErrors: map[string]string{
			"id-2":   "multiple profiles for name: \"some-profile\"",
			"broken": "could not unmarshal",
		},
	}, {
		name: "profile with string scale factor",
		configs: map[string]state.RawConfig{
			"some-id": profileRawWithStringScaleFactor,
		},
		expectedProfiles: ProfileConfigMap{
			"some-profile": profileWithStringScaleFactor,
		},
		expectedErrors: nil,
	}, {
		name: "profile with wrong string scale factor",
		configs: map[string]state.RawConfig{
			"some-id": profileRawWithWrongStringScaleFactor,
		},
		expectedProfiles: ProfileConfigMap{},
		expectedErrors: map[string]string{
			"some-id": "could not parse scale factor \"not a float\" as float64: strconv.ParseFloat: parsing \"not a float\": invalid syntax",
		},
	}, {
		name: "profile with candidate and column scale_factor_string",
		configs: map[string]state.RawConfig{
			"cand-id": {Config: []byte(`{
				"profile_definition": {
					"name": "candidate-profile",
					"metrics": [
						{
							"symbol": {
								"name": "sysUpTimeInstance",
								"selection_strategy": "rollover_safe",
								"candidates": [
									{"OID": "1.3.6.1.2.1.1.3.0"},
									{"OID": "1.3.6.1.6.3.10.2.1.3.0", "scale_factor_string": "100"}
								]
							}
						},
						{
							"symbols": [
								{
									"OID": "1.2.3.1",
									"name": "colSingle",
									"scale_factor_string": "0.5"
								},
								{
									"name": "colMulti",
									"candidates": [
										{"OID": "1.2.3.2", "scale_factor_string": "2.5"}
									]
								}
							]
						}
					]
				}
			}`)},
		},
		expectedProfiles: ProfileConfigMap{
			"candidate-profile": {
				Definition: profiledefinition.ProfileDefinition{
					Name: "candidate-profile",
					Metrics: []profiledefinition.MetricsConfig{
						{
							Symbol: profiledefinition.SymbolConfig{
								Name:              "sysUpTimeInstance",
								SelectionStrategy: profiledefinition.MetricSelectionStrategyRolloverSafe,
								Candidates: []profiledefinition.SymbolConfig{
									{OID: "1.3.6.1.2.1.1.3.0"},
									{OID: "1.3.6.1.6.3.10.2.1.3.0", ScaleFactor: 100},
								},
							},
						},
						{
							Symbols: []profiledefinition.SymbolConfig{
								{OID: "1.2.3.1", Name: "colSingle", ScaleFactor: 0.5},
								{
									Name: "colMulti",
									Candidates: []profiledefinition.SymbolConfig{
										{OID: "1.2.3.2", ScaleFactor: 2.5},
									},
								},
							},
						},
					},
				},
				IsUserProfile: true,
			},
		},
		expectedErrors: nil,
	}, {
		name: "profile with invalid candidate scale_factor_string",
		configs: map[string]state.RawConfig{
			"bad-cand-id": {Config: []byte(`{
				"profile_definition": {
					"name": "bad-cand-profile",
					"metrics": [{
						"symbol": {
							"name": "sysUpTimeInstance",
							"candidates": [
								{"OID": "1.3.6.1.6.3.10.2.1.3.0", "scale_factor_string": "bad"}
							]
						}
					}]
				}
			}`)},
		},
		expectedProfiles: ProfileConfigMap{},
		expectedErrors: map[string]string{
			"bad-cand-id": "could not parse scale factor \"bad\" as float64",
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			profiles, errors := unpackRawConfigs(tc.configs)
			assert.Equal(t, tc.expectedProfiles, profiles)
			for k, v := range tc.expectedErrors {
				err := errors[k]
				assert.ErrorContains(t, err, v, "expected error %q for key %q", v, k)
			}
			for k, v := range errors {
				if _, ok := tc.expectedErrors[k]; !ok {
					t.Errorf("unexpected error %q for key %q", v, k)
				}
			}
		})
	}
}

func TestMakeOnUpdate_RejectsProfileWithInvalidScaleFactorString(t *testing.T) {
	up := &UpdatableProvider{}
	up.Update(ProfileConfigMap{}, ProfileConfigMap{}, time.Now())

	onUpdate := makeOnUpdate(up)
	statuses := make(map[string]state.ApplyStatus)
	onUpdate(map[string]state.RawConfig{
		"valid-id": {Config: []byte(`{
			"profile_definition": {
				"name": "valid-profile",
				"metrics": [{
					"symbol": {
						"name": "sysUpTimeInstance",
						"candidates": [
							{"OID": "1.3.6.1.2.1.1.3.0"},
							{"OID": "1.3.6.1.6.3.10.2.1.3.0", "scale_factor_string": "100"}
						]
					}
				}]
			}
		}`)},
		"invalid-id": {Config: []byte(`{
			"profile_definition": {
				"name": "invalid-profile",
				"metrics": [{
					"symbol": {
						"name": "sysUpTimeInstance",
						"candidates": [
							{"OID": "1.3.6.1.2.1.1.3.0"},
							{"OID": "1.3.6.1.6.3.10.2.1.3.0", "scale_factor_string": "not-a-number"}
						]
					}
				}]
			}
		}`)},
	}, func(k string, status state.ApplyStatus) {
		statuses[k] = status
	})

	assert.Equal(t, state.ApplyStateAcknowledged, statuses["valid-id"].State)
	assert.Equal(t, state.ApplyStateError, statuses["invalid-id"].State)
	assert.Contains(t, statuses["invalid-id"].Error, "could not parse scale factor")

	valid := up.GetProfile("valid-profile")
	require.NotNil(t, valid)
	assert.Equal(t, float64(100), valid.Definition.Metrics[0].Symbol.Candidates[1].ScaleFactor)
	assert.Nil(t, up.GetProfile("invalid-profile"), "profile with invalid scale_factor_string must not be installed")
}
