// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build test

package converterimpl

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/confmaputils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/confmap"
	"go.opentelemetry.io/collector/confmap/provider/envprovider"
	"go.opentelemetry.io/collector/confmap/provider/fileprovider"
	"go.opentelemetry.io/collector/confmap/provider/httpprovider"
	"go.opentelemetry.io/collector/confmap/provider/httpsprovider"
	"go.opentelemetry.io/collector/confmap/provider/yamlprovider"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type mockHostname struct {
	hostname string
	err      error
}

func (m *mockHostname) Get(_ context.Context) (string, error) {
	return m.hostname, m.err
}

func (m *mockHostname) GetWithProvider(_ context.Context) (hostnameinterface.Data, error) {
	return hostnameinterface.Data{Hostname: m.hostname, Provider: "mock"}, m.err
}

func (m *mockHostname) GetSafe(_ context.Context) string {
	return m.hostname
}

func uriFromFile(filename string) []string {
	return []string{filepath.Join("testdata", filename)}
}

func newResolver(uris []string) (*confmap.Resolver, error) {
	return confmap.NewResolver(confmap.ResolverSettings{
		URIs: uris,
		ProviderFactories: []confmap.ProviderFactory{
			fileprovider.NewFactory(),
			envprovider.NewFactory(),
			yamlprovider.NewFactory(),
			httpprovider.NewFactory(),
			httpsprovider.NewFactory(),
		},
		ConverterFactories: []confmap.ConverterFactory{},
		DefaultScheme:      "env",
	})
}

func TestNewComponent(t *testing.T) {
	_, err := NewComponent(Requires{})
	assert.NoError(t, err)
}

