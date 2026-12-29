// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package cluster

import "k8s.io/apimachinery/pkg/runtime/schema"

// WatchedResource is a list of Kubernetes objects that a check watches and holds in memory.
type WatchedResource struct {
	// Name is the resource name in the resource counts that the check reports.
	Name          string
	GVR           schema.GroupVersionResource
	Namespace     string // empty for all the namespaces
	LabelSelector string
	FieldSelector string
}
