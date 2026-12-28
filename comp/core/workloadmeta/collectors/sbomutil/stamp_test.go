// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sbomutil

import (
	"slices"
	"testing"
	"time"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
	"github.com/DataDog/datadog-agent/pkg/util/pointer"
)

const serial = "urn:uuid:3e671687-395b-41f5-a30f-a58921a69b79"

// stampBOM returns a BOM with OS packages, application packages and a
// component outside the index, and its index.
func stampBOM(t *testing.T) (*cyclonedx_v1_4.Bom, *usage.Index) {
	t.Helper()
	comp := func(ref string, props ...*cyclonedx_v1_4.Property) *cyclonedx_v1_4.Component {
		return &cyclonedx_v1_4.Component{BomRef: pointer.Ptr(ref), Name: ref, Properties: props}
	}
	bom := &cyclonedx_v1_4.Bom{
		SerialNumber: pointer.Ptr(serial),
		Metadata:     &cyclonedx_v1_4.Metadata{Properties: []*cyclonedx_v1_4.Property{property("aquasecurity:trivy:SchemaVersion", "2")}},
		Components: []*cyclonedx_v1_4.Component{
			comp("bash", property("aquasecurity:trivy:SrcName", "bash")),
			comp("tzdata"),
			comp("express"),
			comp("lodash"),
			// The usage of an earlier stamp, which the report replaces.
			comp("gzip", property(LastAccessProperty, "5"), property(RunningAsRootProperty, "true"), property(RunningReplacedProperty, "pkg:deb/debian/gzip@1.12")),
			comp("jdk"),
		},
	}
	var b usage.Builder
	b.Add(usage.Component{BOMRef: "bash", Class: usage.ClassOS, PURL: "pkg:deb/debian/bash@5.2.21-2"}, "/usr/bin/bash")
	b.Add(usage.Component{BOMRef: "tzdata", Class: usage.ClassOS}, "/usr/share/zoneinfo/UTC")
	b.Add(usage.Component{BOMRef: "express", Class: usage.ClassLanguage}, "/app/node_modules/express/package.json")
	b.Add(usage.Component{BOMRef: "lodash", Class: usage.ClassLanguage}, "/app/node_modules/lodash/package.json")
	b.Add(usage.Component{BOMRef: "gzip", Class: usage.ClassOS}, "/usr/bin/gzip")
	return bom, b.Build(serial, time.Unix(100, 0), time.Unix(110, 0))
}

// ran returns a report of the files at paths, run at the times they map to,
// as root.
func ran(paths map[string]int64, truncated bool) *usage.Report {
	r := &usage.Report{ObservedSince: 50, Truncated: truncated, KeyKind: usage.KeyImage, ImageID: "sha256:abc"}
	times := make(map[uint64]int64)
	for p, at := range paths {
		for _, key := range usage.AppendKeys(nil, p) {
			times[key] = at
			r.Keys = append(r.Keys, key)
		}
	}
	slices.Sort(r.Keys)
	for _, key := range r.Keys {
		r.LastSeen = append(r.LastSeen, times[key])
		r.Flags = append(r.Flags, usage.FlagRoot)
	}
	return r
}

// usageOf returns the usage properties of each component of bom, by name.
func usageOf(bom *cyclonedx_v1_4.Bom) map[string]map[string]string {
	out := make(map[string]map[string]string)
	for _, c := range bom.GetComponents() {
		props := make(map[string]string)
		for _, p := range c.GetProperties() {
			if isUsageProperty(p) {
				props[p.GetName()] = p.GetValue()
			}
		}
		out[c.GetName()] = props
	}
	return out
}

func TestStamp(t *testing.T) {
	bom, index := stampBOM(t)
	before := proto.Clone(bom)

	got := Stamp(bom, index, ran(map[string]int64{
		"/usr/bin/bash": 200,
		"/app/node_modules/express/lib/router/index.js": 300,
	}, false), nil)

	seen := func(at string) map[string]string {
		return map[string]string{LastAccessProperty: at, HasSetSuidBitProperty: "false", RunningAsRootProperty: "true"}
	}
	unseen := map[string]string{LastAccessProperty: "0", HasSetSuidBitProperty: "false", RunningAsRootProperty: "false"}
	assert.Equal(t, map[string]map[string]string{
		"bash":    seen("200"),
		"tzdata":  unseen,
		"express": seen("300"),
		"lodash":  {},
		"gzip":    unseen,
		"jdk":     {},
	}, usageOf(got))

	since, ok := UsageObservedSince(got)
	require.True(t, ok)
	assert.Equal(t, int64(50), since.Unix())
	assert.True(t, proto.Equal(before, bom), "Stamp changed its input")
	assert.Same(t, bom.Components[5], got.Components[5], "an untouched component was copied")

	// Stamping the result again gives the same usage.
	again := Stamp(got, index, ran(map[string]int64{"/usr/bin/bash": 200, "/app/node_modules/express/lib/router/index.js": 300}, false), nil)
	assert.Equal(t, usageOf(got), usageOf(again))
}

