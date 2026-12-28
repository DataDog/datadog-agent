// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package queryactionsimpl

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	doqueryactions "github.com/DataDog/datadog-agent/comp/dataobs/queryactions/def"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/robfig/cron/v3"
	"go.yaml.in/yaml/v3"
)

var databaseIdentifierVariablePattern = regexp.MustCompile(`\$\$|\$\{[A-Za-z_][A-Za-z0-9_]*\}|\$[A-Za-z_][A-Za-z0-9_]*`)

const (
	postgresConfigIDPrefix = "do-"
	mysqlConfigIDPrefix    = "do-mysql-"
	mssqlConfigIDPrefix    = "do-mssql-"
	sapHANAConfigIDPrefix  = "do-hana-"
	oracleConfigIDPrefix   = "do-oracle-"

	mysqlPortFallback    = "0"
	postgresPortFallback = "5432"
)

// A "base config" is a supported DB integration.Config emitted by another provider that a DO
// query action matched against. A single base config can bundle several instances. Throughout
// this file, "base config" always refers to this original, provider-emitted config, as distinct
// from the DO check config or remainder config that this component derives from it.

// activeConfigEntry stores the scheduled DO check config alongside the base integration config it
// was derived from and the instance identity it targets, so reconcileBases can rebuild the set of
// integration instances that should keep running independently of any single DO config.
type activeConfigEntry struct {
	checkConfig   integration.Config
	baseCfg       *integration.Config    // the original matched integration config (full, all instances)
	matchInstance instanceConfigIdentity // exact source instance this DO config targets
}

// instanceConfigIdentity identifies the exact integration.Data entry selected from a base
// config. Endpoint-derived identities are not sufficient: two instances may share host and port
// while using different database_identifier templates or tags.
type instanceConfigIdentity [sha256.Size]byte

// managedBaseEntry tracks a base integration config that has at least one instance targeted by a
// DO query action. A DO query action only injects data_observability.queries into the targeted
// instance — every other field, and every other instance, is unchanged. But autodiscovery
// schedules whole configs (by digest), not single instances, so we cannot patch one instance in
// place: we unschedule the base config and schedule the targeted instance (with queries) plus a
// "remainder" config holding the base config's other instances verbatim. The original base config
// is retained here so it can be restored once no DO query action targets any of its instances.
type managedBaseEntry struct {
	original  integration.Config  // the full original base config, for restoration
	remainder *integration.Config // remainder config currently scheduled, or nil if none
}

// isSupportedIntegration reports whether name is a supported DB integration.
func isSupportedIntegration(name string) bool {
	return name == "mysql" || name == "postgres" || name == "sap_hana" || name == "sqlserver" || name == "oracle"
}

// integrationForConfigID maps the platform-specific prefixes assigned by the DO RC reconciler to
// Agent integration names. The specific prefixes must be checked before the legacy PostgreSQL
// prefix because they all begin with "do-".
func integrationForConfigID(configID string) (string, bool) {
	switch {
	case strings.HasPrefix(configID, mysqlConfigIDPrefix):
		return "mysql", true
	case strings.HasPrefix(configID, mssqlConfigIDPrefix):
		return "sqlserver", true
	case strings.HasPrefix(configID, sapHANAConfigIDPrefix):
		return "sap_hana", true
	case strings.HasPrefix(configID, oracleConfigIDPrefix):
		return "oracle", true
	case strings.HasPrefix(configID, postgresConfigIDPrefix):
		return "postgres", true
	default:
		return "", false
	}
}

// instanceHost returns the host/server field for an integration instance,
// handling the fact that SAP HANA uses "server" while other integrations use "host".
func instanceHost(instance map[string]any) string {
	if host, ok := instance["host"].(string); ok && host != "" {
		return host
	}
	server, _ := instance["server"].(string)
	return server
}

// azureSQLDatabase returns the database when the instance uses Azure SQL Database.
func azureSQLDatabase(instance map[string]any) (string, bool) {
	azure, ok := instance["azure"].(map[string]any)
	if !ok {
		return "", false
	}
	deploymentType, _ := azure["deployment_type"].(string)
	if deploymentType != "sql_database" {
		return "", false
	}
	database, _ := instance["database"].(string)
	return database, true
}

// instanceHasDOEnabled checks whether a parsed instance map has data_observability.enabled: true.
func instanceHasDOEnabled(instance map[string]any) bool {
	doSection, ok := instance["data_observability"].(map[string]any)
	if !ok {
		return false
	}
	enabled, _ := doSection["enabled"].(bool)
	return enabled
}

type rcUpdate struct {
	payload        DOQueryPayload
	remoteConfigID string
	queriesYAML    string
	err            error
}

func (c *component) decodeRCUpdates(updates map[string]state.RawConfig) map[string]rcUpdate {
	decoded := make(map[string]rcUpdate, len(updates))
	for path, rawConfig := range updates {
		var update rcUpdate
		update.err = json.Unmarshal(rawConfig.Config, &update.payload)
		if update.err == nil && update.payload.Kind == payloadKindTask {
			// One-off tasks share the DO_QUERY_ACTIONS product but have their own handler;
			// leave them untouched here so we neither error nor overwrite their apply status.
			continue
		}
		switch {
		case update.err != nil:
			c.log.Warnf("Failed to unmarshal DO_QUERY_ACTIONS config %s: %v", path, update.err)
		case update.payload.ConfigID == "":
			c.log.Errorf("DO query action config %s has empty config_id, skipping", path)
			update.err = errors.New("empty config_id")
		}
		update.remoteConfigID = rawConfig.Metadata.ID
		if update.remoteConfigID == "" {
			update.remoteConfigID = update.payload.ConfigID
		}
		decoded[path] = update
	}
	return decoded
}

