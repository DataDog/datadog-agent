// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package discovery

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
)

// maxListedCollectors is the maximum number of crd_collectors entries.
const maxListedCollectors = 100

// Target is a registry entry that the API server serves, at the version that the check collects.
type Target struct {
	Resource registry.Resource
	GVR      schema.GroupVersionResource
	Kind     string
	// Namespaced reports whether the resource is namespaced, so whether the namespace option of the check applies.
	Namespaced bool
}

// Name returns the name of the collector of the target, with its group and version, like "apps/v1/deployments".
func (t Target) Name() string {
	return t.GVR.GroupVersion().String() + "/" + t.Resource.CollectorName()
}

// Key identifies the collected resource whatever its version, like "deployments.apps", for the statistics and the
// cache of sent manifests.
func (t Target) Key() string {
	return schema.GroupResource{Group: t.GVR.Group, Resource: t.Resource.CollectorName()}.String()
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

// Lists reports whether the selection names the resource of a target, rather than selecting it by default or with
// another one.
func (selection Selection) Lists(target Target) bool {
	return slices.ContainsFunc(slices.Concat(selection.CRDCollectors, selection.Collectors), func(name string) bool {
		entry, err := lookup(name)
		return err == nil && entry.Group == target.GVR.Group && entry.CollectorName() == target.Resource.CollectorName()
	})
}

// entries returns the registry entries of a selection, with the enabled entries that come with them, like the
// custom resources with the CRDs.
func (selection Selection) entries() (entries []registry.Resource, warnings []string) {
	// A clone, because the selection holds the slices of the check configuration.
	listed := slices.Clone(selection.CRDCollectors)
	if len(listed) > maxListedCollectors {
		warnings = append(warnings, fmt.Sprintf("Too many crd collectors are configured, will only collect the first %d collectors", maxListedCollectors))
		listed = listed[:maxListedCollectors]
	}
	onlyCRDCollectors := selection.Collectors != nil && len(selection.Collectors) == 0 && len(listed) > 0
	listed = append(listed, selection.Collectors...)

	if len(selection.Collectors) == 0 && !onlyCRDCollectors {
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
	if onlyCRDCollectors {
		return entries, warnings
	}

	names := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		names[entry.CollectorName()] = struct{}{}
	}
	for _, entry := range registry.Resources() {
		_, added := names[entry.AddedWith]
		if added && entry.AddedWith != "" && entry.IsEnabled() {
			entries = append(entries, entry)
		}
	}
	return entries, warnings
}

// lookup returns the registry entry of a collector name. A name with its group and version selects that version, and
// a resource that the registry does not list is collected like a custom resource.
func lookup(name string) (registry.Resource, error) {
	groupVersion, resource, ok := strings.CutLast(name, "/")
	if !ok {
		for _, entry := range registry.Resources() {
			if entry.Resource != "" && entry.CollectorName() == name {
				return entry, nil
			}
		}
		return registry.Resource{}, fmt.Errorf("unknown resource, use <group>/<version>/%s", name)
	}

	gv, err := schema.ParseGroupVersion(groupVersion)
	if err != nil {
		return registry.Resource{}, err
	}
	entry, found := registry.Lookup(gv.Group, resource)
	if !found {
		entry = registry.Unlisted(gv.Group, resource, gv.Version)
	}
	entry.Versions = []string{gv.Version}
	return entry, nil
}

// resolve returns the targets of an entry: its resource at the first version that the API server serves, or every
// resource of that group version for an entry without resource.
func (d *Discovery) resolve(entry registry.Resource) []Target {
	if entry.DerivedFrom != nil {
		if _, found := d.Find(*entry.DerivedFrom); !found {
			return nil
		}
		gvr := schema.GroupVersionResource{Group: entry.Group, Version: entry.Versions[0], Resource: entry.Resource}
		return []Target{{Resource: entry, GVR: gvr, Kind: entry.Kind}}
	}

	for _, version := range entry.Versions {
		gv := schema.GroupVersion{Group: entry.Group, Version: version}
		if entry.Resource != "" {
			if r, found := d.Find(gv.WithResource(entry.Resource)); found {
				return []Target{{Resource: entry, GVR: gv.WithResource(r.Name), Kind: r.Kind, Namespaced: r.Namespaced}}
			}
			continue
		}

		var targets []Target
		for _, r := range d.Resources(gv) {
			groupEntry := entry
			groupEntry.Resource = r.Name
			targets = append(targets, Target{Resource: groupEntry, GVR: gv.WithResource(r.Name), Kind: r.Kind, Namespaced: r.Namespaced})
		}
		if len(targets) > 0 {
			return targets
		}
	}
	return nil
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
	return Target{Resource: entry, GVR: *from, Kind: r.Kind, Namespaced: r.Namespaced}, true
}
