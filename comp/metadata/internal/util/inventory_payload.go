// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package util offers helpers and building blocks to easily generate payloads for the inventory product.
//
// Usage: When creating a new payload for the inventory product, one should only embed the 'InventoryPayload' struct and
// provide it with a callback to generate a payload.
//
// Example:
//
//	type customPayload struct {
//		InventoryPayload
//	}
//
//	type dependencies struct {
//		fx.In
//
//		Log        log.Component
//		Config     config.Component
//		Serializer serializer.MetricSerializer
//	}
//
//	type provides struct {
//		fx.Out
//
//		Comp          Component
//		Provider      runner.Provider
//		FlareProvider flaretypes.Provider
//	}
//
//	func newCustomPayload(deps dependencies) provides {
//		cp := &customPayload{
//			InventoryPayload: CreateInventoryPayload(
//				deps.Config,
//				deps.Log,
//				deps.Serializer,
//				cp.getPayload,
//				"custom.json",
//			),
//		}
//
//		return provides{
//			Comp:          cp,
//			Provider:      cp.MetadataProvider(),
//			FlareProvider: cp.FlareProvider(),
//		}
//	}
//
// func (cp *customPayload) getPayload() marshaler.TypedJSONMarshaler { ... }
package util

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"sync"
	"time"

	"go.uber.org/atomic"

	"github.com/DataDog/datadog-agent/comp/core/config"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	runnerdef "github.com/DataDog/datadog-agent/comp/metadata/runner/def"
	"github.com/DataDog/datadog-agent/pkg/serializer"
	"github.com/DataDog/datadog-agent/pkg/serializer/marshaler"
	"github.com/DataDog/datadog-agent/pkg/util/scrubber"
)

var (
	defaultMinInterval = 1 * time.Minute
	defaultMaxInterval = 20 * time.Minute

	// scheduledJitter is the largest fraction of MaxInterval a scheduled payload comes early by.
	scheduledJitter = 0.2

	// For testing purposes
	timeSince = time.Since
	randFloat = rand.Float64
)

// PayloadGetter is the callback to generate a new payload exposed by each inventory payload to InventoryPayload utils
type PayloadGetter func() marshaler.TypedJSONMarshaler

// InventoryPayload offers helpers for all inventory payloads providing all the common part to create a new payload.
// InventoryPayload will handle the common configuration as well as refresh rates and flare. This type is meant to be
// embedded.
//
// Embedding type need to provide a PayloadGetter callback when calling Init. This callback will be called each time a
// new payload need to be generated.
//
// # Scrubbing responsibility
//
// InventoryPayload owns flare scrubbing: FlareProvider applies ScrubJSON (structured JSON scrubbing
// by key name) before writing the payload file. Callers do not need to scrub simple scalar fields.
//
// Exception: callers that store YAML content as JSON string values (e.g. check init_config or
// instance_config) must pre-scrub those strings with scrubber.ScrubYamlString before storing them,
// because ScrubJSON operates on JSON key names and cannot reach inside opaque string values.
type InventoryPayload struct {
	m sync.Mutex

	conf          config.Component
	log           log.Component
	serializer    serializer.MetricSerializer
	getPayload    PayloadGetter
	createdAt     time.Time
	firstRunDelay time.Duration

	Enabled       bool
	LastCollect   time.Time
	MinInterval   time.Duration
	MaxInterval   time.Duration
	nextInterval  time.Duration
	forceRefresh  atomic.Bool
	FlareFileName string

	// customInterval is true when inventories_max_interval is set, in which case FlagShortInterval is ignored.
	customInterval bool
}

// SetFirstRunDelay sets a provider-specific startup delay. Providers without a
// host-registration dependency can use zero to report immediately after startup.
func (i *InventoryPayload) SetFirstRunDelay(delay time.Duration) {
	i.m.Lock()
	defer i.m.Unlock()
	i.firstRunDelay = delay
}

