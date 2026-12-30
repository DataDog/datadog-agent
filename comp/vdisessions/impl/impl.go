// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

// Package vdisessionsimpl collects lifecycle events for AWS WorkSpaces.
package vdisessionsimpl

import (
	"context"
	"errors"
	"os/user"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/host"
	"golang.org/x/time/rate"

	config "github.com/DataDog/datadog-agent/comp/core/config"
	hostname "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	sysprobeconfig "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	vdisessions "github.com/DataDog/datadog-agent/comp/vdisessions/def"
	"github.com/DataDog/datadog-agent/pkg/persistentcache"
	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
	"github.com/DataDog/datadog-agent/pkg/vdi/lifecycleevents"
	"github.com/DataDog/datadog-agent/pkg/vdi/workspaces"
)

const (
	enabledKey    = "vdi_sessions.enabled"
	productKey    = "vdi_sessions.product"
	dcvEnabledKey = "vdi_sessions.dcv.enabled"
	stateKey      = "vdi_sessions:state"
)

// Requires defines the component dependencies.
type Requires struct {
	Lc             compdef.Lifecycle
	Config         config.Component
	SysprobeConfig sysprobeconfig.Component
	Log            log.Component
	EventPlatform  eventplatform.Component
	Hostname       hostname.Component
}

// Provides defines the component result.
type Provides struct {
	Comp vdisessions.Component
}

type streamProgress struct {
	lastRecord func() (uint64, int64)
	reset      func() error
}

type observationSource func(ctx context.Context, visit func([]byte) error, gap func(), progress streamProgress)

type dcvSource func(context.Context) workspaces.DCVLog

type component struct{}

// NewComponent registers the opt-in session collector.
func NewComponent(reqs Requires) Provides {
	return newComponent(reqs, host.BootTime, currentAgentAccount, localSessionEventLog(), func(ctx context.Context) workspaces.DCVLog {
		client := sysprobeclient.GetCheckClient(sysprobeclient.WithSocketPath(reqs.SysprobeConfig.GetString("system_probe_config.sysprobe_socket")))
		return sysprobeDCVLog{ctx: ctx, client: client}
	})
}

func currentAgentAccount() (string, error) {
	current, err := user.Current()
	if err != nil {
		return "", err
	}
	return current.Username, nil
}

