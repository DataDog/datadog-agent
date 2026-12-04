// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !otlp

package ottl

import (
	"testing"

	"github.com/stretchr/testify/require"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

// These tests cover compile_noottl.go, the stub used by builds that do not link
// the OTTL runtime (the IoT and Heroku Agents). It must keep regex rules working
// and reject every OTTL rule at setup, so one is never silently skipped.

const notSupportedMessage = "not supported by this Agent build"

func newOTTLRule(ruleType string) *config.ProcessingRule {
	rule := &config.ProcessingRule{Type: ruleType, Name: "ottl_rule", OTTL: `attributes["level"] == "debug"`}
	if ruleType == config.MaskSequences {
		rule.OTTL = `set(attributes["password"], "***")`
	}
	return rule
}

func newRegexRules() []*config.ProcessingRule {
	return []*config.ProcessingRule{
		{Type: config.ExcludeAtMatch, Name: "drop_debug", Pattern: "DEBUG"},
		{Type: config.MaskSequences, Name: "mask_token", Pattern: `token=\w+`, ReplacePlaceholder: "token=[redacted]"},
	}
}

func regexRuleSettings() []map[string]any {
	return []map[string]any{
		{"type": config.ExcludeAtMatch, "name": "drop_debug", "pattern": "DEBUG"},
		{"type": config.MaskSequences, "name": "mask_token", "pattern": `token=\w+`, "replace_placeholder": "token=[redacted]"},
	}
}

func TestCompileProcessingRulesRejectsOTTL(t *testing.T) {
	for _, ruleType := range []string{config.ExcludeAtMatch, config.IncludeAtMatch, config.MaskSequences} {
		t.Run(ruleType, func(t *testing.T) {
			rule := newOTTLRule(ruleType)
			err := CompileProcessingRules([]*config.ProcessingRule{rule})
			require.ErrorContains(t, err, `"ottl_rule"`)
			require.ErrorContains(t, err, notSupportedMessage)
			require.Nil(t, rule.OTTLProgram, "a rejected rule must not carry a program")
		})
	}

	t.Run("mixed with regex rules", func(t *testing.T) {
		rules := append(newRegexRules(), newOTTLRule(config.ExcludeAtMatch))
		err := CompileProcessingRules(rules)
		require.ErrorContains(t, err, `"ottl_rule"`)
		require.ErrorContains(t, err, notSupportedMessage)
		require.NotContains(t, err.Error(), "drop_debug", "the error names the OTTL rule, not the regex rules")
	})
}

func TestCompileProcessingRulesAcceptsRegexRules(t *testing.T) {
	rules := newRegexRules()
	require.NoError(t, CompileProcessingRules(rules))
	for _, rule := range rules {
		require.NotNil(t, rule.Regex, "regex rule %q must still compile", rule.Name)
		require.Nil(t, rule.OTTLProgram)
	}
}

func TestGlobalProcessingRulesRejectsOTTL(t *testing.T) {
	t.Run("OTTL rule", func(t *testing.T) {
		cfg := coreconfig.NewMock(t)
		cfg.SetInTest("logs_config.processing_rules", append(regexRuleSettings(), map[string]any{
			"type": config.ExcludeAtMatch, "name": "ottl_rule", "ottl": `attributes["level"] == "debug"`,
		}))
		rules, err := GlobalProcessingRules(cfg)
		require.ErrorContains(t, err, `"ottl_rule"`)
		require.ErrorContains(t, err, notSupportedMessage)
		require.Nil(t, rules)
	})

	t.Run("regex rules only", func(t *testing.T) {
		cfg := coreconfig.NewMock(t)
		cfg.SetInTest("logs_config.processing_rules", regexRuleSettings())
		rules, err := GlobalProcessingRules(cfg)
		require.NoError(t, err)
		require.Len(t, rules, 2)
		for _, rule := range rules {
			require.NotNil(t, rule.Regex)
		}
	})
}

func TestValidateLogsConfigRejectsOTTL(t *testing.T) {
	source := func(rules ...*config.ProcessingRule) *config.LogsConfig {
		return &config.LogsConfig{Type: config.FileType, Path: "app.log", ProcessingRules: rules}
	}
	err := ValidateLogsConfig(source(append(newRegexRules(), newOTTLRule(config.MaskSequences))...))
	require.ErrorContains(t, err, `"ottl_rule"`)
	require.ErrorContains(t, err, notSupportedMessage)

	require.NoError(t, ValidateLogsConfig(source(newRegexRules()...)))
}

func TestPrepareSourceRejectsOTTL(t *testing.T) {
	newSource := func(rules ...*config.ProcessingRule) *sources.LogSource {
		return sources.NewLogSource("app", &config.LogsConfig{Type: config.FileType, Path: "app.log", ProcessingRules: rules})
	}
	err := PrepareSource(newSource(newOTTLRule(config.IncludeAtMatch)))
	require.ErrorContains(t, err, `"ottl_rule"`)
	require.ErrorContains(t, err, notSupportedMessage)

	require.NoError(t, PrepareSource(newSource(newRegexRules()...)))
	require.NoError(t, PrepareSource(newSource()))
}
