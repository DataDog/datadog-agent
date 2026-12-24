// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package discovery

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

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

	updated, err := d.refresh()
	require.NoError(t, err)
	require.True(t, updated)
	require.Empty(t, cmp.Diff([]metav1.APIResource{namespaced("pods", "Pod")}, d.Resources(schema.GroupVersion{Version: "v1"})), "subresources are dropped")

	updated, err = d.refresh()
	require.Error(t, err)
	require.False(t, updated)
	require.Equal(t, []schema.GroupVersion{widgets}, d.failed)
	require.Empty(t, cmp.Diff([]metav1.APIResource{namespaced("widgets", "Widget")}, d.Resources(widgets)), "a failed group version keeps its resources")
	require.Empty(t, d.Resources(gadgets), "a group version that is no longer served is dropped")

	_, err = d.refresh()
	require.Error(t, err)
	require.False(t, d.IsEmpty(), "a failed refresh keeps the resources")
}

func TestSelect(t *testing.T) {
	d := New(func() ([]*metav1.APIResourceList, error) {
		return []*metav1.APIResourceList{
			resourceList("v1", clusterScoped("nodes", "Node"), namespaced("pods", "Pod")),
			resourceList("batch/v1beta1", namespaced("cronjobs", "CronJob")),
			resourceList("example.com/v1", namespaced("widgets", "Widget"), clusterScoped("gizmos", "Gizmo")),
		}, nil
	})
	_, err := d.refresh()
	require.NoError(t, err)

	type target struct {
		Name       string
		Key        string
		Kind       string
		Namespaced bool
	}
	targets, warnings := d.Select(Selection{
		Collectors:    []string{"cronjobs", "clusters", "pods", "v1/pods", "deployments", "nope"},
		CRDCollectors: []string{"example.com/v1/widgets", "example.com/v1/gizmos"},
	})
	var got []target
	for _, tg := range targets {
		got = append(got, target{Name: tg.Name(), Key: tg.Key(), Kind: tg.Kind, Namespaced: tg.Namespaced})
	}
	want := []target{
		{Name: "example.com/v1/widgets", Key: "widgets.example.com", Kind: "Widget", Namespaced: true},
		{Name: "example.com/v1/gizmos", Key: "gizmos.example.com", Kind: "Gizmo"},
		// The first served version.
		{Name: "batch/v1beta1/cronjobs", Key: "cronjobs.batch", Kind: "CronJob", Namespaced: true},
		{Name: "virtual.datadoghq.com/v1/clusters", Key: "clusters.virtual.datadoghq.com", Kind: "Cluster"},
		// Selected twice, collected once.
		{Name: "v1/pods", Key: "pods", Kind: "Pod", Namespaced: true},
	}
	require.Empty(t, cmp.Diff(want, got))
	require.Equal(t, []string{"Unsupported collector nope: unknown resource, use <group>/<version>/nope"}, warnings)

	source, found := d.Source(targets[3])
	require.True(t, found)
	require.Equal(t, target{Name: "v1/nodes", Key: "nodes", Kind: "Node"}, target{Name: source.Name(), Key: source.Key(), Kind: source.Kind, Namespaced: source.Namespaced})
}

