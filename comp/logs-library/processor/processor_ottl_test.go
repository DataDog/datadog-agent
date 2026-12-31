// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build otlp

package processor

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/logs-library/processor/ottl"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

func TestOTTLProcessingRules(t *testing.T) {
	for _, ruleType := range []string{config.ExcludeAtMatch, config.IncludeAtMatch} {
		for _, content := range []string{`{"level":"debug"}`, `{"level":"info"}`, `not JSON`, `{"level":"debug"} trailing`, `{"level":"\ud800"}`, `{"level":1e309}`} {
			t.Run(ruleType+"/"+content, func(t *testing.T) {
				rules := []*config.ProcessingRule{{Type: ruleType, Name: "filter", OTTL: `attributes["level"] == "debug"`}}
				require.NoError(t, ottl.CompileProcessingRules(rules))
				source := sources.NewLogSource("test", &config.LogsConfig{ProcessingRules: rules})
				for _, newMsg := range []bool{false, true} {
					msg := newMessage([]byte(content), source, "")
					if newMsg {
						msg = newStructuredMessage([]byte(content), source, "")
					}
					p := &Processor{}
					keep := true
					if content == `{"level":"debug"}` || content == `{"level":"info"}` {
						matched := content == `{"level":"debug"}`
						keep = matched == (ruleType == config.IncludeAtMatch)
					}
					require.Equal(t, keep, p.applyRedactingRules(msg))
					if keep {
						require.Equal(t, content, string(msg.GetContent()))
					}
				}
			})
		}
	}
}

func TestOTTLProcessingRuleOrder(t *testing.T) {
	// Stage A: the source's regex mask runs before the global OTTL filter, so the filter sees "redacted".
	global := []*config.ProcessingRule{{Type: config.IncludeAtMatch, Name: "before", OTTL: `attributes["message"] == "redacted"`}}
	local := []*config.ProcessingRule{
		{Type: config.MaskSequences, Name: "mask", Pattern: "secret", ReplacePlaceholder: "redacted"},
		{Type: config.ExcludeAtMatch, Name: "after", OTTL: `attributes["message"] == "redacted"`},
	}
	require.NoError(t, ottl.CompileProcessingRules(global))
	require.NoError(t, ottl.CompileProcessingRules(local))
	source := sources.NewLogSource("test", &config.LogsConfig{ProcessingRules: local})
	p := &Processor{processingRules: global}
	msg := newMessage([]byte(`{"message":"secret"}`), source, "")
	require.False(t, p.applyRedactingRules(msg), "the last rule must see the masked content")
	for _, rule := range []*config.ProcessingRule{global[0], local[0], local[1]} {
		require.EqualValues(t, 1, source.ProcessingInfo.GetCount(rule.Type+":"+rule.Name))
	}
}

func TestOTTLProcessingMaskInvalidatesBody(t *testing.T) {
	rules := []*config.ProcessingRule{
		// Listed first, but OTTL rules run after the regex mask (stage A), so they see the masked body.
		{Type: config.IncludeAtMatch, Name: "before", OTTL: `HasPrefix(body, "redacted")`},
		{Type: config.MaskSequences, Name: "mask", Pattern: "secret", ReplacePlaceholder: "redacted"},
		{Type: config.IncludeAtMatch, Name: "after", OTTL: `HasPrefix(body, "redacted")`},
	}
	require.NoError(t, ottl.CompileProcessingRules(rules))
	source := sources.NewLogSource("test", &config.LogsConfig{})
	p := &Processor{processingRules: rules}
	msg := newMessage([]byte("secret message"), source, "")
	require.True(t, p.applyRedactingRules(msg))
	require.Equal(t, "redacted message", string(msg.GetContent()))
}

// BenchmarkOTTLProcessor measures the actual global-plus-source rule dispatch,
// including context pooling and error handling, without encoding/network costs.
func BenchmarkOTTLProcessor(b *testing.B) {
	for _, language := range []string{"regex", "ottl"} {
		for _, count := range []int{1, 5, 20} {
			b.Run(fmt.Sprintf("%s/%s/rules=%d", config.ExcludeAtMatch, language, count), func(b *testing.B) {
				rules := make([]*config.ProcessingRule, count)
				for i := range rules {
					rules[i] = &config.ProcessingRule{Type: config.ExcludeAtMatch, Name: "filter", Pattern: `"level"\s*:\s*"debug"`}
					if language == "ottl" {
						rules[i] = &config.ProcessingRule{Type: config.ExcludeAtMatch, Name: "filter", OTTL: `attributes["level"] == "debug"`}
					}
				}
				if err := ottl.CompileProcessingRules(rules); err != nil {
					b.Fatal(err)
				}
				p := &Processor{processingRules: rules[:1]}
				source := sources.NewLogSource("test", &config.LogsConfig{ProcessingRules: rules[1:]})
				msg := newMessage([]byte(`{"level":"info","message":"request completed","http":{"status":200}}`), source, "")
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					if !p.applyRedactingRules(msg) {
						b.Fatal("unexpectedly dropped message")
					}
				}
			})
		}
	}
}

