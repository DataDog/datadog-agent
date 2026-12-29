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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
)

// maxListedCollectors is the maximum number of crd_collectors entries.
const maxListedCollectors = 100

// Target is a registry entry that the API server serves, at the version that the check collects.
type Target struct {
	Resource registry.Resource
	// Version is the collected version. GVR is the watched resource, which can be another one, like the configmaps for
	// the Helm releases.
	Version string
	GVR     schema.GroupVersionResource
	Kind    string
	// Namespaced reports whether the resource is namespaced, so whether the namespace option of the check applies.
	Namespaced bool
}

// Name returns the name of the collector of the target, with its group and version, like "apps/v1/deployments".
func (t Target) Name() string {
	if gv := t.GroupVersion(); gv != "" {
		return gv + "/" + t.Resource.Resource
	}
	return t.Resource.Resource
}

// GroupVersion returns the group and version of the collected resource, like "apps/v1", or "" when it has none.
func (t Target) GroupVersion() string {
	if t.Version == "" {
		return ""
	}
	return schema.GroupVersion{Group: t.Resource.Group, Version: t.Version}.String()
}

// Key identifies the collected resource whatever its version, like "deployments.apps".
func (t Target) Key() string {
	return schema.GroupResource{Group: t.Resource.Group, Resource: t.Resource.Resource}.String()
}

// Selection is what the check configuration selects: collector names, either "name" or "group/version/name". Without
// Collectors, the enabled registry entries are selected, unless Collectors is an empty list and CRDCollectors are set.
type Selection struct {
	Collectors    []string
	CRDCollectors []string
}

// Select returns the targets of a selection that the API server serves, and warnings for the listed collectors that
// it cannot collect.
func (d *Discovery) Select(selection Selection) (targets []Target, warnings []string) {
	entries, warnings := selection.entries()
	selected := map[string]struct{}{}
	for _, entry := range entries {
		entryTargets := d.resolve(entry)
		for _, target := range entryTargets {
			if _, found := selected[target.Key()]; found {
				continue
			}
			selected[target.Key()] = struct{}{}
			targets = append(targets, target)
		}
	}
	return targets, warnings
}

// Groups returns the API groups of a selection, whose discovery failures matter.
func (selection Selection) Groups() map[string]struct{} {
	entries, _ := selection.entries()
	groups := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		groups[entry.Group] = struct{}{}
		if entry.DerivedFrom != nil {
			groups[entry.DerivedFrom.Group] = struct{}{}
		}
	}
	return groups
}

// entries returns the registry entries of a selection, with the entries that come with them: the enabled custom
// resources with the CRDs, and the companions like the terminated pods with the pods, as the collector bundle selects.
func (selection Selection) entries() (entries []registry.Resource, warnings []string) {
	// A clone, because the selection holds the slices of the check configuration.
	listed := slices.Clone(selection.CRDCollectors)
	if len(listed) > maxListedCollectors {
		warnings = append(warnings, fmt.Sprintf("Too many crd collectors are configured, will only collect the first %d collectors", maxListedCollectors))
		listed = listed[:maxListedCollectors]
	}
	onlyCRDs := selection.Collectors != nil && len(selection.Collectors) == 0 && len(listed) > 0
	listed = append(listed, selection.Collectors...)

	if len(selection.Collectors) == 0 && !onlyCRDs {
		for _, entry := range registry.Resources() {
			if entry.IsEnabled() {
				entries = append(entries, entry)
			}
		}
	}
	for _, name := range listed {
		entry, err := lookup(name)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("Unsupported collector %s: %s", name, err))
			continue
		}
		entries = append(entries, entry)
	}
	if onlyCRDs {
		return entries, warnings
	}

	names := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		names[entry.Resource] = struct{}{}
	}
	_, withCRDs := names[utilTypes.CrdName]
	for _, entry := range registry.Resources() {
		if !entry.IsEnabled() {
			continue
		}
		if _, found := names[entry.AddedWith]; found || (withCRDs && entry.IsCustomResource()) {
			entries = append(entries, entry)
		}
	}
	return entries, warnings
}

