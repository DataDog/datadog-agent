// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package profiledefinition

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
)

func Test_IsLegacyMetrics(t *testing.T) {
	tests := []struct {
		name           string
		metrics        []MetricsConfig
		expectedResult bool
	}{
		{
			name: "metrics are not legacy",
			metrics: []MetricsConfig{
				{
					Name: "foo",
				},
				{
					MIB:  "FOO-MIB",
					OID:  "1.2.3.4",
					Name: "foo",
				},
				{
					MIB: "FOO-MIB",
					Symbol: SymbolConfig{
						OID:  "1.2.3.4",
						Name: "foo",
					},
				},
				{
					MIB: "FOO-MIB",
					Symbols: []SymbolConfig{
						{
							OID:  "1.2.3.4.1",
							Name: "foo1",
						},
						{
							OID:  "1.2.3.4.2",
							Name: "foo2",
						},
					},
				},
				{
					MIB: "FOO-MIB",
					Symbols: []SymbolConfig{
						{
							Name:             "foo",
							ConstantValueOne: true,
						},
						{
							OID:  "1.2.3.4",
							Name: "foo2",
						},
					},
				},
			},
			expectedResult: false,
		},
		{
			name: "one metrics is legacy",
			metrics: []MetricsConfig{
				{
					MIB:  "FOO-MIB",
					OID:  "1.2.3.4",
					Name: "foo",
				},
				{
					MIB: "FOO-MIB",
					Symbol: SymbolConfig{
						Name: "foo",
					},
				},
			},
			expectedResult: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isLegacyMetrics := IsLegacyMetrics(tt.metrics)
			assert.Equal(t, tt.expectedResult, isLegacyMetrics)
		})
	}
}

