// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2017-present Datadog, Inc.

//go:build kubeapiserver

package custommetrics

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	restful "github.com/emicklei/go-restful/v3"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/version"
	openapinamer "k8s.io/apiserver/pkg/endpoints/openapi"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/client-go/rest"
	builder2 "k8s.io/kube-openapi/pkg/builder"
	"k8s.io/kube-openapi/pkg/builder3"
	openapicommon "k8s.io/kube-openapi/pkg/common"
	"k8s.io/kube-openapi/pkg/common/restfuladapter"
	"k8s.io/kube-openapi/pkg/handler"
	"k8s.io/metrics/pkg/apis/external_metrics"
	"sigs.k8s.io/custom-metrics-apiserver/pkg/apiserver"
	basecmd "sigs.k8s.io/custom-metrics-apiserver/pkg/cmd"
	generatedcore "sigs.k8s.io/custom-metrics-apiserver/pkg/generated/openapi/core"
	generatedexternalmetrics "sigs.k8s.io/custom-metrics-apiserver/pkg/generated/openapi/externalmetrics"
	"sigs.k8s.io/custom-metrics-apiserver/pkg/provider"
	"sigs.k8s.io/custom-metrics-apiserver/pkg/provider/defaults"
)

type stubExternalMetricsProvider struct {
	defaults.DefaultExternalMetricsProvider
}

func (*stubExternalMetricsProvider) GetExternalMetric(_ context.Context, _ string, _ labels.Selector, _ provider.ExternalMetricInfo) (*external_metrics.ExternalMetricValueList, error) {
	return &external_metrics.ExternalMetricValueList{}, nil
}

// TestRetrySetup_SucceedsImmediately tests that the retrySetup function succeeds immediately.
func TestRetrySetup_SucceedsImmediately(t *testing.T) {
	backoff := wait.Backoff{Steps: 3, Duration: time.Millisecond, Factor: 2.0, Jitter: 0.0}
	calls := 0
	err := retrySetup(context.Background(), backoff, func(_ context.Context) error {
		calls++
		return nil
	})
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 call, got %d", calls)
	}
}

// TestRetrySetup_SucceedsAfterTransientFailures tests that the retrySetup function succeeds after transient failures.
func TestRetrySetup_SucceedsAfterTransientFailures(t *testing.T) {
	backoff := wait.Backoff{Steps: 5, Duration: time.Millisecond, Factor: 2.0, Jitter: 0.0}
	transient := errors.New("apiserver unavailable")
	calls := 0
	err := retrySetup(context.Background(), backoff, func(_ context.Context) error {
		calls++
		if calls < 3 {
			return transient
		}
		return nil
	})
	if err != nil {
		t.Fatalf("expected nil error after retries, got %v", err)
	}
	if calls != 3 {
		t.Fatalf("expected 3 calls, got %d", calls)
	}
}

// TestRetrySetup_ExhaustsRetries tests that the retrySetup function exhausts retries.
func TestRetrySetup_ExhaustsRetries(t *testing.T) {
	backoff := wait.Backoff{Steps: 3, Duration: time.Millisecond, Factor: 2.0, Jitter: 0.0}
	setupErr := errors.New("permanent-looking apiserver failure")
	calls := 0
	err := retrySetup(context.Background(), backoff, func(_ context.Context) error {
		calls++
		return setupErr
	})
	if err == nil {
		t.Fatal("expected error after exhausting retries, got nil")
	}
	if calls != 3 {
		t.Fatalf("expected 3 calls, got %d", calls)
	}
	if !errors.Is(err, setupErr) {
		t.Fatalf("expected wrapped setup error, got %v", err)
	}
}

func TestExternalMetricsAdapterFlagsMatchUpstream(t *testing.T) {
	upstream := &basecmd.AdapterBase{
		Name:    adapterName,
		FlagSet: pflag.NewFlagSet("upstream", pflag.ContinueOnError),
	}
	local := &externalMetricsAdapterBase{
		Name:    adapterName,
		FlagSet: pflag.NewFlagSet("local", pflag.ContinueOnError),
	}

	upstreamFlags := map[string]string{}
	upstream.Flags().VisitAll(func(f *pflag.Flag) {
		upstreamFlags[f.Name] = f.DefValue
	})

	localFlags := map[string]string{}
	local.Flags().VisitAll(func(f *pflag.Flag) {
		localFlags[f.Name] = f.DefValue
	})

	require.Equal(t, upstreamFlags, localFlags)
}

