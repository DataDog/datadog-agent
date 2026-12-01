// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks && kubeapiserver

package listeners

import (
	"sort"
	"testing"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/names"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	listv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	adtypes "github.com/DataDog/datadog-agent/comp/core/autodiscovery/common/types"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadfilterfxmock "github.com/DataDog/datadog-agent/comp/core/workloadfilter/fx-mock"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

func TestKubeEndpointServiceFilterTemplatesOverriddenChecks(t *testing.T) {
	endpointID := "kube_endpoint_uid://default/myservice/10.0.0.1"
	annotationRedis := integration.Config{
		Name:          "redisdb",
		Provider:      names.KubeEndpointSlices,
		Source:        "kube_endpoints:kube_endpoint_uid://default/myservice/",
		ADIdentifiers: []string{endpointID},
		Instances:     []integration.Data{integration.Data(`{"host":"%%host%%"}`)},
	}
	legacyAnnotationRedis := annotationRedis
	legacyAnnotationRedis.Provider = names.KubeEndpoints
	crRedis := annotationRedis
	crRedis.Provider = names.KubeEndpointSlicesCR
	crRedis.Source = "datadoginstrumentation:default/redis"
	crRedis.Instances = []integration.Data{integration.Data(`{"host":"%%host%%","source":"cr"}`)}
	crHTTP := crRedis
	crHTTP.Name = "http_check"

	tests := []struct {
		name    string
		configs []integration.Config
		want    []string
	}{
		{
			name:    "CR check without annotation is preserved",
			configs: []integration.Config{crRedis},
			want:    []string{names.KubeEndpointSlicesCR + "/redisdb"},
		},
		{
			name:    "EndpointSlice annotation overrides same CR integration",
			configs: []integration.Config{crRedis, annotationRedis},
			want:    []string{names.KubeEndpointSlices + "/redisdb"},
		},
		{
			name:    "legacy Endpoints annotation overrides same CR integration",
			configs: []integration.Config{crRedis, legacyAnnotationRedis},
			want:    []string{names.KubeEndpoints + "/redisdb"},
		},
		{
			name:    "different integrations coexist",
			configs: []integration.Config{crHTTP, annotationRedis},
			want: []string{
				names.KubeEndpointSlicesCR + "/http_check",
				names.KubeEndpointSlices + "/redisdb",
			},
		},
	}

	service := &KubeEndpointService{entity: endpointID}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			configs := make(map[string]integration.Config, len(tc.configs))
			for _, config := range tc.configs {
				configs[config.Digest()] = config
			}

			service.FilterTemplates(configs)

			got := make([]string, 0, len(configs))
			for _, config := range configs {
				got = append(got, config.Provider+"/"+config.Name)
			}
			assert.ElementsMatch(t, tc.want, got)
		})
	}
}

