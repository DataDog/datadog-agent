// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package types

import (
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildURL(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		want        string
		wantErr     bool
	}{
		{
			name: "nominal case",
			annotations: map[string]string{
				"foo": "bar",
			},
			want: "http://%%host%%:%%port%%/metrics",
		},
		{
			name: "custom port",
			annotations: map[string]string{
				"foo":                "bar",
				"prometheus.io/port": "1337",
			},
			want: "http://%%host%%:1337/metrics",
		},
		{
			name: "custom path",
			annotations: map[string]string{
				"foo":                "bar",
				"prometheus.io/path": "/metrix",
			},
			want: "http://%%host%%:%%port%%/metrix",
		},
		{
			name: "custom port and path",
			annotations: map[string]string{
				"foo":                "bar",
				"prometheus.io/port": "1337",
				"prometheus.io/path": "/metrix",
			},
			want: "http://%%host%%:1337/metrix",
		},
		{
			name: "custom scheme, port and path with query",
			annotations: map[string]string{
				"prometheus.io/scheme": "https",
				"prometheus.io/port":   "65535",
				"prometheus.io/path":   "/federate?match[]=up&format=text",
			},
			want: "https://%%host%%:65535/federate?match[]=up&format=text",
		},
		{
			name: "upper case scheme is kept",
			annotations: map[string]string{
				"prometheus.io/scheme": "HTTPS",
				"prometheus.io/port":   "8443",
			},
			want: "HTTPS://%%host%%:8443/metrics",
		},
		{
			name: "empty path",
			annotations: map[string]string{
				"prometheus.io/port": "9102",
				"prometheus.io/path": "",
			},
			want: "http://%%host%%:9102",
		},
		{
			name: "port template variables",
			annotations: map[string]string{
				"prometheus.io/port": "%%port_metrics%%",
			},
			want: "http://%%host%%:%%port_metrics%%/metrics",
		},
		{
			name: "default port template variable",
			annotations: map[string]string{
				"prometheus.io/port": "%%port%%",
			},
			want: "http://%%host%%:%%port%%/metrics",
		},
		{
			name:        "path without leading slash",
			annotations: map[string]string{"prometheus.io/path": "metrics"},
			wantErr:     true,
		},
		{
			name:        "path starting with a query",
			annotations: map[string]string{"prometheus.io/path": "?format=text"},
			wantErr:     true,
		},
		{
			name:        "path starting with a fragment",
			annotations: map[string]string{"prometheus.io/path": "#metrics"},
			wantErr:     true,
		},
		{
			name:        "path continuing the port",
			annotations: map[string]string{"prometheus.io/path": "0/metrics"},
			wantErr:     true,
		},
		{
			name:        "port followed by a path",
			annotations: map[string]string{"prometheus.io/port": "8080/metrics"},
			wantErr:     true,
		},
		{
			name:        "port that is not a number",
			annotations: map[string]string{"prometheus.io/port": "http"},
			wantErr:     true,
		},
		{
			name:        "empty port",
			annotations: map[string]string{"prometheus.io/port": ""},
			wantErr:     true,
		},
		{
			name:        "signed port",
			annotations: map[string]string{"prometheus.io/port": "+8080"},
			wantErr:     true,
		},
		{
			name:        "port out of range",
			annotations: map[string]string{"prometheus.io/port": "65536"},
			wantErr:     true,
		},
		{
			name:        "template variable other than port",
			annotations: map[string]string{"prometheus.io/port": "%%env_METRICS_PORT%%"},
			wantErr:     true,
		},
		{
			name:        "port template variable followed by a path",
			annotations: map[string]string{"prometheus.io/port": "%%port_metrics%%/metrics"},
			wantErr:     true,
		},
		{
			name:        "unsupported scheme",
			annotations: map[string]string{"prometheus.io/scheme": "ftp"},
			wantErr:     true,
		},
		{
			name:        "scheme with a separator",
			annotations: map[string]string{"prometheus.io/scheme": "http:"},
			wantErr:     true,
		},
		{
			name:        "scheme with a slash",
			annotations: map[string]string{"prometheus.io/scheme": "https/"},
			wantErr:     true,
		},
		{
			name:        "scheme with a non-ASCII letter",
			annotations: map[string]string{"prometheus.io/scheme": "http\u017f"},
			wantErr:     true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := BuildURL(tt.annotations)
			if tt.wantErr {
				assert.Error(t, err)
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)

			ports := strings.NewReplacer("%%port%%", "8080", "%%port_metrics%%", "9090")
			wantPort := "8080"
			if p, ok := tt.annotations["prometheus.io/port"]; ok {
				wantPort = ports.Replace(p)
			}
			for _, host := range []string{"10.0.0.1", "[fd00::1]"} {
				resolved := ports.Replace(strings.ReplaceAll(got, "%%host%%", host))
				u, err := url.Parse(resolved)
				require.NoError(t, err, resolved)
				assert.Equal(t, host+":"+wantPort, u.Host, resolved)
				assert.Nil(t, u.User, resolved)
			}
		})
	}
}

