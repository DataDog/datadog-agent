// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package configimpl

import (
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/collector/component/componenttest"

	corecompcfg "github.com/DataDog/datadog-agent/comp/core/config"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	"github.com/DataDog/datadog-agent/comp/core/tagger/origindetection"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	dsdconfig "github.com/DataDog/datadog-agent/comp/dogstatsd/config"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/configcheck"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	pkgconfighelper "github.com/DataDog/datadog-agent/pkg/config/helper"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	"github.com/DataDog/datadog-agent/pkg/config/structure"
	"github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/opentelemetry-mapping-go/otlp/attributes"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	serverlessenv "github.com/DataDog/datadog-agent/pkg/serverless/env"
	"github.com/DataDog/datadog-agent/pkg/trace/config"
	"github.com/DataDog/datadog-agent/pkg/trace/traceutil/normalize"
	"github.com/DataDog/datadog-agent/pkg/util/fargate"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	httputils "github.com/DataDog/datadog-agent/pkg/util/http"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/version"
)

// team: agent-apm

const (
	// apiEndpointPrefix is the URL prefix prepended to the default site value from YamlAgentConfig.
	apiEndpointPrefix = "https://trace.agent."
	// mrfPrefix is the MRF site prefix.
	mrfPrefix = "mrf."
)

func setupConfigCommon(reqs Requires) (*config.AgentConfig, error) {
	confFilePath := reqs.Config.ConfigFileUsed()

	return LoadConfigFile(confFilePath, reqs.Config, reqs.Tagger, reqs.IPC)
}

// LoadConfigFile returns a new configuration based on the given path. The path must not necessarily exist
// and a valid configuration can be returned based on defaults and environment variables. If a
// valid configuration can not be obtained, an error is returned.
func LoadConfigFile(path string, c corecompcfg.Component, tagger tagger.Component, ipc ipc.Component) (*config.AgentConfig, error) {
	cfg, err := prepareConfig(c, tagger, ipc)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
	} else {
		cfg.ConfigPath = path
		log.Infof("Loaded configuration: %s", cfg.ConfigPath)
	}

	if err := applyDatadogConfig(cfg, c); err != nil {
		log.Error(err)
	}

	return cfg, validate(cfg, c)
}

func prepareConfig(c corecompcfg.Component, tagger tagger.Component, ipc ipc.Component) (*config.AgentConfig, error) {
	cfg := config.New()
	cfg.DDAgentBin = defaultDDAgentBin
	cfg.AgentVersion = version.AgentVersion
	cfg.GitCommit = version.Commit

	// the core config can be assumed to already be set-up as it has been
	// injected as a component dependency
	// TODO: do not interface directly with pkg/config anywhere
	coreConfigObject := c.Object()

	if coreConfigObject == nil {
		return nil, errors.New("no core config found! Bailing out")
	}

	cfg.ReceiverSocket = coreConfigObject.GetString("apm_config.receiver_socket")

	if !coreConfigObject.GetBool("disable_file_logging") {
		cfg.LogFilePath = DefaultLogFilePath()
	}

	ipcAddress, err := pkgconfighelper.GetIPCAddress(pkgconfigsetup.Datadog())
	if err != nil {
		return nil, err
	}

	orch := fargate.GetOrchestrator() // Needs to be after loading config, because it relies on feature auto-detection
	cfg.FargateOrchestrator = config.FargateOrchestratorName(orch)
	if p := pkgconfigsetup.Datadog().GetProxies(); p != nil {
		cfg.Proxy = httputils.GetProxyTransportFunc(p, c)
	}
	rcEnabled := utils.IsRemoteConfigEnabled(coreConfigObject)
	cfg.RemoteConfigAPMSamplingEnabled = rcEnabled && coreConfigObject.GetBool("remote_configuration.apm_sampling.enabled")
	cfg.RemoteConfigAPMSemanticsEnabled = rcEnabled && coreConfigObject.GetBool("remote_configuration.apm_semantics.enabled")
	cfg.RemoteConfigAgentConfigEnabled = rcEnabled && coreConfigObject.GetBool("remote_configuration.agent_config.enabled")

	// Backward-compat inheritance: when the user has explicitly set
	// apm_sampling.enabled (typically to false) but has NOT explicitly set
	// agent_config.enabled, mirror apm_sampling.enabled into agent_config.
	// This preserves the legacy behavior where apm_sampling.enabled
	// implicitly gated the AGENT_CONFIG subscription by virtue of bundling
	// both onto the same RC client.
	if coreConfigObject.IsConfigured("remote_configuration.apm_sampling.enabled") &&
		!coreConfigObject.IsConfigured("remote_configuration.agent_config.enabled") {
		cfg.RemoteConfigAgentConfigEnabled = cfg.RemoteConfigAPMSamplingEnabled
	}

	var products []string
	if cfg.RemoteConfigAPMSamplingEnabled {
		products = append(products, state.ProductAPMSampling)
	}
	if cfg.RemoteConfigAgentConfigEnabled {
		products = append(products, state.ProductAgentConfig)
	}
	if cfg.RemoteConfigAPMSemanticsEnabled {
		products = append(products, state.ProductAPMSemanticCoreDD)
	}
	if len(products) > 0 {
		client, err := remote(c, ipcAddress, ipc, products)
		if err != nil {
			log.Errorf("Error when subscribing to remote config management %v", err)
		} else {
			cfg.RemoteConfigClient = client
		}
	}
	if pkgconfigsetup.Datadog().GetBool("multi_region_failover.enabled") {
		mrfClient, err := mrfRemoteClient(ipcAddress, ipc)
		if err != nil {
			log.Errorf("Error when subscribing to MRF remote config management %v", err)
		} else {
			cfg.MRFRemoteConfigClient = mrfClient
		}
	}
	cfg.ContainerTags = func(cid string) ([]string, error) {
		return tagger.Tag(types.NewEntityID(types.ContainerID, cid), types.HighCardinality)
	}
	cfg.HasContainerFeatures = env.IsAnyContainerFeaturePresent()
	cfg.ContainerTagsWithCompleteness = func(cid string) ([]string, bool, error) {
		return tagger.TagWithCompleteness(types.NewEntityID(types.ContainerID, cid), types.HighCardinality)
	}
	cfg.ContainerIDFromOriginInfo = func(originInfo origindetection.OriginInfo) (string, error) {
		return tagger.GenerateContainerIDFromOriginInfo(originInfo)
	}
	cfg.ContainerProcRoot = coreConfigObject.GetString("container_proc_root")
	cfg.AuthToken = ipc.GetAuthToken()
	cfg.IPCTLSClientConfig = ipc.GetTLSClientConfig()
	cfg.IPCTLSServerConfig = ipc.GetTLSServerConfig()
	cfg.HTTPTransportFunc = func() *http.Transport {
		return httputils.CreateHTTPTransport(coreConfigObject)
	}
	cfg.EnableOPMFetch = true
	cfg.OPMValidateURL = opmValidateURL(pkgconfigsetup.Datadog()) + "/api/v2/validate"

	return cfg, nil
}

