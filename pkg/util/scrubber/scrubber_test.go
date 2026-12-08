// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package scrubber

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewWithDefaults(t *testing.T) {
	scrubber := NewWithDefaults()
	scrubberEmpty := New()
	AddDefaultReplacers(scrubberEmpty)

	assert.NotZero(t, len(scrubber.singleLineReplacers))
	assert.NotZero(t, len(scrubber.multiLineReplacers))
	assert.Equal(t, len(scrubberEmpty.singleLineReplacers), len(scrubber.singleLineReplacers))
	assert.Equal(t, len(scrubberEmpty.multiLineReplacers), len(scrubber.multiLineReplacers))
}

func TestLastUpdated(t *testing.T) {
	scrubber := NewWithDefaults()
	for _, replacer := range scrubber.singleLineReplacers {
		assert.NotNil(t, replacer.LastUpdated, "single line replacer has no LastUpdated: %v", replacer)
	}
	for _, replacer := range scrubber.multiLineReplacers {
		assert.NotNil(t, replacer.LastUpdated, "multi line replacer has no LastUpdated: %v", replacer)
	}
}

func TestRepl(t *testing.T) {
	scrubber := New()
	scrubber.AddReplacer(SingleLine, Replacer{
		Regex: regexp.MustCompile("foo"),
		Repl:  []byte("bar"),
	})
	res, err := scrubber.ScrubBytes([]byte("dog food"))
	require.NoError(t, err)
	require.Equal(t, "dog bard", string(res))
}

func TestReplFunc(t *testing.T) {
	scrubber := New()
	scrubber.AddReplacer(SingleLine, Replacer{
		Regex: regexp.MustCompile("foo"),
		ReplFunc: func(match []byte) []byte {
			return []byte(strings.ToUpper(string(match)))
		},
	})
	res, err := scrubber.ScrubBytes([]byte("dog food"))
	require.NoError(t, err)
	require.Equal(t, "dog FOOd", string(res))
}

func TestSkipComments(t *testing.T) {
	scrubber := New()
	scrubber.AddReplacer(SingleLine, Replacer{
		Regex: regexp.MustCompile("foo"),
		Repl:  []byte("bar"),
	})
	scrubber.AddReplacer(MultiLine, Replacer{
		Regex: regexp.MustCompile("with bar\n\n\nanother"),
		Repl:  []byte("..."),
	})
	res, err := scrubber.ScrubBytes([]byte("a line with foo\n\n  \n  # a comment with foo\nanother line"))
	require.NoError(t, err)
	require.Equal(t, "a line ... line", string(res))
}

func TestCleanFile(t *testing.T) {
	dir := t.TempDir()
	filename := filepath.Join(dir, "test.yml")
	os.WriteFile(filename, []byte("a line with foo\n\na line with bar"), 0666)

	scrubber := New()
	scrubber.AddReplacer(SingleLine, Replacer{
		Regex: regexp.MustCompile("foo"),
		Repl:  []byte("bar"),
	})
	res, err := scrubber.ScrubFile(filename)
	require.NoError(t, err)
	require.Equal(t, "a line with bar\n\na line with bar", string(res))
}

func TestScrubLine(t *testing.T) {
	scrubber := New()
	scrubber.AddReplacer(SingleLine, Replacer{
		Regex: regexp.MustCompile(`([A-Za-z][A-Za-z0-9+-.]+\:\/\/|\b)([^\:]+)\:([^\s]+)\@`),
		Repl:  []byte(`$1$2:********@`),
	})
	// this replacer should not be used on URLs!
	scrubber.AddReplacer(MultiLine, Replacer{
		Regex: regexp.MustCompile(".*"),
		Repl:  []byte("UHOH"),
	})
	res := scrubber.ScrubLine("https://foo:bar@example.com")
	require.Equal(t, "https://foo:********@example.com", res)
}

func TestScrubLineDelaFallback(t *testing.T) {
	tests := map[string]struct {
		input string
		want  string
	}{
		"basic": {
			input: "DELA[org-uuid, aws, fallback=supersecret]",
			want:  "DELA[org-uuid, aws, fallback=********]",
		},
		"case and spacing": {
			input: "DELA[org-uuid, aws, FALLBACK = supersecret ]",
			want:  "DELA[org-uuid, aws, FALLBACK = ********]",
		},
		"before region": {
			input: "DELA[org-uuid, aws, fallback=supersecret, region=us-east-1]",
			want:  "DELA[org-uuid, aws, fallback=********, region=us-east-1]",
		},
		"malformed": {
			input: "DELA[org-uuid, aws, fallback=supersecret",
			want:  "DELA[org-uuid, aws, fallback=********",
		},
		"punctuation": {
			input: "DELA[org-uuid, aws, fallback=s3cr.et/with:punctuation]",
			want:  "DELA[org-uuid, aws, fallback=********]",
		},
		"duplicate fallback": {
			input: "DELA[org-uuid, aws, fallback=firstsecret, fallback=secondsecret]",
			want:  "DELA[org-uuid, aws, fallback=********, fallback=********]",
		},
		"padded fallback": {
			input: "DELA[org-uuid, aws, fallback=c2VjcmV0==]",
			want:  "DELA[org-uuid, aws, fallback=********]",
		},
		"unrelated fallback": {
			input: "fallback=not-a-dela-secret",
			want:  "fallback=not-a-dela-secret",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, ScrubLine(test.input))
		})
	}
}