func (c *component) applyLegacyRCUpdate(updates map[string]rcUpdate, applyStatus func(string, state.ApplyStatus)) integration.ConfigChanges {
	changes := integration.ConfigChanges{}
	seenConfigIDs := make(map[string]bool, len(updates))

	for path, update := range updates {
		if update.err != nil {
			applyStatus(path, state.ApplyStatus{State: state.ApplyStateError, Error: update.err.Error()})
			continue
		}
		payload := &update.payload
		configID := payload.ConfigID
		seenConfigIDs[configID] = true
		c.log.Debugf("Received DO query action config: %s (config_id: %s, queries: %d)", path, configID, len(payload.Queries))

		// Empty queries list signals all queries for this config should be removed
		if len(payload.Queries) == 0 {
			c.removeActiveConfig(configID, &changes)
			applyStatus(path, state.ApplyStatus{State: state.ApplyStateAcknowledged})
			continue
		}

		// Validate each query spec before paying the cost of finding the integration config.
		// On the first invalid query, reject the entire config — no partial scheduling.
		if err := validateQuerySpecs(payload.Queries); err != nil {
			c.log.Warnf("Invalid DO query spec in config %s: %v", configID, err)
			applyStatus(path, state.ApplyStatus{State: state.ApplyStateError, Error: err.Error()})
			continue
		}

		baseCfg, instance, matchInstance, err := c.resolveBaseConfig(configID, &payload.DBIdentifier, payload.Queries)
		if err != nil {
			c.log.Warnf("No matching integration config for %s: %v", configID, err)
			applyStatus(path, state.ApplyStatus{State: state.ApplyStateError, Error: err.Error()})
			c.removeActiveConfig(configID, &changes)
			continue
		}

		checkConfig, err := c.buildCheckConfig(payload, baseCfg, instance, update.remoteConfigID)
		if err != nil {
			c.log.Errorf("Failed to build check config for %s: %v", configID, err)
			applyStatus(path, state.ApplyStatus{State: state.ApplyStateError, Error: err.Error()})
			c.removeActiveConfig(configID, &changes)
			continue
		}

		// Remove previous DO config version if this config_id was already active.
		c.removeActiveConfig(configID, &changes)

		c.activeConfigsMu.Lock()
		c.activeConfigs[configID] = activeConfigEntry{
			checkConfig:   checkConfig,
			baseCfg:       baseCfg,
			matchInstance: matchInstance,
		}
		c.activeConfigsMu.Unlock()
		changes.Schedule = append(changes.Schedule, checkConfig)
		c.log.Infof("Scheduled Data Observability query action check: %s (%d queries)", configID, len(payload.Queries))
		applyStatus(path, state.ApplyStatus{State: state.ApplyStateAcknowledged})
	}

	// Reconcile: unschedule previously active configs absent from this snapshot
	c.activeConfigsMu.Lock()
	var toUnschedule []string
	for configID := range c.activeConfigs {
		if !seenConfigIDs[configID] {
			toUnschedule = append(toUnschedule, configID)
		}
	}
	c.activeConfigsMu.Unlock()

	for _, configID := range toUnschedule {
		c.log.Infof("Config %s absent from RC snapshot, disabling", configID)
		c.removeActiveConfig(configID, &changes)
	}

	// Reconcile base integration configs: schedule remainder configs for partially-managed bases
	// and restore originals for bases no longer targeted by any DO config.
	c.reconcileBases(&changes)

	return changes
}

type oracleUpdate struct {
	intents  map[string]rcUpdate
	legacy   map[string]rcUpdate
	statuses map[string]state.ApplyStatus
}

type oracleInstanceKey struct {
	configDigest   uint64
	instanceDigest instanceConfigIdentity
}

type oraclePlanKey struct {
	instance    oracleInstanceKey
	configID    string
	queriesYAML string
}

type oraclePlanLifetime struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// oracleQueryActions observes the same resolved configs the check loader sees.
// Its scheduler callbacks must not call back into Autodiscovery.
type oracleQueryActions struct {
	component *component
	mu        sync.Mutex
	stopped   bool
	configs   map[uint64]integration.Config
	intents   map[string]rcUpdate
	plans     atomic.Pointer[map[oracleInstanceKey][]doqueryactions.OracleQueryPlan]
	lifetimes map[oraclePlanKey]oraclePlanLifetime
}

func (o *oracleQueryActions) Schedule(configs []integration.Config) {
	o.changeConfigs(configs, true)
}

func (o *oracleQueryActions) Unschedule(configs []integration.Config) {
	o.changeConfigs(configs, false)
}

func (o *oracleQueryActions) Stop() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.stopped = true
	o.configs = nil
	o.intents = nil
	o.publish(nil)
}

func (o *oracleQueryActions) ExclusionScopes() []workloadfilter.Scope {
	return []workloadfilter.Scope{workloadfilter.MetricsFilter}
}

func (o *oracleQueryActions) lookup(configDigest uint64, instanceDigest [32]byte) []doqueryactions.OracleQueryPlan {
	if plans := o.plans.Load(); plans != nil {
		return (*plans)[oracleInstanceKey{configDigest: configDigest, instanceDigest: instanceDigest}]
	}
	return nil
}

func (o *oracleQueryActions) publish(plans map[oracleInstanceKey][]doqueryactions.OracleQueryPlan) {
	lifetimes := make(map[oraclePlanKey]oraclePlanLifetime)
	for instance, entries := range plans {
		unique := entries[:0]
		for _, plan := range entries {
			key := oraclePlanKey{instance: instance, configID: plan.ConfigID, queriesYAML: plan.QueriesYAML}
			if _, duplicate := lifetimes[key]; duplicate {
				continue
			}
			lifetime, found := o.lifetimes[key]
			if !found {
				lifetime.ctx, lifetime.cancel = context.WithCancel(context.Background())
			}
			lifetimes[key] = lifetime
			plan.Context = lifetime.ctx
			unique = append(unique, plan)
		}
		clear(entries[len(unique):])
		plans[instance] = unique
	}
	for key, lifetime := range o.lifetimes {
		if _, kept := lifetimes[key]; !kept {
			lifetime.cancel()
		}
	}
	o.lifetimes = lifetimes
	o.plans.Store(&plans)
}

func (o *oracleQueryActions) changeConfigs(configs []integration.Config, schedule bool) {
	isOracleCheck := func(cfg integration.Config) bool { return cfg.Name == "oracle" && cfg.IsCheckConfig() }
	if !slices.ContainsFunc(configs, isOracleCheck) {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.stopped {
		return
	}
	for _, cfg := range configs {
		if !isOracleCheck(cfg) {
			continue
		}
		if schedule && !cfg.MetricsExcluded {
			o.configs[cfg.FastDigest()] = cfg
		} else {
			delete(o.configs, cfg.FastDigest())
		}
	}
	if len(o.intents) != 0 {
		candidates := oracleCandidates(o.configs)
		plans := o.component.oraclePlans(candidates, o.intents, nil)
		o.publish(plans)
	}
}

func (o *oracleQueryActions) hasEnabledConfig() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, cfg := range o.configs {
		for _, raw := range cfg.Instances {
			var instance map[string]any
			if yaml.Unmarshal(raw, &instance) == nil && instanceHasDOEnabled(instance) {
				return true
			}
		}
	}
	return false
}