// BenchmarkOTTLProcessorFailure measures a plain-text log that reaches a global
// JSON-field mask: the mask cannot run, the log is dropped, and the failure is
// recorded for the status and rate-limited for the Agent log.
func BenchmarkOTTLProcessorFailure(b *testing.B) {
	rules := []*config.ProcessingRule{{Type: config.MaskSequences, Name: "mask", OTTL: `set(attributes["secret"], "***")`}}
	if err := ottl.CompileProcessingRules(rules); err != nil {
		b.Fatal(err)
	}
	p := &Processor{processingRules: rules}
	source := sources.NewLogSource("bench", &config.LogsConfig{})
	msg := newMessage([]byte("failed login for bob from 10.0.0.1: invalid password"), source, "")
	b.ReportAllocs()
	for b.Loop() {
		if p.applyRedactingRules(msg) {
			b.Fatal("unexpectedly kept message")
		}
	}
}

// The synchronous processor now shares rule evaluation with the asynchronous
// processor. Exercise filtering, masking invalidation, and final encoding there.
func TestSyncProcessorOTTLProcessingRules(t *testing.T) {
	global := []*config.ProcessingRule{{Type: config.IncludeAtMatch, Name: "production", OTTL: `attributes["env"] == "prod"`}}
	local := []*config.ProcessingRule{
		{Type: config.MaskSequences, Name: "mask", Pattern: "secret", ReplacePlaceholder: "redacted"},
		{Type: config.IncludeAtMatch, Name: "after_mask", OTTL: `attributes["message"] != "secret"`},
		{Type: config.ExcludeAtMatch, Name: "debug", OTTL: `attributes["level"] == "debug"`},
	}
	require.NoError(t, ottl.CompileProcessingRules(global))
	require.NoError(t, ottl.CompileProcessingRules(local))
	source := sources.NewLogSource("test", &config.LogsConfig{ProcessingRules: local})
	processor := NewSyncProcessor(global, JSONEncoder, nil)

	for _, test := range []struct {
		name, input, output string
		keep                bool
	}{
		{"masked and encoded", `{"env":"prod","message":"secret","level":"info"}`, `{"env":"prod","message":"redacted","level":"info"}`, true},
		{"global exclusion", `{"env":"dev","message":"secret","level":"info"}`, "", false},
		{"source exclusion", `{"env":"prod","message":"secret","level":"debug"}`, "", false},
		{"errors continue through masking", "secret non-JSON", "redacted non-JSON", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			msg := newMessage([]byte(test.input), source, "")
			keep, err := processor.Process(msg)
			require.NoError(t, err)
			require.Equal(t, test.keep, keep)
			if keep {
				var encoded encodedLog
				require.NoError(t, json.Unmarshal(msg.GetContent(), &encoded))
				require.Equal(t, test.output, encoded.Message)
			}
		})
	}
}

func TestOTTLMaskProcessingRuleOrder(t *testing.T) {
	global := []*config.ProcessingRule{
		{Type: config.MaskSequences, Name: "global_mask", OTTL: `set(attributes["credentials"]["password"], "***")`},
		{Type: config.IncludeAtMatch, Name: "read_mask", OTTL: `attributes["credentials"]["password"] == "***"`},
	}
	local := []*config.ProcessingRule{
		// Stage A: both regex rules run first, on the original bytes; legacy_filter still sees "token".
		{Type: config.MaskSequences, Name: "legacy_mask", Pattern: `secret`, ReplacePlaceholder: "redacted"},
		{Type: config.MaskSequences, Name: "source_mask", OTTL: `replace_pattern(attributes["message"], "token", "safe")`},
		{Type: config.IncludeAtMatch, Name: "legacy_filter", Pattern: `"message":"token"`},
		{Type: config.IncludeAtMatch, Name: "read_both", OTTL: `attributes["credentials"]["password"] == "***" and attributes["message"] == "safe"`},
	}
	require.NoError(t, ottl.CompileProcessingRules(global))
	require.NoError(t, ottl.CompileProcessingRules(local))
	input := `{"credentials":{"password":"secret"},"message":"token"}`
	output := `{"credentials":{"password":"***"},"message":"safe"}`

	for _, mode := range []string{"unstructured", "structured", "synchronous"} {
		t.Run(mode, func(t *testing.T) {
			source := sources.NewLogSource("test", &config.LogsConfig{ProcessingRules: local})
			msg := newMessage([]byte(input), source, "")
			if mode == "structured" {
				msg = newStructuredMessage([]byte(input), source, "")
			}
			if mode == "synchronous" {
				keep, err := NewSyncProcessor(global, JSONEncoder, nil).Process(msg)
				require.NoError(t, err)
				require.True(t, keep)
				var encoded encodedLog
				require.NoError(t, json.Unmarshal(msg.GetContent(), &encoded))
				require.Equal(t, output, encoded.Message)
			} else {
				require.True(t, (&Processor{processingRules: global}).applyRedactingRules(msg))
				require.Equal(t, output, string(msg.GetContent()))
			}
			for _, rule := range append(append([]*config.ProcessingRule{}, global...), local...) {
				require.EqualValues(t, 1, source.ProcessingInfo.GetCount(rule.Type+":"+rule.Name))
			}
		})
	}
}