func TestConvert(t *testing.T) {
	t.Setenv("DD_API_KEY", "")
	t.Setenv("DD_SITE", "")
	tests := []struct {
		name           string
		provided       string
		expectedResult string
		agentConfig    string
		hostnameErr    bool
	}{
		{
			name:           "extensions/ddflare-and-dd/datadog",
			provided:       "extensions/ddflare-and-dd/datadog/config.yaml",
			expectedResult: "extensions/ddflare-and-dd/datadog/config-result.yaml",
			agentConfig:    "extensions/ddflare-and-dd/datadog/acfg.yaml",
		},

		{
			name:           "extensions/empty-extensions/ddflare",
			provided:       "extensions/empty-extensions/ddflare/config.yaml",
			expectedResult: "extensions/empty-extensions/ddflare/config-result.yaml",
		},
		{
			name:           "extensions/no-extensions/ddflare",
			provided:       "extensions/no-extensions/ddflare/config.yaml",
			expectedResult: "extensions/no-extensions/ddflare/config-result.yaml",
		},
		{
			name:           "extensions/other-extensions/ddflare",
			provided:       "extensions/other-extensions/ddflare/config.yaml",
			expectedResult: "extensions/other-extensions/ddflare/config-result.yaml",
		},
		{
			name:           "extensions/no-changes/ddflare",
			provided:       "extensions/no-changes/ddflare/config.yaml",
			expectedResult: "extensions/no-changes/ddflare/config.yaml",
		},
		{
			name:           "extensions/empty-extensions/datadog",
			provided:       "extensions/empty-extensions/datadog/config.yaml",
			expectedResult: "extensions/empty-extensions/datadog/config-result.yaml",
			agentConfig:    "extensions/empty-extensions/datadog/acfg.yaml",
		},
		{
			name:           "extensions/empty-extensions/dd-no-api",
			provided:       "extensions/empty-extensions/dd-no-api/config.yaml",
			expectedResult: "extensions/empty-extensions/dd-no-api/config-result.yaml",
			agentConfig:    "extensions/empty-extensions/dd-no-api/acfg.yaml",
		},
		{
			name:           "extensions/no-extensions/datadog",
			provided:       "extensions/no-extensions/datadog/config.yaml",
			expectedResult: "extensions/no-extensions/datadog/config-result.yaml",
			agentConfig:    "extensions/no-extensions/datadog/acfg.yaml",
		},
		{
			name:           "extensions/no-extensions/datadog-gateway",
			provided:       "extensions/no-extensions/datadog-gateway/config.yaml",
			expectedResult: "extensions/no-extensions/datadog-gateway/config-result.yaml",
			agentConfig:    "extensions/no-extensions/datadog-gateway/acfg.yaml",
		},
		{
			name:           "extensions/other-extensions/datadog",
			provided:       "extensions/other-extensions/datadog/config.yaml",
			expectedResult: "extensions/other-extensions/datadog/config-result.yaml",
			agentConfig:    "extensions/other-extensions/datadog/acfg.yaml",
		},
		{
			name:           "extensions/other-extensions/datadog-site",
			provided:       "extensions/other-extensions/datadog-site/config.yaml",
			expectedResult: "extensions/other-extensions/datadog-site/config-result.yaml",
			agentConfig:    "extensions/other-extensions/datadog-site/acfg.yaml",
		},
		{
			name:           "extensions/other-extensions/dd-bad-api",
			provided:       "extensions/other-extensions/dd-bad-api/config.yaml",
			expectedResult: "extensions/other-extensions/dd-bad-api/config-result.yaml",
			agentConfig:    "extensions/other-extensions/dd-bad-api/acfg.yaml",
		},
		{
			name:           "extensions/other-extensions/dd-wired",
			provided:       "extensions/other-extensions/dd-wired/config.yaml",
			expectedResult: "extensions/other-extensions/dd-wired/config-result.yaml",
			agentConfig:    "extensions/other-extensions/dd-wired/acfg.yaml",
		},
		{
			name:           "extensions/reuse-unwired/all-extensions",
			provided:       "extensions/reuse-unwired/all-extensions/config.yaml",
			expectedResult: "extensions/reuse-unwired/all-extensions/config-result.yaml",
			agentConfig:    "extensions/reuse-unwired/all-extensions/acfg.yaml",
		},
		{
			name:           "extensions/reuse-unwired/duplicates",
			provided:       "extensions/reuse-unwired/duplicates/config.yaml",
			expectedResult: "extensions/reuse-unwired/duplicates/config-result.yaml",
			agentConfig:    "extensions/reuse-unwired/duplicates/acfg.yaml",
		},
		{
			name:           "extensions/no-changes/datadog",
			provided:       "extensions/no-changes/datadog/config.yaml",
			expectedResult: "extensions/no-changes/datadog/config.yaml",
			agentConfig:    "extensions/no-changes/datadog/acfg.yaml",
		},
		{
			name:           "processors/empty-processors",
			provided:       "processors/empty-processors/config.yaml",
			expectedResult: "processors/empty-processors/config-result.yaml",
		},
		{
			name:           "processors/no-processors",
			provided:       "processors/no-processors/config.yaml",
			expectedResult: "processors/no-processors/config-result.yaml",
		},
		{
			name:           "processors/other-processors",
			provided:       "processors/other-processors/config.yaml",
			expectedResult: "processors/other-processors/config-result.yaml",
		},
		{
			name:           "processors/no-processor-partial",
			provided:       "processors/no-processor-partial/config.yaml",
			expectedResult: "processors/no-processor-partial/config-result.yaml",
		},
		{
			name:           "processors/no-changes",
			provided:       "processors/no-changes/config.yaml",
			expectedResult: "processors/no-changes/config-result.yaml",
		},
		{
			name:           "receivers/empty-receivers",
			provided:       "receivers/empty-receivers/config.yaml",
			expectedResult: "receivers/empty-receivers/config-result.yaml",
		},
		{
			name:           "receivers/job-name-change",
			provided:       "receivers/job-name-change/config.yaml",
			expectedResult: "receivers/job-name-change/config-result.yaml",
		},
		{
			name:           "receivers/no-changes",
			provided:       "receivers/no-changes/config.yaml",
			expectedResult: "receivers/no-changes/config-result.yaml",
		},
		{
			name:           "receivers/no-changes-multiple-dd",
			provided:       "receivers/no-changes-multiple-dd/config.yaml",
			expectedResult: "receivers/no-changes-multiple-dd/config-result.yaml",
		},
		{
			name:           "receivers/multi-dd-same-pipeline",
			provided:       "receivers/multi-dd-same-pipeline/config.yaml",
			expectedResult: "receivers/multi-dd-same-pipeline/config-result.yaml",
		},
		{
			name:           "receivers/no-prometheus-receiver",
			provided:       "receivers/no-prometheus-receiver/config.yaml",
			expectedResult: "receivers/no-prometheus-receiver/config-result.yaml",
		},
		{
			name:           "receivers/no-prom-multi-dd",
			provided:       "receivers/no-prom-multi-dd/config.yaml",
			expectedResult: "receivers/no-prom-multi-dd/config-result.yaml",
		},
		{
			name:           "receivers/no-prom-not-default-addr",
			provided:       "receivers/no-prom-not-default-addr/config.yaml",
			expectedResult: "receivers/no-prom-not-default-addr/config-result.yaml",
		},
		{
			name:           "receivers/multi-dd-partial-prom",
			provided:       "receivers/multi-dd-partial-prom/config.yaml",
			expectedResult: "receivers/multi-dd-partial-prom/config-result.yaml",
		},
		{
			name:           "receivers/no-receivers-defined",
			provided:       "receivers/no-receivers-defined/config.yaml",
			expectedResult: "receivers/no-receivers-defined/config-result.yaml",
		},
		{
			name:           "receivers/empty-staticconfigs",
			provided:       "receivers/empty-staticconfigs/config.yaml",
			expectedResult: "receivers/empty-staticconfigs/config-result.yaml",
		},
		{
			name:           "receivers/missing-staticconfigs-section",
			provided:       "receivers/missing-staticconfigs-section/config.yaml",
			expectedResult: "receivers/missing-staticconfigs-section/config-result.yaml",
		},
		{
			name:           "processors/dd-connector",
			provided:       "processors/dd-connector/config.yaml",
			expectedResult: "processors/dd-connector/config-result.yaml",
		},
		{
			name:           "processors/dd-connector-multi-pipelines",
			provided:       "processors/dd-connector-multi-pipelines/config.yaml",
			expectedResult: "processors/dd-connector-multi-pipelines/config-result.yaml",
		},
		{
			name:           "dd-core-cfg/apikey/empty-string",
			provided:       "dd-core-cfg/apikey/empty-string/config.yaml",
			expectedResult: "dd-core-cfg/apikey/empty-string/config-result.yaml",
			agentConfig:    "dd-core-cfg/apikey/empty-string/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/apikey/unset",
			provided:       "dd-core-cfg/apikey/unset/config.yaml",
			expectedResult: "dd-core-cfg/apikey/unset/config-result.yaml",
			agentConfig:    "dd-core-cfg/apikey/unset/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/apikey/unset-number",
			provided:       "dd-core-cfg/apikey/unset-number/config.yaml",
			expectedResult: "dd-core-cfg/apikey/unset-number/config-result.yaml",
			agentConfig:    "dd-core-cfg/apikey/unset-number/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/apikey/secret",
			provided:       "dd-core-cfg/apikey/secret/config.yaml",
			expectedResult: "dd-core-cfg/apikey/secret/config-result.yaml",
			agentConfig:    "dd-core-cfg/apikey/secret/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/apikey/api-set-no-key",
			provided:       "dd-core-cfg/apikey/api-set-no-key/config.yaml",
			expectedResult: "dd-core-cfg/apikey/api-set-no-key/config-result.yaml",
			agentConfig:    "dd-core-cfg/apikey/api-set-no-key/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/apikey/no-api-key-section",
			provided:       "dd-core-cfg/apikey/no-api-key-section/config.yaml",
			expectedResult: "dd-core-cfg/apikey/no-api-key-section/config-result.yaml",
			agentConfig:    "dd-core-cfg/apikey/no-api-key-section/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/apikey/multiple-dd-exporter",
			provided:       "dd-core-cfg/apikey/multiple-dd-exporter/config.yaml",
			expectedResult: "dd-core-cfg/apikey/multiple-dd-exporter/config-result.yaml",
			agentConfig:    "dd-core-cfg/apikey/multiple-dd-exporter/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/site/empty-string",
			provided:       "dd-core-cfg/site/empty-string/config.yaml",
			expectedResult: "dd-core-cfg/site/empty-string/config-result.yaml",
			agentConfig:    "dd-core-cfg/site/empty-string/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/site/multiple-dd-exporter",
			provided:       "dd-core-cfg/site/multiple-dd-exporter/config.yaml",
			expectedResult: "dd-core-cfg/site/multiple-dd-exporter/config-result.yaml",
			agentConfig:    "dd-core-cfg/site/multiple-dd-exporter/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/site/no-api-site-section",
			provided:       "dd-core-cfg/site/no-api-site-section/config.yaml",
			expectedResult: "dd-core-cfg/site/no-api-site-section/config-result.yaml",
			agentConfig:    "dd-core-cfg/site/no-api-site-section/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/site/unset",
			provided:       "dd-core-cfg/site/unset/config.yaml",
			expectedResult: "dd-core-cfg/site/unset/config-result.yaml",
			agentConfig:    "dd-core-cfg/site/unset/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/site/unset-core-mptystr-col",
			provided:       "dd-core-cfg/site/unset-core-mptystr-col/config.yaml",
			expectedResult: "dd-core-cfg/site/unset-core-mptystr-col/config-result.yaml",
			agentConfig:    "dd-core-cfg/site/unset-core-mptystr-col/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/site/api-set-no-site",
			provided:       "dd-core-cfg/site/api-set-no-site/config.yaml",
			expectedResult: "dd-core-cfg/site/api-set-no-site/config-result.yaml",
			agentConfig:    "dd-core-cfg/site/api-set-no-site/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/all/no-overrides",
			provided:       "dd-core-cfg/all/no-overrides/config.yaml",
			expectedResult: "dd-core-cfg/all/no-overrides/config-result.yaml",
			agentConfig:    "dd-core-cfg/all/no-overrides/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/all/api-section",
			provided:       "dd-core-cfg/all/api-section/config.yaml",
			expectedResult: "dd-core-cfg/all/api-section/config-result.yaml",
			agentConfig:    "dd-core-cfg/all/api-section/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/all/key-site-section",
			provided:       "dd-core-cfg/all/key-site-section/config.yaml",
			expectedResult: "dd-core-cfg/all/key-site-section/config-result.yaml",
			agentConfig:    "dd-core-cfg/all/key-site-section/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/all/no-api-section",
			provided:       "dd-core-cfg/all/no-api-section/config.yaml",
			expectedResult: "dd-core-cfg/all/no-api-section/config-result.yaml",
			agentConfig:    "dd-core-cfg/all/no-api-section/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/none",
			provided:       "dd-core-cfg/none/config.yaml",
			expectedResult: "dd-core-cfg/none/config-result.yaml",
			agentConfig:    "dd-core-cfg/none/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/env/no-profiler-options",
			provided:       "dd-core-cfg/env/no-profiler-options/config.yaml",
			expectedResult: "dd-core-cfg/env/no-profiler-options/config-result.yaml",
			agentConfig:    "dd-core-cfg/env/no-profiler-options/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/env/no-env",
			provided:       "dd-core-cfg/env/no-env/config.yaml",
			expectedResult: "dd-core-cfg/env/no-env/config-result.yaml",
			agentConfig:    "dd-core-cfg/env/no-env/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/env/no-override",
			provided:       "dd-core-cfg/env/no-override/config.yaml",
			expectedResult: "dd-core-cfg/env/no-override/config-result.yaml",
			agentConfig:    "dd-core-cfg/env/no-override/acfg.yaml",
		},
		{
			name:           "dd-core-cfg/env/empty-profiler-options",
			provided:       "dd-core-cfg/env/empty-profiler-options/config.yaml",
			expectedResult: "dd-core-cfg/env/empty-profiler-options/config-result.yaml",
			agentConfig:    "dd-core-cfg/env/empty-profiler-options/acfg.yaml",
		},
		{
			name:           "features/all-features",
			provided:       "features/all-features/config.yaml",
			expectedResult: "features/all-features/config-result.yaml",
			agentConfig:    "features/all-features/acfg.yaml",
		},
		{
			name:           "features/all-extensions-only",
			provided:       "features/all-extensions-only/config.yaml",
			expectedResult: "features/all-extensions-only/config-result.yaml",
			agentConfig:    "features/all-extensions-only/acfg.yaml",
		},
		{
			name:           "features/some-extensions-only",
			provided:       "features/some-extensions-only/config.yaml",
			expectedResult: "features/some-extensions-only/config-result.yaml",
			agentConfig:    "features/some-extensions-only/acfg.yaml",
		},
		{
			name:           "features/infraattributes-only",
			provided:       "features/infraattributes-only/config.yaml",
			expectedResult: "features/infraattributes-only/config-result.yaml",
			agentConfig:    "features/infraattributes-only/acfg.yaml",
		},
		{
			name:           "features/no-features",
			provided:       "features/no-features/config.yaml",
			expectedResult: "features/no-features/config.yaml",
			agentConfig:    "features/no-features/acfg.yaml",
		},
		{
			name:           "features/prometheus-only",
			provided:       "features/prometheus-only/config.yaml",
			expectedResult: "features/prometheus-only/config-result.yaml",
			agentConfig:    "features/prometheus-only/acfg.yaml",
		},
		{
			name:           "features/no-defined-features",
			provided:       "features/no-defined-features/config.yaml",
			expectedResult: "features/no-defined-features/config-result.yaml",
			agentConfig:    "features/no-defined-features/acfg.yaml",
		},
		{
			name:           "extensions/no-extensions/dd-no-hostname",
			provided:       "extensions/no-extensions/dd-no-hostname/config.yaml",
			expectedResult: "extensions/no-extensions/dd-no-hostname/config-result.yaml",
			agentConfig:    "extensions/no-extensions/dd-no-hostname/acfg.yaml",
			hostnameErr:    true,
		},
		// opamp auto-injection: standalone only, and mutually exclusive with the
		// datadog extension.
		{
			name:           "extensions/standalone/opamp-injected",
			provided:       "extensions/standalone/opamp-injected/config.yaml",
			expectedResult: "extensions/standalone/opamp-injected/config-result.yaml",
			agentConfig:    "extensions/standalone/opamp-injected/acfg.yaml",
		},
		{
			name:           "extensions/standalone/opamp-eu-site",
			provided:       "extensions/standalone/opamp-eu-site/config.yaml",
			expectedResult: "extensions/standalone/opamp-eu-site/config-result.yaml",
			agentConfig:    "extensions/standalone/opamp-eu-site/acfg.yaml",
		},
		{
			name:           "extensions/standalone/opamp-overrides",
			provided:       "extensions/standalone/opamp-overrides/config.yaml",
			expectedResult: "extensions/standalone/opamp-overrides/config-result.yaml",
			agentConfig:    "extensions/standalone/opamp-overrides/acfg.yaml",
		},
		{
			name:           "extensions/standalone/opamp-no-api-key",
			provided:       "extensions/standalone/opamp-no-api-key/config.yaml",
			expectedResult: "extensions/standalone/opamp-no-api-key/config-result.yaml",
			agentConfig:    "extensions/standalone/opamp-no-api-key/acfg.yaml",
		},
		{
			name:           "extensions/standalone/opamp-present",
			provided:       "extensions/standalone/opamp-present/config.yaml",
			expectedResult: "extensions/standalone/opamp-present/config-result.yaml",
			agentConfig:    "extensions/standalone/opamp-present/acfg.yaml",
		},
		{
			name:           "extensions/standalone/dd-secret",
			provided:       "extensions/standalone/dd-secret/config.yaml",
			expectedResult: "extensions/standalone/dd-secret/config-result.yaml",
			agentConfig:    "extensions/standalone/dd-secret/acfg.yaml",
		},
		{
			name:           "extensions/no-extensions/opamp-connected",
			provided:       "extensions/no-extensions/opamp-connected/config.yaml",
			expectedResult: "extensions/no-extensions/opamp-connected/config-result.yaml",
			agentConfig:    "extensions/no-extensions/opamp-connected/acfg.yaml",
		},
		{
			name:           "extensions/standalone/dogtel-injected",
			provided:       "extensions/standalone/dogtel-injected/config.yaml",
			expectedResult: "extensions/standalone/dogtel-injected/config-result.yaml",
			agentConfig:    "extensions/standalone/dogtel-injected/acfg.yaml",
		},
		{
			name:           "extensions/standalone/dogtel-no-inject",
			provided:       "extensions/standalone/dogtel-no-inject/config.yaml",
			expectedResult: "extensions/standalone/dogtel-no-inject/config-result.yaml",
			agentConfig:    "extensions/standalone/dogtel-no-inject/acfg.yaml",
		},
		{
			name:           "extensions/standalone/dogtel-present",
			provided:       "extensions/standalone/dogtel-present/config.yaml",
			expectedResult: "extensions/standalone/dogtel-present/config-result.yaml",
			agentConfig:    "extensions/standalone/dogtel-present/acfg.yaml",
		},
		{
			name:           "extensions/standalone/dogtel-wired",
			provided:       "extensions/standalone/dogtel-wired/config.yaml",
			expectedResult: "extensions/standalone/dogtel-wired/config-result.yaml",
			agentConfig:    "extensions/standalone/dogtel-wired/acfg.yaml",
		},
		// A user-declared datadog extension gets the resolved hostname in standalone
		// mode, unless it sets one itself (OTAGENT-1445).
		{
			name:           "extensions/standalone/dd-hostname",
			provided:       "extensions/standalone/dd-hostname/config.yaml",
			expectedResult: "extensions/standalone/dd-hostname/config-result.yaml",
			agentConfig:    "extensions/standalone/dd-hostname/acfg.yaml",
		},
		{
			name:           "extensions/standalone/dd-hostname-err",
			provided:       "extensions/standalone/dd-hostname-err/config.yaml",
			expectedResult: "extensions/standalone/dd-hostname-err/config-result.yaml",
			agentConfig:    "extensions/standalone/dd-hostname-err/acfg.yaml",
			hostnameErr:    true,
		},
		{
			// An empty body still gets the hostname, and no API key from the
			// exporter.
			name:           "extensions/standalone/dd-hostname-empty",
			provided:       "extensions/standalone/dd-hostname-empty/config.yaml",
			expectedResult: "extensions/standalone/dd-hostname-empty/config-result.yaml",
			agentConfig:    "extensions/standalone/dd-hostname-empty/acfg.yaml",
		},
		// cumulativetodelta auto-injection (OTAGENT-1128).
		{
			name:           "cumulativetodelta/injected",
			provided:       "cumulativetodelta/injected/config.yaml",
			expectedResult: "cumulativetodelta/injected/config-result.yaml",
			agentConfig:    "cumulativetodelta/injected/acfg.yaml",
		},
		{
			// No-op expected: a user-defined cumulativetodelta is already present, so
			// the provided config doubles as the expected result (no injection).
			name:           "cumulativetodelta/dedup",
			provided:       "cumulativetodelta/dedup/config.yaml",
			expectedResult: "cumulativetodelta/dedup/config.yaml",
			agentConfig:    "cumulativetodelta/dedup/acfg.yaml",
		},
		{
			// Same, with the processor declared under its current name.
			name:           "cumulativetodelta/dedup-new-name",
			provided:       "cumulativetodelta/dedup-new-name/config.yaml",
			expectedResult: "cumulativetodelta/dedup-new-name/config.yaml",
			agentConfig:    "cumulativetodelta/dedup-new-name/acfg.yaml",
		},
		{
			// Named instances under either name, and the instance injected by this
			// or an older converter, all dedup; only the bare pipeline gets one.
			name:           "cumulativetodelta/dedup-aliases",
			provided:       "cumulativetodelta/dedup-aliases/config.yaml",
			expectedResult: "cumulativetodelta/dedup-aliases/config-result.yaml",
			agentConfig:    "cumulativetodelta/dedup-aliases/acfg.yaml",
		},
		{
			name:           "cumulativetodelta/metrics-only",
			provided:       "cumulativetodelta/metrics-only/config.yaml",
			expectedResult: "cumulativetodelta/metrics-only/config-result.yaml",
			agentConfig:    "cumulativetodelta/metrics-only/acfg.yaml",
		},
		{
			// No-op expected: the metrics pipeline has no datadog exporter, so the
			// provided config doubles as the expected result (no injection).
			name:           "cumulativetodelta/no-dd-exporter",
			provided:       "cumulativetodelta/no-dd-exporter/config.yaml",
			expectedResult: "cumulativetodelta/no-dd-exporter/config.yaml",
			agentConfig:    "cumulativetodelta/no-dd-exporter/acfg.yaml",
		},
		{
			name:           "cumulativetodelta/mixed-exporters",
			provided:       "cumulativetodelta/mixed-exporters/config.yaml",
			expectedResult: "cumulativetodelta/mixed-exporters/config-result.yaml",
			agentConfig:    "cumulativetodelta/mixed-exporters/acfg.yaml",
		},
		{
			name:           "cumulativetodelta/multi-metrics",
			provided:       "cumulativetodelta/multi-metrics/config.yaml",
			expectedResult: "cumulativetodelta/multi-metrics/config-result.yaml",
			agentConfig:    "cumulativetodelta/multi-metrics/acfg.yaml",
		},
		{
			name:           "cumulativetodelta/feature-disabled",
			provided:       "cumulativetodelta/feature-disabled/config.yaml",
			expectedResult: "cumulativetodelta/feature-disabled/config-result.yaml",
			agentConfig:    "cumulativetodelta/feature-disabled/acfg.yaml",
		},
		{
			name:           "cumulativetodelta/no-processors-section",
			provided:       "cumulativetodelta/no-processors-section/config.yaml",
			expectedResult: "cumulativetodelta/no-processors-section/config-result.yaml",
			agentConfig:    "cumulativetodelta/no-processors-section/acfg.yaml",
		},
		// DaemonSet in the DaemonSet+Gateway setup (OTAGENT-1179).
		{
			name:           "cumulativetodelta/daemonset",
			provided:       "cumulativetodelta/daemonset/config.yaml",
			expectedResult: "cumulativetodelta/daemonset/config-result.yaml",
			agentConfig:    "cumulativetodelta/daemonset/acfg.yaml",
		},
		{
			name:           "cumulativetodelta/daemonset-exporters",
			provided:       "cumulativetodelta/daemonset-exporters/config.yaml",
			expectedResult: "cumulativetodelta/daemonset-exporters/config-result.yaml",
			agentConfig:    "cumulativetodelta/daemonset-exporters/acfg.yaml",
		},
		{
			// No-op expected: the provided config doubles as the expected result.
			name:           "cumulativetodelta/daemonset-flag-off",
			provided:       "cumulativetodelta/daemonset-flag-off/config.yaml",
			expectedResult: "cumulativetodelta/daemonset-flag-off/config.yaml",
			agentConfig:    "cumulativetodelta/daemonset-flag-off/acfg.yaml",
		},
		{
			// No-op expected: the provided config doubles as the expected result.
			name:           "cumulativetodelta/daemonset-no-feature",
			provided:       "cumulativetodelta/daemonset-no-feature/config.yaml",
			expectedResult: "cumulativetodelta/daemonset-no-feature/config.yaml",
			agentConfig:    "cumulativetodelta/daemonset-no-feature/acfg.yaml",
		},
		{
			name:           "cumulativetodelta/daemonset-mixed",
			provided:       "cumulativetodelta/daemonset-mixed/config.yaml",
			expectedResult: "cumulativetodelta/daemonset-mixed/config-result.yaml",
			agentConfig:    "cumulativetodelta/daemonset-mixed/acfg.yaml",
		},
		{
			// Interaction of the datadog and Gateway rules: a mixed pipeline, a
			// datadog-only pipeline and a Gateway-only pipeline each get the
			// processor exactly once, defined a single time under processors.
			name:           "cumulativetodelta/daemonset-with-datadog",
			provided:       "cumulativetodelta/daemonset-with-datadog/config.yaml",
			expectedResult: "cumulativetodelta/daemonset-with-datadog/config-result.yaml",
			agentConfig:    "cumulativetodelta/daemonset-with-datadog/acfg.yaml",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := Requires{}
			if tc.agentConfig != "" {
				f, err := os.ReadFile(uriFromFile(tc.agentConfig)[0])
				require.NoError(t, err)
				acfg := config.NewMockFromYAML(t, string(f))
				r.Conf = acfg
				if tc.hostnameErr {
					r.Hostname = &mockHostname{hostname: "", err: errors.New("hostname resolution failed")}
				} else {
					r.Hostname = &mockHostname{hostname: "test-host"}
				}
			}
			converter, err := NewComponent(r)
			require.NoError(t, err)

			resolver, err := newResolver(uriFromFile(tc.provided))
			require.NoError(t, err)
			conf, err := resolver.Resolve(context.Background())
			require.NoError(t, err)

			converter.Convert(context.Background(), conf)

			resolverResult, err := newResolver(uriFromFile(tc.expectedResult))
			require.NoError(t, err)
			confResult, err := resolverResult.Resolve(context.Background())
			require.NoError(t, err)

			assert.Equal(t, confResult.ToStringMap(), conf.ToStringMap())
		})
	}

	// test using newConverter function to simulate ocb environment
	nopLogger := zap.NewNop()
	for _, tc := range tests {
		if tc.agentConfig != "" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			converter := newConverter(confmap.ConverterSettings{Logger: nopLogger})

			resolver, err := newResolver(uriFromFile(tc.provided))
			require.NoError(t, err)
			conf, err := resolver.Resolve(context.Background())
			require.NoError(t, err)

			converter.Convert(context.Background(), conf)

			resolverResult, err := newResolver(uriFromFile(tc.expectedResult))
			require.NoError(t, err)
			confResult, err := resolverResult.Resolve(context.Background())
			require.NoError(t, err)

			assert.Equal(t, confResult.ToStringMap(), conf.ToStringMap())
		})
	}
}