func TestProcessEndpoints(t *testing.T) {
	kep := &v1.Endpoints{
		ObjectMeta: metav1.ObjectMeta{
			ResourceVersion: "123",
			UID:             types.UID("endpoints-uid"),
			Name:            "myservice",
			Namespace:       "default",
		},
		Subsets: []v1.EndpointSubset{
			{
				Addresses: []v1.EndpointAddress{
					{IP: "10.0.0.1"},
					{IP: "10.0.0.2"},
				},
				Ports: []v1.EndpointPort{
					{Name: "port123", Port: 123},
					{Name: "port126", Port: 126},
				},
			},
		},
	}

	eps := processEndpoints(kep, []string{"foo:bar"}, workloadfilterfxmock.SetupMockFilter(t))

	// Sort eps to impose the order
	sort.Slice(eps, func(i, j int) bool {
		assert.Equal(t, 1, len(eps[i].hosts))
		assert.Equal(t, 1, len(eps[j].hosts))
		var keyi, keyj string
		for key := range eps[i].hosts {
			keyi = key
		}
		for key := range eps[j].hosts {
			keyj = key
		}
		return keyi < keyj
	})

	assert.Equal(t, "kube_endpoint_uid://default/myservice/10.0.0.1", eps[0].GetServiceID())

	adID := eps[0].GetADIdentifiers()
	assert.Equal(t, []string{"kube_endpoint_uid://default/myservice/10.0.0.1", string(adtypes.CelEndpointIdentifier)}, adID)

	hosts, err := eps[0].GetHosts()
	assert.NoError(t, err)
	assert.Equal(t, map[string]string{"endpoint": "10.0.0.1"}, hosts)

	ports, err := eps[0].GetPorts()
	assert.NoError(t, err)
	assert.Equal(t, []workloadmeta.ContainerPort{{Port: 123, Name: "port123"}, {Port: 126, Name: "port126"}}, ports)

	tags, err := eps[0].GetTags()
	assert.NoError(t, err)
	assert.Equal(t, []string{"kube_service:myservice", "kube_namespace:default", "kube_endpoint_ip:10.0.0.1", "foo:bar"}, tags)

	assert.Equal(t, "kube_endpoint_uid://default/myservice/10.0.0.2", eps[1].GetServiceID())

	namespaceName, err := eps[0].GetExtraConfig("namespace")
	assert.NoError(t, err)
	assert.Equal(t, "default", namespaceName)

	adID = eps[1].GetADIdentifiers()
	assert.NoError(t, err)
	assert.Equal(t, []string{"kube_endpoint_uid://default/myservice/10.0.0.2", string(adtypes.CelEndpointIdentifier)}, adID)

	hosts, err = eps[1].GetHosts()
	assert.NoError(t, err)
	assert.Equal(t, map[string]string{"endpoint": "10.0.0.2"}, hosts)

	ports, err = eps[1].GetPorts()
	assert.NoError(t, err)
	assert.Equal(t, []workloadmeta.ContainerPort{{Port: 123, Name: "port123"}, {Port: 126, Name: "port126"}}, ports)

	tags, err = eps[1].GetTags()
	assert.NoError(t, err)
	assert.Equal(t, []string{"kube_service:myservice", "kube_namespace:default", "kube_endpoint_ip:10.0.0.2", "foo:bar"}, tags)

	namespaceName, err = eps[1].GetExtraConfig("namespace")
	assert.NoError(t, err)
	assert.Equal(t, "default", namespaceName)
}

