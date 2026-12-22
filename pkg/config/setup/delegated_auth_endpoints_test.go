// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package setup

import (
	"bytes"
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cloudauthconfig "github.com/DataDog/datadog-agent/comp/core/delegatedauth/api/cloudauth/config"
	"github.com/DataDog/datadog-agent/comp/core/delegatedauth/common"
	delegatedauth "github.com/DataDog/datadog-agent/comp/core/delegatedauth/def"
	delegatedauthmock "github.com/DataDog/datadog-agent/comp/core/delegatedauth/mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/scrubber"
)

// recordingComponent captures the InstanceParams discovery builds, which is what the assertions
// below are really about: the parameters decide where the credential ends up.
type recordingComponent struct {
	*delegatedauthmock.Mock
	recorded []delegatedauth.InstanceParams
}

func newRecordingComponent() *recordingComponent {
	rec := &recordingComponent{}
	rec.Mock = &delegatedauthmock.Mock{
		AddInstanceFunc: func(_ context.Context, params delegatedauth.InstanceParams) error {
			rec.recorded = append(rec.recorded, params)
			return nil
		},
	}
	return rec
}

func discoverEndpoints(t *testing.T, additionalEndpoints map[string][]string) *recordingComponent {
	t.Helper()
	var yaml strings.Builder
	yaml.WriteString("additional_endpoints:\n")
	for domain, keys := range additionalEndpoints {
		fmt.Fprintf(&yaml, "  %q:\n", domain)
		for _, key := range keys {
			fmt.Fprintf(&yaml, "    - %q\n", key)
		}
	}

	rec := newRecordingComponent()
	configureAdditionalEndpointsDelegatedAuth(context.Background(), confFromYAML(t, yaml.String()), rec, nil, nil)
	return rec
}

func TestMapDirectiveUsesIdentityCheckedWriteback(t *testing.T) {
	const domain = "https://app.datadoghq.com"
	rec := discoverEndpoints(t, map[string][]string{
		domain: {"DELA[org-uuid-1, aws]"},
	})

	require.Len(t, rec.recorded, 1)
	assert.Equal(t, "additional_endpoints", rec.recorded[0].AdditionalEndpointsConfigKey)
	assert.Equal(t, domain, rec.recorded[0].AdditionalEndpointDomain)
	assert.Equal(t, 0, rec.recorded[0].AdditionalEndpointKeyIndex)
	assert.Equal(t, domain, rec.recorded[0].TargetSite)
	assert.True(t, rec.recorded[0].AllowAsyncStartup)
}

func TestMapShapeEntryWithoutADomainRegistersNothing(t *testing.T) {
	for _, domain := range []string{"", "   "} {
		t.Run(fmt.Sprintf("domain_%q", domain), func(t *testing.T) {
			rec := discoverEndpoints(t, map[string][]string{
				domain: {"DELA[org-uuid-1, aws]"},
			})
			assert.Empty(t, rec.recorded)
		})
	}
}

func TestDirectiveKeepsOriginalValueForWritebackTracking(t *testing.T) {
	rec := discoverEndpoints(t, map[string][]string{
		"https://app.datadoghq.com": {"DELA[org-uuid-1, aws]"},
	})

	require.Len(t, rec.recorded, 1)
	assert.Equal(t, "DELA[org-uuid-1, aws]", rec.recorded[0].AdditionalEndpointDirective)
}

// A directive registers an instance; a plain API key alongside it does not.
func TestOnlyDirectivesRegisterInstances(t *testing.T) {
	rec := discoverEndpoints(t, map[string][]string{
		"https://app.datadoghq.com":  {"a-real-api-key", "DELA[org-uuid-1, aws]"},
		"https://other.datadoghq.eu": {"another-real-key"},
	})

	require.Len(t, rec.recorded, 1)
	assert.Equal(t, "org-uuid-1", rec.recorded[0].OrgUUID)
}

func TestTraceProxyAdditionalEndpointsRemainOutsideScope(t *testing.T) {
	// apm_config.additional_endpoints is enrolled (trace writers hold pending endpoints);
	// the proxy settings (profiling, debugger, symdb, evp, ol) are not, until their
	// senders gain pending handling. Keep a canary so their enrollment is a conscious act.
	rec := newRecordingComponent()
	config := confFromYAML(t, "site: datadogh.com\n")
	config.SetInTest("apm_config.profiling_additional_endpoints", map[string][]string{
		"https://trace.agent.second-org.datadoghq.com": {"DELA[org-uuid-1, aws]"},
	})

	configureAdditionalEndpointsDelegatedAuth(context.Background(), config, rec, nil, nil)
	assert.Empty(t, rec.recorded)
}

func TestProcessConfigAdditionalEndpointsAreWithinScope(t *testing.T) {
	rec := newRecordingComponent()
	config := confFromYAML(t, `
process_config:
  additional_endpoints:
    "https://process.agent.second-org.datadoghq.com":
      - "DELA[org-uuid-1, aws]"
`)

	configureAdditionalEndpointsDelegatedAuth(context.Background(), config, rec, nil, nil)
	require.Len(t, rec.recorded, 1)
	assert.Equal(t, "org-uuid-1", rec.recorded[0].OrgUUID)
}

// Two directives for the same org under the same domain are distinct destinations for the
// credential, so they must not collapse: the component keys instances by APIKeyConfigKey, and a
// collision would silently drop one of them.
func TestTwoDirectivesForOneOrgGetDistinctInstanceKeys(t *testing.T) {
	rec := discoverEndpoints(t, map[string][]string{
		"https://app.datadoghq.com": {
			"DELA[org-uuid-1, aws, region=us-east-1]",
			"DELA[org-uuid-1, aws, region=eu-west-1]",
		},
	})

	require.Len(t, rec.recorded, 2)
	assert.NotEqual(t, rec.recorded[0].APIKeyConfigKey, rec.recorded[1].APIKeyConfigKey)

	assert.Equal(t, 0, rec.recorded[0].AdditionalEndpointKeyIndex)
	assert.Equal(t, 1, rec.recorded[1].AdditionalEndpointKeyIndex)
}

