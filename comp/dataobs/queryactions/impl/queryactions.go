// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package queryactionsimpl implements the Data Observability query actions component
package queryactionsimpl

import (
	"context"
	"sync"
	"time"

	autodiscovery "github.com/DataDog/datadog-agent/comp/core/autodiscovery/def"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/names"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/types"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	doqueryactions "github.com/DataDog/datadog-agent/comp/dataobs/queryactions/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	rcclient "github.com/DataDog/datadog-agent/comp/remote-config/rcclient/def"
	"github.com/DataDog/datadog-agent/pkg/config/remote/data"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"go.yaml.in/yaml/v3"
)

// Requires defines the dependencies for the Data Observability query actions component
type Requires struct {
	Lc       compdef.Lifecycle
	Log      log.Component
	RcClient rcclient.Component
	Ac       autodiscovery.Component
}

// Provides defines the output of the Data Observability query actions component
type Provides struct {
	Comp doqueryactions.Component
}

// component implements the Data Observability query actions component
type component struct {
	log      log.Component
	ac       autodiscovery.Component
	rcclient rcclient.Component
	lifetime context.Context
	// activeConfigs maps a DO config_id to the DO check config currently scheduled for it.
	activeConfigs map[string]activeConfigEntry
	// managedBases maps a base integration config Digest to the bookkeeping needed to restore it.
	// A base config has an entry here while at least one DO config targets one of its instances;
	// the entry records the original config (for restoration) and the remainder config currently
	// scheduled in its place. See reconcileBases.
	managedBases    map[string]*managedBaseEntry
	activeConfigsMu sync.Mutex
}

// NewComponent creates a new Data Observability query actions component
func NewComponent(reqs Requires) (Provides, error) {
	lifetime, stop := context.WithCancel(context.Background())
	c := &component{
		log:           reqs.Log,
		ac:            reqs.Ac,
		rcclient:      reqs.RcClient,
		lifetime:      lifetime,
		activeConfigs: make(map[string]activeConfigEntry),
		managedBases:  make(map[string]*managedBaseEntry),
	}

	reqs.Lc.Append(compdef.Hook{
		OnStart: c.start,
		OnStop: func(context.Context) error {
			stop()
			return nil
		},
	})

	return Provides{Comp: c}, nil
}

func (c *component) start(_ context.Context) error {
	c.ac.AddConfigProvider(c, false, 0)
	c.log.Info("Data Observability query actions component started")
	return nil
}

// String returns the name of the provider
func (c *component) String() string {
	return names.DOQueryActions
}

// GetConfigErrors is required by the ConfigProvider interface. This provider does not track
// per-resource errors; RC apply errors are reported via the applyStatus callback in onRCUpdate.
func (c *component) GetConfigErrors() map[string]types.ErrorMsgSet {
	return map[string]types.ErrorMsgSet{}
}

