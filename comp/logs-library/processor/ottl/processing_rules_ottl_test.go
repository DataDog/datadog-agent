// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build otlp

package ottl

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
)

func TestEndpointCondition(t *testing.T) {
	const predicate = `attributes["level"] == "notice" and agent["source"] == "syslog" and agent["service"] == "app" and agent["tags"]["local:yes"] == true`
	match, err := CompileEndpointCondition(predicate)
	require.NoError(t, err)
	body := []byte(`{"level":"notice"}`)
	evaluate := func(content []byte, tags []string) (bool, error) {
		c := AcquireEndpointContext(content, func() []string { return tags }, "syslog", "app")
		defer ReleaseEndpointContext(c)
		return match(c)
	}
	selected, err := evaluate(body, []string{"local:yes"})
	require.NoError(t, err)
	require.True(t, selected)
	selected, err = evaluate(body, nil)
	require.NoError(t, err)
	require.False(t, selected)
	_, err = evaluate([]byte(`{"level":`), []string{"local:yes"})
	require.Error(t, err)
	_, err = compileOTTLCondition(predicate)
	require.Error(t, err)
}

func TestOTTLConditions(t *testing.T) {
	for _, test := range []struct {
		name, pattern, content string
		match, wantErr         bool
	}{
		{"nested field", `attributes["a1"]["status"] == "error"`, `{"a1":{"status":"ok"},"decoy":{"status":"error"}}`, false, false},
		{"nested match", `attributes["a1"]["status"] == "error"`, `{"a1":{"status":"error"}}`, true, false},
		{"array", `attributes["events"][1]["status"] == 503`, `{"events":[{}, {"status":503}]}`, true, false},
		{"missing field", `attributes["absent"] == nil`, `{}`, true, false},
		{"missing parent", `attributes["absent"]["child"] == nil`, `{}`, true, false},
		{"null", `attributes["value"] == nil`, `{"value":null}`, true, false},
		{"boolean", `attributes["flag"] == true`, `{"flag":true}`, true, false},
		{"double", `attributes["value"] > 1.5`, `{"value":1.75}`, true, false},
		{"exponent", `attributes["value"] == 150.0`, `{"value":1.5e2}`, true, false},
		{"exponent equals decimal", `attributes["v"] == 0.3`, `{"v":3e-1}`, true, false},
		{"decimal equals decimal", `attributes["v"] == 0.3`, `{"v":0.3}`, true, false},
		{"double overflow errors", `attributes["v"] == 1.0`, `{"v":1e309}`, false, true},
		{"nested double overflow reads as Inf", `IsMap(attributes["o"])`, `{"o":{"v":2e309}}`, true, false},
		{"integer precision", `attributes["id"] == 9007199254740993`, `{"id":9007199254740993}`, true, false},
		{"integer mismatch", `attributes["id"] == 9007199254740992`, `{"id":9007199254740993}`, false, false},
		{"int64 boundary", `attributes["id"] == 9223372036854775807`, `{"id":9223372036854775807}`, true, false},
		{"integer overflow", `attributes["id"] > 0`, `{"id":9223372036854775808}`, false, true},
		{"special key", `attributes["a.b"]["x[y]"] == "ok"`, `{"a.b":{"x[y]":"ok"}}`, true, false},
		{"escaped string", `attributes["message"] == "hello\nworld"`, `{"message":"hello\nworld"}`, true, false},
		{"unicode", `attributes["name"] == "café"`, `{"name":"caf\u00e9"}`, true, false},
		{"dynamic key", `attributes[attributes["key"]] == "ok"`, `{"key":"status","status":"ok"}`, true, false},
		{"dynamic index", `attributes["items"][attributes["index"]] == "ok"`, `{"index":1,"items":["no","ok"]}`, true, false},
		{"invalid dynamic key", `attributes[attributes["key"]] == nil`, `{"key":true}`, false, true},
		{"negative index", `attributes["items"][-1] == nil`, `{"items":[1]}`, false, true},
		{"out of bounds", `attributes["items"][5] == nil`, `{"items":[1]}`, false, true},
		{"wrong index type", `attributes["items"]["0"] == 1`, `{"items":[1]}`, false, true},
		{"wrong object type", `attributes["items"][0] == 1`, `{"items":{"0":1}}`, false, true},
		{"object length", `Len(attributes["http"]) == 1`, `{"http":{"status":200}}`, true, false},
		{"array length", `Len(attributes["items"]) == 2`, `{"items":[1,2]}`, true, false},
		{"map type", `IsMap(attributes["http"])`, `{"http":{"status":200}}`, true, false},
		{"list type", `IsList(attributes["items"])`, `{"items":[1,2]}`, true, false},
		{"type guard", `IsString(attributes["status"]) and HasPrefix(attributes["status"], "err")`, `{"status":12}`, false, false},
		{"regex", `IsMatch(attributes["message"], "^hello")`, `{"message":"hello world"}`, true, false},
		{"conversion", `Int(attributes["status"]) >= 500`, `{"status":"503"}`, true, false},
		{"raw body", `HasSuffix(body, "world")`, `hello world`, true, false},
		{"log prefix", `log.attributes["status"] == "ok" and HasPrefix(log.body, "{")`, `{"status":"ok"}`, true, false},
		{"non-JSON", `attributes["level"] == "info"`, `hello world`, false, true},
		{"duplicate key", `attributes["level"] == "info"`, `{"level":"debug","level":"info"}`, true, false},
		{"escaped duplicate key", `attributes["level"] == "info"`, `{"level":"debug","le\u0076el":"info"}`, true, false},
		{"shadowed duplicate in map type check", `IsMap(attributes["payload"])`, `{"payload":{"id":9223372036854775808,"id":1}}`, true, false},
		{"shadowed duplicate in object length", `Len(attributes["payload"]) == 1`, `{"payload":{"id":9223372036854775808,"id":1}}`, true, false},
		{"shadowed duplicate in object string", `String(attributes["payload"]) == "{\"id\":1}"`, `{"payload":{"id":9223372036854775808,"id":1}}`, true, false},
		{"last duplicate still converted", `IsMap(attributes["payload"])`, `{"payload":{"id":1,"id":9223372036854775808}}`, true, false},
		{"nested big integer in map type check", `IsMap(attributes["credentials"])`, `{"credentials":{"password":"secret","id":9223372036854775808}}`, true, false},
		{"nested big integer in list length", `Len(attributes["ids"]) == 2`, `{"ids":[1,9223372036854775808]}`, true, false},
		{"nested big integer converts in string", `HasPrefix(String(attributes["ids"]), "[1,")`, `{"ids":[1,9223372036854775808]}`, true, false},
		{"direct big integer still errors", `attributes["credentials"]["id"] > 0`, `{"credentials":{"id":9223372036854775808}}`, false, true},
		{"invalid escape", `attributes["level"] == "info"`, `{"level":"info","message":"\x"}`, false, true},
		{"invalid number", `attributes["level"] == "info"`, `{"level":"info","value":01}`, false, true},
		{"invalid exponent", `attributes["level"] == "info"`, `{"level":"info","value":1e}`, false, true},
		{"trailing data", `attributes["level"] == "info"`, `{"level":"info"} {}`, false, true},
		{"non-object", `attributes["level"] == nil`, `[1,2]`, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			condition, err := compileOTTLCondition(test.pattern)
			require.NoError(t, err)
			c := AcquireOTTLContext([]byte(test.content))
			defer ReleaseOTTLContext(c)
			match, err := condition.Eval(context.Background(), c)
			if test.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, test.match, match)
			}
		})
	}
}