// opmValidateURL returns the base URL for the OPM /api/v2/validate call. A dd_url
// on a Datadog site (e.g. https://app.datadoghq.eu) is mapped to that site's API
// host, as the core forwarder does for API key validation.
func opmValidateURL(core model.Reader) string {
	base := utils.GetMainEndpoint(core, "https://api.", "dd_url")
	if core.IsConfigured("dd_url") && core.GetString("dd_url") != "" {
		return utils.APIEndpointFromURL(base)
	}
	return base
}

// appendEndpoints appends any endpoint configuration found at the given cfgKey.
// The format for cfgKey should be a map which has the URL as a key and one or
// more API keys as an array value.
//
// DELA[...] delegated-auth directives are held aside as pending: the endpoint is
// kept with no key until the delegatedauth component writes the resolved key back
// into the config. Only keys whose writers are enrolled for delegated auth will
// resolve; the others warn so the pending endpoint is not a silent no-op.
func appendEndpoints(endpoints []*config.Endpoint, cfgKey string) []*config.Endpoint {
	if !pkgconfigsetup.Datadog().IsConfigured(cfgKey) {
		return endpoints
	}
	for url, keys := range pkgconfigsetup.Datadog().GetStringMapStringSlice(cfgKey) {
		if len(keys) == 0 {
			log.Errorf("'%s' entries must have at least one API key present", cfgKey)
			continue
		}
		for index, key := range keys {
			endpoint := &config.Endpoint{Host: url, APIKey: utils.SanitizeAPIKey(key)}
			if cfgKey == "apm_config.additional_endpoints" {
				endpoint.APIKeyConfigIndex = &index
			}
			if utils.IsDelaDirective(key) {
				endpoint.APIKey = ""
				endpoint.HasPendingDelegatedAuth = true
				if !pkgconfigsetup.IsDelegatedAuthMapEndpointKey(cfgKey) {
					log.Warnf("DELA[...] is not supported in '%s'; this additional endpoint entry (%q) will not send data. Configure an API key or remove the entry", cfgKey, url)
				}
			}
			endpoints = append(endpoints, endpoint)
		}
	}
	return endpoints
}

// normalizeAPMMode normalizes the APM mode to a valid value for the DD_APM_MODE config. Currently only "edge" is supported.
func normalizeAPMMode(mode string) string {
	switch strings.ToLower(mode) {
	case "edge":
		return "edge"
	}
	// If DD_APM_MODE is set to an invalid value, warn about it and return an empty string
	log.Warnf("invalid value for 'DD_APM_MODE': '%s', dropping", mode)
	return ""
}

