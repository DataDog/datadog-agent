// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package scrubber

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.yaml.in/yaml/v3"
)

func TestScrubDataObj(t *testing.T) {
	testCases := []struct {
		name     string
		input    interface{}
		expected interface{}
	}{
		{
			name: "Scrub sensitive info from map",
			input: map[string]interface{}{
				"password": "password123",
				"username": "user1",
			},
			expected: map[string]interface{}{
				"password": "********",
				"username": "user1",
			},
		},
		{
			name: "SNMPConfig",
			input: map[string]interface{}{
				"community_string": "password123",
				"authKey":          "password",
				"authkey":          "password",
				"privKey":          "password",
				"privkey":          "password",
			},
			expected: map[string]interface{}{
				"community_string": "********",
				"authKey":          "********",
				"authkey":          "********",
				"privKey":          "********",
				"privkey":          "********",
			},
		},
		{
			name: "DataSecurityScanningRules",
			input: map[string]interface{}{
				"scanning_rules": []interface{}{
					map[string]interface{}{
						"id":                     "rule-1",
						"license":                "proprietary",
						"pattern":                `(\d+)`,
						"pattern_capture_groups": []interface{}{"1"},
						"proximity_keywords":     map[string]interface{}{"included_keywords": []interface{}{"card"}},
						"validator":              map[string]interface{}{"type": "LuhnChecksum"},
					},
				},
				"task_id": "task-1",
			},
			expected: map[string]interface{}{
				"scanning_rules": []interface{}{
					map[string]interface{}{
						"id":                     "rule-1",
						"license":                "proprietary",
						"pattern":                "********",
						"pattern_capture_groups": "********",
						"proximity_keywords":     "********",
						"validator":              "********",
					},
				},
				"task_id": "task-1",
			},
		},
		{
			name: "Scrub sensitive info from nested map",
			input: map[string]interface{}{
				"user": map[string]interface{}{
					"password": "password123",
					"email":    "user@example.com",
				},
			},
			expected: map[string]interface{}{
				"user": map[string]interface{}{
					"password": "********",
					"email":    "user@example.com",
				},
			},
		},
		{
			name:     "No sensitive info to scrub",
			input:    "Just a regular string.",
			expected: "Just a regular string.",
		},
		{
			name:     "Empty string",
			input:    "",
			expected: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ScrubDataObj(&tc.input)
			assert.Equal(t, tc.expected, tc.input)
		})
	}
}

func TestScrubYamlPreserveStructure(t *testing.T) {
	input := []byte(`# a comment that is intentionally omitted
second: 2
first: "keeps its style"
unknown_setting:
  nested: untouched
endpoints:
  "https://user:url-secret@example.com": enabled
additional_endpoints:
  https://user:endpoint-url-secret@example.com:
    - endpoint-secret
network_devices:
  snmp_traps:
    community_strings:
      - public-community-secret
      - private-community-secret
api_key: short-secret
!!binary YXBpX2tleQ==: binary-key-secret
"auth_token": |
  multiline-secret
secret_backend: ENC[leave-me-alone]
`)

	cleaned, _, err := ScrubYamlPreserveStructure(input)
	require.NoError(t, err)

	result := string(cleaned)
	assert.Less(t, strings.Index(result, "second:"), strings.Index(result, "first:"), "mapping order should be preserved")
	assert.Contains(t, result, `first: "keeps its style"`)
	assert.Contains(t, result, "unknown_setting:\n  nested: untouched")
	assert.NotContains(t, result, "short-secret")
	assert.NotContains(t, result, "binary-key-secret")
	assert.NotContains(t, result, "multiline-secret")
	assert.NotContains(t, result, "url-secret")
	assert.NotContains(t, result, "endpoint-secret")
	assert.NotContains(t, result, "endpoint-url-secret")
	assert.NotContains(t, result, "public-community-secret")
	assert.NotContains(t, result, "private-community-secret")
	assert.Contains(t, result, "ENC[leave-me-alone]")
	assert.NotContains(t, result, "a comment that is intentionally omitted")

	var parsed interface{}
	require.NoError(t, yaml.Unmarshal(cleaned, &parsed))
}

func TestScrubYamlPreserveStructureRejectsInvalidYAML(t *testing.T) {
	for name, input := range map[string]string{
		"invalid":            "api_key: [unterminated",
		"duplicate key":      "api_key: first\napi_key: second\n",
		"multiple documents": "first: document\n---\nsecond: document\n",
		"alias":              "value: &value secret\nauth_token: *value\n",
	} {
		t.Run(name, func(t *testing.T) {
			cleaned, secrets, err := ScrubYamlPreserveStructure([]byte(input))
			assert.Error(t, err)
			assert.Nil(t, cleaned)
			assert.Nil(t, secrets)
		})
	}
}

func TestScrubYamlPreserveStructureRejectsAliasesBeforeDecoding(t *testing.T) {
	for name, input := range map[string]string{
		"invalid scalar": "value: !!int invalid\nanchor: &anchor secret\npassword: *anchor\n",
		"mapping key":    "anchor: &anchor secret\n? *anchor\n: value\n",
		"recursive":      "password: &password {nested: *password}\n",
	} {
		t.Run(name, func(t *testing.T) {
			cleaned, secrets, err := ScrubYamlPreserveStructure([]byte(input))
			require.EqualError(t, err, "YAML aliases are not supported")
			assert.Nil(t, cleaned)
			assert.Nil(t, secrets)
		})
	}
}

func TestScrubYamlPreserveStructureCommentOnly(t *testing.T) {
	cleaned, _, err := ScrubYamlPreserveStructure([]byte("# comment\n\n"))
	require.NoError(t, err)
	assert.Empty(t, cleaned)
}

