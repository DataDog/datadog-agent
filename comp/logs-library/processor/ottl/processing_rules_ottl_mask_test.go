// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build otlp

package ottl

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
)

func TestOTTLMaskStatements(t *testing.T) {
	for _, test := range []struct {
		name, input, pattern, output string
		changed, wantErr             bool
	}{
		{"nested regex", `{"user":{"message":"id=123"}}`, `replace_pattern(attributes["user"]["message"], "[0-9]+", "***")`, `{"user":{"message":"id=***"}}`, true, false},
		{"array element", `{"items":["secret","keep"]}`, `replace_match(attributes["items"][0], "sec*", "***")`, `{"items":["***","keep"]}`, true, false},
		{"dynamic field", `{"key":"token","token":"secret"}`, `set(attributes[attributes["key"]], "***")`, `{"key":"token","token":"***"}`, true, false},
		{"dynamic index", `{"index":1,"items":["keep","secret"]}`, `set(attributes["items"][attributes["index"]], "***")`, `{"index":1,"items":["keep","***"]}`, true, false},
		{"redact object", `{"credentials":{"password":"secret"}}`, `set(attributes["credentials"], "***")`, `{"credentials":"***"}`, true, false},
		{"capture group", `{"message":"user=123"}`, `replace_pattern(attributes["message"], "(user=)([0-9]+)", "$1***")`, `{"message":"user=***"}`, true, false},
		{"conditional match", `{"env":"prod","password":"secret"}`, `set(attributes["password"], "***") where attributes["env"] == "prod"`, `{"env":"prod","password":"***"}`, true, false},
		{"false condition", ` { "env": "dev", "password": "secret" } `, `set(attributes["password"], "***") where attributes["env"] == "prod"`, ` { "env": "dev", "password": "secret" } `, false, false},
		{"no match", ` { "message": "keep" } `, `replace_pattern(attributes["message"], "secret", "***")`, ` { "message": "keep" } `, false, false},
		{"same value", ` { "password": "***" } `, `set(attributes["password"], "***")`, ` { "password": "***" } `, false, false},
		{"missing target", `{}`, `replace_pattern(attributes["missing"], ".", "*")`, `{}`, false, false},
		{"raw body", "password=secret", `replace_pattern(body, "secret", "***")`, "password=***", true, false},
		{"log alias", `{"password":"secret"}`, `replace_match(log.attributes["password"], "*", "***")`, `{"password":"***"}`, true, false},
		{"whole body", "old", `set(log.body, "new")`, "new", true, false},
		{"non-string replace skips", `{"value":123}`, `replace_pattern(attributes["value"], ".", "*")`, `{"value":123}`, false, false},
		{"number redaction", `{"id":9007199254740993}`, `set(attributes["id"], "***")`, `{"id":"***"}`, true, false},
		{"preserve unrelated integers", `{"id":9007199254740993,"huge":9223372036854775808,"password":"secret"}`, `set(attributes["password"], "***")`, `{"id":9007199254740993,"huge":9223372036854775808,"password":"***"}`, true, false},
		{"null assignment is local", `{"a":true,"b":true,"c":null,"d":null}`, `set(attributes["c"], "masked")`, `{"a":true,"b":true,"c":"masked","d":null}`, true, false},
		{"boolean assignment is local", `{"a":true,"b":true}`, `set(attributes["a"], false)`, `{"a":false,"b":true}`, true, false},
		{"null redaction", `{"password":"secret"}`, `set(attributes["password"], nil)`, `{"password":null}`, true, false},
		{"integer assignment", `{"id":"secret"}`, `set(attributes["id"], 9007199254740993)`, `{"id":9007199254740993}`, true, false},
		{"double assignment", `{"id":"secret"}`, `set(attributes["id"], 1.0)`, `{"id":1.0}`, true, false},
		{"new scalar field", `{}`, `set(attributes["password"], "***")`, `{"password":"***"}`, true, false},
		{"already redacted duplicate", `{"password":"secret","password":"***"}`, `set(attributes["password"], "***")`, `{"password":"***"}`, true, false},
		{"no-match duplicate", `{"password":"secret","password":"safe"}`, `replace_pattern(attributes["password"], "secret", "***")`, `{"password":"safe"}`, true, false},
		{"false condition with duplicates", `{"password":"secret","password":"safe"}`, `set(attributes["password"], "***") where false`, `{"password":"secret","password":"safe"}`, false, false},
		{"nested big integer in guard", `{"credentials":{"password":"secret","id":9223372036854775808}}`, `set(attributes["credentials"]["password"], "***") where IsMap(attributes["credentials"])`, `{"credentials":{"password":"***","id":9223372036854775808}}`, true, false},
		{"shadowed duplicate in guard", `{"payload":{"id":9223372036854775808,"id":1},"password":"secret"}`, `set(attributes["password"], "***") where IsMap(attributes["payload"])`, `{"payload":{"id":1},"password":"***"}`, true, false},
		{"duplicate key", `{"password":"first","password":"second"}`, `set(attributes["password"], "***")`, `{"password":"***"}`, true, false},
		{"escaped duplicate", `{"password":"first","pass\u0077ord":"second"}`, `set(attributes["password"], "***")`, `{"password":"***"}`, true, false},
		{"duplicate parent", `{"user":{"password":"first"},"user":{"password":"second"}}`, `set(attributes["user"]["password"], "***")`, `{"user":{"password":"***"}}`, true, false},
		{"escaping", `{"message":"old"}`, `set(attributes["message"], "line\n\"quoted\"\\")`, `{"message":"line\n\"quoted\"\\"}`, true, false},
		{"malformed JSON", "not JSON", `set(attributes["password"], "***")`, "not JSON", false, true},
		{"invalid escape", `{"password":"secret","other":"\x"}`, `set(attributes["password"], "***")`, `{"password":"secret","other":"\x"}`, false, true},
		{"missing parent", `{}`, `set(attributes["missing"]["password"], "***")`, `{}`, false, true},
		{"array bounds", `{"items":[]}`, `set(attributes["items"][0], "***")`, `{"items":[]}`, false, true},
		{"non-finite number", `{"x":1}`, `set(attributes["x"], Double("NaN"))`, `{"x":1}`, false, true},
		{"unsupported assignment", `{"x":"secret","obj":{}}`, `set(attributes["x"], attributes["obj"])`, `{"x":"secret","obj":{}}`, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			statement, err := compileOTTLMaskStatement(test.pattern)
			require.NoError(t, err)
			c := AcquireOTTLContext([]byte(test.input))
			defer ReleaseOTTLContext(c)
			changed, err := c.ApplyMask(context.Background(), statement)
			if test.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, test.changed, changed)
			require.Equal(t, test.output, string(c.Content()))
		})
	}
}

