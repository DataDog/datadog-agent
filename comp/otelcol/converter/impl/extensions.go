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

	"go.uber.org/zap"

	"github.com/DataDog/datadog-agent/pkg/util/confmaputils"
)

var (
	// pprof
	pProfName         = "pprof"
	pProfEnhancedName = pProfName + "/" + confmaputils.AutoConfiguredSuffix
	pProfConfig       any
	pProfComponent    = component{
		Name:         pProfName,
		EnhancedName: pProfEnhancedName,
		Type:         "extensions",
		Config:       pProfConfig,
	}

	// zpages
	zpagesName         = "zpages"
	zpagesEnhancedName = zpagesName + "/" + confmaputils.AutoConfiguredSuffix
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
	healthCheckEnhancedName = healthCheckName + "/" + confmaputils.AutoConfiguredSuffix
	healthCheckConfig       any
	healthCheckComponent    = component{
		Name:         healthCheckName,
		EnhancedName: healthCheckEnhancedName,
		Type:         "extensions",
		Config:       healthCheckConfig,
	}

	// datadog
	ddflareName         = "ddflare"
	ddflareEnhancedName = ddflareName + "/" + confmaputils.AutoConfiguredSuffix
	ddflareConfig       any
	ddflareComponent    = component{
		Name:         ddflareName,
		EnhancedName: ddflareEnhancedName,
		Type:         "extensions",
		Config:       ddflareConfig,
	}

	// datadog OSS
	datadogName         = "datadog"
	datadogEnhancedName = datadogName + "/" + confmaputils.AutoConfiguredSuffix
	datadogConfig       any
	datadogComponent    = component{
		Name:         datadogName,
		EnhancedName: datadogEnhancedName,
		Type:         "extensions",
		Config:       datadogConfig,
	}

	// opamp (standalone mode only; mutually exclusive with the datadog extension)
	opampName         = "opamp"
	opampEnhancedName = opampName + "/" + confmaputils.AutoConfiguredSuffix
	opampConfig       any
	opampComponent    = component{
		Name:         opampName,
		EnhancedName: opampEnhancedName,
		Type:         "extensions",
		Config:       opampConfig,
	}

	// dogtel (standalone mode only)
	dogtelName         = "dogtel"
	dogtelEnhancedName = dogtelName + "/" + confmaputils.AutoConfiguredSuffix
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

func extensionIsInServicePipeline(conf confmaputils.ConfMap, comp component) bool {
	extensionsSlice, ok := confmaputils.Get[[]any](conf, "service::extensions")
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
func findExistingExtensionID(conf confmaputils.ConfMap, compName string) string {
	minID := ""
	for id := range findComps(conf, compName, "extensions") {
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
func wireExtensionIDToPipeline(conf confmaputils.ConfMap, extensionID string) error {
	serviceRaw, ok := conf["service"]
	if !ok {
		return errors.New("config has no service section")
	}
	serviceMap, ok := serviceRaw.(confmaputils.ConfMap)
	if !ok {
		return fmt.Errorf("service section is not a map (got %T)", serviceRaw)
	}
	extsRaw, ok := serviceMap["extensions"]
	if ok {
		if _, isList := extsRaw.([]any); !isList {
			return fmt.Errorf("service::extensions is not a list (got %T)", extsRaw)
		}
	}
	exts, err := confmaputils.Ensure[[]any](serviceMap, "extensions")
	if err != nil {
		return fmt.Errorf("service::extensions is not a list: %w", err)
	}
	serviceMap["extensions"] = append(exts, extensionID)
	return nil
}

// addExtensionToPipeline wires comp's autoconfigured instance into
// service::extensions. It is best-effort: a config with no usable service section
// is left untouched, with a warning logged.
func (c *ddConverter) addExtensionToPipeline(conf confmaputils.ConfMap, comp component) {
	if err := wireExtensionIDToPipeline(conf, comp.EnhancedName); err != nil && c.logger != nil {
		c.logger.Warn("Could not wire autoconfigured extension into service::extensions",
			zap.String("extension", comp.EnhancedName), zap.Error(err))
	}
}

// setDatadogExtensionHostname sets the resolved hostname on every datadog extension
// in conf that leaves hostname empty; an explicit hostname wins. Without it, the
// extension runs its own detection chain and can report a host that differs from
// the one the rest of DDOT uses (e.g. <node> instead of <node>-<cluster>).
func (c *ddConverter) setDatadogExtensionHostname(ctx context.Context, conf confmaputils.ConfMap) {
	extensions := findComps(conf, datadogName, "extensions")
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
	for id := range extensions {
		// Use Ensure so a nil (config-less) extension gets a map created for it.
		extCfg, err := confmaputils.Ensure[confmaputils.ConfMap](conf, "extensions::"+id)
		if err != nil {
			continue
		}
		if value, ok := extCfg["hostname"]; ok && value != nil && value != "" {
			continue
		}
		extCfg["hostname"] = hostname
	}
}

// reuseExtension reports whether the user already declared an extension of the
// given base component name. When one exists it is wired into service::extensions
// so the caller can reuse it instead of adding a duplicate <name>/dd-autoconfigured
// copy.
func (c *ddConverter) reuseExtension(conf confmaputils.ConfMap, compName string) bool {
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
