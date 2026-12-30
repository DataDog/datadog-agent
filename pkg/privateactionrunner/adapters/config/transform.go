// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package config

import (
	"fmt"
	"math"
	"os"
	"slices"
	"strings"

	statsdcomp "github.com/DataDog/datadog-agent/comp/dogstatsd/statsd/def"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/actions"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/httpdomain"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-go/v5/statsd"
	"k8s.io/apimachinery/pkg/util/sets"
)

// Validate checks the endpoint and reports configuration diagnostics at startup.
func Validate(config model.Reader) error {
	if config.GetInt32(par.TaskTimeoutSeconds) <= 0 {
		return fmt.Errorf("%s must be positive", par.TaskTimeoutSeconds)
	}
	if _, err := par.APIBaseURL(config, par.Site(config)); err != nil {
		return err
	}
	if err := par.ValidateGovSite(config); err != nil {
		return err
	}
	if _, err := managedScriptsMaxCacheBytes(config); err != nil {
		return err
	}
	if par.ShouldWarnAboutRCOverride(config) {
		log.Warn("PAR is enabled with remote_configuration.rc_dd_url set but private_action_runner.par_dd_url unset; the RC override does not change PAR routing. Set private_action_runner.par_dd_url explicitly if PAR requires custom routing.")
	}
	warnDomainAllowlist(config)
	rshellAllowedPaths(config)
	rshellAllowedCommands(config)
	rshellElevatableCommands(config)
	return nil
}

// managedScriptsMaxCacheBytes converts the configured MiB budget to bytes.
// Zero or negative values return 0, which disables eviction.
func managedScriptsMaxCacheBytes(config model.Reader) (int64, error) {
	const bytesPerMiB = int64(1 << 20)
	maxMiB := config.GetInt64(par.ManagedScriptsMaxCacheSizeMiB)
	if maxMiB <= 0 {
		return 0, nil
	}
	if maxMiB > math.MaxInt64/bytesPerMiB {
		return 0, fmt.Errorf("%s (%d MiB) overflows int64 bytes", par.ManagedScriptsMaxCacheSizeMiB, maxMiB)
	}
	return maxMiB * bytesPerMiB, nil
}

// domainAllowlist returns nil when domain_allowlist is unset: HTTP actions then use
// http_allowlist and other actions reach every domain. An explicit list, even
// empty, allows only matching domains and replaces http_allowlist.
func domainAllowlist(config model.Reader) []string {
	if !config.IsConfigured(par.DomainAllowlist) {
		return nil
	}
	patterns := []string{}
	for _, pattern := range config.GetStringSlice(par.DomainAllowlist) {
		pattern = strings.TrimSpace(pattern)
		if pattern != "" && httpdomain.ValidatePattern(pattern) == nil {
			patterns = append(patterns, pattern)
		}
	}
	return patterns
}

func warnDomainAllowlist(config model.Reader) {
	legacy := config.IsConfigured(par.HTTPAllowlist)
	if !config.IsConfigured(par.DomainAllowlist) {
		if legacy {
			log.Warnf("%s is deprecated, use %s instead", par.HTTPAllowlist, par.DomainAllowlist)
		}
		return
	}
	if legacy {
		log.Warnf("%s is ignored because %s is set", par.HTTPAllowlist, par.DomainAllowlist)
	}
	for _, pattern := range config.GetStringSlice(par.DomainAllowlist) {
		pattern = strings.TrimSpace(pattern)
		if pattern != "" && httpdomain.ValidatePattern(pattern) != nil {
			log.Warnf("ignoring %s entry %q: expected a hostname, an IP address, or a *.domain pattern", par.DomainAllowlist, pattern)
		}
	}
}

// MakeActionsAllowlist resolves configured, default, subsystem, and inherited actions.
func MakeActionsAllowlist(config model.Reader) ActionsAllowlist {
	actionFqns := slices.Clone(config.GetStringSlice(par.ActionsAllowlist))

	if config.GetBool(par.DefaultActionsEnabled) {
		if flavor.GetFlavor() == flavor.ClusterAgent {
			actionFqns = append(actionFqns, DefaultClusterAgentActionFQNs...)
		} else {
			actionFqns = append(actionFqns, DefaultActionFQNs...)
		}
	}

	if config.GetBool(par.KubernetesRemediationsEnabled) {
		actionFqns = append(actionFqns, KubernetesRemediationActionFQNs...)
	}

	// When the kubeactions subsystem is enabled and its Private Action Runner
	// delivery path is on, auto-allow its bundle so the kubernetes-actions
	// backend (dispatching via wf-actions-server) works without operators having
	// to set actions_allowlist manually.
	if config.GetBool("kubeactions.enabled") && config.GetBool("kubeactions.private_action_runner.enabled") {
		actionFqns = append(actionFqns, KubeActionsActionFQNs...)
	}

	return NewActionsAllowlist(actionFqns)
}

