// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package inventoryagentimpl implements a component to generate the 'datadog_agent' metadata payload for inventory.
package inventoryagentimpl

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	api "github.com/DataDog/datadog-agent/comp/api/api/def"
	"github.com/DataDog/datadog-agent/comp/core/config"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	"github.com/DataDog/datadog-agent/comp/core/status"
	sysprobeconfig "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/comp/metadata/internal/agentmetadata"
	"github.com/DataDog/datadog-agent/comp/metadata/internal/util"
	iainterface "github.com/DataDog/datadog-agent/comp/metadata/inventoryagent/def"
	runnerdef "github.com/DataDog/datadog-agent/comp/metadata/runner/def"
	"github.com/DataDog/datadog-agent/pkg/config/create"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	configFetcher "github.com/DataDog/datadog-agent/pkg/config/fetcher"
	sysprobeConfigFetcher "github.com/DataDog/datadog-agent/pkg/config/fetcher/sysprobe"
	"github.com/DataDog/datadog-agent/pkg/config/fetcher/tracers"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/fips"
	pkgremoteflags "github.com/DataDog/datadog-agent/pkg/remoteflags"
	"github.com/DataDog/datadog-agent/pkg/serializer"
	"github.com/DataDog/datadog-agent/pkg/serializer/marshaler"
	ecsmeta "github.com/DataDog/datadog-agent/pkg/util/ecs/metadata"
	httputils "github.com/DataDog/datadog-agent/pkg/util/http"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/util/scrubber"
	"github.com/DataDog/datadog-agent/pkg/util/uuid"
)

var (
	// for testing
	fetchSecuritySetting     = configFetcher.SecurityAgentSetting
	fetchProcessSetting      = configFetcher.ProcessAgentSetting
	fetchTraceConfig         = configFetcher.TraceAgentConfig
	fetchSystemProbeSetting  = sysprobeConfigFetcher.SystemProbeSetting
	fetchSystemProbeFilename = getSystemProbeFilename
)

type inventoryagent struct {
	util.InventoryPayload

	data         *agentmetadata.Data
	log          log.Component
	conf         config.Component
	secrets      secrets.Component
	sysprobeConf option.Option[sysprobeconfig.Component]
	client       ipc.HTTPClient
}

// Requires defines the dependencies for the inventoryagent component
type Requires struct {
	compdef.In

	Log            log.Component
	Config         config.Component
	SysProbeConfig option.Option[sysprobeconfig.Component]
	Serializer     serializer.MetricSerializer
	IPCClient      ipc.HTTPClient
	Hostname       hostnameinterface.Component
	Secrets        secrets.Component `optional:"true"`
}

// Provides defines the output of the inventoryagent component
type Provides struct {
	Comp                 iainterface.Component
	Provider             runnerdef.Provider
	FlareProvider        flaretypes.Provider
	StatusHeaderProvider status.HeaderInformationProvider
	Endpoint             api.AgentEndpointProvider
	// Subscriber registers the remote flag handler dropping full_configuration.
	Subscriber pkgremoteflags.RemoteFlagSubscriber `group:"remoteFlagSubscriber"`
}

// NewComponent creates a new inventoryagent component
func NewComponent(deps Requires) Provides {
	ia := &inventoryagent{
		data:         agentmetadata.NewData(deps.Config, deps.Log, deps.Hostname),
		conf:         deps.Config,
		log:          deps.Log,
		sysprobeConf: deps.SysProbeConfig,
		secrets:      deps.Secrets,
		client:       deps.IPCClient,
	}
	ia.InventoryPayload = util.CreateInventoryPayload(deps.Config, deps.Log, deps.Serializer, ia.getPayload, "agent.json")

	if ia.Enabled {
		ia.data.Init()
		// We want to be notified when the configuration is updated
		deps.Config.OnUpdate(func(_ string, _ model.Source, _, _ any, _ uint64, _ model.Source) { ia.Refresh() })
	}

	return Provides{
		Comp:                 ia,
		Provider:             ia.MetadataProvider(),
		FlareProvider:        ia.FlareProvider(),
		StatusHeaderProvider: status.NewHeaderInformationProvider(ia),
		Endpoint:             api.NewAgentEndpointProvider(ia.writePayloadAsJSON, "/metadata/inventory-agent", "GET"),
		Subscriber:           newFullConfigFlagHandler(deps.Config, deps.Log),
	}
}

