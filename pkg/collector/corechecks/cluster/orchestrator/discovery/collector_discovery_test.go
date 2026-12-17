// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package discovery

import (
	"testing"

	"go.uber.org/fx"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/inventory"
	mockconfig "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

func TestWalkAPIResources(t *testing.T) {
	cfg := mockconfig.New(t)
	mockStore := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		core.MockBundle(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	fakeTagger := taggerfxmock.SetupFakeTagger(t)

	inventory := inventory.NewCollectorInventory(cfg, mockStore, fakeTagger)
	provider := NewAPIServerDiscoveryProvider()

	preferredResources := []*v1.APIResourceList{
		{
			GroupVersion: "batch/v1",
			APIResources: []v1.APIResource{
				{
					Name: "cronjobs",
				},
			},
		},
	}
	allResources := []*v1.APIResourceList{
		{
			GroupVersion: "apps/v1",
			APIResources: []v1.APIResource{
				{
					Name: "deployments",
				},
			},
		},
		{
			GroupVersion: "batch/v1",
			APIResources: []v1.APIResource{
				{
					Name: "cronjobs",
				},
			},
		},
		{
			GroupVersion: "batch/v1beta1",
			APIResources: []v1.APIResource{
				{
					Name: "cronjobs",
				},
			},
		},
	}

	provider.walkAPIResources(inventory, preferredResources)
	assert.EqualValues(t, map[string]struct{}{"cronjobs": {}}, provider.seen)

	provider.walkAPIResources(inventory, allResources)
	assert.EqualValues(t, map[string]struct{}{"cronjobs": {}, "deployments": {}}, provider.seen)

	require.Len(t, provider.result, 2)
	assert.True(t, provider.result[0].Metadata().FullName() == "batch/v1/cronjobs")
	assert.True(t, provider.result[1].Metadata().FullName() == "apps/v1/deployments")
}

// TestWalkAPIResourcesAddsTheClusterWithTheNodes checks that discovery adds the cluster collector, which has no API
// resource, with the nodes.
func TestWalkAPIResourcesAddsTheClusterWithTheNodes(t *testing.T) {
	provider := NewAPIServerDiscoveryProvider()
	provider.walkAPIResources(inventory.NewCollectorInventory(mockconfig.New(t), nil, nil), []*v1.APIResourceList{
		{GroupVersion: "v1", APIResources: []v1.APIResource{{Name: "nodes"}}},
	})

	var names []string
	for _, collector := range provider.result {
		names = append(names, collector.Metadata().FullName())
	}
	assert.Equal(t, []string{"virtual.datadoghq.com/v1/clusters", "v1/nodes"}, names)
}

func TestIdentifyResources(t *testing.T) {
	groups := []*v1.APIGroup{
		{
			Name: "apps",
			Versions: []v1.GroupVersionForDiscovery{
				{
					GroupVersion: "apps/v1",
				},
			},
			PreferredVersion: v1.GroupVersionForDiscovery{
				GroupVersion: "apps/v1",
				Version:      "v1",
			},
		},
		{
			Name: "batch",
			Versions: []v1.GroupVersionForDiscovery{
				{
					GroupVersion: "batch/v1",
					Version:      "v1",
				},
				{
					GroupVersion: "batch/v1beta1",
					Version:      "v1beta1",
				},
			},
			PreferredVersion: v1.GroupVersionForDiscovery{
				GroupVersion: "batch/v1",
				Version:      "v1",
			},
		},
	}

	resources := []*v1.APIResourceList{
		{
			GroupVersion: "apps/v1",
			APIResources: []v1.APIResource{
				{
					Name: "deployments",
				},
			},
		},
		{
			GroupVersion: "batch/v1",
			APIResources: []v1.APIResource{
				{
					Name: "cronjobs",
				},
			},
		},
		{
			GroupVersion: "batch/v1beta1",
			APIResources: []v1.APIResource{
				{
					Name: "cronjobs",
				},
			},
		},
	}

	expectedPreferredResources := []*v1.APIResourceList{
		{
			GroupVersion: "apps/v1",
			APIResources: []v1.APIResource{
				{
					Name: "deployments",
				},
			},
		},
		{
			GroupVersion: "batch/v1",
			APIResources: []v1.APIResource{
				{
					Name: "cronjobs",
				},
			},
		},
	}

	expectedOtherResources := []*v1.APIResourceList{
		{
			GroupVersion: "batch/v1beta1",
			APIResources: []v1.APIResource{
				{
					Name: "cronjobs",
				},
			},
		},
	}

	actualPreferredResources, actualOtherResources := identifyResources(groups, resources)

	assert.EqualValues(t, expectedPreferredResources, actualPreferredResources)
	assert.EqualValues(t, expectedOtherResources, actualOtherResources)
}

// TestVerifyForInventoryWatchedResource checks that a collector that watches another API resource than its own is
// supported only when the API server serves that resource.
func TestVerifyForInventoryWatchedResource(t *testing.T) {
	collectorInventory := inventory.NewCollectorInventory(mockconfig.New(t), nil, nil)
	for _, tc := range []struct {
		collector string
		watched   CollectorVersion
		fullName  string
	}{
		{collector: "clusters", watched: CollectorVersion{GroupVersion: "v1", Kind: "nodes"}, fullName: "virtual.datadoghq.com/v1/clusters"},
		{collector: "terminated-pods", watched: CollectorVersion{GroupVersion: "v1", Kind: "pods"}, fullName: "v1/terminated-pods"},
		{collector: "helm-releases-configmaps", watched: CollectorVersion{GroupVersion: "v1", Kind: "configmaps"}, fullName: "v1/helm-releases-configmaps"},
	} {
		t.Run(tc.collector, func(t *testing.T) {
			d := &DiscoveryCollector{}
			// The collector name is not an API resource.
			d.SetCache(DiscoveryCache{CollectorForVersion: map[CollectorVersion]struct{}{{GroupVersion: "v1", Kind: tc.collector}: {}}})
			_, err := d.VerifyForInventory(tc.collector, "", collectorInventory)
			assert.Error(t, err, "%s must not be supported when %s are not discovered", tc.collector, tc.watched.Kind)

			d.SetCache(DiscoveryCache{CollectorForVersion: map[CollectorVersion]struct{}{tc.watched: {}}})
			collector, err := d.VerifyForInventory(tc.collector, "", collectorInventory)
			require.NoError(t, err)
			assert.Equal(t, tc.fullName, collector.Metadata().FullName())
		})
	}
}
