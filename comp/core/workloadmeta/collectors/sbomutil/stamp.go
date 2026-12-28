// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sbomutil

import (
	"slices"
	"strconv"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"

	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
)

// RunningReplacedProperty names the purl of the build of a host package that
// processes still run after an upgrade replaced it.
const RunningReplacedProperty = "datadog:usage:RunningReplaced"

// Stamp returns bom with the runtime usage that report gives its components
// through index, the usage index of bom:
//
//   - A component that a key of report reaches gets LastSeenRunning,
//     HasSetSuidBit and RunningAsRoot.
//   - An OS package that no key reaches gets them as "0", "false" and "false",
//     the index holding all of its files, unless report is truncated.
//   - Any other component keeps the properties of the scan.
//   - A host component whose replaced build a process still runs gets
//     RunningReplaced, the purl of that build, as replaced, the purls of the
//     replaced builds of the host files by key, gives it.
//
// The usage properties bom carries go first, so that the result depends on
// report alone, and the metadata of the result gets the ObservedSince of
// report. Stamp leaves bom as it is: the result shares the components it
// leaves unchanged. It returns bom itself when index or report is nil, or when
// index describes another BOM.
func Stamp(bom *cyclonedx_v1_4.Bom, index *usage.Index, report *usage.Report, replaced map[uint64][]string) *cyclonedx_v1_4.Bom {
	if bom == nil || index == nil || report == nil || index.Serial() != bom.GetSerialNumber() {
		return bom
	}

	used := usage.JoinBuilds(index, report, replaced)
	replacedBuilds := usage.RunningReplaced(index, report, replaced)
	byRef := make(map[string]int, index.Len())
	for i := range index.Len() {
		byRef[index.Component(i).BOMRef] = i
	}

	stamped := &cyclonedx_v1_4.Bom{
		SpecVersion:        bom.SpecVersion,
		Version:            bom.Version,
		SerialNumber:       bom.SerialNumber,
		Metadata:           withObservedSince(bom.Metadata, report.ObservedSince),
		Services:           bom.Services,
		ExternalReferences: bom.ExternalReferences,
		Dependencies:       bom.Dependencies,
		Compositions:       bom.Compositions,
		Vulnerabilities:    bom.Vulnerabilities,
		Components:         make([]*cyclonedx_v1_4.Component, 0, len(bom.Components)),
	}

	// The merge of earlier reports kept one component of each bom-ref.
	seen := make(map[string]struct{}, len(bom.Components))
	for _, comp := range bom.Components {
		if comp == nil {
			continue
		}
		ref := comp.GetBomRef()
		if ref != "" {
			if _, dup := seen[ref]; dup {
				continue
			}
			seen[ref] = struct{}{}
		}

		i, indexed := byRef[ref]
		var running []string
		if indexed {
			running = replacedBuilds[i]
		}
		var properties []*cyclonedx_v1_4.Property
		switch {
		case indexed && used[i].LastSeen != 0:
			properties = usageProperties(comp.Properties, strconv.FormatInt(used[i].LastSeen, 10),
				used[i].Flags&usage.FlagSetuid != 0, used[i].Flags&usage.FlagRoot != 0)
		case indexed && index.Component(i).Class == usage.ClassOS && !report.Truncated:
			properties = usageProperties(comp.Properties, "0", false, false)
		case len(running) > 0 || slices.ContainsFunc(comp.Properties, isUsageProperty):
			properties = slices.DeleteFunc(slices.Clone(comp.Properties), isUsageProperty)
		default:
			stamped.Components = append(stamped.Components, comp)
			continue
		}
		for _, purl := range running {
			properties = append(properties, property(RunningReplacedProperty, purl))
		}
		copied := copyComponent(comp)
		copied.Properties = properties
		stamped.Components = append(stamped.Components, copied)
	}
	return stamped
}

// usageProperties returns properties without the usage properties they hold,
// followed by the three that a component used last at lastSeen gets.
func usageProperties(properties []*cyclonedx_v1_4.Property, lastSeen string, setuid, root bool) []*cyclonedx_v1_4.Property {
	out := make([]*cyclonedx_v1_4.Property, 0, len(properties)+3)
	for _, p := range properties {
		if !isUsageProperty(p) {
			out = append(out, p)
		}
	}
	return append(out,
		property(LastAccessProperty, lastSeen),
		property(HasSetSuidBitProperty, strconv.FormatBool(setuid)),
		property(RunningAsRootProperty, strconv.FormatBool(root)),
	)
}

// isUsageProperty reports whether p is a property that a stamp writes.
func isUsageProperty(p *cyclonedx_v1_4.Property) bool {
	return isRuntimeProperty(p) || p.GetName() == RunningReplacedProperty
}

func property(name, value string) *cyclonedx_v1_4.Property {
	return &cyclonedx_v1_4.Property{Name: name, Value: &value}
}

// withObservedSince returns a copy of metadata with since, in unix seconds, as
// its UsageObservedSinceProperty, and without one when since is 0.
func withObservedSince(metadata *cyclonedx_v1_4.Metadata, since int64) *cyclonedx_v1_4.Metadata {
	copied := &cyclonedx_v1_4.Metadata{
		Timestamp:   metadata.GetTimestamp(),
		Tools:       metadata.GetTools(),
		Authors:     metadata.GetAuthors(),
		Component:   metadata.GetComponent(),
		Manufacture: metadata.GetManufacture(),
		Supplier:    metadata.GetSupplier(),
		Licenses:    metadata.GetLicenses(),
	}
	for _, p := range metadata.GetProperties() {
		if p.GetName() != UsageObservedSinceProperty {
			copied.Properties = append(copied.Properties, p)
		}
	}
	if since != 0 {
		copied.Properties = append(copied.Properties, property(UsageObservedSinceProperty, strconv.FormatInt(since, 10)))
	}
	return copied
}