func scrub(s string) string {
	// Errors come from internal use of a Reader interface. Since we are reading from a buffer, no errors
	// are possible.
	scrubString, _ := scrubber.ScrubString(s)
	return scrubString
}

type configGetter interface {
	GetBool(string) bool
	GetInt(string) int
	GetString(string) string
}

type zeroConfigGetter struct{}

func (z *zeroConfigGetter) GetBool(string) bool     { return false }
func (z *zeroConfigGetter) GetInt(string) int       { return 0 }
func (z *zeroConfigGetter) GetString(string) string { return "" }

// remoteSettings reads booleans and numbers one at a time from another agent process, which serves them without
// building, serializing and scrubbing its whole configuration. Strings are always read from the local configuration.
// A failed request falls back to the local configuration for that value. When the very first request fails, the
// process is considered unreachable and every value is read locally, so a process that isn't running costs a single
// request.
type remoteSettings struct {
	fetch       func(key string) (interface{}, error)
	local       configGetter
	reached     bool
	unreachable bool
}

func (ia *inventoryagent) newRemoteSettings(localConf model.Reader, settingFetcher func(model.Reader, ipc.HTTPClient, string) (interface{}, error)) *remoteSettings {
	return &remoteSettings{
		fetch: func(key string) (interface{}, error) { return settingFetcher(localConf, ia.client, key) },
		local: localConf,
	}
}

func (r *remoteSettings) get(key string) (interface{}, bool) {
	if r.unreachable {
		return nil, false
	}
	value, err := r.fetch(key)
	if err != nil {
		r.unreachable = !r.reached
		return nil, false
	}
	r.reached = true
	return value, true
}

func (r *remoteSettings) GetBool(key string) bool {
	if value, ok := r.get(key); ok {
		if b, isBool := value.(bool); isBool {
			return b
		}
	}
	return r.local.GetBool(key)
}

func (r *remoteSettings) GetInt(key string) int {
	if value, ok := r.get(key); ok {
		// JSON numbers are decoded as float64
		if f, isNumber := value.(float64); isNumber {
			return int(f)
		}
	}
	return r.local.GetInt(key)
}

func (r *remoteSettings) GetString(key string) string {
	return r.local.GetString(key)
}

// getCorrectConfig tries to fetch the configuration from another process. It returns a new
// configuration object on success and the local config upon failure.
func (ia *inventoryagent) getCorrectConfig(name string, localConf model.Reader, configFetcher func(config model.Reader, client ipc.HTTPClient) (string, error)) configGetter {
	// We query the configuration from another agent itself to have accurate data. If the other process isn't
	// available we fallback on the current configuration.
	if remoteConfig, err := configFetcher(localConf, ia.client); err == nil {
		// Build a config object from the fetched YAML only. No env var is bound on this config,
		// so the current process's environment variables are not applied
		// and the values reflect the remote process's YAML exactly. A dynamic schema is used since
		// the remote config's keys are not part of this freshly created config's schema.
		cfg := create.NewConfig(name)
		cfg.SetTestOnlyDynamicSchema(true)
		cfg.SetConfigType("yaml")
		cfg.BuildSchema()
		if perr := cfg.ReadConfig(strings.NewReader(remoteConfig)); perr != nil {
			ia.log.Errorf("Could not parse '%s' configuration: %s", name, perr)
		} else {
			return cfg
		}
	}
	return localConf
}