// A directive naming a provider we cannot serve must register nothing. Registering it anyway would
// leave an endpoint buffering against a provider that can never resolve.
func TestUnsupportedProviderRegistersNothing(t *testing.T) {
	rec := discoverEndpoints(t, map[string][]string{
		"https://app.datadoghq.com": {"DELA[org-uuid-1, definitely-not-a-cloud]"},
	})

	assert.Empty(t, rec.recorded)
}

// A malformed directive must not register an instance either. It is still filtered out of the API
// keys by PartitionRealAndPendingKeys, so the endpoint stays inert rather than shipping the text.
func TestMalformedDirectiveRegistersNothing(t *testing.T) {
	for _, directive := range []string{
		"DELA[]",
		"DELA[org-uuid-1]",
		"DELA[, aws]",
		"DELA[org-uuid-1, ]",
		"DELA[org-uuid-1, aws, region]",
		"DELA[org-uuid-1, aws, =us-east-1]",
	} {
		t.Run(directive, func(t *testing.T) {
			rec := discoverEndpoints(t, map[string][]string{
				"https://app.datadoghq.com": {directive},
			})
			assert.Empty(t, rec.recorded)
		})
	}
}

func TestParseDelaDirective(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  delaDirective
	}{
		{
			name:  "without parameters",
			value: "DELA[org-uuid-1, aws]",
			want:  delaDirective{orgUUID: "org-uuid-1", provider: "aws", params: map[string]string{}},
		},
		{
			name:  "whitespace and case",
			value: "  DELA[ org-uuid-1 , AWS , Region = us-east-1 ]  ",
			want:  delaDirective{orgUUID: "org-uuid-1", provider: "aws", params: map[string]string{"region": "us-east-1"}},
		},
		{
			name:  "fallback before region",
			value: "DELA[org-uuid-1, aws, fallback=static_key, region=us-gov-east-1]",
			want: delaDirective{orgUUID: "org-uuid-1", provider: "aws", params: map[string]string{
				"fallback": "static_key",
				"region":   "us-gov-east-1",
			}},
		},
		{
			name:  "region before padded fallback",
			value: "DELA[org-uuid-1, aws, region=us-east-1, fallback=static_key==]",
			want: delaDirective{orgUUID: "org-uuid-1", provider: "aws", params: map[string]string{
				"fallback": "static_key==",
				"region":   "us-east-1",
			}},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := parseDelaDirective(test.value)
			require.True(t, ok)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestParseDelaDirectiveRejectsInvalidInput(t *testing.T) {
	tests := map[string]string{
		"missing closing bracket":     "DELA[org-uuid-1, aws",
		"missing org":                 "DELA[, aws]",
		"missing provider":            "DELA[org-uuid-1, ]",
		"invalid org character":       "DELA[org.uuid.1, aws]",
		"invalid provider character":  "DELA[org-uuid-1, aw$s]",
		"empty parameter":             "DELA[org-uuid-1, aws,]",
		"missing parameter separator": "DELA[org-uuid-1, aws, region]",
		"missing parameter name":      "DELA[org-uuid-1, aws, =us-east-1]",
		"missing parameter value":     "DELA[org-uuid-1, aws, region=]",
		"invalid parameter value":     "DELA[org-uuid-1, aws, region=us/east/1]",
		"invalid region separator":    "DELA[org-uuid-1, aws, region=us-east-1=extra]",
		"unknown parameter":           "DELA[org-uuid-1, aws, role=example]",
		"duplicate parameter":         "DELA[org-uuid-1, aws, region=us-east-1, REGION=us-west-1]",
		"embedded parenthesis":        "DELA[org-uuid-1, aw]s)",
		"embedded newline":            "DELA[org-uuid-1,\naws]",
		"trailing input":              "DELA[org-uuid-1, aws] trailing",
	}

	for name, value := range tests {
		t.Run(name, func(t *testing.T) {
			_, ok := parseDelaDirective(value)
			assert.False(t, ok)
		})
	}
}

// The directive's region must win over the agent-wide default, otherwise a per-endpoint override
// is silently ignored and the auth proof is exchanged in the wrong region.
func TestDirectiveRegionOverridesTheAgentDefault(t *testing.T) {
	directive, ok := parseDelaDirective("DELA[org-uuid-1, aws, region=eu-west-1]")
	require.True(t, ok)

	cfg, err := providerConfigForDirective(directive, &cloudauthconfig.AWSProviderConfig{Region: "us-east-1"})
	require.NoError(t, err)
	assert.Equal(t, "eu-west-1", cfg.(*cloudauthconfig.AWSProviderConfig).Region)
}

func TestDirectiveInheritsTheAgentRegionWhenItOmitsOne(t *testing.T) {
	directive, ok := parseDelaDirective("DELA[org-uuid-1, aws]")
	require.True(t, ok)

	cfg, err := providerConfigForDirective(directive, &cloudauthconfig.AWSProviderConfig{Region: "us-east-1"})
	require.NoError(t, err)
	assert.Equal(t, "us-east-1", cfg.(*cloudauthconfig.AWSProviderConfig).Region)
}

// A directive with no region and no process-wide default must return nil so the component
// auto-detects the region from the environment. A non-nil config with an empty region would
// skip auto-detection and exchange the auth proof against the wrong (or no) region.
func TestDirectiveWithNoRegionAndNoDefaultReturnsNilForAutoDetection(t *testing.T) {
	directive, ok := parseDelaDirective("DELA[org-uuid-1, aws]")
	require.True(t, ok)

	cfg, err := providerConfigForDirective(directive, nil)
	require.NoError(t, err)
	assert.Nil(t, cfg, "no region from directive or default should yield nil for auto-detection")
}

// Every parameter spelling that parseDelaDirective accepts as a fallback must also be redacted for
// logging. These two used to be able to disagree - the parser lower-cased nothing and the redaction
// regex was case-insensitive - so a "Fallback=" spelling parsed as a real key and logged in clear.
func TestFallbackIsRedactedForEverySpellingThatParses(t *testing.T) {
	for _, directive := range []string{
		"DELA[org-uuid-1, aws, fallback=supersecret]",
		"DELA[org-uuid-1, aws, FALLBACK=supersecret]",
		"DELA[org-uuid-1, aws, Fallback = supersecret]",
	} {
		t.Run(directive, func(t *testing.T) {
			parsed, ok := parseDelaDirective(directive)
			require.True(t, ok)
			require.Equal(t, "supersecret", parsed.params["fallback"],
				"this spelling parses as a fallback, so redaction must cover it too")

			assert.NotContains(t, scrubber.ScrubLine(directive), "supersecret")
		})
	}
}

func TestFallbackParameterIsIgnored(t *testing.T) {
	rec := discoverEndpoints(t, map[string][]string{
		"https://app.datadoghq.com": {"DELA[org-uuid-1, aws, fallback=static-key]"},
	})

	require.Len(t, rec.recorded, 1)
	assert.Empty(t, rec.recorded[0].FallbackAPIKey)
}

func TestFallbackAPIKeysPopulateDirectiveInstances(t *testing.T) {
	config := confFromYAML(t, `
delegated_auth:
  fallback_api_keys:
    ORG-UUID-1: " static-key-1 "
    org-uuid-2: static-key-2
additional_endpoints:
  "https://app.datadoghq.eu":
    - "DELA[org-uuid-1, aws]"
    - "DELA[org-uuid-3, aws]"
logs_config:
  force_use_http: true
  additional_endpoints:
    - host: org2.datadoghq.com
      api_key: "DELA[org-uuid-2, aws]"
`)
	rec := newRecordingComponent()
	configureAdditionalEndpointsDelegatedAuth(context.Background(), config, rec, nil, nil)
	configureListShapeAdditionalEndpointsDelegatedAuth(context.Background(), config, rec, nil, nil)

	got := map[string]string{}
	for _, params := range rec.recorded {
		got[params.OrgUUID] = params.FallbackAPIKey
	}
	assert.Equal(t, map[string]string{"org-uuid-1": "static-key-1", "org-uuid-2": "static-key-2", "org-uuid-3": ""}, got)
}

func TestFallbackAPIKeysFromEnv(t *testing.T) {
	t.Setenv("DD_DELEGATED_AUTH_FALLBACK_API_KEYS", `{"org-uuid-1": "static-key-1"}`)
	config := confFromYAML(t, `
additional_endpoints:
  "https://app.datadoghq.eu":
    - "DELA[org-uuid-1, aws]"
`)
	rec := newRecordingComponent()
	configureAdditionalEndpointsDelegatedAuth(context.Background(), config, rec, nil, nil)

	require.Len(t, rec.recorded, 1)
	assert.Equal(t, "static-key-1", rec.recorded[0].FallbackAPIKey)
}

func TestFallbackAPIKeysRejectUnresolvedValues(t *testing.T) {
	for _, value := range []string{"DELA[org-uuid-9, aws]", "dela[org-uuid-9, aws]", "ENC[vault://agent/key]", "  "} {
		t.Run(value, func(t *testing.T) {
			config := confFromYAML(t, fmt.Sprintf(`
delegated_auth:
  fallback_api_keys:
    org-uuid-1: %q
additional_endpoints:
  "https://app.datadoghq.eu":
    - "DELA[org-uuid-1, aws]"
`, value))
			rec := newRecordingComponent()
			configureAdditionalEndpointsDelegatedAuth(context.Background(), config, rec, nil, nil)

			require.Len(t, rec.recorded, 1)
			assert.Empty(t, rec.recorded[0].FallbackAPIKey)
		})
	}
}

func discoverListShape(t *testing.T, entries []map[string]any) *recordingComponent {
	t.Helper()
	var yaml strings.Builder
	yaml.WriteString("logs_config:\n  force_use_http: true\n  additional_endpoints:\n")
	for _, e := range entries {
		first := true
		for _, k := range []string{"host", "api_key"} {
			v, ok := e[k]
			if !ok {
				continue
			}
			lead := "    - "
			if !first {
				lead = "      "
			}
			fmt.Fprintf(&yaml, "%s%s: %q\n", lead, k, v)
			first = false
		}
	}

	rec := newRecordingComponent()
	configureListShapeAdditionalEndpointsDelegatedAuth(context.Background(), confFromYAML(t, yaml.String()), rec, nil, nil)
	return rec
}

func TestListShapeDirectiveUsesIdentityCheckedWriteback(t *testing.T) {
	rec := discoverListShape(t, []map[string]any{
		{"host": "org2.datadoghq.com", "api_key": "DELA[org-uuid-2, aws]"},
	})

	require.Len(t, rec.recorded, 1)
	assert.Equal(t, "logs_config.additional_endpoints", rec.recorded[0].AdditionalEndpointsListConfigKey)
	assert.Equal(t, 0, rec.recorded[0].ListEntryIndex)
	assert.Equal(t, "org2.datadoghq.com", rec.recorded[0].TargetSite)
	assert.Equal(t, "DELA[org-uuid-2, aws]", rec.recorded[0].AdditionalEndpointDirective)
	assert.NotEmpty(t, rec.recorded[0].AdditionalEndpointIdentity)
	assert.True(t, rec.recorded[0].AllowAsyncStartup)
}

func TestListShapeDirectiveRequiresForcedHTTP(t *testing.T) {
	rec := newRecordingComponent()
	config := confFromYAML(t, `
logs_config:
  additional_endpoints:
    - host: org2.datadoghq.com
      api_key: DELA[org-uuid-2, aws]
`)

	configureListShapeAdditionalEndpointsDelegatedAuth(context.Background(), config, rec, nil, nil)
	assert.Empty(t, rec.recorded)
}

func TestListShapeDirectiveRegistersWhenLogsUseHTTPWithoutForcing(t *testing.T) {
	// The logs agent also picks HTTP for an HTTP(S) logs_dd_url proxy or Observability Pipelines Worker.
	const entries = `  additional_endpoints:
    - host: org2.datadoghq.com
      api_key: DELA[org-uuid-2, aws]
`
	for name, yaml := range map[string]string{
		"https proxy":                    "logs_config:\n  logs_dd_url: https://proxy.example.com:3834\n" + entries,
		"http proxy":                     "logs_config:\n  logs_dd_url: http://proxy.example.com:3834\n" + entries,
		"observability pipelines worker": "logs_config:\n" + entries + "observability_pipelines_worker:\n  logs:\n    enabled: true\n",
		"legacy vector":                  "logs_config:\n" + entries + "vector:\n  logs:\n    enabled: true\n",
	} {
		t.Run(name, func(t *testing.T) {
			rec := newRecordingComponent()
			configureListShapeAdditionalEndpointsDelegatedAuth(context.Background(), confFromYAML(t, yaml), rec, nil, nil)
			assert.Len(t, rec.recorded, 1)
		})
	}
}

func TestListShapeWritebackPreservesAPIKeyFieldCasing(t *testing.T) {
	rec := newRecordingComponent()
	config := confFromYAML(t, `
logs_config:
  force_use_http: true
  additional_endpoints:
    - host: org2.datadoghq.com
      API_KEY: DELA[org-uuid-2, aws]
`)

	configureListShapeAdditionalEndpointsDelegatedAuth(context.Background(), config, rec, nil, nil)
	require.Len(t, rec.recorded, 1)
	assert.Equal(t, "logs_config.additional_endpoints", rec.recorded[0].AdditionalEndpointsListConfigKey)
}

// A plain api_key entry must not register an instance.
func TestListShapePlainKeyRegistersNothing(t *testing.T) {
	rec := discoverListShape(t, []map[string]any{
		{"host": "other.datadoghq.com", "api_key": "a-real-key"},
	})
	assert.Empty(t, rec.recorded)
}

// Without a host there is nothing to key the provider on, and the auth proof would be exchanged
// against the agent's own site rather than the entry's. Registering it anyway would produce a
// credential for the wrong org, so the entry is skipped instead.
func TestListShapeEntryWithoutAHostRegistersNothing(t *testing.T) {
	rec := discoverListShape(t, []map[string]any{
		{"api_key": "DELA[org-uuid-2, aws]"},
	})
	assert.Empty(t, rec.recorded)
}

func TestListShapeEntryWithBlankHostRegistersNothing(t *testing.T) {
	for _, host := range []string{"", "   "} {
		t.Run(fmt.Sprintf("host_%q", host), func(t *testing.T) {
			rec := discoverListShape(t, []map[string]any{
				{"host": host, "api_key": "DELA[org-uuid-2, aws]"},
			})
			assert.Empty(t, rec.recorded)
		})
	}
}

// Two orgs shipping logs to the same host still need distinct instances and write-back paths.
func TestListShapeTwoOrgsOnOneHostStayDistinct(t *testing.T) {
	const host = "shared.datadoghq.com"
	rec := discoverListShape(t, []map[string]any{
		{"host": host, "api_key": "DELA[org-a, aws]"},
		{"host": host, "api_key": "DELA[org-b, aws]"},
	})

	require.Len(t, rec.recorded, 2)
	assert.NotEqual(t, rec.recorded[0].APIKeyConfigKey, rec.recorded[1].APIKeyConfigKey)
	assert.Equal(t, 0, rec.recorded[0].ListEntryIndex)
	assert.Equal(t, 1, rec.recorded[1].ListEntryIndex)
}

func TestConfigureDelegatedAuthReturnsContextError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := configureDelegatedAuth(ctx, confFromYAML(t, ""), newRecordingComponent())
	require.ErrorIs(t, err, context.Canceled)
}

func TestSecurityEndpointsAreWithinScope(t *testing.T) {
	rec := newRecordingComponent()
	config := confFromYAML(t, `
runtime_security_config:
  endpoints:
    additional_endpoints:
      - host: org2.datadoghq.com
        api_key: DELA[org-uuid-1, aws]
compliance_config:
  endpoints:
    additional_endpoints:
      - host: org3.datadoghq.com
        api_key: DELA[org-uuid-2, aws]
runtime_security_config_activity_dump_remote_storage: placeholder
`)

	// The activity-dump key is nested too deep for the YAML helper's flat style below,
	// so set it directly.
	config.SetInTest("runtime_security_config.activity_dump.remote_storage.endpoints.additional_endpoints",
		[]any{map[string]any{"host": "org4.datadoghq.com", "api_key": "DELA[org-uuid-3, aws]"}})

	configureListShapeAdditionalEndpointsDelegatedAuth(context.Background(), config, rec, nil, nil)
	require.Len(t, rec.recorded, 3)
	assert.Equal(t, "org-uuid-1", rec.recorded[0].OrgUUID)
	assert.Equal(t, "org-uuid-2", rec.recorded[1].OrgUUID)
	assert.Equal(t, "org-uuid-3", rec.recorded[2].OrgUUID)
}

func TestSecurityKeysRegisterWithoutLogsHTTPTransport(t *testing.T) {
	rec := newRecordingComponent()
	config := confFromYAML(t, `
logs_config:
  additional_endpoints:
    - host: org2.datadoghq.com
      api_key: DELA[org-uuid-1, aws]
runtime_security_config:
  endpoints:
    additional_endpoints:
      - host: org2.datadoghq.com
        api_key: DELA[org-uuid-2, aws]
`)

	// No logs_config.use_http/force_use_http: the logs pipeline would use TCP and
	// ignore its delegated-auth entries, but the security pipelines are always HTTP.
	configureListShapeAdditionalEndpointsDelegatedAuth(context.Background(), config, rec, nil, nil)
	require.Len(t, rec.recorded, 1)
	assert.Equal(t, "org-uuid-2", rec.recorded[0].OrgUUID)
}

func TestConfigureDelegatedAuthEndpointsCoversLateMergedValues(t *testing.T) {
	rec := newRecordingComponent()
	config := confFromYAML(t, `
site: datadogh.com
`)

	ConfigureDelegatedAuthEndpoints(context.Background(), config, rec)
	assert.Empty(t, rec.recorded, "nothing to register yet")

	// Values merged after LoadDatadog (e.g. security-agent.yaml) must still register.
	config.SetInTest("runtime_security_config.endpoints.additional_endpoints",
		[]any{map[string]any{"host": "org2.datadoghq.com", "api_key": "DELA[org-uuid-1, aws]"}})

	ConfigureDelegatedAuthEndpoints(context.Background(), config, rec)
	require.Len(t, rec.recorded, 1)
	assert.Equal(t, "org-uuid-1", rec.recorded[0].OrgUUID)
}

func TestWarnDirectSendDelegatedAuthDirectives(t *testing.T) {
	var output bytes.Buffer
	logger, err := log.LoggerFromWriterWithMinLevelAndMsgFormat(&output, log.WarnLvl)
	require.NoError(t, err)
	log.SetupLogger(logger, log.WarnStr)
	t.Cleanup(func() {
		log.SetupLogger(log.Default(), log.DebugStr)
		logger.Close()
	})

	for _, tc := range []struct {
		key  string
		flag string
	}{
		{"runtime_security_config.endpoints.additional_endpoints", "runtime_security_config.direct_send_from_system_probe"},
		{"runtime_security_config.activity_dump.remote_storage.endpoints.additional_endpoints", "runtime_security_config.direct_send_from_system_probe"},
		{"compliance_config.endpoints.additional_endpoints", "compliance_config.run_in_system_probe"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			config := confFromYAML(t, "{}")
			config.SetInTest(tc.flag, true)
			output.Reset()
			WarnDirectSendDelegatedAuthDirectives(config)
			assert.Empty(t, output.String(), "no directives present")

			config.SetInTest(tc.key, []any{
				nil,
				"invalid-entry",
				map[string]any{"host": "static.example.com", "api_key": "static-key"},
				map[string]any{"host": "org2.datadoghq.com", "API_KEY": " DELA[org-uuid-1, aws] "},
			})
			WarnDirectSendDelegatedAuthDirectives(config)
			assert.Equal(t, fmt.Sprintf("%s[3] uses delegated auth, but %s ships its payloads from the system-probe process, which cannot resolve delegated-auth directives; those payloads will not dual-ship\n", tc.key, tc.flag), output.String())

			config.SetInTest(tc.flag, false)
			output.Reset()
			WarnDirectSendDelegatedAuthDirectives(config)
			assert.Empty(t, output.String(), "security-agent ships and can resolve")
		})
	}
}

