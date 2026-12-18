// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package controller defines the DatadogInstrumentation reconciliation component.
package controller

// team: container-platform

// Component dispatches DatadogInstrumentation events to product handlers.
//
// It has no methods: it owns its whole lifecycle. On Fx start it waits in the
// background for the Kubernetes API client and the DatadogInstrumentation CRD,
// then starts its informer and reconciliation loop. On Fx stop it cancels that
// work and waits for it to return.
type Component interface{}
