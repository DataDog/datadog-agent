// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package autodiscoveryimpl

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/names"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/types"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/telemetry"
	"github.com/DataDog/datadog-agent/pkg/status/health"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// configPoller keeps track of the configurations loaded by a certain
// `ConfigProvider` and whether it should be polled or not.
type configPoller struct {
	provider types.ConfigProvider

	isRunning bool

	canPoll      bool
	pollInterval time.Duration

	stopChan   chan struct{}
	streamDone chan struct{}

	configsMu      sync.Mutex
	configs        map[uint64]integration.Config
	oracleConfigs  map[providerConfigKey]integration.Config
	telemetryStore *telemetry.Store
}

func newConfigPoller(provider types.ConfigProvider, canPoll bool, interval time.Duration, telemetryStore *telemetry.Store) *configPoller {
	return &configPoller{
		provider:       provider,
		configs:        make(map[uint64]integration.Config),
		canPoll:        canPoll,
		pollInterval:   interval,
		stopChan:       make(chan struct{}),
		telemetryStore: telemetryStore,
	}
}

// stop stops the provider descriptor if it's polling
func (cp *configPoller) stop() {
	if !cp.canPoll || !cp.isRunning {
		return
	}
	select {
	case cp.stopChan <- struct{}{}:
	case <-cp.streamDone:
	}
	cp.isRunning = false
}

// start starts polling the provider descriptor. It blocks until the provider
// returns all the known configs.
func (cp *configPoller) start(ctx context.Context, ac *AutoConfig) {
	switch provider := cp.provider.(type) {
	case types.StreamingConfigProvider:
		cp.stopChan = make(chan struct{})
		cp.streamDone = make(chan struct{})

		ch := make(chan struct{})
		go cp.stream(ch, provider, ac)
		<-ch

	case types.CollectingConfigProvider:
		cp.collectOnce(ctx, provider, ac)

		if !cp.canPoll {
			return
		}

		go cp.poll(provider, ac)
	default:
		panic(fmt.Sprintf("provider %q does not implement StreamingConfigProvider nor CollectingConfigProvider", provider.String()))
	}
}