// Scrubs an api_key embedded in an additional_endpoints JSON-string value via the value-content pass.
func TestScrubDataObj_AdditionalEndpoints(t *testing.T) {
	layer := interface{}(map[string]interface{}{
		"additional_endpoints": `{"https://metrics.agent.datadoghq.com":["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"]}`,
		"api_key":              "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		"hostname":             "test-host",
		"site":                 "datadoghq.com",
	})
	ScrubDataObj(&layer)

	out := layer.(map[string]interface{})
	assert.Equal(t, "****************************bbbb", out["api_key"])
	assert.Equal(t,
		`{"https://metrics.agent.datadoghq.com":["****************************aaaa"]}`,
		out["additional_endpoints"])
	assert.Equal(t, "test-host", out["hostname"])
	assert.Equal(t, "datadoghq.com", out["site"])
}

// Scrubs api_keys held as scalar string elements in a list (structured YAML
// shape for additional_endpoints).
func TestScrubDataObj_StringElementsInList(t *testing.T) {
	layer := interface{}(map[string]interface{}{
		"additional_endpoints": map[string]interface{}{
			"https://metrics.agent.datadoghq.com": []interface{}{
				"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			},
		},
	})
	ScrubDataObj(&layer)

	endpoints := layer.(map[string]interface{})["additional_endpoints"].(map[string]interface{})
	list := endpoints["https://metrics.agent.datadoghq.com"].([]interface{})
	assert.Equal(t, "********", list[0])
	assert.Equal(t, "********", list[1])
}

func TestScrubDataObj_DelegatedAuthFallbackAPIKeys(t *testing.T) {
	layer := interface{}(map[string]interface{}{
		"delegated_auth": map[string]interface{}{
			"fallback_api_keys": map[string]interface{}{
				"00000000-0000-0000-0000-000000000001": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			},
		},
	})
	ScrubDataObj(&layer)

	delegatedAuth := layer.(map[string]interface{})["delegated_auth"].(map[string]interface{})
	assert.Equal(t, "********", delegatedAuth["fallback_api_keys"])
}

// Single-line replacers must apply per-line so regexes like Bearer's [^*]+
// can't consume the following lines of a multi-line string leaf.
func TestScrubDataObj_MultiLineStringDoesNotBleed(t *testing.T) {
	layer := interface{}(map[string]interface{}{
		"some_field": "prefix line\nBearer abc\nsuffix line",
	})
	ScrubDataObj(&layer)
	assert.Equal(t,
		"prefix line\nBearer ********\nsuffix line",
		layer.(map[string]interface{})["some_field"])
}

// Scrubs a scalar string root via the value-content pass.
func TestScrubDataObj_StringRoot(t *testing.T) {
	root := interface{}("api_key=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	ScrubDataObj(&root)
	assert.Equal(t, "api_key=****************************aaaa", root)
}

func TestScrubDataObj_TwoPassAlignment(t *testing.T) {
	testCases := []struct {
		name     string
		input    interface{}
		expected interface{}
	}{
		{
			name: "ENC[] value is left alone",
			input: map[string]interface{}{
				"some_field": "ENC[supersecret]",
			},
			expected: map[string]interface{}{
				"some_field": "ENC[supersecret]",
			},
		},
		{
			name: "non-secret string is not mutated",
			input: map[string]interface{}{
				"description": "this is a perfectly normal description value",
			},
			expected: map[string]interface{}{
				"description": "this is a perfectly normal description value",
			},
		},
		{
			name: "key-name pass still wins when both could match",
			input: map[string]interface{}{
				"password": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			},
			expected: map[string]interface{}{
				"password": "********",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ScrubDataObj(&tc.input)
			assert.Equal(t, tc.expected, tc.input)
		})
	}
}

func TestConfigScrubbedValidYaml(t *testing.T) {
	wd, _ := os.Getwd()

	inputConf := filepath.Join(wd, "test", "conf.yaml")
	inputConfData, err := os.ReadFile(inputConf)
	require.NoError(t, err)

	outputConf := filepath.Join(wd, "test", "conf_scrubbed.yaml")
	outputConfData, err := os.ReadFile(outputConf)
	require.NoError(t, err)

	cleaned, err := ScrubBytes([]byte(inputConfData))
	require.NoError(t, err)

	// First test that the a scrubbed yaml is still a valid yaml
	var out interface{}
	err = yaml.Unmarshal(cleaned, &out)
	assert.NoError(t, err, "Could not load YAML configuration after being scrubbed")

	// We replace windows line break by linux so the tests pass on every OS
	trimmedOutput := strings.TrimSpace(strings.ReplaceAll(string(outputConfData), "\r\n", "\n"))
	trimmedCleaned := strings.TrimSpace(strings.ReplaceAll(string(cleaned), "\r\n", "\n"))

	assert.Equal(t, trimmedOutput, trimmedCleaned)
}

func TestConfigScrubbedYamlWithENC(t *testing.T) {
	wd, _ := os.Getwd()

	inputConf := filepath.Join(wd, "test", "conf_enc.yaml")
	inputConfData, err := os.ReadFile(inputConf)
	require.NoError(t, err)

	outputConf := filepath.Join(wd, "test", "conf_enc_scrubbed.yaml")
	outputConfData, err := os.ReadFile(outputConf)
	require.NoError(t, err)

	// Create scrubber with ENC preservation enabled
	scrubber := NewWithDefaults()
	scrubber.SetPreserveENC(true)
	cleaned, err := scrubber.ScrubBytes([]byte(inputConfData))
	require.NoError(t, err)

	// First test that the a scrubbed yaml is still a valid yaml
	var out interface{}
	err = yaml.Unmarshal(cleaned, &out)
	assert.NoError(t, err, "Could not load YAML configuration after being scrubbed")

	// We replace windows line break by linux so the tests pass on every OS
	trimmedOutput := strings.TrimSpace(strings.ReplaceAll(string(outputConfData), "\r\n", "\n"))
	trimmedCleaned := strings.TrimSpace(strings.ReplaceAll(string(cleaned), "\r\n", "\n"))

	assert.Equal(t, trimmedOutput, trimmedCleaned)
}

func TestConfigScrubbedYaml(t *testing.T) {
	wd, _ := os.Getwd()

	inputConf := filepath.Join(wd, "test", "conf_multiline.yaml")
	inputConfData, err := os.ReadFile(inputConf)
	require.NoError(t, err)

	outputConf := filepath.Join(wd, "test", "conf_multiline_scrubbed.yaml")
	outputConfData, err := os.ReadFile(outputConf)
	require.NoError(t, err)

	cleaned, err := ScrubYaml([]byte(inputConfData))
	require.NoError(t, err)

	// First test that the a scrubbed yaml is still a valid yaml
	var out interface{}
	err = yaml.Unmarshal(cleaned, &out)
	assert.NoError(t, err, "Could not load YAML configuration after being scrubbed")

	// We replace windows line break by linux so the tests pass on every OS
	trimmedOutput := strings.TrimSpace(strings.ReplaceAll(string(outputConfData), "\r\n", "\n"))
	trimmedCleaned := strings.TrimSpace(strings.ReplaceAll(string(cleaned), "\r\n", "\n"))

	assert.Equal(t, trimmedOutput, trimmedCleaned)
}

func TestAdditionalEndpointsScrub(t *testing.T) {
	t.Run("URL-keyed map: opaque API keys are scrubbed", func(t *testing.T) {
		input := `additional_endpoints:
  "https://mydomain.datadoghq.com":
    - apikey2
    - apikey3
  "https://mydomain.datadoghq.eu":
    - apikey4
`
		expected := `additional_endpoints:
  "https://mydomain.datadoghq.com":
    - "********"
    - "********"
  "https://mydomain.datadoghq.eu":
    - "********"
`
		scrubbed, err := ScrubYamlString(input)
		require.NoError(t, err)
		require.YAMLEq(t, expected, scrubbed)
	})

	t.Run("URL-keyed map: URL keys themselves are preserved", func(t *testing.T) {
		input := `additional_endpoints:
  "https://mydomain.datadoghq.com":
    - secret
`
		scrubbed, err := ScrubYamlString(input)
		require.NoError(t, err)
		assert.Contains(t, scrubbed, "https://mydomain.datadoghq.com")
	})

	t.Run("URL-keyed map: siblings are untouched", func(t *testing.T) {
		input := `site: datadoghq.com
additional_endpoints:
  "https://mydomain.datadoghq.com":
    - apikey2
`
		scrubbed, err := ScrubYamlString(input)
		require.NoError(t, err)
		assert.Contains(t, scrubbed, "site: datadoghq.com")
	})

	t.Run("URL-keyed map: DELA fallback is fully scrubbed", func(t *testing.T) {
		input := `additional_endpoints:
  "https://mydomain.datadoghq.com":
    - DELA[org-uuid, aws, fallback=supersecretXYZ]
`
		scrubbed, err := ScrubYamlString(input)
		require.NoError(t, err)
		assert.NotContains(t, scrubbed, "supersecretXYZ")
		assert.NotContains(t, scrubbed, "XYZ")
	})

	t.Run("URL-keyed map: ENC placeholders are preserved", func(t *testing.T) {
		input := `additional_endpoints:
  "https://mydomain.datadoghq.com":
    - ENC[my_secret_key]
    - apikey3
`
		expected := `additional_endpoints:
  "https://mydomain.datadoghq.com":
    - ENC[my_secret_key]
    - "********"
`
		scrubbed, err := ScrubYamlString(input)
		require.NoError(t, err)
		require.YAMLEq(t, expected, scrubbed)
	})

	t.Run("list-of-endpoint-structs: only api_key is scrubbed", func(t *testing.T) {
		// This is the format used by logs_config.additional_endpoints and other
		// bindEnvAndSetLogsConfigKeys-prefixed bindings.
		input := `logs_config:
  additional_endpoints:
    - api_key: aaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb
      host: agent-http-intake.logs.datadoghq.com
      port: 443
      use_ssl: true
      path_prefix: /v1
    - api_key: cccccccccccccccccccccccccccccccc
      host: backup-intake.logs.datadoghq.eu
      port: 10516
      use_ssl: false
`
		scrubbed, err := ScrubYamlString(input)
		require.NoError(t, err)
		// API keys should be scrubbed
		assert.NotContains(t, scrubbed, "aaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb")
		assert.NotContains(t, scrubbed, "cccccccccccccccccccccccccccccccc")
		// Non-sensitive fields must be preserved
		assert.Contains(t, scrubbed, "agent-http-intake.logs.datadoghq.com")
		assert.Contains(t, scrubbed, "backup-intake.logs.datadoghq.eu")
		assert.Contains(t, scrubbed, "443")
		assert.Contains(t, scrubbed, "10516")
		assert.Contains(t, scrubbed, "/v1")
	})

	t.Run("list-of-endpoint-structs: DELA fallback is fully scrubbed", func(t *testing.T) {
		input := `logs_config:
  additional_endpoints:
    - api_key: DELA[org-uuid, aws, fallback=supersecretXYZ]
      host: agent-http-intake.logs.datadoghq.com
`
		scrubbed, err := ScrubYamlString(input)
		require.NoError(t, err)
		assert.NotContains(t, scrubbed, "supersecretXYZ")
		assert.NotContains(t, scrubbed, "XYZ")
	})

	t.Run("map-of-endpoint-structs: orchestrator additional_endpoints scrubbed", func(t *testing.T) {
		// The orchestrator leaf key differs from additional_endpoints; the matcher must
		// cover it so flare scrubs both static keys and DELA fallbacks.
		input := `orchestrator_explorer:
  orchestrator_additional_endpoints:
    https://app.datadoghq.com:
      - aaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb
      - apikey2
      - DELA[org-uuid, aws, fallback=supersecretXYZ]
`
		scrubbed, err := ScrubYamlString(input)
		require.NoError(t, err)
		assert.NotContains(t, scrubbed, "aaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb")
		assert.NotContains(t, scrubbed, "apikey2")
		assert.NotContains(t, scrubbed, "supersecretXYZ")
	})

	// The same list-of-endpoint-structs shape sits under deeply nested security keys;
	// the leaf-key matcher must cover them too.
	t.Run("list-of-endpoint-structs: security keys scrub DELA fallback", func(t *testing.T) {
		input := `compliance_config:
  endpoints:
    additional_endpoints:
      - api_key: DELA[org-uuid, aws, fallback=supersecretXYZ]
        host: agent-http-intake.logs.datadoghq.com
runtime_security_config:
  activity_dump:
    remote_storage:
      endpoints:
        additional_endpoints:
          - api_key: DELA[org-uuid, aws, fallback=othersecretABC]
            host: agent-http-intake.logs.datadoghq.com
`
		scrubbed, err := ScrubYamlString(input)
		require.NoError(t, err)
		assert.NotContains(t, scrubbed, "supersecretXYZ")
		assert.NotContains(t, scrubbed, "othersecretABC")
		assert.Contains(t, scrubbed, "agent-http-intake.logs.datadoghq.com")
	})
}

func TestPrivateActionRunnerCredentialValuesScrub(t *testing.T) {
	// Case variants coexist to ensure every original key is updated. Non-string
	// keys in the second section exercise map[interface{}]interface{} as well.
	input := `private_action_runner:
  enabled: true
  credentials:
    values:
      production: {value: sensitive-value}
      placeholder: {value: 'ENC[credential]'}
      absent: {value: null}
    Values: sensitive-value
  Credentials:
    VALUES: {Production: {Value: sensitive-value}}
  CREDENTIALS: visible-value
Private_Action_Runner:
  1: visible-value
  Credentials:
    2: visible-value
    Values:
      3: sensitive-value
      Production: {Value: sensitive-value}
      entries: [sensitive-value, 'ENC[credential]', null]
    VALUES: sensitive-value
unrelated:
  values:
    production: visible-value
`

	scrubbed, err := ScrubYamlString(input)
	require.NoError(t, err)
	expected := strings.ReplaceAll(input, "sensitive-value", `"********"`)
	assert.YAMLEq(t, expected, scrubbed)
}

func TestEmptyYaml(t *testing.T) {
	cleaned, err := ScrubYaml(nil)
	require.NoError(t, err)
	assert.Equal(t, "", string(cleaned))

	cleaned, err = ScrubYaml([]byte(""))
	require.NoError(t, err)
	assert.Equal(t, "", string(cleaned))
}

func TestEmptyYamlString(t *testing.T) {
	cleaned, err := ScrubYamlString("")
	require.NoError(t, err)
	assert.Equal(t, "", string(cleaned))
}

func TestAddStrippedKeysExceptions(t *testing.T) {
	t.Run("single key", func(t *testing.T) {
		contents := `api_key: 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'`

		AddStrippedKeys([]string{"api_key"})

		scrubbed, err := ScrubYamlString(contents)
		require.Nil(t, err)
		require.YAMLEq(t, `api_key: '****************************aaaa'`, scrubbed)
	})

	t.Run("multiple keys", func(t *testing.T) {
		contents := `api_key: 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'
some_other_key: 'bbbb'
app_key: 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaacccc'
yet_another_key: 'dddd'`

		keys := []string{"api_key", "some_other_key", "app_key"}
		AddStrippedKeys(keys)

		// check that AddStrippedKeys didn't modify the parameter slice
		assert.Equal(t, []string{"api_key", "some_other_key", "app_key"}, keys)

		scrubbed, err := ScrubYamlString(contents)
		require.Nil(t, err)
		expected := `api_key: '****************************aaaa'
some_other_key: '********'
app_key: '************************************cccc'
yet_another_key: 'dddd'`
		require.YAMLEq(t, expected, scrubbed)
	})
}

func TestNewAPIKeyAndAuthPatterns(t *testing.T) {
	testCases := []struct {
		name     string
		input    interface{}
		expected interface{}
	}{
		{
			name: "API Key variations",
			input: map[string]interface{}{
				"APIKEY":  "secret123",
				"API_KEY": "secret456",
				"ApiKey":  "secret789",
				"Api_key": "secret012",
				"api-key": "secret345",
				"apikey":  "secret678",
			},
			expected: map[string]interface{}{
				"APIKEY":  "*******23",
				"API_KEY": "*******56",
				"ApiKey":  "*******89",
				"Api_key": "*******12",
				"api-key": "*******45",
				"apikey":  "*******78",
			},
		},
		{
			name: "Authority and Authorization",
			input: map[string]interface{}{
				"Authority":     "auth123",
				"Authorization": "auth456",
				"authority":     "auth789",
				"authorization": "auth012",
			},
			expected: map[string]interface{}{
				"Authority":     "********",
				"Authorization": "********",
				"authority":     "********",
				"authorization": "********",
			},
		},
		{
			name: "HTTP Header API Keys - X- prefix",
			input: map[string]interface{}{
				"X-API-KEY":              "key123",
				"X-API-Key":              "key456",
				"X-Api-Key":              "key789",
				"X-Auth":                 "auth123",
				"X-Auth-Token":           "token456",
				"X-DreamFactory-Api-Key": "dreamkey789",
				"X-LZ-API-Key":           "lzkey012",
				"X-Rundeck-Auth-Token":   "rundeck345",
				"X-Stratum-Auth":         "stratum678",
				"X-SunGard-IdP-API-Key":  "sungard901",
				"X-VTEX-API-AppKey":      "vtex234",
				"X-Octopus-ApiKey":       "octopus567",
				"x-api-key":              "lowercase890",
				"x-pm-partner-key":       "partner123",
				"x-rapidapi-key":         "rapid456",
				"x-functions-key":        "func789",
			},
			expected: map[string]interface{}{
				"X-API-KEY":              "********",
				"X-API-Key":              "********",
				"X-Api-Key":              "********",
				"X-Auth":                 "********",
				"X-Auth-Token":           "********",
				"X-DreamFactory-Api-Key": "********",
				"X-LZ-API-Key":           "********",
				"X-Rundeck-Auth-Token":   "********",
				"X-Stratum-Auth":         "********",
				"X-SunGard-IdP-API-Key":  "********",
				"X-VTEX-API-AppKey":      "********",
				"X-Octopus-ApiKey":       "********",
				"x-api-key":              "********",
				"x-pm-partner-key":       "********",
				"x-rapidapi-key":         "********",
				"x-functions-key":        "********",
			},
		},
		{
			name: "Specific API Keys and Auth Tokens",
			input: map[string]interface{}{
				"CMS-SVC-API-Key":   "cms123",
				"Sec-WebSocket-Key": "websocket456",
				"auth-tenantId":     "tenant789",
				"cainzapp-api-key":  "cainz012",
				"key":               "key345",
				"key1":              "key678",
				"LODAuth":           "lodauth901",
				"statuskey":         "status234",
			},
			expected: map[string]interface{}{
				"CMS-SVC-API-Key":   "********",
				"Sec-WebSocket-Key": "********",
				"auth-tenantId":     "********",
				"cainzapp-api-key":  "********",
				"key":               "key345", // Too generic - not scrubbed
				"key1":              "key678", // Too generic - not scrubbed
				"LODAuth":           "********",
				"statuskey":         "********",
			},
		},
		{
			name: "Mixed case sensitivity test",
			input: map[string]interface{}{
				"x-api-key": "lowercase123",
				"X-API-KEY": "uppercase456",
				"X-Api-Key": "mixedcase789",
				"x-auth":    "lowerauth012",
				"X-AUTH":    "upperauth345",
				"X-Auth":    "mixedauth678",
			},
			expected: map[string]interface{}{
				"x-api-key": "********",
				"X-API-KEY": "********",
				"X-Api-Key": "********",
				"x-auth":    "********",
				"X-AUTH":    "********",
				"X-Auth":    "********",
			},
		},
		{
			name: "Non-matching keys should not be scrubbed",
			input: map[string]interface{}{
				"regular_config":   "should_not_be_scrubbed",
				"some_other_value": "also_not_scrubbed",
				"normal_setting":   "keep_as_is",
				"database_host":    "localhost",
				"port":             "8080",
				"api_endpoint":     "https://api.example.com",
				"username":         "testuser",
				"email":            "test@example.com",
			},
			expected: map[string]interface{}{
				"regular_config":   "should_not_be_scrubbed",
				"some_other_value": "also_not_scrubbed",
				"normal_setting":   "keep_as_is",
				"database_host":    "localhost",
				"port":             "8080",
				"api_endpoint":     "https://api.example.com",
				"username":         "testuser",
				"email":            "test@example.com",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ScrubDataObj(&tc.input)
			assert.Equal(t, tc.expected, tc.input)
		})
	}
}

func TestScrubbingENC(t *testing.T) {
	t.Run("basic ENC handler preserved", func(t *testing.T) {
		result, err := ScrubYamlString(`api_key: ENC[my_secret]`)
		require.NoError(t, err)
		require.YAMLEq(t, `api_key: ENC[my_secret]`, result)
	})

	t.Run("ENC with whitespace preserved", func(t *testing.T) {
		result, err := ScrubYamlString(`api_key: "  ENC[key]	"`)
		require.NoError(t, err)
		require.YAMLEq(t, `api_key: "  ENC[key]	"`, result)
	})

	t.Run("empty ENC handler preserved", func(t *testing.T) {
		result, err := ScrubYamlString(`api_key: ENC[]`)
		require.NoError(t, err)
		require.YAMLEq(t, `api_key: ENC[]`, result)
	})

	t.Run("invalid ENC formats scrubbed", func(t *testing.T) {
		result, err := ScrubYamlString(`api_key: ENC[incomplete
password: ENC
token: [not_enc]`)
		require.NoError(t, err)
		// api_key: "ENC[incomplete" is 14 chars → 2 chars visible ("te")
		require.YAMLEq(t, `api_key: "************te"
password: "********"
token: "********"`, result)
	})

	t.Run("ENC in nested structure", func(t *testing.T) {
		input := interface{}(map[string]interface{}{
			"database": map[string]interface{}{
				"password": "ENC[db_pass]",
				"token":    "plain_token",
			},
		})
		expected := interface{}(map[string]interface{}{
			"database": map[string]interface{}{
				"password": "ENC[db_pass]",
				"token":    "********",
			},
		})
		ScrubDataObj(&input)
		assert.Equal(t, expected, input)
	})

	t.Run("ENC in array", func(t *testing.T) {
		input := interface{}(map[string]interface{}{
			"secrets": []interface{}{
				map[string]interface{}{
					"password": "ENC[secret1]",
				},
				map[string]interface{}{
					"password": "plain_secret",
				},
			},
		})
		expected := interface{}(map[string]interface{}{
			"secrets": []interface{}{
				map[string]interface{}{
					"password": "ENC[secret1]",
				},
				map[string]interface{}{
					"password": "********",
				},
			},
		})
		ScrubDataObj(&input)
		assert.Equal(t, expected, input)
	})
}

func TestAPIKeyScrubNonStandardLength(t *testing.T) {
	// Non-standard-length api_key values (e.g. from a secret manager) use the
	// dynamic formula: "secretmanagerresolvedkeyabcd" is 28 chars → 3 chars visible.
	result, err := ScrubYamlString(`api_key: secretmanagerresolvedkeyabcd`)
	require.NoError(t, err)
	require.YAMLEq(t, `api_key: "*************************bcd"`, result)
}

func TestComplexYAMLWithNewKeys(t *testing.T) {
	testCases := []struct {
		name     string
		input    interface{}
		expected interface{}
	}{
		{
			name: "Complex nested configuration with all new keys",
			input: map[string]interface{}{
				"api_config": map[string]interface{}{
					"endpoints": []interface{}{
						map[string]interface{}{
							"name":         "primary",
							"x-api-key":    "primary_key_123",
							"x-auth-token": "primary_token_456",
							"x-api-secret": "primary_secret_789",
						},
						map[string]interface{}{
							"name":                "secondary",
							"x-goog-api-key":      "google_key_abc",
							"x-consul-token":      "consul_token_def",
							"x-ibm-client-secret": "ibm_secret_ghi",
						},
					},
					"authentication": map[string]interface{}{
						"methods": []interface{}{
							"oauth",
							"api_key",
							"bearer",
						},
						"credentials": map[string]interface{}{
							"x-vault-token":           "vault_token_123",
							"x-datadog-monitor-token": "dd_monitor_456",
							"x-chalk-client-secret":   "chalk_secret_789",
							"private-token":           "private_token_abc",
							"kong-admin-token":        "kong_admin_def",
						},
					},
				},
				"services": map[string]interface{}{
					"database": map[string]interface{}{
						"connection": map[string]interface{}{
							"host": "localhost",
							"port": 5432,
							"credentials": map[string]interface{}{
								"username":       "dbuser",
								"password":       "dbpass123",
								"x-static-token": "static_token_xyz",
							},
						},
					},
					"cache": map[string]interface{}{
						"redis": map[string]interface{}{
							"auth": map[string]interface{}{
								"accesstoken":   "redis_access_123",
								"session_token": "redis_session_456",
								"cookie":        "redis_cookie_789",
							},
						},
					},
					"external_apis": []interface{}{
						map[string]interface{}{
							"name": "sonar",
							"config": map[string]interface{}{
								"x-sonar-passcode":    "sonar_passcode_123",
								"x-seel-api-key":      "seel_key_456",
								"x-vtex-api-apptoken": "vtex_apptoken_789",
							},
						},
						map[string]interface{}{
							"name": "monitoring",
							"config": map[string]interface{}{
								"x-vtex-api-appkey": "vtex_appkey_abc",
								"authority":         "monitoring_auth_def",
								"lodauth":           "lodauth_ghi",
							},
						},
					},
				},
				"security": map[string]interface{}{
					"headers": map[string]interface{}{
						"authorization": "auth_header_123",
						"cookie":        "session_cookie_456",
						"x-auth":        "custom_auth_789",
					},
				},
			},
			expected: map[string]interface{}{
				"api_config": map[string]interface{}{
					"endpoints": []interface{}{
						map[string]interface{}{
							"name":         "primary",
							"x-api-key":    "********",
							"x-auth-token": "********",
							"x-api-secret": "********",
						},
						map[string]interface{}{
							"name":                "secondary",
							"x-goog-api-key":      "********",
							"x-consul-token":      "********",
							"x-ibm-client-secret": "********",
						},
					},
					"authentication": map[string]interface{}{
						"methods": []interface{}{
							"oauth",
							"api_key",
							"bearer",
						},
						"credentials": map[string]interface{}{
							"x-vault-token":           "********",
							"x-datadog-monitor-token": "********",
							"x-chalk-client-secret":   "********",
							"private-token":           "********",
							"kong-admin-token":        "********",
						},
					},
				},
				"services": map[string]interface{}{
					"database": map[string]interface{}{
						"connection": map[string]interface{}{
							"host": "localhost",
							"port": 5432,
							"credentials": map[string]interface{}{
								"username":       "dbuser",
								"password":       "********",
								"x-static-token": "********",
							},
						},
					},
					"cache": map[string]interface{}{
						"redis": map[string]interface{}{
							"auth": map[string]interface{}{
								"accesstoken":   "********",
								"session_token": "********",
								"cookie":        "********",
							},
						},
					},
					"external_apis": []interface{}{
						map[string]interface{}{
							"name": "sonar",
							"config": map[string]interface{}{
								"x-sonar-passcode":    "********",
								"x-seel-api-key":      "********",
								"x-vtex-api-apptoken": "********",
							},
						},
						map[string]interface{}{
							"name": "monitoring",
							"config": map[string]interface{}{
								"x-vtex-api-appkey": "********",
								"authority":         "********",
								"lodauth":           "********",
							},
						},
					},
				},
				"security": map[string]interface{}{
					"headers": map[string]interface{}{
						"authorization": "********",
						"cookie":        "********",
						"x-auth":        "********",
					},
				},
			},
		},
		{
			name: "Deeply nested arrays and maps",
			input: map[string]interface{}{
				"level1": map[string]interface{}{
					"level2": []interface{}{
						map[string]interface{}{
							"level3": map[string]interface{}{
								"level4": []interface{}{
									map[string]interface{}{
										"x-api-key":    "deeply_nested_key_123",
										"x-auth-token": "deeply_nested_token_456",
										"normal_field": "should_not_be_scrubbed",
									},
									map[string]interface{}{
										"x-api-secret":         "deeply_nested_secret_789",
										"x-ibm-client-secret":  "deeply_nested_ibm_abc",
										"another_normal_field": "also_not_scrubbed",
									},
								},
							},
						},
						map[string]interface{}{
							"level3": map[string]interface{}{
								"level4": map[string]interface{}{
									"x-vault-token":           "another_deep_token_123",
									"x-datadog-monitor-token": "another_deep_dd_456",
									"regular_config":          "keep_as_is",
								},
							},
						},
					},
				},
			},
			expected: map[string]interface{}{
				"level1": map[string]interface{}{
					"level2": []interface{}{
						map[string]interface{}{
							"level3": map[string]interface{}{
								"level4": []interface{}{
									map[string]interface{}{
										"x-api-key":    "********",
										"x-auth-token": "********",
										"normal_field": "should_not_be_scrubbed",
									},
									map[string]interface{}{
										"x-api-secret":         "********",
										"x-ibm-client-secret":  "********",
										"another_normal_field": "also_not_scrubbed",
									},
								},
							},
						},
						map[string]interface{}{
							"level3": map[string]interface{}{
								"level4": map[string]interface{}{
									"x-vault-token":           "********",
									"x-datadog-monitor-token": "********",
									"regular_config":          "keep_as_is",
								},
							},
						},
					},
				},
			},
		},
		{
			name: "Mixed data types with new keys",
			input: map[string]interface{}{
				"string_values": map[string]interface{}{
					"x-api-key":     "string_key_123",
					"x-auth-token":  "string_token_456",
					"normal_string": "keep_this",
				},
				"numeric_values": map[string]interface{}{
					"port":           8080,
					"timeout":        30,
					"x-static-token": "numeric_token_789", // Still a string
				},
				"boolean_values": map[string]interface{}{
					"enabled":       true,
					"debug":         false,
					"x-vault-token": "boolean_token_abc", // Still a string
				},
				"null_values": map[string]interface{}{
					"optional_field":          nil,
					"x-datadog-monitor-token": "null_token_def", // Still a string
				},
			},
			expected: map[string]interface{}{
				"string_values": map[string]interface{}{
					"x-api-key":     "********",
					"x-auth-token":  "********",
					"normal_string": "keep_this",
				},
				"numeric_values": map[string]interface{}{
					"port":           8080,
					"timeout":        30,
					"x-static-token": "********",
				},
				"boolean_values": map[string]interface{}{
					"enabled":       true,
					"debug":         false,
					"x-vault-token": "********",
				},
				"null_values": map[string]interface{}{
					"optional_field":          nil,
					"x-datadog-monitor-token": "********",
				},
			},
		},
		{
			name: "Edge cases with empty and special values",
			input: map[string]interface{}{
				"empty_strings": map[string]interface{}{
					"x-api-key":    "",
					"x-auth-token": "",
					"normal_empty": "",
				},
				"whitespace_values": map[string]interface{}{
					"x-api-secret":        "   ",
					"x-ibm-client-secret": "\t\n",
					"normal_whitespace":   "   ",
				},
				"special_characters": map[string]interface{}{
					"x-chalk-client-secret": "!@#$%^&*()",
					"x-vault-token":         "token-with-dashes_and_underscores.123",
					"normal_special":        "!@#$%^&*()",
				},
			},
			expected: map[string]interface{}{
				"empty_strings": map[string]interface{}{
					"x-api-key":    "********",
					"x-auth-token": "********",
					"normal_empty": "",
				},
				"whitespace_values": map[string]interface{}{
					"x-api-secret":        "********",
					"x-ibm-client-secret": "********",
					"normal_whitespace":   "   ",
				},
				"special_characters": map[string]interface{}{
					"x-chalk-client-secret": "********",
					"x-vault-token":         "********",
					"normal_special":        "!@#$%^&*()",
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ScrubDataObj(&tc.input)
			assert.Equal(t, tc.expected, tc.input)
		})
	}
}

func TestYAMLStringScrubbingWithNewKeys(t *testing.T) {
	testCases := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name: "Complex YAML string with nested structures",
			input: `
api_config:
  primary_endpoint:
    url: "https://api.example.com"
    authentication:
      x-api-key: "primary_api_key_12345"
      x-auth-token: "primary_auth_token_67890"
      x-api-secret: "primary_api_secret_abcdef"

  secondary_endpoints:
    - name: "google"
      config:
        x-goog-api-key: "google_api_key_ghijk"
        x-consul-token: "consul_token_lmnop"
    - name: "ibm"
      config:
        x-ibm-client-secret: "ibm_client_secret_qrstu"
        x-chalk-client-secret: "chalk_client_secret_vwxyz"

services:
  database:
    connection:
      host: "localhost"
      port: 5432
      credentials:
        username: "dbuser"
        password: "dbpassword123"
        x-static-token: "static_token_12345"

  cache:
    redis:
      auth:
        accesstoken: "redis_access_token_67890"
        session_token: "redis_session_token_abcdef"
        cookie: "redis_cookie_ghijk"

  external_apis:
    - name: "sonar"
      config:
        x-sonar-passcode: "sonar_passcode_lmnop"
        x-seel-api-key: "seel_api_key_qrstu"
        x-vtex-api-apptoken: "vtex_app_token_vwxyz"
    - name: "monitoring"
      config:
        x-vtex-api-appkey: "vtex_app_key_12345"
        authority: "monitoring_authority_67890"
        lodauth: "lodauth_abcdef"

security:
  headers:
    authorization: "auth_header_67890"
    cookie: "session_cookie_abcdef"
    x-auth: "custom_auth_ghijk"
    private-token: "private_token_lmnop"
    kong-admin-token: "kong_admin_token_qrstu"

# Non-sensitive configuration
app_name: "my_application"
version: "1.0.0"
debug: true
log_level: "info"
`,
			expected: `
api_config:
  primary_endpoint:
    url: "https://api.example.com"
    authentication:
      x-api-key: "********"
      x-auth-token: "********"
      x-api-secret: "********"

  secondary_endpoints:
    - name: "google"
      config:
        x-goog-api-key: "********"
        x-consul-token: "********"
    - name: "ibm"
      config:
        x-ibm-client-secret: "********"
        x-chalk-client-secret: "********"

services:
  database:
    connection:
      host: "localhost"
      port: 5432
      credentials:
        username: "dbuser"
        password: "********"
        x-static-token: "********"

  cache:
    redis:
      auth:
        accesstoken: "********"
        session_token: "********"
        cookie: "********"

  external_apis:
    - name: "sonar"
      config:
        x-sonar-passcode: "********"
        x-seel-api-key: "********"
        x-vtex-api-apptoken: "********"
    - name: "monitoring"
      config:
        x-vtex-api-appkey: "********"
        authority: "********"
        lodauth: "********"

security:
  headers:
    authorization: "********"
    cookie: "********"
    x-auth: "********"
    private-token: "********"
    kong-admin-token: "********"

# Non-sensitive configuration
app_name: "my_application"
version: "1.0.0"
debug: true
log_level: "info"
`,
		},
		{
			name: "YAML with arrays containing sensitive data",
			input: `
authentication_methods:
  - method: "oauth"
    config:
      x-api-key: "oauth_key_123"
      x-auth-token: "oauth_token_456"
  - method: "api_key"
    config:
      x-api-secret: "api_secret_789"
      x-ibm-client-secret: "ibm_secret_abc"
  - method: "bearer"
    config:
      x-vault-token: "vault_token_def"
      x-datadog-monitor-token: "dd_monitor_ghi"

service_configs:
  - name: "web"
    secrets:
      x-chalk-client-secret: "web_chalk_secret_123"
      x-static-token: "web_static_token_456"
  - name: "api"
    secrets:
      private-token: "api_private_token_789"
      kong-admin-token: "api_kong_admin_abc"
  - name: "worker"
    secrets:
      accesstoken: "worker_access_token_def"
      session_token: "worker_session_token_ghi"
      cookie: "worker_cookie_jkl"

# Regular configuration
database_url: "postgresql://localhost:5432/mydb"
redis_url: "redis://localhost:6379"
`,
			expected: `
authentication_methods:
  - method: "oauth"
    config:
      x-api-key: "********"
      x-auth-token: "********"
  - method: "api_key"
    config:
      x-api-secret: "********"
      x-ibm-client-secret: "********"
  - method: "bearer"
    config:
      x-vault-token: "********"
      x-datadog-monitor-token: "********"

service_configs:
  - name: "web"
    secrets:
      x-chalk-client-secret: "********"
      x-static-token: "********"
  - name: "api"
    secrets:
      private-token: "********"
      kong-admin-token: "********"
  - name: "worker"
    secrets:
      accesstoken: "********"
      session_token: "********"
      cookie: "********"

# Regular configuration
database_url: "postgresql://localhost:5432/mydb"
redis_url: "redis://localhost:6379"
`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cleaned, err := ScrubYamlString(tc.input)
			require.NoError(t, err)

			// Verify the cleaned YAML is still valid
			var yamlData interface{}
			err = yaml.Unmarshal([]byte(cleaned), &yamlData)
			assert.NoError(t, err, "Cleaned YAML should be valid")

			// Test that sensitive keys are scrubbed by checking the parsed data
			// This is more robust than string comparison since YAML formatting can vary
			ScrubDataObj(&yamlData)

			// Parse expected YAML to compare structures
			var expectedData interface{}
			err = yaml.Unmarshal([]byte(tc.expected), &expectedData)
			require.NoError(t, err)

			// Compare the data structures instead of string formatting
			assert.Equal(t, expectedData, yamlData)
		})
	}
}