func (o *oracleQueryActions) update(updates map[string]rcUpdate, legacyMatches map[string]unscopedLegacyMatch) oracleUpdate {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.stopped {
		return oracleUpdate{}
	}
	result, plans := o.component.prepareOracleRCUpdate(oracleCandidates(o.configs), o.intents, updates, legacyMatches)
	o.intents = result.intents
	o.publish(plans)
	return result
}

func retainedOracleIntents(previous, updates map[string]rcUpdate) map[string]rcUpdate {
	intents := make(map[string]rcUpdate, len(previous))
	for path, accepted := range previous {
		update, present := updates[path]
		if present && update.err == nil && update.payload.ConfigID == accepted.payload.ConfigID && len(update.payload.Queries) != 0 {
			intents[path] = accepted
		}
	}
	return intents
}

func (c *component) prepareOracleRCUpdate(candidates []baseCandidate, previous, updates map[string]rcUpdate, legacyMatches map[string]unscopedLegacyMatch) (oracleUpdate, map[oracleInstanceKey][]doqueryactions.OracleQueryPlan) {
	result := oracleUpdate{
		intents:  retainedOracleIntents(previous, updates),
		legacy:   make(map[string]rcUpdate),
		statuses: make(map[string]state.ApplyStatus),
	}
	matches := make(map[string]oraclePlanMatch, len(result.intents))
	previousIDs := make(map[string]rcUpdate, len(previous))
	for _, accepted := range previous {
		previousIDs[accepted.payload.ConfigID] = accepted
	}
	idCounts := make(map[string]int)
	for _, update := range updates {
		if update.err == nil {
			idCounts[update.payload.ConfigID]++
		}
	}

	for path, update := range updates {
		configID := update.payload.ConfigID
		expected, scoped := integrationForConfigID(configID)
		_, previousPath := previous[path]
		prior, previouslyOracle := previousIDs[configID]
		sameTarget := previouslyOracle && update.payload.DBIdentifier.Host == prior.payload.DBIdentifier.Host
		oracle := (update.err != nil && previousPath) || expected == "oracle" || sameTarget
		if !oracle && !scoped && update.err == nil {
			if len(update.payload.Queries) == 0 {
				oracle = previouslyOracle
			} else {
				oracle = c.unscopedTargetsOracle(update, candidates, legacyMatches[path], previouslyOracle)
			}
		}
		if !oracle {
			delete(result.intents, path)
			result.legacy[path] = update
			continue
		}

		err := update.err
		switch {
		case err != nil:
		case idCounts[configID] > 1:
			err = fmt.Errorf("duplicate Oracle query action config_id %q", configID)
		case len(update.payload.Queries) == 0:
			delete(result.intents, path)
		default:
			update.queriesYAML, err = encodeOracleQueries(update.payload.Queries)
			if err == nil {
				result.intents[path] = update
				match, matchErr := c.prepareOraclePlan(candidates, update)
				err = matchErr
				matches[path] = match
			}
		}
		status := state.ApplyStatus{State: state.ApplyStateAcknowledged}
		if err != nil {
			status = state.ApplyStatus{State: state.ApplyStateError, Error: err.Error()}
		}
		result.statuses[path] = status
	}

	return result, c.oraclePlans(candidates, result.intents, matches)
}

func oracleCandidates(configs map[uint64]integration.Config) []baseCandidate {
	candidates := make([]baseCandidate, 0, len(configs))
	for _, cfg := range configs {
		candidates = append(candidates, baseCandidate{config: cfg})
	}
	return candidates
}

type unscopedLegacyMatch struct {
	beforeOracle bool
	afterOracle  bool
}

func (c *component) matchUnscopedLegacy(update rcUpdate) unscopedLegacyMatch {
	payload := &update.payload
	if validateQuerySpecs(payload.Queries) != nil {
		return unscopedLegacyMatch{}
	}
	var beforeOracle, afterOracle []baseCandidate
	seenOracle := false
	for _, cfg := range c.baseConfigs(payload.ConfigID) {
		switch {
		case cfg.Name == "oracle":
			seenOracle = true
		case seenOracle:
			afterOracle = append(afterOracle, baseCandidate{config: cfg})
		default:
			beforeOracle = append(beforeOracle, baseCandidate{config: cfg})
		}
	}
	matches := func(candidates []baseCandidate) bool {
		match, _, _, err := c.matchBaseConfigs(candidates, "", &payload.DBIdentifier, payload.Queries)
		return match != nil || errors.Is(err, errAmbiguousSQLServerInstanceMatch)
	}
	if matches(beforeOracle) {
		return unscopedLegacyMatch{beforeOracle: true}
	}
	return unscopedLegacyMatch{afterOracle: matches(afterOracle)}
}

func (c *component) unscopedTargetsOracle(update rcUpdate, oracleBases []baseCandidate, legacy unscopedLegacyMatch, previouslyOracle bool) bool {
	payload := &update.payload
	if validateQuerySpecs(payload.Queries) != nil {
		return previouslyOracle
	}
	match, _, _, err := c.matchBaseConfigs(oracleBases, "oracle", &payload.DBIdentifier, payload.Queries)
	oracleMatches := match != nil || errors.Is(err, errAmbiguousOracleInstanceMatch)
	if oracleMatches && previouslyOracle {
		return true
	}
	if legacy.beforeOracle {
		return false
	}
	return oracleMatches || (previouslyOracle && !legacy.afterOracle)
}

func encodeOracleQueries(queries []QuerySpec) (string, error) {
	if err := validateQuerySpecs(queries); err != nil {
		return "", err
	}
	if err := validateOracleQueries(queries); err != nil {
		return "", err
	}
	encoded, err := yaml.Marshal(queryFields(queries))
	if err != nil {
		return "", fmt.Errorf("failed to marshal Oracle queries: %w", err)
	}
	return string(encoded), nil
}