func applyDatadogConfig(c *config.AgentConfig, core corecompcfg.Component) error {
	if len(c.Endpoints) == 0 {
		c.Endpoints = []*config.Endpoint{{}}
	}
	if core.IsConfigured("api_key") {
		c.Endpoints[0].APIKey = utils.SanitizeAPIKey(pkgconfigsetup.Datadog().GetString("api_key"))
	}
	if core.IsConfigured("hostname") {
		c.Hostname = core.GetString("hostname")
	}
	if core.IsConfigured("dogstatsd_port") {
		c.StatsdPort = core.GetInt("dogstatsd_port")
	}
	// Not guarded by IsConfigured, so the schema default applies too.
	if size := core.GetInt("dogstatsd_buffer_size"); size > 0 {
		c.StatsdBufferSize = size
	}

	obsPipelineEnabled, prefix := isObsPipelineEnabled(core)
	if obsPipelineEnabled {
		if host := core.GetString(prefix + ".traces.url"); host == "" {
			log.Errorf("%s.traces.enabled but %s.traces.url is empty.", prefix, prefix)
		} else {
			c.Endpoints[0].Host = host
		}
	} else {
		c.Endpoints[0].Host = utils.GetMainEndpoint(pkgconfigsetup.Datadog(), apiEndpointPrefix, "apm_config.apm_dd_url")
	}

	// Add MRF endpoint, if enabled
	if core.GetBool("multi_region_failover.enabled") {
		prefix := apiEndpointPrefix + mrfPrefix
		mrfURL, err := utils.GetMRFEndpoint(core, prefix, "multi_region_failover.dd_url")
		if err != nil {
			return fmt.Errorf("cannot construct MRF endpoint: %s", err)
		}
		c.MRFFailoverAPMDefault = core.GetBool("multi_region_failover.failover_apm")

		c.Endpoints = append(c.Endpoints, &config.Endpoint{
			Host:   mrfURL,
			APIKey: utils.SanitizeAPIKey(core.GetString("multi_region_failover.api_key")),
			IsMRF:  true,
		})
	}

	c.Endpoints = appendEndpoints(c.Endpoints, "apm_config.additional_endpoints")

	// Subscribe before reconciling so writeback between the snapshot and subscription
	// is delivered even when the first credential resolved before sender construction.
	c.OnAdditionalEndpointsUpdate = func(cb func(host string, apiKeys []string)) {
		var mu sync.Mutex
		deliver := func() {
			mu.Lock()
			defer mu.Unlock()
			for host, keys := range core.GetStringMapStringSlice("apm_config.additional_endpoints") {
				apiKeys := make([]string, len(keys))
				for i, key := range keys {
					if !utils.IsDelaDirective(key) {
						apiKeys[i] = utils.SanitizeAPIKey(key)
					}
				}
				cb(host, apiKeys)
			}
		}
		core.OnUpdate(func(setting string, _ model.Source, _, _ any, _ uint64, _ model.Source) {
			if setting == "apm_config.additional_endpoints" {
				deliver()
			}
		})
		deliver()
	}

	// Traces/stats sibling of apm_config.profiling_send_to_main_endpoint: when
	// false, the trace and stats writers skip the main endpoint and only send to
	// additional_endpoints. Endpoints[0] is kept so APIKey() is unchanged.
	// SkipMainEndpoint is the inverse of the config key so the Go zero value
	// keeps sending to the main endpoint.
	if !core.GetBool("apm_config.traces_send_to_main_endpoint") {
		c.SkipMainEndpoint = true
	}

	if core.IsConfigured("proxy.no_proxy") {
		proxyList := core.GetStringSlice("proxy.no_proxy")
		noProxy := make(map[string]bool, len(proxyList))
		for _, host := range proxyList {
			// map of hosts that need to be skipped by proxy
			noProxy[host] = true
		}
		for _, e := range c.Endpoints {
			e.NoProxy = noProxy[e.Host]
		}
	}

	if addr := core.GetString("proxy.https"); addr != "" {
		url, err := url.Parse(addr)
		if err == nil {
			c.ProxyURL = url
		} else {
			log.Errorf("Failed to parse proxy URL from proxy.https configuration: %s", err)
		}
	}

	if core.IsConfigured("skip_ssl_validation") {
		c.SkipSSLValidation = core.GetBool("skip_ssl_validation")
	}
	// apm_config.enabled always has a default value, so this must not be gated
	// on IsConfigured (which is false for default/SourceDefault values). The
	// otel-agent enables its embedded trace-agent by setting apm_config.enabled
	// to true on the default source; gating on IsConfigured skips this and
	// leaves the trace-agent disabled, which later nil-panics the datadog
	// exporter (see comp/trace/agent/impl/agent.go SetOTelAttributeTranslator).
	c.Enabled = utils.IsAPMEnabled(core)
	if pkgconfigsetup.Datadog().IsConfigured("apm_config.log_file") {
		c.LogFilePath = pkgconfigsetup.Datadog().GetString("apm_config.log_file")
	}

	if env := utils.GetTraceAgentDefaultEnv(pkgconfigsetup.Datadog()); env != "" {
		c.DefaultEnv = env
	}

	prevEnv := c.DefaultEnv
	c.DefaultEnv = normalize.NormalizeTagValue(c.DefaultEnv)
	if c.DefaultEnv != prevEnv {
		log.Debugf("Normalized DefaultEnv from %q to %q", prevEnv, c.DefaultEnv)
	}
	// These receiver settings always have defaults, so they must not be gated on
	// IsConfigured (false for default/SourceDefault values). The otel-agent sets
	// apm_config.receiver_enabled=false on the default source to disable its
	// embedded HTTP receiver; gating on IsConfigured skips this and the receiver
	// tries to bind 0.0.0.0:8126, colliding with the trace-agent container.
	c.ReceiverEnabled = core.GetBool("apm_config.receiver_enabled")
	c.ReceiverPort = core.GetInt("apm_config.receiver_port")
	c.ReceiverSocket = core.GetString("apm_config.receiver_socket")
	if core.IsConfigured("apm_config.connection_limit") {
		c.ConnectionLimit = core.GetInt("apm_config.connection_limit")
	}
	if core.IsConfigured("apm_config.sql_obfuscation_mode") {
		c.SQLObfuscationMode = core.GetString("apm_config.sql_obfuscation_mode")
	}

	/**
	 * NOTE: PeerTagsAggregation is on by default as of Q4 2024. To get the default experience,
	 * customers DO NOT NEED to set "apm_config.peer_service_aggregation" (deprecated) or "apm_config.peer_tags_aggregation" (previously defaulted to false, now true).
	 * However, customers may opt out by explicitly setting "apm_config.peer_tags_aggregation" to "false".
	 */
	c.PeerTagsAggregation = core.GetBool("apm_config.peer_tags_aggregation")

	if !c.PeerTagsAggregation {
		log.Info("peer tags aggregation is explicitly disabled. To enable it, remove `apm_config.peer_tags_aggregation: false` from your configuration")
	}

	c.ComputeStatsBySpanKind = core.GetBool("apm_config.compute_stats_by_span_kind")

	if core.IsConfigured("apm_config.peer_tags") {
		c.PeerTags = core.GetStringSlice("apm_config.peer_tags")
	}

	c.PeerTagsK8sScope = core.GetBool("apm_config.peer_tags_k8s_scope.enabled")

	// Deprecated/Experimental: apm_config.span_derived_primary_tags is only honored
	// in serverless contexts — the Datadog Azure App Services extension (detected
	// via DD_AZURE_APP_SERVICES=1) and cmd/serverless-init (which sets
	// serverless.enabled=true before loading this config). Outside of those it is
	// silently ignored. Tracers should populate additional_metric_tags directly.
	if (serverlessenv.IsAzureAppServicesExtension() || core.GetBool("serverless.enabled")) &&
		core.IsConfigured("apm_config.span_derived_primary_tags") {
		c.SpanDerivedPrimaryTagKeys = core.GetStringSlice("apm_config.span_derived_primary_tags")
		log.Infof("span_derived_primary_tags configured (serverless): %v", c.SpanDerivedPrimaryTagKeys)
	}

	if core.IsConfigured("apm_config.extra_sample_rate") {
		c.ExtraSampleRate = core.GetFloat64("apm_config.extra_sample_rate")
	}
	if core.IsConfigured("apm_config.max_events_per_second") {
		c.MaxEPS = core.GetFloat64("apm_config.max_events_per_second")
	}
	if core.IsConfigured("apm_config.max_traces_per_second") {
		log.Warn("`apm_config.max_traces_per_second` is deprecated, please use `apm_config.target_traces_per_second` instead")
		c.TargetTPS = core.GetFloat64("apm_config.max_traces_per_second")
	}
	if core.IsConfigured("apm_config.target_traces_per_second") {
		c.TargetTPS = core.GetFloat64("apm_config.target_traces_per_second")
	}
	if core.IsConfigured("apm_config.errors_per_second") {
		c.ErrorTPS = core.GetFloat64("apm_config.errors_per_second")
	}
	if core.IsConfigured("apm_config.enable_rare_sampler") {
		c.RareSamplerEnabled = core.GetBool("apm_config.enable_rare_sampler")
	}
	if core.IsConfigured("apm_config.rare_sampler.tps") {
		c.RareSamplerTPS = core.GetInt("apm_config.rare_sampler.tps")
	}
	if core.IsConfigured("apm_config.rare_sampler.cooldown") {
		c.RareSamplerCooldownPeriod = core.GetDuration("apm_config.rare_sampler.cooldown")
	}
	if core.IsConfigured("apm_config.rare_sampler.cardinality") {
		c.RareSamplerCardinality = core.GetInt("apm_config.rare_sampler.cardinality")
	}

	if core.IsConfigured("apm_config.probabilistic_sampler.enabled") {
		c.ProbabilisticSamplerEnabled = core.GetBool("apm_config.probabilistic_sampler.enabled")
	}
	if core.IsConfigured("apm_config.probabilistic_sampler.sampling_percentage") {
		c.ProbabilisticSamplerSamplingPercentage = float32(core.GetFloat64("apm_config.probabilistic_sampler.sampling_percentage"))
	}
	if core.IsConfigured("apm_config.probabilistic_sampler.hash_seed") {
		c.ProbabilisticSamplerHashSeed = uint32(core.GetInt("apm_config.probabilistic_sampler.hash_seed"))
	}

	if core.IsConfigured("apm_config.error_tracking_standalone.enabled") {
		c.ErrorTrackingStandalone = core.GetBool("apm_config.error_tracking_standalone.enabled")
	}

	if core.IsConfigured("apm_config.max_remote_traces_per_second") {
		c.MaxRemoteTPS = core.GetFloat64("apm_config.max_remote_traces_per_second")
	}
	if k := "apm_config.features"; core.IsConfigured(k) {
		feats := core.GetStringSlice(k)
		for _, f := range feats {
			c.Features[f] = struct{}{}
		}
		if c.HasFeature("big_resource") {
			c.MaxResourceLen = 15_000
		}
		log.Infof("Found APM feature flags: %s", feats)
	}

	if k := "apm_config.ignore_resources"; core.IsConfigured(k) {
		c.Ignore["resource"] = core.GetStringSlice(k)
	}
	if k := "apm_config.max_payload_size"; core.IsConfigured(k) {
		c.MaxRequestBytes = core.GetInt64(k)
	}
	if core.IsConfigured("apm_config.trace_buffer") {
		c.TraceBuffer = core.GetInt("apm_config.trace_buffer")
	}
	if core.IsConfigured("apm_config.decoders") {
		c.Decoders = core.GetInt("apm_config.decoders")
	}
	c.MaxConnections = core.GetInt("apm_config.max_connections")
	c.DecoderTimeout = core.GetInt("apm_config.decoder_timeout")

	if k := "apm_config.replace_tags"; core.IsConfigured(k) {
		rt := make([]*config.ReplaceRule, 0)
		if err := structure.UnmarshalKey(core, k, &rt); err != nil {
			log.Errorf("Bad format for %q it should be of the form '[{\"name\": \"tag_name\",\"pattern\":\"pattern\",\"repl\":\"replace_str\"}]', error: %v", "apm_config.replace_tags", err)
		} else {
			rules, err := compileReplaceRules(rt)
			if err != nil {
				return fmt.Errorf("replace_tags: %s", err)
			}
			c.ReplaceTags = rules
		}
	}

	if core.IsConfigured("bind_host") || core.IsConfigured("apm_config.apm_non_local_traffic") {
		if core.IsConfigured("bind_host") {
			host := core.GetString("bind_host")
			c.StatsdHost = host
			c.ReceiverHost = host
		}

		// Gate on the value (not IsConfigured) so the Kubernetes binary default — applied at
		// SourceDefault by applyKubernetesContainerDefaults — still forces 0.0.0.0 over an explicit
		// bind_host, matching the historical datadog-kubernetes.yaml behavior. An explicit
		// apm_non_local_traffic: false (file/env) sets the value false and releases the override.
		if core.GetBool("apm_config.apm_non_local_traffic") {
			c.ReceiverHost = "0.0.0.0"
		}
	} else if env.IsContainerized() {
		// Automatically activate non local traffic in containerized environment if no explicit config set
		log.Info("Activating non-local traffic automatically in containerized environment, trace-agent will listen on 0.0.0.0")
		c.ReceiverHost = "0.0.0.0"
	}

	dsdConfig := dsdconfig.NewConfig(core)
	c.StatsdEnabled = dsdConfig.Enabled()
	c.StatsdPipeName = core.GetString("dogstatsd_pipe_name")
	c.StatsdSocket = core.GetString("dogstatsd_socket")
	c.WindowsPipeName = core.GetString("apm_config.windows_pipe_name")
	c.PipeBufferSize = core.GetInt("apm_config.windows_pipe_buffer_size")
	c.PipeSecurityDescriptor = core.GetString("apm_config.windows_pipe_security_descriptor")

	var grpcPort int
	if datadog := pkgconfigsetup.Datadog(); configcheck.IsEnabled(datadog) {
		grpcPort = core.GetInt(pkgconfigsetup.OTLPTracePort)
		// ADP does not own DDOT's embedded trace-agent listeners.
		if flavor.GetFlavor() != flavor.OTelAgent && !configcheck.IsTraceInternalReceiverEnabled(datadog) {
			grpcPort = 0
			if err := configcheck.ValidateDataPlaneProxy(datadog); err != nil {
				log.Errorf("Not listening on %s: %v", pkgconfigsetup.OTLPTracePort, err)
			} else {
				log.Infof("Not listening on %s because the data plane handles OTLP ingest", pkgconfigsetup.OTLPTracePort)
			}
		}
	}

	// We use a noop set of telemetry settings. This silences all warnings and metrics from the attributes translator.
	// The Datadog exporter overrides this with its own attributes translator using its own telemetry settings.
	attributesTranslator, err := attributes.NewTranslator(componenttest.NewNopTelemetrySettings())
	if err != nil {
		return err
	}

	c.OTLPReceiver = &config.OTLP{
		BindHost:               c.ReceiverHost,
		GRPCPort:               grpcPort,
		MaxRequestBytes:        c.MaxRequestBytes,
		SpanNameRemappings:     pkgconfigsetup.Datadog().GetStringMapString("otlp_config.traces.span_name_remappings"),
		SpanNameAsResourceName: core.GetBool("otlp_config.traces.span_name_as_resource_name"),
		ProbabilisticSampling:  core.GetFloat64("otlp_config.traces.probabilistic_sampler.sampling_percentage"),
		AttributesTranslator:   attributesTranslator,
		GrpcMaxRecvMsgSizeMib:  core.GetInt("otlp_config.receiver.protocols.grpc.max_recv_msg_size_mib"),
	}

	if core.IsConfigured("apm_config.install_id") {
		c.InstallSignature.Found = true
		c.InstallSignature.InstallID = core.GetString("apm_config.install_id")
	}
	if core.IsConfigured("apm_config.install_time") {
		c.InstallSignature.Found = true
		c.InstallSignature.InstallTime = core.GetInt64("apm_config.install_time")
	}
	if core.IsConfigured("apm_config.install_type") {
		c.InstallSignature.Found = true
		c.InstallSignature.InstallType = core.GetString("apm_config.install_type")
	}
	applyOrCreateInstallSignature(c)

	if core.GetBool("apm_config.telemetry.enabled") {
		c.TelemetryConfig.Enabled = true
		c.TelemetryConfig.Endpoints = []*config.Endpoint{{
			Host:   utils.GetMainEndpoint(pkgconfigsetup.Datadog(), config.TelemetryEndpointPrefix, "apm_config.telemetry.dd_url"),
			APIKey: c.Endpoints[0].APIKey,
		}}
		c.TelemetryConfig.Endpoints = appendEndpoints(c.TelemetryConfig.Endpoints, "apm_config.telemetry.additional_endpoints")
	}
	c.Obfuscation = new(config.ObfuscationConfig)
	c.Obfuscation.ES.Enabled = pkgconfigsetup.Datadog().GetBool("apm_config.obfuscation.elasticsearch.enabled")
	c.Obfuscation.ES.KeepValues = pkgconfigsetup.Datadog().GetStringSlice("apm_config.obfuscation.elasticsearch.keep_values")
	c.Obfuscation.ES.ObfuscateSQLValues = pkgconfigsetup.Datadog().GetStringSlice("apm_config.obfuscation.elasticsearch.obfuscate_sql_values")
	c.Obfuscation.OpenSearch.Enabled = pkgconfigsetup.Datadog().GetBool("apm_config.obfuscation.opensearch.enabled")
	c.Obfuscation.OpenSearch.KeepValues = pkgconfigsetup.Datadog().GetStringSlice("apm_config.obfuscation.opensearch.keep_values")
	c.Obfuscation.OpenSearch.ObfuscateSQLValues = pkgconfigsetup.Datadog().GetStringSlice("apm_config.obfuscation.opensearch.obfuscate_sql_values")
	c.Obfuscation.Mongo.Enabled = pkgconfigsetup.Datadog().GetBool("apm_config.obfuscation.mongodb.enabled")
	c.Obfuscation.Mongo.KeepValues = pkgconfigsetup.Datadog().GetStringSlice("apm_config.obfuscation.mongodb.keep_values")
	c.Obfuscation.Mongo.ObfuscateSQLValues = pkgconfigsetup.Datadog().GetStringSlice("apm_config.obfuscation.mongodb.obfuscate_sql_values")
	c.Obfuscation.SQLExecPlan.Enabled = pkgconfigsetup.Datadog().GetBool("apm_config.obfuscation.sql_exec_plan.enabled")
	c.Obfuscation.SQLExecPlan.KeepValues = pkgconfigsetup.Datadog().GetStringSlice("apm_config.obfuscation.sql_exec_plan.keep_values")
	c.Obfuscation.SQLExecPlan.ObfuscateSQLValues = pkgconfigsetup.Datadog().GetStringSlice("apm_config.obfuscation.sql_exec_plan.obfuscate_sql_values")
	c.Obfuscation.SQLExecPlanNormalize.Enabled = pkgconfigsetup.Datadog().GetBool("apm_config.obfuscation.sql_exec_plan_normalize.enabled")
	c.Obfuscation.SQLExecPlanNormalize.KeepValues = pkgconfigsetup.Datadog().GetStringSlice("apm_config.obfuscation.sql_exec_plan_normalize.keep_values")
	c.Obfuscation.SQLExecPlanNormalize.ObfuscateSQLValues = pkgconfigsetup.Datadog().GetStringSlice("apm_config.obfuscation.sql_exec_plan_normalize.obfuscate_sql_values")
	c.Obfuscation.HTTP.RemoveQueryString = pkgconfigsetup.Datadog().GetBool("apm_config.obfuscation.http.remove_query_string")
	c.Obfuscation.HTTP.RemovePathDigits = pkgconfigsetup.Datadog().GetBool("apm_config.obfuscation.http.remove_paths_with_digits")
	c.Obfuscation.RemoveStackTraces = pkgconfigsetup.Datadog().GetBool("apm_config.obfuscation.remove_stack_traces")
	if c.Obfuscation.RemoveStackTraces {
		if err = addReplaceRule(c, "error.stack", `(?s).*`, "?"); err != nil {
			return err
		}
		if err = addReplaceRule(c, "exception.stacktrace", `(?s).*`, "?"); err != nil {
			return err
		}
	}
	c.Obfuscation.Memcached.Enabled = pkgconfigsetup.Datadog().GetBool("apm_config.obfuscation.memcached.enabled")
	c.Obfuscation.Memcached.KeepCommand = pkgconfigsetup.Datadog().GetBool("apm_config.obfuscation.memcached.keep_command")
	c.Obfuscation.Redis.Enabled = pkgconfigsetup.Datadog().GetBool("apm_config.obfuscation.redis.enabled")
	c.Obfuscation.Redis.RemoveAllArgs = pkgconfigsetup.Datadog().GetBool("apm_config.obfuscation.redis.remove_all_args")
	c.Obfuscation.Valkey.Enabled = pkgconfigsetup.Datadog().GetBool("apm_config.obfuscation.valkey.enabled")
	c.Obfuscation.Valkey.RemoveAllArgs = pkgconfigsetup.Datadog().GetBool("apm_config.obfuscation.valkey.remove_all_args")
	c.Obfuscation.CreditCards.Enabled = pkgconfigsetup.Datadog().GetBool("apm_config.obfuscation.credit_cards.enabled")
	c.Obfuscation.CreditCards.Luhn = pkgconfigsetup.Datadog().GetBool("apm_config.obfuscation.credit_cards.luhn")
	c.Obfuscation.CreditCards.KeepValues = pkgconfigsetup.Datadog().GetStringSlice("apm_config.obfuscation.credit_cards.keep_values")
	c.Obfuscation.Cache.Enabled = pkgconfigsetup.Datadog().GetBool("apm_config.obfuscation.cache.enabled")
	c.Obfuscation.Cache.MaxSize = pkgconfigsetup.Datadog().GetInt64("apm_config.obfuscation.cache.max_size")

	if core.IsConfigured("apm_config.filter_tags.require") {
		tags := core.GetStringSlice("apm_config.filter_tags.require")
		for _, tag := range tags {
			c.RequireTags = append(c.RequireTags, splitTag(tag))
		}
	}
	if core.IsConfigured("apm_config.filter_tags.reject") {
		tags := core.GetStringSlice("apm_config.filter_tags.reject")
		for _, tag := range tags {
			c.RejectTags = append(c.RejectTags, splitTag(tag))
		}
	}

	if pkgconfigsetup.Datadog().IsConfigured("apm_config.filter_tags_regex.require") {
		tags := pkgconfigsetup.Datadog().GetStringSlice("apm_config.filter_tags_regex.require")
		for _, tag := range tags {
			splitTag := splitTagRegex(tag)
			if containsKey(c.RequireTags, splitTag.K) {
				// RequireTags already has this tag, so skip the regexp.
				continue
			}
			c.RequireTagsRegex = append(c.RequireTagsRegex, splitTag)
		}
	}
	if pkgconfigsetup.Datadog().IsConfigured("apm_config.filter_tags_regex.reject") {
		tags := pkgconfigsetup.Datadog().GetStringSlice("apm_config.filter_tags_regex.reject")
		for _, tag := range tags {
			splitTag := splitTagRegex(tag)
			if containsKey(c.RejectTags, splitTag.K) {
				// RejectTags already has this tag, so skip the regexp.
				continue
			}
			c.RejectTagsRegex = append(c.RejectTagsRegex, splitTag)
		}
	}

	// undocumented writers
	for key, cfg := range map[string]*config.WriterConfig{
		"apm_config.trace_writer": c.TraceWriter,
		"apm_config.stats_writer": c.StatsWriter,
	} {
		ddcfg := pkgconfigsetup.Datadog()
		if err := structure.UnmarshalKey(ddcfg, key, cfg); err != nil {
			log.Errorf("Error reading writer config %q: %v", key, err)
		}
	}
	if core.IsConfigured("apm_config.connection_reset_interval") {
		c.ConnectionResetInterval = getDuration(core.GetInt("apm_config.connection_reset_interval"))
	}
	// Default of 4 was chosen through experimentation, but may not be the optimal value.
	c.MaxSenderRetries = core.GetInt("apm_config.max_sender_retries")
	if core.IsConfigured("secret_refresh_on_api_key_failure_interval") {
		// Use the global secret refresh interval for throttling API key refresh at the sender level
		c.APIKeyRefreshThrottleInterval = time.Duration(core.GetInt("secret_refresh_on_api_key_failure_interval")) * time.Minute
	}
	if core.IsConfigured("apm_config.sync_flushing") {
		c.SynchronousFlushing = core.GetBool("apm_config.sync_flushing")
	}

	// undocumented deprecated
	if core.IsConfigured("apm_config.analyzed_rate_by_service") {
		rateByService := make(map[string]float64)
		cfg := pkgconfigsetup.Datadog()
		if err := structure.UnmarshalKey(cfg, "apm_config.analyzed_rate_by_service", &rateByService); err != nil {
			return err
		}
		c.AnalyzedRateByServiceLegacy = rateByService
		if len(rateByService) > 0 {
			log.Warn("analyzed_rate_by_service is deprecated, please use analyzed_spans instead")
		}
	}
	// undocumented
	if k := "apm_config.analyzed_spans"; core.IsConfigured(k) {
		for key, rate := range core.GetStringMap("apm_config.analyzed_spans") {
			serviceName, operationName, err := parseServiceAndOp(key)
			if err != nil {
				log.Errorf("Error parsing names: %v", err)
				continue
			}
			if floatrate, err := toFloat64(rate); err != nil {
				log.Errorf("Invalid value for apm_config.analyzed_spans: %v", err)
			} else {
				if _, ok := c.AnalyzedSpansByService[serviceName]; !ok {
					c.AnalyzedSpansByService[serviceName] = make(map[string]float64)
				}
				c.AnalyzedSpansByService[serviceName][operationName] = floatrate
			}
		}
	}

	// undocumented
	if core.IsConfigured("apm_config.dd_agent_bin") {
		c.DDAgentBin = core.GetString("apm_config.dd_agent_bin")
	}

	if err := loadDeprecatedValues(c); err != nil {
		return err
	}
	// Normalize like utils.BuildURLWithPrefix: the EVP and AI Guard proxies use
	// c.Site directly as a host, so stray whitespace or case would break them.
	c.Site = strings.ToLower(strings.TrimSpace(core.GetString("site")))
	if c.Site == "" {
		c.Site = constants.DefaultSite
	}
	if v := core.GetInt("apm_config.max_catalog_entries"); v > 0 {
		c.MaxCatalogEntries = v
	}
	if k := "apm_config.profiling_dd_url"; core.IsConfigured(k) {
		c.ProfilingProxy.DDURL = core.GetString(k)
	}
	if c.ProfilingProxy.DDURL == "" {
		// Resolve the implicit URL here to keep config dependencies out of pkg/trace.
		c.ProfilingProxy.DDURL = utils.BuildURLWithPrefix(config.ProfilingEndpointPrefix, c.Site) + config.ProfilingEndpointPath
	}
	if k := "apm_config.profiling_additional_endpoints"; core.IsConfigured(k) {
		c.ProfilingProxy.AdditionalEndpoints = core.GetStringMapStringSlice(k)
	}
	if !core.GetBool("apm_config.profiling_send_to_main_endpoint") {
		c.ProfilingProxy.MainEndpointMode = config.ProfilingMainEndpointSkip
	}
	if k := "apm_config.profiling_receiver_timeout"; core.IsConfigured(k) {
		c.ProfilingProxy.ReceiverTimeout = core.GetInt(k)
	}
	c.ProfilingProxy.MaxRequestBytes = int64(core.GetInt("apm_config.profiling_max_request_bytes"))

	logsEnabled := core.GetBool("logs_enabled") || core.GetBool("log_enabled")
	logsConfigured := core.IsConfigured("logs_enabled") || core.IsConfigured("log_enabled")
	c.DebuggerLogsEnabled = logsEnabled || !logsConfigured || core.GetBool("apm_config.debugger_logs_enabled_override")
	if k := "apm_config.debugger_dd_url"; core.IsConfigured(k) {
		c.DebuggerProxy.DDURL = core.GetString(k)
	}
	if c.DebuggerProxy.DDURL == "" {
		// Resolve the implicit URL here to keep config dependencies out of pkg/trace.
		c.DebuggerProxy.DDURL = utils.BuildURLWithPrefix(config.DebuggerLogsEndpointPrefix, c.Site) + config.DebuggerLogsEndpointPath
	}
	if k := "apm_config.debugger_api_key"; core.IsConfigured(k) {
		c.DebuggerProxy.APIKey = core.GetString(k)
	}
	if k := "apm_config.debugger_additional_endpoints"; core.IsConfigured(k) {
		c.DebuggerProxy.AdditionalEndpoints = core.GetStringMapStringSlice(k)
	}
	if k := "apm_config.debugger_diagnostics_dd_url"; core.IsConfigured(k) {
		c.DebuggerIntakeProxy.DDURL = core.GetString(k)
	}
	if c.DebuggerIntakeProxy.DDURL == "" {
		// Resolve the implicit URL here to keep config dependencies out of pkg/trace.
		c.DebuggerIntakeProxy.DDURL = utils.BuildURLWithPrefix(config.DebuggerIntakeEndpointPrefix, c.Site) + config.DebuggerIntakeEndpointPath
	}
	if k := "apm_config.debugger_diagnostics_api_key"; core.IsConfigured(k) {
		c.DebuggerIntakeProxy.APIKey = core.GetString(k)
	}
	if k := "apm_config.debugger_diagnostics_additional_endpoints"; core.IsConfigured(k) {
		c.DebuggerIntakeProxy.AdditionalEndpoints = core.GetStringMapStringSlice(k)
	}
	if k := "apm_config.symdb_dd_url"; core.IsConfigured(k) {
		c.SymDBProxy.DDURL = core.GetString(k)
	}
	if c.SymDBProxy.DDURL == "" {
		// Resolve the implicit URL here to keep config dependencies out of pkg/trace.
		c.SymDBProxy.DDURL = utils.BuildURLWithPrefix(config.DebuggerIntakeEndpointPrefix, c.Site) + config.DebuggerIntakeEndpointPath
	}
	if k := "apm_config.symdb_api_key"; core.IsConfigured(k) {
		c.SymDBProxy.APIKey = core.GetString(k)
	}
	if k := "apm_config.symdb_additional_endpoints"; core.IsConfigured(k) {
		c.SymDBProxy.AdditionalEndpoints = core.GetStringMapStringSlice(k)
	}
	c.EVPProxy.Enabled = core.GetBool("evp_proxy_config.enabled")
	if k := "evp_proxy_config.dd_url"; core.IsConfigured(k) {
		c.EVPProxy.DDURL = core.GetString(k)
	}
	if k := "evp_proxy_config.api_key"; core.IsConfigured(k) {
		c.EVPProxy.APIKey = core.GetString(k)
	}
	c.EVPProxy.ApplicationKey = utils.SanitizeAPIKey(core.GetString("app_key"))
	if k := "evp_proxy_config.additional_endpoints"; core.IsConfigured(k) {
		c.EVPProxy.AdditionalEndpoints = core.GetStringMapStringSlice(k)
	}
	c.EVPProxy.MaxPayloadSize = core.GetInt64("evp_proxy_config.max_payload_size")
	if k := "evp_proxy_config.receiver_timeout"; core.IsConfigured(k) {
		c.EVPProxy.ReceiverTimeout = core.GetInt(k)
	}
	c.OpenLineageProxy.Enabled = core.GetBool("ol_proxy_config.enabled")
	if k := "ol_proxy_config.dd_url"; core.IsConfigured(k) {
		c.OpenLineageProxy.DDURL = core.GetString(k)
	}
	if c.OpenLineageProxy.DDURL == "" {
		// Resolve the implicit URL here to keep config dependencies out of pkg/trace.
		c.OpenLineageProxy.DDURL = utils.BuildURLWithPrefix(config.OpenLineageEndpointPrefix, c.Site) + config.OpenLineageEndpointPath
	}
	if k := "ol_proxy_config.api_key"; core.IsConfigured(k) {
		c.OpenLineageProxy.APIKey = core.GetString(k)
	}
	if k := "ol_proxy_config.additional_endpoints"; core.IsConfigured(k) {
		c.OpenLineageProxy.AdditionalEndpoints = core.GetStringMapStringSlice(k)
	}
	c.OpenLineageProxy.APIVersion = core.GetInt("ol_proxy_config.api_version")
	if k := "apm_config.debug_v1_payloads"; core.IsConfigured(k) {
		c.DebugV1Payloads = core.GetBool("apm_config.debug_v1_payloads")
	}
	if k := "apm_config.mode"; core.IsConfigured(k) {
		c.APMMode = normalizeAPMMode(core.GetString(k))
	}
	c.OTelGateway = core.GetBool("otelcollector.gateway.mode")
	c.SendAllInternalStats = core.GetBool("apm_config.send_all_internal_stats") // default is false
	c.DebugServerPort = core.GetInt("apm_config.debug.port")
	c.DebugServerHost = pkgconfighelper.APMDebugHost(core)
	c.ContainerTagsBuffer = core.GetBool("apm_config.enable_container_tags_buffer")
	c.AdditionalProfileTags = core.GetStringMapString("apm_config.additional_profile_tags")
	return nil
}