func TestSubsetsDiffer(t *testing.T) {
	for name, tc := range map[string]struct {
		first  *v1.Endpoints
		second *v1.Endpoints
		result bool
	}{
		"Same resversion": {
			first: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "123",
				},
			},
			second: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "123",
				},
			},
			result: false,
		},
		"Change resversion, same subsets": {
			first: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "123",
				},
				Subsets: []v1.EndpointSubset{
					{
						Addresses: []v1.EndpointAddress{
							{IP: "10.0.0.1", Hostname: "host1"},
							{IP: "10.0.0.2", Hostname: "host2"},
						},
						Ports: []v1.EndpointPort{
							{Name: "port1", Port: 123},
							{Name: "port2", Port: 126},
						},
					},
				},
			},
			second: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "124",
				},
				Subsets: []v1.EndpointSubset{
					{
						Addresses: []v1.EndpointAddress{
							{IP: "10.0.0.1", Hostname: "host1"},
							{IP: "10.0.0.2", Hostname: "host2"},
						},
						Ports: []v1.EndpointPort{
							{Name: "port1", Port: 123},
							{Name: "port2", Port: 126},
						},
					},
				},
			},
			result: false,
		},
		"Change IP": {
			first: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "123",
				},
				Subsets: []v1.EndpointSubset{
					{
						Addresses: []v1.EndpointAddress{
							{IP: "10.0.0.1", Hostname: "host1"},
							{IP: "10.0.0.2", Hostname: "host2"},
						},
						Ports: []v1.EndpointPort{
							{Name: "port1", Port: 123},
							{Name: "port2", Port: 126},
						},
					},
				},
			},
			second: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "124",
				},
				Subsets: []v1.EndpointSubset{
					{
						Addresses: []v1.EndpointAddress{
							{IP: "10.0.0.1", Hostname: "host1"},
							{IP: "10.0.0.3", Hostname: "host2"},
						},
						Ports: []v1.EndpointPort{
							{Name: "port1", Port: 123},
							{Name: "port2", Port: 126},
						},
					},
				},
			},
			result: true,
		},
		"Change Hostname": {
			first: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "123",
				},
				Subsets: []v1.EndpointSubset{
					{
						Addresses: []v1.EndpointAddress{
							{IP: "10.0.0.1", Hostname: "host1"},
							{IP: "10.0.0.2", Hostname: "host2"},
						},
						Ports: []v1.EndpointPort{
							{Name: "port1", Port: 123},
							{Name: "port2", Port: 126},
						},
					},
				},
			},
			second: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "124",
				},
				Subsets: []v1.EndpointSubset{
					{
						Addresses: []v1.EndpointAddress{
							{IP: "10.0.0.1", Hostname: "host1"},
							{IP: "10.0.0.3", Hostname: "host3"},
						},
						Ports: []v1.EndpointPort{
							{Name: "port1", Port: 123},
							{Name: "port2", Port: 126},
						},
					},
				},
			},
			result: true,
		},
		"Change port number": {
			first: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "123",
				},
				Subsets: []v1.EndpointSubset{
					{
						Addresses: []v1.EndpointAddress{
							{IP: "10.0.0.1", Hostname: "host1"},
							{IP: "10.0.0.2", Hostname: "host2"},
						},
						Ports: []v1.EndpointPort{
							{Name: "port1", Port: 123},
							{Name: "port2", Port: 126},
						},
					},
				},
			},
			second: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "124",
				},
				Subsets: []v1.EndpointSubset{
					{
						Addresses: []v1.EndpointAddress{
							{IP: "10.0.0.1", Hostname: "host1"},
							{IP: "10.0.0.2", Hostname: "host2"},
						},
						Ports: []v1.EndpointPort{
							{Name: "port1", Port: 123},
							{Name: "port2", Port: 124},
						},
					},
				},
			},
			result: true,
		},
		"Remove IP": {
			first: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "123",
				},
				Subsets: []v1.EndpointSubset{
					{
						Addresses: []v1.EndpointAddress{
							{IP: "10.0.0.1", Hostname: "host1"},
							{IP: "10.0.0.2", Hostname: "host2"},
						},
						Ports: []v1.EndpointPort{
							{Name: "port1", Port: 123},
							{Name: "port2", Port: 124},
						},
					},
				},
			},
			second: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "124",
				},
				Subsets: []v1.EndpointSubset{
					{
						Addresses: []v1.EndpointAddress{
							{IP: "10.0.0.1", Hostname: "host1"},
						},
						Ports: []v1.EndpointPort{
							{Name: "port1", Port: 123},
							{Name: "port2", Port: 124},
						},
					},
				},
			},
			result: true,
		},
		"Remove port": {
			first: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "123",
				},
				Subsets: []v1.EndpointSubset{
					{
						Addresses: []v1.EndpointAddress{
							{IP: "10.0.0.1", Hostname: "host1"},
							{IP: "10.0.0.2", Hostname: "host2"},
						},
						Ports: []v1.EndpointPort{
							{Name: "port1", Port: 123},
							{Name: "port2", Port: 124},
						},
					},
				},
			},
			second: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "124",
				},
				Subsets: []v1.EndpointSubset{
					{
						Addresses: []v1.EndpointAddress{
							{IP: "10.0.0.1", Hostname: "host1"},
							{IP: "10.0.0.2", Hostname: "host2"},
						},
						Ports: []v1.EndpointPort{
							{Name: "port1", Port: 123},
						},
					},
				},
			},
			result: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.result, subsetsDiffer(tc.first, tc.second))
		})
	}
}