func TestConvert_APIKeyFromEnvVar(t *testing.T) {
	t.Setenv("DD_API_KEY", "123456")
	t.Setenv("DD_SITE", "")
	converter, err := NewComponent(Requires{Conf: config.NewMock(t), Hostname: &mockHostname{hostname: "test-host"}})
	assert.NoError(t, err)

	resolver, err := newResolver(uriFromFile("dd-core-cfg/apikey/unset-number/config.yaml"))
	assert.NoError(t, err)
	conf, err := resolver.Resolve(context.Background())
	assert.NoError(t, err)

	converter.Convert(context.Background(), conf)

	resolverResult, err := newResolver(uriFromFile("dd-core-cfg/apikey/unset-number/config-result.yaml"))
	assert.NoError(t, err)
	confResult, err := resolverResult.Resolve(context.Background())
	assert.NoError(t, err)

	assert.Equal(t, confResult.ToStringMap(), conf.ToStringMap())
}

// TestConvert_OpAMPHeaderSecretHandle covers the opamp DD-API-KEY header
// replacement. It is not a TestConvert case because the core config must hold
// the ENC[] handle in DD_API_KEY and the resolved key in a higher source, as
// secret resolution leaves it, which an acfg.yaml cannot express.
func TestConvert_OpAMPHeaderSecretHandle(t *testing.T) {
	const handle = "ENC[vault://dd-api-key]" // the handle in the opamp headers
	// apiKey values are written in order, so a higher source comes last.
	type sourcedValue struct {
		source pkgconfigmodel.Source
		value  string
	}
	tests := []struct {
		name     string
		envKey   string // DD_API_KEY, set before the config is loaded
		apiKey   []sourcedValue
		replaced bool
	}{
		{
			// Standalone, DD_API_KEY=ENC[...] resolved by the otel-agent itself.
			name:     "header holds the DD_API_KEY handle the key was resolved from",
			envKey:   handle,
			apiKey:   []sourcedValue{{pkgconfigmodel.SourceSecret, "ggggg77777"}},
			replaced: true,
		},
		{
			// datadog.yaml holds the header's handle, but DD_API_KEY overrides it
			// with another one, which is the one that was resolved.
			name:     "header holds an overridden handle",
			envKey:   "ENC[vault://current-key]",
			apiKey:   []sourcedValue{{pkgconfigmodel.SourceFile, handle}, {pkgconfigmodel.SourceSecret, "ggggg77777"}},
			replaced: false,
		},
		{
			// The effective key is DD_API_KEY itself, an unresolved handle: it
			// was not resolved by this process, so the header's handle below it
			// is not trusted.
			name:     "effective key is another unresolved handle",
			envKey:   "ENC[vault://current-key]",
			apiKey:   []sourcedValue{{pkgconfigmodel.SourceFile, handle}},
			replaced: false,
		},
		{
			// A secret backend that returns another handle resolved nothing.
			name:     "resolved value is still a handle",
			envKey:   handle,
			apiKey:   []sourcedValue{{pkgconfigmodel.SourceSecret, "ENC[vault://still-a-handle]"}},
			replaced: false,
		},
		{
			// The otel-agent rewrites the file layer with the exporter key after
			// secret resolution, so a handle there may not be the resolved one.
			name:     "handle only in datadog.yaml",
			apiKey:   []sourcedValue{{pkgconfigmodel.SourceFile, handle}, {pkgconfigmodel.SourceSecret, "ggggg77777"}},
			replaced: false,
		},
		{
			// A plain DD_API_KEY was never resolved from the handle below it.
			name:     "plain DD_API_KEY over a handle in datadog.yaml",
			envKey:   "ggggg77777",
			apiKey:   []sourcedValue{{pkgconfigmodel.SourceFile, handle}},
			replaced: false,
		},
		{
			// Connected mode: the core Agent resolved the key from its own secret,
			// which may differ from this process' DD_API_KEY.
			name:     "key synced from the core Agent",
			envKey:   handle,
			apiKey:   []sourcedValue{{pkgconfigmodel.SourceLocalConfigProcess, "ggggg77777"}},
			replaced: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Isolate from the environment: an inherited DD_API_KEY would be a
			// config source of its own, and DD_SITE changes the opamp endpoint.
			t.Setenv("DD_SITE", "")
			t.Setenv("DD_API_KEY", tc.envKey)
			if tc.envKey == "" {
				os.Unsetenv("DD_API_KEY") // an empty env var would still be a value
			}
			acfg := config.NewMockFromYAML(t, `
otel_standalone: true
otelcollector:
  converter:
    features: [pprof, zpages, health_check, opamp]
`)
			for _, v := range tc.apiKey {
				acfg.Set("api_key", v.value, v.source)
			}
			converter, err := NewComponent(Requires{Conf: acfg, Hostname: &mockHostname{hostname: "test-host"}})
			require.NoError(t, err)

			resolver, err := newResolver(uriFromFile("extensions/standalone/opamp-secret/config.yaml"))
			require.NoError(t, err)
			conf, err := resolver.Resolve(context.Background())
			require.NoError(t, err)

			require.NoError(t, converter.Convert(context.Background(), conf))

			want := handle
			if tc.replaced {
				want = "ggggg77777"
			}
			assert.Equal(t, want, conf.Get("extensions::opamp::server::http::headers::DD-API-KEY"))
			assert.Equal(t, want, conf.Get("extensions::opamp/ws::server::ws::headers::dd-api-key"))
			wantPadded := " " + handle + " "
			if tc.replaced {
				wantPadded = want
			}
			assert.Equal(t, wantPadded, conf.Get("extensions::opamp/padded::server::http::headers::DD-API-KEY"))
			// Never replaced: another header, and a handle to another secret.
			assert.Equal(t, handle, conf.Get("extensions::opamp::server::http::headers::X-Other-Secret"))
			assert.Equal(t, "ENC[vault://other-org-key]", conf.Get("extensions::opamp/custom::server::http::headers::DD-API-KEY"))

			if tc.replaced {
				resolverResult, err := newResolver(uriFromFile("extensions/standalone/opamp-secret/config-result.yaml"))
				require.NoError(t, err)
				confResult, err := resolverResult.Resolve(context.Background())
				require.NoError(t, err)
				assert.Equal(t, confResult.ToStringMap(), conf.ToStringMap())
			}
		})
	}
}