type oraclePlanMatch struct {
	key  oracleInstanceKey
	plan doqueryactions.OracleQueryPlan
}

func (c *component) prepareOraclePlan(bases []baseCandidate, update rcUpdate) (oraclePlanMatch, error) {
	payload := &update.payload
	base, _, identity, err := c.matchBaseConfigs(bases, "oracle", &payload.DBIdentifier, payload.Queries)
	if err != nil {
		return oraclePlanMatch{}, err
	}
	return oraclePlanMatch{
		key:  oracleInstanceKey{configDigest: base.config.FastDigest(), instanceDigest: identity},
		plan: doqueryactions.OracleQueryPlan{ConfigID: update.remoteConfigID, QueriesYAML: update.queriesYAML},
	}, nil
}

func (c *component) oraclePlans(candidates []baseCandidate, intents map[string]rcUpdate, matches map[string]oraclePlanMatch) map[oracleInstanceKey][]doqueryactions.OracleQueryPlan {
	plans := make(map[oracleInstanceKey][]doqueryactions.OracleQueryPlan)
	for _, path := range slices.Sorted(maps.Keys(intents)) {
		selected, matched := matches[path]
		if !matched {
			var err error
			selected, err = c.prepareOraclePlan(candidates, intents[path])
			if err != nil {
				continue
			}
		}
		if selected.plan.ConfigID != "" {
			plans[selected.key] = append(plans[selected.key], selected.plan)
		}
	}
	return plans
}

// removeActiveConfig removes a DO config from activeConfigs and adds its check config to
// changes.Unschedule. It does NOT touch the base config — base-config lifecycle (restoring
// the original file-provider config or its remainder) is owned by reconcileBases, which runs
// after all activeConfigs mutations for an update. No-op if configID is not currently active.
func (c *component) removeActiveConfig(configID string, changes *integration.ConfigChanges) {
	c.activeConfigsMu.Lock()
	prev, existed := c.activeConfigs[configID]
	if existed {
		delete(c.activeConfigs, configID)
	}
	c.activeConfigsMu.Unlock()

	if !existed {
		return
	}

	changes.Unschedule = append(changes.Unschedule, prev.checkConfig)
}

// reconcileBases keeps file-provider integration instances that are NOT targeted by a DO query
// action scheduled, while preventing the targeted instances from running twice.
//
// Autodiscovery schedules whole integration.Configs (keyed by Digest), but a single
// file-provider config can bundle several instances. When a DO config targets one of them, we
// cannot simply unschedule the whole base config — that would drop the untargeted sibling
// instances. Instead, for each base config that currently has at least one active DO config, we
// unschedule the original and schedule a "remainder" config holding only the instances no DO
// config targets. Once no DO config targets a base config, the original is restored.
//
// The remainder is computed from the full set of active DO configs, so multiple DO configs
// targeting different instances of the same base config never cause an instance to be both kept
// in the remainder and run as a DO check (which would duplicate DBM collection).
func (c *component) reconcileBases(changes *integration.ConfigChanges) {
	c.activeConfigsMu.Lock()
	defer c.activeConfigsMu.Unlock()

	// Group the exact source instances targeted by active DO configs per base config digest.
	type baseGroup struct {
		original  integration.Config
		instances map[instanceConfigIdentity]bool
	}
	desired := make(map[string]*baseGroup)
	for _, entry := range c.activeConfigs {
		digest := entry.baseCfg.Digest()
		g := desired[digest]
		if g == nil {
			g = &baseGroup{original: *entry.baseCfg, instances: make(map[instanceConfigIdentity]bool)}
			desired[digest] = g
		}
		g.instances[entry.matchInstance] = true
	}

	// Newly-managed or changed bases.
	for digest, g := range desired {
		remainder := buildRemainder(&g.original, g.instances)
		managed, exists := c.managedBases[digest]
		if !exists {
			// First DO config to target this base: unschedule the original, schedule the remainder.
			changes.Unschedule = append(changes.Unschedule, g.original)
			if remainder != nil {
				changes.Schedule = append(changes.Schedule, *remainder)
			}
			c.managedBases[digest] = &managedBaseEntry{original: g.original, remainder: remainder}
			continue
		}
		// Already managed (original already unscheduled). Only touch the remainder if it changed,
		// to avoid needlessly restarting the untargeted instances.
		if sameConfig(managed.remainder, remainder) {
			continue
		}
		if managed.remainder != nil {
			changes.Unschedule = append(changes.Unschedule, *managed.remainder)
		}
		if remainder != nil {
			changes.Schedule = append(changes.Schedule, *remainder)
		}
		managed.remainder = remainder
	}

	// Bases no longer targeted by any DO config: unschedule the remainder, and restore the
	// original only if its originating provider still owns it (prevents resurrecting a
	// cluster-check or replaced provider config after rebalance/withdrawal, e.g. SDOS-8).
	for digest, managed := range c.managedBases {
		if _, ok := desired[digest]; ok {
			continue
		}
		if managed.remainder != nil {
			changes.Unschedule = append(changes.Unschedule, *managed.remainder)
		}
		delete(c.managedBases, digest)
		if c.providerStillOwnsBase(managed.original) {
			changes.Schedule = append(changes.Schedule, managed.original)
			c.log.Infof("Restored original integration config (digest %s); no Data Observability query actions target it", digest)
		} else {
			c.log.Infof("Skipped restoring integration config (digest %s, provider %q); originating provider no longer owns it", digest, managed.original.Provider)
		}
	}
}

// buildRemainder returns a copy of base containing only instances that were not selected by a DO
// config. It returns nil when every instance is DO-managed. Matching the exact source YAML entry
// preserves siblings even when they share an endpoint but render different database identifiers.
func buildRemainder(base *integration.Config, matchedInstances map[instanceConfigIdentity]bool) *integration.Config {
	kept := make([]integration.Data, 0, len(base.Instances))
	for _, instanceData := range base.Instances {
		if matchedInstances[identifyInstanceConfig(instanceData)] {
			continue
		}
		kept = append(kept, instanceData)
	}
	if len(kept) == 0 {
		return nil
	}
	remainder := *base
	remainder.Instances = kept
	return &remainder
}

func identifyInstanceConfig(instanceData integration.Data) instanceConfigIdentity {
	return sha256.Sum256(instanceData)
}

