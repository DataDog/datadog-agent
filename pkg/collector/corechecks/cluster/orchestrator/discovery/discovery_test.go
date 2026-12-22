// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package discovery

import (
	"errors"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sdiscovery "k8s.io/client-go/discovery"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
)

func resourceList(groupVersion string, resources ...metav1.APIResource) *metav1.APIResourceList {
	return &metav1.APIResourceList{GroupVersion: groupVersion, APIResources: resources}
}

func namespaced(name, kind string) metav1.APIResource {
	return metav1.APIResource{Name: name, Kind: kind, Namespaced: true}
}

func clusterScoped(name, kind string) metav1.APIResource {
	return metav1.APIResource{Name: name, Kind: kind}
}

// fetches returns a Fetch that returns each result in turn.
func fetches(results ...func() ([]*metav1.APIResourceList, error)) Fetch {
	return func() ([]*metav1.APIResourceList, error) {
		result := results[0]
		results = results[1:]
		return result()
	}
}

func TestRefresh(t *testing.T) {
	widgets := schema.GroupVersion{Group: "example.com", Version: "v1"}
	gadgets := schema.GroupVersion{Group: "gadgets.example.com", Version: "v1"}
	d := New(fetches(
		func() ([]*metav1.APIResourceList, error) {
			return []*metav1.APIResourceList{
				resourceList("v1", namespaced("pods", "Pod"), namespaced("pods/status", "Pod")),
				resourceList("example.com/v1", namespaced("widgets", "Widget")),
				resourceList("gadgets.example.com/v1", clusterScoped("gadgets", "Gadget")),
			}, nil
		},
		// The widgets fail to be discovered and the gadgets CRD is removed.
		func() ([]*metav1.APIResourceList, error) {
			return []*metav1.APIResourceList{resourceList("v1", namespaced("pods", "Pod"))},
				&k8sdiscovery.ErrGroupDiscoveryFailed{Groups: map[schema.GroupVersion]error{widgets: errors.New("unavailable")}}
		},
		func() ([]*metav1.APIResourceList, error) { return nil, errors.New("connection refused") },
	))
	require.True(t, d.IsEmpty())

	updated, err := d.Refresh()
	require.NoError(t, err)
	require.True(t, updated)
	require.Empty(t, cmp.Diff([]metav1.APIResource{namespaced("pods", "Pod")}, d.Resources(schema.GroupVersion{Version: "v1"})), "subresources are dropped")

	updated, err = d.Refresh()
	require.Error(t, err)
	require.False(t, updated)
	require.Equal(t, []schema.GroupVersion{widgets}, d.Failed())
	require.Empty(t, cmp.Diff([]metav1.APIResource{namespaced("widgets", "Widget")}, d.Resources(widgets)), "a failed group version keeps its resources")
	require.Empty(t, d.Resources(gadgets), "a group version that is no longer served is dropped")

	_, err = d.Refresh()
	require.Error(t, err)
	require.False(t, d.IsEmpty(), "a failed refresh keeps the resources")
}

