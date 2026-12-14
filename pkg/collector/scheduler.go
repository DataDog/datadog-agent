// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package collector provides the implementation of the collector
package collector

import (
	"expvar"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	yaml "go.yaml.in/yaml/v3"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	collectorcomp "github.com/DataDog/datadog-agent/comp/collector/collector/def"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	filter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	integrations "github.com/DataDog/datadog-agent/comp/logs/integrations/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	corecheckLoader "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/collector/loaders"
	"github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/util/infratags"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

var (
	schedulerErrs  *expvar.Map
	errorStats     = newCollectorErrors()
	checkScheduler *CheckScheduler
)

type commonInitConfig struct {
	LoaderName string `yaml:"loader"`
}

type commonInstanceConfig struct {
	LoaderName string `yaml:"loader"`
}

type loadInstanceResult struct {
	check        check.Check
	loader       check.Loader
	loaderErrors map[string]error
}

func init() {
	schedulerErrs = expvar.NewMap("CheckScheduler")
	schedulerErrs.Set("LoaderErrors", expvar.Func(func() interface{} {
		return errorStats.getLoaderErrors()
	}))
	schedulerErrs.Set("RunErrors", expvar.Func(func() interface{} {
		return errorStats.getRunErrors()
	}))
}

const (
	checkStopRetryDelay = time.Second
	checkStopMaxRetries = 3
)

type pendingCheckStop struct {
	digest   string
	timer    *time.Timer
	attempts int
}

// CheckScheduler is the check scheduler
type CheckScheduler struct {
	configToChecks      map[string][]checkid.ID // cache the ID of checks we load for each config
	pendingStops        map[checkid.ID]*pendingCheckStop
	loaders             []check.Loader
	collector           option.Option[collectorcomp.Component]
	senderManager       sender.SenderManager
	shadowSenderManager sender.SenderManager
	shadowCoreLoader    check.Loader
	infraTagger         *infratags.MetricTagger // nil = no infra mode tagging
	m                   sync.RWMutex
}

// InitCheckScheduler creates and returns a check scheduler
func InitCheckScheduler(collector option.Option[collectorcomp.Component], senderManager sender.SenderManager, logReceiver option.Option[integrations.Component], tagger tagger.Component, filterStore filter.Component) *CheckScheduler {
	checkScheduler = &CheckScheduler{
		collector:      collector,
		senderManager:  senderManager,
		configToChecks: make(map[string][]checkid.ID),
		loaders:        make([]check.Loader, 0, len(loaders.LoaderCatalog(senderManager, logReceiver, tagger, filterStore))),
		infraTagger:    infratags.NewMetricTagger(setup.Datadog()),
	}
	// add the check loaders
	for _, loader := range loaders.LoaderCatalog(senderManager, logReceiver, tagger, filterStore) {
		checkScheduler.addLoader(loader)
		log.Debugf("Added %s to Check Scheduler", loader)
	}

	return checkScheduler
}

// SetMetricLookbackShadowSenderManager sets the sender manager used by metric
// lookback shadow checks loaded by this scheduler.
func (s *CheckScheduler) SetMetricLookbackShadowSenderManager(senderManager sender.SenderManager) {
	if s == nil {
		return
	}
	s.m.Lock()
	defer s.m.Unlock()
	s.shadowSenderManager = senderManager
}

// Schedule schedules configs to checks
func (s *CheckScheduler) Schedule(configs []integration.Config) {
	s.m.Lock()
	defer s.m.Unlock()

	if coll, ok := s.collector.Get(); ok {
		checks := s.getChecksFromConfigsLocked(configs, true)
		for _, c := range checks {
			// Check if this check is allowed in infra basic mode
			if !IsCheckAllowed(c.String(), setup.Datadog()) {
				log.Warnf("Check %s is not allowed in infrastructure mode %q, skipping", c.String(), setup.Datadog().GetString("infrastructure_mode"))
				continue
			}
			if s.cancelStopRetry(c.ID()) && collectorHasCheck(coll, c.ID()) {
				continue
			}
			_, err := coll.RunCheck(c)
			if err != nil {
				log.Errorf("Unable to run Check %s: %v", c, err)
				errorStats.setRunError(c.ID(), err.Error())
				continue
			}
		}
	} else {
		log.Errorf("Collector not available, unable to schedule checks")
	}
}

// Unschedule unschedules checks matching configs.
func (s *CheckScheduler) Unschedule(configs []integration.Config) {
	s.m.Lock()
	defer s.m.Unlock()

	coll, available := s.collector.Get()
	for _, config := range configs {
		if !config.IsCheckConfig() {
			continue
		}

		digest := config.Digest()
		remaining := slices.DeleteFunc(s.configToChecks[digest], func(id checkid.ID) bool {
			if !available {
				log.Errorf("Collector not available, unable to stop check %s", id)
				return false
			}
			if !stopCheck(coll, id) {
				s.queueStopRetry(coll, digest, id)
				return false
			}
			s.cancelStopRetry(id)
			return true
		})
		s.updateTrackedChecks(digest, remaining)
	}
}

func stopCheck(coll collectorcomp.Component, id checkid.ID) bool {
	if err := coll.StopCheck(id); err != nil {
		log.Errorf("Error stopping check %s: %s", id, err)
		errorStats.setRunError(id, err.Error())
		return !collectorHasCheck(coll, id)
	}
	return true
}

func collectorHasCheck(coll collectorcomp.Component, id checkid.ID) bool {
	return slices.ContainsFunc(coll.GetChecks(), func(c check.Check) bool {
		return c.ID() == id
	})
}

func (s *CheckScheduler) updateTrackedChecks(digest string, remaining []checkid.ID) {
	if len(remaining) == 0 {
		delete(s.configToChecks, digest)
		return
	}
	s.configToChecks[digest] = remaining
}

func (s *CheckScheduler) queueStopRetry(coll collectorcomp.Component, digest string, id checkid.ID) {
	if pending := s.pendingStops[id]; pending != nil && pending.timer != nil {
		return
	}
	if s.pendingStops == nil {
		s.pendingStops = make(map[checkid.ID]*pendingCheckStop)
	}
	pending := &pendingCheckStop{digest: digest}
	s.pendingStops[id] = pending
	s.armStopRetry(coll, id, pending)
}

func (s *CheckScheduler) armStopRetry(coll collectorcomp.Component, id checkid.ID, pending *pendingCheckStop) {
	pending.timer = time.AfterFunc(checkStopRetryDelay<<pending.attempts, func() {
		s.m.Lock()
		defer s.m.Unlock()

		if s.pendingStops[id] != pending {
			return
		}
		if stopCheck(coll, id) {
			delete(s.pendingStops, id)
			remaining := slices.DeleteFunc(s.configToChecks[pending.digest], func(candidate checkid.ID) bool {
				return candidate == id
			})
			s.updateTrackedChecks(pending.digest, remaining)
			return
		}
		pending.attempts++
		if pending.attempts < checkStopMaxRetries {
			s.armStopRetry(coll, id, pending)
		} else {
			pending.timer = nil
		}
	})
}

func (s *CheckScheduler) cancelStopRetry(id checkid.ID) bool {
	pending := s.pendingStops[id]
	if pending == nil {
		return false
	}
	if pending.timer != nil {
		pending.timer.Stop()
	}
	delete(s.pendingStops, id)
	return true
}

// Stop cancels pending check stop retries.
func (s *CheckScheduler) Stop() {
	s.m.Lock()
	defer s.m.Unlock()

	for id := range s.pendingStops {
		s.cancelStopRetry(id)
	}
}

// ExclusionScopes implements scheduler.Scheduler#ExclusionScopes.
func (s *CheckScheduler) ExclusionScopes() []filter.Scope {
	return []filter.Scope{filter.MetricsFilter}
}

// addLoader adds a new Loader that AutoConfig can use to load a check.
func (s *CheckScheduler) addLoader(loader check.Loader) {
	if slices.Contains(s.loaders, loader) {
		log.Warnf("Loader %s was already added, skipping...", loader)
		return
	}
	s.loaders = append(s.loaders, loader)
}

// getChecks takes a check configuration and returns a slice of Check instances
// along with any error it might happen during the process
func (s *CheckScheduler) getChecks(config integration.Config, includeShadowChecks bool) ([]check.Check, error) {
	checks := []check.Check{}
	numLoaders := len(s.loaders)
	var shadowCandidates map[int]shadowCandidate
	if includeShadowChecks {
		shadowCandidates = shadowCandidatesByInstance(config)
	}

	initConfig := commonInitConfig{}
	err := yaml.Unmarshal(config.InitConfig, &initConfig)
	if err != nil {
		return nil, err
	}
	selectedLoader := initConfig.LoaderName

	for instanceIndex, instance := range config.Instances {
		if check.IsJMXInstance(config.Name, instance, config.InitConfig) {
			log.Debugf("skip loading jmx check '%s', it is handled elsewhere", config.Name)
			continue
		}

		selectedInstanceLoader := selectedLoader
		instanceConfig := commonInstanceConfig{}

		err := yaml.Unmarshal(instance, &instanceConfig)
		if err != nil {
			log.Warnf("Unable to parse instance config for check `%s`: %v", config.Name, instance)
			continue
		}

		if instanceConfig.LoaderName != "" {
			selectedInstanceLoader = instanceConfig.LoaderName
		}
		if selectedInstanceLoader != "" {
			log.Debugf("Loading check instance for check '%s' using loader %s (init_config loader: %s, instance loader: %s)", config.Name, selectedInstanceLoader, initConfig.LoaderName, instanceConfig.LoaderName)
		} else {
			log.Debugf("Loading check instance for check '%s' using default loaders", config.Name)
		}

		result := s.loadCheckInstance(s.senderManager, config, instance, instanceIndex, selectedInstanceLoader)

		if result.check != nil {
			log.Debugf("%v: successfully loaded check '%s'", result.loader, config.Name)
			s.applyInfraTagger(s.senderManager, config.Name, result.check.ID())
			checks = append(checks, result.check)
			if includeShadowChecks {
				if candidate, found := shadowCandidates[instanceIndex]; found {
					sourceCheckID := result.check.ID()
					shadowLoader, ok := s.shadowLoaderFor(result.loader)
					if !ok {
						log.Debugf("Skipping metric lookback shadow check %s: loader %s does not support shadow execution", check.ShadowID(sourceCheckID), result.loader.Name())
						continue
					}
					if shadowCheck, err := s.loadShadowCheck(candidate, shadowLoader, sourceCheckID); err != nil {
						log.Warnf("Unable to load metric lookback shadow check %s: %v", check.ShadowID(sourceCheckID), err)
					} else {
						checks = append(checks, shadowCheck)
					}
				}
			}
		}

		if len(result.loaderErrors) == numLoaders {
			var concatErr strings.Builder
			for loaderName, err := range result.loaderErrors {
				errMsg := err.Error()
				errorStats.setLoaderError(config.Name, loaderName, errMsg)

				concatErr.WriteString(loaderName)
				concatErr.WriteString(": ")
				concatErr.WriteString(errMsg)
				concatErr.WriteString("; ")
			}
			log.Errorf("Unable to load a check from instance of config '%s': %s", config.Name, concatErr.String())
		} else {
			errorStats.removeLoaderErrors(config.Name)
		}
	}

	return checks, nil
}

func (s *CheckScheduler) shadowLoaderFor(loader check.Loader) (check.Loader, bool) {
	switch loader.Name() {
	case corecheckLoader.GoCheckLoaderName:
		if s.shadowCoreLoader != nil {
			return s.shadowCoreLoader, true
		}
		shadowLoader, err := corecheckLoader.NewGoCheckLoader(corecheckLoader.WithLoadMode(corecheckLoader.ShadowLoadMode))
		if err != nil {
			log.Debugf("Unable to create metric lookback shadow loader for %s: %v", loader.Name(), err)
			return nil, false
		}
		s.shadowCoreLoader = shadowLoader
		return shadowLoader, true
	case "python":
		return loader, true
	default:
		return nil, false
	}
}

func (s *CheckScheduler) loadCheckInstance(senderManager sender.SenderManager, config integration.Config, instance integration.Data, instanceIndex int, selectedInstanceLoader string) loadInstanceResult {
	result := loadInstanceResult{loaderErrors: make(map[string]error, len(s.loaders))}
	for _, loader := range s.loaders {
		// the loader is skipped if the loader name is set and does not match
		if (selectedInstanceLoader != "") && (selectedInstanceLoader != loader.Name()) {
			log.Debugf("Loader name %v does not match, skip loader %v for check %v", selectedInstanceLoader, loader.Name(), config.Name)
			continue
		}
		c, err := loader.Load(senderManager, config, instance, instanceIndex)
		if err == nil {
			result.check = c
			result.loader = loader
			return result
		}
		result.loaderErrors[fmt.Sprintf("%v", loader)] = err
	}
	return result
}

func (s *CheckScheduler) applyInfraTagger(senderManager sender.SenderManager, checkName string, checkID checkid.ID) {
	if s.infraTagger == nil || !s.infraTagger.IsCheckEligible(checkName) {
		return
	}
	chkSender, err := senderManager.GetSender(checkID)
	if err != nil {
		log.Debugf("infra mode tags: skipping %s (%s): %v", checkName, checkID, err)
		return
	}
	chkSender.SetInfraTagger(s.infraTagger)
}

// GetChecksByNameForConfigs returns checks matching name for passed in configs
func GetChecksByNameForConfigs(checkName string, configs []integration.Config) []check.Check {
	var checks []check.Check
	if checkScheduler == nil {
		return checks
	}
	// try to also match `FooCheck` if `foo` was passed
	titled := cases.Title(language.English, cases.NoLower).String(checkName)
	titleCheck := fmt.Sprintf("%s%s", titled, "Check")

	for _, c := range checkScheduler.GetChecksFromConfigs(configs, false) {
		if checkName == c.String() || titleCheck == c.String() {
			checks = append(checks, c)
		}
	}
	return checks
}

// GetChecksFromConfigs loads checks for callers outside Autodiscovery and applies
// metrics exclusions. With populateCache, it also loads and tracks shadow checks.
func (s *CheckScheduler) GetChecksFromConfigs(configs []integration.Config, populateCache bool) []check.Check {
	included := make([]integration.Config, 0, len(configs))
	for _, config := range configs {
		if config.HasFilter(filter.MetricsFilter) {
			log.Debugf("Config %s is filtered out for metrics collection, ignoring it", config.Name)
			continue
		}
		included = append(included, config)
	}
	s.m.Lock()
	defer s.m.Unlock()

	return s.getChecksFromConfigsLocked(included, populateCache)
}

func (s *CheckScheduler) getChecksFromConfigsLocked(configs []integration.Config, populateCache bool) []check.Check {
	var allChecks []check.Check
	for _, config := range configs {
		if !config.IsCheckConfig() {
			// skip non check configs.
			continue
		}
		configDigest := config.Digest()
		checks, err := s.getChecks(config, populateCache)
		if err != nil {
			log.Errorf("Unable to load the check: %v", err)
			continue
		}
		for _, c := range checks {
			allChecks = append(allChecks, c)
			if populateCache && !slices.Contains(s.configToChecks[configDigest], c.ID()) {
				// store the checks we schedule for this config locally
				s.configToChecks[configDigest] = append(s.configToChecks[configDigest], c.ID())
			}
		}
	}

	return allChecks
}

// GetLoaderErrors returns the check loader errors
func GetLoaderErrors() map[string]map[string]string {
	return errorStats.getLoaderErrors()
}