func TestHostmetricsWarning(t *testing.T) {
	tests := []struct {
		name        string
		provided    string
		agentConfig string
		wantWarning bool
	}{
		{
			name:        "hostmetrics in connected mode emits warning",
			provided:    "receivers/hostmetrics-warning/connected/config.yaml",
			agentConfig: "receivers/hostmetrics-warning/connected/acfg.yaml",
			wantWarning: true,
		},
		{
			name:        "hostmetrics in standalone mode no warning",
			provided:    "receivers/hostmetrics-warning/standalone/config.yaml",
			agentConfig: "receivers/hostmetrics-warning/standalone/acfg.yaml",
			wantWarning: false,
		},
		{
			name:        "no hostmetrics in connected mode no warning",
			provided:    "receivers/hostmetrics-warning/no-hostmetrics/config.yaml",
			agentConfig: "receivers/hostmetrics-warning/no-hostmetrics/acfg.yaml",
			wantWarning: false,
		},
		{
			name:        "named hostmetrics instance in connected mode emits warning",
			provided:    "receivers/hostmetrics-warning/named-instance/config.yaml",
			agentConfig: "receivers/hostmetrics-warning/named-instance/acfg.yaml",
			wantWarning: true,
		},
		{
			name:        "host_metrics (current name) in connected mode emits warning",
			provided:    "receivers/hostmetrics-warning/new-name/config.yaml",
			agentConfig: "receivers/hostmetrics-warning/new-name/acfg.yaml",
			wantWarning: true,
		},
		{
			name:        "named host_metrics instance in connected mode emits warning",
			provided:    "receivers/hostmetrics-warning/new-named/config.yaml",
			agentConfig: "receivers/hostmetrics-warning/new-named/acfg.yaml",
			wantWarning: true,
		},
		{
			name:        "host_metrics in standalone mode no warning",
			provided:    "receivers/hostmetrics-warning/new-standalone/config.yaml",
			agentConfig: "receivers/hostmetrics-warning/new-standalone/acfg.yaml",
			wantWarning: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			observedCore, logs := observer.New(zapcore.WarnLevel)

			f, err := os.ReadFile(uriFromFile(tc.agentConfig)[0])
			require.NoError(t, err)
			acfg := config.NewMockFromYAML(t, string(f))

			conv := &ddConverter{
				coreConfig: acfg,
				hostname:   &mockHostname{hostname: "test-host"},
				logger:     zap.New(observedCore),
			}

			resolver, err := newResolver(uriFromFile(tc.provided))
			require.NoError(t, err)
			conf, err := resolver.Resolve(context.Background())
			require.NoError(t, err)

			conv.Convert(context.Background(), conf)

			hostmetricsWarnings := filterLogsBySubstring(logs, "hostmetrics")
			if tc.wantWarning {
				require.NotEmpty(t, hostmetricsWarnings, "expected a hostmetrics warning log")
				assert.Contains(t, hostmetricsWarnings[0].Message, "connected mode")
			} else {
				assert.Empty(t, hostmetricsWarnings, "expected no hostmetrics warning log")
			}
		})
	}
}

