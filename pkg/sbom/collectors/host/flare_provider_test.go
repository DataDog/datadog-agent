// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package host

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/flare/helpers"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/collectors"
	"github.com/DataDog/datadog-agent/pkg/sbom/scanner"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/util/pointer"
)

type testReport struct{ bom *cyclonedx_v1_4.Bom }

func (r testReport) ToCycloneDX() *cyclonedx_v1_4.Bom { return r.bom }
func (r testReport) ID() string                       { return "id" }

// testBOM returns a BOM that sets the kinds of fields a host SBOM carries:
// optional scalars, enums, a timestamp, properties and the three license
// choices.
func testBOM() *cyclonedx_v1_4.Bom {
	scope := cyclonedx_v1_4.Scope_SCOPE_REQUIRED
	return &cyclonedx_v1_4.Bom{
		SpecVersion:  "1.4",
		Version:      pointer.Ptr(int32(1)),
		SerialNumber: pointer.Ptr("urn:uuid:3e671687-395b-41f5-a30f-a58921a69b79"),
		Metadata: &cyclonedx_v1_4.Metadata{
			Timestamp: timestamppb.New(time.Date(2026, 12, 11, 8, 0, 0, 123, time.UTC)),
			Component: &cyclonedx_v1_4.Component{Type: cyclonedx_v1_4.Classification_CLASSIFICATION_OPERATING_SYSTEM, Name: "ubuntu", Version: "24.04"},
			Properties: []*cyclonedx_v1_4.Property{
				{Name: "datadog:scan:OSFallback", Value: pointer.Ptr("true")},
				{Name: "empty"},
			},
		},
		Components: []*cyclonedx_v1_4.Component{{
			Type:    cyclonedx_v1_4.Classification_CLASSIFICATION_LIBRARY,
			BomRef:  pointer.Ptr("1"),
			Name:    "openssl",
			Version: "3.0.2",
			Purl:    pointer.Ptr("pkg:deb/ubuntu/openssl@3.0.2"),
			Scope:   &scope,
			Hashes:  []*cyclonedx_v1_4.Hash{{Alg: cyclonedx_v1_4.HashAlg_HASH_ALG_SHA_256, Value: "ab12"}},
			Licenses: []*cyclonedx_v1_4.LicenseChoice{
				{Choice: &cyclonedx_v1_4.LicenseChoice_License{License: &cyclonedx_v1_4.License{License: &cyclonedx_v1_4.License_Id{Id: "Apache-2.0"}}}},
				{Choice: &cyclonedx_v1_4.LicenseChoice_License{License: &cyclonedx_v1_4.License{License: &cyclonedx_v1_4.License_Name{Name: "OpenSSL"}}}},
				{Choice: &cyclonedx_v1_4.LicenseChoice_Expression{Expression: "MIT OR BSD-3-Clause"}},
			},
			Properties: []*cyclonedx_v1_4.Property{{Name: "aquasecurity:trivy:PkgType", Value: pointer.Ptr("ubuntu")}},
		}},
	}
}

// TestProvideFlareLastScan checks that a flare carries the outcome of the last
// scan of the scanner's queue: its host SBOM as the scan produced it, or its
// error.
func TestProvideFlareLastScan(t *testing.T) {
	t.Cleanup(func() { lastScan.sbom, lastScan.err = nil, nil })
	cfg := config.NewMock(t)
	cfg.SetInTest("sbom.host.enabled", true)
	provider := &FlareProvider{Config: cfg}

	require.NoError(t, recordScan(sbom.ScanResult{Error: errors.New("rpmdb unreadable")}))
	fb := helpers.NewFlareBuilderMock(t, false)
	require.ErrorContains(t, provider.ProvideFlare(t.Context(), fb), "the last host scan failed: rpmdb unreadable")
	fb.AssertNoFileExists("host-sbom.json")

	bom := testBOM()
	require.NoError(t, recordScan(sbom.ScanResult{Report: testReport{bom}}))
	fb = helpers.NewFlareBuilderMock(t, false)
	require.NoError(t, provider.ProvideFlare(t.Context(), fb))
	want, err := json.MarshalIndent(bom, "", "  ")
	require.NoError(t, err)
	fb.AssertFileContent(string(want), "host-sbom.json")

	// protobuf rejects a Latin-1 string, and the flare reports the failure in
	// place of the SBOM of the scan before.
	invalid := &cyclonedx_v1_4.Bom{
		SpecVersion: "1.4",
		Components:  []*cyclonedx_v1_4.Component{{Name: "caf\xe9", Version: "1"}},
	}
	require.Error(t, recordScan(sbom.ScanResult{Report: testReport{invalid}}))
	fb = helpers.NewFlareBuilderMock(t, false)
	require.ErrorContains(t, provider.ProvideFlare(t.Context(), fb), "unable to keep the SBOM of the last host scan")
	fb.AssertNoFileExists("host-sbom.json")

	// The next scan clears the error.
	require.NoError(t, recordScan(sbom.ScanResult{Report: testReport{bom}}))
	fb = helpers.NewFlareBuilderMock(t, false)
	require.NoError(t, provider.ProvideFlare(t.Context(), fb))
	fb.AssertFileContent(string(want), "host-sbom.json")
}

// TestProvideFlareWithoutHostCollector checks that a flare skips the host SBOM
// where the scanner has no host collector, as on macOS.
func TestProvideFlareWithoutHostCollector(t *testing.T) {
	t.Cleanup(func() { scanner.SetGlobalScanner(nil) })
	cfg := config.NewMock(t)
	cfg.SetInTest("sbom.host.enabled", true)
	scanner.SetGlobalScanner(scanner.NewScanner(cfg, map[string]collectors.Collector{}, option.None[workloadmeta.Component]()))

	fb := helpers.NewFlareBuilderMock(t, false)
	require.NoError(t, (&FlareProvider{Config: cfg}).ProvideFlare(t.Context(), fb))
	fb.AssertNoFileExists("host-sbom.json")
}

// TestProvideFlareScans checks that a flare scans the host itself before the
// first scan of the scanner's queue ends, where the build has a host collector.
func TestProvideFlareScans(t *testing.T) {
	t.Cleanup(func() { scanner.SetGlobalScanner(nil) })
	cfg := config.NewMock(t)
	cfg.SetInTest("sbom.host.enabled", true)
	bom := &cyclonedx_v1_4.Bom{SpecVersion: "1.4", SerialNumber: pointer.Ptr("urn:uuid:host")}
	collector := collectors.NewMockCollector()
	collector.On("Scan", mock.Anything, mock.Anything).Return(sbom.ScanResult{Report: testReport{bom}})
	scanner.SetGlobalScanner(scanner.NewScanner(cfg, map[string]collectors.Collector{collectors.HostCollector: collector}, option.None[workloadmeta.Component]()))

	fb := helpers.NewFlareBuilderMock(t, false)
	require.NoError(t, (&FlareProvider{Config: cfg}).ProvideFlare(t.Context(), fb))
	want, err := json.MarshalIndent(bom, "", "  ")
	require.NoError(t, err)
	fb.AssertFileContent(string(want), "host-sbom.json")
}