// loadDeprecatedValues loads a set of deprecated values which are kept for
// backwards compatibility with Agent 5. These should eventually be removed.
// TODO(x): remove them gradually or fully in a future release.
func loadDeprecatedValues(c *config.AgentConfig) error {
	cfg := pkgconfigsetup.Datadog()
	if cfg.IsConfigured("apm_config.bucket_size_seconds") {
		d := time.Duration(cfg.GetInt("apm_config.bucket_size_seconds"))
		c.BucketInterval = d * time.Second
	}
	if cfg.IsConfigured("apm_config.receiver_timeout") {
		c.ReceiverTimeout = cfg.GetInt("apm_config.receiver_timeout")
	}
	if cfg.IsConfigured("apm_config.watchdog_check_delay") {
		d := time.Duration(cfg.GetInt("apm_config.watchdog_check_delay"))
		c.WatchdogInterval = d * time.Second
	}
	if cfg.IsConfigured("apm_config.disable_rare_sampler") {
		log.Warn("apm_config.disable_rare_sampler/DD_APM_DISABLE_RARE_SAMPLER is deprecated and the rare sampler is now disabled by default. To enable the rare sampler use apm_config.enable_rare_sampler or DD_APM_ENABLE_RARE_SAMPLER")
	}
	return nil
}