func (ia *inventoryagent) fetchCoreAgentMetadata() {
	cfgSlice := func(name string) []string {
		if ia.conf.IsConfigured(name) {
			ss := ia.conf.GetStringSlice(name)
			rv := make([]string, len(ss))
			for i, s := range ss {
				rv[i] = scrub(s)
			}
			return rv
		}
		return []string{}
	}

	ia.data.Set("config_dd_url", scrub(ia.conf.GetString("dd_url")))
	ia.data.Set("config_site", scrub(ia.conf.GetString("site")))
	ia.data.Set("config_logs_dd_url", scrub(ia.conf.GetString("logs_config.logs_dd_url")))
	ia.data.Set("config_logs_socks5_proxy_address", scrub(ia.conf.GetString("logs_config.socks5_proxy_address")))
	ia.data.Set("config_no_proxy", cfgSlice("proxy.no_proxy"))
	ia.data.Set("config_process_dd_url", scrub(ia.conf.GetString("process_config.process_dd_url")))
	ia.data.Set("config_proxy_http", scrub(ia.conf.GetString("proxy.http")))
	ia.data.Set("config_proxy_https", scrub(ia.conf.GetString("proxy.https")))
	ia.data.Set("feature_logs_enabled", ia.conf.GetBool("logs_enabled"))
	ia.data.Set("feature_private_action_runner_enabled", ia.conf.GetBool("private_action_runner.enabled") && ia.conf.GetBool("private_action_runner.split_enabled"))
	ia.data.Set("feature_imdsv2_enabled", ia.conf.GetBool("ec2_prefer_imdsv2"))
	ia.data.Set("feature_remote_configuration_enabled", configutils.IsRemoteConfigEnabled(ia.conf))
	ia.data.Set("feature_remote_updates_enabled", ia.conf.GetBool("remote_updates"))
	ia.data.Set("feature_infra_enabled", ia.conf.GetBool("enable_payloads.series"))
	ia.data.Set("feature_autoscaling_cluster_enabled", ia.conf.GetBool("autoscaling.cluster.enabled"))
	ia.data.Set("feature_data_plane_enabled", ia.conf.GetBool("data_plane.enabled"))
	ia.data.Set("feature_container_images_enabled", ia.conf.GetBool("container_image.enabled"))
	ia.data.Set("feature_network_path_remote_config_enabled", ia.conf.GetBool("network_path.remote_config.enabled"))
	ia.data.Set("feature_network_path_connections_monitoring_enabled", ia.conf.GetBool("network_path.connections_monitoring.enabled"))

	ia.data.Set("feature_csm_vm_containers_enabled", ia.conf.GetBool("sbom.enabled") && ia.conf.GetBool("container_image.enabled") && ia.conf.GetBool("sbom.container_image.enabled"))
	ia.data.Set("feature_csm_vm_hosts_enabled", ia.conf.GetBool("sbom.enabled") && ia.conf.GetBool("sbom.host.enabled"))

	ia.data.Set("fleet_policies_applied", ia.conf.GetStringSlice("fleet_layers"))

	// Synthetics
	ia.data.Set("feature_synthetics_collector_enabled", ia.conf.GetBool("synthetics.collector.enabled"))

	// ECS Fargate
	ia.fetchECSFargateAgentMetadata()

	// EKS Fargate
	eksFargate := ia.conf.GetBool("eks_fargate")
	ia.data.Set("config_eks_fargate", eksFargate)
	if eksFargate {
		ia.data.Set("eks_fargate_cluster_name", ia.conf.GetString("cluster_name"))
	}

	// FIPS mode
	if val, err := fips.Enabled(); err == nil {
		ia.data.Set("fips_mode", val)
	} else {
		ia.data.Set("fips_mode", false)
		ia.log.Warnf("could not check if fips is enabled: %s", err)
	}
}

func (ia *inventoryagent) fetchSecurityAgentMetadata() {
	securityCfg := ia.newRemoteSettings(ia.conf, fetchSecuritySetting)

	ia.data.Set("feature_cspm_enabled", securityCfg.GetBool("compliance_config.enabled"))
	ia.data.Set("feature_cspm_host_benchmarks_enabled", securityCfg.GetBool("compliance_config.enabled") && securityCfg.GetBool("compliance_config.host_benchmarks.enabled"))
}

