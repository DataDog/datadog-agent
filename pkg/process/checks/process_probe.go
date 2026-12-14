// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !windows

package checks

import (
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/process/procutil"
)

// NewProcessProbe returns a process probe
func NewProcessProbe(_ pkgconfigmodel.Reader, options ...procutil.Option) procutil.Probe {
	return procutil.NewProcessProbe(options...)
}