// addReplaceRule adds the specified replace rule to the agent configuration. If the pattern fails
// to compile as valid regexp, it exits the application with status code 1.
func addReplaceRule(c *config.AgentConfig, tag, pattern, repl string) error {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return fmt.Errorf("error adding replace rule: %s", err)
	}
	c.ReplaceTags = append(c.ReplaceTags, &config.ReplaceRule{
		Name:    tag,
		Pattern: pattern,
		Re:      re,
		Repl:    repl,
	})

	return nil
}

// compileReplaceRules compiles the regular expressions found in the replace rules and
// returns the rules to apply. Rules named "env" are validated but dropped: the span env
// can be used as the env for sampling and stats, so replace rules must not change it.
// If it fails it returns the first error.
func compileReplaceRules(rules []*config.ReplaceRule) ([]*config.ReplaceRule, error) {
	kept := make([]*config.ReplaceRule, 0, len(rules))
	for _, r := range rules {
		if r.Name == "" {
			return nil, errors.New(`all rules must have a "name" property (use "*" to target all)`)
		}
		if r.Pattern == "" {
			return nil, errors.New(`all rules must have a "pattern"`)
		}
		re, err := regexp.Compile(r.Pattern)
		if err != nil {
			return nil, fmt.Errorf("key %q: %s", r.Name, err)
		}
		r.Re = re
		if r.Name == "env" {
			log.Errorf("Ignoring the apm_config.replace_tags rule for \"env\" with pattern %q: replace tags cannot change the env, as it is used for sampling and stats. Set the env in the tracer instead, see https://docs.datadoghq.com/getting_started/tracing/#environment-name and https://github.com/DataDog/datadog-agent/issues/21253 for more details.", r.Pattern)
			continue
		}
		kept = append(kept, r)
	}
	return kept, nil
}