func TestOTTLRuleValidation(t *testing.T) {
	for _, pattern := range []string{"", `attributes["level"] ==`, `resource.attributes["level"] == "info"`, `attributes.level == "info"`, `Unknown(body)`, `set(body, "changed")`} {
		for _, ruleType := range []string{config.ExcludeAtMatch, config.IncludeAtMatch} {
			rule := &config.ProcessingRule{Name: "test", Type: ruleType, OTTL: pattern}
			require.Error(t, CompileProcessingRules([]*config.ProcessingRule{rule}), pattern)
		}
	}
	rule := &config.ProcessingRule{Name: "test", Type: config.IncludeAtMatch, OTTL: `attributes["level"] == "info"`}
	require.NoError(t, CompileProcessingRules([]*config.ProcessingRule{rule}))
	require.NotNil(t, rule.OTTLProgram)
	require.Nil(t, rule.Regex)
}

func TestOTTLContextReset(t *testing.T) {
	condition, err := compileOTTLCondition(`attributes["level"] == "info"`)
	require.NoError(t, err)
	c := AcquireOTTLContext([]byte(`{"level":"info"}`))
	defer ReleaseOTTLContext(c)
	for _, content := range []string{`{"level":"info"}`, `invalid`, `{"level":"debug"}`, `{"level":"info"}`} {
		c.Reset([]byte(content))
		match, err := condition.Eval(context.Background(), c)
		if content == "invalid" {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
			require.Equal(t, content == `{"level":"info"}`, match)
		}
	}
}

