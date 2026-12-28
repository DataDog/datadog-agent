// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

// Package converterimpl provides the implementation of the otel-agent converter.
package converterimpl

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.opentelemetry.io/collector/confmap"
	"go.uber.org/zap"
)

var (
	// pprof
	pProfName         = "pprof"
	pProfEnhancedName = pProfName + "/" + ddAutoconfiguredSuffix
	pProfConfig       any
	pProfComponent    = component{
		Name:         pProfName,
		EnhancedName: pProfEnhancedName,
		Type:         "extensions",
		Config:       pProfConfig,
	}

	// zpages
	zpagesName         = "zpages"
	zpagesEnhancedName = zpagesName + "/" + ddAutoconfiguredSuffix
	zpagesConfig       = map[string]any{
		"endpoint": "localhost:55679",
	}
	zpagesComponent = component{
		Name:         zpagesName,
		EnhancedName: zpagesEnhancedName,
		Type:         "extensions",
		Config:       zpagesConfig,
	}

	// healthcheck
	healthCheckName         = "health_check"
	healthCheckEnhancedName = healthCheckName + "/" + ddAutoconfiguredSuffix
	healthCheckConfig       any
	healthCheckComponent    = component{
		Name:         healthCheckName,
		EnhancedName: healthCheckEnhancedName,
		Type:         "extensions",
		Config:       healthCheckConfig,
	}

	// datadog
	ddflareName         = "ddflare"
	ddflareEnhancedName = ddflareName + "/" + ddAutoconfiguredSuffix
	ddflareConfig       any
	ddflareComponent    = component{
		Name:         ddflareName,
		EnhancedName: ddflareEnhancedName,
		Type:         "extensions",
		Config:       ddflareConfig,
	}

	// datadog OSS
	datadogName         = "datadog"
	datadogEnhancedName = datadogName + "/" + ddAutoconfiguredSuffix
	datadogConfig       any
	datadogComponent    = component{
		Name:         datadogName,
		EnhancedName: datadogEnhancedName,
		Type:         "extensions",
		Config:       datadogConfig,
	}

	// opamp (standalone mode only; mutually exclusive with the datadog extension)
	opampName         = "opamp"
	opampEnhancedName = opampName + "/" + ddAutoconfiguredSuffix
	opampConfig       any
	opampComponent    = component{
		Name:         opampName,
		EnhancedName: opampEnhancedName,
		Type:         "extensions",
		Config:       opampConfig,
	}

	// dogtel (standalone mode only)
	dogtelName         = "dogtel"
	dogtelEnhancedName = dogtelName + "/" + ddAutoconfiguredSuffix
	dogtelConfig       any
	dogtelComponent    = component{
		Name:         dogtelName,
		EnhancedName: dogtelEnhancedName,
		Type:         "extensions",
		Config:       dogtelConfig,
	}
)

func createExtensions(enabledFeatures []string) []component {
	components := []component{
		pProfComponent,
		zpagesComponent,
		healthCheckComponent,
	}

	for _, feature := range enabledFeatures {
		if feature == "ddflare" {
			components = append(components, ddflareComponent)
		} else if feature == "datadog" {
			components = append(components, datadogComponent)
		} else if feature == "opamp" {
			components = append(components, opampComponent)
		}
	}

	return components
}

func extensionIsInServicePipeline(conf *confmap.Conf, comp component) bool {
	pipelineExtensions := conf.Get("service::extensions")
	if pipelineExtensions == nil {
		return false
	}

	extensionsSlice, ok := pipelineExtensions.([]any)
	if !ok {
		return false
	}
	for _, extension := range extensionsSlice {
		extensionString, ok := extension.(string)
		if !ok {
			return false
		}
		if isComponentType(extensionString, comp.Name) {
			return true
		}
	}

	return false
}

// findExistingExtensionID returns the ID of an extension in conf whose base
// component name equals compName, or "" if none exists. When several instances
// share the base name it is deterministic: the canonical instance (ID == base
// name) wins, otherwise the lexicographically-first ID.
func findExistingExtensionID(conf *confmap.Conf, compName string) string {
	minID := ""
	for id := range findComps(conf.ToStringMap(), compName, "extensions") {
		// Canonical instance wins; its ID is unique, so return early.
		if id == compName {
			return id
		}
		if minID == "" || id < minID {
			minID = id
		}
	}
	return minID
}

// wireExtensionIDToPipeline appends extensionID verbatim to service::extensions.
// It returns an error when conf has no usable service section to wire into, so
// callers can surface the failure instead of silently dropping the extension.
func wireExtensionIDToPipeline(conf *confmap.Conf, extensionID string) error {
	stringMapConf := conf.ToStringMap()
	service, ok := stringMapConf["service"]
	if !ok {
		return errors.New("config has no service section")
	}
	serviceMap, ok := service.(map[string]any)
	if !ok {
		return fmt.Errorf("service section is not a map (got %T)", service)
	}
	if _, ok = serviceMap["extensions"]; !ok {
		serviceMap["extensions"] = []any{}
	}
	extensionsSlice, ok := serviceMap["extensions"].([]any)
	if !ok {
		return fmt.Errorf("service::extensions is not a list (got %T)", serviceMap["extensions"])
	}
	serviceMap["extensions"] = append(extensionsSlice, extensionID)
	*conf = *confmap.NewFromStringMap(stringMapConf)
	return nil
}