// getDuration returns the duration of the provided value in seconds
func getDuration(seconds int) time.Duration {
	return time.Duration(seconds) * time.Second
}

func parseServiceAndOp(name string) (string, string, error) {
	splits := strings.Split(name, "|")
	if len(splits) != 2 {
		return "", "", fmt.Errorf("bad format for operation name and service name in: %s, it should have format: service_name|operation_name", name)
	}
	return splits[0], splits[1], nil
}

func toFloat64(val interface{}) (float64, error) {
	switch v := val.(type) {
	case float64:
		return v, nil
	case float32:
		return float64(v), nil
	case int:
		return float64(v), nil
	case int32:
		return float64(v), nil
	case int64:
		return float64(v), nil
	case uint:
		return float64(v), nil
	case uint32:
		return float64(v), nil
	case uint64:
		return float64(v), nil
	case string:
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return 0, err
		}
		return f, nil
	default:
		return 0, fmt.Errorf("%v can not be converted to float64", val)
	}
}

// containsKey return true if slice of tag contains tag with the specified key.
func containsKey(t []*config.Tag, k string) bool {
	for _, tag := range t {
		if tag.K == k {
			return true
		}
	}
	return false
}

// splitTag splits a "k:v" formatted string and returns a Tag.
func splitTag(tag string) *config.Tag {
	parts := strings.SplitN(tag, ":", 2)
	kv := &config.Tag{
		K: strings.TrimSpace(parts[0]),
	}
	if len(parts) > 1 {
		if v := strings.TrimSpace(parts[1]); v != "" {
			kv.V = v
		}
	}
	return kv
}

