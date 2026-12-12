// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package types holds sbom related types
package types

import "time"

// ScanRequest defines the scan request interface
type ScanRequest interface {
	Collector() string
	Type() string
	ID() string
}

// ScanOptions defines the scan options
type ScanOptions struct {
	Analyzers        []string
	CheckDiskUsage   bool
	MinAvailableDisk uint64
	Timeout          time.Duration
	WaitAfter        time.Duration
	Fast             bool
	OverlayFsScan    bool
	// AfterTimeout reads the OS packages alone, in place of an application
	// scan of the target that ran out of time, and marks the SBOM so.
	AfterTimeout bool
	// Products enables, in a scan with application analyzers, the analyzers
	// of products installed outside package managers, such as Splunk and
	// WebLogic. Host scans set it.
	Products bool
}

// OSOnly reports whether the scan runs the OS package analyzers alone, that is
// whether Analyzers is exactly ["os"]. Any other list, empty included, selects
// the application analyzers too.
func (o ScanOptions) OSOnly() bool {
	return len(o.Analyzers) == 1 && o.Analyzers[0] == "os"
}

const (
	ScanFilesystemType = "filesystem" // ScanFilesystemType defines the type for file-system scan
	ScanDaemonType     = "daemon"     // ScanDaemonType defines the type for daemon scan
)