func TestWarnDirectSendDelegatedAuthDirectivesSkipsUnknownFlags(t *testing.T) {
	var output bytes.Buffer
	logger, err := log.LoggerFromWriterWithMinLevelAndMsgFormat(&output, log.WarnLvl)
	require.NoError(t, err)
	log.SetupLogger(logger, log.WarnStr)
	t.Cleanup(func() {
		log.SetupLogger(log.Default(), log.DebugStr)
		logger.Close()
	})

	config := newEmptyMockConf(t)
	InitSystemProbeConfig(config)
	config.BuildSchema()
	config.SetTestOnlyDynamicSchema(false)
	require.False(t, config.IsKnown("compliance_config.run_in_system_probe"))

	WarnDirectSendDelegatedAuthDirectives(config)
	assert.Empty(t, output.String())
}

func TestConfigureDelegatedAuthEndpointsSkipsResolvedEntries(t *testing.T) {
	rec := newRecordingComponent()
	config := confFromYAML(t, `
site: datadogh.com
`)
	cwsKey := "runtime_security_config.endpoints.additional_endpoints"
	config.SetInTest(cwsKey, []any{map[string]any{"host": "org2.datadoghq.com", "api_key": "DELA[org-uuid-1, aws]"}})

	ConfigureDelegatedAuthEndpoints(context.Background(), config, rec)
	require.Len(t, rec.recorded, 1)

	// The writeback replaces the directive with the resolved key; a re-scan of the
	// effective config must not register the entry again.
	config.SetInTest(cwsKey, []any{map[string]any{"host": "org2.datadoghq.com", "api_key": "resolved-api-key"}})
	ConfigureDelegatedAuthEndpoints(context.Background(), config, rec)
	assert.Len(t, rec.recorded, 1, "resolved entry must not re-register")
}

