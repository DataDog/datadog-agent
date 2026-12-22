// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

// Package converterimpl provides the implementation of the otel-agent converter.
package converterimpl

import (
	"context"
	"slices"
	"strings"

	"go.opentelemetry.io/collector/confmap"
)

var ddAutoconfiguredSuffix = "dd-autoconfigured"

const (
	defaultSite = "datadoghq.com"
	secretRegex = "ENC\\[.*\\][ \t]*$"
)

type component struct {
	Type         string
	Name         string
	EnhancedName string
	Config       any
}

// Applies selected feature changes
func (c *ddConverter) enhanceConfig(ctx context.Context, conf *confmap.Conf) {
	var enabledFeatures []string
	// If not specified, assume all features are enabled (ocb tests will not have coreConfig)
	if c.coreConfig != nil {
		enabledFeatures = c.coreConfig.GetStringSlice("otelcollector.converter.features")
	} else {
		enabledFeatures = []string{"infraattributes", "prometheus", "pprof", "zpages", "health_check", "ddflare", "datadog", "opamp", "cumulativetodelta"}
	}

	// extensions (pprof, zpages, health_check, ddflare, datadog, opamp)
	standalone := c.coreConfig != nil && c.coreConfig.GetBool("otel_standalone")
	extensions := createExtensions(enabledFeatures)
	for _, extension := range extensions {
		if !slices.Contains(enabledFeatures, extension.Name) || extensionIsInServicePipeline(conf, extension) {
			continue
		}
		// datadog and opamp are mutually exclusive, split on the deployment mode:
		// the datadog extension reports to the core Agent, which standalone mode does
		// not have, while opamp reports to the backend directly and is meaningful only
		// when there is no core Agent already doing so.
		if extension.Name == datadogName && standalone {
			continue
		}
		if extension.Name == opampName && !standalone {
			continue
		}
		// Both need a core-agent API key; without one, neither reuse nor add them.
		if (extension.Name == datadogName || extension.Name == opampName) && (c.coreConfig == nil || c.coreConfig.GetString("api_key") == "") {
			continue
		}
		// Reuse before building the datadog config below, whose hostname lookup is a
		// blocking core-agent RPC in connected mode.
		if c.reuseExtension(conf, extension.Name) {
			continue
		}
		if extension.Name == opampName {
			endpoint := c.coreConfig.GetString("otelcollector.opamp.endpoint")
			if endpoint == "" {
				endpoint = "https://opamp." + c.resolvedSite() + "/v1/opamp"
			}
			extension.Config = map[string]any{
				"server": map[string]any{
					"http": map[string]any{
						"endpoint": endpoint,
						"headers": map[string]any{
							"DD-API-KEY": c.coreConfig.GetString("api_key"),
						},
					},
				},
				"reports_raw_config": c.coreConfig.GetBool("otelcollector.opamp.reports_raw_config"),
				"agent_description": map[string]any{
					"non_identifying_attributes": c.opampTopologyAttributes(),
				},
			}
		}
		if extension.Name == datadogName {
			site := c.resolvedSite()
			resolvedHostname := ""
			if c.hostname != nil {
				if hostname, err := c.hostname.Get(ctx); err == nil {
					resolvedHostname = hostname
				}
			}
			extension.Config = map[string]any{
				"api": map[string]any{
					"key":  c.coreConfig.GetString("api_key"),
					"site": site,
				},
				"deployment_type":     c.deploymentType(),
				"hostname":            resolvedHostname,
				"installation_method": c.coreConfig.GetString("otelcollector.installation_method"),
			}
		}
		addComponentToConfig(conf, extension)
		c.addExtensionToPipeline(conf, extension)
	}

	// Give the datadog extension, whether added above or user-declared (as in the
	// Helm and Operator default gateway configs), what Fleet Automation needs to
	// place the collector in the gateway topology.
	if c.coreConfig != nil {
		c.setDatadogExtensionTopology(conf)
		c.setTelemetryResourceClusterName(conf)
	}

	// The converter never adds the datadog extension in standalone mode, so any
	// instance there is user-declared: give it the DDOT hostname.
	if standalone {
		c.setDatadogExtensionHostname(ctx, conf)
	}

	// dogtel extension (standalone mode only)
	if c.coreConfig != nil && c.coreConfig.GetBool("otel_standalone") && !extensionIsInServicePipeline(conf, dogtelComponent) {
		if !c.reuseExtension(conf, dogtelName) {
			addComponentToConfig(conf, dogtelComponent)
			c.addExtensionToPipeline(conf, dogtelComponent)
		}
	}

	// infra attributes processor (all pipeline types; safe in mixed-exporter
	// pipelines because it only adds resource attributes)
	if slices.Contains(enabledFeatures, "infraattributes") {
		c.addProcessorToPipelines(conf, infraAttributesProcessor, pipelineAll, datadogTarget, false)
	}
	// prometheus receiver
	if slices.Contains(enabledFeatures, "prometheus") {
		addPrometheusReceiver(conf, findInternalMetricsAddress(conf))
	}
	// cumulativetodelta processor (metrics pipelines only — the processor only
	// implements CreateMetrics, so it must never land in a traces/logs pipeline).
	// warnOnMixedExporters: it changes metric temporality for every exporter in the
	// pipeline, so warn (but still inject) when a metrics pipeline also fans out to a
	// non-Datadog exporter, and let the user decide whether to split it.
	// It runs after the prometheus receiver so that the internal telemetry pipeline,
	// whose metrics are cumulative, gets it too.
	if slices.Contains(enabledFeatures, "cumulativetodelta") {
		c.addProcessorToPipelines(conf, cumulativeToDeltaProcessor, pipelineMetrics, datadogTarget, true)
		// A DaemonSet in the DaemonSet+Gateway setup sends metrics to the Gateway: convert
		// here, before the Gateway Service spreads one series across replicas.
		if c.coreConfig != nil && c.coreConfig.GetBool("otelcollector.gateway.daemonset") {
			c.addProcessorToPipelines(conf, cumulativeToDeltaProcessor, pipelineMetrics, gatewayTarget, true)
		}
	}

	// add datadog agent sourced config
	addCoreAgentConfig(conf, c.coreConfig)

	// warn about problematic receiver configurations
	c.warnIfHostmetricsInConnectedMode(conf)
}