// TestStampTruncated checks that a truncated report leaves the OS packages it
// misses bare, as one of their files may have run.
func TestStampTruncated(t *testing.T) {
	bom, index := stampBOM(t)
	got := Stamp(bom, index, ran(map[string]int64{"/usr/bin/bash": 200}, true), nil)
	props := usageOf(got)
	assert.Equal(t, "200", props["bash"][LastAccessProperty])
	assert.Empty(t, props["tzdata"])
	assert.Empty(t, props["gzip"])
}

func TestStampLeavesBOM(t *testing.T) {
	bom, index := stampBOM(t)
	report := ran(map[string]int64{"/usr/bin/bash": 200}, false)
	assert.Same(t, bom, Stamp(bom, nil, report, nil))
	assert.Same(t, bom, Stamp(bom, index, nil, nil))
	assert.Nil(t, Stamp(nil, index, report, nil))

	var b usage.Builder
	other := b.Build("urn:uuid:other", time.Time{}, time.Time{})
	assert.Same(t, bom, Stamp(bom, other, report, nil), "an index of another BOM stamped it")
}

func TestStampKeepsOneComponentPerBOMRef(t *testing.T) {
	bom, index := stampBOM(t)
	bom.Components = append(bom.Components, bom.Components[0])
	got := Stamp(bom, index, ran(map[string]int64{"/usr/bin/bash": 200}, false), nil)
	assert.Len(t, got.Components, 6)
}

// TestStampRunningReplaced checks that the host component of a file whose
// replaced build a process still runs names that build, another version of
// its package, while its own usage describes the installed build, which never
// ran. A replaced build of the same version, or one of another package,
// leaves the property out, and the first credits the installed build.
func TestStampRunningReplaced(t *testing.T) {
	bom, index := stampBOM(t)
	bash := usage.Key("/usr/bin/bash")
	report := &usage.Report{
		KeyKind:  usage.KeyHost,
		Replaced: []usage.Replaced{{Key: bash, ReplacedAt: 50, LastSeen: 40, Flags: usage.FlagRoot, StillRunning: true}},
	}

	got := usageOf(Stamp(bom, index, report, map[uint64][]string{bash: {"pkg:deb/debian/bash@5.2.15-2"}}))
	assert.Equal(t, map[string]string{
		LastAccessProperty:      "0",
		HasSetSuidBitProperty:   "false",
		RunningAsRootProperty:   "false",
		RunningReplacedProperty: "pkg:deb/debian/bash@5.2.15-2",
	}, got["bash"])

	got = usageOf(Stamp(bom, index, report, map[uint64][]string{bash: {"pkg:deb/debian/bash@5.2.21-2"}}))
	assert.Equal(t, map[string]string{
		LastAccessProperty:    "40",
		HasSetSuidBitProperty: "false",
		RunningAsRootProperty: "true",
	}, got["bash"], "a build of the same version is the installed one")

	got = usageOf(Stamp(bom, index, report, map[uint64][]string{bash: {"pkg:golang/github.com/spf13/cobra@v1.8.0"}}))
	assert.NotContains(t, got["bash"], RunningReplacedProperty, "the build of another package named")
	assert.NotContains(t, usageOf(Stamp(bom, index, report, nil))["bash"], RunningReplacedProperty)
}

// TestStampRunningReplacedTruncated checks that a component without usage,
// as a truncated report leaves an OS package that never ran, names the
// replaced build that a process still runs.
func TestStampRunningReplacedTruncated(t *testing.T) {
	bom, index := stampBOM(t)
	bash := usage.Key("/usr/bin/bash")
	report := &usage.Report{
		KeyKind:   usage.KeyHost,
		Truncated: true,
		Replaced:  []usage.Replaced{{Key: bash, ReplacedAt: 50, LastSeen: 40, Flags: usage.FlagRoot, StillRunning: true}},
	}
	got := usageOf(Stamp(bom, index, report, map[uint64][]string{bash: {"pkg:deb/debian/bash@5.2.15-2"}}))
	assert.Equal(t, map[string]string{RunningReplacedProperty: "pkg:deb/debian/bash@5.2.15-2"}, got["bash"])
}

// TestStampRunningReplacedBuilds checks that the component of a host file
// names each replaced build that processes still run, and that those builds
// stay on the components of the index.
func TestStampRunningReplacedBuilds(t *testing.T) {
	bom, index := stampBOM(t)
	bash := usage.Key("/usr/bin/bash")
	report := &usage.Report{KeyKind: usage.KeyHost, Replaced: []usage.Replaced{{Key: bash, ReplacedAt: 50, LastSeen: 40, StillRunning: true}}}
	stamped := Stamp(bom, index, report, map[uint64][]string{bash: {"pkg:deb/debian/bash@5.2.15-2", "pkg:deb/debian/bash@5.1-2"}})
	var got []string
	for _, c := range stamped.GetComponents() {
		for _, p := range c.GetProperties() {
			if p.GetName() == RunningReplacedProperty {
				got = append(got, c.GetName()+" "+p.GetValue())
			}
		}
	}
	assert.Equal(t, []string{"bash pkg:deb/debian/bash@5.1-2", "bash pkg:deb/debian/bash@5.2.15-2"}, got)
}