func TestOrchestratorEndpointsAreWithinScope(t *testing.T) {
	for _, key := range []string{
		"orchestrator_explorer.orchestrator_additional_endpoints",
		"process_config.orchestrator_additional_endpoints",
	} {
		rec := newRecordingComponent()
		config := confFromYAML(t, "site: datadogh.com\n")
		config.SetInTest(key, map[string][]string{
			"https://orchestrator.agent.second-org.datadoghq.com": {"DELA[org-uuid-1, aws]"},
		})

		configureAdditionalEndpointsDelegatedAuth(context.Background(), config, rec, nil, nil)
		require.Len(t, rec.recorded, 1, "key %s", key)
		assert.Equal(t, "org-uuid-1", rec.recorded[0].OrgUUID)
		assert.Equal(t, key, rec.recorded[0].AdditionalEndpointsConfigKey)
	}
}

func TestEventPlatformEndpointsAreWithinScope(t *testing.T) {
	// The full list is composed from the model's pipeline registry and pinned against
	// the eventplatform descriptors in that package; one representative key here.
	rec := newRecordingComponent()
	config := confFromYAML(t, "site: datadogh.com\n")
	config.SetInTest("container_image.additional_endpoints", []any{
		map[string]any{"host": "org2.datadoghq.com", "api_key": "DELA[org-uuid-1, aws]"},
	})

	configureListShapeAdditionalEndpointsDelegatedAuth(context.Background(), config, rec, nil, nil)
	require.Len(t, rec.recorded, 1)
	assert.Equal(t, "org-uuid-1", rec.recorded[0].OrgUUID)
	assert.Equal(t, "container_image.additional_endpoints", rec.recorded[0].AdditionalEndpointsListConfigKey)
}

