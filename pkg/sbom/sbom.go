// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package sbom holds sbom related files
package sbom

import (
	"errors"
	"runtime"
	"strings"
	"time"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"github.com/DataDog/datadog-agent/comp/core/config"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/sbom/types"
	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	ScanFilesystemType = "filesystem"  // ScanFilesystemType defines the type for file-system scan
	ScanDaemonType     = "daemon"      // ScanDaemonType defines the type for daemon scan
	ScanMethodTagName  = "scan_method" // ScanMethodTagName defines the tag name for scan method
)

// Names of the CycloneDX component properties added by the runtime enrichment
// of a SBOM, describing how the package was seen being used at runtime. They
// are declared here so that the sbom check, which stamps them from the usage
// reports of system-probe, the remote SBOM collector, which merges the package
// reports of an older system-probe, and the consumers agree on them.
const (
	LastAccessProperty    = "LastSeenRunning" // LastAccessProperty holds the last time the package was seen running, as a unix timestamp
	HasSetSuidBitProperty = "HasSetSuidBit"   // HasSetSuidBitProperty reports whether one of the package files has the setuid bit set
	RunningAsRootProperty = "RunningAsRoot"   // RunningAsRootProperty reports whether the package was seen running as root
)

// UsageObservedSinceProperty names the CycloneDX metadata property of a runtime
// usage report, and of the SBOMs it enriches, holding when the usage started
// being recorded, as a unix timestamp. A package seen running since then
// carries the time it was last seen.
const UsageObservedSinceProperty = "datadog:usage:ObservedSince"

// IsEnriched reports whether bom went through runtime enrichment, i.e. whether
// it holds the start of usage observation or any of its components carries the
// runtime properties above. An enriched BOM carries them on its very first
// component, so the scan only runs to completion for a BOM that was never
// enriched.
func IsEnriched(bom *cyclonedx_v1_4.Bom) bool {
	if bom == nil {
		return false
	}

	for _, property := range bom.GetMetadata().GetProperties() {
		if property.GetName() == UsageObservedSinceProperty {
			return true
		}
	}

	for _, component := range bom.Components {
		if component == nil {
			continue
		}

		for _, property := range component.Properties {
			if property != nil && property.Name == LastAccessProperty {
				return true
			}
		}
	}

	return false
}

// UsageEnrichmentEnabled reports whether the runtime usage of packages reaches
// the SBOMs. system-probe reports it on sbom.enrichment.usage.enabled, and on
// Linux alone.
func UsageEnrichmentEnabled(agentConfig model.Reader) bool {
	return runtime.GOOS == "linux" && agentConfig.GetBool("sbom.enrichment.usage.enabled")
}

// HostKind is the kind of the runtime usage report that system-probe forwards
// for the host. The report of a container carries the workloadmeta container
// kind.
const HostKind = "host"

// hostUsage holds the latest runtime usage report of the host, on its way from
// the remote SBOM collector, which receives it, to the sbom check, which merges
// it into the host SBOM.
var hostUsage = make(chan *cyclonedx_v1_4.Bom, 1)

// SetHostUsage hands bom, a runtime usage report of the host, to the sbom
// check. It replaces a report the check has yet to take, since every report
// covers all the host packages.
func SetHostUsage(bom *cyclonedx_v1_4.Bom) {
	for {
		select {
		case hostUsage <- bom:
			return
		case <-hostUsage:
		}
	}
}

// HostUsage returns the channel delivering the runtime usage reports of the
// host to the sbom check.
func HostUsage() <-chan *cyclonedx_v1_4.Bom {
	return hostUsage
}

// ErrScanNotSupported reports that a scan can never succeed for the given
// target and must not be retried. Exporting an image on a remote snapshotter
// such as nydus to a tarball is such a case. Its layers live in the snapshotter
// rather than the content store, so the export cannot read them however often
// the scan is retried. A scan root the Agent cannot read is another. The
// scanner also wraps it for a target that its guard skips, whose scans resume
// when the limit ends.
var ErrScanNotSupported = errors.New("sbom scan not supported")

// Report defines the report interface
type Report interface {
	ToCycloneDX() *cyclonedx_v1_4.Bom
	ID() string
}

// OSFallbackTimeout is the time a scan with application analyzers holds in
// reserve past its Timeout. When the application scan runs out of time, the
// reserve goes to a scan of the OS packages alone, so the target still gets
// its OS packages. A scan with this much time left or less gives half of it
// to each.
const OSFallbackTimeout = 2 * time.Minute