func TestScrubBig(t *testing.T) {
	scrubber := New()
	content := bytes.Repeat([]byte("a"), 1000000)

	_, err := scrubber.ScrubBytes(content)
	require.NoError(t, err)
}

// TestENCTextScrubbing tests that ENC[] patterns are preserved when the flag is enabled
func TestENCTextScrubbing(t *testing.T) {
	scrubber := NewWithDefaults()
	scrubber.SetPreserveENC(true)

	testCases := []struct {
		name     string
		input    string
		expected string
	}{
		{"api_key with ENC", "api_key=ENC[secret]", "api_key=ENC[secret]"},
		{"api_key regular", "api_key=aaaaaaaaaaaaaaaaaaaaaaaaaabbbbb", "api_key=****************************bbbb"},
		{"password with ENC", "password=ENC[secret]", "password=ENC[secret]"},
		{"password regular", "password=apassword", "password=********"},

		{"token YAML ENC", "auth_token: ENC[yaml_token]", "auth_token: ENC[yaml_token]"},
		{"token regular", "auth_token: plain_token_value", "auth_token: \"********\""},

		{"empty ENC", "api_key: ENC[]", "api_key: ENC[]"},
		{"whitespace ENC", "password:   ENC[key]  ", "password:   ENC[key]  "},
		{"invalid ENC", "password: ENC[incomplete", "password: \"********\""},
		{"multiple mixed", "api_key: ENC[valid] password: plain_secret", "api_key: ENC[valid] password: \"********\""},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := scrubber.ScrubBytes([]byte(tc.input))
			require.NoError(t, err)
			assert.Equal(t, tc.expected, string(result))
		})
	}
}

// TestENCPreservationDisabled tests that ENC[] patterns are scrubbed when flag is disabled (default)
func TestENCPreservationDisabled(t *testing.T) {
	scrubber := NewWithDefaults()
	// Don't call SetPreserveENC - defaults to false

	testCases := []struct {
		name  string
		input string
	}{
		{"password with ENC", "password=ENC[secret]"},
		{"password YAML with ENC", "password: ENC[secret]"},
		{"token YAML ENC", "auth_token: ENC[yaml_token]"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := scrubber.ScrubBytes([]byte(tc.input))
			require.NoError(t, err)

			// Verify ENC[] was scrubbed
			assert.NotContains(t, string(result), "ENC[", "ENC[] should be scrubbed when preservation is disabled")
			assert.Contains(t, string(result), "********", "Should be replaced with asterisks")
		})
	}
}

// TestYAMLScrubberSimpleENC tests YAML scrubber with simple ENC[] values
func TestYAMLScrubberSimpleENC(t *testing.T) {
	scrubber := NewWithDefaults()
	scrubber.SetPreserveENC(true)

	testCases := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "simple ENC value",
			input:    "password: ENC[my_secret]",
			expected: "password: ENC[my_secret]",
		},
		{
			name:     "plain password",
			input:    "password: plain_secret",
			expected: "password: \"********\"",
		},
		{
			name:     "api_key with ENC",
			input:    "api_key: ENC[line_secret]",
			expected: "api_key: ENC[line_secret]",
		},
		{
			name:     "password with ENC",
			input:    "password: ENC[line_pass]",
			expected: "password: ENC[line_pass]",
		},
		{
			name:     "token with ENC",
			input:    "token: ENC[line_token]",
			expected: "token: ENC[line_token]",
		},
		{
			name:     "token plain",
			input:    "token: plain_secret",
			expected: "token: \"********\"",
		},
		{
			name:     "password plain",
			input:    "password: plain_pass",
			expected: "password: \"********\"",
		},
		{
			name:     "URL with ENC password",
			input:    "https://user:ENC[url_pass]@host",
			expected: "https://user:ENC[url_pass]@host",
		},
		{
			name:     "URL with plain password",
			input:    "https://user:secret123@host",
			expected: "https://user:********@host",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := scrubber.ScrubYaml([]byte(tc.input))
			require.NoError(t, err)
			assert.Equal(t, tc.expected, string(result))
		})
	}
}