func TestCumulativeToDeltaMixedExporterWarning(t *testing.T) {
	tests := []struct {
		name        string
		provided    string
		agentConfig string
		substr      string
		wantWarning bool
	}{
		{
			name:        "mixed-exporter metrics pipeline warns and skips injection",
			provided:    "cumulativetodelta/mixed-exporters/config.yaml",
			agentConfig: "cumulativetodelta/mixed-exporters/acfg.yaml",
			substr:      "non-Datadog exporter",
			wantWarning: true,
		},
		{
			name:        "datadog-only metrics pipeline injects without warning",
			provided:    "cumulativetodelta/injected/config.yaml",
			agentConfig: "cumulativetodelta/injected/acfg.yaml",
			substr:      "non-Datadog exporter",
			wantWarning: false,
		},
		{
			name:        "gateway daemonset: mixed metrics pipeline warns and injects",
			provided:    "cumulativetodelta/daemonset-mixed/config.yaml",
			agentConfig: "cumulativetodelta/daemonset-mixed/acfg.yaml",
			substr:      "non-Gateway exporter",
			wantWarning: true,
		},
		{
			name:        "gateway daemonset: otlphttp-only metrics pipeline injects without warning",
			provided:    "cumulativetodelta/daemonset/config.yaml",
			agentConfig: "cumulativetodelta/daemonset/acfg.yaml",
			substr:      "non-Gateway exporter",
			wantWarning: false,
		},
		{
			name:        "gateway daemonset with datadog: mixed pipeline warns for the datadog rule",
			provided:    "cumulativetodelta/daemonset-with-datadog/config.yaml",
			agentConfig: "cumulativetodelta/daemonset-with-datadog/acfg.yaml",
			substr:      "non-Datadog exporter",
			wantWarning: true,
		},
		{
			name:        "gateway daemonset with datadog: mixed pipeline already has the processor, so the Gateway rule never warns",
			provided:    "cumulativetodelta/daemonset-with-datadog/config.yaml",
			agentConfig: "cumulativetodelta/daemonset-with-datadog/acfg.yaml",
			substr:      "non-Gateway exporter",
			wantWarning: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			observedCore, logs := observer.New(zapcore.WarnLevel)

			f, err := os.ReadFile(uriFromFile(tc.agentConfig)[0])
			require.NoError(t, err)
			acfg := config.NewMockFromYAML(t, string(f))

			conv := &ddConverter{
				coreConfig: acfg,
				hostname:   &mockHostname{hostname: "test-host"},
				logger:     zap.New(observedCore),
			}

			resolver, err := newResolver(uriFromFile(tc.provided))
			require.NoError(t, err)
			conf, err := resolver.Resolve(context.Background())
			require.NoError(t, err)

			conv.Convert(context.Background(), conf)

			warnings := filterLogsBySubstring(logs, tc.substr)
			if tc.wantWarning {
				assert.NotEmpty(t, warnings, "expected a mixed-exporter warning log")
				assert.Contains(t, warnings[0].Message, "cumulativetodelta")
			} else {
				assert.Empty(t, warnings, "expected no mixed-exporter warning log")
			}
		})
	}
}