func TestSchemaVersionInfoCoversAllStructFields(t *testing.T) {
	def := schemaVersionInfo()
	typ := reflect.TypeOf(version.Info{})

	expectedProps := map[string]bool{}
	var expectedRequired []string
	for i := range typ.NumField() {
		f := typ.Field(i)
		tag := f.Tag.Get("json")
		name, opts, _ := strings.Cut(tag, ",")
		require.NotEmpty(t, name, "version.Info.%s should have a json tag", f.Name)
		expectedProps[name] = true
		if !strings.Contains(opts, "omitempty") {
			expectedRequired = append(expectedRequired, name)
		}
	}

	require.Len(t, def.Schema.Properties, len(expectedProps))
	for prop := range expectedProps {
		require.Contains(t, def.Schema.Properties, prop)
	}
	require.ElementsMatch(t, expectedRequired, def.Schema.Required)
}

func TestExternalMetricsOpenAPIMatchesUpstream(t *testing.T) {
	// Build a minimal CustomMetricsAdapterServer with only ExternalMetricsProvider,
	// matching cmd/cluster-agent/custommetrics/server.go (cmProvider == nil).
	genericCfg := genericapiserver.NewConfig(apiserver.Codecs)
	genericCfg.ExternalAddress = "localhost:443"
	genericCfg.LoopbackClientConfig = &rest.Config{}
	cfg := &apiserver.Config{GenericConfig: genericCfg}

	srv, err := cfg.Complete(nil).New(adapterName, nil, &stubExternalMetricsProvider{})
	require.NoError(t, err)

	webServices := srv.GenericAPIServer.Handler.GoRestfulContainer.RegisteredWebServices()
	require.NotEmpty(t, webServices)

	// Upstream AdapterBase merges generated/openapi/core + generated/openapi/externalmetrics
	// when only an ExternalMetricsProvider is installed.
	upstreamDefs := func(ref openapicommon.ReferenceCallback) map[string]openapicommon.OpenAPIDefinition {
		merged := generatedcore.GetOpenAPIDefinitions(ref)
		for k, v := range generatedexternalmetrics.GetOpenAPIDefinitions(ref) {
			merged[k] = v
		}
		return merged
	}

	local := &externalMetricsAdapterBase{Name: adapterName}
	localV2Cfg := local.defaultOpenAPIConfig()
	localV3Cfg := local.defaultOpenAPIV3Config()

	upstreamV2Cfg := genericapiserver.DefaultOpenAPIConfig(upstreamDefs, openapinamer.NewDefinitionNamer(apiserver.Scheme))
	upstreamV2Cfg.Info.Title = adapterName
	upstreamV2Cfg.Info.Version = adapterVersion

	upstreamV3Cfg := genericapiserver.DefaultOpenAPIV3Config(upstreamDefs, openapinamer.NewDefinitionNamer(apiserver.Scheme))
	upstreamV3Cfg.Info.Title = adapterName
	upstreamV3Cfg.Info.Version = adapterVersion

	// OpenAPI v2: exact JSON equivalence across all registered routes.
	adaptedAll := restfuladapter.AdaptWebServices(webServices)
	upstreamV2, err := builder2.BuildOpenAPISpecFromRoutes(adaptedAll, upstreamV2Cfg)
	require.NoError(t, err)
	upstreamV2.Definitions = handler.PruneDefaults(upstreamV2.Definitions)

	localV2, err := builder2.BuildOpenAPISpecFromRoutes(adaptedAll, localV2Cfg)
	require.NoError(t, err)
	localV2.Definitions = handler.PruneDefaults(localV2.Definitions)

	upstreamV2JSON, err := json.Marshal(upstreamV2)
	require.NoError(t, err)
	localV2JSON, err := json.Marshal(localV2)
	require.NoError(t, err)
	require.JSONEq(t, string(upstreamV2JSON), string(localV2JSON))

	// OpenAPI v3: exact JSON equivalence for every per-group WebService.
	for _, ws := range webServices {
		adapted := restfuladapter.AdaptWebServices([]*restful.WebService{ws})
		upstreamV3, err := builder3.BuildOpenAPISpecFromRoutes(adapted, upstreamV3Cfg)
		require.NoError(t, err, "upstream OpenAPI v3 failed for %s", ws.RootPath())
		localV3, err := builder3.BuildOpenAPISpecFromRoutes(adapted, localV3Cfg)
		require.NoError(t, err, "local OpenAPI v3 failed for %s", ws.RootPath())

		upstreamV3JSON, err := json.Marshal(upstreamV3)
		require.NoError(t, err)
		localV3JSON, err := json.Marshal(localV3)
		require.NoError(t, err)
		require.JSONEq(t, string(upstreamV3JSON), string(localV3JSON), "OpenAPI v3 mismatch for %s", ws.RootPath())
	}
}
