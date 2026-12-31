// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows && npm

package tracer

import "github.com/DataDog/datadog-agent/pkg/network/events"

// defaultProcfsResolver is nil: Windows has no procfs to recover processes
// missing from the process cache from
var defaultProcfsResolver func(pid uint32) *events.Process

func rescueEventWithProcfs(_ *events.Process) *events.Process {
	return nil
}