// TestComplexYAMLStructureWithByteScrubber tests byte scrubber on complex YAML structure
func TestComplexYAMLStructureWithByteScrubber(t *testing.T) {
	scrubber := NewWithDefaults()

	input := `instances:
- password: ["ENC[test]", "secret1", "secret2"]`

	result, err := scrubber.ScrubBytes([]byte(input))
	require.NoError(t, err)

	assert.Equal(t, `instances:
- password: "********"`, string(result))
}

func TestIsEncRejectsMultipleTokensOrEmbeddedSecrets(t *testing.T) {
	assert.True(t, IsEnc("ENC[my_secret]"))
	assert.True(t, IsEnc("  ENC[my_secret] \t"))
	assert.True(t, IsEnc("ENC[]"))
	assert.False(t, IsEnc("ENC[first] api_key=0123456789abcdef0123456789abcdef ENC[second]"))
	assert.False(t, IsEnc("ENC[first] trailing]"))

	s := NewWithDefaults()
	secret := "0123456789abcdef0123456789abcdef"
	var obj interface{} = map[string]interface{}{
		"note": "ENC[first] api_key=" + secret + " ENC[second]",
	}
	s.ScrubDataObj(&obj)
	scrubbed := obj.(map[string]interface{})["note"].(string)
	assert.NotContains(t, scrubbed, secret)
}

func TestScrubDataObjNestedMixedMaps(t *testing.T) {
	s := NewWithDefaults()
	secret := "0123456789abcdef0123456789abcdef"

	var ifaceOuter interface{} = map[interface{}]interface{}{
		"outer": map[string]interface{}{
			"api_key": secret,
		},
	}
	s.ScrubDataObj(&ifaceOuter)
	assert.NotContains(t, ifaceOuter.(map[interface{}]interface{})["outer"].(map[string]interface{})["api_key"], secret)

	var strOuter interface{} = map[string]interface{}{
		"outer": map[interface{}]interface{}{
			"api_key": secret,
		},
	}
	s.ScrubDataObj(&strOuter)
	assert.NotContains(t, strOuter.(map[string]interface{})["outer"].(map[interface{}]interface{})["api_key"], secret)
}

func TestScrubJSONScrubsKeySecretsAndMultipleENC(t *testing.T) {
	s := NewWithDefaults()
	secret := "0123456789abcdef0123456789abcdef"

	keyInput := []byte(`{"` + secret + `": "normal_value", "https://user:supersecret@example.com": "ok"}`)
	out, err := s.ScrubJSON(keyInput)
	require.NoError(t, err)
	assert.True(t, json.Valid(out), "ScrubJSON output must remain valid JSON: %s", string(out))
	assert.NotContains(t, string(out), secret)
	assert.NotContains(t, string(out), "supersecret")

	// Regression test: text replacers matching inside a JSON key must not corrupt JSON syntax.
	delimInput := []byte(`{"scanning_rules pattern: example":"ok"}`)
	out, err = s.ScrubJSON(delimInput)
	require.NoError(t, err)
	assert.True(t, json.Valid(out), "ScrubJSON output must remain valid JSON: %s", string(out))
	assert.NotContains(t, string(out), "example")

	encInput := []byte(`{"note": "ENC[first] api_key=` + secret + ` ENC[second]"}`)
	out, err = s.ScrubJSON(encInput)
	require.NoError(t, err)
	assert.True(t, json.Valid(out), "ScrubJSON output must remain valid JSON: %s", string(out))
	assert.NotContains(t, string(out), secret)
}

func TestScrubbedMapKeyCollisionsPreserved(t *testing.T) {
	s := NewWithDefaults()

	input := []byte(`{
		"https://user:********@example.com": "existing",
		"https://user:one@example.com": "first",
		"https://user:two@example.com": "second"
	}`)
	out, err := s.ScrubJSON(input)
	require.NoError(t, err)
	require.True(t, json.Valid(out), "ScrubJSON output must remain valid JSON: %s", string(out))
	assert.NotContains(t, string(out), "one")
	assert.NotContains(t, string(out), "two")

	var decoded map[string]string
	require.NoError(t, json.Unmarshal(out, &decoded))
	assert.Equal(t, map[string]string{
		"https://user:********@example.com":   "existing",
		"https://user:********@example.com_1": "first",
		"https://user:********@example.com_2": "second",
	}, decoded)

	var hashObj interface{} = map[interface{}]interface{}{
		"https://user:********@example.com": "existing",
		"https://user:one@example.com":      "first",
		"https://user:two@example.com":      "second",
	}
	s.ScrubDataObj(&hashObj)
	assert.Equal(t, map[interface{}]interface{}{
		"https://user:********@example.com":   "existing",
		"https://user:********@example.com_1": "first",
		"https://user:********@example.com_2": "second",
	}, hashObj)
}