func Test_ValidateEnrichMetrics(t *testing.T) {
	tests := []struct {
		name            string
		metrics         []MetricsConfig
		expectedErrors  []string
		expectedMetrics []MetricsConfig
	}{
		{
			name: "either table symbol or scalar symbol must be provided",
			metrics: []MetricsConfig{
				{},
			},
			expectedErrors: []string{
				"either a table symbol or a scalar symbol must be provided",
			},
			expectedMetrics: []MetricsConfig{
				{},
			},
		},
		{
			name: "table column symbols and scalar symbol cannot be both provided",
			metrics: []MetricsConfig{
				{
					Symbol: SymbolConfig{
						OID:  "1.2",
						Name: "abc",
					},
					Symbols: []SymbolConfig{
						{
							OID:  "1.2",
							Name: "abc",
						},
					},
					MetricTags: MetricTagConfigList{
						MetricTagConfig{},
					},
				},
			},
			expectedErrors: []string{
				"table symbol and scalar symbol cannot be both provided",
			},
		},
		{
			name: "multiple errors",
			metrics: []MetricsConfig{
				{},
				{
					Symbol: SymbolConfig{
						OID:  "1.2",
						Name: "abc",
					},
					Symbols: []SymbolConfig{
						{
							OID:  "1.2",
							Name: "abc",
						},
					},
					MetricTags: MetricTagConfigList{
						MetricTagConfig{},
					},
				},
			},
			expectedErrors: []string{
				"either a table symbol or a scalar symbol must be provided",
				"table symbol and scalar symbol cannot be both provided",
			},
		},
		{
			name: "missing symbol name",
			metrics: []MetricsConfig{
				{
					Symbol: SymbolConfig{
						OID: "1.2.3",
					},
				},
			},
			expectedErrors: []string{
				"either a table symbol or a scalar symbol must be provided",
			},
		},
		{
			name: "table column symbol name missing",
			metrics: []MetricsConfig{
				{
					Symbols: []SymbolConfig{
						{
							OID: "1.2",
						},
						{
							Name: "abc",
						},
					},
					MetricTags: MetricTagConfigList{
						MetricTagConfig{},
					},
				},
			},
			expectedErrors: []string{
				"symbol name missing: name=`` oid=`1.2`",
				"symbol oid or send_as_one missing: name=`abc` oid=``",
			},
		},
		{
			name: "table external metric column tag symbol error",
			metrics: []MetricsConfig{
				{
					Symbols: []SymbolConfig{
						{
							OID:  "1.2",
							Name: "abc",
						},
					},
					MetricTags: MetricTagConfigList{
						MetricTagConfig{
							Symbol: SymbolConfigCompat{
								OID: "1.2.3",
							},
						},
						MetricTagConfig{
							Symbol: SymbolConfigCompat{
								Name: "abc",
							},
						},
					},
				},
			},
			expectedErrors: []string{
				"symbol name missing: name=`` oid=`1.2.3`",
				"symbol oid missing: name=`abc` oid=``",
			},
		},
		{
			name: "missing MetricTags",
			metrics: []MetricsConfig{
				{
					Symbols: []SymbolConfig{
						{
							OID:  "1.2",
							Name: "abc",
						},
					},
					MetricTags: MetricTagConfigList{},
				},
			},
			expectedErrors: []string{
				"column symbols doesn't have a 'metric_tags' section",
			},
		},
		{
			name: "table external metric column tag MIB error",
			metrics: []MetricsConfig{
				{
					Symbols: []SymbolConfig{
						{
							OID:  "1.2",
							Name: "abc",
						},
					},
					MetricTags: MetricTagConfigList{
						MetricTagConfig{
							Symbol: SymbolConfigCompat{
								OID: "1.2.3",
							},
						},
						MetricTagConfig{
							Symbol: SymbolConfigCompat{
								Name: "abc",
							},
						},
					},
				},
			},
			expectedErrors: []string{
				"symbol name missing: name=`` oid=`1.2.3`",
				"symbol oid missing: name=`abc` oid=``",
			},
		},
		{
			name: "missing match tags",
			metrics: []MetricsConfig{
				{
					Symbols: []SymbolConfig{
						{
							OID:  "1.2",
							Name: "abc",
						},
					},
					MetricTags: MetricTagConfigList{
						MetricTagConfig{
							Symbol: SymbolConfigCompat{
								OID:  "1.2.3",
								Name: "abc",
							},
							Match: "([a-z])",
						},
					},
				},
			},
			expectedErrors: []string{
				"`tags` mapping must be provided if `match` (`([a-z])`) is defined",
			},
		},
		{
			name: "match cannot compile regex",
			metrics: []MetricsConfig{
				{
					Symbols: []SymbolConfig{
						{
							OID:  "1.2",
							Name: "abc",
						},
					},
					MetricTags: MetricTagConfigList{
						MetricTagConfig{
							Symbol: SymbolConfigCompat{
								OID:  "1.2.3",
								Name: "abc",
							},
							Match: "([a-z)",
							Tags: map[string]string{
								"foo": "bar",
							},
						},
					},
				},
			},
			expectedErrors: []string{
				"cannot compile `match` (`([a-z)`)",
			},
		},
		{
			name: "match cannot compile regex",
			metrics: []MetricsConfig{
				{
					Symbols: []SymbolConfig{
						{
							OID:  "1.2",
							Name: "abc",
						},
					},
					MetricTags: MetricTagConfigList{
						MetricTagConfig{
							Symbol: SymbolConfigCompat{
								OID:  "1.2.3",
								Name: "abc",
							},
							Tag: "hello",
							IndexTransform: []MetricIndexTransform{
								{
									Start: 2,
									End:   1,
								},
							},
						},
					},
				},
			},
			expectedErrors: []string{
				"transform rule end should be greater than start. Invalid rule",
			},
		},
		{
			name: "compiling extract_value",
			metrics: []MetricsConfig{
				{
					Symbol: SymbolConfig{
						OID:          "1.2.3",
						Name:         "myMetric",
						ExtractValue: `(\d+)C`,
					},
				},
				{
					Symbols: []SymbolConfig{
						{
							OID:          "1.2",
							Name:         "hey",
							ExtractValue: `(\d+)C`,
						},
					},
					MetricTags: MetricTagConfigList{
						MetricTagConfig{
							Symbol: SymbolConfigCompat{
								OID:          "1.2.3",
								Name:         "abc",
								ExtractValue: `(\d+)C`,
							},
							Tag: "hello",
						},
					},
				},
			},
			expectedMetrics: []MetricsConfig{
				{
					Symbol: SymbolConfig{
						OID:                  "1.2.3",
						Name:                 "myMetric",
						ExtractValue:         `(\d+)C`,
						ExtractValueCompiled: regexp.MustCompile(`(\d+)C`),
					},
				},
				{
					Symbols: []SymbolConfig{
						{
							OID:                  "1.2",
							Name:                 "hey",
							ExtractValue:         `(\d+)C`,
							ExtractValueCompiled: regexp.MustCompile(`(\d+)C`),
						},
					},
					MetricTags: MetricTagConfigList{
						MetricTagConfig{
							Symbol: SymbolConfigCompat{
								OID:                  "1.2.3",
								Name:                 "abc",
								ExtractValue:         `(\d+)C`,
								ExtractValueCompiled: regexp.MustCompile(`(\d+)C`),
							},
							Tag: "hello",
						},
					},
				},
			},
			expectedErrors: []string{},
		},
		{
			name: "error compiling extract_value",
			metrics: []MetricsConfig{
				{
					Symbol: SymbolConfig{
						OID:          "1.2.3",
						Name:         "myMetric",
						ExtractValue: "[{",
					},
				},
			},
			expectedErrors: []string{
				"cannot compile `extract_value`",
			},
		},
		{
			name: "constant_value_one usage in column symbol",
			metrics: []MetricsConfig{
				{
					Symbols: []SymbolConfig{
						{
							Name:             "abc",
							ConstantValueOne: true,
						},
					},
					MetricTags: MetricTagConfigList{
						MetricTagConfig{
							Symbol: SymbolConfigCompat{
								Name: "abc",
								OID:  "1.2.3",
							},
							Tag: "hello",
						},
					},
				},
			},
			expectedErrors: []string{},
		},
		{
			name: "constant_value_one usage in scalar symbol",
			metrics: []MetricsConfig{
				{
					Symbol: SymbolConfig{
						Name:             "myMetric",
						ConstantValueOne: true,
					},
				},
			},
			expectedErrors: []string{
				"either a table symbol or a scalar symbol must be provided",
			},
		},
		{
			name: "constant_value_one usage in scalar symbol with OID",
			metrics: []MetricsConfig{
				{
					Symbol: SymbolConfig{
						OID:              "1.2.3",
						Name:             "myMetric",
						ConstantValueOne: true,
					},
				},
			},
			expectedErrors: []string{
				"`constant_value_one` cannot be used outside of tables",
			},
		},
		{
			name: "constant_value_one usage in metric tags",
			metrics: []MetricsConfig{
				{
					Symbols: []SymbolConfig{
						{
							OID:  "1.2",
							Name: "abc",
						},
					},
					MetricTags: MetricTagConfigList{
						MetricTagConfig{
							Symbol: SymbolConfigCompat{
								Name:             "abc",
								ConstantValueOne: true,
							},
							Tag: "hello",
						},
					},
				},
			},
			expectedErrors: []string{
				"symbol oid missing",
				"`constant_value_one` cannot be used outside of tables",
			},
		},
		{
			name: "metric_type usage in column symbol",
			metrics: []MetricsConfig{
				{
					Symbols: []SymbolConfig{
						{
							Name:       "abc",
							OID:        "1.2.3",
							MetricType: ProfileMetricTypeCounter,
						},
					},
					MetricTags: MetricTagConfigList{
						MetricTagConfig{
							Symbol: SymbolConfigCompat{
								Name: "abc",
								OID:  "1.2.3",
							},
							Tag: "hello",
						},
					},
				},
			},
			expectedErrors: []string{},
		},
		{
			name: "metric_type usage in scalar symbol",
			metrics: []MetricsConfig{
				{
					Symbol: SymbolConfig{
						Name:       "abc",
						OID:        "1.2.3",
						MetricType: ProfileMetricTypeCounter,
					},
				},
			},
			expectedErrors: []string{},
		},
		{
			name: "ERROR metric_type usage in metric_tags",
			metrics: []MetricsConfig{
				{
					Symbols: []SymbolConfig{
						{
							Name: "abc",
							OID:  "1.2.3",
						},
					},
					MetricTags: MetricTagConfigList{
						MetricTagConfig{
							Symbol: SymbolConfigCompat{
								Name:       "abc",
								OID:        "1.2.3",
								MetricType: ProfileMetricTypeCounter,
							},
							Tag: "hello",
						},
					},
				},
			},
			expectedErrors: []string{
				"`metric_type` cannot be used outside scalar/table metric symbols and metrics root",
			},
		},
		{
			name: "metric root forced_type converted to metric_type",
			metrics: []MetricsConfig{
				{
					ForcedType: ProfileMetricTypeCounter,
					Symbols: []SymbolConfig{
						{
							Name: "abc",
							OID:  "1.2.3",
						},
					},
					MetricTags: MetricTagConfigList{
						MetricTagConfig{
							Symbol: SymbolConfigCompat{
								Name: "abc",
								OID:  "1.2.3",
							},
							Tag: "hello",
						},
					},
				},
			},
			expectedMetrics: []MetricsConfig{
				{
					MetricType: ProfileMetricTypeCounter,
					Symbols: []SymbolConfig{
						{
							Name: "abc",
							OID:  "1.2.3",
						},
					},
					MetricTags: MetricTagConfigList{
						MetricTagConfig{
							Symbol: SymbolConfigCompat{
								Name: "abc",
								OID:  "1.2.3",
							},
							Tag: "hello",
						},
					},
				},
			},
		},
		{
			name: "mapping used without tag",
			metrics: []MetricsConfig{
				{
					Symbols: []SymbolConfig{
						{
							OID:  "1.2",
							Name: "abc",
						},
					},
					MetricTags: MetricTagConfigList{
						MetricTagConfig{
							Symbol: SymbolConfigCompat{
								OID:  "1.2",
								Name: "abc",
							},
							Mapping: map[string]string{
								"1": "abc",
								"2": "def",
							},
						},
					},
				},
			},
			expectedErrors: []string{"`tag` must be provided if `mapping` (`map[1:abc 2:def]`) is defined"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errors := ValidateEnrichMetrics(tt.metrics)
			assert.Equal(t, len(tt.expectedErrors), len(errors), fmt.Sprintf("ERRORS: %v", errors))
			for i := range errors {
				assert.Contains(t, errors[i], tt.expectedErrors[i])
			}
			if tt.expectedMetrics != nil {
				assert.Equal(t, tt.expectedMetrics, tt.metrics)
			}
		})
	}
}