// CreateInventoryPayload returns an initialized InventoryPayload. 'getPayload' will be called each time a new payload
// needs to be generated.
func CreateInventoryPayload(conf config.Component, l log.Component, s serializer.MetricSerializer, getPayload PayloadGetter, flareFileName string) InventoryPayload {
	minInterval := time.Duration(conf.GetInt("inventories_min_interval")) * time.Second
	if minInterval <= 0 {
		minInterval = defaultMinInterval
	}

	maxInterval := time.Duration(conf.GetInt("inventories_max_interval")) * time.Second
	customInterval := maxInterval > 0
	if !customInterval {
		maxInterval = defaultMaxInterval
	}

	return InventoryPayload{
		Enabled:       InventoryEnabled(conf),
		conf:          conf,
		log:           l,
		serializer:    s,
		getPayload:    getPayload,
		createdAt:     time.Now(),
		firstRunDelay: conf.GetDuration("inventories_first_run_delay") * time.Second,
		FlareFileName: flareFileName,
		MinInterval:   minInterval,
		MaxInterval:   maxInterval,

		customInterval: customInterval,
	}
}

// FlareProvider returns a flare providers to add the current inventory payload to each flares.
func (i *InventoryPayload) FlareProvider() flaretypes.Provider {
	// We return a anonymous function here instead of a method from `InventoryPayload` so calling reflect on
	// the pointer to function show the true caller instead of this generic helper. The flare provider uses reflect
	// to detect the name of each provider to produce helpful logs. Using a method from InventoryPayload create the
	// same name for all provider while a anonymous function is unique.
	//
	// for example the flare logs  this will show:
	//   'comp/metadata/inventoryagent/impl.NewComponent.(*InventoryPayload).FlareProvider.func2'
	// instead of:
	//   'comp/metadata/internal/util.(*InventoryPayload).fillFlare-fm'
	return flaretypes.NewProvider(
		func(_ context.Context, fb flaretypes.FlareBuilder) error {
			path := filepath.Join("metadata", "inventory", i.FlareFileName)
			if !i.Enabled {
				fb.AddFile(path, []byte("inventory metadata is disabled")) //nolint:errcheck
				return nil
			}

			// InventoryPayload owns flare scrubbing. We use ScrubJSON (structured,
			// key-name-based) rather than the builder's default ScrubBytes, which applies
			// regex replacers to raw text and corrupts JSON when a key name contains a
			// pattern substring (e.g. "pass" in "cache_bypass_limit").
			scrubbed, err := i.GetAsScrubbedJSON()
			if err != nil {
				return err
			}
			fb.AddFileWithoutScrubbing(path, scrubbed) //nolint:errcheck
			return nil
		})
}

// MetadataProvider returns a metadata 'runner.Provider' for the current inventory payload (taking into account if
// invnetory is enabled or not).
func (i *InventoryPayload) MetadataProvider() runnerdef.Provider {
	if i.Enabled {
		return runnerdef.NewProvider(i.Collect)
	}
	return runnerdef.NewProvider(nil)
}

// Collect is the callback expected by the metadata runner.Provider. It will send a new payload and return the next
// interval to be called.
func (i *InventoryPayload) Collect(_ context.Context) time.Duration {
	i.m.Lock()
	defer i.m.Unlock()
	if !i.Enabled {
		return i.MinInterval
	}
	if i.serializer == nil {
		i.log.Tracef("serializer is nil, skipping submission")
		return i.MinInterval
	}

	// Wait for the first run delay (inventories_first_run_delay, or SetFirstRunDelay) before the first payload.
	if timeSince(i.createdAt) < i.firstRunDelay {
		return i.firstRunDelay - timeSince(i.createdAt)
	}

	// Collect will be called every MinInterval second. We send a new payload if a refresh was trigger or if the
	// next payload is due (see scheduleNext).
	forced := i.forceRefresh.Load()
	if !forced && i.dueInterval()-timeSince(i.LastCollect) > 0 {
		return i.MinInterval
	}

	i.forceRefresh.Store(false)
	i.scheduleNext(!forced && !i.LastCollect.IsZero())
	i.LastCollect = time.Now()

	p := i.getPayload()
	// If the payload is nil, we don't want to send it to the backend.
	if p == nil {
		i.log.Debugf("inventory payload is nil, skipping submission")
		return i.MinInterval
	}
	if err := i.serializer.SendMetadata(p); err != nil {
		i.log.Errorf("unable to submit inventories payload, %s", err)
	}
	return i.MinInterval
}