func Test_isLockForLE(t *testing.T) {
	tests := []struct {
		name string
		kep  *v1.Endpoints
		want bool
	}{
		{
			name: "nominal case",
			kep: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "124",
				},
				Subsets: []v1.EndpointSubset{
					{
						Addresses: []v1.EndpointAddress{
							{IP: "10.0.0.1", Hostname: "host1"},
							{IP: "10.0.0.2", Hostname: "host2"},
						},
						Ports: []v1.EndpointPort{
							{Name: "port1", Port: 123},
						},
					},
				},
			},
			want: false,
		},
		{
			name: "lock",
			kep: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "124",
					Annotations: map[string]string{
						"control-plane.alpha.kubernetes.io/leader": `{"holderIdentity":"gke-xx-vm","leaseDurationSeconds":15,"acquireTime":"2020-03-31T03:56:23Z","renewTime":"2020-04-30T21:27:47Z","leaderTransitions":10}`,
					},
				},
			},
			want: true,
		},
		{
			name: "nil",
			kep:  nil,
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isLockForLE(tt.kep); got != tt.want {
				t.Errorf("isLockForLE() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHasFilterKubeEndpoints(t *testing.T) {
	tests := []struct {
		name            string
		ksvc            *v1.Service
		metricsExcluded bool
		globalExcluded  bool
		want            bool
		filterScope     workloadfilter.Scope
	}{
		{
			name: "metrics excluded is true",
			ksvc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "123",
					UID:             types.UID("test"),
					Labels: map[string]string{
						"tags.datadoghq.com/env":     "dev",
						"tags.datadoghq.com/version": "1.0.0",
						"tags.datadoghq.com/service": "my-http-service",
					},
					Annotations: map[string]string{
						"ad.datadoghq.com/service.check_names":  "[\"http_check\"]",
						"ad.datadoghq.com/service.init_configs": "[{}]",
						"ad.datadoghq.com/service.instances":    "[{\"name\": \"My service\", \"url\": \"http://%%host%%\", \"timeout\": 1}]",
					},
				},
				Spec: v1.ServiceSpec{
					ClusterIP: "10.0.0.1",
					Ports: []v1.ServicePort{
						{Name: "test1", Port: 123},
						{Name: "test2", Port: 126},
					},
				},
			},
			metricsExcluded: true,
			want:            true,
			filterScope:     workloadfilter.MetricsFilter,
		},
		{
			name: "metrics excluded is false",
			ksvc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "123",
					UID:             types.UID("test"),
					Labels: map[string]string{
						"tags.datadoghq.com/env":     "dev",
						"tags.datadoghq.com/version": "1.0.0",
						"tags.datadoghq.com/service": "my-http-service",
					},
					Annotations: map[string]string{
						"ad.datadoghq.com/service.check_names":  "[\"http_check\"]",
						"ad.datadoghq.com/service.init_configs": "[{}]",
						"ad.datadoghq.com/service.instances":    "[{\"name\": \"My service\", \"url\": \"http://%%host%%\", \"timeout\": 1}]",
					},
				},
				Spec: v1.ServiceSpec{
					ClusterIP: "10.0.0.1",
					Ports: []v1.ServicePort{
						{Name: "test1", Port: 123},
						{Name: "test2", Port: 126},
					},
				},
			},
			metricsExcluded: false,
			globalExcluded:  true,
			want:            false,
			filterScope:     workloadfilter.MetricsFilter,
		},
		{
			name: "metrics excluded is true with logs filter",
			ksvc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "123",
					UID:             types.UID("test"),
					Labels: map[string]string{
						"tags.datadoghq.com/env":     "dev",
						"tags.datadoghq.com/version": "1.0.0",
						"tags.datadoghq.com/service": "my-http-service",
					},
					Annotations: map[string]string{
						"ad.datadoghq.com/service.check_names":  "[\"http_check\"]",
						"ad.datadoghq.com/service.init_configs": "[{}]",
						"ad.datadoghq.com/service.instances":    "[{\"name\": \"My service\", \"url\": \"http://%%host%%\", \"timeout\": 1}]",
					},
				},
				Spec: v1.ServiceSpec{
					ClusterIP: "10.0.0.1",
					Ports: []v1.ServicePort{
						{Name: "test1", Port: 123},
						{Name: "test2", Port: 126},
					},
				},
			},
			metricsExcluded: true,
			globalExcluded:  false,
			want:            false,
			filterScope:     workloadfilter.LogsFilter,
		},
		{
			name: "metrics excluded is false with logs filter",
			ksvc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "123",
					UID:             types.UID("test"),
					Labels: map[string]string{
						"tags.datadoghq.com/env":     "dev",
						"tags.datadoghq.com/version": "1.0.0",
						"tags.datadoghq.com/service": "my-http-service",
					},
					Annotations: map[string]string{
						"ad.datadoghq.com/service.check_names":  "[\"http_check\"]",
						"ad.datadoghq.com/service.init_configs": "[{}]",
						"ad.datadoghq.com/service.instances":    "[{\"name\": \"My service\", \"url\": \"http://%%host%%\", \"timeout\": 1}]",
					},
				},
				Spec: v1.ServiceSpec{
					ClusterIP: "10.0.0.1",
					Ports: []v1.ServicePort{
						{Name: "test1", Port: 123},
						{Name: "test2", Port: 126},
					},
				},
			},
			metricsExcluded: false,
			globalExcluded:  true,
			want:            false,
			filterScope:     workloadfilter.LogsFilter,
		},
		{
			name: "global excluded is true",
			ksvc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "123",
					UID:             types.UID("test"),
					Labels: map[string]string{
						"tags.datadoghq.com/env":     "dev",
						"tags.datadoghq.com/version": "1.0.0",
						"tags.datadoghq.com/service": "my-http-service",
					},
					Annotations: map[string]string{
						"ad.datadoghq.com/service.check_names":  "[\"http_check\"]",
						"ad.datadoghq.com/service.init_configs": "[{}]",
						"ad.datadoghq.com/service.instances":    "[{\"name\": \"My service\", \"url\": \"http://%%host%%\", \"timeout\": 1}]",
					},
				},
				Spec: v1.ServiceSpec{
					ClusterIP: "10.0.0.1",
					Ports: []v1.ServicePort{
						{Name: "test1", Port: 123},
						{Name: "test2", Port: 126},
					},
				},
			},
			metricsExcluded: true,
			globalExcluded:  true,
			want:            true,
			filterScope:     workloadfilter.GlobalFilter,
		},
		{
			name: "metrics excluded is false",
			ksvc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					ResourceVersion: "123",
					UID:             types.UID("test"),
					Labels: map[string]string{
						"tags.datadoghq.com/env":     "dev",
						"tags.datadoghq.com/version": "1.0.0",
						"tags.datadoghq.com/service": "my-http-service",
					},
					Annotations: map[string]string{
						"ad.datadoghq.com/service.check_names":  "[\"http_check\"]",
						"ad.datadoghq.com/service.init_configs": "[{}]",
						"ad.datadoghq.com/service.instances":    "[{\"name\": \"My service\", \"url\": \"http://%%host%%\", \"timeout\": 1}]",
					},
				},
				Spec: v1.ServiceSpec{
					ClusterIP: "10.0.0.1",
					Ports: []v1.ServicePort{
						{Name: "test1", Port: 123},
						{Name: "test2", Port: 126},
					},
				},
			},
			metricsExcluded: false,
			globalExcluded:  false,
			want:            false,
			filterScope:     workloadfilter.GlobalFilter,
		},
	}

	filterStore := workloadfilterfxmock.SetupMockFilter(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := processService(tt.ksvc, filterStore)
			svc.metricsExcluded = tt.metricsExcluded
			svc.globalExcluded = tt.globalExcluded
			isFilter := svc.HasFilter(tt.filterScope)
			assert.Equal(t, isFilter, tt.want)
		})
	}
}