func TestOTTLConditionConcurrentUse(t *testing.T) {
	condition, err := compileOTTLCondition(`attributes["level"] == "info"`)
	require.NoError(t, err)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			content := []byte(`{"level":"info"}`)
			if i%2 != 0 {
				content = []byte(`{"level":"debug"}`)
			}
			for range 100 {
				c := AcquireOTTLContext(content)
				match, evalErr := condition.Eval(context.Background(), c)
				ReleaseOTTLContext(c)
				if evalErr != nil || match != (i%2 == 0) {
					t.Errorf("unexpected result: match=%v err=%v", match, evalErr)
					return
				}
			}
		})
	}
	wg.Wait()
}

// Exercise the configuration paths used by datadog.yaml and autodiscovery,
// rather than only constructing compiled processing rules directly.
func TestOTTLGlobalProcessingRules(t *testing.T) {
	for _, test := range []struct {
		name  string
		value any
	}{
		{"map", []map[string]any{{"type": config.IncludeAtMatch, "name": "keep_prod", "ottl": `attributes["env"] == "prod"`}}},
		{"JSON string", `[{"type":"include_at_match","name":"keep_prod","ottl":"attributes[\"env\"] == \"prod\""}]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := coreconfig.NewMock(t)
			cfg.SetInTest("logs_config.processing_rules", test.value)
			rules, err := GlobalProcessingRules(cfg)
			require.NoError(t, err)
			require.Len(t, rules, 1)
			require.Equal(t, config.IncludeAtMatch, rules[0].Type)
			require.NotNil(t, rules[0].OTTLProgram)
			c := AcquireOTTLContext([]byte(`{"env":"prod"}`))
			defer ReleaseOTTLContext(c)
			matched, err := rules[0].OTTLProgram.Evaluate(c)
			require.NoError(t, err)
			require.True(t, matched)
		})
	}
}

func TestOTTLSourceProcessingRules(t *testing.T) {
	for name, parse := range map[string]func([]byte) ([]*config.LogsConfig, error){"YAML": config.ParseYAML, "JSON": config.ParseJSON} {
		t.Run(name, func(t *testing.T) {
			input := `logs:
  - type: file
    path: app.log
    log_processing_rules:
      - type: exclude_at_match
        name: drop_errors
        ottl: 'attributes["http"]["status"] >= 500'
`
			if name == "JSON" {
				input = `[{"type":"file","path":"app.log","log_processing_rules":[{"type":"exclude_at_match","name":"drop_errors","ottl":"attributes[\"http\"][\"status\"] >= 500"}]}]`
			}
			configs, err := parse([]byte(input))
			require.NoError(t, err)
			require.Len(t, configs, 1)
			require.NoError(t, ValidateLogsConfig(configs[0]))
			require.Len(t, configs[0].ProcessingRules, 1)
			condition := configs[0].ProcessingRules[0].OTTLProgram
			require.NotNil(t, condition)
			c := AcquireOTTLContext([]byte(`{"http":{"status":503}}`))
			defer ReleaseOTTLContext(c)
			matched, err := condition.Evaluate(c)
			require.NoError(t, err)
			require.True(t, matched)
		})
	}
}

func TestOTTLConfigurationRejectsInvalidCondition(t *testing.T) {
	cfg := coreconfig.NewMock(t)
	cfg.SetInTest("logs_config.processing_rules", []map[string]any{{"type": config.ExcludeAtMatch, "name": "invalid", "ottl": `attributes["http"] ==`}})
	_, err := GlobalProcessingRules(cfg)
	require.ErrorContains(t, err, "invalid OTTL condition")
	source := &config.LogsConfig{Type: config.FileType, Path: "app.log", ProcessingRules: []*config.ProcessingRule{{Type: config.IncludeAtMatch, Name: "invalid", OTTL: `attributes["http"] ==`}}}
	require.ErrorContains(t, ValidateLogsConfig(source), "invalid OTTL condition")
}

// Content that is valid JSON grammar but not well-formed Unicode must be an
// evaluation error: the processor keeps the message for include/exclude rules
// and drops it for masks. Valid surrogate pairs and escaped backslashes work.
func TestOTTLMalformedUnicode(t *testing.T) {
	for _, test := range []struct {
		name, content string
		wantErr       bool
	}{
		// Raw invalid bytes become U+FFFD, as the encoder does before intake.
		{"raw invalid UTF-8 value", "{\"v\":\"caf\xe9\",\"m\":\"a\"}", false},
		{"raw invalid UTF-8 key", "{\"\xc3\":\"x\",\"m\":\"a\"}", false},
		{"unpaired high surrogate", `{"v":"\ud800","m":"a"}`, true},
		{"unpaired low surrogate", `{"v":"\udc00x","m":"a"}`, true},
		{"low then high surrogate", `{"v":"\udc00\ud800","m":"a"}`, true},
		{"trailing garbage", `{"m":"a"} x`, true},
		{"non-object root", `["m","a"]`, true},
		{"high surrogate then non-surrogate", `{"v":"\ud800A","m":"a"}`, true},
		{"surrogate keys that would merge", `{"\ud800A":"secret","\ud800B":"x","m":"a"}`, true},
		{"valid pair", `{"v":"😀","m":"a"}`, false},
		{"escaped backslash is literal", `{"v":"\\ud800","m":"a"}`, false},
		{"escaped backslash then pair", `{"v":"\\😀","m":"a"}`, false},
		{"valid non-ASCII UTF-8", `{"v":"café é 😀","m":"a"}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, pattern := range []string{`attributes["m"] == "a"`, `attributes["m"] != "a"`} {
				condition, err := compileOTTLCondition(pattern)
				require.NoError(t, err)
				c := AcquireOTTLContext([]byte(test.content))
				match, err := condition.Eval(context.Background(), c)
				ReleaseOTTLContext(c)
				if test.wantErr {
					// Include and exclude both keep the message on error.
					require.Error(t, err)
					require.False(t, match)
				} else {
					require.NoError(t, err)
				}
			}
			statement, err := compileOTTLMaskStatement(`set(attributes["m"], "b")`)
			require.NoError(t, err)
			c := AcquireOTTLContext([]byte(test.content))
			defer ReleaseOTTLContext(c)
			changed, err := c.ApplyMask(context.Background(), statement)
			if test.wantErr {
				require.Error(t, err)
				require.False(t, changed)
				require.Equal(t, test.content, string(c.Content()))
			} else {
				require.NoError(t, err)
				require.True(t, changed)
				require.True(t, utf8.Valid(c.Content()))
				require.True(t, json.Valid(c.Content()))
			}
		})
	}
}