func TestOTTLMaskThenSourceRegexMaskStillMatches(t *testing.T) {
	// Before stage A, the global OTTL edit re-serialized the JSON (compact) and the source regex,
	// written for the original spacing, silently stopped matching and leaked the password.
	global := []*config.ProcessingRule{{Type: config.MaskSequences, Name: "user", OTTL: `set(attributes["user"], "***")`}}
	local := []*config.ProcessingRule{{Type: config.MaskSequences, Name: "password", Pattern: `"password" : "[^"]*"`, ReplacePlaceholder: `"password" : "[MASKED]"`}}
	require.NoError(t, ottl.CompileProcessingRules(global))
	require.NoError(t, ottl.CompileProcessingRules(local))
	source := sources.NewLogSource("test", &config.LogsConfig{ProcessingRules: local})
	msg := newMessage([]byte(`{ "user" : "bob", "password" : "hunter2" }`), source, "")
	require.True(t, (&Processor{processingRules: global}).applyRedactingRules(msg))
	require.Equal(t, `{"user":"***","password":"[MASKED]"}`, string(msg.GetContent()))
	for _, rule := range []*config.ProcessingRule{global[0], local[0]} {
		require.EqualValues(t, 1, source.ProcessingInfo.GetCount(rule.Type+":"+rule.Name))
	}
}

func TestSourceRegexMaskRunsBeforeGlobalOTTLFilter(t *testing.T) {
	global := []*config.ProcessingRule{
		{Type: config.ExcludeAtMatch, Name: "drop_secret", OTTL: `attributes["token"] == "secret"`},
		{Type: config.IncludeAtMatch, Name: "keep_redacted", OTTL: `attributes["token"] == "redacted"`},
	}
	local := []*config.ProcessingRule{{Type: config.MaskSequences, Name: "mask", Pattern: "secret", ReplacePlaceholder: "redacted"}}
	require.NoError(t, ottl.CompileProcessingRules(global))
	require.NoError(t, ottl.CompileProcessingRules(local))
	source := sources.NewLogSource("test", &config.LogsConfig{ProcessingRules: local})
	msg := newMessage([]byte(`{"token":"secret"}`), source, "")
	require.True(t, (&Processor{processingRules: global}).applyRedactingRules(msg), "global OTTL rules must see the source mask's output")
	require.Equal(t, `{"token":"redacted"}`, string(msg.GetContent()))
	require.EqualValues(t, 0, source.ProcessingInfo.GetCount(global[0].Type+":"+global[0].Name))
	require.EqualValues(t, 1, source.ProcessingInfo.GetCount(global[1].Type+":"+global[1].Name))
}

func TestOTTLIncludeAtMatchOnError(t *testing.T) {
	const production = `attributes["env"] == "prod"`
	for _, policy := range []struct{ name, onError, outcome string }{
		{"default", "", "skipped"},
		{"strict", "drop", "dropped"},
	} {
		for _, test := range []struct {
			name, condition, input, reason string
			matches                        bool
		}{
			{"valid match", production, `{"env":"prod"}`, "", true},
			{"valid nonmatch", production, `{"env":"dev"}`, "", false},
			{"plain text matches body condition", `HasPrefix(body, "prod ")`, "prod message", "", true},
			{"plain text fails attribute condition", production, "prod message", "not JSON", false},
			{"malformed JSON", production, `{"env":"prod"`, "not JSON", false},
			{"array index out of range", `attributes["items"][1] == "prod"`, `{"items":[]}`, "evaluation error", false},
		} {
			for _, mode := range []string{"asynchronous", "synchronous"} {
				t.Run(policy.name+"/"+test.name+"/"+mode, func(t *testing.T) {
					rules := []*config.ProcessingRule{{
						Type:    config.IncludeAtMatch,
						Name:    "allow",
						OTTL:    test.condition,
						OnError: policy.onError,
					}}
					require.NoError(t, ottl.CompileProcessingRules(rules))
					source := sources.NewLogSource("test", &config.LogsConfig{ProcessingRules: rules})
					msg := newMessage([]byte(test.input), source, "")
					wantKeep := test.matches || (test.reason != "" && policy.onError == "")
					if mode == "synchronous" {
						keep, err := NewSyncProcessor(nil, JSONEncoder, nil).Process(msg)
						require.NoError(t, err)
						require.Equal(t, wantKeep, keep)
						if keep {
							var encoded encodedLog
							require.NoError(t, json.Unmarshal(msg.GetContent(), &encoded))
							require.Equal(t, test.input, encoded.Message)
						}
					} else {
						require.Equal(t, wantKeep, (&Processor{}).applyRedactingRules(msg))
						if wantKeep {
							require.Equal(t, test.input, string(msg.GetContent()))
						}
					}

					processingInfo := source.ProcessingInfo
					if test.matches {
						require.EqualValues(t, 1, processingInfo.GetCount("include_at_match:allow"))
					} else {
						require.Zero(t, processingInfo.GetCount("include_at_match:allow"))
					}
					if test.reason != "" {
						require.Equal(t, []string{
							fmt.Sprintf("Rule [include_at_match:allow] could not run on 1 log(s): %s (%s)", test.reason, policy.outcome),
						}, processingInfo.Info())
					}
				})
			}
		}
	}
}