func (ia *inventoryagent) fetchTraceAgentMetadata() {
	traceCfg := ia.getCorrectConfig("trace-agent", ia.conf, fetchTraceConfig)

	ia.data.Set("config_apm_dd_url", scrub(traceCfg.GetString("apm_config.apm_dd_url")))
	ia.data.Set("feature_apm_enabled", traceCfg.GetBool("apm_config.enabled"))
}

func (ia *inventoryagent) fetchProcessAgentMetadata() {
	processCfg := ia.newRemoteSettings(ia.conf, fetchProcessSetting)

	ia.data.Set("feature_process_enabled", processCfg.GetBool("process_config.process_collection.enabled"))
	ia.data.Set("feature_processes_container_enabled", processCfg.GetBool("process_config.container_collection.enabled"))
	ia.data.Set("feature_process_language_detection_enabled", processCfg.GetBool("language_detection.enabled"))
}

func (ia *inventoryagent) fetchSystemProbeMetadata() {
	var sysProbeConf configGetter
	localSysProbeConf, isSet := ia.sysprobeConf.Get()
	if isSet {
		// If we can fetch the configuration from the system-probe process, we use it. If not we fallback on the
		// local instance.
		sysProbeConf = ia.newRemoteSettings(localSysProbeConf, fetchSystemProbeSetting)
	} else {
		// If the system-probe configuration is not loaded we fallback on zero value for all metadata
		sysProbeConf = &zeroConfigGetter{}
	}

	// Cloud Workload Security / system-probe

	ia.data.Set("feature_cws_enabled", sysProbeConf.GetBool("runtime_security_config.enabled"))
	ia.data.Set("feature_cws_security_profiles_enabled", sysProbeConf.GetBool("runtime_security_config.activity_dump.enabled"))
	ia.data.Set("feature_cws_remote_config_enabled", sysProbeConf.GetBool("runtime_security_config.remote_configuration.enabled"))
	ia.data.Set("feature_cws_network_enabled", sysProbeConf.GetBool("event_monitoring_config.network.enabled"))

	// Service monitoring / system-probe

	ia.data.Set("feature_networks_enabled", sysProbeConf.GetBool("network_config.enabled"))
	ia.data.Set("feature_traceroute_enabled", sysProbeConf.GetBool("traceroute.enabled"))

	// These USM-derived flags reflect billing intent. Discovery service
	// map mode internally force-enables service_monitoring_config.enabled
	// and the TLS protocol keys so the USM monitor can start in restricted
	// mode, but the user has not opted into paid USM — so we report all
	// of these as false. Mutually exclusive with paid USM at this point
	// because adjustDiscovery flips discovery.service_map.enabled to false
	// when both are user-set (USM wins on coexistence).
	if sysProbeConf.GetBool("discovery.service_map.enabled") {
		for _, key := range []string{
			"feature_usm_enabled",
			"feature_networks_http_enabled",
			"feature_networks_https_enabled",
			"feature_usm_istio_enabled",
			"feature_usm_go_tls_enabled",
		} {
			ia.data.Set(key, false)
		}
	} else {
		ia.data.Set("feature_usm_enabled", sysProbeConf.GetBool("service_monitoring_config.enabled"))
		ia.data.Set("feature_networks_http_enabled", sysProbeConf.GetBool("service_monitoring_config.http.enabled"))
		ia.data.Set("feature_networks_https_enabled", sysProbeConf.GetBool("service_monitoring_config.tls.native.enabled"))
		ia.data.Set("feature_usm_istio_enabled", sysProbeConf.GetBool("service_monitoring_config.tls.istio.enabled"))
		ia.data.Set("feature_usm_go_tls_enabled", sysProbeConf.GetBool("service_monitoring_config.tls.go.enabled"))
	}

	// USM application protocols not affected by discovery mode
	// (adjustDiscovery force-disables them, so the reads already return
	// false when discovery is on).
	ia.data.Set("feature_usm_kafka_enabled", sysProbeConf.GetBool("service_monitoring_config.kafka.enabled"))
	ia.data.Set("feature_usm_postgres_enabled", sysProbeConf.GetBool("service_monitoring_config.postgres.enabled"))
	ia.data.Set("feature_usm_redis_enabled", sysProbeConf.GetBool("service_monitoring_config.redis.enabled"))
	ia.data.Set("feature_usm_http2_enabled", sysProbeConf.GetBool("service_monitoring_config.http2.enabled"))

	// Discovery module / system-probe

	ia.data.Set("feature_discovery_enabled", sysProbeConf.GetBool("discovery.enabled"))
	ia.data.Set("feature_discovery_service_map_enabled", sysProbeConf.GetBool("discovery.service_map.enabled"))

	// GPU monitoring is on when the core check (datadog.yaml gpu.enabled) or the
	// system-probe module (system-probe.yaml gpu_monitoring.enabled) is enabled.
	ia.data.Set("feature_gpu_monitoring_enabled", ia.conf.GetBool("gpu.enabled") || sysProbeConf.GetBool("gpu_monitoring.enabled"))

	// miscellaneous / system-probe

	ia.data.Set("feature_tcp_queue_length_enabled", sysProbeConf.GetBool("system_probe_config.enable_tcp_queue_length"))
	ia.data.Set("feature_oom_kill_enabled", sysProbeConf.GetBool("system_probe_config.enable_oom_kill"))
	ia.data.Set("feature_windows_crash_detection_enabled", sysProbeConf.GetBool("windows_crash_detection.enabled"))
	ia.data.Set("feature_dynamic_instrumentation_enabled", sysProbeConf.GetBool("dynamic_instrumentation.enabled"))

	ia.data.Set("system_probe_core_enabled", sysProbeConf.GetBool("system_probe_config.enable_co_re"))
	ia.data.Set("system_probe_runtime_compilation_enabled", sysProbeConf.GetBool("system_probe_config.enable_runtime_compiler"))
	ia.data.Set("system_probe_kernel_headers_download_enabled", sysProbeConf.GetBool("system_probe_config.enable_kernel_header_download"))
	ia.data.Set("system_probe_prebuilt_fallback_enabled", sysProbeConf.GetBool("system_probe_config.allow_prebuilt_fallback"))
	ia.data.Set("system_probe_telemetry_enabled", sysProbeConf.GetBool("system_probe_config.telemetry_enabled"))
	ia.data.Set("system_probe_max_connections_per_message", sysProbeConf.GetInt("system_probe_config.max_conns_per_message"))
	ia.data.Set("system_probe_track_tcp_4_connections", sysProbeConf.GetBool("network_config.collect_tcp_v4"))
	ia.data.Set("system_probe_track_tcp_6_connections", sysProbeConf.GetBool("network_config.collect_tcp_v6"))
	ia.data.Set("system_probe_track_udp_4_connections", sysProbeConf.GetBool("network_config.collect_udp_v4"))
	ia.data.Set("system_probe_track_udp_6_connections", sysProbeConf.GetBool("network_config.collect_udp_v6"))
	ia.data.Set("system_probe_protocol_classification_enabled", sysProbeConf.GetBool("network_config.enable_protocol_classification"))
	ia.data.Set("system_probe_gateway_lookup_enabled", sysProbeConf.GetBool("network_config.enable_gateway_lookup"))
	ia.data.Set("system_probe_root_namespace_enabled", sysProbeConf.GetBool("network_config.enable_root_netns"))

	ia.data.Set("feature_dynamic_instrumentation_enabled", sysProbeConf.GetBool("dynamic_instrumentation.enabled"))
}

