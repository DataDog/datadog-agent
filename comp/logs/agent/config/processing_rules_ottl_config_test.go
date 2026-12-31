// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOTTLStructuralValidation(t *testing.T) {
	for _, kind := range []string{IncludeAtMatch, ExcludeAtMatch, MaskSequences} {
		t.Run(kind, func(t *testing.T) {
			rules := []*ProcessingRule{{Type: kind, Name: "test", OTTL: "invalid OTTL syntax"}}
			// Shared configuration checks structure without linking an OTTL parser.
			require.NoError(t, ValidateProcessingRules(rules))
			require.NoError(t, CompileProcessingRules(rules))
			require.Nil(t, rules[0].OTTLProgram)
			require.Nil(t, rules[0].Regex, "an ottl rule must not compile its expression as a regex")
			rules[0].OTTL = ""
			require.ErrorContains(t, ValidateProcessingRules(rules), "no pattern provided")
		})
	}
}

func TestOTTLFieldValidation(t *testing.T) {
	tests := []struct {
		name string
		rule ProcessingRule
		err  string
	}{
		{"pattern and ottl", ProcessingRule{Type: IncludeAtMatch, Name: "both", Pattern: "prod", OTTL: `attributes["env"] == "prod"`}, "sets both pattern and ottl"},
		{"placeholder with ottl", ProcessingRule{Type: MaskSequences, Name: "mask", ReplacePlaceholder: "***", OTTL: `set(attributes["password"], "***")`}, "replace_placeholder cannot be used with ottl"},
		{"multi_line", ProcessingRule{Type: MultiLine, Name: "ml", OTTL: `IsMatch(body, "^\\d")`}, "ottl is not supported for processing rule type multi_line"},
		{"exclude_truncated", ProcessingRule{Type: ExcludeTruncated, Name: "trunc", OTTL: `true`}, "ottl is not supported for processing rule type exclude_truncated"},
		{"missing type", ProcessingRule{Name: "untyped", OTTL: `true`}, "type must be set"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.ErrorContains(t, ValidateProcessingRules([]*ProcessingRule{&test.rule}), test.err)
		})
	}
}

func TestOTTLOnErrorValidation(t *testing.T) {
	const mask = `set(attributes["password"], "***")`
	for _, onError := range []string{"", OTTLOnErrorDrop, OTTLMaskOnErrorContinue} {
		t.Run("mask on_error="+onError, func(t *testing.T) {
			rules := []*ProcessingRule{{Type: MaskSequences, Name: "mask", OTTL: mask, OnError: onError}}
			require.NoError(t, ValidateProcessingRules(rules))
		})
	}

	t.Run("unknown mode", func(t *testing.T) {
		rules := []*ProcessingRule{{Type: MaskSequences, Name: "mask", OTTL: mask, OnError: "ignore"}}
		require.ErrorContains(t, ValidateProcessingRules(rules), "on_error must be drop or continue")
	})

	for _, onError := range []string{"", OTTLOnErrorDrop} {
		t.Run("include on_error="+onError, func(t *testing.T) {
			rules := []*ProcessingRule{{Type: IncludeAtMatch, Name: "include", OTTL: "true", OnError: onError}}
			require.NoError(t, ValidateProcessingRules(rules))
		})
	}

	for _, onError := range []string{OTTLMaskOnErrorContinue, "ignore"} {
		t.Run("unsupported include on_error="+onError, func(t *testing.T) {
			rules := []*ProcessingRule{{Type: IncludeAtMatch, Name: "include", OTTL: "true", OnError: onError}}
			require.ErrorContains(t, ValidateProcessingRules(rules), "on_error must be drop for OTTL include_at_match")
		})
	}

	for _, ruleType := range []string{MaskSequences, IncludeAtMatch} {
		t.Run("regex "+ruleType, func(t *testing.T) {
			rules := []*ProcessingRule{{Type: ruleType, Name: "rule", Pattern: "secret", OnError: OTTLOnErrorDrop}}
			require.ErrorContains(t, ValidateProcessingRules(rules), "on_error is only supported for OTTL include_at_match and mask_sequences")
		})
	}

	for _, ruleType := range []string{ExcludeAtMatch, MultiLine, ExcludeTruncated, RemapSource} {
		t.Run(ruleType, func(t *testing.T) {
			rules := []*ProcessingRule{{Type: ruleType, Name: "rule", OTTL: "true", OnError: OTTLOnErrorDrop}}
			require.ErrorContains(t, ValidateProcessingRules(rules), "on_error is only supported for OTTL include_at_match and mask_sequences")
		})
	}
}

func TestOTTLFieldParsing(t *testing.T) {
	yamlConfig := []byte(`logs:
  - type: file
    path: app.log
    log_processing_rules:
      - type: include_at_match
        name: keep_prod
        ottl: 'attributes["env"] == "prod"'
        on_error: drop
      - type: exclude_at_match
        name: drop_debug
        pattern: 'level=debug'
      - type: mask_sequences
        name: redact
        ottl: 'set(attributes["password"], "***")'
        on_error: continue
`)
	configs, err := ParseYAML(yamlConfig)
	require.NoError(t, err)
	require.Len(t, configs[0].ProcessingRules, 3)
	require.Equal(t, `attributes["env"] == "prod"`, configs[0].ProcessingRules[0].OTTL)
	require.Empty(t, configs[0].ProcessingRules[0].Pattern)
	require.Equal(t, OTTLOnErrorDrop, configs[0].ProcessingRules[0].OnError)
	require.Equal(t, "level=debug", configs[0].ProcessingRules[1].Pattern)
	require.Empty(t, configs[0].ProcessingRules[1].OTTL)
	require.Equal(t, OTTLMaskOnErrorContinue, configs[0].ProcessingRules[2].OnError)

	jsonConfig := []byte(`[{"type":"file","path":"app.log","log_processing_rules":[
		{"type":"mask_sequences","name":"redact","ottl":"set(attributes[\"password\"], \"***\")","on_error":"drop"},
		{"type":"include_at_match","name":"keep_prod","ottl":"attributes[\"env\"] == \"prod\"","on_error":"drop"}
	]}]`)
	configs, err = ParseJSON(jsonConfig)
	require.NoError(t, err)
	require.Equal(t, MaskSequences, configs[0].ProcessingRules[0].Type)
	require.Equal(t, `set(attributes["password"], "***")`, configs[0].ProcessingRules[0].OTTL)
	require.Equal(t, OTTLOnErrorDrop, configs[0].ProcessingRules[0].OnError)
	require.Equal(t, IncludeAtMatch, configs[0].ProcessingRules[1].Type)
	require.Equal(t, OTTLOnErrorDrop, configs[0].ProcessingRules[1].OnError)
}