func filterLogsBySubstring(logs *observer.ObservedLogs, substr string) []observer.LoggedEntry {
	var filtered []observer.LoggedEntry
	for _, entry := range logs.All() {
		if entry.Level == zapcore.WarnLevel && strings.Contains(entry.Message, substr) {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

func TestFindExistingExtensionID(t *testing.T) {
	tests := []struct {
		name     string
		exts     map[string]any
		compName string
		want     string
	}{
		{"canonical wins over suffixed", map[string]any{"ddflare/z": nil, "ddflare/a": nil, "ddflare": nil}, "ddflare", "ddflare"},
		{"lexicographically-first when no canonical", map[string]any{"pprof/c": nil, "pprof/a": nil, "pprof/b": nil}, "pprof", "pprof/a"},
		{"single suffixed instance", map[string]any{"zpages/custom": nil}, "zpages", "zpages/custom"},
		{"no matching base name returns empty", map[string]any{"zpages/x": nil}, "pprof", ""},
		{"no extensions section returns empty", nil, "pprof", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := map[string]any{}
			if tt.exts != nil {
				m["extensions"] = tt.exts
			}
			assert.Equal(t, tt.want, findExistingExtensionID(m, tt.compName))
		})
	}
}

func TestReuseExtension(t *testing.T) {
	c := &ddConverter{logger: zap.NewNop()}

	t.Run("wires an existing unwired extension into service::extensions", func(t *testing.T) {
		m := map[string]any{
			"extensions": map[string]any{"pprof/custom": nil},
			"service":    map[string]any{"extensions": []any{}},
		}
		assert.True(t, c.reuseExtension(m, "pprof"))
		assert.Equal(t, []any{"pprof/custom"}, m["service"].(map[string]any)["extensions"])
	})

	t.Run("returns false without an existing extension", func(t *testing.T) {
		m := map[string]any{
			"service": map[string]any{"extensions": []any{}},
		}
		assert.False(t, c.reuseExtension(m, "pprof"))
	})

	t.Run("reports found and logs a warning when the service section is missing", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		c := &ddConverter{logger: zap.New(core)}
		m := map[string]any{
			"extensions": map[string]any{"pprof/custom": nil},
		}
		// Found (so the caller must not add a duplicate), left unwired, but no
		// longer silent: a warning is emitted.
		assert.True(t, c.reuseExtension(m, "pprof"))
		_, hasService := m["service"]
		assert.False(t, hasService)
		assert.NotEmpty(t, filterLogsBySubstring(logs, "Could not wire existing extension"))
	})
}

func TestIsComponentType(t *testing.T) {
	tests := []struct {
		fullName, typ string
		want          bool
	}{
		{"cumulative_to_delta", "cumulative_to_delta", true},
		{"cumulative_to_delta/x", "cumulative_to_delta", true},
		{"cumulativetodelta", "cumulative_to_delta", true},
		{"cumulativetodelta/x", "cumulative_to_delta", true},
		{"hostmetrics/x", "host_metrics", true},
		{"datadog/x", "datadog", true},
		// The base name must match exactly, not as a prefix.
		{"cumulative_to_delta_extra", "cumulative_to_delta", false},
		{"cumulativetodeltax", "cumulative_to_delta", false},
		// Aliases map a deprecated name to the current one only; callers pass current names.
		{"cumulative_to_delta", "cumulativetodelta", false},
		{"delta_to_rate", "cumulative_to_delta", false},
		{"", "cumulative_to_delta", false},
	}
	for _, tt := range tests {
		t.Run(tt.fullName+"_"+tt.typ, func(t *testing.T) {
			assert.Equal(t, tt.want, isComponentType(tt.fullName, tt.typ))
		})
	}
}

func TestWireExtensionIDToPipeline_MalformedExtensions(t *testing.T) {
	t.Run("service::extensions is a map instead of list - returns error and preserves value", func(t *testing.T) {
		original := confmaputils.ConfMap{"pprof": confmaputils.ConfMap{}}
		m := confmaputils.ConfMap{
			"service": confmaputils.ConfMap{
				"extensions": original,
			},
		}
		err := wireExtensionIDToPipeline(m, "dd/dd-autoconfigured")
		assert.Error(t, err)
		assert.Equal(t, original, m["service"].(confmaputils.ConfMap)["extensions"])
	})
}

func TestAddComponentToConfig_MalformedType(t *testing.T) {
	t.Run("comp.Type exists as a list instead of map - returns early and preserves value", func(t *testing.T) {
		original := []any{"batch"}
		m := confmaputils.ConfMap{
			"processors": original,
		}
		comp := component{Type: "processors", EnhancedName: "infraattributes/dd-autoconfigured"}
		addComponentToConfig(m, comp)
		assert.Equal(t, original, m["processors"])
	})
}

func TestAddComponentToPipeline_MalformedCases(t *testing.T) {
	comp := component{Type: "processors", EnhancedName: "infraattributes/dd-autoconfigured"}

	t.Run("service absent - not created", func(t *testing.T) {
		m := confmaputils.ConfMap{}
		addComponentToPipeline(m, comp, "metrics")
		_, hasService := m["service"]
		assert.False(t, hasService)
	})

	t.Run("service::pipelines absent - not created", func(t *testing.T) {
		m := confmaputils.ConfMap{
			"service": confmaputils.ConfMap{},
		}
		addComponentToPipeline(m, comp, "metrics")
		_, hasPipelines := m["service"].(confmaputils.ConfMap)["pipelines"]
		assert.False(t, hasPipelines)
	})

	t.Run("pipeline wrong type - not overwritten", func(t *testing.T) {
		original := "not-a-map"
		m := confmaputils.ConfMap{
			"service": confmaputils.ConfMap{
				"pipelines": confmaputils.ConfMap{
					"metrics": original,
				},
			},
		}
		addComponentToPipeline(m, comp, "metrics")
		pipeline := m["service"].(confmaputils.ConfMap)["pipelines"].(confmaputils.ConfMap)
		assert.Equal(t, original, pipeline["metrics"])
	})

	t.Run("pipeline slot wrong type - not overwritten", func(t *testing.T) {
		original := "batch"
		m := confmaputils.ConfMap{
			"service": confmaputils.ConfMap{
				"pipelines": confmaputils.ConfMap{
					"metrics": confmaputils.ConfMap{
						"processors": original,
					},
				},
			},
		}
		addComponentToPipeline(m, comp, "metrics")
		pipeline := m["service"].(confmaputils.ConfMap)["pipelines"].(confmaputils.ConfMap)["metrics"].(confmaputils.ConfMap)
		assert.Equal(t, original, pipeline["processors"])
	})
}
