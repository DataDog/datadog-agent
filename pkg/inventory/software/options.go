// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package software

const (
	// DefaultAdditionalPathMaxDepth is the default maximum directory traversal
	// depth when max_depth is omitted from a software_inventory.additional_paths entry.
	DefaultAdditionalPathMaxDepth = 4

	// MinAdditionalPathMaxDepth is the minimum allowed directory traversal depth
	// for a software_inventory.additional_paths entry.
	MinAdditionalPathMaxDepth = 1

	// MaxAdditionalPathMaxDepth is the maximum allowed directory traversal depth
	// for a software_inventory.additional_paths entry.
	MaxAdditionalPathMaxDepth = 16

	// MaxAdditionalPathEntries caps the entries reported across all additional paths
	// combined. At the cap the scan stops with a warning. Not configurable, to bound
	// payload size; also documented in core_schema.yaml, so change both together.
	MaxAdditionalPathEntries = 2000
)

// PathSpec describes a validated additional filesystem path to scan for software inventory.
type PathSpec struct {
	// Path is an absolute directory path or glob pattern.
	Path string
	// MaxDepth is the maximum directory traversal depth under Path (1..16).
	MaxDepth int
}

// Options configures optional software inventory collection behavior.
type Options struct {
	// AdditionalPaths lists validated user-configured directories to scan in
	// addition to the platform's built-in software inventory sources.
	AdditionalPaths []PathSpec
}