// TestSelectionRules checks what comes with the listed collectors, and what replaces an empty list.
func TestSelectionRules(t *testing.T) {
	d := New(func() ([]*metav1.APIResourceList, error) {
		return []*metav1.APIResourceList{
			resourceList("v1", namespaced("services", "Service")),
			resourceList("apiextensions.k8s.io/v1", clusterScoped("customresourcedefinitions", "CustomResourceDefinition")),
			resourceList("argoproj.io/v1alpha1", namespaced("rollouts", "Rollout")),
			resourceList("example.com/v1", namespaced("widgets", "Widget")),
		}, nil
	})
	_, err := d.refresh()
	require.NoError(t, err)

	const services, crds, rollouts, widgets = "v1/services", "apiextensions.k8s.io/v1/customresourcedefinitions", "argoproj.io/v1alpha1/rollouts", "example.com/v1/widgets"
	for _, tc := range []struct {
		name      string
		selection Selection
		want      []string
		// listed are the targets that the selection names.
		listed []string
	}{
		{"defaults", Selection{}, []string{crds, services, rollouts}, nil},
		{"empty list", Selection{Collectors: []string{}}, []string{crds, services, rollouts}, nil},
		{"defaults with custom resources", Selection{CRDCollectors: []string{widgets}}, []string{crds, services, rollouts, widgets}, []string{widgets}},
		{"only custom resources", Selection{Collectors: []string{}, CRDCollectors: []string{widgets}}, []string{widgets}, []string{widgets}},
		{"without the CRDs", Selection{Collectors: []string{"services"}}, []string{services}, []string{services}},
		{"with the CRDs", Selection{Collectors: []string{"customresourcedefinitions"}}, []string{crds, rollouts}, []string{crds}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			targets, warnings := d.Select(tc.selection)
			require.Empty(t, warnings)
			var got, listed []string
			for _, target := range targets {
				got = append(got, target.Name())
				if tc.selection.Lists(target) {
					listed = append(listed, target.Name())
				}
			}
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.listed, listed)
		})
	}
	require.Contains(t, Selection{Collectors: []string{"customresourcedefinitions"}}.Groups(), "argoproj.io", "the CRDs of the added resources are followed")
}

func TestSelectGroupVersion(t *testing.T) {
	d := New(func() ([]*metav1.APIResourceList, error) {
		return []*metav1.APIResourceList{resourceList("example.com/v1", namespaced("widgets", "Widget"), clusterScoped("gizmos", "Gizmo"))}, nil
	})
	_, err := d.refresh()
	require.NoError(t, err)

	// An entry without resource selects every resource of its group version, sorted by name.
	targets := d.resolve(registry.Resource{Group: "example.com", Versions: []string{"v1"}})
	var names []string
	for _, tg := range targets {
		names = append(names, tg.Name())
	}
	require.Equal(t, []string{"example.com/v1/gizmos", "example.com/v1/widgets"}, names)
}

func TestUpdate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		groups := map[string]struct{}{"": {}}
		core := resourceList("v1", namespaced("pods", "Pod"))
		var fetched int
		fetchErr := errors.New("connection refused")
		d := New(func() ([]*metav1.APIResourceList, error) {
			fetched++
			if fetchErr != nil {
				return nil, fetchErr
			}
			// The failure of a group that the check does not select does not matter.
			return []*metav1.APIResourceList{core}, &k8sdiscovery.ErrGroupDiscoveryFailed{
				Groups: map[schema.GroupVersion]error{{Group: "metrics.k8s.io", Version: "v1beta1"}: errors.New("unavailable")}}
		})
		// update calls Update on each run of the check for a while, and returns when it refreshed.
		update := func(duration time.Duration) (refreshes []time.Duration) {
			for start := time.Now(); time.Since(start) < duration; time.Sleep(10 * time.Second) {
				refreshed, err := d.Update(groups)
				if refreshed {
					require.Equal(t, fetchErr != nil, err != nil)
					refreshes = append(refreshes, time.Since(start))
				}
			}
			return refreshes
		}

		require.Equal(t, []time.Duration{0, 20 * time.Second, 50 * time.Second, 110 * time.Second, 230 * time.Second}, update(5*time.Minute), "the failures back off")
		update(time.Hour)
		require.Len(t, update(time.Hour), 4, "the delay is capped to 15 minutes")

		fetchErr = nil
		require.Len(t, update(time.Hour), 1, "a complete discovery is not refreshed again")

		d.stale.Store(true)
		require.Equal(t, []time.Duration{0}, update(time.Minute), "a stale discovery is refreshed at once")

		fetchErr = errors.New("connection refused")
		d.stale.Store(true)
		require.Equal(t, []time.Duration{0, 20 * time.Second}, update(40*time.Second), "a failed refresh stays due, and the backoff restarted")
	})
}