// dueInterval returns how long after the last payload the next one is due: MaxInterval until scheduleNext
// picks a jittered one.
func (i *InventoryPayload) dueInterval() time.Duration {
	if i.nextInterval > 0 {
		return i.nextInterval
	}
	return i.MaxInterval
}

// maxInterval returns the longest time between two payloads: MaxInterval, unless FlagShortInterval shortens it. The flag
// only replaces the default: an interval set in the configuration or by the embedding type wins over it.
func (i *InventoryPayload) maxInterval() time.Duration {
	if shortInterval.Load() && !i.customInterval && i.MaxInterval == defaultMaxInterval {
		return shortMaxInterval
	}
	return i.MaxInterval
}

// scheduleNext picks when the payload after the one being sent is due. Without jitter, agents that start or
// refresh at the same time (a fleet restarted or reconfigured at once) send in lockstep every MaxInterval, and
// keep doing so: the backend receives the whole fleet's payloads within the same minute.
//
// After an unscheduled payload (the first one, a refresh or Submit), the next one is due after a random time
// between MinInterval and MaxInterval, which spreads such agents over the whole interval. After a scheduled one,
// it's due after MaxInterval minus up to scheduledJitter, so their phases keep drifting apart. Payloads are never
// further apart than MaxInterval.
//
// FlagShortInterval is only read here, so a change applies once the payload already scheduled is sent. Agents that
// receive the flag together keep their own phases instead of sending at once.
func (i *InventoryPayload) scheduleNext(scheduled bool) {
	maxInterval := i.maxInterval()
	if scheduled {
		i.nextInterval = maxInterval - time.Duration(randFloat()*scheduledJitter*float64(maxInterval))
		return
	}
	i.nextInterval = i.MinInterval + time.Duration(randFloat()*float64(max(maxInterval-i.MinInterval, 0)))
}

// Submit synchronously builds a payload and enqueues it for submission now,
// ignoring the first-run delay and the min/max interval gating that Collect()
// applies. SendMetadata only enqueues a transaction (the HTTP POST is async and
// drained at shutdown), so a nil error does not mean the payload was delivered.
func (i *InventoryPayload) Submit() error {
	i.m.Lock()
	defer i.m.Unlock()
	if !i.Enabled {
		return errors.New("inventory metadata is disabled")
	}
	if i.serializer == nil {
		return errors.New("inventory serializer is nil")
	}

	i.forceRefresh.Store(false)
	i.scheduleNext(false)
	i.LastCollect = time.Now()
	p := i.getPayload()
	if p == nil {
		return errors.New("inventory payload is nil")
	}
	if err := i.serializer.SendMetadata(p); err != nil {
		return fmt.Errorf("unable to submit inventories payload: %w", err)
	}
	return nil
}

// Refresh trigger a new payload to be send while still respecting the minimal interval between two updates.
func (i *InventoryPayload) Refresh() {
	if !i.Enabled {
		return
	}

	// For a refresh we want to resend a new payload as soon as possible but still respect MinInterval second
	// since the last update. The Refresh method set forceRefresh to true which will trigger a new payload when
	// Collect is called every MinInterval.
	i.forceRefresh.Store(true)
}

// RefreshTriggered returns true if a refresh was trigger but not yet done.
func (i *InventoryPayload) RefreshTriggered() bool {
	if !i.Enabled {
		return false
	}
	return i.forceRefresh.Load()
}

// GetAsJSON returns the payload as a JSON string. Useful to be displayed in the CLI or added to a flare.
func (i *InventoryPayload) GetAsJSON() ([]byte, error) {
	if !i.Enabled {
		return nil, errors.New("inventory metadata is disabled")
	}

	i.m.Lock()
	defer i.m.Unlock()

	return json.MarshalIndent(i.getPayload(), "", "  ")
}

// GetAsScrubbedJSON returns the payload as a JSON string, scrubbed by key name. Use it whenever the payload is
// displayed outside of the intake (CLI, flare, API endpoint): fields such as the secret hashes under
// 'enc_info.hash_secret_id' are only meant for the backend and are removed here.
func (i *InventoryPayload) GetAsScrubbedJSON() ([]byte, error) {
	data, err := i.GetAsJSON()
	if err != nil {
		return nil, err
	}
	return scrubber.ScrubJSON(data)
}
