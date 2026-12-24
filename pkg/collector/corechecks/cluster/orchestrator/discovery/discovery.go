// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package discovery finds the API resources that the API server serves, and resolves the registry entries that the
// check selects into targets: the version, kind and scope of each resource that the check collects.
package discovery

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	k8sdiscovery "k8s.io/client-go/discovery"

	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	apiServerTimeout = 20 * time.Second

	// A failing refresh is tried again on the second next run of the check, then less and less often.
	initialRetryDelay = 15 * time.Second
	maxRetryDelay     = 15 * time.Minute
)

// Fetch returns the resources that the API server serves. When only some API group versions fail, it returns the
// others with a [k8sdiscovery.ErrGroupDiscoveryFailed] error.
type Fetch func() ([]*metav1.APIResourceList, error)

// Discovery caches the API resources that the API server serves.
type Discovery struct {
	fetch     Fetch
	resources map[schema.GroupVersion][]metav1.APIResource
	failed    []schema.GroupVersion

	// stale is set when a CRD changes what the API server serves.
	stale   atomic.Bool
	backoff wait.Backoff
	// nextTry is when the next refresh can run, after a failure.
	nextTry time.Time
}

// New returns a discovery that fetches the resources with fetch. It is empty until [Discovery.Update] succeeds.
func New(fetch Fetch) *Discovery {
	return &Discovery{fetch: fetch, resources: map[schema.GroupVersion][]metav1.APIResource{}, backoff: newBackoff()}
}

// NewFromAPIServer returns a discovery of the API server of the Agent.
func NewFromAPIServer() *Discovery {
	return New(fetchFromAPIServer)
}

func newBackoff() wait.Backoff {
	return wait.Backoff{Duration: initialRetryDelay, Factor: 2, Steps: math.MaxInt32, Cap: maxRetryDelay}
}

// Update refreshes the resources when they are stale or miss one of the API groups, unless it waits after a failure.
// It reports whether it refreshed them. It fails when they are still stale or incomplete; the failure of another
// group does not matter.
func (d *Discovery) Update(groups map[string]struct{}) (refreshed bool, err error) {
	if d.isComplete(groups) && !d.stale.Load() {
		return false, nil
	}
	if time.Now().Before(d.nextTry) {
		log.Debugf("Waiting until %s before refreshing the Kubernetes API discovery", d.nextTry)
		return false, nil
	}

	// Swap before refreshing, so that a change during the refresh triggers another one.
	stale := d.stale.Swap(false)
	updated, err := d.refresh()
	failed := !d.isComplete(groups) || (err != nil && !k8sdiscovery.IsGroupDiscoveryFailedError(err))
	if updated || !failed {
		d.backoff, d.nextTry = newBackoff(), time.Time{}
	}
	if !failed {
		return true, nil
	}
	if stale {
		d.stale.Store(true)
	}
	delay := d.backoff.Step()
	d.nextTry = time.Now().Add(delay)
	return true, fmt.Errorf("Kubernetes API discovery failed, retrying in %s: %w", delay, err)
}

// isComplete reports whether the last refresh discovered every version of the API groups.
func (d *Discovery) isComplete(groups map[string]struct{}) bool {
	return !d.IsEmpty() && !slices.ContainsFunc(d.failed, func(gv schema.GroupVersion) bool {
		_, selected := groups[gv.Group]
		return selected
	})
}

// refresh fetches the resources. A group version that fails keeps the resources that it served before; the others
// that the API server no longer serves, like those of a removed CRD, are dropped. It reports whether the API server
// serves resources that it did not before.
func (d *Discovery) refresh() (updated bool, err error) {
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

func fetchFromAPIServer() ([]*metav1.APIResourceList, error) {
	ctx, cancel := context.WithTimeout(context.Background(), apiServerTimeout)
	defer cancel()
	client, err := apiserver.WaitForAPIClient(ctx)
	if err != nil {
		return nil, err
	}
	_, lists, err := client.Cl.Discovery().ServerGroupsAndResources()
	var groupErr *k8sdiscovery.ErrGroupDiscoveryFailed
	if errors.As(err, &groupErr) {
		for gv, gvErr := range groupErr.Groups {
			log.Warnc(fmt.Sprintf("Resources for API group version %s could not be discovered: %s", gv, gvErr), orchestrator.ExtraLogContext...)
		}
	}
	return lists, err
}

// failedGroupVersions returns the group versions of a group discovery error, sorted.
func failedGroupVersions(err error) []schema.GroupVersion {
	var groupErr *k8sdiscovery.ErrGroupDiscoveryFailed
	if !errors.As(err, &groupErr) {
		return nil
	}
	failed := make([]schema.GroupVersion, 0, len(groupErr.Groups))
	for gv := range groupErr.Groups {
		failed = append(failed, gv)
	}
	slices.SortFunc(failed, func(a, b schema.GroupVersion) int { return strings.Compare(a.String(), b.String()) })
	return failed
}
