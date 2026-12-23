// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package path holds path related files
package path

import (
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

// ResolverInterface defines the resolver interface
type ResolverInterface interface {
	ResolveBasename(e *model.FileFields) string
	ResolveDentryFilePath(e *model.FileFields) (string, error)
	ResolveFullFilePath(e *model.FileFields, pidCtx *model.PIDContext) (string, string, model.MountSource, model.MountOrigin, error)
	ResolveKernelFilePath(e *model.FileEvent, pidCtx *model.PIDContext) (string, string, model.MountSource, model.MountOrigin, error)
	SetMountRoot(ev *model.Event, e *model.Mount) error
	ResolveMountRoot(ev *model.Event, e *model.Mount) (string, error)
	SetMountPoint(ev *model.Event, e *model.Mount) error
	ResolveMountPoint(ev *model.Event, e *model.Mount) (string, error)
	ResolveMountAttributes(e *model.FileEvent, pidCtx *model.PIDContext) error
}