// NewActionsAllowlist parses action FQNs and adds inherited actions without adding defaults.
func NewActionsAllowlist(actionFqns []string) ActionsAllowlist {
	allowlist := make(ActionsAllowlist)
	for _, fqn := range actionFqns {
		bundleName, actionName := actions.SplitFQN(fqn)
		previous, ok := allowlist[bundleName]
		if !ok {
			previous = sets.New[string]()
		}
		allowlist[bundleName] = previous.Insert(actionName)
	}

	for bundleID, actionsSet := range GetBundleInheritedAllowedActions(allowlist) {
		allowlist[bundleID] = allowlist[bundleID].Union(actionsSet)
	}

	for _, inheritedAction := range ActionInheritedAllowedActions {
		requiredBundleID, requiredActionName := actions.SplitFQN(inheritedAction.RequiredFQN)
		if !allowlist.IsActionAllowed(requiredBundleID, requiredActionName) {
			continue
		}
		bundleID, actionName := actions.SplitFQN(inheritedAction.ActionFQN)
		allowlist[bundleID] = allowlist[bundleID].Union(sets.New(actionName))
	}

	return allowlist
}

// rshellAllowedCommands returns the operator-configured rshell command allowlist.
//
// The default value is a wildcard ["rshell:*"] created to match all commands in the rshell namespace.
// See pkg/config/schema/yaml/private_action_runner.yaml for more details.
//
// If the wildcard "rshell:*" is present, the operator-configured list acts as an ALLOW ALL:
// only the backend will be used to filter the commands.
//
// If the wildcard "rshell:*" is not present, the operator-configured list is used to filter the commands.
// For a command to be executed by rshell, it needs to be present in both the operator-configured list
// AND the backend's allowed commands list. (intersection operation)
func rshellAllowedCommands(config model.Reader) []string {
	commands := config.GetStringSlice(par.RestrictedShellAllowedCommands)
	warnUnnamespacedCommands(par.RestrictedShellAllowedCommands, commands)
	return commands
}

func rshellElevatableCommands(config model.Reader) []string {
	if !config.IsConfigured(par.RestrictedShellPrivilegedElevatableCommands) {
		return nil
	}
	commands := config.GetStringSlice(par.RestrictedShellPrivilegedElevatableCommands)
	warnUnnamespacedCommands(par.RestrictedShellPrivilegedElevatableCommands, commands)
	return commands
}

func warnUnnamespacedCommands(key string, commands []string) {
	for _, c := range commands {
		if !strings.HasPrefix(c, RshellCommandNamespacePrefix) {
			log.Warnf(
				"%s entry %q is missing the %q prefix and will never match a backend command; use %q instead",
				key,
				c,
				RshellCommandNamespacePrefix,
				RshellCommandNamespacePrefix+c,
			)
		}
	}
}

// rshellAllowedPaths returns the operator-configured rshell path allowlist.
//
// The default value is ["/"] matching all paths.
// See pkg/config/schema/yaml/private_action_runner.yaml for more details.
//
// The operator-configured list is used to filter the paths.
// For a path to be accessible by rshell, it needs to be present in both the operator-configured list
// AND the backend's allowed paths list. (intersection operation)
func rshellAllowedPaths(config model.Reader) []string {
	paths := config.GetStringSlice(par.RestrictedShellAllowedPaths)
	warnBackslashPaths(paths)
	warnNonDirectoryPaths(paths)
	return paths
}

func warnBackslashPaths(paths []string) {
	for _, p := range paths {
		if strings.ContainsRune(p, '\\') {
			log.Warnf("%s entry %q contains a backslash; only forward-slash paths are supported and this entry will never match a backend rule",
				par.RestrictedShellAllowedPaths, p)
		}
	}
}

func warnNonDirectoryPaths(paths []string) {
	for _, p := range paths {
		info, err := os.Stat(p)
		if err == nil && !info.IsDir() {
			log.Warnf("%s entry %q is not a directory; rshell's sandbox only accepts directory entries and will drop this entry at runtime. Use the containing directory instead.",
				par.RestrictedShellAllowedPaths, p)
		}
	}
}

func GetBundleInheritedAllowedActions(actionsAllowlist map[string]sets.Set[string]) map[string]sets.Set[string] {
	result := make(map[string]sets.Set[string])

	for _, inheritedAction := range BundleInheritedAllowedActions {
		actionBundleID, actionName := actions.SplitFQN(inheritedAction.ActionFQN)
		actionBundleID = strings.ToLower(actionBundleID)
		prefix := strings.ToLower(inheritedAction.ExpectedPrefix)

		matched := false
		for bundleID, actionsSet := range actionsAllowlist {
			if actionsSet.Len() > 0 && (bundleID == prefix || strings.HasPrefix(bundleID, prefix+".")) {
				matched = true
				break
			}
		}

		if !matched {
			continue
		}

		if _, exists := result[actionBundleID]; !exists {
			result[actionBundleID] = sets.New[string]()
		}
		result[actionBundleID].Insert(actionName)
	}

	return result
}

// NewMetricsClient builds a DogStatsD client from the Agent's configured
// host/port endpoint.
func NewMetricsClient(config model.Reader, statsdComp statsdcomp.Component) (statsd.ClientInterface, error) {
	port := config.GetInt("dogstatsd_port")
	client, err := statsdComp.CreateForHostPort(configutils.GetBindHost(config), port)
	if err != nil {
		return &statsd.NoOpClient{}, fmt.Errorf("failed to create DogStatsD client: %w", err)
	}
	return client, nil
}