// OSFallbackProperty names the CycloneDX metadata property, set to "true", of
// an SBOM that lists the OS packages alone because its scan with application
// analyzers failed or ran out of time, or gave an SBOM over the size limit, or
// the Agent ended during it. It tells readers of the SBOM outside the Agent that
// the SBOM is partial: application packages missing from it may still be
// installed.
const OSFallbackProperty = "datadog:scan:OSFallback"

// IsOSFallback reports whether report lists the OS packages alone because its
// scan with application analyzers failed or ran out of time, or the Agent ended
// during it, which a report tells with an OSFallback method.
func IsOSFallback(report Report) bool {
	r, ok := report.(interface{ OSFallback() bool })
	return ok && r.OSFallback()
}

// IsOSFallbackAfterTimeout reports whether report lists the OS packages alone
// because its scan with application analyzers ran out of time, or the Agent
// ended during it, which a report tells with an OSFallbackAfterTimeout method.
func IsOSFallbackAfterTimeout(report Report) bool {
	r, ok := report.(interface{ OSFallbackAfterTimeout() bool })
	return ok && r.OSFallbackAfterTimeout()
}

// IsOSFallbackForSize reports whether report lists the OS packages alone
// because its scan with application analyzers gave an SBOM over the size limit,
// as a later scan would, which a report tells with an OSFallbackForSize method.
func IsOSFallbackForSize(report Report) bool {
	r, ok := report.(interface{ OSFallbackForSize() bool })
	return ok && r.OSFallbackForSize()
}

// UsageIndexOf returns the usage index of the SBOM of report, which a report
// gives with a UsageIndex method, nil for a report without one.
func UsageIndexOf(report Report) *usage.Index {
	r, ok := report.(interface{ UsageIndex() *usage.Index })
	if !ok {
		return nil
	}
	return r.UsageIndex()
}

// ScanOptionsFromConfigForContainers loads the scanning options from the configuration
func ScanOptionsFromConfigForContainers(cfg config.Component) ScanOptions {
	return ScanOptions{
		CheckDiskUsage:   cfg.GetBool("sbom.container_image.check_disk_usage"),
		MinAvailableDisk: uint64(cfg.GetSizeInBytes("sbom.container_image.min_available_disk")),
		Timeout:          time.Duration(cfg.GetInt("sbom.container_image.scan_timeout")) * time.Second,
		WaitAfter:        time.Duration(cfg.GetInt("sbom.container_image.scan_interval")) * time.Second,
		Analyzers:        cfg.GetStringSlice("sbom.container_image.analyzers"),
		OverlayFsScan:    cfg.GetBool("sbom.container_image.overlayfs_direct_scan"),
	}
}

// ScanOptionsFromConfigForHosts loads the scanning options from the configuration
func ScanOptionsFromConfigForHosts(cfg config.Component) ScanOptions {
	return ScanOptions{
		Timeout:   time.Duration(cfg.GetInt("sbom.host.scan_timeout")) * time.Second,
		Analyzers: cfg.GetStringSlice("sbom.host.analyzers"),
	}
}

// ScanRequest defines the scan request interface
type ScanRequest = types.ScanRequest

// ScanOptions defines the scan options
type ScanOptions = types.ScanOptions

// ScanResult defines the scan result
type ScanResult struct {
	Error            error
	Report           Report
	CreatedAt        time.Time
	Duration         time.Duration
	GenerationMethod string
	ImgMeta          *workloadmeta.ContainerImageMetadata
	RequestID        string
}

// ConvertScanResultToSBOM converts an SBOM scan result to a workloadmeta SBOM.
func (result *ScanResult) ConvertScanResultToSBOM() *workloadmeta.SBOM {
	status := workloadmeta.Success
	reportedError := ""
	var report *cyclonedx_v1_4.Bom
	var index *usage.Index

	if result.Error != nil {
		// Unsupported images (e.g. nydus) are expected; the scanner already
		// reports them when dropping the request.
		if !errors.Is(result.Error, ErrScanNotSupported) {
			log.Errorf("SBOM generation failed for image: %v", result.Error)
		}
		status = workloadmeta.Failed
		reportedError = strings.ToValidUTF8(result.Error.Error(), "\uFFFD")
	} else {
		report = result.Report.ToCycloneDX()
		index = UsageIndexOf(result.Report)
	}

	sbom := &workloadmeta.SBOM{
		CycloneDXBOM:       report,
		GenerationTime:     result.CreatedAt,
		GenerationDuration: result.Duration,
		GenerationMethod:   result.GenerationMethod,
		Status:             status,
		Error:              reportedError,
		OSFallback:         result.Error == nil && IsOSFallback(result.Report),
		UsageIndex:         index,
	}

	return sbom
}