// warnIfHostmetricsInConnectedMode logs a warning when the hostmetrics receiver
// is configured while the OTel Agent runs in connected mode (not standalone).
// In connected mode the core Datadog Agent already collects host metrics, so the
// hostmetrics receiver will produce duplicate or conflicting metric names once
// the otel. prefix remapping is disabled.
func (c *ddConverter) warnIfHostmetricsInConnectedMode(conf *confmap.Conf) {
	if c.coreConfig == nil || c.coreConfig.GetBool("otel_standalone") {
		return
	}
	if receivers := findComps(conf.ToStringMap(), "host_metrics", "receivers"); len(receivers) > 0 {
		if c.logger != nil {
			c.logger.Warn("The hostmetrics receiver is enabled but the OTel Agent is running " +
				"in connected mode (DD_OTEL_STANDALONE=false). In connected mode, the core " +
				"Datadog Agent already collects host metrics. The hostmetrics receiver should " +
				"only be used in standalone mode (DD_OTEL_STANDALONE=true) to avoid metric conflicts.")
		}
	}
}

// OpAMP AgentDescription attributes Fleet Automation reads to populate the
// otel_collector deployment type and gateway topology columns.
const (
	opampAttrDeploymentType     = "dd.otelcol.deployment_type"
	opampAttrGatewayService     = "dd.otelcol.gateway_service"
	opampAttrGatewayDestination = "dd.otelcol.gateway_destination"
	opampAttrK8sClusterName     = "k8s.cluster.name"
)