func TestTelemetryAndPcapEndpointsRegisterWithoutLogsHTTP(t *testing.T) {
	for _, configKey := range []string{"agent_telemetry.additional_endpoints", "network_pcap.forwarder.additional_endpoints"} {
		t.Run(configKey, func(t *testing.T) {
			config := confFromYAML(t, "{}")
			config.SetInTest(configKey, []map[string]any{
				{"host": "intake.datadoghq.eu", "api_key": "DELA[org-uuid-1, aws]"},
			})
			rec := newRecordingComponent()
			ConfigureDelegatedAuthEndpoints(context.Background(), config, rec)
			require.Len(t, rec.recorded, 1)
			assert.Equal(t, "org-uuid-1", rec.recorded[0].OrgUUID)
			assert.Equal(t, configKey, rec.recorded[0].AdditionalEndpointsListConfigKey)
			assert.Equal(t, 0, rec.recorded[0].ListEntryIndex)
		})
	}
}

func TestAPMAdditionalEndpointsAreWithinScope(t *testing.T) {
	rec := newRecordingComponent()
	config := confFromYAML(t, "site: datadogh.com\n")
	config.SetInTest("apm_config.additional_endpoints", map[string][]string{
		"https://trace.agent.second-org.datadoghq.com": {"DELA[org-uuid-1, aws]"},
	})

	configureAdditionalEndpointsDelegatedAuth(context.Background(), config, rec, nil, nil)
	require.Len(t, rec.recorded, 1)
	assert.Equal(t, "org-uuid-1", rec.recorded[0].OrgUUID)
	assert.Equal(t, "apm_config.additional_endpoints", rec.recorded[0].AdditionalEndpointsConfigKey)
}