// stream streams config from the corresponding config provider
func (cp *configPoller) stream(ch chan struct{}, provider types.StreamingConfigProvider, ac *AutoConfig) {
	defer close(cp.streamDone)
	var ranOnce bool
	defer func() {
		if !ranOnce {
			close(ch)
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	changesCh := provider.Stream(ctx)
	healthHandle := health.RegisterLiveness("ad-config-provider-" + cp.provider.String())

	defer func() {
		if err := healthHandle.Deregister(); err != nil {
			log.Errorf("error de-registering health check: %s", err)
		}
	}()

	cp.isRunning = true

	for {
		select {
		case <-healthHandle.C:

		case <-cp.stopChan:
			return

		case changes, ok := <-changesCh:
			if !ok {
				ac.cfgMgr.removeProviderConfigs(cp)
				return
			}
			if !changes.IsEmpty() {
				log.Infof("%v provider: collected %d new configurations, removed %d", provider, len(changes.Schedule), len(changes.Unschedule))
				cp.processChanges(ac, changes)
			}

			if !ranOnce {
				close(ch)
				ranOnce = true
			}
		}
	}
}

// poll polls config of the corresponding config provider
func (cp *configPoller) poll(provider types.CollectingConfigProvider, ac *AutoConfig) {
	ctx, cancel := context.WithCancel(context.Background())
	ticker := time.NewTicker(cp.pollInterval)
	healthHandle := health.RegisterLiveness("ad-config-provider-" + cp.provider.String())

	cp.isRunning = true

	for {
		select {
		case healthDeadline := <-healthHandle.C:
			cancel()
			ctx, cancel = context.WithDeadline(context.Background(), healthDeadline)
		case <-cp.stopChan:
			err := healthHandle.Deregister()
			if err != nil {
				log.Errorf("error de-registering health check: %s", err)
			}

			cancel()
			ticker.Stop()
			return
		case <-ticker.C:
			upToDate, err := provider.IsUpToDate(ctx)
			if err != nil {
				log.Errorf("Cache processing of %v configuration provider failed: %v", cp.provider, err)
				continue
			}

			if upToDate {
				log.Debugf("No modifications in the templates stored in %v configuration provider", cp.provider)
				continue
			}

			cp.collectOnce(ctx, provider, ac)
		}
	}
}

func (cp *configPoller) collectOnce(ctx context.Context, provider types.CollectingConfigProvider, ac *AutoConfig) {
	// retrieve the list of newly added configurations as well
	// as removed configurations
	newConfigs, removedConfigs := cp.collect(ctx, provider)
	if len(newConfigs) > 0 || len(removedConfigs) > 0 {
		log.Infof("%v provider: collected %d new configurations, removed %d", cp.provider, len(newConfigs), len(removedConfigs))
	} else {
		log.Debugf("%v provider: no configuration change", cp.provider)
	}

	cp.processChanges(ac, integration.ConfigChanges{Schedule: newConfigs, Unschedule: removedConfigs})
}

func (cp *configPoller) processChanges(ac *AutoConfig, changes integration.ConfigChanges) {
	provider := cp.provider.String()
	trackOracle := provider != names.DOQueryActions
	var removed, removedOracle []integration.Config
	for _, config := range changes.Unschedule {
		if config.Name == oracleCheckName && trackOracle {
			removedOracle = append(removedOracle, config)
		} else {
			removed = append(removed, config)
		}
	}

	// Remove before adding in case provider churn produced the same config hash.
	ac.processRemovedConfigs(removed)

	var addedOracle []preparedProviderConfig
	for _, config := range changes.Schedule {
		if _, ok := cp.provider.(*providers.FileConfigProvider); ok {
			// The file provider emits JMX metric YAML separately from instance configs.
			if config.MetricConfig != nil {
				ac.store.setJMXMetricsForConfigName(config.Name, config.MetricConfig)
				continue
			}
			errorStats.removeConfigError(config.Name)
		}

		config.Provider = provider
		if config.Name == oracleCheckName && trackOracle {
			key := oracleConfigKey(config)
			if ac.prepareConfig(&config) {
				addedOracle = append(addedOracle, preparedProviderConfig{key, config})
			}
		} else {
			ac.processNewConfig(config)
		}
	}

	if len(removedOracle) > 0 || len(addedOracle) > 0 {
		ac.cfgMgr.processProviderConfigChanges(cp, removedOracle, addedOracle)
	}
}

// collect is just a convenient wrapper to fetch configurations from a provider and
// see what changed from the last time we called Collect().
func (cp *configPoller) collect(ctx context.Context, provider types.CollectingConfigProvider) ([]integration.Config, []integration.Config) {
	start := time.Now()
	defer func() {
		if cp.telemetryStore != nil {
			cp.telemetryStore.PollDuration.Observe(time.Since(start).Seconds(), cp.provider.String())
		}
	}()

	fetched, err := provider.Collect(ctx)
	if err != nil {
		log.Errorf("Unable to collect configurations from provider %s: %s", cp.provider, err)
		return nil, nil
	}

	return cp.storeAndDiffConfigs(fetched)
}

func (cp *configPoller) storeAndDiffConfigs(configs []integration.Config) ([]integration.Config, []integration.Config) {
	cp.configsMu.Lock()
	defer cp.configsMu.Unlock()

	var newConf []integration.Config
	var removedConf []integration.Config

	// We allocate a new map. We could do without it with a bit more processing
	// but it allows to free some memory if number of collected configs varies a lot
	fetchedMap := make(map[uint64]integration.Config, len(configs))
	var fetchedOracle map[providerConfigKey]integration.Config
	for _, c := range configs {
		if c.Name == oracleCheckName {
			if fetchedOracle == nil {
				fetchedOracle = make(map[providerConfigKey]integration.Config)
			}
			key := oracleConfigKey(c)
			fetchedOracle[key] = c
			if _, found := cp.oracleConfigs[key]; found {
				delete(cp.oracleConfigs, key)
			} else {
				newConf = append(newConf, c)
			}
			continue
		}
		cHash := c.FastDigest()
		fetchedMap[cHash] = c
		if _, found := cp.configs[cHash]; found {
			delete(cp.configs, cHash)
		} else {
			newConf = append(newConf, c)
		}
	}

	for _, c := range cp.configs {
		removedConf = append(removedConf, c)
	}
	for _, c := range cp.oracleConfigs {
		removedConf = append(removedConf, c)
	}
	cp.configs = fetchedMap
	cp.oracleConfigs = fetchedOracle

	return newConf, removedConf
}