// splitTag splits a "k:v" formatted string and returns a TagRegex.
func splitTagRegex(tag string) *config.TagRegex {
	parts := strings.SplitN(tag, ":", 2)
	kv := &config.TagRegex{
		K: strings.TrimSpace(parts[0]),
	}
	if len(parts) > 1 {
		v := strings.TrimSpace(parts[1])
		re, err := regexp.Compile(v)
		if err != nil {
			log.Errorf("Invalid regex pattern in tag filter: %q:%q", kv.K, v)
			return nil
		}
		kv.V = re
	}
	return kv
}

// validate validates if the current configuration is good for the agent to start with.
func validate(c *config.AgentConfig, core corecompcfg.Component) error {
	if len(c.Endpoints) == 0 || c.Endpoints[0].APIKey == "" {
		return config.ErrMissingAPIKey
	}
	// Fail closed: skipping the main endpoint must never leave the trace and
	// stats writers without a destination.
	if c.SkipMainEndpoint && !c.HasWriterDestination() {
		return config.ErrNoWriterEndpoint
	}
	if c.DDAgentBin == "" {
		return errors.New("agent binary path not set")
	}

	if c.Hostname == "" && !core.GetBool("serverless.enabled") {
		if err := hostname(c); err != nil {
			return err
		}
	}
	return nil
}