func TestDefaultProviderConfigForOIDC(t *testing.T) {
	config := confFromYAML(t, `
delegated_auth:
  provider: oidc
  oidc:
    token_file: /var/run/secrets/datadog/token
`)
	assert.Equal(t, &cloudauthconfig.OIDCProviderConfig{TokenFile: "/var/run/secrets/datadog/token"}, defaultProviderConfigForConfig(config))
}

func TestDefaultProviderConfigForOIDCFromEnv(t *testing.T) {
	t.Setenv("DD_DELEGATED_AUTH_PROVIDER", "oidc")
	t.Setenv("DD_DELEGATED_AUTH_OIDC_TOKEN_FILE", "/var/run/secrets/datadog/token")
	config := confFromYAML(t, "")
	assert.Equal(t, &cloudauthconfig.OIDCProviderConfig{TokenFile: "/var/run/secrets/datadog/token"}, defaultProviderConfigForConfig(config))
}

func TestOIDCDirectiveRegistersInstanceWithTokenFile(t *testing.T) {
	config := oidcConfFromYAML(t, `
delegated_auth:
  provider: oidc
  oidc:
    token_file: /var/run/secrets/datadog/token
additional_endpoints:
  "https://app.datadoghq.com":
    - "DELA[org-uuid-1, oidc]"
`)
	rec := newRecordingComponent()
	ConfigureDelegatedAuthEndpoints(context.Background(), config, rec)
	require.Len(t, rec.recorded, 1)
	assert.Equal(t, "org-uuid-1", rec.recorded[0].OrgUUID)
	assert.Equal(t, &cloudauthconfig.OIDCProviderConfig{TokenFile: absPath("/var/run/secrets/datadog/token")}, rec.recorded[0].ProviderConfig)
}

func TestOIDCDirectiveRejectsMissingOrMismatchedConfig(t *testing.T) {
	tests := map[string]struct {
		directive     string
		defaultConfig common.ProviderConfig
	}{
		"no default provider":  {"DELA[org-uuid-1, oidc]", nil},
		"aws default provider": {"DELA[org-uuid-1, oidc]", &cloudauthconfig.AWSProviderConfig{Region: "us-east-1"}},
		"no token file":        {"DELA[org-uuid-1, oidc]", &cloudauthconfig.OIDCProviderConfig{}},
		"relative token file":  {"DELA[org-uuid-1, oidc]", &cloudauthconfig.OIDCProviderConfig{TokenFile: "token"}},
		"aws region parameter": {"DELA[org-uuid-1, oidc, region=us-east-1]", &cloudauthconfig.OIDCProviderConfig{TokenFile: "/token"}},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			directive, ok := parseDelaDirective(test.directive)
			require.True(t, ok)
			_, err := providerConfigForDirective(directive, test.defaultConfig)
			assert.Error(t, err)
		})
	}
}

func TestDefaultProviderConfigForOIDCTokenFiles(t *testing.T) {
	config := confFromYAML(t, `
delegated_auth:
  provider: oidc
  oidc:
    token_file: /var/run/secrets/datadog/token
    token_files:
      ORG-UUID-2: /var/run/secrets/datadog/org-2
`)
	oidcConfig, ok := defaultProviderConfigForConfig(config).(*cloudauthconfig.OIDCProviderConfig)
	require.True(t, ok)
	assert.Equal(t, "/var/run/secrets/datadog/token", oidcConfig.TokenFile)
	for _, org := range []string{"org-uuid-2", "ORG-UUID-2"} {
		path, fromMap := oidcConfig.TokenFileFor(org)
		assert.Equal(t, "/var/run/secrets/datadog/org-2", path, org)
		assert.True(t, fromMap, org)
	}
}