func TestOTTLMaskSharesParseAndDefersEncoding(t *testing.T) {
	input := []byte(` { "a": "secret", "b": "token" } `)
	c := AcquireOTTLContext(input)
	defer ReleaseOTTLContext(c)
	condition, err := compileOTTLCondition(`attributes["a"] == "secret"`)
	require.NoError(t, err)
	match, err := condition.Eval(context.Background(), c)
	require.NoError(t, err)
	require.True(t, match)
	root := c.root

	for _, pattern := range []string{`set(attributes["a"], "A")`, `set(attributes["b"], "B")`} {
		statement, err := compileOTTLMaskStatement(pattern)
		require.NoError(t, err)
		changed, err := c.ApplyMask(context.Background(), statement)
		require.NoError(t, err)
		require.True(t, changed)
		require.Same(t, root, c.root)
		require.Equal(t, input, c.content, "adjacent attribute masks must not serialize between rules")
		require.True(t, c.jsonDirty)
	}
	condition, err = compileOTTLCondition(`attributes["a"] == "A" and String(attributes["b"]) == "B" and Len(attributes) == 2`)
	require.NoError(t, err)
	match, err = condition.Eval(context.Background(), c)
	require.NoError(t, err)
	require.True(t, match)
	output := c.Content()
	require.Equal(t, `{"a":"A","b":"B"}`, string(output))
	require.False(t, c.jsonDirty)
	require.Same(t, &output[0], &c.Content()[0])

	statement, err := compileOTTLMaskStatement(`replace_pattern(body, "A", "changed")`)
	require.NoError(t, err)
	changed, err := c.ApplyMask(context.Background(), statement)
	require.NoError(t, err)
	require.True(t, changed)
	require.False(t, c.parsed, "a body edit invalidates the JSON tree")
	condition, err = compileOTTLCondition(`attributes["a"] == "changed" and attributes["b"] == "B"`)
	require.NoError(t, err)
	match, err = condition.Eval(context.Background(), c)
	require.NoError(t, err)
	require.True(t, match)
}