func newComponent(reqs Requires, bootTime func() (uint64, error), agentAccount func() (string, error), source observationSource, dcv dcvSource) Provides {
	result := Provides{Comp: &component{}}
	if !reqs.Config.GetBool(enabledKey) {
		return result
	}
	product := reqs.Config.GetString(productKey)
	if product != lifecycleevents.ProductWorkSpaces {
		reqs.Log.Warn("WorkSpaces lifecycle events: vdi_sessions.product must be workspaces; session and DCV events disabled")
		return result
	}
	if !reqs.Config.GetBool(dcvEnabledKey) {
		dcv = nil
	}
	fwd, ok := reqs.EventPlatform.Get()
	if !ok {
		reqs.Log.Warn("WorkSpaces lifecycle events: event forwarder unavailable")
		return result
	}

	var cancel context.CancelFunc
	done := make(chan struct{})
	reqs.Lc.Append(compdef.Hook{
		OnStart: func(context.Context) error {
			var ctx context.Context
			ctx, cancel = context.WithCancel(context.Background())
			go func() {
				defer close(done)
				run(ctx, reqs, product, bootTime, agentAccount, source, dcv, fwd)
			}()
			return nil
		},
		OnStop: func(ctx context.Context) error {
			cancel()
			select {
			case <-done:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	return result
}

func run(ctx context.Context, reqs Requires, product string, bootTime func() (uint64, error), agentAccount func() (string, error), source observationSource, dcv dcvSource, fwd eventplatform.Forwarder) {
	hostname, err := reqs.Hostname.Get(ctx)
	if err != nil || hostname == "" {
		reqs.Log.Warn("WorkSpaces lifecycle events: hostname unavailable")
		return
	}
	boot, err := bootTime()
	if err != nil || boot == 0 {
		reqs.Log.Warn("WorkSpaces lifecycle events: boot time unavailable")
		return
	}
	cached, err := persistentcache.Read(stateKey)
	if err != nil {
		reqs.Log.Warn("WorkSpaces lifecycle events: could not read checkpoint")
		return
	}
	serviceAccount, err := agentAccount()
	if err != nil {
		reqs.Log.Warn("WorkSpaces lifecycle events: Agent account unavailable; omitting user attribution")
		serviceAccount = ""
	}
	tracker, err := workspaces.Restore(cached, time.Unix(int64(boot), 0), serviceAccount, time.Now)
	if err != nil {
		reqs.Log.Warn("WorkSpaces lifecycle events: invalid checkpoint")
		return
	}
	if dcv == nil {
		tracker.ClearDCV()
	}
	lastSaved := cached
	save := func() error {
		data, err := tracker.Checkpoint()
		if err != nil || data == lastSaved {
			return err
		}
		if err := persistentcache.WriteAtomic(stateKey, data); err != nil {
			return err
		}
		lastSaved = data
		return nil
	}
	// Persist the identity before sending anything so a crash cannot change replay IDs.
	if err := save(); err != nil {
		reqs.Log.Warn("WorkSpaces lifecycle events: could not initialize checkpoint")
		return
	}
	var mu sync.Mutex
	enqueue := func(ev lifecycleevents.Event) error { return lifecycleevents.Submit(fwd, hostname, product, ev) }
	checkpointWarnings := rate.NewLimiter(rate.Every(time.Minute), 1)
	sourceWarnings := rate.NewLimiter(rate.Every(time.Minute), 1)
	dropWarnings := rate.NewLimiter(rate.Every(time.Minute), 1)
	gap := func() {
		tracker.MarkGap()
		if sourceWarnings.Allow() {
			reqs.Log.Warn("WorkSpaces lifecycle events: Event Log coverage is partial")
		}
	}
	visit := func(raw []byte) error {
		o, err := workspaces.ParseLocalSessionManagerXML(raw, serviceAccount)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case err == nil:
			eventType, err := tracker.Process(o, enqueue)
			if err != nil && dropWarnings.Allow() {
				reqs.Log.Warnf("WorkSpaces lifecycle events: could not enqueue %s; event dropped", eventType)
			}
		case !errors.Is(err, workspaces.ErrIgnoredEvent):
			gap()
		}
		// The collector advances its bookmark only after this callback succeeds.
		err = save()
		if err != nil && checkpointWarnings.Allow() {
			reqs.Log.Warn("WorkSpaces lifecycle events: could not save checkpoint")
		}
		return err
	}
	var pollers sync.WaitGroup
	var stopDCV context.CancelFunc
	if dcv != nil {
		var pollCtx context.Context
		pollCtx, stopDCV = context.WithCancel(ctx)
		pollers.Go(func() {
			pollDCV(pollCtx, &mu, tracker, dcv(pollCtx), enqueue, save, func(message string) { reqs.Log.Warn(message) })
		})
	}
	source(ctx, visit, func() {
		mu.Lock()
		defer mu.Unlock()
		gap()
		if err := save(); err != nil && checkpointWarnings.Allow() {
			reqs.Log.Warn("WorkSpaces lifecycle events: could not save checkpoint after Event Log gap")
		}
	}, streamProgress{lastRecord: func() (uint64, int64) {
		mu.Lock()
		defer mu.Unlock()
		return tracker.LastRecord()
	}, reset: func() error {
		mu.Lock()
		defer mu.Unlock()
		previous := *tracker
		tracker.ResetStream()
		if err := save(); err != nil {
			*tracker = previous
			return err
		}
		return nil
	}})
	if stopDCV != nil {
		stopDCV()
		pollers.Wait()
	}
	if err := save(); err != nil && checkpointWarnings.Allow() {
		reqs.Log.Warn("WorkSpaces lifecycle events: could not save checkpoint on shutdown")
	}
}