func TestDefaultProviderConfigForOIDCTokenFilesFromEnv(t *testing.T) {
	t.Setenv("DD_DELEGATED_AUTH_PROVIDER", "oidc")
	t.Setenv("DD_DELEGATED_AUTH_OIDC_TOKEN_FILES", `{"org-uuid-1": "/tokens/org-1", "org-uuid-2": "/tokens/org-2"}`)
	config := confFromYAML(t, "")
	assert.Equal(t, &cloudauthconfig.OIDCProviderConfig{
		TokenFiles: map[string]string{"org-uuid-1": "/tokens/org-1", "org-uuid-2": "/tokens/org-2"},
	}, defaultProviderConfigForConfig(config))
}

func TestOIDCTokenFileFor(t *testing.T) {
	oidcConfig := &cloudauthconfig.OIDCProviderConfig{
		TokenFile:  "/tokens/default",
		TokenFiles: map[string]string{"org-uuid-1": "/tokens/org-1", "ORG-UUID-2": "/tokens/org-2"},
	}
	for org, want := range map[string]struct {
		path    string
		fromMap bool
	}{
		"org-uuid-1": {"/tokens/org-1", true},
		"org-uuid-2": {"/tokens/org-2", true},
		"ORG-UUID-1": {"/tokens/org-1", true},
		"org-uuid-3": {"/tokens/default", false},
	} {
		path, fromMap := oidcConfig.TokenFileFor(org)
		assert.Equal(t, want.path, path, org)
		assert.Equal(t, want.fromMap, fromMap, org)
	}
}

// absPath gives a Unix-style test path a drive on Windows, where filepath.IsAbs requires one.
func absPath(p string) string {
	if runtime.GOOS == "windows" {
		return "C:" + p
	}
	return p
}

// oidcConfFromYAML is confFromYAML with every "key: /path" value made absolute on this OS.
func oidcConfFromYAML(t *testing.T, yaml string) pkgconfigmodel.BuildableConfig {
	t.Helper()
	return confFromYAML(t, strings.ReplaceAll(yaml, ": /", ": "+absPath("/")))
}

func captureErrorLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	logger, err := log.LoggerFromWriterWithMinLevelAndMsgFormat(&output, log.ErrorLvl)
	require.NoError(t, err)
	log.SetupLogger(logger, log.ErrorStr)
	loggedOIDCTokenFileConflicts.Clear()
	t.Cleanup(func() {
		log.SetupLogger(log.Default(), log.DebugStr)
		logger.Close()
		loggedOIDCTokenFileConflicts.Clear()
	})
	return &output
}

func oidcProviderConfigsByOrg(rec *recordingComponent) map[string]common.ProviderConfig {
	byOrg := map[string]common.ProviderConfig{}
	for _, params := range rec.recorded {
		byOrg[params.OrgUUID] = params.ProviderConfig
	}
	return byOrg
}

func TestOIDCInstancesUseTheirOrgTokenFile(t *testing.T) {
	output := captureErrorLogs(t)
	config := oidcConfFromYAML(t, `
delegated_auth:
  provider: oidc
  org_uuid: org-uuid-1
  oidc:
    token_file: /tokens/default
    token_files:
      org-uuid-2: /tokens/org-2
additional_endpoints:
  "https://app.datadoghq.eu":
    - "DELA[org-uuid-2, oidc]"
logs_config:
  force_use_http: true
  additional_endpoints:
    - host: agent-http-intake.logs.datadoghq.eu
      api_key: "DELA[ORG-UUID-2, oidc]"
`)
	rec := newRecordingComponent()
	require.NoError(t, configureDelegatedAuth(context.Background(), config, rec))

	require.Len(t, rec.recorded, 3)
	byOrg := oidcProviderConfigsByOrg(rec)
	assert.Equal(t, &cloudauthconfig.OIDCProviderConfig{TokenFile: absPath("/tokens/default")}, byOrg["org-uuid-1"])
	assert.Equal(t, &cloudauthconfig.OIDCProviderConfig{TokenFile: absPath("/tokens/org-2")}, byOrg["org-uuid-2"])
	assert.Equal(t, &cloudauthconfig.OIDCProviderConfig{TokenFile: absPath("/tokens/org-2")}, byOrg["ORG-UUID-2"])
	assert.Empty(t, output.String(), "orgs with their own token files do not conflict")
}

func TestOIDCSharedTokenFileLogsOneErrorAndKeepsInstances(t *testing.T) {
	output := captureErrorLogs(t)
	config := oidcConfFromYAML(t, `
delegated_auth:
  provider: oidc
  org_uuid: org-uuid-1
  oidc:
    token_file: /tokens/default
logs_config:
  delegated_auth:
    org_uuid: org-uuid-1
additional_endpoints:
  "https://app.datadoghq.eu":
    - "DELA[org-uuid-2, oidc]"
`)
	rec := newRecordingComponent()
	require.NoError(t, configureDelegatedAuth(context.Background(), config, rec))
	require.Len(t, rec.recorded, 3, "every instance still registers; the one matching the token's audience works")

	logged := output.String()
	assert.Equal(t, 1, strings.Count(logged, "\n"), logged)
	assert.Contains(t, logged, "additional_endpoints[https://app.datadoghq.eu][0], delegated_auth.org_uuid, logs_config.delegated_auth.org_uuid read the same oidc token file (from delegated_auth.oidc.token_file) but name different orgs")
	assert.Contains(t, logged, "delegated_auth.oidc.token_files")
	assert.NotContains(t, logged, "org-uuid-")
	assert.NotContains(t, logged, "/tokens/")

	// The rescan for merged config sees the same unresolved directive and must not log again.
	ConfigureDelegatedAuthEndpoints(context.Background(), config, rec)
	assert.Equal(t, logged, output.String())
}

