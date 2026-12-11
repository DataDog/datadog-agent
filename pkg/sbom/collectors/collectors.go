// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package collectors holds collectors related files
package collectors

import (
	"context"

	"github.com/DataDog/datadog-agent/comp/core/config"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

// ScanType defines the scan type of the collector
type ScanType string

const (
	// ContainerImageScanType defines the container image scan type
	ContainerImageScanType ScanType = "container-image"
	// HostScanType defines the host scan type
	HostScanType ScanType = "host"
	// ProcfsScanType defines the scan type of containers scanned through procfs
	ProcfsScanType ScanType = "procfs"
	// ContainerdCollector is the name of the containerd collector
	ContainerdCollector = "containerd"
	// CrioCollector is the name of the containerd collector
	CrioCollector = "crio"
	// DockerCollector is the name of the docker collector
	DockerCollector = "docker"
	// HostCollector is the name of the host collector
	HostCollector = "host"
	// ProcfsCollector is the name of the procfs collector
	ProcfsCollector = "procfs"
)

// Collector interface
type Collector interface {
	// Type returns the scan type of the collector
	Type() ScanType
	// Init initializes the collector
	Init(config.Component, option.Option[workloadmeta.Component]) error
	// Scan performs a scan
	Scan(context.Context, sbom.ScanRequest) sbom.ScanResult
	// Channel returns the channel to send scan results
	Channel() chan sbom.ScanResult
	// Options returns the collector options
	Options() sbom.ScanOptions
	// Shutdown shuts down the collector
	Shutdown()
}

// A ResultRecorder is a Collector that keeps the results of the scans that the
// scanner's queue runs for it, such as the last host SBOM for flares.
type ResultRecorder interface {
	RecordResult(sbom.ScanResult)
}

// Collectors values
var Collectors map[string]Collector

// RegisterCollector registers given collector
func RegisterCollector(name string, collector Collector) {
	Collectors[name] = collector
}

func init() {
	Collectors = make(map[string]Collector)
}

// GetDockerScanner returns the docker scanner
func GetDockerScanner() Collector {
	return Collectors[DockerCollector]
}

// GetContainerdScanner returns the containerd scanner
func GetContainerdScanner() Collector {
	return Collectors[ContainerdCollector]
}

// GetCrioScanner returns the crio scanner
func GetCrioScanner() Collector {
	return Collectors[CrioCollector]
}

// GetHostScanner returns the host scanner
func GetHostScanner() Collector {
	return Collectors[HostCollector]
}

// GetProcfsScanner returns the fargate scanner
func GetProcfsScanner() Collector {
	return Collectors[ProcfsCollector]
}

// An OSOnlyScanner is a Collector whose later scans can read the OS packages
// of its target alone, as the scanner asks after an application scan of the
// target ran out of time.
type OSOnlyScanner interface {
	ScanOSOnly()
}