// deploymentType returns "gateway" for a collector running in gateway mode, and
// "daemonset" otherwise. It must only be called with a non-nil coreConfig.
func (c *ddConverter) deploymentType() string {
	if c.coreConfig.GetBool("otelcollector.gateway.mode") {
		return "gateway"
	}
	return "daemonset"
}

// gatewayService returns the k8s Service fronting this gateway collector, or an
// empty string when unset. It must only be called with a non-nil coreConfig.
func (c *ddConverter) gatewayService() string {
	return strings.TrimSpace(c.coreConfig.GetString("otelcollector.gateway.service"))
}

// gatewayDestination returns the k8s Service this collector forwards telemetry
// to, or an empty string when unset. It must only be called with a non-nil coreConfig.
func (c *ddConverter) gatewayDestination() string {
	return strings.TrimSpace(c.coreConfig.GetString("otelcollector.gateway.destination"))
}

// clusterName returns the cluster name to report as k8s.cluster.name, the other
// half of the gateway topology join key: the Agent's cluster_name, else the
// k8s.cluster.name otel-agent read from service.telemetry.resource in standalone
// mode. It reads configuration only, as the full cluster name resolution queries
// cloud provider and kubelet APIs. It must only be called with a non-nil coreConfig.
func (c *ddConverter) clusterName() string {
	if name := strings.TrimSpace(c.coreConfig.GetString("cluster_name")); name != "" {
		return name
	}
	return strings.TrimSpace(c.coreConfig.GetString("otelcollector.standalone.telemetry_resource_cluster_name"))
}

// opampTopologyAttributes returns the non-identifying attributes the injected
// opamp extension reports so that Fleet Automation can place the collector in
// the gateway topology, mirroring the datadog extension's deployment_type,
// gateway_service and gateway_destination fields. It must only be called with a
// non-nil coreConfig.
func (c *ddConverter) opampTopologyAttributes() map[string]any {
	attrs := map[string]any{
		opampAttrDeploymentType: c.deploymentType(),
	}
	if gatewayService := c.gatewayService(); gatewayService != "" {
		attrs[opampAttrGatewayService] = gatewayService
	}
	if gatewayDestination := c.gatewayDestination(); gatewayDestination != "" {
		attrs[opampAttrGatewayDestination] = gatewayDestination
	}
	if clusterName := c.clusterName(); clusterName != "" {
		attrs[opampAttrK8sClusterName] = clusterName
	}
	return attrs
}

// resolvedSite returns the configured Datadog site, falling back to the default
// when unset. It must only be called with a non-nil coreConfig.
func (c *ddConverter) resolvedSite() string {
	if site := c.coreConfig.GetString("site"); site != "" {
		return site
	}
	return defaultSite
}

func componentName(fullName string) string {
	base, _, _ := strings.Cut(fullName, "/")
	return base
}

// deprecatedTypeAliases maps the current type of a component the converter looks
// up to the deprecated alias the collector still accepts for it
// (WithDeprecatedTypeAlias). A config may use either name.
var deprecatedTypeAliases = map[string]string{
	"cumulative_to_delta": "cumulativetodelta",
	"host_metrics":        "hostmetrics",
}

// isComponentType reports whether fullName (<type> or <type>/<name>) has type
// under its current name or its deprecated alias.
func isComponentType(fullName, typ string) bool {
	base := componentName(fullName)
	alias, ok := deprecatedTypeAliases[typ]
	return base == typ || (ok && base == alias)
}

// pipelineType selects which service pipelines a processor is injected into.
// Note: Go does not fully prevent an out-of-set value (an untyped string constant
// still converts), but the named type + constants document intent and keep call
// sites free of magic strings.
type pipelineType string

const (
	// pipelineAll injects into every pipeline type (traces, metrics, logs).
	pipelineAll pipelineType = ""
	// pipelineMetrics injects into metrics pipelines only.
	pipelineMetrics pipelineType = "metrics"
)

// exporterTarget is the set of exporters (base component names) a processor is
// injected for, and their name in the mixed-exporter warning.
type exporterTarget struct {
	exporters []string
	name      string
}