func TestOTTLGlobalIncludeOnErrorAfterSourceRegexMask(t *testing.T) {
	for _, test := range []struct {
		name, onError, outcome string
		keep                   bool
	}{
		{"default", "", "skipped", true},
		{"strict", "drop", "dropped", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			global := []*config.ProcessingRule{{
				Type:    config.IncludeAtMatch,
				Name:    "allow_prod",
				OTTL:    `attributes["env"] == "prod"`,
				OnError: test.onError,
			}}
			local := []*config.ProcessingRule{
				{Type: config.MaskSequences, Name: "redact", Pattern: `"token":"[^"]+"`, ReplacePlaceholder: "token=[MASKED]"},
				{Type: config.IncludeAtMatch, Name: "after", OTTL: `HasPrefix(body, "{")`},
			}
			require.NoError(t, ottl.CompileProcessingRules(global))
			require.NoError(t, ottl.CompileProcessingRules(local))
			source := sources.NewLogSource("test", &config.LogsConfig{ProcessingRules: local})
			msg := newMessage([]byte(`{"env":"dev","token":"example"}`), source, "")

			require.Equal(t, test.keep, (&Processor{processingRules: global}).applyRedactingRules(msg))
			if test.keep {
				require.Equal(t, `{"env":"dev",token=[MASKED]}`, string(msg.GetContent()))
				require.EqualValues(t, 1, source.ProcessingInfo.GetCount("include_at_match:after"))
			} else {
				require.Zero(t, source.ProcessingInfo.GetCount("include_at_match:after"))
			}
			require.EqualValues(t, 1, source.ProcessingInfo.GetCount("mask_sequences:redact"))
			require.Zero(t, source.ProcessingInfo.GetCount("include_at_match:allow_prod"))
			require.EqualValues(t, 1, source.ProcessingInfo.GetFailureCount("include_at_match:allow_prod", "not JSON", test.outcome))
		})
	}
}

