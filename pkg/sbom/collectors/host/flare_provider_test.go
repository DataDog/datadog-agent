// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package host

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/flare/helpers"
	"github.com/DataDog/datadog-agent/pkg/sbom/collectors"
	"github.com/DataDog/datadog-agent/pkg/util/pointer"
)

// setHostCollector makes c the host collector until the test ends, or removes
// it when c is nil: collector.go builds with trivy or windows alone.
func setHostCollector(t *testing.T, c collectors.Collector) {
	t.Helper()
	prev, had := collectors.Collectors[collectors.HostCollector]
	if c == nil {
		delete(collectors.Collectors, collectors.HostCollector)
	} else {
		collectors.Collectors[collectors.HostCollector] = c
	}
	t.Cleanup(func() {
		if had {
			collectors.Collectors[collectors.HostCollector] = prev
		} else {
			delete(collectors.Collectors, collectors.HostCollector)
		}
	})
}

// resetLastSent forgets what RecordSent kept, now and when the test ends.
func resetLastSent(t *testing.T) {
	t.Helper()
	reset := func() {
		lastSent.Lock()
		lastSent.sbom, lastSent.scanErr = nil, nil
		lastSent.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

// hostConfig returns a configuration that sets sbom.enabled to on and
// sbom.host.enabled to host.
func hostConfig(t *testing.T, on, host bool) config.Component {
	cfg := config.NewMock(t)
	cfg.SetInTest("sbom.enabled", on)
	cfg.SetInTest("sbom.host.enabled", host)
	return cfg
}

// provide builds a flare with the provider and returns it with its log.
func provide(t *testing.T, cfg config.Component) (*helpers.FlareBuilderMock, string) {
	t.Helper()
	fb := helpers.NewFlareBuilderMock(t, false)
	require.NoError(t, (&FlareProvider{Config: cfg}).ProvideFlare(t.Context(), fb))
	log, err := os.ReadFile(filepath.Join(fb.Root, "flare_creation.log"))
	require.NoError(t, err)
	return fb, string(log)
}

func testBOM(name string) *cyclonedx_v1_4.Bom {
	return &cyclonedx_v1_4.Bom{
		SpecVersion: "1.4",
		Components:  []*cyclonedx_v1_4.Component{{Name: name, Version: "1"}},
	}
}

// richBOM returns a BOM that sets the kinds of fields a host SBOM carries:
// optional scalars, enums, a timestamp, properties and the three license
// choices.
func richBOM() *cyclonedx_v1_4.Bom {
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

// flareJSON returns bom as a flare writes it.
func flareJSON(t *testing.T, bom *cyclonedx_v1_4.Bom) string {
	t.Helper()
	data, err := json.MarshalIndent(bom, "", "  ")
	require.NoError(t, err)
	return string(data)
}

// TestProvideFlare checks that a flare carries the host SBOM sent last in
// full, and notes the error of the last host scan when it failed.
func TestProvideFlare(t *testing.T) {
	openssl, zlib, rich := testBOM("openssl"), testBOM("zlib"), richBOM()
	type send struct {
		bom *cyclonedx_v1_4.Bom
		err error
	}
	full := func(bom *cyclonedx_v1_4.Bom) send { return send{bom: bom} }
	fail := send{err: errors.New("rpmdb unreadable")}
	heartbeat := send{}
	const (
		failed  = "host-sbom.json: the host scan sent last failed: rpmdb unreadable"
		pending = "host-sbom.json: the first host SBOM has yet to go out"
	)

	tests := []struct {
		name      string
		on, host  bool
		collector bool
		sent      []send
		want      *cyclonedx_v1_4.Bom // the host-sbom.json the flare holds, or nil
		wantLog   []string            // the lines of the flare log on host-sbom.json
	}{
		{name: "SBOMs off", host: true, collector: true},
		{name: "SBOMs off after a failed scan", host: true, collector: true, sent: []send{full(openssl), fail}},
		{name: "host SBOM off", on: true, collector: true},
		{name: "host SBOM off after a failed scan", on: true, collector: true, sent: []send{full(openssl), fail}},
		{name: "no host collector", on: true, host: true},
		{name: "no host collector after a failed scan", on: true, host: true, sent: []send{full(openssl), fail}},
		{
			name: "before the first host SBOM", on: true, host: true, collector: true,
			wantLog: []string{pending},
		},
		{
			name: "host SBOM", on: true, host: true, collector: true,
			sent: []send{full(rich)},
			want: rich,
		},
		{
			name: "failed scan after a host SBOM", on: true, host: true, collector: true,
			sent: []send{full(openssl), fail},
			want: openssl, wantLog: []string{failed},
		},
		{
			name: "failed scan before any host SBOM", on: true, host: true, collector: true,
			sent:    []send{fail},
			wantLog: []string{failed, pending},
		},
		{
			name: "heartbeat after a failed scan", on: true, host: true, collector: true,
			sent: []send{full(openssl), fail, heartbeat},
			want: openssl,
		},
		{
			name: "host SBOM after a failed scan", on: true, host: true, collector: true,
			sent: []send{full(openssl), fail, full(zlib)},
			want: zlib,
		},
		{
			name: "host SBOM that protobuf refuses", on: true, host: true, collector: true,
			sent: []send{full(openssl), full(testBOM("caf\xe9"))},
			want: openssl,
		},
		{
			name: "host SBOM that protobuf refuses after a failed scan", on: true, host: true, collector: true,
			sent: []send{full(openssl), fail, full(testBOM("caf\xe9"))},
			want: openssl,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetLastSent(t)
			if tt.collector {
				setHostCollector(t, collectors.NewMockCollector())
			} else {
				setHostCollector(t, nil)
			}
			for _, s := range tt.sent {
				RecordSent(s.bom, s.err)
			}

			fb, log := provide(t, hostConfig(t, tt.on, tt.host))
			if tt.want != nil {
				fb.AssertFileContent(flareJSON(t, tt.want), "host-sbom.json")
			} else {
				fb.AssertNoFileExists("host-sbom.json")
			}
			var lines []string
			for _, line := range strings.Split(log, "\n") {
				if strings.HasPrefix(line, "host-sbom.json: ") {
					lines = append(lines, line)
				}
			}
			assert.Equal(t, tt.wantLog, lines)
		})
	}
}

// TestRecordSentWhileFlaring lets the race detector check that flares read
// what another goroutine records.
func TestRecordSentWhileFlaring(t *testing.T) {
	resetLastSent(t)
	setHostCollector(t, collectors.NewMockCollector())
	provider := &FlareProvider{Config: hostConfig(t, true, true)}
	builders := make([]*helpers.FlareBuilderMock, 20)
	for i := range builders {
		builders[i] = helpers.NewFlareBuilderMock(t, false)
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 100 {
			if i%3 == 0 {
				RecordSent(nil, errors.New("scan failed"))
			} else {
				RecordSent(testBOM("openssl"), nil)
			}
		}
	})
	for _, fb := range builders {
		assert.NoError(t, provider.ProvideFlare(t.Context(), fb))
	}
	wg.Wait()
}