func TestSelect(t *testing.T) {
	d := New(func() ([]*metav1.APIResourceList, error) {
		return []*metav1.APIResourceList{
			resourceList("v1", clusterScoped("nodes", "Node"), namespaced("pods", "Pod"), namespaced("secrets", "Secret")),
			resourceList("batch/v1beta1", namespaced("cronjobs", "CronJob")),
			resourceList("example.com/v1", namespaced("widgets", "Widget"), clusterScoped("gizmos", "Gizmo")),
		}, nil
	})
	_, err := d.Refresh()
	require.NoError(t, err)

	type target struct {
		Name       string
		Key        string
		Kind       string
		Namespaced bool
		// Buffered reports whether the manifests share the payloads of the run, which custom resources do not.
		Buffered bool
	}
	targets, warnings := d.Select(Selection{
		Collectors:    []string{"cronjobs", "clusters", "pods", "v1/pods", "deployments", "nope", "v1/secrets"},
		CRDCollectors: []string{"example.com/v1/widgets", "example.com/v1/gizmos"},
	})
	var got []target
	for _, tg := range targets {
		got = append(got, target{Name: tg.Name(), Key: tg.Key(), Kind: tg.Kind, Namespaced: tg.Namespaced, Buffered: !tg.Resource.IgnoreManifestBuffer})
	}
	want := []target{
		{Name: "example.com/v1/widgets", Key: "widgets.example.com", Kind: "Widget", Namespaced: true},
		{Name: "example.com/v1/gizmos", Key: "gizmos.example.com", Kind: "Gizmo"},
		// The first served version.
		{Name: "batch/v1beta1/cronjobs", Key: "cronjobs.batch", Kind: "CronJob", Namespaced: true, Buffered: true},
		{Name: "clusters", Key: "clusters", Kind: "Cluster", Buffered: true},
		// Selected twice, collected once.
		{Name: "v1/pods", Key: "pods", Kind: "Pod", Namespaced: true, Buffered: true},
	}
	require.Empty(t, cmp.Diff(want, got))
	require.Equal(t, []string{
		"Unsupported collector nope: unknown resource, use <group>/<version>/nope",
		"Unsupported collector v1/secrets: secrets can contain sensitive data",
	}, warnings)

	source, found := d.Source(targets[3])
	require.True(t, found)
	require.Equal(t, target{Name: "v1/nodes", Key: "nodes", Kind: "Node", Buffered: true},
		target{Name: source.Name(), Key: source.Key(), Kind: source.Kind, Namespaced: source.Namespaced, Buffered: !source.Resource.IgnoreManifestBuffer})
}

// TestSelectKeepsSelection checks that selecting more crd_collectors than the check collects does not change them.
func TestSelectKeepsSelection(t *testing.T) {
	d := New(func() ([]*metav1.APIResourceList, error) {
		return []*metav1.APIResourceList{resourceList("example.com/v1", namespaced("widgets", "Widget"))}, nil
	})
	_, err := d.Refresh()
	require.NoError(t, err)

	crdCollectors := make([]string, maxListedCollectors+1)
	for i := range crdCollectors {
		crdCollectors[i] = "example.com/v1/widgets"
	}
	selection := Selection{Collectors: []string{"pods"}, CRDCollectors: crdCollectors}
	want := Selection{Collectors: slices.Clone(selection.Collectors), CRDCollectors: slices.Clone(crdCollectors)}
	d.Select(selection)
	require.Empty(t, cmp.Diff(want, selection))
}

// TestSelectDefaults checks what a selection without collectors selects, and that an entry without resource selects
// every resource of its group version.
func TestSelectDefaults(t *testing.T) {
	d := New(func() ([]*metav1.APIResourceList, error) {
		return []*metav1.APIResourceList{
			resourceList("v1", namespaced("pods", "Pod")),
			resourceList("apiextensions.k8s.io/v1", clusterScoped("customresourcedefinitions", "CustomResourceDefinition")),
			resourceList("example.com/v1", namespaced("widgets", "Widget"), clusterScoped("gizmos", "Gizmo")),
		}, nil
	})
	_, err := d.Refresh()
	require.NoError(t, err)

	namesOf := func(targets []Target) []string {
		var names []string
		for _, tg := range targets {
			names = append(names, tg.Name())
		}
		return names
	}
	selected := func(selection Selection) []string {
		targets, _ := d.Select(selection)
		return namesOf(targets)
	}
	widgets := []string{"example.com/v1/widgets"}
	require.Equal(t, widgets, selected(Selection{Collectors: []string{}, CRDCollectors: widgets}), "an empty list selects only the CRD collectors")
	require.Contains(t, selected(Selection{CRDCollectors: widgets}), "v1/pods", "no list selects the defaults")
	require.Contains(t, selected(Selection{Collectors: []string{}}), "v1/pods", "an empty list without CRD collectors selects the defaults")
	require.Equal(t, []string{"v1/pods"}, selected(Selection{Collectors: []string{"pods"}}))
	require.Equal(t, []string{"example.com/v1/gizmos", "example.com/v1/widgets"}, namesOf(d.resolve(registry.Resource{Group: "example.com", Versions: []string{"v1"}})),
		"an entry without resource selects every resource of its group version, sorted by name")
}
