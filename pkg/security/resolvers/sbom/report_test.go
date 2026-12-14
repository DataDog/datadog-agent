// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package sbom

import (
	"testing"
	"time"

	cyclonedx_v1_4 "github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	sbomtypes "github.com/DataDog/datadog-agent/pkg/security/resolvers/sbom/types"
)

// metadataValue returns the value of the metadata property name of bom, or the
// empty string.
func metadataValue(bom *cyclonedx_v1_4.Bom, name string) string {
	for _, p := range bom.GetMetadata().GetProperties() {
		if p.GetName() == name {
			return p.GetValue()
		}
	}
	return ""
}

// TestToCycloneDXUsageObservedSince checks that a report holds, in its
// metadata, when the usage of its packages started being recorded.
func TestToCycloneDXUsageObservedSince(t *testing.T) {
	packages := []sbomtypes.Package{{Name: "gzip", Version: "1.12"}}

	report := NewPackagesReport(packages, "")
	report.observedSince = time.Unix(1700000000, 0)
	if got := metadataValue(report.ToCycloneDX(), UsageObservedSinceProperty); got != "1700000000" {
		t.Errorf("%s = %q, want 1700000000", UsageObservedSinceProperty, got)
	}

	if metadata := NewPackagesReport(packages, "").ToCycloneDX().GetMetadata(); metadata != nil {
		t.Errorf("metadata = %v, want none for a report with no observation start", metadata)
	}
}

func propertyValue(comp *cyclonedx_v1_4.Component, name string) (string, bool) {
	for _, p := range comp.Properties {
		if p != nil && p.Name == name && p.Value != nil {
			return *p.Value, true
		}
	}
	return "", false
}

// TestToCycloneDXRuntimeProperties checks that all three runtime properties are
// always emitted, including LastSeenRunning "0" for a package unseen since the
// usage started being recorded. The merge in the core agent overwrites only
// properties present in the forwarded report, so an omitted "0" would leave a
// stale timestamp behind when a refresh resets a package's usage.
func TestToCycloneDXRuntimeProperties(t *testing.T) {
	seen := time.Unix(1700000000, 0)

	tests := []struct {
		name         string
		pkg          sbomtypes.Package
		wantLastSeen string
		wantSuidBit  string
		wantAsRoot   string
	}{
		{
			name:         "never seen running",
			pkg:          sbomtypes.Package{Name: "gzip", Version: "1.12"},
			wantLastSeen: "0",
			wantSuidBit:  "false",
			wantAsRoot:   "false",
		},
		{
			name:         "seen running as root with setuid bit",
			pkg:          sbomtypes.Package{Name: "util-linux", Version: "2.37", LastAccess: seen, AccessedByRoot: true, SuidBit: true},
			wantLastSeen: "1700000000",
			wantSuidBit:  "true",
			wantAsRoot:   "true",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			report := NewPackagesReport([]sbomtypes.Package{tt.pkg}, "")
			bom := report.ToCycloneDX()
			if len(bom.Components) != 1 {
				t.Fatalf("got %d components, want 1", len(bom.Components))
			}
			comp := bom.Components[0]

			for _, p := range []struct {
				name string
				want string
			}{
				{LastAccessProperty, tt.wantLastSeen},
				{HasSetSuidBitProperty, tt.wantSuidBit},
				{RunningAsRootProperty, tt.wantAsRoot},
			} {
				got, ok := propertyValue(comp, p.name)
				if !ok {
					t.Errorf("%s missing, want %q", p.name, p.want)
					continue
				}
				if got != p.want {
					t.Errorf("%s = %q, want %q", p.name, got, p.want)
				}
			}
		})
	}
}

// TestToCycloneDXArch checks that the report names the architecture of an rpm
// build, which the core agent matches with the Trivy component.
func TestToCycloneDXArch(t *testing.T) {
	bom := NewPackagesReport([]sbomtypes.Package{
		{Name: "glibc", Version: "2.34", Release: "100.el9", Arch: "i686"},
		{Name: "bash", Version: "5.2.15", Release: "2"},
	}, "").ToCycloneDX()

	for i, want := range []string{"pkg:glibc@2.34-100.el9?arch=i686", "pkg:bash@5.2.15-2"} {
		if got := bom.Components[i].GetPurl(); got != want {
			t.Errorf("purl = %q, want %q", got, want)
		}
	}
}

// TestToCycloneDXValidUTF8 checks that the report replaces the invalid UTF-8
// that a package database can hold, which proto3 refuses to marshal.
func TestToCycloneDXValidUTF8(t *testing.T) {
	c := NewPackagesReport([]sbomtypes.Package{
		{Name: "caf\xe9", Version: "1.0\xff", Release: "1", Arch: "x86_64"},
	}, "").ToCycloneDX().Components[0]

	if c.GetName() != "caf\uFFFD" || c.GetVersion() != "1.0\uFFFD-1" || c.GetPurl() != "pkg:caf\uFFFD@1.0\uFFFD-1?arch=x86_64" {
		t.Errorf("component = %q %q %q", c.GetName(), c.GetVersion(), c.GetPurl())
	}
}
