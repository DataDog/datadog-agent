// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sbom

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

func component(name string, properties ...*cyclonedx_v1_4.Property) *cyclonedx_v1_4.Component {
	return &cyclonedx_v1_4.Component{Name: name, Properties: properties}
}

func property(name, value string) *cyclonedx_v1_4.Property {
	return &cyclonedx_v1_4.Property{Name: name, Value: &value}
}

func TestIsEnriched(t *testing.T) {
	tests := []struct {
		name string
		bom  *cyclonedx_v1_4.Bom
		want bool
	}{
		{
			name: "nil bom",
			bom:  nil,
			want: false,
		},
		{
			name: "no component",
			bom:  &cyclonedx_v1_4.Bom{},
			want: false,
		},
		{
			name: "straight out of a scan",
			bom: &cyclonedx_v1_4.Bom{Components: []*cyclonedx_v1_4.Component{
				component("openssl", property("PkgType", "debian")),
				component("bash"),
			}},
			want: false,
		},
		{
			name: "enriched",
			bom: &cyclonedx_v1_4.Bom{Components: []*cyclonedx_v1_4.Component{
				component("openssl", property(LastAccessProperty, "1700000000")),
				component("bash", property(LastAccessProperty, "0")),
			}},
			want: true,
		},
		{
			name: "observation start alone",
			bom: &cyclonedx_v1_4.Bom{
				Metadata: &cyclonedx_v1_4.Metadata{Properties: []*cyclonedx_v1_4.Property{
					property(UsageObservedSinceProperty, "1700000000"),
				}},
				Components: []*cyclonedx_v1_4.Component{component("bash")},
			},
			want: true,
		},
		{
			name: "enriched, nil component first",
			bom: &cyclonedx_v1_4.Bom{Components: []*cyclonedx_v1_4.Component{
				nil,
				component("bash", property(HasSetSuidBitProperty, "false"), property(LastAccessProperty, "0")),
			}},
			want: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, IsEnriched(test.bom))
		})
	}
}

// TestSetHostUsageKeepsLatest checks that a host report the sbom check has yet
// to take gives way to the next one, so the check reads the latest report and
// the remote SBOM collector goes on at once.
func TestSetHostUsageKeepsLatest(t *testing.T) {
	older := &cyclonedx_v1_4.Bom{Components: []*cyclonedx_v1_4.Component{component("bash")}}
	newer := &cyclonedx_v1_4.Bom{Components: []*cyclonedx_v1_4.Component{component("openssl")}}

	SetHostUsage(older)
	SetHostUsage(newer)

	select {
	case got := <-HostUsage():
		assert.Same(t, newer, got)
	default:
		t.Fatal("no host report to take")
	}

	select {
	case got := <-HostUsage():
		t.Errorf("host report %v left behind", got)
	default:
	}
}

func TestUsageEnrichmentEnabled(t *testing.T) {
	for _, usage := range []bool{false, true} {
		agentConfig := configmock.New(t)
		agentConfig.SetInTest("sbom.enrichment.usage.enabled", usage)

		// system-probe reports usage on Linux alone.
		want := usage && runtime.GOOS == "linux"
		assert.Equal(t, want, UsageEnrichmentEnabled(agentConfig), "sbom.enrichment.usage.enabled: %t", usage)
	}
}

func TestScanOptionsFromConfigForContainersOverlayFS(t *testing.T) {
	assert.True(t, ScanOptionsFromConfigForContainers(configmock.New(t)).OverlayFsScan, "default")

	cfg := configmock.New(t)
	cfg.SetInTest("sbom.container_image.overlayfs_direct_scan", false)
	assert.False(t, ScanOptionsFromConfigForContainers(cfg).OverlayFsScan, "overlayfs_direct_scan: false")
}

func TestConvertScanResultToSBOMErrorLogging(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantErrLog bool
	}{
		{name: "unsupported", err: ErrScanNotSupported},
		{
			// Mirrors the layer count mismatch chain in pkg/util/trivy.
			name: "unsupported wrapped twice",
			err:  fmt.Errorf("unable to pair layer paths: %w", fmt.Errorf("%w: layer count mismatch", ErrScanNotSupported)),
		},
		{name: "other failure", err: errors.New("unable to get mounts"), wantErrLog: true},
		{
			// Only the sentinel itself silences the log, not its text.
			name:       "unsupported text without wrapping",
			err:        fmt.Errorf("scan failed: %v", ErrScanNotSupported),
			wantErrLog: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger, err := log.LoggerFromWriterWithMinLevelAndLvlMsgFormat(&logs, log.DebugLvl)
			require.NoError(t, err)
			log.SetupLogger(logger, "debug")
			t.Cleanup(func() { log.SetupLogger(log.Default(), "off") })

			result := &ScanResult{Error: tt.err}
			sbom := result.ConvertScanResultToSBOM()
			log.Flush()

			assert.Equal(t, workloadmeta.Failed, sbom.Status)
			assert.Equal(t, tt.err.Error(), sbom.Error)
			assert.Equal(t, tt.wantErrLog, bytes.Contains(logs.Bytes(), []byte("[ERROR]")), "logs: %s", logs.String())
		})
	}
}