func Test_ValidateEnrichMetricTags(t *testing.T) {
	tests := []struct {
		name            string
		metrics         []MetricTagConfig
		expectedErrors  []string
		expectedMetrics []MetricTagConfig
	}{
		{
			name: "Move OID to Symbol",
			metrics: []MetricTagConfig{
				{
					OID: "1.2.3.4",
					Symbol: SymbolConfigCompat{
						Name: "mySymbol",
					},
				},
			},
			expectedMetrics: []MetricTagConfig{
				{
					Symbol: SymbolConfigCompat{
						OID:  "1.2.3.4",
						Name: "mySymbol",
					},
				},
			},
		},
		{
			name: "Metric tag OID and symbol.OID cannot be both declared",
			metrics: []MetricTagConfig{
				{
					OID: "1.2.3.4",
					Symbol: SymbolConfigCompat{
						OID:  "1.2.3.5",
						Name: "mySymbol",
					},
				},
			},
			expectedErrors: []string{
				"metric tag OID and symbol.OID cannot be both declared",
			},
		},
		{
			name: "metric tag symbol and column cannot be both declared",
			metrics: []MetricTagConfig{
				{
					Symbol: SymbolConfigCompat{
						OID:  "1.2.3.5",
						Name: "mySymbol",
					},
					Column: SymbolConfig{
						OID:  "1.2.3.5",
						Name: "mySymbol",
					},
				},
			},
			expectedErrors: []string{
				"metric tag symbol and column cannot be both declared",
			},
		},
		{
			name: "Missing OID",
			metrics: []MetricTagConfig{
				{
					Symbol: SymbolConfigCompat{
						Name: "mySymbol",
					},
				},
			},
			expectedErrors: []string{
				"symbol oid missing",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errors := ValidateEnrichMetricTags(tt.metrics)
			assert.Equal(t, len(tt.expectedErrors), len(errors), fmt.Sprintf("ERRORS: %v", errors))
			for i := range errors {
				assert.Contains(t, errors[i], tt.expectedErrors[i])
			}
			if tt.expectedMetrics != nil {
				assert.Equal(t, tt.expectedMetrics, tt.metrics)
			}
		})
	}
}