func TestOTTLMaskProcessingErrors(t *testing.T) {
	const nestedPasswordMask = `set(attributes["credentials"]["password"], "***")`
	const optionalPasswordMask = nestedPasswordMask + ` where attributes["credentials"] != nil`
	for _, test := range []struct {
		name, pattern, input, output string
		keep, applied                bool
		// failure is the reason shown when the mask could not run. The log is dropped then,
		// and the mask does not count as applied.
		failure string
	}{
		{"malformed JSON drops", `set(attributes["password"], "***")`, "not JSON", "", false, false, "not JSON"},
		{"failed where drops", `set(body, "***") where attributes["env"] == "prod"`, "not JSON", "", false, false, "not JSON"},
		{"invalid array index drops", `set(attributes["items"][1], "***")`, `{"items":[]}`, "", false, false, "evaluation error"},
		{"absent parent drops", nestedPasswordMask, `{"message":"healthy"}`, "", false, false, "missing parent"},
		{"null parent drops", nestedPasswordMask, `{"credentials":null}`, "", false, false, "missing parent"},
		{"guard keeps absent parent", optionalPasswordMask, ` { "message": "healthy" } `, ` { "message": "healthy" } `, true, false, ""},
		{"guard keeps null parent", optionalPasswordMask, ` { "credentials": null } `, ` { "credentials": null } `, true, false, ""},
		{"guard masks present parent", optionalPasswordMask, ` { "credentials": {"password": "example"} } `, `{"credentials":{"password":"***"}}`, true, true, ""},
		{"guard still drops wrong parent type", optionalPasswordMask, `{"credentials":"password=example"}`, "", false, false, "evaluation error"},
		{"guard still drops invalid JSON", optionalPasswordMask, `{"credentials":{"password":"example"}`, "", false, false, "not JSON"},
		{"false guard removes shadowed parent", optionalPasswordMask, `{"credentials":{"password":"example"},"credentials":null}`, `{"credentials":null}`, true, true, ""},
		{"unrelated nested overflow still masks", `set(attributes["m"], "***") where IsMap(attributes)`, `{"n":{"x":1e400},"m":"s"}`, `{"n":{"x":1e400},"m":"***"}`, true, true, ""},
		{"unpaired surrogate drops", `set(attributes["m"], "***")`, `{"m":"\ud800x"}`, "", false, false, "not JSON"},
		{"non-object JSON drops", `set(attributes["m"], "***")`, `[1,2]`, "", false, false, "not JSON"},
		{"invalid UTF-8 is replaced, not dropped", `set(attributes["m"], "***")`, "{\"n\":\"caf\xe9\",\"m\":\"s\"}", "{\"n\":\"caf\uFFFD\",\"m\":\"***\"}", true, true, ""},
		{"raw body masks", `replace_pattern(body, "secret", "***")`, "secret text", "*** text", true, true, ""},
		{"no match", `replace_pattern(attributes["message"], "secret", "***")`, ` { "message": "safe" } `, ` { "message": "safe" } `, true, false, ""},
		{"invalid glob with missing target", `replace_match(attributes["value"], attributes["glob"], "***")`, `{"glob":"["}`, `{"glob":"["}`, true, false, ""},
		{"invalid glob with non-string target", `replace_match(attributes["value"], attributes["glob"], "***")`, `{"value":42,"glob":"["}`, `{"value":42,"glob":"["}`, true, false, ""},
		{"invalid glob with string target drops", `replace_match(attributes["value"], attributes["glob"], "***")`, `{"value":"secret","glob":"["}`, "", false, false, "evaluation error"},
		{"false condition", `set(attributes["message"], "***") where false`, ` { "message": "secret" } `, ` { "message": "secret" } `, true, false, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			rules := []*config.ProcessingRule{{Name: "mask", Type: config.MaskSequences, OTTL: test.pattern}}
			require.NoError(t, ottl.CompileProcessingRules(rules))
			for _, synchronous := range []bool{false, true} {
				source := sources.NewLogSource("test", &config.LogsConfig{ProcessingRules: rules})
				msg := newMessage([]byte(test.input), source, "")
				if synchronous {
					keep, err := NewSyncProcessor(nil, JSONEncoder, nil).Process(msg)
					require.NoError(t, err)
					require.Equal(t, test.keep, keep)
					if keep {
						var encoded encodedLog
						require.NoError(t, json.Unmarshal(msg.GetContent(), &encoded))
						require.Equal(t, test.output, encoded.Message)
					}
				} else {
					require.Equal(t, test.keep, (&Processor{}).applyRedactingRules(msg))
					if test.keep {
						require.Equal(t, test.output, string(msg.GetContent()))
					}
				}
				applied := 0
				if test.applied {
					applied = 1
				}
				require.EqualValues(t, applied, source.ProcessingInfo.GetCount(config.MaskSequences+":mask"))
				for _, reason := range []string{"not JSON", "missing parent", "evaluation error"} {
					failures := 0
					if reason == test.failure {
						failures = 1
					}
					require.EqualValues(t, failures, source.ProcessingInfo.GetFailureCount(config.MaskSequences+":mask", reason, "dropped"), reason)
					// A mask never counts as skipped.
					require.Zero(t, source.ProcessingInfo.GetFailureCount(config.MaskSequences+":mask", reason, "skipped"), reason)
				}
			}
		})
	}
}

func TestOTTLMaskContinueOnErrorRunsLaterRules(t *testing.T) {
	global := []*config.ProcessingRule{
		{Type: config.MaskSequences, Name: "before", OTTL: `set(attributes["first"], "***")`},
		{Type: config.MaskSequences, Name: "failed", OTTL: `set(attributes["credentials"]["password"], "***")`, OnError: "continue"},
	}
	local := []*config.ProcessingRule{
		{Type: config.MaskSequences, Name: "after", OTTL: `set(attributes["second"], "***")`},
		{Type: config.IncludeAtMatch, Name: "check_edits", OTTL: `attributes["first"] == "***" and attributes["second"] == "***" and attributes["level"] == "info"`},
	}
	require.NoError(t, ottl.CompileProcessingRules(global))
	require.NoError(t, ottl.CompileProcessingRules(local))

	for _, mode := range []string{"asynchronous", "synchronous"} {
		t.Run(mode, func(t *testing.T) {
			for _, level := range []string{"info", "debug"} {
				t.Run(level, func(t *testing.T) {
					source := sources.NewLogSource("test", &config.LogsConfig{ProcessingRules: local})
					input := fmt.Sprintf(`{"first":"example-one","second":"example-two","level":%q}`, level)
					msg := newMessage([]byte(input), source, "")
					var keep bool
					var output string
					if mode == "synchronous" {
						var err error
						keep, err = NewSyncProcessor(global, JSONEncoder, nil).Process(msg)
						require.NoError(t, err)
						if keep {
							var encoded encodedLog
							require.NoError(t, json.Unmarshal(msg.GetContent(), &encoded))
							output = encoded.Message
						}
					} else {
						keep = (&Processor{processingRules: global}).applyRedactingRules(msg)
						output = string(msg.GetContent())
					}

					require.Equal(t, level == "info", keep)
					if keep {
						require.Equal(t, `{"first":"***","second":"***","level":"info"}`, output)
						require.EqualValues(t, 1, source.ProcessingInfo.GetCount("include_at_match:check_edits"))
					}
					require.EqualValues(t, 1, source.ProcessingInfo.GetCount("mask_sequences:before"))
					require.EqualValues(t, 1, source.ProcessingInfo.GetCount("mask_sequences:after"))
					require.Zero(t, source.ProcessingInfo.GetCount("mask_sequences:failed"))
					require.EqualValues(t, 1, source.ProcessingInfo.GetFailureCount("mask_sequences:failed", "missing parent", "continued"))
					require.Zero(t, source.ProcessingInfo.GetFailureCount("mask_sequences:failed", "missing parent", "dropped"))
				})
			}
		})
	}
}

