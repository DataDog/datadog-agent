// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package util

import (
	"time"

	"go.uber.org/atomic"

	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	"github.com/DataDog/datadog-agent/pkg/remoteflags"
)

const (
	// FlagShortInterval is the remote flag letting Datadog bring the default interval between inventory payloads
	// back from defaultMaxInterval to shortMaxInterval. Enabled means "short".
	FlagShortInterval = "inventory_short_interval"

	shortMaxInterval = 10 * time.Minute
)

// shortInterval is the value of FlagShortInterval. It's shared by every inventory payload of the process instead of
// being injected in each of them: if the payloads subscribed to the flag themselves, the Remote Config client would
// depend on all of their dependencies (collector, logs agent, ...), as it collects the flag subscribers to start.
var shortInterval atomic.Bool

// shortIntervalFlagHandler applies FlagShortInterval. It doesn't go through the configuration on purpose: any
// configuration change refreshes the inventoryagent payload, so a flag change would make every agent that receives it
// send a payload at the same time.
type shortIntervalFlagHandler struct {
	log log.Component
}

// NewShortIntervalFlagSubscriber returns the subscriber applying FlagShortInterval to all the inventory payloads of the
// process. Only one component per process should register it.
func NewShortIntervalFlagSubscriber(l log.Component) remoteflags.RemoteFlagSubscriber {
	return &shortIntervalFlagHandler{log: l}
}

// Handlers implements remoteflags.RemoteFlagSubscriber.
func (h *shortIntervalFlagHandler) Handlers() []remoteflags.FlagHandler {
	return []remoteflags.FlagHandler{h}
}

// FlagName returns the flag name.
func (h *shortIntervalFlagHandler) FlagName() remoteflags.FlagName { return FlagShortInterval }

// OnChange applies the flag from the next time each payload is scheduled.
func (h *shortIntervalFlagHandler) OnChange(short remoteflags.FlagValue) error {
	h.log.Infof("Remote flag %s: %t", FlagShortInterval, bool(short))
	shortInterval.Store(bool(short))
	return nil
}

// OnNoConfig is called when the flag is absent from the remote configuration: back to defaultMaxInterval.
func (h *shortIntervalFlagHandler) OnNoConfig() { shortInterval.Store(false) }

// SafeRecover goes back to defaultMaxInterval.
func (h *shortIntervalFlagHandler) SafeRecover(_ error, _ remoteflags.FlagValue) {
	shortInterval.Store(false)
}

// IsHealthy always reports healthy: the flag only changes how often payloads are sent.
func (h *shortIntervalFlagHandler) IsHealthy() bool { return true }