// sameConfig reports whether two optional configs are equivalent by autodiscovery digest.
func sameConfig(a, b *integration.Config) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Digest() == b.Digest()
}

var (
	errAmbiguousSQLServerInstanceMatch = errors.New("ambiguous SQL Server instance match")
	errAmbiguousOracleInstanceMatch    = errors.New("ambiguous Oracle instance match")
	errEmptyIdentifierHost             = errors.New("empty db_identifier.host")
)

// Prefer the previous base when an RC update still targets the same instance.
func (c *component) resolveBaseConfig(configID string, dbID *DBIdentifier, queries []QuerySpec) (*integration.Config, map[string]any, instanceConfigIdentity, error) {
	if dbID.Host == "" {
		return nil, nil, instanceConfigIdentity{}, errEmptyIdentifierHost
	}

	c.activeConfigsMu.Lock()
	existing, alreadyActive := c.activeConfigs[configID]
	c.activeConfigsMu.Unlock()

	expectedIntegration, scopedByConfigID := integrationForConfigID(configID)
	if alreadyActive && (!scopedByConfigID || existing.baseCfg.Name == expectedIntegration) && c.providerStillOwnsBase(*existing.baseCfg) {
		instance, identity, err := c.findMatchingInstance(existing.baseCfg, dbID, queries)
		if instance != nil {
			return existing.baseCfg, instance, identity, nil
		}
		if errors.Is(err, errAmbiguousSQLServerInstanceMatch) {
			return nil, nil, instanceConfigIdentity{}, err
		}
		if err != nil {
			c.log.Warnf("Stored base config for %s no longer parses cleanly, re-resolving: %v", configID, err)
		}
	}
	return c.findMatchingConfig(configID, dbID, queries)
}

// Autodiscovery replaces a managed original with its injected checks and remainder.
// Match new RC targets against the same full original as earlier targets.
func (c *component) baseConfigs(configID string) []integration.Config {
	configs := c.ac.GetUnresolvedConfigs()
	c.activeConfigsMu.Lock()
	defer c.activeConfigsMu.Unlock()
	bases := make([]integration.Config, 0, len(configs))
	replaced := make(map[string]bool)
	var previousDigest string
	if existing, ok := c.activeConfigs[configID]; ok {
		previousDigest = existing.baseCfg.Digest()
		if c.providerStillOwnsBase(*existing.baseCfg) {
			bases = append(bases, *existing.baseCfg)
		}
		replaced[previousDigest] = true
	}
	for digest, managed := range c.managedBases {
		if digest != previousDigest && c.providerStillOwnsBase(managed.original) {
			bases = append(bases, managed.original)
		}
		replaced[digest] = true
		if managed.remainder != nil {
			replaced[managed.remainder.Digest()] = true
		}
	}
	for _, cfg := range configs {
		if !isSupportedIntegration(cfg.Name) || cfg.Source == c.String() {
			continue
		}
		if len(replaced) == 0 || !replaced[cfg.Digest()] {
			bases = append(bases, cfg)
		}
	}
	return bases
}

// findMatchingConfig finds an enabled supported integration instance matching the identifier and
// queries. Production DO config IDs scope the search to their database integration; unscoped IDs
// retain the legacy search behavior for compatibility with manually constructed payloads.
func (c *component) findMatchingConfig(configID string, dbID *DBIdentifier, queries []QuerySpec) (*integration.Config, map[string]any, instanceConfigIdentity, error) {
	expectedIntegration, _ := integrationForConfigID(configID)
	bases := c.baseConfigs(configID)
	candidates := make([]baseCandidate, 0, len(bases))
	for _, cfg := range bases {
		if cfg.Name == "oracle" {
			continue
		}
		candidates = append(candidates, baseCandidate{config: cfg})
	}
	match, instance, identity, err := c.matchBaseConfigs(candidates, expectedIntegration, dbID, queries)
	if err != nil {
		return nil, nil, instanceConfigIdentity{}, err
	}
	return &match.config, instance, identity, nil
}

type baseCandidate struct {
	config integration.Config
}

func (c *component) matchBaseConfigs(candidates []baseCandidate, expectedIntegration string, dbID *DBIdentifier, queries []QuerySpec) (*baseCandidate, map[string]any, instanceConfigIdentity, error) {
	if dbID.Host == "" {
		return nil, nil, instanceConfigIdentity{}, errEmptyIdentifierHost
	}

	var lastParseErr error
	var matchedBase *baseCandidate
	var matchedInstance map[string]any
	var matchedIdentity instanceConfigIdentity

	for i := range candidates {
		candidate := &candidates[i]
		cfg := &candidate.config
		if expectedIntegration != "" && cfg.Name != expectedIntegration {
			continue
		}
		instance, identity, err := c.findMatchingInstance(cfg, dbID, queries)
		if errors.Is(err, errAmbiguousSQLServerInstanceMatch) || errors.Is(err, errAmbiguousOracleInstanceMatch) {
			return nil, nil, instanceConfigIdentity{}, err
		}
		if err != nil {
			lastParseErr = err
		}
		if instance != nil {
			if cfg.Name != "oracle" {
				return candidate, instance, identity, nil
			}
			if matchedBase != nil {
				return nil, nil, instanceConfigIdentity{}, fmt.Errorf("%w for identifier: type=%s, host=%s", errAmbiguousOracleInstanceMatch, dbID.Type, dbID.Host)
			}
			matchedBase, matchedInstance, matchedIdentity = candidate, instance, identity
			expectedIntegration = cfg.Name
		}
	}
	if matchedBase != nil {
		return matchedBase, matchedInstance, matchedIdentity, nil
	}
	if lastParseErr != nil {
		return nil, nil, instanceConfigIdentity{}, fmt.Errorf("no supported integration config found for identifier: type=%s, host=%s; at least one instance had a YAML parse error: %w", dbID.Type, dbID.Host, lastParseErr)
	}
	return nil, nil, instanceConfigIdentity{}, fmt.Errorf("no supported integration config found for identifier: type=%s, host=%s", dbID.Type, dbID.Host)
}