func TestOTTLMaskOnErrorWithDuplicateKeys(t *testing.T) {
	const nestedMask = `set(attributes["credentials"]["password"], "***")`
	const duplicateParent = `{"credentials":{"password":"example"},"credentials":null}`
	for _, test := range []struct {
		name, policy, statement, input, output, reason, outcome string
	}{
		{"default drops", "", nestedMask, duplicateParent, "", "missing parent", "dropped"},
		{"explicit drop drops", "drop", nestedMask, duplicateParent, "", "missing parent", "dropped"},
		{"continue removes shadowed parent", "continue", nestedMask, duplicateParent, `{"credentials":null}`, "missing parent", "continued"},
		{
			"continue after failed body guard removes shadowed value",
			"continue",
			`set(body, "***") where attributes["items"][0] == 1`,
			`{"token":"example","token":null,"items":[]}`,
			`{"token":null,"items":[]}`,
			"evaluation error",
			"continued",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			rules := []*config.ProcessingRule{{Type: config.MaskSequences, Name: "nested", OTTL: test.statement, OnError: test.policy}}
			require.NoError(t, ottl.CompileProcessingRules(rules))
			wantKeep := test.outcome == "continued"
			for _, mode := range []string{"asynchronous", "synchronous"} {
				t.Run(mode, func(t *testing.T) {
					source := sources.NewLogSource("test", &config.LogsConfig{ProcessingRules: rules})
					msg := newMessage([]byte(test.input), source, "")
					if mode == "synchronous" {
						keep, err := NewSyncProcessor(nil, JSONEncoder, nil).Process(msg)
						require.NoError(t, err)
						require.Equal(t, wantKeep, keep)
						if keep {
							var encoded encodedLog
							require.NoError(t, json.Unmarshal(msg.GetContent(), &encoded))
							require.Equal(t, test.output, encoded.Message)
						}
					} else {
						require.Equal(t, wantKeep, (&Processor{}).applyRedactingRules(msg))
						if wantKeep {
							require.Equal(t, test.output, string(msg.GetContent()))
						}
					}
					require.Zero(t, source.ProcessingInfo.GetCount("mask_sequences:nested"))
					require.EqualValues(t, 1, source.ProcessingInfo.GetFailureCount("mask_sequences:nested", test.reason, test.outcome))
				})
			}
		})
	}
}

func TestOTTLMaskContinueOnErrorWarnsWithoutPayload(t *testing.T) {
	rules := []*config.ProcessingRule{{
		Type:    config.MaskSequences,
		Name:    "mask_token",
		OTTL:    `set(attributes["token"], "***")`,
		OnError: "continue",
	}}
	require.NoError(t, ottl.CompileProcessingRules(rules))
	source := sources.NewLogSource("warn_source", &config.LogsConfig{ProcessingRules: rules})
	processor := &Processor{}
	input := "failed login token=example-payload"

	logs := captureAgentLog(t, func() {
		for range 3 {
			msg := newMessage([]byte(input), source, "")
			require.True(t, processor.applyRedactingRules(msg))
			require.Equal(t, input, string(msg.GetContent()))
		}
	})

	require.Equal(t, []string{
		`logs source "warn_source": OTTL mask_sequences rule "mask_token" could not run (not JSON); processing continued without this mask; 1 log(s) affected so far`,
	}, warnings(logs))
	require.NotContains(t, logs, "example-payload")
	require.Equal(t, []string{
		"Rule [mask_sequences:mask_token] could not run on 3 log(s): not JSON (continued)",
	}, source.ProcessingInfo.Info())
}

// Status reports why a global mask dropped a log without counting it as applied.
func TestOTTLMaskFailureIsReportedInStatus(t *testing.T) {
	global := []*config.ProcessingRule{{Type: config.MaskSequences, Name: "mask_secret", OTTL: `set(attributes["credentials"]["secret"], "***")`}}
	require.NoError(t, ottl.CompileProcessingRules(global))
	source := sources.NewLogSource("status_source", &config.LogsConfig{})
	p := &Processor{processingRules: global}

	for range 3 {
		require.False(t, p.applyRedactingRules(newMessage([]byte("failed login bob password=hunter2"), source, "")))
	}
	require.False(t, p.applyRedactingRules(newMessage([]byte(`{"message":"healthy"}`), source, "")))
	require.True(t, p.applyRedactingRules(newMessage([]byte(`{"credentials":{"secret":"x"}}`), source, "")))

	require.EqualValues(t, 3, source.ProcessingInfo.GetFailureCount("mask_sequences:mask_secret", "not JSON", "dropped"))
	require.EqualValues(t, 1, source.ProcessingInfo.GetFailureCount("mask_sequences:mask_secret", "missing parent", "dropped"))
	require.EqualValues(t, 1, source.ProcessingInfo.GetCount("mask_sequences:mask_secret"))
	require.Equal(t, []string{
		"Rule [mask_sequences:mask_secret] applied to 1 log(s)",
		"Rule [mask_sequences:mask_secret] could not run on 1 log(s): missing parent (dropped)",
		"Rule [mask_sequences:mask_secret] could not run on 3 log(s): not JSON (dropped)",
	}, source.ProcessingInfo.Info())
}