func TestKubeEndpointsFiltering(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("container_exclude_metrics", []string{"kube_namespace:excluded-namespace"})
	mockConfig.SetInTest("container_exclude", []string{"name:global-excluded"})
	mockFilterStore := workloadfilterfxmock.SetupMockFilter(t)

	// Create test endpoints with different scenarios
	testCases := []struct {
		name                string
		endpoint            *v1.Endpoints
		expectedMetricsExcl bool
		expectedGlobalExcl  bool
	}{
		{
			name: "normal endpoint: not excluded",
			endpoint: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "normal-service",
					Namespace: "default",
					UID:       types.UID("normal-uid"),
				},
				Subsets: []v1.EndpointSubset{
					{
						Addresses: []v1.EndpointAddress{
							{IP: "10.0.0.1"},
						},
						Ports: []v1.EndpointPort{
							{Name: "http", Port: 80},
						},
					},
				},
			},
			expectedMetricsExcl: false,
			expectedGlobalExcl:  false,
		},
		{
			name: "endpoint in excluded namespace: metrics excluded",
			endpoint: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "service-in-excluded-ns",
					Namespace: "excluded-namespace",
					UID:       types.UID("excluded-ns-uid"),
				},
				Subsets: []v1.EndpointSubset{
					{
						Addresses: []v1.EndpointAddress{
							{IP: "10.0.0.2"},
						},
						Ports: []v1.EndpointPort{
							{Name: "http", Port: 80},
						},
					},
				},
			},
			expectedMetricsExcl: true,
			expectedGlobalExcl:  false,
		},
		{
			name: "globally excluded endpoint",
			endpoint: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "global-excluded",
					Namespace: "default",
					UID:       types.UID("global-excluded-uid"),
				},
				Subsets: []v1.EndpointSubset{
					{
						Addresses: []v1.EndpointAddress{
							{IP: "10.0.0.3"},
						},
						Ports: []v1.EndpointPort{
							{Name: "http", Port: 80},
						},
					},
				},
			},
			expectedMetricsExcl: false,
			expectedGlobalExcl:  true,
		},
		{
			name: "endpoint with AD annotations: metrics excluded",
			endpoint: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "ad-excluded",
					Namespace: "default",
					UID:       types.UID("ad-excluded-uid"),
					Annotations: map[string]string{
						"ad.datadoghq.com/service.check_names": "[\"http_check\"]",
						"ad.datadoghq.com/metrics_exclude":     "true",
						"ad.datadoghq.com/exclude":             "false",
					},
				},
				Subsets: []v1.EndpointSubset{
					{
						Addresses: []v1.EndpointAddress{
							{IP: "10.0.0.4"},
						},
						Ports: []v1.EndpointPort{
							{Name: "http", Port: 80},
						},
					},
				},
			},
			expectedMetricsExcl: true,
			expectedGlobalExcl:  false,
		},
		{
			name: "endpoint with AD annotations: metrics excluded",
			endpoint: &v1.Endpoints{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "annotation-excluded",
					Namespace: "default",
					UID:       types.UID("annotation-excluded-uid"),
					Annotations: map[string]string{
						"ad.datadoghq.com/service.check_names": "[\"http_check\"]",
						"ad.datadoghq.com/exclude":             "true",
					},
				},
				Subsets: []v1.EndpointSubset{
					{
						Addresses: []v1.EndpointAddress{
							{IP: "10.0.0.4"},
						},
						Ports: []v1.EndpointPort{
							{Name: "http", Port: 80},
						},
					},
				},
			},
			expectedMetricsExcl: true,
			expectedGlobalExcl:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			eps := processEndpoints(tc.endpoint, []string{}, mockFilterStore)
			assert.NotEmpty(t, eps, "Should have at least one endpoint service")
			for _, ep := range eps {
				assert.Equal(t, tc.expectedMetricsExcl, ep.metricsExcluded,
					"Expected metricsExcluded to be %v for endpoint %s/%s",
					tc.expectedMetricsExcl, tc.endpoint.Namespace, tc.endpoint.Name)
				assert.Equal(t, tc.expectedGlobalExcl, ep.globalExcluded,
					"Expected globalExcluded to be %v for endpoint %s/%s",
					tc.expectedGlobalExcl, tc.endpoint.Namespace, tc.endpoint.Name)
			}
		})
	}
}

