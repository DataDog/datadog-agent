// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Imported from https://github.com/aquasecurity/trivy/blob/main/pkg/fanal/image/daemon/image.go

//go:build trivy

package trivy

import (
	"context"
	"fmt"
	"time"

	cdx "github.com/CycloneDX/cyclonedx-go"
	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/bomconvert"
	"github.com/DataDog/datadog-agent/pkg/sbom/telemetry"
	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
	"github.com/aquasecurity/trivy/pkg/sbom/cyclonedx"
	sbomio "github.com/aquasecurity/trivy/pkg/sbom/io"
	"github.com/aquasecurity/trivy/pkg/types"
	"google.golang.org/protobuf/proto"
)

const imageCreatedPropertyKey = "datadog:image:Created"

// Report describes a trivy report along with its marshaler
type Report struct {
	id         string
	bom        *cyclonedx_v1_4.Bom
	fallback   fallback
	usageIndex *usage.Index
	tracked    int // components that can get runtime usage
}

// A fallback tells why a report lists the OS packages alone, if it does.
type fallback int

const (
	noFallback      fallback = iota
	errorFallback            // the application scan failed
	timeoutFallback          // the application scan ran out of time, or the Agent ended during it
	sizeFallback             // the SBOM of the application scan passed the size limit
)

const (
	// maxSBOMSize bounds the size of a report. The intake drops a payload of
	// more than 10 MiB, of which 64 KiB are left to the tags of the target and
	// to RunningReplaced.
	maxSBOMSize = 10<<20 - 64<<10

	// usageSize is the most bytes that LastSeenRunning, HasSetSuidBit and
	// RunningAsRoot add to a component.
	usageSize = 83
)

type reportOptions struct {
	dependencies    bool
	simplifyBomRefs bool
	fallback        fallback

	// usageIndex builds the usage index of the SBOM, from a scan that started
	// at scanStart, of a root that links usr/sbin to bin when mergedSbin is
	// set.
	usageIndex bool
	scanStart  time.Time
	mergedSbin bool
}

func newReport(id string, report *types.Report, marshaler cyclonedx.Marshaler, opts reportOptions) (*Report, error) {
	// The two steps of marshaler.MarshalReport, apart, so that the index
	// reads the bom-ref of each package between them.
	coreBOM, err := sbomio.NewEncoder(sbomio.WithBOMRef()).Encode(*report)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal report: %w", err)
	}
	var refs map[string][]string
	if opts.usageIndex {
		refs = componentRefs(coreBOM)
	}
	bom, err := marshaler.Marshal(context.TODO(), coreBOM)
	if err != nil {
		return nil, err
	}

	if !opts.dependencies {
		bom.Dependencies = nil
	}

	appendSBOMImageCreated(bom, report.Metadata.ImageConfig.Created.Time)
	if opts.fallback != noFallback {
		appendSBOMOSFallback(bom)
	}

	bom14, convertedRef := bomconvert.ConvertBOMWithRefs(bom, opts.simplifyBomRefs)

	var index *usage.Index
	var tracked int
	if opts.usageIndex {
		index, tracked = buildUsageIndex(report, refs, convertedRef, bom14.GetSerialNumber(), opts.scanStart, time.Now(), opts.mergedSbin)
		telemetry.SBOMUsageIndexSize.Observe(float64(index.Size()))
	}

	return &Report{
		id:         id,
		bom:        bom14,
		fallback:   opts.fallback,
		usageIndex: index,
		tracked:    tracked,
	}, nil
}

// appendSBOMImageCreated records the image build time on the SBOM root
// component.
func appendSBOMImageCreated(bom *cdx.BOM, created time.Time) {
	if created.IsZero() || bom.Metadata == nil || bom.Metadata.Component == nil {
		return
	}
	c := bom.Metadata.Component
	if c.Properties == nil {
		c.Properties = &[]cdx.Property{}
	}
	*c.Properties = append(*c.Properties, cdx.Property{
		Name:  imageCreatedPropertyKey,
		Value: created.UTC().Format(time.RFC3339Nano),
	})
}

// appendSBOMOSFallback marks the SBOM as listing the OS packages alone.
func appendSBOMOSFallback(bom *cdx.BOM) {
	if bom.Metadata == nil {
		bom.Metadata = &cdx.Metadata{}
	}
	if bom.Metadata.Properties == nil {
		bom.Metadata.Properties = &[]cdx.Property{}
	}
	*bom.Metadata.Properties = append(*bom.Metadata.Properties, cdx.Property{
		Name:  sbom.OSFallbackProperty,
		Value: "true",
	})
}

// size returns the size of the SBOM of r in its protobuf form, once each
// component that can get runtime usage holds it.
func (r *Report) size() int {
	return proto.Size(r.bom) + usageSize*r.tracked
}

// ToCycloneDX returns the report as a CycloneDX SBOM
func (r *Report) ToCycloneDX() *cyclonedx_v1_4.Bom {
	return r.bom
}

// ID returns the report identifier
func (r *Report) ID() string {
	return r.id
}

// OSFallback reports whether the report lists the OS packages alone because
// the scan with application analyzers failed or ran out of time, or the Agent
// ended during it.
func (r *Report) OSFallback() bool {
	return r != nil && (r.fallback == errorFallback || r.fallback == timeoutFallback)
}

// OSFallbackAfterTimeout reports whether the report lists the OS packages
// alone because the application scan ran out of time, or the Agent ended during
// it.
func (r *Report) OSFallbackAfterTimeout() bool {
	return r != nil && r.fallback == timeoutFallback
}

// OSFallbackForSize reports whether the report lists the OS packages alone
// because the SBOM of the application scan passed the size limit.
func (r *Report) OSFallbackForSize() bool {
	return r != nil && r.fallback == sizeFallback
}

// UsageIndex returns the usage index of the SBOM of the report, nil when the
// collector builds none.
func (r *Report) UsageIndex() *usage.Index {
	if r == nil {
		return nil
	}
	return r.usageIndex
}
