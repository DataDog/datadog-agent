// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package dogtelextension provides Datadog agent functionalities for OTel collector
package dogtelextension

import (
	"net/netip"

	"go.opentelemetry.io/collector/extension"
)

// team: opentelemetry-agent

// Component provides Datadog agent functionalities for OTel collector including:
// - Host aliases submission
// - Remote tagger gRPC server
// - Secrets resolution (conditional)
// - Workload detection integration
// - Container lookups for the Datadog exporter's CNM payloads
type Component interface {
	extension.Extension // Implement OTel Extension lifecycle

	// GetTaggerServerPort returns the port where tagger gRPC server is listening.
	// Returns 0 if server is not started.
	GetTaggerServerPort() int

	// ContainerForEndpoint returns the container that owns a local endpoint.
	ContainerForEndpoint(netip.AddrPort) (string, bool)

	// ContainerTags returns a container's high-cardinality tags.
	ContainerTags(containerID string) []string
}
