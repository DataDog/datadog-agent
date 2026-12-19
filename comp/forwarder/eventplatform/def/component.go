// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package eventplatform contains the logic for forwarding events to the event platform
package eventplatform

// team: agent-log-pipelines

import (
	"errors"

	"github.com/DataDog/datadog-agent/pkg/logs/message"
)

// ErrPipelineFull is returned (wrapped) by SendEventPlatformEvent when the pipeline input channel is full.
// Callers that can retry later should do so instead of treating the event as lost.
var ErrPipelineFull = errors.New("event platform forwarder pipeline channel is full")

const (
	// EventTypeNetworkDevicesMetadata is the event type for network devices metadata
	EventTypeNetworkDevicesMetadata = "network-devices-metadata"

	// EventTypeSnmpTraps is the event type for snmp traps
	EventTypeSnmpTraps = "network-devices-snmp-traps"

	// EventTypeNetworkDevicesNetFlow is the event type for network devices NetFlow data
	EventTypeNetworkDevicesNetFlow = "network-devices-netflow"

	// EventTypeNetworkPath is the event type for network devices Network Path data
	EventTypeNetworkPath = "network-path"

	// EventTypeSynthetics is the event type for Synthetics test results
	EventTypeSynthetics = "synthetics"

	// EventTypeNetworkConfigManagement is the event type for network device configuration management
	EventTypeNetworkConfigManagement = "ndmconfig"

	// EventTypeContainerLifecycle represents a container lifecycle event
	EventTypeContainerLifecycle = "container-lifecycle"
	// EventTypeContainerImages represents a container images event
	EventTypeContainerImages = "container-images"
	// EventTypeContainerSBOM represents a container SBOM event
	EventTypeContainerSBOM = "container-sbom"
	// EventTypeGenResources represents a generic resources event
	EventTypeGenResources = "genresources"
	// EventTypeSoftwareInventory represents a software inventory event
	EventTypeSoftwareInventory = "software-inventory"
	// EventTypeEventManagement represents an event for the Event Management API
	EventTypeEventManagement = "event-management"
	// EventTypeKubeActions represents a kubernetes action result event
	EventTypeKubeActions = "kube-actions"
	// EventTypeSDSResult represents a sensitive-data-scanner result event
	EventTypeSDSResult = "sds-result"
)

// Component is the interface of the event platform forwarder component.
type Component interface {
	// Get the forwarder instance if it exists.
	Get() (Forwarder, bool)
}

// Forwarder is the interface of the event platform forwarder.
type Forwarder interface {
	SendEventPlatformEvent(e *message.Message, eventType string) error
	SendEventPlatformEventBlocking(e *message.Message, eventType string) error
	Purge() map[string][]*message.Message
}
