// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build otlp

package ottl

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
)

// Reading attributes must not rewrite the message. A plain-text line with a
// Latin-1 byte fails the JSON check, yet body rules and the final output must
// still see the original 11 bytes; U+FFFD would make the line 13 bytes long.
func TestOTTLAttributeFilterKeepsInvalidUTF8PlainText(t *testing.T) {
	content := []byte("caf\xe9 failed")
	rules := []*config.ProcessingRule{
		{Type: config.ExcludeAtMatch, Name: "attribute_filter", OTTL: `attributes["level"] == "debug"`},
		{Type: config.IncludeAtMatch, Name: "body_filter", OTTL: `Len(body) == 11 and HasSuffix(body, " failed")`},
		{Type: config.MaskSequences, Name: "body_mask", OTTL: `replace_pattern(body, "failed", "FAILED")`},
	}
	require.NoError(t, CompileProcessingRules(rules))

	state := rules[0].OTTLProgram.NewContext(content)
	defer state.Release()
	_, err := rules[0].OTTLProgram.Evaluate(state)
	require.ErrorIs(t, err, config.ErrOTTLNotJSON)
	require.Equal(t, []byte("caf\xe9 failed"), state.Content(), "a failed attribute read leaves the output alone")

	kept, err := rules[1].OTTLProgram.Evaluate(state)
	require.NoError(t, err)
	require.True(t, kept, "a body rule after the attribute read sees the original bytes")

	changed, err := rules[2].OTTLProgram.Evaluate(state)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, []byte("caf\xe9 FAILED"), state.Content())
}

// A filter evaluates the repaired text, but a log that only hits filters is
// forwarded byte for byte, invalid byte included.
func TestOTTLInvalidUTF8JSONFilterOnlyOutputIsByteIdentical(t *testing.T) {
	content := []byte("{\"level\":\"info\",\"msg\":\"caf\xe9\"}")
	for _, test := range []struct {
		name, ruleType, pattern string
		want                    bool
	}{
		{"exclude does not match", config.ExcludeAtMatch, `attributes["level"] == "debug"`, false},
		{"include matches", config.IncludeAtMatch, `attributes["level"] == "info"`, true},
		{"filter reads the repaired value", config.ExcludeAtMatch, "attributes[\"msg\"] == \"caf�\"", true},
		{"body keeps the original bytes", config.ExcludeAtMatch, fmt.Sprintf(`Len(body) == %d`, len(content)), true},
	} {
		t.Run(test.name, func(t *testing.T) {
			rules := []*config.ProcessingRule{{Type: test.ruleType, Name: "filter", OTTL: test.pattern}}
			require.NoError(t, CompileProcessingRules(rules))
			state := rules[0].OTTLProgram.NewContext(bytes.Clone(content))
			defer state.Release()
			matched, err := rules[0].OTTLProgram.Evaluate(state)
			require.NoError(t, err)
			require.Equal(t, test.want, matched)
			require.Equal(t, content, state.Content())
		})
	}
}

// A JSON field edit writes the record from the parsed tree, so the output is
// valid UTF-8 and keeps untouched number tokens, while the caller's bytes are
// never modified.
func TestOTTLInvalidUTF8JSONMaskWritesValidUTF8(t *testing.T) {
	for _, test := range []struct {
		name, pattern string
		input, output []byte
	}{
		{
			"field edit",
			`set(attributes["password"], "***")`,
			[]byte("{\"msg\":\"caf\xe9\",\"id\":12345678901234567890,\"password\":\"s\"}"),
			[]byte("{\"msg\":\"caf\xef\xbf\xbd\",\"id\":12345678901234567890,\"password\":\"***\"}"),
		},
		{
			"invalid byte in a key",
			`set(attributes["password"], "***")`,
			[]byte("{\"k\xe9\":1,\"password\":\"s\"}"),
			[]byte("{\"k\xef\xbf\xbd\":1,\"password\":\"***\"}"),
		},
		{
			"duplicate normalization without a replacement",
			`set(attributes["password"], "***")`,
			[]byte("{\"msg\":\"caf\xe9\",\"password\":\"s\",\"password\":\"***\"}"),
			[]byte("{\"msg\":\"caf\xef\xbf\xbd\",\"password\":\"***\"}"),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			statement, err := compileOTTLMaskStatement(test.pattern)
			require.NoError(t, err)
			input := bytes.Clone(test.input)
			c := AcquireOTTLContext(input)
			defer ReleaseOTTLContext(c)
			changed, err := c.ApplyMask(context.Background(), statement)
			require.NoError(t, err)
			require.True(t, changed)
			output := c.Content()
			require.Equal(t, test.output, output)
			require.True(t, utf8.Valid(output))
			require.Equal(t, test.input, input, "the message bytes are never rewritten in place")
		})
	}
}