// Errors from reading attributes reach the Agent log and API callers, so they
// must never quote the message or its key names. fastjson and jsontext both do.
func TestOTTLAttributesErrorsAreContentFree(t *testing.T) {
	nested := `{"password":` + strings.Repeat("[", 400) + strings.Repeat("]", 400) + `}`
	for _, test := range []struct {
		name, content string
		want          error
	}{
		{"plain text", `failed login bob password=hunter2`, config.ErrOTTLNotJSON},
		{"trailing data", `{"token":"abc","credentials":{"password":"p"}}x`, config.ErrOTTLNotJSON},
		{"truncated literal", `tru`, config.ErrOTTLNotJSON},
		{"truncated object", `{"a":"x"`, config.ErrOTTLNotJSON},
		{"array root", `[1,2]`, config.ErrOTTLNotJSON},
		{"string root", `"password=hunter2"`, config.ErrOTTLNotJSON},
		{"empty", ``, config.ErrOTTLNotJSON},
		// fastjson accepts these; jsontext rejects them and names the JSON pointer.
		{"unpaired surrogate", `{"password":"\ud800hunter2"}`, config.ErrOTTLNotJSON},
		{"invalid escape", `{"credentials":{"token":"a\qb"}}`, config.ErrOTTLNotJSON},
		{"leading zero", `{"credentials":{"token":01}}`, config.ErrOTTLNotJSON},
		// Valid JSON that fastjson cannot parse is not "not JSON".
		{"nesting limit", nested, errOTTLTooDeep},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := AcquireOTTLContext([]byte(test.content))
			defer ReleaseOTTLContext(c)
			_, err := c.attributes()
			// The error is a constant, so no part of the message can be in its text.
			require.Equal(t, test.want, err)
			for _, leaked := range []string{"hunter2", "password", "credentials", "token"} {
				require.NotContains(t, err.Error(), leaked)
			}
			// The failure is cached for the message: a second read returns the same error.
			_, again := c.attributes()
			require.Equal(t, err, again)
		})
	}
}

