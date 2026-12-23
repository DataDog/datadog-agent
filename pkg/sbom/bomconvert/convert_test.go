// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2022-present Datadog, Inc.

//go:build trivy || windows

package bomconvert

import (
	"testing"

	"github.com/CycloneDX/cyclonedx-go"
	fuzz "github.com/google/gofuzz"
	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/proto"
)

func FuzzConvertBOM(f *testing.F) {
	f.Add([]byte("caf\xe9"), false)
	f.Add([]byte("\xff\xfe\xfd\xfc\xfb\xfa\xf9\xf8"), true)
	f.Fuzz(func(t *testing.T, data []byte, simplifyBomRefMapping bool) {
		// Each string starts with 0xff, a byte that is invalid in UTF-8, as
		// package databases and file paths can hold.
		f := fuzz.NewFromGoFuzz(data).NilChance(0.8).NumElements(0, 2).Funcs(func(s *string, c fuzz.Continue) {
			b := make([]byte, 1+c.Intn(8))
			c.Read(b)
			b[0] = 0xff
			*s = string(b)
		})

		var bom cyclonedx.BOM
		f.Fuzz(&bom)
		bom.SpecVersion = cyclonedx.SpecVersion1_6

		pb := ConvertBOM(&bom, simplifyBomRefMapping)
		_, err := proto.Marshal(pb)

		assert.Nil(t, err)
		assert.Equal(t, pb.SpecVersion, cyclonedx.SpecVersion1_4.String())
	})
}

func TestConvertBOMWithRefs(t *testing.T) {
	components := []cyclonedx.Component{{BOMRef: "pkg:deb/debian/bash@5.2.15-2", Name: "bash"}, {BOMRef: "pkg:npm/express@4.18.2", Name: "express"}}
	for _, simplify := range []bool{false, true} {
		bom, ref := ConvertBOMWithRefs(&cyclonedx.BOM{SpecVersion: cyclonedx.SpecVersion1_6, Components: &components}, simplify)
		for i, c := range bom.GetComponents() {
			assert.Equal(t, c.GetBomRef(), ref(components[i].BOMRef), "simplified %v", simplify)
		}
		if simplify {
			assert.Equal(t, "", ref("pkg:npm/left-out@1.0.0"))
		}
	}
	bom, ref := ConvertBOMWithRefs(nil, true)
	assert.Nil(t, bom)
	assert.Equal(t, "", ref("x"))
}

// TestConvertBOMCompositionAndAffectsRefs checks that the refs of compositions
// and of vulnerability affects name the converted components, with simplified
// bom-refs or not.
func TestConvertBOMCompositionAndAffectsRefs(t *testing.T) {
	const ref = "pkg:deb/debian/zlib@1.3.1"
	refs := []cyclonedx.BOMReference{ref}
	for _, simplify := range []bool{false, true} {
		bom := ConvertBOM(&cyclonedx.BOM{
			SpecVersion:     cyclonedx.SpecVersion1_6,
			Components:      &[]cyclonedx.Component{{BOMRef: "pkg:deb/debian/bash@5.2.15", Name: "bash"}, {BOMRef: ref, Name: "zlib"}},
			Compositions:    &[]cyclonedx.Composition{{Aggregate: cyclonedx.CompositionAggregateComplete, Assemblies: &refs, Dependencies: &refs}},
			Vulnerabilities: &[]cyclonedx.Vulnerability{{ID: "TEST-0001", Affects: &[]cyclonedx.Affects{{Ref: ref}}}},
		}, simplify)

		want := bom.GetComponents()[1].GetBomRef()
		assert.Equal(t, simplify, want != ref, "simplified %v", simplify)
		assert.Equal(t, []string{want}, bom.GetCompositions()[0].GetAssemblies(), "simplified %v", simplify)
		assert.Equal(t, []string{want}, bom.GetCompositions()[0].GetDependencies(), "simplified %v", simplify)
		assert.Equal(t, want, bom.GetVulnerabilities()[0].GetAffects()[0].GetRef(), "simplified %v", simplify)
	}
}
