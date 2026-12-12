// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package host

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/flare/helpers"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/collectors"
	"github.com/DataDog/datadog-agent/pkg/sbom/scanner"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

type testReport struct{ bom *cyclonedx_v1_4.Bom }

func (r testReport) ToCycloneDX() *cyclonedx_v1_4.Bom { return r.bom }
func (r testReport) ID() string                       { return "id" }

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

	bom := &cyclonedx_v1_4.Bom{
		SpecVersion: "1.4",
		Components:  []*cyclonedx_v1_4.Component{{Name: "openssl", Version: "3.0.2"}},
	}
	require.NoError(t, recordScan(sbom.ScanResult{Report: testReport{bom}}))
	fb = helpers.NewFlareBuilderMock(t, false)
	require.NoError(t, provider.ProvideFlare(t.Context(), fb))
	want, err := json.MarshalIndent(bom, "", "  ")
	require.NoError(t, err)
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