func Test_validateEnrichMetadata(t *testing.T) {
	tests := []struct {
		name             string
		metadata         MetadataConfig
		expectedErrors   []string
		expectedMetadata MetadataConfig
	}{
		{
			name: "both field symbol and value can be provided",
			metadata: MetadataConfig{
				"device": MetadataResourceConfig{
					Fields: map[string]MetadataField{
						"name": {
							Value: "hey",
							Symbol: SymbolConfig{
								OID:  "1.2.3",
								Name: "someSymbol",
							},
						},
					},
				},
			},
			expectedMetadata: MetadataConfig{
				"device": MetadataResourceConfig{
					Fields: map[string]MetadataField{
						"name": {
							Value: "hey",
							Symbol: SymbolConfig{
								OID:  "1.2.3",
								Name: "someSymbol",
							},
						},
					},
				},
			},
		},
		{
			name: "invalid regex pattern for symbol",
			metadata: MetadataConfig{
				"device": MetadataResourceConfig{
					Fields: map[string]MetadataField{
						"name": {
							Symbol: SymbolConfig{
								OID:          "1.2.3",
								Name:         "someSymbol",
								ExtractValue: "(\\w[)",
							},
						},
					},
				},
			},
			expectedErrors: []string{
				"cannot compile `extract_value`",
			},
		},
		{
			name: "invalid regex pattern for multiple symbols",
			metadata: MetadataConfig{
				"device": MetadataResourceConfig{
					Fields: map[string]MetadataField{
						"name": {
							Symbols: []SymbolConfig{
								{
									OID:          "1.2.3",
									Name:         "someSymbol",
									ExtractValue: "(\\w[)",
								},
							},
						},
					},
				},
			},
			expectedErrors: []string{
				"cannot compile `extract_value`",
			},
		},
		{
			name: "field regex pattern is compiled",
			metadata: MetadataConfig{
				"device": MetadataResourceConfig{
					Fields: map[string]MetadataField{
						"name": {
							Symbol: SymbolConfig{
								OID:          "1.2.3",
								Name:         "someSymbol",
								ExtractValue: "(\\w)",
							},
						},
					},
				},
			},
			expectedErrors: []string{},
			expectedMetadata: MetadataConfig{
				"device": MetadataResourceConfig{
					Fields: map[string]MetadataField{
						"name": {
							Symbol: SymbolConfig{
								OID:                  "1.2.3",
								Name:                 "someSymbol",
								ExtractValue:         "(\\w)",
								ExtractValueCompiled: regexp.MustCompile(`(\w)`),
							},
						},
					},
				},
			},
		},
		{
			name: "invalid resource",
			metadata: MetadataConfig{
				"invalid-res": MetadataResourceConfig{
					Fields: map[string]MetadataField{
						"name": {
							Value: "hey",
						},
					},
				},
			},
			expectedErrors: []string{
				"invalid resource: invalid-res",
			},
		},
		{
			name: "invalid field",
			metadata: MetadataConfig{
				"device": MetadataResourceConfig{
					Fields: map[string]MetadataField{
						"invalid-field": {
							Value: "hey",
						},
					},
				},
			},
			expectedErrors: []string{
				"invalid resource (device) field: invalid-field",
			},
		},
		{
			name: "invalid idtags",
			metadata: MetadataConfig{
				"interface": MetadataResourceConfig{
					Fields: map[string]MetadataField{
						"invalid-field": {
							Value: "hey",
						},
					},
					IDTags: MetricTagConfigList{
						MetricTagConfig{
							Symbol: SymbolConfigCompat{
								OID:  "1.2.3",
								Name: "abc",
							},
							Match: "([a-z)",
							Tags: map[string]string{
								"foo": "bar",
							},
						},
					},
				},
			},
			expectedErrors: []string{
				"invalid resource (interface) field: invalid-field",
				"cannot compile `match` (`([a-z)`)",
			},
		},
		{
			name: "device resource does not support id_tags",
			metadata: MetadataConfig{
				"device": MetadataResourceConfig{
					Fields: map[string]MetadataField{
						"name": {
							Value: "hey",
						},
					},
					IDTags: MetricTagConfigList{
						MetricTagConfig{
							Symbol: SymbolConfigCompat{
								OID:  "1.2.3",
								Name: "abc",
							},
							Tag: "abc",
						},
					},
				},
			},
			expectedErrors: []string{
				"device resource does not support custom id_tags",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errors := ValidateEnrichMetadata(tt.metadata)
			assert.Equal(t, len(tt.expectedErrors), len(errors), fmt.Sprintf("ERRORS: %v", errors))
			for i := range errors {
				assert.Contains(t, errors[i], tt.expectedErrors[i])
			}
			if tt.expectedMetadata != nil {
				assert.Equal(t, tt.expectedMetadata, tt.metadata)
			}
		})
	}
}