func (ia *inventoryagent) fetchApplicationMonitoringMetadata() {
	scrubber := scrubber.NewWithDefaults()
	applicationMonitoringConfig, err := tracers.ApplicationMonitoringConfig(ia.conf)
	if err != nil {
		ia.log.Errorf("could not fetch application monitoring configuration: %s", err)
	}
	applicationMonitoringConfigFleet, err := tracers.ApplicationMonitoringConfigFleet(ia.conf)
	if err != nil {
		ia.log.Errorf("could not fetch application monitoring configuration fleet: %s", err)
	}
	scrubbedApplicationMonitoringConfig, err := scrubber.ScrubYaml([]byte(applicationMonitoringConfig))
	if err != nil {
		ia.log.Errorf("could not scrub application monitoring configuration: %s", err)
	}
	scrubbedApplicationMonitoringConfigFleet, err := scrubber.ScrubYaml([]byte(applicationMonitoringConfigFleet))
	if err != nil {
		ia.log.Errorf("could not scrub application monitoring configuration fleet: %s", err)
	}
	ia.data.Set("application_monitoring_config", scrubbedApplicationMonitoringConfig)
	ia.data.Set("application_monitoring_config_fleet", scrubbedApplicationMonitoringConfigFleet)
}

// fetchECSFargateAgentMetadata fetches ECS Fargate agent metadata from the ECS metadata V2 service.
// Times out after 5 seconds to avoid blocking the agent startup.
func (ia *inventoryagent) fetchECSFargateAgentMetadata() {
	ctx, cc := context.WithTimeout(context.Background(), 5*time.Second)
	defer cc()

	if !env.IsECSFargate() {
		return
	}
	client, err := ecsmeta.V2()
	if err != nil {
		ia.log.Warnf("error while initializing ECS metadata V2 client: %s", err)
		return
	}

	// Use the task ARN as hostname
	taskMeta, err := client.GetTask(ctx)
	if err != nil {
		ia.log.Warnf("error while fetching ECS Fargate metadata V2 task: %s", err)
		return
	}

	ia.data.Set("ecs_fargate_task_arn", taskMeta.TaskARN)
	ia.data.Set("ecs_fargate_cluster_name", taskMeta.ClusterName)
}

