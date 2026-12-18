// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

// Package mock provides a mock for the resolvedenv component.
package mock

import (
	"context"
	"testing"

	resolvedenv "github.com/DataDog/datadog-agent/comp/core/resolvedenv/def"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

type mock struct {
	env *pb.ResolvedEnvironment
}

// Get implements resolvedenv.Component.
func (m *mock) Get(_ context.Context) (*pb.ResolvedEnvironment, error) {
	return m.env, nil
}

// New returns a mock of the resolvedenv component that always returns env.
func New(_ testing.TB, env *pb.ResolvedEnvironment) resolvedenv.Component {
	return &mock{env: env}
}
