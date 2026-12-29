// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package discovery

import (
	"errors"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sdiscovery "k8s.io/client-go/discovery"
)

// Fetch returns the resources that the API server serves. When only some API group versions fail, it returns the
// others with a [k8sdiscovery.ErrGroupDiscoveryFailed] error.
type Fetch func() ([]*metav1.APIResourceList, error)

// Discovery caches the API resources that the API server serves, for the dedicated manifest pipeline. It resolves the
// registry entries that the check selects into targets: the version, kind and scope of each collected resource.
type Discovery struct {
	fetch     Fetch
	resources map[schema.GroupVersion][]metav1.APIResource
	failed    []schema.GroupVersion
}

// New returns a discovery that fetches the resources with fetch. It is empty until [Discovery.Refresh] succeeds.
func New(fetch Fetch) *Discovery {
	return &Discovery{fetch: fetch, resources: map[schema.GroupVersion][]metav1.APIResource{}}
}

// NewFromAPIServer returns a discovery of the API server of the Agent.
func NewFromAPIServer() *Discovery {
	return New(func() ([]*metav1.APIResourceList, error) {
		_, lists, err := GetServerGroupsAndResources()
		return lists, err
	})
}

// Refresh fetches the resources and reports whether the API server serves resources that it did not before. A group
// version that fails keeps its previous resources, and those no longer served, like a removed CRD, are dropped.
func (d *Discovery) Refresh() (updated bool, err error) {
	lists, err := d.fetch()
	if err != nil && !k8sdiscovery.IsGroupDiscoveryFailedError(err) {
		return false, err
	}
	if len(lists) == 0 {
		return false, errors.New("the API server serves no resources")
	}

	failed := failedGroupVersions(err)
	resources := make(map[schema.GroupVersion][]metav1.APIResource, len(lists)+len(failed))
	for _, gv := range failed {
		if previous, found := d.resources[gv]; found {
			resources[gv] = previous
		}
	}
	for _, list := range lists {
		gv, parseErr := schema.ParseGroupVersion(list.GroupVersion)
		if parseErr != nil {
			continue
		}
		served := slices.DeleteFunc(slices.Clone(list.APIResources), func(r metav1.APIResource) bool {
			// Subresources such as pods/status cannot be watched.
			return strings.Contains(r.Name, "/")
		})
		for _, r := range served {
			if _, known := d.Find(gv.WithResource(r.Name)); !known {
				updated = true
			}
		}
		resources[gv] = served
	}
	d.resources, d.failed = resources, failed
	return updated, err
}

// IsEmpty reports whether no refresh succeeded yet.
func (d *Discovery) IsEmpty() bool {
	return len(d.resources) == 0
}

// Failed returns the group versions that the last refresh could not discover.
func (d *Discovery) Failed() []schema.GroupVersion {
	return d.failed
}

// Find returns an API resource of a group version.
func (d *Discovery) Find(gvr schema.GroupVersionResource) (metav1.APIResource, bool) {
	i := slices.IndexFunc(d.resources[gvr.GroupVersion()], func(r metav1.APIResource) bool { return r.Name == gvr.Resource })
	if i < 0 {
		return metav1.APIResource{}, false
	}
	return d.resources[gvr.GroupVersion()][i], true
}

// Resources returns the API resources of a group version, sorted by name.
func (d *Discovery) Resources(gv schema.GroupVersion) []metav1.APIResource {
	resources := slices.Clone(d.resources[gv])
	slices.SortFunc(resources, func(a, b metav1.APIResource) int { return strings.Compare(a.Name, b.Name) })
	return resources
}