// addExtensionToPipeline wires comp's autoconfigured instance into
// service::extensions. It is best-effort: a config with no usable service section
// is left untouched, with a warning logged.
func (c *ddConverter) addExtensionToPipeline(conf *confmap.Conf, comp component) {
	if err := wireExtensionIDToPipeline(conf, comp.EnhancedName); err != nil && c.logger != nil {
		c.logger.Warn("Could not wire autoconfigured extension into service::extensions",
			zap.String("extension", comp.EnhancedName), zap.Error(err))
	}
}

// setDatadogExtensionHostname sets the resolved hostname on every datadog extension
// in conf that leaves hostname empty; an explicit hostname wins. Without it, the
// extension runs its own detection chain and can report a host that differs from
// the one the rest of DDOT uses (e.g. <node> instead of <node>-<cluster>).
func (c *ddConverter) setDatadogExtensionHostname(ctx context.Context, conf *confmap.Conf) {
	extensions := findComps(conf.ToStringMap(), datadogName, "extensions")
	if len(extensions) == 0 || c.hostname == nil {
		return
	}
	hostname, err := c.hostname.Get(ctx)
	if err != nil || hostname == "" {
		if c.logger != nil {
			c.logger.Warn("Could not resolve the hostname to set on the datadog extension; it will detect its own",
				zap.Error(err))
		}
		return
	}
	for id, cfg := range extensions {
		if value, ok := cfg["hostname"]; ok && value != nil && value != "" {
			continue
		}
		if err := conf.Merge(confmap.NewFromStringMap(map[string]any{
			"extensions": map[string]any{
				id: map[string]any{"hostname": hostname},
			},
		})); err != nil && c.logger != nil {
			c.logger.Warn("Could not set the hostname on the datadog extension",
				zap.String("extension", id), zap.Error(err))
		}
	}
}

// setDatadogExtensionTopology sets gateway_service and gateway_destination from
// otelcollector.gateway.service and otelcollector.gateway.destination on every
// datadog extension in conf that leaves them empty; an explicit value wins. It
// covers user-declared extensions, which the converter otherwise reuses as is,
// so that Fleet Automation can join collectors into a gateway topology. It must
// only be called with a non-nil coreConfig.
func (c *ddConverter) setDatadogExtensionTopology(conf *confmap.Conf) {
	fields := map[string]string{
		"gateway_service":     c.gatewayService(),
		"gateway_destination": c.gatewayDestination(),
	}
	if fields["gateway_service"] == "" && fields["gateway_destination"] == "" {
		return
	}
	for id, cfg := range findComps(conf.ToStringMap(), datadogName, "extensions") {
		patch := map[string]any{}
		for field, value := range fields {
			if value == "" {
				continue
			}
			if current, ok := cfg[field]; ok && current != nil && current != "" {
				continue
			}
			patch[field] = value
		}
		if len(patch) == 0 {
			continue
		}
		if err := conf.Merge(confmap.NewFromStringMap(map[string]any{
			"extensions": map[string]any{id: patch},
		})); err != nil && c.logger != nil {
			c.logger.Warn("Could not set the gateway topology on the datadog extension",
				zap.String("extension", id), zap.Error(err))
		}
	}
}

// setTelemetryResourceClusterName sets k8s.cluster.name in service::telemetry::resource
// from the Agent's cluster_name when conf has a datadog extension. That extension
// reports the collector's telemetry resource as its collector_resource_attributes,
// which is where Fleet Automation reads the cluster name the gateway topology is
// matched within. A k8s.cluster.name the user sets, even to null to drop it, wins.
// The collector's own internal telemetry gets the attribute too. It must only be
// called with a non-nil coreConfig.
func (c *ddConverter) setTelemetryResourceClusterName(conf *confmap.Conf) {
	clusterName := strings.TrimSpace(c.coreConfig.GetString("cluster_name"))
	if clusterName == "" {
		return
	}
	stringMapConf := conf.ToStringMap()
	if len(findComps(stringMapConf, datadogName, "extensions")) == 0 {
		return
	}
	service, _ := stringMapConf["service"].(map[string]any)
	telemetry, _ := service["telemetry"].(map[string]any)
	resource, _ := telemetry["resource"].(map[string]any)
	if _, ok := resource[opampAttrK8sClusterName]; ok {
		return
	}
	if err := conf.Merge(confmap.NewFromStringMap(map[string]any{
		"service": map[string]any{
			"telemetry": map[string]any{
				"resource": map[string]any{opampAttrK8sClusterName: clusterName},
			},
		},
	})); err != nil && c.logger != nil {
		c.logger.Warn("Could not set k8s.cluster.name on the collector telemetry resource", zap.Error(err))
	}
}

// reuseExtension reports whether the user already declared an extension of the
// given base component name. When one exists it is wired into service::extensions
// so the caller can reuse it instead of adding a duplicate <name>/dd-autoconfigured
// copy.
func (c *ddConverter) reuseExtension(conf *confmap.Conf, compName string) bool {
	existingID := findExistingExtensionID(conf, compName)
	if existingID == "" {
		return false
	}
	if err := wireExtensionIDToPipeline(conf, existingID); err != nil && c.logger != nil {
		c.logger.Warn("Could not wire existing extension into service::extensions",
			zap.String("extension", existingID), zap.Error(err))
	}
	return true
}
