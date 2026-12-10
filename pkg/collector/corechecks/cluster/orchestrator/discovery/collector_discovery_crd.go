// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package discovery

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sDiscovery "k8s.io/client-go/discovery"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/inventory"
	k8sCollectors "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/k8s"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
)

// DiscoveryCache is a cache for the discovery collector.
type DiscoveryCache struct {
	Groups              []*v1.APIGroup
	Resources           []*v1.APIResourceList
	Filled              bool
	CollectorForVersion map[CollectorVersion]struct{}
}

// CollectorVersion represents a group version of a collector with its kind.
type CollectorVersion struct {
	GroupVersion string
	Kind         string
}

// DiscoveryCollector stores all the discovered resources and their versions.
type DiscoveryCollector struct {
	cache               DiscoveryCache
	failedGroupVersions []schema.GroupVersion
	fetch               ServerGroupsAndResourcesFunc
	// pipeline is the pipeline of the custom resource collectors.
	pipeline collectors.Pipeline
}

// NewDiscoveryCollector returns a new DiscoveryCollector instance that fetches groups and resources with fetch. The
// cache is empty until [DiscoveryCollector.Refresh] is called.
func NewDiscoveryCollector(fetch ServerGroupsAndResourcesFunc) *DiscoveryCollector {
	return &DiscoveryCollector{
		cache: DiscoveryCache{CollectorForVersion: map[CollectorVersion]struct{}{}},
		fetch: fetch,
	}
}

// NewDiscoveryCollectorForInventory returns a new DiscoveryCollector instance backed by the API server.
func NewDiscoveryCollectorForInventory() *DiscoveryCollector {
	return NewDiscoveryCollector(GetServerGroupsAndResources)
}

// ForPipeline makes the discovery create the custom resource collectors of a pipeline.
func (d *DiscoveryCollector) ForPipeline(pipeline collectors.Pipeline) *DiscoveryCollector {
	d.pipeline = pipeline
	return d
}

// GroupsAndResources returns the groups and resources stored in the cache.
func (d *DiscoveryCollector) GroupsAndResources() ([]*v1.APIGroup, []*v1.APIResourceList) {
	return d.cache.Groups, d.cache.Resources
}

// FailedGroupVersions returns the API group versions whose resources the last successful refresh could not discover.
func (d *DiscoveryCollector) FailedGroupVersions() []schema.GroupVersion {
	return d.failedGroupVersions
}

// IsNotEmpty reports whether resources have been discovered at least once, possibly partially.
func (d *DiscoveryCollector) IsNotEmpty() bool {
	return d.cache.Filled
}

// Refresh fetches groups and resources and adds them to the cache. Resources discovered before are kept, so a group
// version failing on a later call does not remove its resources. It reports whether new resources were added.
//
// An error is returned when the discovery failed or when it only discovered part of the API group versions. The
// resources discovered in the latter case are still added to the cache and the failed group versions are recorded.
func (d *DiscoveryCollector) Refresh() (updated bool, err error) {
	if d.fetch == nil {
		return false, errors.New("no source configured to discover resources")
	}

	groups, resources, err := d.fetch()
	partial := k8sDiscovery.IsGroupDiscoveryFailedError(err)
	if err != nil && !partial {
		return false, err
	}
	if len(resources) == 0 {
		return false, errors.New("failed to discover resources from API groups")
	}

	if d.cache.CollectorForVersion == nil {
		d.cache.CollectorForVersion = map[CollectorVersion]struct{}{}
	}
	for _, list := range resources {
		for _, resource := range list.APIResources {
			cv := CollectorVersion{
				GroupVersion: list.GroupVersion,
				Kind:         resource.Name,
			}
			if _, found := d.cache.CollectorForVersion[cv]; !found {
				d.cache.CollectorForVersion[cv] = struct{}{}
				updated = true
			}
		}
	}

	d.cache.Groups = groups
	d.cache.Resources = mergeResources(resources, d.cache.Resources)
	d.cache.Filled = true
	d.failedGroupVersions = failedGroupVersions(err)

	return updated, err
}

// SetCache sets the cache for the DiscoveryCollector. This is useful for testing purposes
func (d *DiscoveryCollector) SetCache(cache DiscoveryCache) {
	d.cache = cache
}