// SetHandler returns handler for runtime configuration changes.
func SetHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			httpError(w, http.StatusMethodNotAllowed, fmt.Errorf("%s method not allowed, only %s", req.Method, http.MethodPost))
			return
		}
		for key, values := range req.URL.Query() {
			if len(values) == 0 {
				continue
			}
			value := html.UnescapeString(values[len(values)-1])
			switch key {
			case "log_level":
				// Note: This endpoint is used by remote-config to set the log level dynamically
				// Please make sure to reach out to this team before removing it.
				lvl := strings.ToLower(value)
				if lvl == "warning" {
					lvl = "warn"
				}
				if err := utils.SetLogLevel(lvl, pkgconfigsetup.Datadog(), model.SourceAgentRuntime); err != nil {
					httpError(w, http.StatusInternalServerError, err)
					return
				}
				log.Infof("Switched log level to %s", lvl)
			default:
				log.Infof("Unsupported config change requested (key: %q).", key)
			}
		}
	})
}

func httpError(w http.ResponseWriter, status int, err error) {
	http.Error(w, fmt.Sprintf(`{"error": %q}`, err.Error()), status)
}

func isObsPipelineEnabled(core corecompcfg.Component) (bool, string) {
	if core.GetBool("observability_pipelines_worker.traces.enabled") {
		return true, "observability_pipelines_worker"
	}
	if core.GetBool("vector.traces.enabled") {
		return true, "vector"
	}
	return false, "observability_pipelines_worker"
}