// Stream creates a fresh channel per call (same pattern as container/process_log providers).
// An empty ConfigChanges is sent immediately because autodiscovery's LoadAndRun iterates
// providers sequentially and blocks on each streaming provider until its first message arrives,
// before proceeding to the next provider.
//
// Oracle owner replacements are applied against the current Autodiscovery revision.
// Other RC configs are declarative snapshots so only the latest matters. The RC callback
// writes to outCh with replace semantics: if autodiscovery hasn't consumed the previous update yet, the
// old entry is replaced with the latest one. Unschedule entries from the dropped update are
// preserved to prevent check leaks. outCh is closed when ctx is cancelled so the config poller
// goroutine can observe teardown.
func (c *component) Stream(ctx context.Context) <-chan integration.ConfigChanges {
	outCh := make(chan integration.ConfigChanges, 1)
	// Unblock autodiscovery's LoadAndRun — it blocks on <-ch until the first message arrives.
	outCh <- integration.ConfigChanges{}

	ctx, cancel := context.WithCancel(ctx)
	var detachLifecycle func() bool
	if c.lifetime != nil {
		detachLifecycle = context.AfterFunc(c.lifetime, cancel)
	}
	stopped := func() bool {
		return ctx.Err() != nil || (c.lifetime != nil && c.lifetime.Err() != nil)
	}

	// Updates and owner revisions both change the desired Oracle projection.
	var mu sync.Mutex

	// sendChanges delivers changes to outCh under mu. The channel is capacity-1; when full,
	// the old entry is drained and its Unschedule events are merged into changes to prevent
	// check leaks. The caller holds mu to prevent writes during shutdown.
	sendChanges := func(changes integration.ConfigChanges) {
		select {
		case outCh <- changes:
		default:
			// Channel full: drain old entry. Only preserve Unschedule events from the
			// dropped update so checks already in autodiscovery are not orphaned.
			// dropped.Schedule is NOT preserved: the latest RC snapshot is authoritative,
			// and re-adding stale Schedule entries would resurrect configs that the new
			// snapshot intentionally removed.
			var dropped integration.ConfigChanges
			select {
			case dropped = <-outCh:
			default:
			}
			changes.Unschedule = append(dropped.Unschedule, changes.Unschedule...)
			outCh <- changes
		}
	}

	owner, ownerBound := c.ac.(autodiscovery.ProviderConfigReplacer)
	var oracleIntents map[string]rcUpdate
	subscribeAndWait := func() {
		c.rcclient.Subscribe(data.ProductDOQueryActions, func(updates map[string]state.RawConfig, applyStatus func(string, state.ApplyStatus)) {
			mu.Lock()
			defer mu.Unlock()
			if stopped() {
				return
			}

			var changes integration.ConfigChanges
			if ownerBound {
				result := c.applyOracleRCUpdate(ctx, owner, oracleIntents, c.decodeRCUpdates(updates))
				if stopped() {
					return
				}
				oracleIntents = result.intents
				for path, status := range result.statuses {
					applyStatus(path, status)
				}
				changes = c.applyLegacyRCUpdate(result.legacy, applyStatus)
			} else {
				changes = c.onRCUpdate(updates, applyStatus)
			}
			if !changes.IsEmpty() {
				sendChanges(changes)
			}
		})
		c.log.Info("Subscribed to RC DO_QUERY_ACTIONS product for Data Observability query actions")
		if !ownerBound {
			<-ctx.Done()
			return
		}

		for !stopped() {
			mu.Lock()
			configs, revision := owner.GetProviderConfigs("oracle")
			replacements := c.oracleReplacements(configs, oracleCandidates(configs), oracleIntents, nil)
			if !stopped() {
				owner.ApplyProviderConfigReplacements("oracle", revision, replacements)
			}
			mu.Unlock()

			select {
			case <-ctx.Done():
				return
			case <-revision:
			}
		}
	}

	go func() {
		defer func() {
			cancel()
			if detachLifecycle != nil {
				detachLifecycle()
			}

			mu.Lock()
			defer mu.Unlock()
			close(outCh)
		}()
		if stopped() {
			return
		}

		// Check immediately: the file config provider runs before this one in LoadAndRun,
		// so a supported integration is typically already available when Stream() is called.
		if c.hasSupportedIntegration() {
			subscribeAndWait()
			return
		}

		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if c.hasSupportedIntegration() {
					subscribeAndWait()
					return
				}
			}
		}
	}()

	return outCh
}

// hasSupportedIntegration checks if any supported DB integration with
// data_observability.enabled: true is configured in autodiscovery.
func (c *component) hasSupportedIntegration() bool {
	for _, cfg := range c.ac.GetUnresolvedConfigs() {
		if !isSupportedIntegration(cfg.Name) {
			continue
		}
		for _, instanceData := range cfg.Instances {
			var instance map[string]any
			if err := yaml.Unmarshal(instanceData, &instance); err != nil {
				continue
			}
			if instanceHasDOEnabled(instance) {
				return true
			}
		}
	}
	return false
}
