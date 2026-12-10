// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package autodiscoveryimpl

import (
	"errors"
	"fmt"
	"maps"
	"sync"

	healthplatformpayload "github.com/DataDog/agent-payload/v5/healthplatform"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/configresolver"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/discoverer"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/listeners"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/names"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/types"
	actelemetry "github.com/DataDog/datadog-agent/comp/core/autodiscovery/telemetry"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/ad-misconfiguration"
	healthplatformdef "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// configManager implements the logic of handling additions and removals of
// configs (which may or may not be templates) and services, and reconciling
// those together to resolve templates. It also publishes the resulting
// scheduling changes to the scheduler controller.
//
// This type is threadsafe. Mutations and publication are serialized under the
// same mutex; scheduler callbacks run asynchronously.
type configManager interface {
	// processNewService handles a new service
	processNewService(svc listeners.Service)

	// processDelService handles removal of a service, unscheduling any configs
	// that had been resolved for it.
	processDelService(svc listeners.Service)

	// processUpdatedService replaces old with svc and publishes the resulting
	// changes as one batch.
	processUpdatedService(old, svc listeners.Service)

	// processNewConfig handles a new config
	processNewConfig(config integration.Config)

	// processDelConfigs handles removal of a config, unscheduling the config
	// itself or, if it is a template, any configs resolved from it.  Note that
	// this applies to a slice of configs, where the other methods in this
	// interface apply to only one config.
	processDelConfigs(configs []integration.Config)

	// mapOverLoadedConfigs calls the given function with a map of all
	// loaded configs (those which have been scheduled but not unscheduled).
	// The call is made with the manager's lock held, so callers should perform
	// minimal work within f.
	mapOverLoadedConfigs(func(map[string]integration.Config))

	// getActiveConfigs returns the currently active configs
	getActiveConfigs() map[string]integration.Config

	// getActiveServices returns the currently active services
	getActiveServices() map[string]listeners.Service

	// start spins up background discovery worker.
	start()

	// stop tears down background discovery worker.
	stop()
}

// serviceAndADIDs bundles a service and its associated AD identifiers.
type serviceAndADIDs struct {
	svc   listeners.Service
	adIDs []string
}

// reconcilingConfigManager implements the a config manager that reconciles
// services and templates to generate the scheduled configs.
type reconcilingConfigManager struct {
	// updates to this data structure work from the top down:
	//
	//  1. update orctiveConfigs / activeServices
	//  2. update templatesByADID or servicesByADID to match
	//  3. update serviceResolutions, generating changes (see reconcileService)
	//  4. update scheduledConfigs
	//
	// For non-template configs, only steps 1 and 4 are required.

	// m synchronizes all operations on this struct.
	m sync.Mutex

	// publish is called with m held, after each mutation. It must only enqueue
	// scheduler work and must not call back into the manager. It must not be nil.
	publish func(integration.ConfigChanges, map[checkid.ID]checkid.ID)

	// activeConfigs contains an entry for each config from the config
	// providers, keyed by its digest.  This is the "base truth" of configs --
	// the set of new configs processed net deleted configs.
	activeConfigs map[string]integration.Config

	// activeServices contains an entry for each service from the listeners,
	// keyed by its serviceID and with its AD identifiers stored separately.
	// This is the "base truth" of services -- the set of new services
	// processed net deleted services.
	activeServices map[string]serviceAndADIDs

	// templatesByADID catalogs digests for all templates, indexed by their AD
	// identifiers.  It is an index to activeConfigs.
	templatesByADID multimap

	// servicesByADID catalogs serviceIDs for all services, indexed by their AD
	// identifiers.  It is an index to activeServices.
	servicesByADID multimap

	// serviceResolutions maps a serviceID to the resolutions performed for
	// that service: serviceID -> template digest -> resolved config digest.
	serviceResolutions map[string]map[string]string

	// scheduledConfigs contains an entry for each scheduled config, keyed
	// by its digest.  This is a mix of resolved templates and non-template
	// configs. Published ConfigChanges correspond exactly to changes in this map.
	scheduledConfigs map[string]integration.Config

	// nonTemplateResolutions maps raw non-template config digests to the exact
	// resolved config digest currently present in scheduledConfigs.
	nonTemplateResolutions map[string]string

	// staticConfigIndex is a shared name set published to listeners so they
	// can deduplicate templates against static configs (see ProcessService).
	// It also tracks the namespace root (see listeners.NamespaceRoot) of every
	// scheduled static openmetrics/prometheus config, so a configuration-
	// discovery template can be suppressed when a host-wide generic-scraper
	// config already claims its metric namespace (see filterTemplatesDiscovery).
	// May be nil; callers that don't need cross-listener dedup can omit it.
	staticConfigIndex *listeners.StaticConfigIndex

	secretResolver secrets.Component
	healthPlatform healthplatformdef.Component
	telemetryStore *actelemetry.Store

	discoveryState //nolint:unused
}

var _ configManager = &reconcilingConfigManager{}

// newReconcilingConfigManager creates a new, empty reconcilingConfigManager.
func newReconcilingConfigManager(secretResolver secrets.Component, healthPlatform healthplatformdef.Component, staticConfigIndex *listeners.StaticConfigIndex, disco discoverer.ConfigDiscoverer, telStore *actelemetry.Store, publish func(integration.ConfigChanges, map[checkid.ID]checkid.ID)) configManager {
	cm := &reconcilingConfigManager{
		publish:                publish,
		activeConfigs:          map[string]integration.Config{},
		activeServices:         map[string]serviceAndADIDs{},
		templatesByADID:        newMultimap(),
		servicesByADID:         newMultimap(),
		serviceResolutions:     map[string]map[string]string{},
		scheduledConfigs:       map[string]integration.Config{},
		nonTemplateResolutions: map[string]string{},
		staticConfigIndex:      staticConfigIndex,
		secretResolver:         secretResolver,
		healthPlatform:         healthPlatform,
		telemetryStore:         telStore,
	}
	initDiscoveryWorker(cm, disco)
	return cm
}

// processNewService implements configManager#processNewService.
func (cm *reconcilingConfigManager) processNewService(svc listeners.Service) {
	cm.m.Lock()
	defer cm.m.Unlock()

	cm.publish(cm.addService(svc), nil)
}

// processDelService implements configManager#processDelService.
func (cm *reconcilingConfigManager) processDelService(svc listeners.Service) {
	cm.m.Lock()
	defer cm.m.Unlock()

	cm.publish(cm.removeService(svc), nil)
}

// processUpdatedService implements configManager#processUpdatedService.
func (cm *reconcilingConfigManager) processUpdatedService(old, svc listeners.Service) {
	cm.m.Lock()
	defer cm.m.Unlock()

	// The schedulers key configs by a digest that leaves out the exclusion
	// flags, so one batch that only flips them would be dropped as a no-op.
	// Publish the change like a service that was removed and added again,
	// which the schedulers can still coalesce: an exclusion change needs
	// scheduler support to reliably take effect.
	if exclusionChanged(old, svc) {
		cm.publish(cm.removeService(old), nil)
		cm.publish(cm.addService(svc), nil)
		return
	}

	changes := cm.removeService(old)
	changes.Merge(cm.addService(svc))
	cm.publish(changes, nil)
}

func exclusionChanged(old, svc listeners.Service) bool {
	return old.HasFilter(workloadfilter.MetricsFilter) != svc.HasFilter(workloadfilter.MetricsFilter) ||
		old.HasFilter(workloadfilter.LogsFilter) != svc.HasFilter(workloadfilter.LogsFilter)
}

// addService tracks a new service and returns the resulting changes. It must
// be called with cm.m held.
func (cm *reconcilingConfigManager) addService(svc listeners.Service) integration.ConfigChanges {
	svcID := svc.GetServiceID()
	if _, found := cm.activeServices[svcID]; found {
		log.Debugf("Service %s is already tracked by autodiscovery", svcID)
		return integration.ConfigChanges{}
	}

	adIdentifiers := svc.GetADIdentifiers()

	// Execute the steps outlined in the comment on reconcilingConfigManager:
	//
	//  1. update orctiveConfigs / activeServices
	cm.activeServices[svcID] = serviceAndADIDs{
		svc:   svc,
		adIDs: adIdentifiers,
	}

	//  2. update templatesByADID or servicesByADID to match
	for _, adID := range adIdentifiers {
		cm.servicesByADID.insert(adID, svcID)
	}

	//  3. update serviceResolutions, generating changes
	changes := cm.reconcileService(svcID)

	//  4. update scheduledConfigs
	return cm.applyChanges(changes)
}

// removeService stops tracking a service and returns the resulting changes. It
// must be called with cm.m held.
func (cm *reconcilingConfigManager) removeService(svc listeners.Service) integration.ConfigChanges {
	svcID := svc.GetServiceID()
	svcAndADIDs, found := cm.activeServices[svcID]
	if !found {
		log.Debugf("Service %s is not tracked by autodiscovery", svcID)
		return integration.ConfigChanges{}
	}

	// Execute the steps outlined in the comment on reconcilingConfigManager:
	//
	//  1. update activeConfigs or activeServices
	delete(cm.activeServices, svcID)

	//  2. update templatesByADID or servicesByADID to match
	for _, adID := range svcAndADIDs.adIDs {
		cm.servicesByADID.remove(adID, svcID)
		// No explicit cancellation of in-flight discovery probes needed.
		// When they dequeue, ServiceLookup fails and aborts the disocvery.
	}

	//  3. update serviceResolutions, generating changes
	changes := cm.reconcileService(svcID)

	//  4. update scheduledConfigs
	return cm.applyChanges(changes)
}

// processNewConfig implements configManager#processNewConfig.
func (cm *reconcilingConfigManager) processNewConfig(config integration.Config) {
	cm.m.Lock()
	defer cm.m.Unlock()

	changedIDsOfSecretsWithConfigs := make(map[checkid.ID]checkid.ID)

	digest := config.Digest()
	if _, found := cm.activeConfigs[digest]; found {
		log.Debugf("Config %s (digest %s) is already tracked by autodiscovery", config.Name, config.Digest())
		cm.publish(integration.ConfigChanges{}, changedIDsOfSecretsWithConfigs)
		return
	}

	// Execute the steps outlined in the comment on reconcilingConfigManager:
	//
	//  1. update activeConfigs / activeServices
	cm.activeConfigs[digest] = config

	var changes integration.ConfigChanges
	if config.IsTemplate() {
		//  2. update templatesByADID or servicesByADID to match
		matchingServices := map[string]struct{}{}
		for _, adID := range config.ADIdentifiers {
			cm.templatesByADID.insert(adID, digest)
			for _, svcID := range cm.servicesByADID.get(adID) {
				matchingServices[svcID] = struct{}{}
			}
		}
		//  3. update serviceResolutions, generating changes
		for svcID := range matchingServices {
			changes.Merge(cm.reconcileService(svcID))
		}
	} else {
		// Secrets always need to be resolved (done in reconcileService if template)
		decryptedConfig, err := decryptConfig(config, cm.secretResolver, digest)
		if err != nil {
			if len(decryptedConfig.Instances) == 0 {
				log.Errorf("Unable to resolve secrets for config '%s', dropping check configuration, err: %s", config.Name, err.Error())
				cm.publish(cm.applyChanges(changes), changedIDsOfSecretsWithConfigs)
				return
			}
			log.Warnf("Unable to resolve secrets for some instances of config '%s', dropping instances that failed to decrypt, err: %s", config.Name, err.Error())
		}
		// Instances of the decrypted config change their ID when secrets are
		// resolved.
		// We're only interested in cluster checks because the change of ID only
		// causes issues when there is a mismatch between the ID seen by the
		// Cluster Agent when it does not decrypt secrets (config option
		// secret_backend_skip_checks set to true) and the Runner when it
		// decrypts secrets.
		if config.Provider == names.ClusterChecks {
			changedIDsOfSecretsWithConfigs = changedCheckIDs(config, decryptedConfig)
		}

		changes.ScheduleConfig(decryptedConfig)
		cm.nonTemplateResolutions[digest] = decryptedConfig.Digest()

		// Publish to the cross-listener index so that subsequently
		// reconciled services (e.g. ProcessService) can deduplicate
		// templates against this static config (must have instances).
		//
		// TODO: re-reconcile already-resolved services whose templates of
		// this name would now be deduplicated. Without this, a static
		// config that arrives after a dynamic process discovery leaves the
		// duplicate scheduled until something else perturbs the service.
		if len(decryptedConfig.Instances) > 0 {
			cm.addStaticConfigIndex(decryptedConfig)
		}
	}

	//  4. update scheduledConfigs
	cm.publish(cm.applyChanges(changes), changedIDsOfSecretsWithConfigs)
}

// processDelConfigs implements configManager#processDelConfigs.
func (cm *reconcilingConfigManager) processDelConfigs(configs []integration.Config) {
	cm.m.Lock()
	defer cm.m.Unlock()

	var allChanges integration.ConfigChanges
	// Services matching any removed template. They are reconciled once, after
	// every template of the batch is removed: reconciling a service against a
	// partially removed batch can schedule a config that a later removal of
	// the same batch unschedules (e.g. container_collect_all replacing an
	// annotation logs config that was just removed, until its own template is
	// removed too). The scheduler controller lets a schedule in a batch
	// override an unschedule of the same config, so that config would stay
	// scheduled while the config manager no longer tracks it, and never
	// unschedules it.
	matchingServices := map[string]struct{}{}
	for _, config := range configs {
		digest := config.Digest()
		if _, found := cm.activeConfigs[digest]; !found {
			log.Debugf("Config %v is not tracked by autodiscovery", config.Name)
			continue
		}

		// Execute the steps outlined in the comment on reconcilingConfigManager:
		//
		//  1. update activeConfigs / activeServices
		delete(cm.activeConfigs, digest)
		// Remove all resolved secrets for this config
		cm.secretResolver.RemoveOrigin(digest)

		var changes integration.ConfigChanges
		if config.IsTemplate() {
			//  2. update templatesByADID or servicesByADID to match
			for _, adID := range config.ADIdentifiers {
				cm.templatesByADID.remove(adID, digest)
				for _, svcID := range cm.servicesByADID.get(adID) {
					matchingServices[svcID] = struct{}{}
				}
			}
		} else if resolvedDigest, found := cm.nonTemplateResolutions[digest]; found {
			// Prefer the exact resolved config that was scheduled earlier.  If
			// secret resolution is currently failing, recomputing it here can
			// produce a different digest and leave the old check scheduled.
			delete(cm.nonTemplateResolutions, digest)
			if resolvedConfig, ok := cm.scheduledConfigs[resolvedDigest]; ok {
				changes.UnscheduleConfig(resolvedConfig)
				if len(resolvedConfig.Instances) > 0 {
					cm.removeStaticConfigIndex(resolvedConfig)
				}
			}
		}

		//  4. update scheduledConfigs
		allChanges.Merge(cm.applyChanges(changes))
	}

	//  3. update serviceResolutions, generating changes
	var changes integration.ConfigChanges
	for svcID := range matchingServices {
		changes.Merge(cm.reconcileService(svcID))
	}
	//  4. update scheduledConfigs
	allChanges.Merge(cm.applyChanges(changes))

	cm.publish(allChanges, nil)
}

// mapOverLoadedConfigs implements configManager#mapOverLoadedConfigs.
func (cm *reconcilingConfigManager) mapOverLoadedConfigs(f func(map[string]integration.Config)) {
	cm.m.Lock()
	defer cm.m.Unlock()
	f(cm.scheduledConfigs)
}

func (cm *reconcilingConfigManager) getActiveConfigs() map[string]integration.Config {
	cm.m.Lock()
	defer cm.m.Unlock()

	res := make(map[string]integration.Config, len(cm.activeConfigs))
	maps.Copy(res, cm.activeConfigs)
	return res
}

func (cm *reconcilingConfigManager) getActiveServices() map[string]listeners.Service {
	cm.m.Lock()
	defer cm.m.Unlock()

	res := make(map[string]listeners.Service, len(cm.activeServices))
	for k, v := range cm.activeServices {
		res[k] = v.svc
	}
	return res
}

// expectedFilteredTemplatesLocked returns the templates currently expected to
// be resolved for svcID: every active template digest indexed under one of
// the service's AD identifiers, after running the service's FilterTemplates
// over them. Returns an empty map if the service is not currently active.
//
// This is the exact computation reconcileService uses to decide what should
// be scheduled. It's also used to re-validate a configuration-discovery
// template against live filtering state immediately before applying an
// asynchronous probe result (see applyDiscoveredConfigsLocked in
// configmgr_discovery.go): a probe can take multiple retry cycles to
// complete, and its result is applied directly from the worker callback,
// bypassing reconcileService entirely — so without this re-check, a
// conflicting sibling/static/generic-integration config that appears after
// the probe was enqueued would have no effect on an already in-flight probe.
//
// This method must be called with cm.m locked.
func (cm *reconcilingConfigManager) expectedFilteredTemplatesLocked(svcID string) map[string]integration.Config {
	// note that this method can be called in a case where svcID is not in the
	// activeServices: this occurs when the service is removed.
	svcAndADIDs := cm.activeServices[svcID]

	templates := map[string]integration.Config{}
	for _, adID := range svcAndADIDs.adIDs {
		for _, digest := range cm.templatesByADID.get(adID) {
			templates[digest] = cm.activeConfigs[digest]
		}
	}

	// allow the service to filter those templates, unless we are removing
	// the service, in which case no resolutions are expected.
	if svcAndADIDs.svc != nil {
		// Warning: this must be called with the configs stored in cm.activeConfigs
		// which contain the compiled matchingPrograms for the config template.
		svcAndADIDs.svc.FilterTemplates(templates)
	}
	return templates
}

// reconcileService calculates the current set of resolved templates for the
// given service and calculates the difference from what is currently recorded
// in cm.serviceResolutions.  It updates cm.serviceResolutions and returns the
// changes.
//
// This method must be called with cm.m locked.
func (cm *reconcilingConfigManager) reconcileService(svcID string) integration.ConfigChanges {
	var changes integration.ConfigChanges

	// note that this method can be called in a case where svcID is not in the
	// activeServices: this occurs when the service is removed.
	svc := cm.activeServices[svcID].svc // nil if the service is not defined

	// get the existing resolutions for this service
	existingResolutions, found := cm.serviceResolutions[svcID]
	if !found {
		existingResolutions = map[string]string{}
	}

	// determine the matching, filtered templates.  If the service has been
	// removed, this is empty.
	expectedResolutions := cm.expectedFilteredTemplatesLocked(svcID)

	// compare existing to expected, generating changes and modifying
	// existingResolutions in-place
	for templateDigest, resolvedDigest := range existingResolutions {
		if _, found = expectedResolutions[templateDigest]; !found {
			changes.UnscheduleConfig(cm.scheduledConfigs[resolvedDigest])
			delete(existingResolutions, templateDigest)
			// Clear any health issue for this template+service pair
			if tpl, ok := cm.activeConfigs[templateDigest]; ok {
				cm.clearTemplateResolutionFailureByID(tpl.Name, tpl.Digest(), svcID)
			}
		}
	}

	for digest, config := range expectedResolutions {
		if _, found := existingResolutions[digest]; !found {
			// at this point, there was at least one expected resolution, so
			// svc must not be nil.
			resolved, ok := cm.resolveTemplateForService(config, svc)
			if !ok {
				continue
			}
			changes.ScheduleConfig(resolved)
			existingResolutions[digest] = resolved.Digest()
		}
	}

	if len(existingResolutions) == 0 {
		delete(cm.serviceResolutions, svcID)
	} else {
		cm.serviceResolutions[svcID] = existingResolutions
	}

	return changes
}

// resolveTemplateForService resolves a template config for the given service,
// updating errorStats in the process. If the resolution fails or discovery is enabled,
// this method returns false.
func (cm *reconcilingConfigManager) resolveTemplateForService(tpl integration.Config, svc listeners.Service) (integration.Config, bool) {
	// Configuration Discovery is enabled on the integration template.
	// Do not resolve the template through the synchronous path.
	// Instead enqueue a discovery probe for the template and service pair.
	if tpl.Discovery != nil {
		cm.scheduleDiscovery(svc.GetServiceID(), tpl.Digest(), tpl.Name)
		return tpl, false
	}

	digest := tpl.Digest()
	config, err := configresolver.Resolve(tpl, svc)
	if err != nil {
		if errors.Is(err, configresolver.ErrServiceNotReady) {
			log.Debugf("autodiscovery: config for %s not resolved yet, service %s not ready", tpl.Name, svc.GetServiceID())
			return tpl, false
		}
		msg := fmt.Sprintf("error resolving template %s for service %s: %v", tpl.Name, svc.GetServiceID(), err)
		log.Errorf("autodiscovery: skipping config - %s", msg)
		errorStats.setResolveWarning(tpl.Name, msg)
		cm.reportTemplateResolutionFailure(tpl, svc, err)
		return tpl, false
	}
	resolvedConfig, err := decryptConfig(config, cm.secretResolver, digest)
	if err != nil {
		msg := fmt.Sprintf("error decrypting secrets in config %s for service %s: %v", config.Name, svc.GetServiceID(), err)
		errorStats.setResolveWarning(tpl.Name, msg)
		return config, false
	}
	errorStats.removeResolveWarnings(tpl.Name)
	cm.clearTemplateResolutionFailure(tpl, svc)
	return resolvedConfig, true
}

// reportTemplateResolutionFailure reports a template resolution failure to the health platform.
func (cm *reconcilingConfigManager) reportTemplateResolutionFailure(tpl integration.Config, svc listeners.Service, err error) {
	if cm.healthPlatform == nil {
		return
	}
	issueID := admisconfig.TemplateIssueID + ":" + tpl.Name + ":" + svc.GetServiceID() + ":" + tpl.Digest()
	context := map[string]string{
		"entityName":   tpl.Name + " (" + svc.GetServiceID() + ")",
		"errorMessage": err.Error(),
		"errorSource":  string(types.TemplateResolutionSource),
	}
	issue, buildErr := admisconfig.NewADTemplateIssue().BuildIssue(context)
	if buildErr != nil {
		issue = &healthplatformpayload.Issue{
			Id:        issueID,
			IssueName: admisconfig.TemplateIssueName,
			IssueType: admisconfig.TemplateIssueType,
			Title:     "Autodiscovery Misconfiguration on '" + tpl.Name + " (" + svc.GetServiceID() + ")'",
			Source:    admisconfig.Source,
		}
	} else {
		issue.Id = issueID
	}
	if reportErr := cm.healthPlatform.ReportIssue(issue); reportErr != nil {
		log.Debugf("Failed to report template resolution issue: %v", reportErr)
	}
}

// clearTemplateResolutionFailure clears a previously reported template resolution failure.
func (cm *reconcilingConfigManager) clearTemplateResolutionFailure(tpl integration.Config, svc listeners.Service) {
	if cm.healthPlatform == nil {
		return
	}
	issueID := admisconfig.TemplateIssueID + ":" + tpl.Name + ":" + svc.GetServiceID() + ":" + tpl.Digest()
	_ = cm.healthPlatform.ResolveIssue(issueID)
}

// clearTemplateResolutionFailureByID clears a health issue using string identifiers.
// Used in deletion paths where the service object may no longer be available.
func (cm *reconcilingConfigManager) clearTemplateResolutionFailureByID(tplName, tplDigest, svcID string) {
	if cm.healthPlatform == nil {
		return
	}
	issueID := admisconfig.TemplateIssueID + ":" + tplName + ":" + svcID + ":" + tplDigest
	_ = cm.healthPlatform.ResolveIssue(issueID)
}

func (cm *reconcilingConfigManager) addStaticConfigIndex(config integration.Config) {
	if cm.staticConfigIndex == nil {
		return
	}

	cm.staticConfigIndex.Add(config.Name)
	if listeners.IsGenericIntegrationCheckName(config.Name) {
		for _, root := range listeners.GenericIntegrationNamespaceRoots(config) {
			cm.staticConfigIndex.Add(root)
		}
	}
}

func (cm *reconcilingConfigManager) removeStaticConfigIndex(config integration.Config) {
	if cm.staticConfigIndex == nil {
		return
	}

	cm.staticConfigIndex.Remove(config.Name)
	if listeners.IsGenericIntegrationCheckName(config.Name) {
		for _, root := range listeners.GenericIntegrationNamespaceRoots(config) {
			cm.staticConfigIndex.Remove(root)
		}
	}
}

// applyChanges applies the given changes to cm.scheduledConfigs
//
// This method must be called with cm.m locked.
func (cm *reconcilingConfigManager) applyChanges(changes integration.ConfigChanges) integration.ConfigChanges {
	for _, cfg := range changes.Unschedule {
		digest := cfg.Digest()
		delete(cm.scheduledConfigs, digest)
	}
	for _, cfg := range changes.Schedule {
		digest := cfg.Digest()
		cm.scheduledConfigs[digest] = cfg
	}

	return changes
}

// changedCheckIDs returns a map with the config instance IDs that changed
// between the 2 given configs.
func changedCheckIDs(originalConfig integration.Config, newConfig integration.Config) map[checkid.ID]checkid.ID {
	res := make(map[checkid.ID]checkid.ID)

	if len(originalConfig.Instances) != len(newConfig.Instances) {
		log.Warn("Inconsistency detected. Original config and new one have a different number of instances")
		return res
	}

	for i := 0; i < len(newConfig.Instances); i++ {
		newID := checkid.BuildID(newConfig.Name, newConfig.FastDigest(), newConfig.Instances[i], newConfig.InitConfig)
		originalID := checkid.BuildID(originalConfig.Name, originalConfig.FastDigest(), originalConfig.Instances[i], originalConfig.InitConfig)
		if newID != originalID {
			res[newID] = originalID
		}
	}

	return res
}