func TestScanOptionsOSOnly(t *testing.T) {
	tests := []struct {
		name      string
		analyzers []string
		want      bool
	}{
		{name: "nil", want: false},
		{name: "empty", analyzers: []string{}, want: false},
		{name: "os", analyzers: []string{"os"}, want: true},
		{name: "os twice", analyzers: []string{"os", "os"}, want: false},
		{name: "languages", analyzers: []string{"languages"}, want: false},
		{name: "os and languages", analyzers: []string{"os", "languages"}, want: false},
		{name: "upper case", analyzers: []string{"OS"}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ScanOptions{Analyzers: tt.analyzers}.OSOnly())
		})
	}
}

// testReport is a Report with an empty BOM.
type testReport struct{}

func (testReport) ToCycloneDX() *cyclonedx_v1_4.Bom { return &cyclonedx_v1_4.Bom{} }

func (testReport) ID() string { return "report" }

// fallbackReport is a Report that tells whether it lists the OS packages
// alone.
type fallbackReport struct {
	testReport
	osFallback bool
	timeout    bool
	size       bool
}

func (r fallbackReport) OSFallback() bool { return r.osFallback }

func (r fallbackReport) OSFallbackAfterTimeout() bool { return r.timeout }

func (r fallbackReport) OSFallbackForSize() bool { return r.size }

func TestIsOSFallback(t *testing.T) {
	tests := []struct {
		name   string
		report Report
		want   bool
	}{
		{name: "nil report"},
		{name: "report without the method", report: testReport{}},
		{name: "full report", report: fallbackReport{}},
		{name: "OS packages alone", report: fallbackReport{osFallback: true}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsOSFallback(tt.report))
		})
	}
}

func TestIsOSFallbackAfterTimeout(t *testing.T) {
	tests := []struct {
		name   string
		report Report
		want   bool
	}{
		{name: "nil report"},
		{name: "report without the method", report: testReport{}},
		{name: "fallback after an error", report: fallbackReport{osFallback: true}},
		{name: "fallback after a timeout", report: fallbackReport{osFallback: true, timeout: true}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsOSFallbackAfterTimeout(tt.report))
		})
	}
}

func TestIsOSFallbackForSize(t *testing.T) {
	tests := []struct {
		name   string
		report Report
		want   bool
	}{
		{name: "nil report"},
		{name: "report without the method", report: testReport{}},
		{name: "fallback after a timeout", report: fallbackReport{osFallback: true, timeout: true}},
		{name: "fallback for the size", report: fallbackReport{size: true}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsOSFallbackForSize(tt.report))
		})
	}
}

// TestConvertScanResultToSBOMErrorUTF8 checks that the error of a failed scan,
// which can quote a path holding any bytes, reaches workloadmeta as valid
// UTF-8, as proto3 requires.
func TestConvertScanResultToSBOMErrorUTF8(t *testing.T) {
	result := &ScanResult{Error: errors.New("unknown error with usr/lib/caf\xe9: permission denied")}
	assert.Equal(t, "unknown error with usr/lib/caf\uFFFD: permission denied", result.ConvertScanResultToSBOM().Error)
}

func TestConvertScanResultToSBOMOSFallback(t *testing.T) {
	tests := []struct {
		name   string
		result ScanResult
		want   bool
	}{
		{name: "OS packages alone", result: ScanResult{Report: fallbackReport{osFallback: true}}, want: true},
		{name: "full report", result: ScanResult{Report: fallbackReport{}}},
		{name: "report without the method", result: ScanResult{Report: testReport{}}},
		{name: "failure", result: ScanResult{Error: errors.New("scan failed"), Report: fallbackReport{osFallback: true}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.result.ConvertScanResultToSBOM().OSFallback)
		})
	}
}

// indexedReport is a Report with a usage index.
type indexedReport struct {
	testReport
	index *usage.Index
}

func (r indexedReport) UsageIndex() *usage.Index { return r.index }

func TestConvertScanResultToSBOMUsageIndex(t *testing.T) {
	index := new(usage.Builder).Build("urn:uuid:1", time.Time{}, time.Time{})
	tests := []struct {
		name   string
		result ScanResult
		want   *usage.Index
	}{
		{name: "indexed", result: ScanResult{Report: indexedReport{index: index}}, want: index},
		{name: "report without the method", result: ScanResult{Report: testReport{}}},
		{name: "failure", result: ScanResult{Error: errors.New("scan failed"), Report: indexedReport{index: index}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Same(t, tt.want, tt.result.ConvertScanResultToSBOM().UsageIndex)
		})
	}
}
