// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package gnmi provides the gNMI device component. The component owns one
// streaming client per registered device, gates connection admission, and
// derives the device status rendered by the agent status output and reported
// by the gNMI check.
package gnmi

// team: network-device-monitoring-core

import (
	"time"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/client"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/config"
)

// Snapshot is a copy of the latest cached value of every subscribed path.
type Snapshot = []client.CachedValue

// ConnectionConfig holds the settings needed to reach a device.
type ConnectionConfig struct {
	Address            string
	Port               int
	Username           string
	Password           string
	UseTLS             bool
	InsecureSkipVerify bool
}

// DeviceConfig describes a device to monitor: how to reach it and what to
// subscribe to.
type DeviceConfig struct {
	ConnectionConfig
	// ProfileName is the display name of the profile.
	ProfileName     string
	Profile         config.ProfileDefinition
	CollectTopology bool
	// SampleInterval is the interval requested for SAMPLE subscriptions.
	SampleInterval time.Duration
	Encoding       config.Encoding
}

// PathState is the subscription state of one path.
type PathState int

const (
	// PathPending means the path was requested and no data was received yet.
	PathPending PathState = iota
	// PathActive means the path is subscribed on a synchronized stream.
	PathActive
	// PathRejected means the device rejected this path; other paths may work.
	PathRejected
)

// String returns a stable name for the state.
func (s PathState) String() string {
	switch s {
	case PathActive:
		return "active"
	case PathRejected:
		return "rejected"
	default:
		return "pending"
	}
}

// PathStatus reports the state of one subscription path.
type PathStatus struct {
	Path  string
	State PathState
	// Error is set when State is PathRejected.
	Error string
}

// DeviceStatus is the status of a device, derived by the component from its
// client. Consumers never push state into it.
type DeviceStatus struct {
	Address string
	Port    int
	// Connected is true while a synchronized stream is active.
	Connected bool
	// LastError is the latest connection error, cleared once connected.
	LastError   error
	LastErrorAt time.Time
	// LastUpdate is when the last sample was received.
	LastUpdate time.Time
	// ConsecutiveFailures counts failed attempts since the last one that
	// reached the initial sync.
	ConsecutiveFailures int
	// AttemptsTotal and FailuresTotal are monotonic connection attempt counters.
	AttemptsTotal uint64
	FailuresTotal uint64
	Paths         []PathStatus

	// Fields below feed the agent status output.
	ProfileName       string
	DeviceName        string
	CollectTopology   bool
	Started           bool
	Synchronized      bool
	StreamState       client.StreamState
	Transport         string
	ReconnectCount    int
	ReceivedSamples   int
	CachedPaths       int
	MetricsCollected  int
	SubscriptionPaths []string
	EverConnected     bool
	LastConnectedAt   time.Time
	NextReconnectAt   time.Time
}

// Device is a registered device and its streaming client.
type Device interface {
	// Snapshot returns the latest cached values.
	Snapshot() Snapshot
	// Status returns the current derived status.
	Status() DeviceStatus
}

// Component manages gNMI devices.
type Component interface {
	// Register starts monitoring a device. Registering the same configuration
	// again returns the existing device; a different configuration for the
	// same address and port replaces it.
	Register(cfg DeviceConfig) (Device, error)

	// Device returns a registered device.
	Device(address string, port int) (Device, bool)

	// Unregister stops monitoring a device and closes its client.
	Unregister(address string, port int)

	// Connection returns the connection settings of a registered device.
	Connection(address string, port int) (ConnectionConfig, bool)
}