// The ways the docs suggest to run a global rule that touches JSON fields without
// dropping plain-text logs, and the guard that looks safe but is not.
func TestOTTLGlobalMaskOnNonJSONLogs(t *testing.T) {
	for _, test := range []struct {
		name, pattern, input, output string
		keep                         bool
	}{
		{"unguarded drops plain text", `set(attributes["password"], "***")`, "failed login", "", false},
		{"body guard keeps plain text", `set(attributes["password"], "***") where HasPrefix(body, "{")`, "failed login", "failed login", true},
		{"body guard still masks JSON", `set(attributes["password"], "***") where HasPrefix(body, "{")`, `{"password":"p"}`, `{"password":"***"}`, true},
		{"body guard does not cover truncated JSON", `set(attributes["password"], "***") where HasPrefix(body, "{")`, `{"password":"p"`, "", false},
		{"IsMap on attributes does not guard", `set(attributes["password"], "***") where IsMap(attributes["credentials"])`, "failed login", "", false},
		{"body rule works on any text", `replace_pattern(body, "password=[^ ]+", "password=***")`, "failed login password=hunter2", "failed login password=***", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			rules := []*config.ProcessingRule{{Type: config.MaskSequences, Name: "mask", OTTL: test.pattern}}
			require.NoError(t, ottl.CompileProcessingRules(rules))
			source := sources.NewLogSource("guard_source", &config.LogsConfig{})
			msg := newMessage([]byte(test.input), source, "")

			require.Equal(t, test.keep, (&Processor{processingRules: rules}).applyRedactingRules(msg))
			failures := int64(0)
			if !test.keep {
				failures = 1
				require.Equal(t, test.input, string(msg.GetContent()), "a dropped log is not modified")
			} else {
				require.Equal(t, test.output, string(msg.GetContent()))
			}
			require.Equal(t, failures, source.ProcessingInfo.GetFailureCount("mask_sequences:mask", "not JSON", "dropped"))
		})
	}
}

// Filters that cannot run let the log through, so the status calls them skipped.
func TestOTTLFilterFailureIsReportedAsSkipped(t *testing.T) {
	for _, ruleType := range []string{config.ExcludeAtMatch, config.IncludeAtMatch} {
		for _, test := range []struct{ name, pattern, input, reason string }{
			{"plain text", `attributes["level"] == "debug"`, "plain text", "not JSON"},
			{"array index past the end", `attributes["items"][5] == "debug"`, `{"items":["a"]}`, "evaluation error"},
		} {
			t.Run(ruleType+"/"+test.name, func(t *testing.T) {
				rules := []*config.ProcessingRule{{Type: ruleType, Name: "level", OTTL: test.pattern}}
				require.NoError(t, ottl.CompileProcessingRules(rules))
				source := sources.NewLogSource("filter_source", &config.LogsConfig{})
				msg := newMessage([]byte(test.input), source, "")

				require.True(t, (&Processor{processingRules: rules}).applyRedactingRules(msg))
				require.Equal(t, test.input, string(msg.GetContent()))
				require.EqualValues(t, 1, source.ProcessingInfo.GetFailureCount(ruleType+":level", test.reason, "skipped"))
				require.Zero(t, source.ProcessingInfo.GetCount(ruleType+":level"))
				require.Equal(t, []string{"Rule [" + ruleType + ":level] could not run on 1 log(s): " + test.reason + " (skipped)"}, source.ProcessingInfo.Info())
			})
		}
	}
}