// Whatever function reads attributes, the error reaching the processor stays
// classifiable with errors.Is and carries none of the log's text.
func TestOTTLCompiledRuleErrorsAreContentFree(t *testing.T) {
	const content = `failed login bob password=hunter2`
	for _, test := range []struct{ ruleType, statement string }{
		{config.ExcludeAtMatch, `attributes["a"] == "x"`},
		{config.IncludeAtMatch, `IsMatch(attributes["a"], "x")`},
		{config.ExcludeAtMatch, `HasPrefix(attributes["a"], "x")`},
		{config.ExcludeAtMatch, `Len(attributes["a"]) == 1`},
		{config.ExcludeAtMatch, `Int(attributes["a"]) == 1`},
		{config.ExcludeAtMatch, `String(attributes["a"]) == "x"`},
		{config.ExcludeAtMatch, `IsString(attributes["a"])`},
		{config.ExcludeAtMatch, `IsMap(attributes)`},
		{config.MaskSequences, `set(attributes["a"], "***")`},
		{config.MaskSequences, `set(attributes["a"]["b"], "***")`},
		{config.MaskSequences, `replace_pattern(attributes["a"], "x", "y")`},
		{config.MaskSequences, `replace_match(attributes["a"], "x*", "y")`},
		{config.MaskSequences, `set(body, "***") where attributes["a"] == "x"`},
	} {
		t.Run(test.ruleType+"/"+test.statement, func(t *testing.T) {
			rules := []*config.ProcessingRule{{Type: test.ruleType, Name: "rule", OTTL: test.statement}}
			require.NoError(t, CompileProcessingRules(rules))
			state := rules[0].OTTLProgram.NewContext([]byte(content))
			defer state.Release()
			_, err := rules[0].OTTLProgram.Evaluate(state)
			require.ErrorIs(t, err, config.ErrOTTLNotJSON)
			for _, leaked := range []string{"hunter2", "password", "login", "bob"} {
				require.NotContains(t, err.Error(), leaked)
			}
		})
	}
}