func TestOTTLMaskOutputSurvivesContextReuse(t *testing.T) {
	statement, err := compileOTTLMaskStatement(`set(attributes["password"], "***")`)
	require.NoError(t, err)
	c := AcquireOTTLContext([]byte(`{"password":"secret"}`))
	changed, err := c.ApplyMask(context.Background(), statement)
	require.NoError(t, err)
	require.True(t, changed)
	output := c.Content()
	for range 10 {
		c.Reset([]byte(`{"password":"other","padding":"new message"}`))
		_, err := c.ApplyMask(context.Background(), statement)
		require.NoError(t, err)
		_ = c.Content()
	}
	ReleaseOTTLContext(c)
	require.Equal(t, `{"password":"***"}`, string(output))
}

func TestOTTLMaskStatementConcurrentUse(t *testing.T) {
	statement, err := compileOTTLMaskStatement(`replace_pattern(attributes["message"], "secret", "***")`)
	require.NoError(t, err)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				c := AcquireOTTLContext([]byte(`{"message":"secret"}`))
				changed, err := c.ApplyMask(context.Background(), statement)
				output := string(c.Content())
				ReleaseOTTLContext(c)
				if err != nil || !changed || output != `{"message":"***"}` {
					t.Errorf("unexpected masking result: changed=%v err=%v output=%s", changed, err, output)
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestOTTLMaskConfiguration(t *testing.T) {
	pattern := `set(attributes["password"], "***")`
	cfg := coreconfig.NewMock(t)
	cfg.SetInTest("logs_config.processing_rules", []map[string]any{{"type": config.MaskSequences, "name": "redact", "ottl": pattern}})
	global, err := GlobalProcessingRules(cfg)
	require.NoError(t, err)
	require.NotNil(t, global[0].OTTLProgram)

	sources, err := config.ParseYAML([]byte("logs:\n  - type: file\n    path: app.log\n    log_processing_rules:\n      - type: mask_sequences\n        name: redact\n        ottl: '" + pattern + "'\n"))
	require.NoError(t, err)
	require.NoError(t, ValidateLogsConfig(sources[0]))
	require.NotNil(t, sources[0].ProcessingRules[0].OTTLProgram)

	for _, pattern := range []string{"", `attributes["password"] == "secret"`, `replace_pattern(body, "[", "***")`, `delete_key(attributes, "password")`, `set(body, "x") where replace_pattern(body, ".", "*")`} {
		rules := []*config.ProcessingRule{{Name: "invalid", Type: config.MaskSequences, OTTL: pattern}}
		require.Error(t, CompileProcessingRules(rules), pattern)
	}
}

// A body rule after a mask that only normalized duplicate keys must read the
// normalized content, not the cached original bytes.
func TestOTTLChainedMaskAfterDuplicateNormalization(t *testing.T) {
	first, err := compileOTTLMaskStatement(`set(attributes["password"], "safe") where HasPrefix(body, "{")`)
	require.NoError(t, err)
	second, err := compileOTTLMaskStatement(`replace_pattern(body, "safe", "***")`)
	require.NoError(t, err)
	c := AcquireOTTLContext([]byte(`{"password":"secret","password":"safe"}`))
	defer ReleaseOTTLContext(c)
	_, err = c.ApplyMask(context.Background(), first)
	require.NoError(t, err)
	_, err = c.ApplyMask(context.Background(), second)
	require.NoError(t, err)
	require.Equal(t, `{"password":"***"}`, string(c.Content()))
}

// Output must stay valid JSON for control characters, and string values must
// round-trip. fastjson's own escaping emits Go escapes such as \v.
func TestOTTLMaskOutputIsValidJSON(t *testing.T) {
	for _, test := range []struct {
		name, input, pattern string
		wantM                string
	}{
		{"control char in key", `{"a\u000bb":1,"m":"x"}`, `set(attributes["m"], "y")`, "y"},
		{"control chars in untouched value", `{"n":"a\u000bb\u0001\u007f\u0007","m":"x"}`, `set(attributes["m"], "y")`, "y"},
		{"read does not corrupt value", `{"m":"a\u000bx","n":"q"}`, `set(attributes["n"], "z") where attributes["m"] != ""`, "a\vx"},
		{"replace_pattern keeps control char", `{"m":"a\u000bx"}`, `replace_pattern(attributes["m"], "x", "y")`, "a\vy"},
		{"replacement with control char", `{"m":"x"}`, `set(attributes["m"], "a\u000bb")`, "a\vb"},
	} {
		t.Run(test.name, func(t *testing.T) {
			statement, err := compileOTTLMaskStatement(test.pattern)
			require.NoError(t, err)
			c := AcquireOTTLContext([]byte(test.input))
			defer ReleaseOTTLContext(c)
			if test.name == "read does not corrupt value" {
				condition, err := compileOTTLCondition(`attributes["m"] != ""`)
				require.NoError(t, err)
				_, err = condition.Eval(context.Background(), c)
				require.NoError(t, err)
			}
			_, err = c.ApplyMask(context.Background(), statement)
			require.NoError(t, err)
			output := c.Content()
			require.True(t, json.Valid(output), string(output))
			var decoded map[string]any
			require.NoError(t, json.Unmarshal(output, &decoded))
			require.Equal(t, test.wantM, decoded["m"])
			if test.name == "control chars in untouched value" {
				require.Equal(t, "a\vb\x01\x7f\a", decoded["n"])
			}
			if test.name == "control char in key" {
				require.Equal(t, float64(1), decoded["a\vb"])
			}
		})
	}
}

func TestAppendJSONString(t *testing.T) {
	// RFC 8259 only requires escaping below 0x20; DEL (0x7f) stays raw.
	require.Equal(t, "\"a\\u000bb\\\"\\\\\\b\\f\\n\\r\\t\\u0001\x7f é😀\"", string(appendJSONString(nil, "a\vb\"\\\b\f\n\r\t\x01\x7f é😀")))
	require.Equal(t, "\"�\"", string(appendJSONString(nil, "\xff")))
}

// Writes that no record can satisfy are rejected when the rule is compiled.
func TestOTTLMaskSetupRejections(t *testing.T) {
	for _, pattern := range []string{
		`set(attributes, "x")`,
		`set(attributes[0], "x")`,
		`set(attributes["a"][-1], "x")`,
		`set(body, 42)`,
		`set(body, nil)`,
		`set(attributes["a"], {"k": 1})`,
		`set(attributes["a"], [1])`,
		`replace_pattern(attributes, "a", "b")`,
		`replace_match(attributes, "a", "b")`,
		`replace_match(attributes["a"], "*", attributes["tok"])`,
		`replace_pattern(attributes["a"], "a", attributes["tok"])`,
		`replace_pattern(body, "a", Concat(["x", "y"], ""))`,
	} {
		_, err := compileOTTLMaskStatement(pattern)
		require.Error(t, err, pattern)
	}
	// The optional function and format arguments of the replace editors used to
	// compile, then panic or drop every message on the first log.
	for _, pattern := range []string{
		`replace_match(body, "*", "x", Len)`,
		`replace_pattern(body, "a", "x", Len)`,
		`replace_match(attributes["missing"], "*", "x", IsString)`,
		`replace_pattern(body, "a", "x", String, "%s")`,
		`replace_pattern(body, "a", "x", replacement_format="%s")`,
	} {
		_, err := compileOTTLMaskStatement(pattern)
		require.ErrorContains(t, err, "the optional function and format arguments are not supported", pattern)
	}
	// Reads of the whole object and computed values stay valid.
	for _, pattern := range []string{
		`set(attributes["a"], "x") where IsMap(attributes)`,
		`set(attributes["a"][0], "x")`,
		`set(attributes["a"], attributes["b"])`,
		`set(body, "x")`,
	} {
		_, err := compileOTTLMaskStatement(pattern)
		require.NoError(t, err, pattern)
	}
}

// Only statements that edit a JSON field normalize duplicate keys. A body
// mask that matches nothing must leave the original bytes untouched, even
// when an earlier rule already parsed the record.
func TestOTTLBodyMaskDoesNotNormalizeDuplicates(t *testing.T) {
	input := `{ "a" : "1", "a":"2" }`
	condition, err := compileOTTLCondition(`attributes["a"] == "2"`)
	require.NoError(t, err)
	statement, err := compileOTTLMaskStatement(`replace_pattern(body, "zzz", "***")`)
	require.NoError(t, err)
	c := AcquireOTTLContext([]byte(input))
	defer ReleaseOTTLContext(c)
	match, err := condition.Eval(context.Background(), c)
	require.NoError(t, err)
	require.True(t, match)
	changed, err := c.ApplyMask(context.Background(), statement)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, input, string(c.Content()))

	// A JSON field statement still normalizes.
	field, err := compileOTTLMaskStatement(`replace_pattern(attributes["a"], "zzz", "***")`)
	require.NoError(t, err)
	changed, err = c.ApplyMask(context.Background(), field)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, `{"a":"2"}`, string(c.Content()))
}