func TestOIDCTokenFilesEntrySharedByTwoOrgsLogsError(t *testing.T) {
	output := captureErrorLogs(t)
	config := oidcConfFromYAML(t, `
delegated_auth:
  provider: oidc
  oidc:
    token_file: /tokens/org-2
    token_files:
      org-uuid-1: /tokens//org-2
additional_endpoints:
  "https://app.datadoghq.com":
    - "DELA[org-uuid-1, oidc]"
  "https://app.datadoghq.eu":
    - "DELA[org-uuid-2, oidc]"
`)
	ConfigureDelegatedAuthEndpoints(context.Background(), config, newRecordingComponent())
	assert.Contains(t, output.String(), "additional_endpoints[https://app.datadoghq.com][0], additional_endpoints[https://app.datadoghq.eu][0] read the same oidc token file (from delegated_auth.oidc.token_file and delegated_auth.oidc.token_files)")
}

func TestOIDCLateDirectiveConflictingWithResolvedDirectiveLogsError(t *testing.T) {
	output := captureErrorLogs(t)
	config := oidcConfFromYAML(t, `
delegated_auth:
  provider: oidc
  oidc:
    token_file: /tokens/default
`)
	cwsKey := "runtime_security_config.endpoints.additional_endpoints"
	complianceKey := "compliance_config.endpoints.additional_endpoints"
	config.SetInTest(cwsKey, []any{map[string]any{"host": "org1.datadoghq.com", "api_key": "DELA[org-uuid-1, oidc]"}})
	rec := newRecordingComponent()
	require.NoError(t, configureDelegatedAuth(context.Background(), config, rec))
	require.Empty(t, output.String())

	// The resolved key replaces the directive, so the rescan no longer sees org-uuid-1 in config.
	config.SetInTest(cwsKey, []any{map[string]any{"host": "org1.datadoghq.com", "api_key": "resolved-api-key"}})
	config.SetInTest(complianceKey, []any{map[string]any{"host": "org2.datadoghq.com", "api_key": "DELA[org-uuid-2, oidc]"}})
	ConfigureDelegatedAuthEndpoints(context.Background(), config, rec)
	require.Len(t, rec.recorded, 2)
	assert.Contains(t, output.String(), complianceKey+"[0], "+cwsKey+"[0] read the same oidc token file")

	// Another component has its own registrations and does not inherit these.
	output.Reset()
	loggedOIDCTokenFileConflicts.Clear()
	ConfigureDelegatedAuthEndpoints(context.Background(), config, newRecordingComponent())
	assert.Empty(t, output.String())
}

func TestOIDCLateDirectiveConflictingWithPrimaryOrgLogsError(t *testing.T) {
	output := captureErrorLogs(t)
	config := oidcConfFromYAML(t, `
delegated_auth:
  provider: oidc
  org_uuid: org-uuid-1
  oidc:
    token_file: /tokens/default
`)
	config.SetInTest("runtime_security_config.endpoints.additional_endpoints",
		[]any{map[string]any{"host": "org2.datadoghq.com", "api_key": "DELA[org-uuid-2, oidc]"}})
	rec := newRecordingComponent()
	ConfigureDelegatedAuthEndpoints(context.Background(), config, rec)
	require.Len(t, rec.recorded, 1, "the rescan registers only the directive")
	assert.Contains(t, output.String(), "delegated_auth.org_uuid, runtime_security_config.endpoints.additional_endpoints[0] read the same oidc token file")
}

func TestOIDCDirectiveWithoutTokenFileForItsOrg(t *testing.T) {
	directive, ok := parseDelaDirective("DELA[org-uuid-2, oidc]")
	require.True(t, ok)
	_, err := providerConfigForDirective(directive, &cloudauthconfig.OIDCProviderConfig{TokenFiles: map[string]string{"org-uuid-1": absPath("/tokens/org-1")}})
	assert.ErrorContains(t, err, "requires a token file for the org")

	cfg, err := providerConfigForDirective(directive, &cloudauthconfig.OIDCProviderConfig{TokenFiles: map[string]string{"org-uuid-2": absPath("/tokens/org-2")}})
	require.NoError(t, err)
	assert.Equal(t, &cloudauthconfig.OIDCProviderConfig{TokenFile: absPath("/tokens/org-2")}, cfg)
}

func TestOIDCPrimaryWithoutTokenFileForItsOrgIsSkipped(t *testing.T) {
	output := captureErrorLogs(t)
	config := oidcConfFromYAML(t, `
delegated_auth:
  provider: oidc
  org_uuid: org-uuid-1
  oidc:
    token_file: ""
    token_files:
      org-uuid-2: /tokens/org-2
logs_config:
  delegated_auth:
    org_uuid: org-uuid-2
`)
	rec := newRecordingComponent()
	require.NoError(t, configureDelegatedAuth(context.Background(), config, rec))

	require.Len(t, rec.recorded, 1, "only the org with a token file registers")
	assert.Equal(t, "org-uuid-2", rec.recorded[0].OrgUUID)
	assert.Equal(t, 1, strings.Count(output.String(), "\n"), output.String())
	assert.Contains(t, output.String(), "requires a token file for the org")
	assert.Contains(t, output.String(), "'api_key' keeps its statically configured value")
}

func TestOIDCPrimaryWithRelativeTokenFileIsSkipped(t *testing.T) {
	output := captureErrorLogs(t)
	config := confFromYAML(t, `
delegated_auth:
  provider: oidc
  org_uuid: org-uuid-1
  oidc:
    token_file: tokens/default
`)
	rec := newRecordingComponent()
	require.NoError(t, configureDelegatedAuth(context.Background(), config, rec))

	assert.Empty(t, rec.recorded)
	assert.Contains(t, output.String(), "must be an absolute path")
}
