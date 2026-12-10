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
	"context"
	"fmt"
	"time"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/client"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/config"
)

// Snapshot is a copy of the latest cached value of every subscribed path.
type Snapshot = []client.CachedValue

// CredentialProvider supplies the username and password for a device. Nothing
// should assume the values are inline in the instance config.
type CredentialProvider = client.CredentialProvider

// InlineCredentials returns a CredentialProvider for values already resolved
// from the instance config (including ENC[] secrets). Its formatted form never
// includes the password.
func InlineCredentials(username, password string) CredentialProvider {
	return client.InlineCredentials{Username: username, Password: password}
}

// ConnectionConfig holds the settings needed to reach a device.
type ConnectionConfig struct {
	Address            string
	Port               int
	UseTLS             bool
	InsecureSkipVerify bool
	Credentials        CredentialProvider
}

// String returns the connection settings without credential values.
func (c ConnectionConfig) String() string {
	return fmt.Sprintf("ConnectionConfig{Address=`%s`, Port=`%d`, UseTLS=`%t`, InsecureSkipVerify=`%t`, Credentials=`%v`}",
		c.Address, c.Port, c.UseTLS, c.InsecureSkipVerify, c.Credentials)
}

// GoString keeps %#v from printing credential values.
func (c ConnectionConfig) GoString() string { return c.String() }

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

// String returns the device settings without credential values or the profile body.
func (c DeviceConfig) String() string {
	return fmt.Sprintf("DeviceConfig{%s, Profile=`%s`, CollectTopology=`%t`, SampleInterval=`%s`}",
		c.ConnectionConfig, c.ProfileName, c.CollectTopology, c.SampleInterval)
}

// GoString keeps %#v from printing credential values.
func (c DeviceConfig) GoString() string { return c.String() }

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
	// SnapshotAndStatus returns the cached values and the status derived from
	// that same snapshot.
	SnapshotAndStatus() (Snapshot, DeviceStatus)
	// Status returns the current derived status.
	Status() DeviceStatus
}

// Component manages gNMI devices.
type Component interface {
	// Register starts monitoring a device. Registering the same configuration
	// again returns the existing device and adds a reference to it; a
	// different configuration for the same address and port replaces it, and
	// the replaced device keeps running, and stays listed by Devices, until
	// its holders release it. ctx only scopes the registration call (such as
	// resolving credentials) and is not retained: the stream runs on a context
	// owned by the component.
	Register(ctx context.Context, cfg DeviceConfig) (Device, error)

	// Devices lists the registered devices with their status.
	Devices() []DeviceStatus

	// Device returns the device currently registered for an address and port.
	// The handle is for reading only: it carries no reference and must not be
	// passed to Unregister.
	Device(address string, port int) (Device, bool)

	// Unregister releases a device returned by Register. The client is closed
	// when the last holder releases it. Releasing a device that was already
	// replaced or released does not affect the current registration.
	Unregister(dev Device)

	// Connection returns the connection settings of a registered device.
	Connection(address string, port int) (ConnectionConfig, bool)

	// Profile returns the profile with this name or path from the component's
	// profile provider.
	Profile(name string) (*config.ProfileDefinition, error)

	// SecretCredentials returns a CredentialProvider whose password is the
	// Agent secrets backend secret with this name (the part inside ENC[...]).
	// The secret is looked up every time credentials are needed, so a refreshed
	// secret reaches a running device without reloading the check.
	SecretCredentials(username, secretName string) CredentialProvider
}