// The repair buffer is context-owned scratch space: Reset clears it, its
// capacity is reused, and no output may alias it.
func TestOTTLContextReusesRepairBuffer(t *testing.T) {
	statement, err := compileOTTLMaskStatement(`set(attributes["m"], "***")`)
	require.NoError(t, err)
	c := AcquireOTTLContext(nil)
	defer ReleaseOTTLContext(c)

	inputs := [][]byte{
		[]byte("{\"n\":\"long first message \xe9\xe9 with padding\",\"m\":\"x\"}"),
		[]byte("{\"n\":\"\xff\",\"m\":\"y\"}"),
		[]byte(`{"n":"valid","m":"z"}`),
		[]byte("{\"n\":\"\xc3\",\"m\":\"w\"}"),
	}
	wants := [][]byte{
		[]byte("{\"n\":\"long first message \xef\xbf\xbd with padding\",\"m\":\"***\"}"),
		[]byte("{\"n\":\"\xef\xbf\xbd\",\"m\":\"***\"}"),
		[]byte(`{"n":"valid","m":"***"}`),
		[]byte("{\"n\":\"\xef\xbf\xbd\",\"m\":\"***\"}"),
	}
	var outputs [][]byte
	var buffer *byte
	for i, input := range inputs {
		c.Reset(input)
		require.Empty(t, c.repaired, "Reset must clear the repair buffer")
		changed, err := c.ApplyMask(context.Background(), statement)
		require.NoError(t, err)
		require.True(t, changed)
		outputs = append(outputs, c.Content())
		switch {
		case i == 0:
			require.NotEmpty(t, c.repaired)
			buffer = &c.repaired[:1][0]
		case i == 1 || i == 3:
			require.NotEmpty(t, c.repaired)
			require.Same(t, buffer, &c.repaired[:1][0], "a shorter message reuses the buffer")
		default:
			require.Empty(t, c.repaired, "valid UTF-8 is parsed without a copy")
		}
	}
	for i, want := range wants {
		require.Equal(t, want, outputs[i], "message %d output must not change when a later message reuses the context", i)
	}
}

// Without a quote nothing is inside a string, so the repair is exactly
// bytes.ToValidUTF8, and it reports a change only for invalid UTF-8.
func TestAppendRepairedJSONMatchesBytesToValidUTF8(t *testing.T) {
	replacement := []byte("�")
	check := func(input []byte) {
		t.Helper()
		want := string(bytes.ToValidUTF8(input, replacement))
		got, changed := appendRepairedJSON(nil, input)
		require.Equal(t, want, string(got), "input %q", input)
		require.Equal(t, !utf8.Valid(input), changed, "input %q", input)
		prefixed, _ := appendRepairedJSON([]byte("prefix:"), input)
		require.Equal(t, "prefix:"+want, string(prefixed), "input %q", input)
		require.True(t, utf8.ValidString(want))
	}
	for _, input := range []string{
		"", "plain", "caf\xe9", "\xe9caf", "\xff\xfe\xfd", "a\xc3", "\xe2\x82", "\xe2\x82\xac", "\xf0\x9f\x98", "\xf0\x9f\x98\x80\xff",
		"\xed\xa0\x80", "\xc0\xaf", "\xf4\x90\x80\x80", "\xef\xbf\xbd", "\xef\xbf\xbd\xff\xef\xbf\xbd", "世界\xf0\x8f\xbf\xbfz 世界",
	} {
		check([]byte(input))
	}
	// Sequences made of the bytes that start, continue, or break UTF-8 forms.
	alphabet := []byte{0x00, 'a', 0x7f, 0x80, 0xbf, 0xc0, 0xc2, 0xe0, 0xe2, 0x82, 0xac, 0xed, 0xa0, 0xf0, 0x9f, 0x98, 0xf4, 0x90, 0xff}
	rng := rand.New(rand.NewPCG(1, 2))
	for range 5000 {
		input := make([]byte, rng.IntN(12))
		for i := range input {
			input[i] = alphabet[rng.IntN(len(alphabet))]
		}
		check(input)
	}
}