var (
	datadogTarget = exporterTarget{exporters: []string{"datadog"}, name: "Datadog"}
	// Exporters a DaemonSet in the DaemonSet+Gateway setup uses to reach the Gateway;
	// otlp, otlphttp and loadbalancing are the deprecated aliases of otlp_grpc,
	// otlp_http and load_balancing.
	gatewayTarget = exporterTarget{exporters: []string{"otlp", "otlp_grpc", "otlphttp", "otlp_http", "loadbalancing", "load_balancing"}, name: "Gateway"}
)

// pipelineExportsTo reports whether the pipeline exports to one of t's exporters.
// Matching is by base component name, so <type>/<name> counts too.
func pipelineExportsTo(componentsMap map[string]any, t exporterTarget) bool {
	exporters, ok := componentsMap["exporters"].([]any)
	if !ok {
		return false
	}
	for _, exporter := range exporters {
		if s, ok := exporter.(string); ok && slices.Contains(t.exporters, componentName(s)) {
			return true
		}
	}
	return false
}

// pipelineHasOtherExporter reports whether the pipeline exports to an exporter outside t.
func pipelineHasOtherExporter(componentsMap map[string]any, t exporterTarget) bool {
	exporters, ok := componentsMap["exporters"].([]any)
	if !ok {
		return false
	}
	for _, exporter := range exporters {
		if s, ok := exporter.(string); ok && !slices.Contains(t.exporters, componentName(s)) {
			return true
		}
	}
	return false
}

// pipelineHasProcessor reports whether the pipeline already lists a processor of
// the given type or its deprecated alias (so a user-defined processor is not duplicated).
func pipelineHasProcessor(componentsMap map[string]any, name string) bool {
	processors, ok := componentsMap["processors"].([]any)
	if !ok {
		return false
	}
	for _, processor := range processors {
		if s, ok := processor.(string); ok && isComponentType(s, name) {
			return true
		}
	}
	return false
}

// addProcessorToPipelines injects comp (a processor) into every pipeline that
// exports to one of t's exporters, appending it to the end of the pipeline's
// processors list. pt restricts the eligible pipeline types (pipelineAll = every
// type, pipelineMetrics = metrics only). It is a no-op for a pipeline that already
// defines a processor of the same type or its deprecated alias.
//
// When warnOnMixedExporters is set, injecting into a pipeline that also exports to
// an exporter outside t emits a warning (the processor is still injected). Collector
// processors are pipeline-scoped and run before the fan-out to all exporters, so a
// processor that rewrites data — e.g. cumulativetodelta changing metric temporality —
// also alters what the other exporter receives. This is the user's pipeline
// topology to own; we surface it loudly and let them split the pipeline if unintended.
func (c *ddConverter) addProcessorToPipelines(conf *confmap.Conf, comp component, pt pipelineType, t exporterTarget, warnOnMixedExporters bool) {
	stringMapConf := conf.ToStringMap()
	service, ok := stringMapConf["service"].(map[string]any)
	if !ok {
		return
	}
	pipelinesMap, ok := service["pipelines"].(map[string]any)
	if !ok {
		return
	}

	componentAddedToConfig := false
	for pipelineName, components := range pipelinesMap {
		// Restrict to the requested pipeline type when one is set. componentName
		// strips any "/<name>" suffix so both "metrics" and "metrics/foo" match.
		// A malformed single pipeline is skipped, not fatal to the whole pass —
		// otherwise map-iteration order would nondeterministically drop injection
		// into the remaining (valid) pipelines.
		if pt != pipelineAll && componentName(pipelineName) != string(pt) {
			continue
		}
		componentsMap, ok := components.(map[string]any)
		if !ok {
			continue
		}
		if !pipelineExportsTo(componentsMap, t) || pipelineHasProcessor(componentsMap, comp.Name) {
			continue
		}
		// Loudly flag mixed-exporter pipelines: the processor is pipeline-scoped, so it
		// rewrites data for the other exporter(s) too. The user owns the topology
		// — inform them and let them split the pipeline (or disable the feature) if the
		// side effect is unwanted.
		if warnOnMixedExporters && c.logger != nil && pipelineHasOtherExporter(componentsMap, t) {
			c.logger.Warn("Auto-injected the " + comp.Name + " processor into metrics pipeline \"" +
				pipelineName + "\", which also exports to a non-" + t.name + " exporter. Because Collector " +
				"processors are pipeline-scoped, cumulative metrics are now converted to delta for ALL " +
				"exporters in this pipeline, not only " + t.name + " — this changes the temporality other exporters " +
				"receive. If that is unintended, route the " + t.name + " exporter through its own metrics pipeline, " +
				"or disable this by removing \"cumulativetodelta\" from otelcollector.converter.features.")
		}
		// The target exporter is present but this processor is not yet in the
		// pipeline: add it once to the top-level config, then to this pipeline.
		if !componentAddedToConfig {
			addComponentToConfig(conf, comp)
			componentAddedToConfig = true
		}
		addComponentToPipeline(conf, comp, pipelineName)
	}
}

