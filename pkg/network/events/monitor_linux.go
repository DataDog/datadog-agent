// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package events handles process events
package events

import (
	"time"

	"go4.org/intern"

	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

// getProcessStartTime returns the time the process started, which keys its process cache entry. Fork, exec and
// memfd seal events of one process all carry its fork time, so they key the same entry and an exec replaces the
// fork's entry instead of taking a second one. A process forked before the event monitor started has no fork
// time, so its exec time is used.
func getProcessStartTime(ev *model.Event) time.Time {
	switch ev.GetEventType() {
	case model.ForkEventType, model.ExecEventType, model.TracerMemfdSealEventType:
		if fork := ev.GetProcessForkTime(); !fork.IsZero() {
			return fork
		}
		return ev.GetProcessExecTime()
	}
	return time.Time{}
}

func getAPMTags(_ map[string]string, _ string) []*intern.Value {
	return nil
}
