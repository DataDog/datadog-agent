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
	b.Add(usage.Component{BOMRef: "bash", Class: usage.ClassOS}, "/usr/bin/bash")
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
	}, false))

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
	again := Stamp(got, index, ran(map[string]int64{"/usr/bin/bash": 200, "/app/node_modules/express/lib/router/index.js": 300}, false))
	assert.Equal(t, usageOf(got), usageOf(again))
}

// TestStampTruncated checks that a truncated report leaves the OS packages it
// misses bare, as one of their files may have run.
func TestStampTruncated(t *testing.T) {
	bom, index := stampBOM(t)
	got := Stamp(bom, index, ran(map[string]int64{"/usr/bin/bash": 200}, true))
	props := usageOf(got)
	assert.Equal(t, "200", props["bash"][LastAccessProperty])
	assert.Empty(t, props["tzdata"])
	assert.Empty(t, props["gzip"])
}

func TestStampLeavesBOM(t *testing.T) {
	bom, index := stampBOM(t)
	report := ran(map[string]int64{"/usr/bin/bash": 200}, false)
	assert.Same(t, bom, Stamp(bom, nil, report))
	assert.Same(t, bom, Stamp(bom, index, nil))
	assert.Nil(t, Stamp(nil, index, report))

	var b usage.Builder
	other := b.Build("urn:uuid:other", time.Time{}, time.Time{})
	assert.Same(t, bom, Stamp(bom, other, report), "an index of another BOM stamped it")
}

func TestStampKeepsOneComponentPerBOMRef(t *testing.T) {
	bom, index := stampBOM(t)
	bom.Components = append(bom.Components, bom.Components[0])
	got := Stamp(bom, index, ran(map[string]int64{"/usr/bin/bash": 200}, false))
	assert.Len(t, got.Components, 6)
}