// A guard reads the last duplicate, so it can skip a statement while an earlier
// copy of the value is still in the bytes. A statement that targets a JSON field
// normalizes duplicates whenever the record parsed, executed or not; the emitted
// bytes are compared directly, not a decoded map.
func TestOTTLFieldMaskNormalizesDuplicatesWhenNotExecuted(t *testing.T) {
	for _, test := range []struct {
		name, input, pattern, output string
		changed, wantErr             bool
	}{
		{"guard reads the last value", `{"password":"hunter2","password":null}`, `set(attributes["password"], "***") where IsString(attributes["password"])`, `{"password":null}`, true, false},
		{"guard on another field", `{"env":"dev","password":"hunter2","password":"x"}`, `set(attributes["password"], "***") where attributes["env"] == "prod"`, `{"env":"dev","password":"x"}`, true, false},
		{"replace_pattern with a false guard", `{"env":"dev","token":"hunter2","token":"x"}`, `replace_pattern(attributes["token"], "x", "***") where attributes["env"] == "prod"`, `{"env":"dev","token":"x"}`, true, false},
		{"nested duplicates", `{"a":{"k":"hunter2","k":null},"b":1}`, `set(attributes["a"]["k"], "***") where IsString(attributes["a"]["k"])`, `{"a":{"k":null},"b":1}`, true, false},
		{"no duplicates keeps the bytes", ` { "env": "dev", "password": "secret" } `, `set(attributes["password"], "***") where attributes["env"] == "prod"`, ` { "env": "dev", "password": "secret" } `, false, false},
		// The where clause read only the body, so nothing parsed the record and
		// the log is excluded from this mask.
		{"body-only guard leaves an unparsed record alone", `{"password":"hunter2","password":null}`, `set(attributes["password"], "***") where HasPrefix(body, "x")`, `{"password":"hunter2","password":null}`, false, false},
		{"failed statement changes nothing", `{"a":1,"a":2}`, `set(attributes["x"]["y"], "z")`, `{"a":1,"a":2}`, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			statement, err := compileOTTLMaskStatement(test.pattern)
			require.NoError(t, err)
			c := AcquireOTTLContext([]byte(test.input))
			defer ReleaseOTTLContext(c)
			changed, err := c.ApplyMask(context.Background(), statement)
			if test.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, test.changed, changed)
			require.Equal(t, []byte(test.output), c.Content())
		})
	}

	statement, err := compileOTTLMaskStatement(`set(attributes["password"], "***") where IsString(attributes["password"])`)
	require.NoError(t, err)
	c := AcquireOTTLContext([]byte(`{"password":"hunter2","password":null}`))
	defer ReleaseOTTLContext(c)
	_, err = c.ApplyMask(context.Background(), statement)
	require.NoError(t, err)
	require.NotContains(t, string(c.Content()), "hunter2")
}
