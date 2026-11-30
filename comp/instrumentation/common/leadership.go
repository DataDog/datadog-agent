// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package common

// LeaderChecker reports whether this Cluster Agent replica currently holds leadership.
//
// The instrumentation bundle provides it. Handlers that perform cluster-wide side
// effects (creating Kubernetes objects, calling external APIs) should declare it in
// their Requires and gate those effects on IsLeader. Implementations must support
// concurrent calls and return false until leader election is available.
type LeaderChecker interface {
	IsLeader() bool
}