//nolint:revive // TODO(CAPP) Fix revive linter
func (d *DiscoveryCollector) VerifyForCRDInventory(resource string, groupVersion string) (collectors.K8sCollector, error) {
	collector, err := d.DiscoverCRDResource(resource, groupVersion)
	if err != nil {
		return nil, err
	}
	return collector, nil
}

//nolint:revive // TODO(CAPP) Fix revive linter
func (d *DiscoveryCollector) VerifyForInventory(resource string, groupVersion string, collectorInventory *inventory.CollectorInventory) (collectors.K8sCollector, error) {
	collector, err := d.DiscoverRegularResource(resource, groupVersion, collectorInventory)
	if err != nil {
		return nil, err
	}
	return collector, nil
}

//nolint:revive // TODO(CAPP) Fix revive linter
func (d *DiscoveryCollector) DiscoverCRDResource(resource string, groupVersion string) (collectors.K8sCollector, error) {
	var kind string
	for _, list := range d.cache.Resources {
		if list.GroupVersion != groupVersion {
			continue
		}
		for _, apiResource := range list.APIResources {
			if apiResource.Name == resource {
				kind = apiResource.Kind
				break
			}
		}
	}

	entry, err := registry.CustomResource(resource, groupVersion, kind)
	if err != nil {
		return nil, err
	}
	return d.isSupportCollector(k8sCollectors.NewResourceCollector(entry, entry.Versions[0], entry.Processing(d.pipeline, registry.Dependencies{}, entry.Versions[0])))
}

//nolint:revive // TODO(CAPP) Fix revive linter
func (d *DiscoveryCollector) DiscoverRegularResource(resource string, groupVersion string, collectorInventory *inventory.CollectorInventory) (collectors.K8sCollector, error) {
	var collector collectors.K8sCollector
	var err error

	if groupVersion == "" {
		collector, err = collectorInventory.CollectorForDefaultVersion(resource)
	} else {
		collector, err = collectorInventory.CollectorForVersion(resource, groupVersion)
	}
	if err != nil {
		return nil, err
	}
	if resource == utilTypes.ClusterName {
		return d.isSupportClusterCollector(collector, collectorInventory)
	}
	if resource == utilTypes.TerminatedPodName {
		return d.isSupportTerminatedPodCollector(collector, collectorInventory)
	}
	if resource == utilTypes.HelmReleaseConfigMapName {
		return d.isSupportUnderlyingCollector(collector, collectorInventory, utilTypes.ConfigMapName)
	}

	return d.isSupportCollector(collector)
}

func (d *DiscoveryCollector) isSupportCollector(collector collectors.K8sCollector) (collectors.K8sCollector, error) {
	if _, ok := d.cache.CollectorForVersion[CollectorVersion{
		GroupVersion: collector.Metadata().GroupVersion(),
		Kind:         collector.Metadata().Name,
	}]; ok {
		return collector, nil
	}
	return nil, fmt.Errorf("failed to discover resource %s", collector.Metadata().Name)
}

func (d *DiscoveryCollector) isSupportClusterCollector(collector collectors.K8sCollector, collectorInventory *inventory.CollectorInventory) (collectors.K8sCollector, error) {
	nodeCollector, err := collectorInventory.CollectorForDefaultVersion("nodes")
	if err != nil {
		return nil, fmt.Errorf("failed to discover cluster resource %w", err)
	}
	_, err = d.isSupportCollector(nodeCollector)
	if err != nil {
		return nil, fmt.Errorf("failed to discover resource %s", collector.Metadata().Name)
	}
	return collector, nil

}

func (d *DiscoveryCollector) isSupportTerminatedPodCollector(collector collectors.K8sCollector, collectorInventory *inventory.CollectorInventory) (collectors.K8sCollector, error) {
	podCollector, err := collectorInventory.CollectorForDefaultVersion("pods")
	if err != nil {
		return nil, fmt.Errorf("failed to discover pod resource %w", err)
	}
	_, err = d.isSupportCollector(podCollector)
	if err != nil {
		return nil, fmt.Errorf("failed to discover resource %s", collector.Metadata().Name)
	}
	return collector, nil

}