func TestContainerRegex(t *testing.T) {
	ad := &ADConfig{}
	ad.setContainersRegex()
	assert.Nil(t, ad.ContainersRe)
	assert.False(t, ad.HasContainerNamesFilter())
	assert.True(t, ad.MatchContainer("a-random-string"))

	ad = &ADConfig{KubeContainerNames: []string{"foo"}}
	ad.setContainersRegex()
	assert.NotNil(t, ad.ContainersRe)
	assert.True(t, ad.HasContainerNamesFilter())
	assert.True(t, ad.MatchContainer("foo"))
	assert.False(t, ad.MatchContainer("bar"))

	ad = &ADConfig{KubeContainerNames: []string{"foo", "b*"}}
	ad.setContainersRegex()
	assert.NotNil(t, ad.ContainersRe)
	assert.True(t, ad.HasContainerNamesFilter())
	assert.True(t, ad.MatchContainer("foo"))
	assert.True(t, ad.MatchContainer("bar"))
}

func TestPrometheusIsMatchingAnnotations(t *testing.T) {
	tests := []struct {
		name           string
		promInclAnnot  PrometheusAnnotations
		svcAnnotations map[string]string
		want           bool
	}{
		{
			name:           "is prom service",
			promInclAnnot:  PrometheusAnnotations{"prometheus.io/scrape": "true"},
			svcAnnotations: map[string]string{"prometheus.io/scrape": "true", "foo": "bar"},
			want:           true,
		},
		{
			name:           "is not prom service",
			promInclAnnot:  PrometheusAnnotations{"prometheus.io/scrape": "true"},
			svcAnnotations: map[string]string{"foo": "bar"},
			want:           false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.promInclAnnot.IsMatchingAnnotations(tt.svcAnnotations))
		})
	}
}

func TestPrometheusAnnotationsDiffer(t *testing.T) {
	tests := []struct {
		name          string
		promInclAnnot PrometheusAnnotations
		first         map[string]string
		second        map[string]string
		want          bool
	}{
		{
			name:          "differ",
			promInclAnnot: PrometheusAnnotations{"prometheus.io/scrape": "true"},
			first:         map[string]string{"prometheus.io/scrape": "true", "foo": "bar"},
			second:        map[string]string{"prometheus.io/scrape": "false", "foo": "bar"},
			want:          true,
		},
		{
			name:          "no differ",
			promInclAnnot: PrometheusAnnotations{"prometheus.io/scrape": "true"},
			first:         map[string]string{"prometheus.io/scrape": "true", "foo": "bar"},
			second:        map[string]string{"prometheus.io/scrape": "true", "baz": "tar"},
			want:          false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.promInclAnnot.AnnotationsDiffer(tt.first, tt.second))
		})
	}
}

func TestPrometheusCheck_IsIncluded(t *testing.T) {
	tests := []struct {
		name        string
		adConfig    *ADConfig
		annotations map[string]string
		want        bool
	}{
		{
			name:     "Basic case",
			adConfig: DefaultPrometheusCheck.AD,
			annotations: map[string]string{
				"foo":                      "bar",
				PrometheusScrapeAnnotation: "true",
			},
			want: true,
		},
		{
			name:     "With excluded annotation",
			adConfig: DefaultPrometheusCheck.AD,
			annotations: map[string]string{
				"foo":                      "bar",
				PrometheusScrapeAnnotation: "false",
			},
			want: false,
		},
		{
			name:     "No relevant annotations",
			adConfig: DefaultPrometheusCheck.AD,
			annotations: map[string]string{
				"foo": "bar",
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pc := &PrometheusCheck{
				AD: tt.adConfig,
			}
			if got := pc.IsIncluded(tt.annotations); got != tt.want {
				t.Errorf("PrometheusCheck.IsIncluded() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPrometheusScrapeChecksTransformer(t *testing.T) {
	input := `[{"configurations":[{"timeout":5,"send_distribution_buckets":true}],"autodiscovery":{"kubernetes_container_names":["my-app"],"kubernetes_annotations":{"include":{"custom_label":"true"}}}}]`
	expected := []*PrometheusCheck{
		{
			Instances: []*OpenmetricsInstance{{Timeout: 5, DistributionBuckets: true}},
			AD:        &ADConfig{KubeContainerNames: []string{"my-app"}, KubeAnnotations: &InclExcl{Incl: map[string]string{"custom_label": "true"}}},
		},
	}

	value, _ := PrometheusScrapeChecksTransformer(input)
	assert.EqualValues(t, value, expected)
}