// The Agent log warns when a mask drops a log, once per rule and then at most once
// per interval, and never repeats the log or the error text, which can quote it.
// A filter that cannot run keeps the log, as designed, so it is only counted.
func TestOTTLFailureWarning(t *testing.T) {
	rules := []*config.ProcessingRule{
		{Type: config.MaskSequences, Name: "mask_secret", OTTL: `set(attributes["secret"], "***")`},
		{Type: config.ExcludeAtMatch, Name: "drop_debug", OTTL: `attributes["level"] == "debug"`},
		{Type: config.MaskSequences, Name: "mask_token", OTTL: `set(attributes["credentials"]["token"], "***")`},
	}
	require.NoError(t, ottl.CompileProcessingRules(rules))
	masking := &Processor{processingRules: rules[:1]}
	filtering := &Processor{processingRules: rules[1:2]}
	otherMask := &Processor{processingRules: rules[2:]}
	plain := []byte("failed login bob password=hunter2")

	source := sources.NewLogSource("warn_source", &config.LogsConfig{})
	other := sources.NewLogSource("warn_other_source", &config.LogsConfig{})
	logs := captureAgentLog(t, func() {
		for range 4 {
			masking.applyRedactingRules(newMessage(plain, source, ""))
		}
		filtering.applyRedactingRules(newMessage(plain, source, ""))
		filtering.applyRedactingRules(newMessage(plain, source, ""))
		// The same rule on another source shares the rule's limiter, as a global rule does.
		masking.applyRedactingRules(newMessage(plain, other, ""))
		otherMask.applyRedactingRules(newMessage([]byte(`{"message":"missing-parent-payload"}`), other, ""))
	})

	require.Equal(t, []string{
		`logs source "warn_source": OTTL mask_sequences rule "mask_secret" could not run (not JSON); the log was dropped; 1 log(s) affected so far`,
		`logs source "warn_other_source": OTTL mask_sequences rule "mask_token" could not run (missing parent); the log was dropped; 1 log(s) affected so far`,
	}, warnings(logs))
	for _, leaked := range []string{"hunter2", "login", "bob", "missing-parent-payload", "OTTL attributes require", "OTTL masking target"} {
		require.NotContains(t, logs, leaked)
	}
	// The warnings are rate-limited, not the counts.
	require.EqualValues(t, 4, source.ProcessingInfo.GetFailureCount("mask_sequences:mask_secret", "not JSON", "dropped"))
	require.EqualValues(t, 2, source.ProcessingInfo.GetFailureCount("exclude_at_match:drop_debug", "not JSON", "skipped"))
	require.EqualValues(t, 1, other.ProcessingInfo.GetFailureCount("mask_sequences:mask_secret", "not JSON", "dropped"))
}

// A message without a source has nowhere to record the failure, but must still be
// dropped by a mask that could not run.
func TestOTTLFailureWithoutSource(t *testing.T) {
	rules := []*config.ProcessingRule{{Type: config.MaskSequences, Name: "mask_secret", OTTL: `set(attributes["secret"], "***")`}}
	require.NoError(t, ottl.CompileProcessingRules(rules))
	for _, msg := range []*message.Message{
		message.NewMessage([]byte("plain text"), nil, "", 0),
		message.NewMessageWithSource([]byte("plain text"), "", nil, 0),
	} {
		keep := true
		require.NotPanics(t, func() { keep = (&Processor{processingRules: rules}).applyRedactingRules(msg) })
		require.False(t, keep)
	}
}

// captureAgentLog returns what fn wrote to the Agent log at warning level or above.
func captureAgentLog(t *testing.T, fn func()) string {
	t.Helper()
	var buffer bytes.Buffer
	writer := bufio.NewWriter(&buffer)
	logger, err := log.LoggerFromWriterWithMinLevelAndMsgFormat(writer, log.WarnLvl)
	require.NoError(t, err)
	previous := log.Default()
	t.Cleanup(func() { log.SetupLogger(previous, "debug") })
	log.SetupLogger(logger, "warn")
	fn()
	require.NoError(t, writer.Flush())
	return buffer.String()
}

// warnings returns the non-empty lines of a captured Agent log.
func warnings(logs string) []string {
	var lines []string
	for line := range strings.SplitSeq(logs, "\n") {
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestUncompiledOTTLRulesCannotBypassProcessing(t *testing.T) {
	for _, kind := range []string{config.IncludeAtMatch, config.ExcludeAtMatch, config.MaskSequences} {
		t.Run(kind, func(t *testing.T) {
			rules := []*config.ProcessingRule{{Name: "unprepared", Type: kind, OTTL: "true"}}
			source := sources.NewLogSource("test", &config.LogsConfig{ProcessingRules: rules})
			require.False(t, (&Processor{}).applyRedactingRules(newMessage([]byte("secret"), source, "")))
			require.Contains(t, source.Status().GetError(), "unprepared")
			keep, err := NewSyncProcessor(nil, JSONEncoder, nil).Process(newMessage([]byte("secret"), source, ""))
			require.ErrorContains(t, err, "unprepared")
			require.False(t, keep)
		})
	}
}

// The optional function argument of the replace editors compiled, then panicked
// on the first log. Compilation must refuse the rule, so it never reaches a pipeline.
func TestOTTLMaskOptionalArgumentsRefusedAtSetup(t *testing.T) {
	for _, statement := range []string{
		`replace_match(body, "*", "x", Len)`,
		`replace_pattern(body, "a", "x", Len)`,
		`replace_match(attributes["missing"], "*", "x", IsString)`,
	} {
		t.Run(statement, func(t *testing.T) {
			rules := []*config.ProcessingRule{{Type: config.MaskSequences, Name: "mask", OTTL: statement}}
			var err error
			require.NotPanics(t, func() { err = ottl.CompileProcessingRules(rules) })
			require.ErrorContains(t, err, "the optional function and format arguments are not supported")
			require.Nil(t, rules[0].OTTLProgram, "a refused rule must not be published")
		})
	}
}
