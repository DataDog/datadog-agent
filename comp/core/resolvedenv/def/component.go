// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package resolvedenv returns the values that the Agent resolves from its configuration, with a fallback to
// environment discovery, such as the hostname, the cluster name, and the detected features. Remote agents read these
// values through the GetResolvedEnvironment RPC, so that they use the same values as the Agent.
package resolvedenv

import (
	"context"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

// team: agent-runtimes

// Component is the component type.
type Component interface {
	// Get returns the resolved environment of the Agent.
	//
	// Get uses only the existing resolvers, which cache their results. It leaves a field unset when the Agent didn't
	// resolve the value. It calls the cluster ID resolver on each call, so that a cluster ID that wasn't available
	// before can be returned by a later call. It returns the static tags that the Agent resolved when it started, and
	// waits for them when they aren't resolved yet. It returns an error only when ctx is done before then. It reads the
	// install signature file next to the configuration file, or creates it when it doesn't exist.
	Get(ctx context.Context) (*pb.ResolvedEnvironment, error)
}