func (ia *inventoryagent) fetchFleetMetadata() {
	ia.data.Set("config_id", ia.conf.GetString("config_id"))
}

// fetchSecretsMetadata reports where secrets appear in the configuration, which handles are used and the hash of
// their values. The hashes are stored under a key the default scrubber recognizes, so they are scrubbed from flares
// and from the 'show-metadata' output.
func (ia *inventoryagent) fetchSecretsMetadata() {
	if ia.conf.GetBool("metadata_skip_secrets") {
		ia.data.Delete("enc_info")
		return
	}
	paths, handles := []string{}, []string{}
	hashes := map[string]string{}
	if ia.secrets != nil {
		paths, handles = ia.secrets.GetPathsAndHandles()
		hashes = ia.secrets.GetHashValues(handles)
	}
	// Scrub the configuration to find the keys holding credentials: either known sensitive keys or values that look
	// like credentials. Defaults are excluded since they are not set by the user, and the secrets layer is excluded
	// so values resolved from a handle are not reported twice.
	configScrubber := scrubber.NewWithDefaults()
	var settings interface{} = ia.conf.AllSettingsWithoutDefaultOrSecrets()
	configScrubber.ScrubDataObj(&settings)
	scrubbedKeys := filterScrubbedKeys(configScrubber.GetStrippedKeys(), paths)
	ia.data.Set("enc_info", map[string]interface{}{
		"paths":          paths,
		"handles":        handles,
		"scrubbed":       scrubbedKeys,
		"hash_secret_id": hashes,
	})
}

// filterScrubbedKeys returns the deduplicated scrubbed keys that are not contained in paths
func filterScrubbedKeys(scrubbedKeys []string, paths []string) []string {
	seen := make(map[string]struct{}, len(paths)+len(scrubbedKeys))
	for _, path := range paths {
		// Scrubbed keys are full dotted settings (ex: "snmp_traps.community_strings.0")
		// Secret paths are too, but integrations are prefixed by their name (ex: "http_check:auth.password")
		if idx := strings.Index(path, ":"); idx != -1 {
			path = path[idx+1:]
		}
		seen[path] = struct{}{}
	}
	res := []string{}
	for _, key := range scrubbedKeys {
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		res = append(res, key)
	}
	return res
}

