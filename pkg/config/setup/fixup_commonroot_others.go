// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !(netbsd || openbsd || solaris || dragonfly || linux || aix)

package setup

import pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"

// fixupCommonRootPaths is a no-op: DD_COMMON_ROOT is only supported on Linux.
func fixupCommonRootPaths(_ pkgconfigmodel.Config) {}