func newEndpointsTestListener(t *testing.T, svc *v1.Service, kep *v1.Endpoints) (*KubeEndpointsListener, cache.Indexer, chan Service, chan Service) {
	svcIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, svcIndexer.Add(svc))
	epIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, epIndexer.Add(kep))

	newCh := make(chan Service, 10)
	delCh := make(chan Service, 10)
	l := &KubeEndpointsListener{
		endpoints:       make(map[types.UID][]*KubeEndpointService),
		endpointsLister: listv1.NewEndpointsLister(epIndexer),
		serviceLister:   listv1.NewServiceLister(svcIndexer),
		promInclAnnot:   getPrometheusIncludeAnnotations(),
		filterStore:     workloadfilterfxmock.SetupMockFilter(t),
		newService:      newCh,
		delService:      delCh,
		updService:      make(chan ServiceUpdate, 10),
	}
	return l, svcIndexer, newCh, delCh
}

// TestEndpointsServiceUpdatedPrometheusAnnotations verifies that changes to prometheus
// scrape annotations trigger endpoint service emission.
func TestEndpointsServiceUpdatedPrometheusAnnotations(t *testing.T) {
	kep := &v1.Endpoints{
		ObjectMeta: metav1.ObjectMeta{Name: "nginx-svc", Namespace: "default", UID: types.UID("ep-uid")},
		Subsets: []v1.EndpointSubset{{
			Addresses: []v1.EndpointAddress{{IP: "10.0.0.1"}, {IP: "10.0.0.2"}},
			Ports:     []v1.EndpointPort{{Name: "metrics", Port: 9113}},
		}},
	}

	t.Run("annotation added", func(t *testing.T) {
		svcOld := &v1.Service{ObjectMeta: metav1.ObjectMeta{Name: "nginx-svc", Namespace: "default", UID: "svc-uid"}}
		l, svcIndexer, newCh, _ := newEndpointsTestListener(t, svcOld, kep)

		svcNew := svcOld.DeepCopy()
		svcNew.Annotations = map[string]string{"prometheus.io/scrape": "true"}
		require.NoError(t, svcIndexer.Update(svcNew))
		l.serviceUpdated(svcOld, svcNew)

		require.Len(t, newCh, 2, "endpoint services should be emitted when prometheus annotation is added")
	})

	t.Run("scrape annotation value changed", func(t *testing.T) {
		svcOld := &v1.Service{ObjectMeta: metav1.ObjectMeta{Name: "nginx-svc", Namespace: "default", UID: "svc-uid", Annotations: map[string]string{"prometheus.io/scrape": "false"}}}
		l, svcIndexer, newCh, _ := newEndpointsTestListener(t, svcOld, kep)

		svcNew := svcOld.DeepCopy()
		svcNew.Annotations["prometheus.io/scrape"] = "true"
		require.NoError(t, svcIndexer.Update(svcNew))
		l.serviceUpdated(svcOld, svcNew)

		require.Len(t, newCh, 2, "endpoint services should be emitted when scrape annotation value changes")
	})
}