func (ia *inventoryagent) refreshMetadata() {
	// Core Agent / agent
	ia.fetchCoreAgentMetadata()
	// Compliance / security-agent
	ia.fetchSecurityAgentMetadata()
	// Process / process-agent
	ia.fetchProcessAgentMetadata()
	// APM / trace-agent
	ia.fetchTraceAgentMetadata()
	// system-probe ecosystem
	ia.fetchSystemProbeMetadata()
	// Fleet
	ia.fetchFleetMetadata()
	// Application Monitoring (tracers)
	ia.fetchApplicationMonitoringMetadata()
	// Secrets
	ia.fetchSecretsMetadata()
}

func (ia *inventoryagent) writePayloadAsJSON(w http.ResponseWriter, _ *http.Request) {
	// Scrub by key name, as the flare does, so that sensitive fields such as the secret hashes are not exposed
	scrubbed, err := ia.GetAsScrubbedJSON()
	if err != nil {
		httputils.SetJSONError(w, err, 500)
		return
	}
	w.Write(scrubbed)
}

// Set updates a metadata value in the payload. The given value will be stored in the cache without being copied. It is
// up to the caller to make sure the given value will not be modified later.
func (ia *inventoryagent) Set(name string, value interface{}) {
	if !ia.Enabled {
		return
	}

	ia.log.Debugf("setting inventory agent metadata '%s': '%v'", name, value)

	if ia.data.Set(name, value) {
		ia.Refresh()
	}
}

func getSystemProbeFilename(opt option.Option[sysprobeconfig.Component]) string {
	comp, found := opt.Get()
	if !found {
		return ""
	}
	return comp.ConfigFileUsed()
}

func (ia *inventoryagent) getRawFiles() map[string]agentmetadata.RawFile {
	if !ia.conf.GetBool("inventories_configuration_enabled") {
		return nil
	}

	configDir := filepath.Dir(ia.conf.ConfigFileUsed())
	possibleFiles := []string{
		ia.conf.ConfigFileUsed(),
		fetchSystemProbeFilename(ia.sysprobeConf),
		filepath.Join(configDir, "security-agent.yaml"),
		filepath.Join(configDir, "application_monitoring.yaml"),
	}

	rawConfigFiles := make(map[string]agentmetadata.RawFile)
	for _, file := range possibleFiles {
		if scrubbedConfig, secrets, ok := ia.readAndScrubConfig(file); ok {
			hash := sha256.Sum256(scrubbedConfig)
			rawConfigFiles[file] = agentmetadata.RawFile{
				RawConfig: string(scrubbedConfig),
				Hash:      hex.EncodeToString(hash[:]),
				Secrets:   secrets,
			}
		}
	}
	return rawConfigFiles
}

func (ia *inventoryagent) readAndScrubConfig(path string) ([]byte, []scrubber.ConfigSecret, bool) {
	if path == "" {
		return nil, nil, false
	}
	rawContent, err := os.ReadFile(path)
	if err != nil {
		ia.log.Debugf("could not read configuration file metadata for %q", path)
		return nil, nil, false
	}
	// Preserve yaml structure, except fields like `additional_endpoints` may
	// lose order. This is acceptable behavior, since this setting isn't really used
	// too often, and already has some strange edge-cases we handle specially.
	scrubbedConfig, secrets, err := scrubber.ScrubYamlPreserveStructure(rawContent)
	if err != nil {
		ia.log.Warnf("could not safely scrub configuration file metadata for %q", path)
		return nil, nil, false
	}
	if ia.conf.GetBool("metadata_skip_secrets") {
		secrets = nil
	}
	return scrubbedConfig, secrets, true
}

func (ia *inventoryagent) getPayload() marshaler.TypedJSONMarshaler {
	ia.refreshMetadata()
	payload := ia.data.GetPayload(nil, uuid.GetUUID())
	payload.FilesMetadata = ia.getRawFiles()
	return payload
}

// Get returns a copy of the agent metadata. Useful to be incorporated in the status page.
func (ia *inventoryagent) Get() map[string]interface{} {
	return ia.data.Get()
}