// Lists reports whether the selection names the resource of a target, rather than adding it as a built-in custom
// resource or a companion.
func (selection Selection) Lists(target Target) bool {
	for _, name := range append(slices.Clone(selection.CRDCollectors), selection.Collectors...) {
		if entry, err := lookup(name); err == nil && entry.Group == target.GVR.Group && entry.Resource == target.GVR.Resource {
			return true
		}
	}
	return false
}

// lookup returns the registry entry of a collector name. A name with its group and version selects that version, and
// a resource that the registry does not list is collected like a custom resource.
func lookup(name string) (registry.Resource, error) {
	groupVersion, resource, ok := strings.CutLast(name, "/")
	if !ok {
		for _, entry := range registry.Resources() {
			if entry.Resource != "" && entry.Resource == name {
				return entry, nil
			}
		}
		return registry.Resource{}, fmt.Errorf("unknown resource, use <group>/<version>/%s", name)
	}

	gv, err := schema.ParseGroupVersion(groupVersion)
	if err != nil {
		return registry.Resource{}, err
	}
	if gv == (schema.GroupVersion{Version: "v1"}) && resource == "secrets" {
		return registry.Resource{}, errors.New("secrets can contain sensitive data")
	}
	entry, found := registry.Lookup(gv.Group, resource)
	if !found {
		// Discovery gives the kind.
		if entry, err = registry.CustomResource(resource, gv.String(), ""); err != nil {
			return registry.Resource{}, err
		}
	}
	entry.Versions = []string{gv.Version}
	return entry, nil
}

// resolve returns the targets of an entry: its resource at the first version that the API server serves, or every
// resource of that group version for an entry without resource.
func (d *Discovery) resolve(entry registry.Resource) []Target {
	// The deletion watch of the pods replaces the event source of the terminated pods.
	if !entry.Stored() {
		return nil
	}
	if entry.DerivedFrom != nil {
		if _, found := d.Find(*entry.DerivedFrom); !found {
			return nil
		}
		return []Target{{Resource: entry, Version: entry.Versions[0], GVR: *entry.DerivedFrom, Kind: entry.Kind}}
	}

	for _, version := range entry.Versions {
		if entry.Resource != "" {
			gvr := entry.GVR(version)
			if r, found := d.Find(gvr); found {
				return []Target{newTarget(entry, version, gvr, r)}
			}
			continue
		}

		var targets []Target
		gv := schema.GroupVersion{Group: entry.Group, Version: version}
		for _, r := range d.Resources(gv) {
			groupEntry := entry
			groupEntry.Resource = r.Name
			targets = append(targets, newTarget(groupEntry, version, gv.WithResource(r.Name), r))
		}
		if len(targets) > 0 {
			return targets
		}
	}
	return nil
}

// newTarget returns the target of an entry at a version, with the scope, and the kind of a custom resource, that
// discovery reports.
func newTarget(entry registry.Resource, version string, gvr schema.GroupVersionResource, r metav1.APIResource) Target {
	// Like the existing pipeline, collect every custom resource as one of crd_collectors, whatever entry selects it.
	if entry.IsCustomResource() {
		if custom, err := registry.CustomResource(gvr.Resource, gvr.GroupVersion().String(), entry.Kind); err == nil {
			entry = custom
		}
	}
	entry.ClusterScoped = !r.Namespaced
	if entry.Kind == "" {
		entry.Kind = r.Kind
	}
	return Target{Resource: entry, Version: version, GVR: gvr, Kind: entry.Kind, Namespaced: r.Namespaced}
}

// Source returns the target of the resource that a derived target comes from, like the nodes of the cluster.
func (d *Discovery) Source(derived Target) (Target, bool) {
	from := derived.Resource.DerivedFrom
	if from == nil {
		return Target{}, false
	}
	entry, found := registry.Lookup(from.Group, from.Resource)
	if !found {
		return Target{}, false
	}
	r, found := d.Find(*from)
	if !found {
		return Target{}, false
	}
	entry.Versions = []string{from.Version}
	return newTarget(entry, from.Version, *from, r), true
}