// addComponentToConfig adds comp to the collector config. It supports receivers,
// processors, exporters and extensions.
func addComponentToConfig(conf *confmap.Conf, comp component) {
	stringMapConf := conf.ToStringMap()

	components, present := stringMapConf[comp.Type]
	if present {
		componentsMap, ok := components.(map[string]any)
		if !ok {
			if components == nil {
				// components map is nil. It is defined but section is empty.
				// need to create map manually

				componentsMap = make(map[string]any)
				stringMapConf[comp.Type] = componentsMap
			} else {
				return
			}
		}
		componentsMap[comp.EnhancedName] = comp.Config
	} else {
		stringMapConf[comp.Type] = map[string]any{
			comp.EnhancedName: comp.Config,
		}
	}

	*conf = *confmap.NewFromStringMap(stringMapConf)
}

// addComponentToPipeline adds comp into pipelineName. If pipelineName does not exist,
// it creates it. It only supports receivers, processors and exporters.
func addComponentToPipeline(conf *confmap.Conf, comp component, pipelineName string) {
	stringMapConf := conf.ToStringMap()
	service, ok := stringMapConf["service"]
	if !ok {
		return
	}
	serviceMap, ok := service.(map[string]any)
	if !ok {
		return
	}
	pipelines, ok := serviceMap["pipelines"]
	if !ok {
		return
	}
	pipelinesMap, ok := pipelines.(map[string]any)
	if !ok {
		return
	}
	_, ok = pipelinesMap[pipelineName]
	if !ok {
		pipelinesMap[pipelineName] = map[string]any{}
	}
	pipelineMap, ok := pipelinesMap[pipelineName].(map[string]any)
	if !ok {
		return
	}

	_, ok = pipelineMap[comp.Type]
	if !ok {
		pipelineMap[comp.Type] = []any{}
	}
	if pipelineOfTypeSlice, ok := pipelineMap[comp.Type].([]any); ok {
		pipelineOfTypeSlice = append(pipelineOfTypeSlice, comp.EnhancedName)
		pipelineMap[comp.Type] = pipelineOfTypeSlice
	}

	*conf = *confmap.NewFromStringMap(stringMapConf)
}

// findComps finds and returns the components of type compName (or its deprecated
// alias) and their configs in a string conf map.
// Component can be receivers, processors, connectors or exporters.
func findComps(stringMapConf map[string]any, compName string, compType string) map[string]map[string]any {
	comps, ok := stringMapConf[compType]
	if !ok {
		return nil
	}
	compsMap, ok := comps.(map[string]any)
	if !ok {
		return nil
	}
	cfgsByRecv := make(map[string]map[string]any)
	for name, cfg := range compsMap {
		if !isComponentType(name, compName) {
			continue
		}
		cfgMap, ok := cfg.(map[string]any)
		if !ok {
			cfgMap = nil // some components like debug exporter can leave configs empty and use defaults
		}
		cfgsByRecv[name] = cfgMap
	}
	return cfgsByRecv
}