// Inside a string a raw control character is escaped. Outside strings, where tab,
// line feed and carriage return are whitespace, nothing changes.
func TestAppendRepairedJSONEscapesControlCharactersInStrings(t *testing.T) {
	for _, test := range []struct {
		input, want string
		changed     bool
	}{
		{"{\"a\":\"x\ty\"}", `{"a":"x\ty"}`, true},
		{"{\"a\":\"line\none\r\"}", `{"a":"line\none\r"}`, true},
		{"{\"a\":\"\x1b[31mred\x00\"}", `{"a":"\u001b[31mred\u0000"}`, true},
		{"{\"a\":\"q\\\"\tz\"}", `{"a":"q\"\tz"}`, true},
		{"{\"a\":\"\\\\\"}\t", `{"a":"\\"}` + "\t", false},
		{"{\n\t\"a\": \"ok\"\r\n}", "{\n\t\"a\": \"ok\"\r\n}", false},
		{"{\"caf\xe9\":\"\t\"}", "{\"caf\xef\xbf\xbd\":\"\\t\"}", true},
	} {
		got, changed := appendRepairedJSON(nil, []byte(test.input))
		require.Equal(t, test.want, string(got), "input %q", test.input)
		require.Equal(t, test.changed, changed, "input %q", test.input)
	}
}

// Lenient producers write raw tabs inside JSON strings, which strict JSON forbids.
// Rules read such a log as if the tab were escaped, so a mask applies instead of
// dropping the log, and the rewritten log is valid JSON.
func TestOTTLRawControlCharactersInStrings(t *testing.T) {
	content := []byte("{\"msg\":\"at Foo.bar\tline 3\",\"password\":\"hunter2\"}")

	t.Run("filter reads the fields and leaves the output alone", func(t *testing.T) {
		rules := []*config.ProcessingRule{{Type: config.ExcludeAtMatch, Name: "filter", OTTL: `attributes["password"] == "hunter2"`}}
		require.NoError(t, CompileProcessingRules(rules))
		state := rules[0].OTTLProgram.NewContext(bytes.Clone(content))
		defer state.Release()
		matched, err := rules[0].OTTLProgram.Evaluate(state)
		require.NoError(t, err)
		require.True(t, matched)
		require.Equal(t, content, state.Content())
	})

	t.Run("mask applies and writes valid JSON", func(t *testing.T) {
		statement, err := compileOTTLMaskStatement(`set(attributes["password"], "***")`)
		require.NoError(t, err)
		input := bytes.Clone(content)
		c := AcquireOTTLContext(input)
		defer ReleaseOTTLContext(c)
		changed, err := c.ApplyMask(context.Background(), statement)
		require.NoError(t, err)
		require.True(t, changed)
		require.Equal(t, `{"msg":"at Foo.bar\tline 3","password":"***"}`, string(c.Content()))
		require.True(t, json.Valid(c.Content()))
		require.Equal(t, content, input, "the message bytes are never rewritten in place")
	})

	t.Run("plain text skips the repair", func(t *testing.T) {
		c := AcquireOTTLContext([]byte("plain\ttext"))
		defer ReleaseOTTLContext(c)
		_, err := c.attributes()
		require.ErrorIs(t, err, config.ErrOTTLNotJSON)
		require.Empty(t, c.repaired)
	})
}
