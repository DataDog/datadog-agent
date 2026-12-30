// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package securitycontext resolves the declared container security context for a workload.
package securitycontext

import "github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"

// SeccompProfileType mirrors adproto.SeccompProfile_Type defined in
// github.com/DataDog/agent-payload/v5/cws/dumpsv1.
type SeccompProfileType uint8

// Seccomp profile types — values must stay in sync with the SeccompProfile_Type
// enum in agent-payload (cws/dumpsv1). Zero value is Unknown.
const (
	SeccompUnknown SeccompProfileType = iota
	SeccompUnconfined
	SeccompRuntimeDefault
	SeccompLocalhost
)

// SeccompProfile is the declared seccomp profile.
type SeccompProfile struct {
	Type             SeccompProfileType
	LocalhostProfile string
	// Filter is the effective seccomp filter, nil until resolved.
	Filter *SeccompFilterResult
}

// SecurityContext holds the declared container security context. *bool fields
// preserve Kubernetes tri-state semantics (nil = unset, not false).
type SecurityContext struct {
	Privileged               bool
	Seccomp                  *SeccompProfile
	CapabilitiesAdd          []string
	CapabilitiesDrop         []string
	RunAsNonRoot             *bool
	AllowPrivilegeEscalation *bool
	ReadOnlyRootFilesystem   *bool

	// The host namespace fields are pod-level, and copied onto every
	// container of the pod.
	HostNetwork bool
	HostPID     bool
	HostIPC     bool
	// HostUsers is nil when spec.hostUsers is unset, which Kubernetes reads
	// as true: the pod shares the host user namespace.
	HostUsers *bool
}

// Key identifies a container slot in a Kubernetes workload template. Pod name
// is intentionally not part of the key so replicas, restarts, and rollouts
// collapse into a single entry.
type Key struct {
	Namespace     string
	OwnerKind     string
	OwnerName     string
	ContainerName string
}

// IsZero reports whether k carries no attribution data.
func (k Key) IsZero() bool { return k == Key{} }

// Resolver resolves the declared container security context of a workload.
// It returns (Key{}, nil) when no data is available.
type Resolver interface {
	Resolve(id containerutils.ContainerID) (Key, *SecurityContext)
	// ResolveSeccompFilter returns the effective seccomp filter for a declared
	// profile, reading Localhost profiles from disk. Returns nil for other types.
	ResolveSeccompFilter(profile *SeccompProfile) (*SeccompFilterResult, error)
}