// findMatchingInstance rejects ambiguous SQL Server and Oracle endpoints.
func (c *component) findMatchingInstance(cfg *integration.Config, dbID *DBIdentifier, queries []QuerySpec) (map[string]any, instanceConfigIdentity, error) {
	var lastParseErr error
	var matchedInstance map[string]any
	var matchedIdentity instanceConfigIdentity
	for _, instanceData := range cfg.Instances {
		var instance map[string]any
		if err := yaml.Unmarshal(instanceData, &instance); err != nil {
			c.log.Warnf("Failed to unmarshal %s instance data for config %s, skipping: %v", cfg.Name, cfg.Name, err)
			lastParseErr = err
			continue
		}

		match := evaluateInstanceIdentifier(instance, *dbID, cfg.Name, queries)
		c.log.Debugf(
			"Evaluated DO query action database identifier: integration=%s instance_host=%q target=%q strategy=%s rendered_database_identifier=%q renderable=%t matched=%t",
			cfg.Name,
			instanceHost(instance),
			dbID.Host,
			match.strategy,
			match.renderedIdentifier,
			match.renderable,
			match.matched,
		)
		if !match.matched || !instanceHasDOEnabled(instance) {
			continue
		}
		if cfg.Name != "sqlserver" && cfg.Name != "oracle" {
			return instance, identifyInstanceConfig(instanceData), nil
		}
		if matchedInstance != nil {
			matchErr := errAmbiguousSQLServerInstanceMatch
			if cfg.Name == "oracle" {
				matchErr = errAmbiguousOracleInstanceMatch
			}
			return nil, instanceConfigIdentity{}, fmt.Errorf("%w for identifier: type=%s, host=%s", matchErr, dbID.Type, dbID.Host)
		}
		matchedInstance = instance
		matchedIdentity = identifyInstanceConfig(instanceData)
	}
	return matchedInstance, matchedIdentity, lastParseErr
}

// matchesIdentifier checks if a Postgres instance matches the given DB identifier. It uses the
// resolved database_instance value when configured and falls back to the literal host. Per-query
// dbname fields handle database routing.
func matchesIdentifier(instance map[string]any, dbID *DBIdentifier) bool {
	return instanceMatchesIdentifier(instance, *dbID, "postgres")
}

func instanceMatchesIdentifier(instance map[string]any, identifier DBIdentifier, integrationName string) bool {
	return evaluateInstanceIdentifier(instance, identifier, integrationName, nil).matched
}

type identifierMatchEvaluation struct {
	matched            bool
	strategy           string
	renderedIdentifier string
	renderable         bool
}

// evaluateInstanceIdentifier keeps each integration's identifier contract independent.
func evaluateInstanceIdentifier(instance map[string]any, identifier DBIdentifier, integrationName string, queries []QuerySpec) identifierMatchEvaluation {
	if identifier.Host == "" {
		return identifierMatchEvaluation{strategy: "empty_identifier"}
	}
	switch integrationName {
	case "mysql":
		return evaluateMySQLIdentifier(instance, identifier)
	case "postgres":
		return evaluatePostgresIdentifier(instance, identifier)
	case "sap_hana":
		return evaluateSapHanaIdentifier(instance, identifier.Host)
	case "sqlserver":
		return evaluateSQLServerIdentifier(instance, identifier.Host, queries)
	case "oracle":
		return evaluateOracleIdentifier(instance, identifier.Host)
	default:
		return identifierMatchEvaluation{strategy: "unsupported_integration"}
	}
}

func evaluateSQLServerIdentifier(instance map[string]any, targetHost string, queries []QuerySpec) identifierMatchEvaluation {
	match := evaluateEndpointIdentifier(instance, targetHost)
	if !match.matched {
		match.strategy = "sqlserver_endpoint"
		return match
	}
	database, isAzureSQLDatabase := azureSQLDatabase(instance)
	if !isAzureSQLDatabase {
		return match
	}
	match.strategy = "azure_sql_database"
	if len(queries) == 0 {
		match.matched = false
		return match
	}
	for _, query := range queries {
		if !strings.EqualFold(query.DBName, database) {
			match.matched = false
			return match
		}
	}
	return match
}

func evaluateMySQLIdentifier(instance map[string]any, identifier DBIdentifier) (match identifierMatchEvaluation) {
	if match = evaluateEndpointIdentifier(instance, identifier.Host); match.matched {
		return
	}

	match.renderedIdentifier, match.renderable = renderMySQLDatabaseIdentifierWithLookup(
		instance,
		identifier.AgentHostname,
		net.LookupHost,
	)
	match.matched = match.renderable && match.renderedIdentifier == identifier.Host
	match.strategy = "database_identifier"
	return
}

func evaluatePostgresIdentifier(instance map[string]any, identifier DBIdentifier) (match identifierMatchEvaluation) {
	if match = evaluateEndpointIdentifier(instance, identifier.Host); match.matched {
		return
	}

	match.renderedIdentifier, match.renderable = renderDatabaseIdentifierWithLookup(
		instance,
		identifier.AgentHostname,
		"$resolved_hostname",
		postgresPortFallback,
		nil,
		net.LookupHost,
	)
	match.matched = match.renderable && match.renderedIdentifier == identifier.Host
	match.strategy = "database_identifier"
	return
}

func evaluateSapHanaIdentifier(instance map[string]any, targetHost string) identifierMatchEvaluation {
	match := evaluateEndpointIdentifier(instance, targetHost)
	if !match.matched {
		match.strategy = "sap_hana_endpoint"
	}
	return match
}

func evaluateOracleIdentifier(instance map[string]any, targetHost string) identifierMatchEvaluation {
	connectionHost, ok := oracleConnectionHost(instance)
	return identifierMatchEvaluation{matched: ok && connectionHost == targetHost, strategy: "oracle_connection_host"}
}

// Match the connection_host emitted by Oracle's config.GetConnectData after NewCheckConfig
// normalizes server and port. That package requires the oracle build tag; this component does not.
func oracleConnectionHost(instance map[string]any) (string, bool) {
	if alias, _ := instance["tns_alias"].(string); alias != "" {
		return alias, true
	}
	server, _ := instance["server"].(string)
	parts := strings.Split(server, ":")
	server = parts[0]
	if server == "" {
		return "", false
	}
	port, ok := instancePort(instance)
	if !ok && instance["port"] != nil {
		return "", false
	}
	if port == 0 {
		port = 1521
		if len(parts) > 1 {
			var err error
			port, err = strconv.Atoi(parts[1])
			if err != nil {
				return "", false
			}
		}
	}
	if reportedHostname, _ := instance["reported_hostname"].(string); reportedHostname != "" {
		server = fmt.Sprintf("%s[%s]", server, reportedHostname)
	}
	connectionHost := server
	if port != 0 {
		connectionHost = fmt.Sprintf("%s:%d", server, port)
	}
	if service, _ := instance["service_name"].(string); service != "" {
		connectionHost += "/" + service
	}
	return connectionHost, true
}

