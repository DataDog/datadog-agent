// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy || windows

package bomconvert

import (
	"testing"

	"github.com/CycloneDX/cyclonedx-go"
	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// TestConvertBOMValidUTF8 checks that ConvertBOM replaces the invalid UTF-8
// that Trivy can read from package databases and file paths, which proto3
// refuses to marshal, and keeps valid strings as they are.
func TestConvertBOMValidUTF8(t *testing.T) {
	urls := []string{"https://example.com/\xff"}
	bom := ConvertBOM(&cyclonedx.BOM{
		Metadata: &cyclonedx.Metadata{Component: &cyclonedx.Component{Name: "host"}},
		Components: &[]cyclonedx.Component{{
			Name:       "caf\xe9",
			Version:    "1.0",
			Supplier:   &cyclonedx.OrganizationalEntity{Name: "J\xe9r\xf4me", URL: &urls},
			Properties: &[]cyclonedx.Property{{Name: "aquasecurity:trivy:FilePath", Value: "usr/lib/\xff.jar"}},
			Licenses: &cyclonedx.Licenses{
				{License: &cyclonedx.License{Name: "Licen\xe7e"}},
				{Expression: "MIT OR Licen\xe7e"},
			},
		}},
		Dependencies: &[]cyclonedx.Dependency{{Ref: "caf\xe9", Dependencies: &[]string{"zl\xefb"}}},
	}, false)

	_, err := proto.Marshal(bom)
	require.NoError(t, err)
	c := bom.Components[0]
	assert.Equal(t, "caf\uFFFD", c.Name)
	assert.Equal(t, "1.0", c.Version)
	assert.Equal(t, "J\uFFFDr\uFFFDme", c.Supplier.GetName())
	assert.Equal(t, []string{"https://example.com/\uFFFD"}, c.Supplier.GetUrl())
	assert.Equal(t, "usr/lib/\uFFFD.jar", c.Properties[0].GetValue())
	assert.Equal(t, "Licen\uFFFDe", c.Licenses[0].GetLicense().GetName())
	assert.Equal(t, "MIT OR Licen\uFFFDe", c.Licenses[1].GetExpression())
	assert.Equal(t, "caf\uFFFD", bom.Dependencies[0].GetRef())
	assert.Equal(t, "zl\uFFFDb", bom.Dependencies[0].Dependencies[0].GetRef())
	assert.Equal(t, "host", bom.Metadata.Component.Name)
	assert.Equal(t, []string{"https://example.com/\xff"}, urls, "the input BOM stays as it was")
}

// TestConvertBOMWithRefsValidUTF8 checks that the bom-ref function of
// ConvertBOMWithRefs gives the bom-ref of the converted BOM for a bom-ref
// with invalid UTF-8.
func TestConvertBOMWithRefsValidUTF8(t *testing.T) {
	for _, simplify := range []bool{false, true} {
		ref := "pkg:deb/debian/caf\xe9@1.0"
		bom, convertedRef := ConvertBOMWithRefs(&cyclonedx.BOM{
			Components: &[]cyclonedx.Component{{BOMRef: ref, Name: "caf\xe9"}},
		}, simplify)

		_, err := proto.Marshal(bom)
		require.NoError(t, err, "simplify=%v", simplify)
		got := bom.Components[0].GetBomRef()
		assert.Equal(t, got, convertedRef(ref), "simplify=%v", simplify)
		if !simplify {
			assert.Equal(t, "pkg:deb/debian/caf\uFFFD@1.0", got)
		}
	}
}

// TestCycloneDXHasNoMapFields checks the assumption of toValidUTF8 that the
// CycloneDX messages declare no map fields.
func TestCycloneDXHasNoMapFields(t *testing.T) {
	seen := map[protoreflect.FullName]bool{}
	var walk func(md protoreflect.MessageDescriptor)
	walk = func(md protoreflect.MessageDescriptor) {
		if seen[md.FullName()] {
			return
		}
		seen[md.FullName()] = true
		fields := md.Fields()
		for i := 0; i < fields.Len(); i++ {
			fd := fields.Get(i)
			assert.False(t, fd.IsMap(), "%s is a map", fd.FullName())
			if fd.Message() != nil {
				walk(fd.Message())
			}
		}
	}
	walk((&cyclonedx_v1_4.Bom{}).ProtoReflect().Descriptor())
	assert.Greater(t, len(seen), 10, "the walk reached the messages of the BOM")
}