func TestSendEndpointsUpdate(t *testing.T) {
	newSvc := make(chan Service, 4)
	delSvc := make(chan Service, 4)
	updSvc := make(chan ServiceUpdate, 4)

	kept := &KubeEndpointService{entity: "kube_endpoint_uid://default/svc/10.0.0.1"}
	gone := &KubeEndpointService{entity: "kube_endpoint_uid://default/svc/10.0.0.2"}
	keptNew := &KubeEndpointService{entity: kept.entity, tags: []string{"env:staging"}}
	added := &KubeEndpointService{entity: "kube_endpoint_uid://default/svc/10.0.0.3"}

	sendEndpointsUpdate(newSvc, delSvc, updSvc, []*KubeEndpointService{kept, gone}, []*KubeEndpointService{keptNew, added})
	close(newSvc)
	close(delSvc)
	close(updSvc)

	var deleted, sent []Service
	for svc := range delSvc {
		deleted = append(deleted, svc)
	}
	for svc := range newSvc {
		sent = append(sent, svc)
	}
	assert.Equal(t, []Service{gone}, deleted)
	assert.Equal(t, []Service{added}, sent)
	var updated []ServiceUpdate
	for update := range updSvc {
		updated = append(updated, update)
	}
	assert.Equal(t, []ServiceUpdate{{Old: kept, New: keptNew}}, updated)
}

func TestSendEndpointsUpdateKeepsFirstEndpointPerServiceID(t *testing.T) {
	newSvc := make(chan Service, 4)
	delSvc := make(chan Service, 4)
	updSvc := make(chan ServiceUpdate, 4)

	id := "kube_endpoint_uid://default/svc/10.0.0.1"
	oldHTTP := &KubeEndpointService{entity: id, ports: []workloadmeta.ContainerPort{{Port: 80}}}
	oldMetrics := &KubeEndpointService{entity: id, ports: []workloadmeta.ContainerPort{{Port: 9090}}}
	newHTTP := &KubeEndpointService{entity: id, ports: []workloadmeta.ContainerPort{{Port: 80}}, tags: []string{"env:staging"}}
	newMetrics := &KubeEndpointService{entity: id, ports: []workloadmeta.ContainerPort{{Port: 9090}}, tags: []string{"env:staging"}}

	sendEndpointsUpdate(newSvc, delSvc, updSvc, []*KubeEndpointService{oldHTTP, oldMetrics}, []*KubeEndpointService{newHTTP, newMetrics})

	assert.Empty(t, newSvc)
	assert.Empty(t, delSvc)
	require.Len(t, updSvc, 1)
	update := <-updSvc
	assert.Same(t, oldHTTP, update.Old)
	assert.Same(t, newHTTP, update.New)
}