func TestValidateEnrichMetrics_MultiOIDCandidates(t *testing.T) {
	tests := []struct {
		name           string
		metrics        []MetricsConfig
		expectedErrors []string
		check          func(t *testing.T, metrics []MetricsConfig)
	}{
		{
			name: "valid scalar rollover_safe with optional candidate name and regex enrichment",
			metrics: []MetricsConfig{
				{
					Symbol: SymbolConfig{
						Name:              "sysUpTimeInstance",
						MetricType:        ProfileMetricTypeGauge,
						SelectionStrategy: MetricSelectionStrategyRolloverSafe,
						Candidates: []SymbolConfig{
							{OID: "1.3.6.1.2.1.1.3.0", ExtractValue: "(\\d+)"},
							{OID: "1.3.6.1.6.3.10.2.1.3.0", Name: "snmpEngineTime", ScaleFactor: 100, MatchPattern: "(\\d+)", MatchValue: "$1"},
						},
					},
				},
			},
			check: func(t *testing.T, metrics []MetricsConfig) {
				assert.NotNil(t, metrics[0].Symbol.Candidates[0].ExtractValueCompiled)
				assert.NotNil(t, metrics[0].Symbol.Candidates[1].MatchPatternCompiled)
			},
		},
		{
			name: "valid column candidates with first_available and constant_value_one fallback",
			metrics: []MetricsConfig{
				{
					Table: SymbolConfig{OID: "1.3.6.1.2.1.2.2", Name: "ifTable"},
					Symbols: []SymbolConfig{
						{
							Name: "ifInOctets",
							Candidates: []SymbolConfig{
								{OID: "1.3.6.1.2.1.31.1.1.1.6"},
								{OID: "1.3.6.1.2.1.2.2.1.10"},
								{ConstantValueOne: true},
							},
						},
					},
					MetricTags: MetricTagConfigList{
						{Tag: "interface", Index: 1},
					},
				},
			},
		},
		{
			name: "valid scalar flag_stream with first_available",
			metrics: []MetricsConfig{
				{
					Options: MetricsConfigOption{Placement: 1, MetricSuffix: "flag"},
					Symbol: SymbolConfig{
						Name:       "statusFlags",
						MetricType: ProfileMetricTypeFlagStream,
						Candidates: []SymbolConfig{
							{OID: "1.2.3.1.0"},
							{OID: "1.2.3.2.0"},
						},
					},
				},
			},
		},
		{
			name: "rejects OID alongside candidates and parent transform fields",
			metrics: []MetricsConfig{
				{
					Symbol: SymbolConfig{
						OID:              "1.2.3.0",
						Name:             "badMetric",
						ExtractValue:     "(\\d+)",
						MatchPattern:     "(\\d+)",
						ScaleFactor:      10,
						Format:           "mac_address",
						ConstantValueOne: true,
						Candidates: []SymbolConfig{
							{OID: "1.2.3.1.0"},
						},
					},
				},
			},
			expectedErrors: []string{
				"cannot specify both `OID` and `candidates`",
				"cannot specify `extract_value` alongside `candidates`",
				"cannot specify `match_pattern` or `match_value` alongside `candidates`",
				"cannot specify `scale_factor` alongside `candidates`",
				"cannot specify `format` alongside `candidates`",
				"cannot specify `constant_value_one` alongside `candidates`",
			},
		},
		{
			name: "rejects selection_strategy without candidates",
			metrics: []MetricsConfig{
				{
					Symbol: SymbolConfig{
						OID:               "1.2.3.0",
						Name:              "singleOID",
						SelectionStrategy: MetricSelectionStrategyMax,
					},
				},
			},
			expectedErrors: []string{
				"`selection_strategy` cannot be set without `candidates`",
			},
		},
		{
			name: "rejects unknown selection_strategy",
			metrics: []MetricsConfig{
				{
					Symbol: SymbolConfig{
						Name:              "badStrategy",
						SelectionStrategy: MetricSelectionStrategy("unknown"),
						Candidates: []SymbolConfig{
							{OID: "1.2.3.1.0"},
						},
					},
				},
			},
			expectedErrors: []string{
				"invalid `selection_strategy`",
			},
		},
		{
			name: "rejects nested candidates and selection_strategy on candidate",
			metrics: []MetricsConfig{
				{
					Symbol: SymbolConfig{
						Name: "nested",
						Candidates: []SymbolConfig{
							{
								OID:               "1.2.3.1.0",
								SelectionStrategy: MetricSelectionStrategyMax,
								Candidates:        []SymbolConfig{{OID: "1.2.3.2.0"}},
							},
						},
					},
				},
			},
			expectedErrors: []string{
				"`candidates` cannot be nested inside another candidate",
				"`selection_strategy` cannot be set on a candidate symbol",
			},
		},
		{
			name: "rejects rollover_safe with fewer than 2 candidates, negative scale_factor, constant_value_one, and flag_stream",
			metrics: []MetricsConfig{
				{
					MetricType: ProfileMetricTypeFlagStream,
					Symbol: SymbolConfig{
						Name:              "badRollover",
						SelectionStrategy: MetricSelectionStrategyRolloverSafe,
						Candidates: []SymbolConfig{
							{OID: "1.2.3.1.0", ScaleFactor: -1, MetricType: ProfileMetricTypeFlagStream},
						},
					},
				},
				{
					Table: SymbolConfig{OID: "1.2.3", Name: "t"},
					Symbols: []SymbolConfig{
						{
							Name:              "badColRollover",
							SelectionStrategy: MetricSelectionStrategyRolloverSafe,
							Candidates: []SymbolConfig{
								{OID: "1.2.3.1"},
								{ConstantValueOne: true},
							},
						},
					},
					MetricTags: MetricTagConfigList{{Tag: "idx", Index: 1}},
				},
			},
			expectedErrors: []string{
				"requires at least 2 candidates",
				"`metric_type: flag_stream` is not compatible with `selection_strategy: rollover_safe`",
				"`metric_type: flag_stream` on candidate 0 is not compatible with `selection_strategy: rollover_safe`",
				"negative `scale_factor` on candidate 0 is not compatible with `selection_strategy: rollover_safe`",
				"`constant_value_one` on candidate 1 is not compatible with `selection_strategy: rollover_safe`",
			},
		},
		{
			name: "rejects flag_stream with max strategy and constant_value_one on scalar candidate",
			metrics: []MetricsConfig{
				{
					Symbol: SymbolConfig{
						Name:              "badMax",
						MetricType:        ProfileMetricTypeFlagStream,
						SelectionStrategy: MetricSelectionStrategyMax,
						Candidates: []SymbolConfig{
							{OID: "1.2.3.1.0", ConstantValueOne: true},
							{OID: "1.2.3.2.0"},
						},
					},
				},
			},
			expectedErrors: []string{
				"`metric_type: flag_stream` is not compatible with `selection_strategy: max`",
				"`constant_value_one` cannot be used outside of tables",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := ValidateEnrichMetrics(tt.metrics)
			assert.Equal(t, len(tt.expectedErrors), len(errs), "ERRORS: %v", errs)
			for i := range tt.expectedErrors {
				if i < len(errs) {
					assert.Contains(t, errs[i], tt.expectedErrors[i])
				}
			}
			if tt.check != nil {
				tt.check(t, tt.metrics)
			}
		})
	}
}

func TestValidateEnrichMetadataAndTags_RejectsCandidates(t *testing.T) {
	metadata := MetadataConfig{
		"device": MetadataResourceConfig{
			Fields: map[string]MetadataField{
				"name": {
					Symbol: SymbolConfig{
						Name:       "sysName",
						Candidates: []SymbolConfig{{OID: "1.3.6.1.2.1.1.5.0"}},
					},
				},
			},
		},
	}
	metaErrs := ValidateEnrichMetadata(metadata)
	assert.NotEmpty(t, metaErrs)
	assert.Contains(t, metaErrs[0], "can only be used on scalar and table column metric symbols")

	tagErrs := ValidateEnrichMetricTags([]MetricTagConfig{
		{
			Tag: "sys_name",
			Symbol: SymbolConfigCompat{
				Name:       "sysName",
				Candidates: []SymbolConfig{{OID: "1.3.6.1.2.1.1.5.0"}},
			},
		},
	})
	assert.NotEmpty(t, tagErrs)
	assert.Contains(t, tagErrs[0], "can only be used on scalar and table column metric symbols")
}

// TODO: Add test for ValidateEnrichMetricTags