// evaluateEndpointIdentifier contains only the host/port mechanics shared by database-specific
// evaluators. Template and query matching remain owned by each integration's evaluator.
func evaluateEndpointIdentifier(instance map[string]any, targetHost string) identifierMatchEvaluation {
	host := instanceHost(instance)
	if host == targetHost {
		return identifierMatchEvaluation{matched: true, strategy: "host"}
	}
	if port, ok := instancePort(instance); ok {
		if host+":"+strconv.Itoa(port) == targetHost {
			return identifierMatchEvaluation{matched: true, strategy: "host_port"}
		}
	}
	return identifierMatchEvaluation{}
}

// renderMySQLDatabaseIdentifierWithLookup supplies the variables exposed by the Python MySQL
// check. Its config key is "sock", while the database_identifier template variable is
// $mysql_sock; both $port and $mysql_sock are populated even when their config keys are absent.
func renderMySQLDatabaseIdentifierWithLookup(
	instance map[string]any,
	agentHostname string,
	lookupHost func(string) ([]string, error),
) (string, bool) {
	mysqlSock, _ := instance["sock"].(string)
	return renderDatabaseIdentifierWithLookup(
		instance,
		agentHostname,
		"$resolved_hostname",
		mysqlPortFallback,
		map[string]string{"mysql_sock": mysqlSock},
		lookupHost,
	)
}

// renderDatabaseIdentifierWithLookup renders a database_identifier template using the shared
// inputs exposed by the MySQL and Postgres checks. Unknown variables stay in the result, matching
// Python's safe_substitute.
func renderDatabaseIdentifierWithLookup(
	instance map[string]any,
	agentHostname, defaultTemplate string,
	portFallback string,
	integrationValues map[string]string,
	lookupHost func(string) ([]string, error),
) (string, bool) {
	template := defaultTemplate
	if configuredIdentifier, exists := instance["database_identifier"]; exists {
		databaseIdentifier, ok := configuredIdentifier.(map[string]any)
		if !ok {
			return "", false
		}
		if configuredTemplate, exists := databaseIdentifier["template"]; exists {
			var ok bool
			template, ok = configuredTemplate.(string)
			if !ok {
				return "", false
			}
		}
	}
	if template == "" {
		return "", false
	}

	values := templateTagValues(instance)
	for name, value := range integrationValues {
		values[name] = value
	}
	host := instanceHost(instance)
	values["host"] = host
	if port, ok := instancePort(instance); ok {
		values["port"] = strconv.Itoa(port)
	} else if _, configured := instance["port"]; !configured && portFallback != "" {
		values["port"] = portFallback
	}

	var resolvedHostname string
	if reportedHostname, ok := instance["reported_hostname"].(string); ok && reportedHostname != "" {
		resolvedHostname = reportedHostname
	} else {
		resolvedHostname = resolveDatabaseHostname(host, agentHostname, lookupHost)
	}
	values["resolved_hostname"] = resolvedHostname

	return safeSubstitute(template, values), true
}

// resolveDatabaseHostname mirrors the database checks' resolve_db_host behavior used to build
// $resolved_hostname. Besides local and socket hosts, the check reports the Agent hostname when
// the database host and Agent hostname resolve to the same IPv4 address.
func resolveDatabaseHostname(host, agentHostname string, lookupHost func(string) ([]string, error)) string {
	if strings.HasSuffix(host, ".local") {
		return host
	}
	if isLocalDBHost(host) {
		if agentHostname != "" {
			return agentHostname
		}
		return host
	}
	if agentHostname == "" {
		return host
	}

	hostAddresses, err := lookupHost(host)
	if err != nil {
		return host
	}
	agentAddresses, err := lookupHost(agentHostname)
	if err != nil {
		return host
	}
	hostIPv4, hostOK := firstIPv4Address(hostAddresses)
	agentIPv4, agentOK := firstIPv4Address(agentAddresses)
	if hostOK && agentOK && hostIPv4 == agentIPv4 {
		return agentHostname
	}
	return host
}

func firstIPv4Address(addresses []string) (string, bool) {
	for _, address := range addresses {
		if ip := net.ParseIP(address); ip != nil {
			if ipv4 := ip.To4(); ipv4 != nil {
				return ipv4.String(), true
			}
		}
	}
	return "", false
}

// templateTagValues exposes each key:value instance tag as a template variable. Duplicate keys
// are sorted and joined with commas, matching the database checks.
func templateTagValues(instance map[string]any) map[string]string {
	var tags []string
	switch configuredTags := instance["tags"].(type) {
	case []any:
		for _, configuredTag := range configuredTags {
			if tag, ok := configuredTag.(string); ok {
				tags = append(tags, tag)
			}
		}
	case []string:
		tags = append(tags, configuredTags...)
	}
	sort.Strings(tags)

	values := make(map[string]string)
	for _, tag := range tags {
		key, value, found := strings.Cut(tag, ":")
		if !found {
			continue
		}
		if previous, exists := values[key]; exists {
			values[key] = previous + "," + value
		} else {
			values[key] = value
		}
	}
	return values
}

