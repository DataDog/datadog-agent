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
		}},
	}, false)

	_, err := proto.Marshal(bom)
	require.NoError(t, err)
	c := bom.Components[0]
	assert.Equal(t, "caf\uFFFD", c.Name)
	assert.Equal(t, "1.0", c.Version)
	assert.Equal(t, "J\uFFFDr\uFFFDme", c.Supplier.GetName())
	assert.Equal(t, []string{"https://example.com/\uFFFD"}, c.Supplier.GetUrl())
	assert.Equal(t, "usr/lib/\uFFFD.jar", c.Properties[0].GetValue())
	assert.Equal(t, "host", bom.Metadata.Component.Name)
	assert.Equal(t, []string{"https://example.com/\xff"}, urls, "the input BOM stays as it was")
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