func TestGetStrippedKeys(t *testing.T) {
	testCases := []struct {
		name     string
		input    string
		expected []string
	}{
		{
			name: "known sensitive keys",
			input: `
username: user1
password: password123
snmp:
  authKey: my-auth-key
  privKey: my-priv-key
`,
			expected: []string{"password", "snmp.authKey", "snmp.privKey"},
		},
		{
			name: "raw credentials in values",
			input: `
dd_url: https://user:secret@example.com
custom_setting: aaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb
headers: Bearer some-token-value
`,
			expected: []string{"custom_setting", "dd_url", "headers"},
		},
		{
			name: "credentials in map keys are not reported in paths",
			input: `
some_setting:
  "https://alice:url-secret@proxy.example.com":
    password: hunter2
`,
			expected: []string{"some_setting.https://alice:********@proxy.example.com.password"},
		},
		{
			name: "list elements are reported by index",
			input: `
forwarder_keys:
  - aaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb
  - not-a-key
endpoints:
  - https://example.com
  - https://user:secret@example.com
`,
			expected: []string{"endpoints.1", "forwarder_keys.0"},
		},
		{
			name: "nested keys of structured replacers",
			input: `
logs_config:
  additional_endpoints:
    - api_key: aaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb
      host: example.com
`,
			expected: []string{"logs_config.additional_endpoints.0.api_key"},
		},
		{
			name: "nested keys of private_action_runner",
			input: `
private_action_runner:
  credentials:
    password: my-password
`,
			// the replacer's own key is also recorded since it scrubs credentials.values leaves without recording them
			expected: []string{"private_action_runner", "private_action_runner.credentials.password"},
		},
		{
			name: "keys of maps in a list",
			input: `
instances:
  - ip_address: 192.0.2.10
    port: 161
    snmp_version: 2
    community_string: my-s3cret-community
  - ip_address: 192.0.2.11
    authKey: my-auth-key
`,
			expected: []string{"instances.0.community_string", "instances.1.authKey"},
		},
		{
			name: "nested lists",
			input: `
matrix:
  - - aaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb
`,
			expected: []string{"matrix.0.0"},
		},
		{
			name: "map of endpoints to API keys",
			input: `
additional_endpoints:
  https://example.com:
    - some-key
`,
			expected: []string{"additional_endpoints"},
		},
		{
			name: "empty values, booleans and ENC handles are not reported",
			input: `
api_key: ""
pass_through: true
password: ENC[my_handle]
token:
additional_endpoints: {}
hostname: my-host
`,
			expected: []string{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var data interface{}
			require.NoError(t, yaml.Unmarshal([]byte(tc.input), &data))

			scrubber := NewWithDefaults()
			scrubber.ScrubDataObj(&data)
			assert.Equal(t, tc.expected, scrubber.GetStrippedKeys())

			scrubber.ClearStrippedKeys()
			assert.Equal(t, []string{}, scrubber.GetStrippedKeys())
		})
	}
}

func TestGetStrippedKeysAddStrippedKeys(t *testing.T) {
	AddStrippedKeys([]string{"get_stripped_keys_test_key"})

	var data interface{} = map[string]interface{}{
		"get_stripped_keys_test_key": "value",
		"other_key":                  "value",
	}
	scrubber := NewWithDefaults()
	scrubber.ScrubDataObj(&data)
	assert.Equal(t, []string{"get_stripped_keys_test_key"}, scrubber.GetStrippedKeys())
}