// isLocalDBHost matches the local-address cases handled by the database checks' host resolver.
func isLocalDBHost(host string) bool {
	if host == "" || host == "localhost" || strings.HasPrefix(host, "/") {
		return true
	}
	if zoneIndex := strings.LastIndex(host, "%"); zoneIndex >= 0 {
		host = host[:zoneIndex]
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	return ip != nil && ip.IsLoopback()
}

// safeSubstitute implements Python string.Template's $name, ${name}, and $$ forms. Unknown
// variables remain unchanged, matching safe_substitute.
func safeSubstitute(template string, values map[string]string) string {
	return databaseIdentifierVariablePattern.ReplaceAllStringFunc(template, func(placeholder string) string {
		if placeholder == "$$" {
			return "$"
		}
		name := strings.TrimSuffix(strings.TrimPrefix(placeholder, "${"), "}")
		if name == placeholder {
			name = strings.TrimPrefix(placeholder, "$")
		}
		if value, ok := values[name]; ok {
			return value
		}
		return placeholder
	})
}

// instancePort returns the port number for an integration instance, if present.
func instancePort(instance map[string]any) (int, bool) {
	switch v := instance["port"].(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	case string:
		port, err := strconv.Atoi(v)
		return port, err == nil
	}
	return 0, false
}

// buildCheckConfig creates a check config with data_observability queries injected.
// It clones the full matched instance and adds the data_observability section.
// Returns an error if YAML serialization fails; callers must report ApplyStateError to RC.
func (c *component) buildCheckConfig(payload *DOQueryPayload, baseCfg *integration.Config, instance map[string]any, remoteConfigID string) (integration.Config, error) {
	instanceFields := maps.Clone(instance)
	instanceFields["data_observability"] = map[string]any{
		"enabled":             true,
		"collection_interval": 10,
		"config_id":           remoteConfigID,
		"queries":             queryFields(payload.Queries),
	}

	instanceYAML, err := yaml.Marshal(instanceFields)
	if err != nil {
		return integration.Config{}, fmt.Errorf("failed to marshal check instance: %w", err)
	}

	return integration.Config{
		Name:       baseCfg.Name,
		Source:     c.String(),
		Provider:   baseCfg.Provider,
		NodeName:   baseCfg.NodeName,
		InitConfig: baseCfg.InitConfig,
		Instances:  []integration.Data{instanceYAML},
	}, nil
}

func queryFields(specs []QuerySpec) []map[string]any {
	queries := make([]map[string]any, 0, len(specs))
	for _, q := range specs {
		// Force the query string to be emitted as a double-quoted scalar.
		// yaml.v3's default style selection picks a `|N` block scalar for multi-line
		// strings, which is unparseable when the source string mixes indentation
		// across lines (e.g. a SQL body with -- comment trailing at column 0). A
		// double-quoted scalar preserves the content byte-for-byte and parses
		// unambiguously on the receiving side.
		queryNode := &yaml.Node{Kind: yaml.ScalarNode, Style: yaml.DoubleQuotedStyle, Value: q.Query}
		qm := map[string]any{
			"dbname":        q.DBName,
			"monitor_id":    q.MonitorID,
			"type":          q.Type,
			"query":         queryNode,
			"query_timeout": int64(q.TimeoutSeconds) * 1000,
			"entity": map[string]any{
				"platform": q.Entity.Platform,
				"account":  q.Entity.Account,
				"database": q.Entity.Database,
				"schema":   q.Entity.Schema,
				"table":    q.Entity.Table,
			},
		}
		if q.CustomSQLSelectFields != nil {
			qm["custom_sql_select_fields"] = map[string]any{
				"metric_config_id": q.CustomSQLSelectFields.MetricConfigID,
				"entity_id":        q.CustomSQLSelectFields.EntityID,
			}
		}
		if q.IntervalSeconds > 0 {
			qm["interval_seconds"] = q.IntervalSeconds
		}
		if q.Schedule != "" {
			qm["schedule"] = q.Schedule
		}
		queries = append(queries, qm)
	}

	return queries
}

func validateQuerySpecs(queries []QuerySpec) error {
	for _, query := range queries {
		if err := validateQuerySpec(query); err != nil {
			return err
		}
	}
	return nil
}

// validateQuerySpec validates a QuerySpec before scheduling.
// A query is valid iff exactly one of the following holds:
//   - schedule is non-empty and is a valid 5-field standard cron expression.
//   - schedule is empty and interval_seconds > 0.
//
// When both fields are set (schedule non-empty and interval_seconds > 0), the cron
// schedule takes precedence downstream; the query is still accepted here as valid.
func validateQuerySpec(q QuerySpec) error {
	if q.Schedule != "" {
		if _, err := cron.ParseStandard(q.Schedule); err != nil {
			return fmt.Errorf("monitor_id %d: invalid cron schedule %q: %w", q.MonitorID, q.Schedule, err)
		}
		return nil
	}
	if q.IntervalSeconds <= 0 {
		return fmt.Errorf("monitor_id %d: interval_seconds must be > 0 when schedule is unset", q.MonitorID)
	}
	return nil
}

func validateOracleQueries(queries []QuerySpec) error {
	const maxSeconds = math.MaxInt64 / int64(time.Second)
	for _, q := range queries {
		switch {
		case strings.TrimSpace(q.DBName) == "":
			return fmt.Errorf("monitor_id %d: dbname is required", q.MonitorID)
		case strings.TrimSpace(q.Query) == "":
			return fmt.Errorf("monitor_id %d: query is required", q.MonitorID)
		case q.TimeoutSeconds <= 0 || int64(q.TimeoutSeconds) > maxSeconds:
			return fmt.Errorf("monitor_id %d: timeout_seconds must be a positive duration", q.MonitorID)
		case q.Schedule != "" && len(strings.Fields(q.Schedule)) != 5:
			return fmt.Errorf("monitor_id %d: schedule must be a five-field cron expression", q.MonitorID)
		case q.Schedule == "" && int64(q.IntervalSeconds) > maxSeconds:
			return fmt.Errorf("monitor_id %d: interval_seconds exceeds the maximum duration", q.MonitorID)
		}
	}
	return nil
}

// providerConfigOwnershipChecker is an optional read-only contract implemented by AutoConfig
// to check whether an originating collecting provider still owns a cached base config.
type providerConfigOwnershipChecker interface {
	HasProviderConfig(provider string, fastDigest uint64) (owned bool, known bool)
}

// providerStillOwnsBase reports whether cfg's originating provider still owns cfg.
// When provider ownership is not tracked (e.g. streaming providers or test mocks that do not
// implement providerConfigOwnershipChecker), it conservatively returns true.
func (c *component) providerStillOwnsBase(cfg integration.Config) bool {
	if cfg.Provider == "" {
		return true
	}
	checker, ok := c.ac.(providerConfigOwnershipChecker)
	if !ok {
		return true
	}
	owned, known := checker.HasProviderConfig(cfg.Provider, cfg.FastDigest())
	if !known {
		return true
	}
	return owned
}