// isSupportUnderlyingCollector reports whether the resource that a derived collector reads from is discovered.
func (d *DiscoveryCollector) isSupportUnderlyingCollector(collector collectors.K8sCollector, collectorInventory *inventory.CollectorInventory, underlyingName string) (collectors.K8sCollector, error) {
	underlyingCollector, err := collectorInventory.CollectorForDefaultVersion(underlyingName)
	if err != nil {
		return nil, fmt.Errorf("failed to discover %s resource %w", underlyingName, err)
	}
	if _, err := d.isSupportCollector(underlyingCollector); err != nil {
		return nil, fmt.Errorf("failed to discover resource %s", collector.Metadata().Name)
	}
	return collector, nil
}

// List returns a list of CollectorVersion for the given group, version, and kind.
// An empty string for any argument means it can match any value.
func (d *DiscoveryCollector) List(group, version, kind string) []CollectorVersion {
	var result []CollectorVersion

	for cv := range d.cache.CollectorForVersion {
		// Skip subresources (e.g. "nodepools/scale", "pods/status"). Their names
		// always contain a "/", whereas full resource names never do. Subresources
		// are not listable/watchable on their own, so collecting them spins up an
		// informer that can never sync (e.g. karpenter.sh/v1 nodepools/scale).
		if strings.Contains(cv.Kind, "/") {
			continue
		}
		if !matchesGroupVersion(cv.GroupVersion, group, version) {
			continue
		}
		if kind != "" && cv.Kind != kind {
			continue
		}
		result = append(result, cv)
	}

	return result
}

// matchesGroupVersion reports whether a cached GroupVersion string (e.g. "apps/v1")
// matches the requested group and version filter.
// An empty group or version acts as a wildcard.
func matchesGroupVersion(cv, group, version string) bool {
	switch {
	case group == "" && version == "":
		return true
	case version == "":
		// Match any version within the group. Use "group/" prefix to avoid
		// "apps" incorrectly matching "appsextended/v1".
		return strings.HasPrefix(cv, group+"/")
	case group == "":
		// Core-group resources are stored without a group prefix (e.g. "v1").
		return cv == version
	default:
		return cv == group+"/"+version
	}
}

// OptimalVersion returns the best available version for a given group.
func (d *DiscoveryCollector) OptimalVersion(groupName, preferredVersion string, fallbackVersions []string) (string, bool) {
	supportedVersions := d.getSupportedVersions(groupName)
	if len(supportedVersions) == 0 {
		return "", false
	}

	// Try preferred version first
	if preferredVersion != "" && supportedVersions[preferredVersion] {
		return preferredVersion, true
	}

	// Try fallback versions in order
	for _, version := range fallbackVersions {
		if version != "" && supportedVersions[version] {
			return version, true
		}
	}

	return "", false
}

// getSupportedVersions returns a map of supported versions for the given group.
func (d *DiscoveryCollector) getSupportedVersions(groupName string) map[string]bool {
	for _, group := range d.cache.Groups {
		if group.Name == groupName {
			supportedVersions := make(map[string]bool, len(group.Versions))
			for _, version := range group.Versions {
				if version.Version != "" {
					supportedVersions[version.Version] = true
				}
			}
			return supportedVersions
		}
	}
	return nil
}

// failedGroupVersions returns the API group versions listed by a group discovery error, sorted for stable output.
func failedGroupVersions(err error) []schema.GroupVersion {
	var groupErr *k8sDiscovery.ErrGroupDiscoveryFailed
	if !errors.As(err, &groupErr) {
		return nil
	}

	failed := make([]schema.GroupVersion, 0, len(groupErr.Groups))
	for gv := range groupErr.Groups {
		failed = append(failed, gv)
	}
	slices.SortFunc(failed, func(a, b schema.GroupVersion) int {
		return strings.Compare(a.String(), b.String())
	})

	return failed
}

// mergeResources returns the resource lists of current followed by the lists of previous whose group version is
// missing from current.
func mergeResources(current, previous []*v1.APIResourceList) []*v1.APIResourceList {
	merged := make([]*v1.APIResourceList, 0, len(current)+len(previous))
	seen := make(map[string]struct{}, len(current))

	for _, list := range current {
		merged = append(merged, list)
		seen[list.GroupVersion] = struct{}{}
	}
	for _, list := range previous {
		if _, found := seen[list.GroupVersion]; !found {
			merged = append(merged, list)
		}
	}

	return merged
}
