// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package config

//go:generate go run go.uber.org/mock/mockgen -source=$GOFILE -package=$GOPACKAGE -destination=mock_remote_client.go -build_constraint test

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/tagger/origindetection"
	"github.com/DataDog/datadog-agent/pkg/obfuscate"
	ddattributes "github.com/DataDog/datadog-agent/pkg/opentelemetry-mapping-go/otlp/attributes"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/pkg/trace/log"
	"github.com/DataDog/datadog-agent/pkg/trace/traceutil"
)

// ServiceName specifies the service name used in the operating system.
const ServiceName = "datadog-trace-agent"

// ErrMissingAPIKey is returned when the config could not be validated due to missing API key.
var ErrMissingAPIKey = errors.New("you must specify an API Key, either via a configuration file or the DD_API_KEY env var")

// ErrNoWriterEndpoint is returned when apm_config.traces_send_to_main_endpoint is false
// but no other (non-failover) endpoint is configured, which would leave the
// trace and stats writers with nowhere to send data. The configuration is
// rejected instead of silently dropping traces and stats.
var ErrNoWriterEndpoint = errors.New("apm_config.traces_send_to_main_endpoint is false but no apm_config.additional_endpoints entry is configured: refusing to run with no destination for traces and stats")

// Endpoint specifies an endpoint that the trace agent will write data (traces, stats & services) to.
type Endpoint struct {
	APIKey string `json:"-"` // never marshal this
	Host   string

	// NoProxy will be set to true when the proxy setting for the trace API endpoint
	// needs to be ignored (e.g. it is part of the "no_proxy" list in the yaml settings).
	NoProxy bool

	// IsMRF determines whether this is a Multi-Region Failover endpoint.
	IsMRF bool `mapstructure:"-" json:"-"`

	// HasPendingDelegatedAuth marks an endpoint whose only configured keys are DELA[...]
	// directives still waiting for the delegatedauth component to write back a resolved
	// API key. APIKey is empty for such endpoints; writers hold payloads for them until
	// the key arrives.
	HasPendingDelegatedAuth bool `mapstructure:"-" json:"-"`

	// APIKeyConfigIndex identifies this key's slot in the additional-endpoint host's
	// key list. Nil for endpoints that do not subscribe to that setting.
	APIKeyConfigIndex *int `mapstructure:"-" json:"-"`
}

// TelemetryEndpointPrefix specifies the prefix of the telemetry endpoint URL.
const TelemetryEndpointPrefix = "https://instrumentation-telemetry-intake."

// TelemetryDefaultMaxInflightBytes is the maximum number of bytes the telemetry forwarder
// buffers before dropping payloads. Set to 5 MB so the currently-accumulating batch always
// has room to reach TelemetryDefaultBatchSizeThreshold even when all 4 forwarder goroutines
// (see maxConcurrentRequests in pkg/trace/api/telemetry.go) are each holding a full-size
// batch in flight: (4 in-flight batches + 1 accumulating batch) * 1 MB = 5 MB.
const TelemetryDefaultMaxInflightBytes = 5_000_000

// TelemetryDefaultBatchSizeThreshold is the cumulative body size in bytes that triggers
// an immediate batch flush in the telemetry forwarder. Set to 1 MB.
const TelemetryDefaultBatchSizeThreshold = 1_000_000

// OTLP holds the configuration for the OpenTelemetry receiver.
type OTLP struct {
	// BindHost specifies the host to bind the receiver to.
	BindHost string `mapstructure:"-"`

	// GRPCPort specifies the port to use for the plain HTTP receiver.
	// If unset (or 0), the receiver will be off.
	GRPCPort int `mapstructure:"grpc_port"`

	// SpanNameRemappings is the map of datadog span names and preferred name to map to. This can be used to
	// automatically map Datadog Span Operation Names to an updated value. All entries should be key/value pairs.
	SpanNameRemappings map[string]string `mapstructure:"span_name_remappings"`

	// SpanNameAsResourceName specifies whether the OpenTelemetry span's name should be
	// used as the Datadog span's operation name. By default (when this is false), the
	// operation name is deduced from a combination between the instrumentation scope
	// name and the span kind.
	//
	// For context, the OpenTelemetry 'Span Name' is equivalent to the Datadog 'resource name'.
	// The Datadog Span's Operation Name equivalent in OpenTelemetry does not exist, but the span's
	// kind comes close.
	SpanNameAsResourceName bool `mapstructure:"span_name_as_resource_name"`

	// MaxRequestBytes specifies the maximum number of bytes that will be read
	// from an incoming HTTP request.
	MaxRequestBytes int64 `mapstructure:"-"`

	// ProbabilisticSampling specifies the percentage of traces to ingest. Exceptions are made for errors
	// and rare traces (outliers) if "RareSamplerEnabled" is true. Invalid values are equivalent to 100.
	// If spans have the "sampling.priority" attribute set, probabilistic sampling is skipped and the user's
	// decision is followed.
	ProbabilisticSampling float64

	// AttributesTranslator specifies an OTLP to Datadog attributes translator.
	AttributesTranslator *ddattributes.Translator `mapstructure:"-"`

	// GrpcMaxRecvMsgSizeMib specifies the max receive message size (in Mib) in OTLP receiver gRPC server in the trace agent binary.
	// This config only applies to Agent OTLP ingestion. It does not apply to OSS Datadog exporter/connector or DDOT.
	GrpcMaxRecvMsgSizeMib int `mapstructure:"-"`

	// IgnoreMissingDatadogFields is deprecated and no longer used.
	// It is kept for backwards compatibility with external packages.
	// Deprecated: This field is ignored - the Agent now always uses standard OTel semantic conventions.
	IgnoreMissingDatadogFields bool `mapstructure:"-"`
}

// ObfuscationConfig holds the configuration for obfuscating sensitive data
// for various span types.
type ObfuscationConfig struct {
	// ES holds the obfuscation configuration for ElasticSearch bodies.
	ES obfuscate.JSONConfig `mapstructure:"elasticsearch"`

	// OpenSearch holds the obfuscation configuration for OpenSearch bodies.
	OpenSearch obfuscate.JSONConfig `mapstructure:"opensearch"`

	// Mongo holds the obfuscation configuration for MongoDB queries.
	Mongo obfuscate.JSONConfig `mapstructure:"mongodb"`

	// SQLExecPlan holds the obfuscation configuration for SQL Exec Plans. This is strictly for safety related obfuscation,
	// not normalization. Normalization of exec plans is configured in SQLExecPlanNormalize.
	SQLExecPlan obfuscate.JSONConfig `mapstructure:"sql_exec_plan"`

	// SQLExecPlanNormalize holds the normalization configuration for SQL Exec Plans.
	SQLExecPlanNormalize obfuscate.JSONConfig `mapstructure:"sql_exec_plan_normalize"`

	// HTTP holds the obfuscation settings for HTTP URLs.
	HTTP obfuscate.HTTPConfig `mapstructure:"http"`

	// RemoveStackTraces specifies whether stack traces should be removed.
	// More specifically "error.stack" tag values will be cleared.
	RemoveStackTraces bool `mapstructure:"remove_stack_traces"`

	// Redis holds the configuration for obfuscating the "redis.raw_command" tag
	// for spans of type "redis".
	Redis obfuscate.RedisConfig `mapstructure:"redis"`

	// Valkey holds the configuration for obfuscating the "valkey.raw_command" tag
	// for spans of type "valkey".
	Valkey obfuscate.ValkeyConfig `mapstructure:"valkey"`

	// Memcached holds the configuration for obfuscating the "memcached.command" tag
	// for spans of type "memcached".
	Memcached obfuscate.MemcachedConfig `mapstructure:"memcached"`

	// CreditCards holds the configuration for obfuscating credit cards.
	CreditCards obfuscate.CreditCardsConfig `mapstructure:"credit_cards"`

	// Cache holds the configuration for caching obfuscation results.
	Cache obfuscate.CacheConfig `mapstructure:"cache"`
}

func obfuscationMode(conf *AgentConfig, sqllexerEnabled bool) obfuscate.ObfuscationMode {
	if conf.SQLObfuscationMode != "" {
		if conf.SQLObfuscationMode == string(obfuscate.ObfuscateOnly) ||
			conf.SQLObfuscationMode == string(obfuscate.NormalizeOnly) ||
			conf.SQLObfuscationMode == string(obfuscate.ObfuscateAndNormalize) {
			return obfuscate.ObfuscationMode(conf.SQLObfuscationMode)
		}
		log.Warnf("Invalid SQL obfuscator mode %s, falling back to default", conf.SQLObfuscationMode)
		return ""
	}
	if sqllexerEnabled {
		return obfuscate.ObfuscateOnly
	}
	return ""
}

// EffectiveSQLObfuscationMode returns the SQL obfuscation mode the agent
// actually uses at runtime. When SQLObfuscationMode is not explicitly set,
// the mode is derived from feature flags (e.g. sqllexer → obfuscate_only).
func (c *AgentConfig) EffectiveSQLObfuscationMode() obfuscate.ObfuscationMode {
	return obfuscationMode(c, c.HasFeature("sqllexer"))
}

// EffectiveSQLConfig returns the obfuscate.SQLConfig actually used by the agent's obfuscator.
func (c *AgentConfig) EffectiveSQLConfig() obfuscate.SQLConfig {
	return obfuscate.SQLConfig{
		TableNames:       c.HasFeature("table_names"),
		ReplaceDigits:    c.HasFeature("quantize_sql_tables") || c.HasFeature("replace_sql_digits"),
		KeepSQLAlias:     c.HasFeature("keep_sql_alias"),
		DollarQuotedFunc: c.HasFeature("dollar_quoted_func"),
		ObfuscationMode:  c.EffectiveSQLObfuscationMode(),
	}
}

// Export returns an obfuscate.Config matching o.
func (o *ObfuscationConfig) Export(conf *AgentConfig) obfuscate.Config {
	return obfuscate.Config{
		SQL:                  conf.EffectiveSQLConfig(),
		ES:                   o.ES,
		OpenSearch:           o.OpenSearch,
		Mongo:                o.Mongo,
		SQLExecPlan:          o.SQLExecPlan,
		SQLExecPlanNormalize: o.SQLExecPlanNormalize,
		HTTP:                 o.HTTP,
		Redis:                o.Redis,
		Valkey:               o.Valkey,
		Memcached:            o.Memcached,
		CreditCard:           o.CreditCards,
		FullLogger:           new(logger),
		Cache:                o.Cache,
	}
}

type logger struct{}

func (logger) Tracef(format string, params ...interface{}) {
	log.Tracef(format, params...)
}

func (logger) Debugf(format string, params ...interface{}) {
	log.Debugf(format, params...)
}

func (logger) Infof(format string, params ...interface{}) {
	log.Infof(format, params...)
}

func (logger) Warnf(format string, params ...interface{}) {
	log.Warnf(format, params...)
}

func (logger) Errorf(format string, params ...interface{}) {
	log.Errorf(format, params...)
}

func (logger) Criticalf(format string, params ...interface{}) {
	log.Criticalf(format, params...)
}

// Enablable can represent any option that has an "enabled" boolean sub-field.
type Enablable struct {
	Enabled bool `mapstructure:"enabled"`
}

// TelemetryConfig holds Instrumentation telemetry Endpoints information
type TelemetryConfig struct {
	Enabled                 bool `mapstructure:"enabled"`
	Endpoints               []*Endpoint
	BatchSizeThresholdBytes int `mapstructure:"batch_size_threshold_bytes"`
	MaxInflightMemoryBytes  int `mapstructure:"max_inflight_memory"`
}

// ReplaceRule specifies a replace rule.
type ReplaceRule struct {
	// Name specifies the name of the tag that the replace rule addresses. However,
	// some exceptions apply such as:
	// • "resource.name" will target the resource
	// • "*" will target all tags and the resource
	Name string `mapstructure:"name"`

	// Pattern specifies the regexp pattern to be used when replacing. It must compile.
	Pattern string `mapstructure:"pattern"`

	// Re holds the compiled Pattern and is only used internally.
	Re *regexp.Regexp `mapstructure:"-"`

	// Repl specifies the replacement string to be used when Pattern matches.
	Repl string `mapstructure:"repl"`
}

// WriterConfig specifies configuration for an API writer.
type WriterConfig struct {
	// ConnectionLimit specifies the maximum number of concurrent outgoing
	// connections allowed for the sender.
	ConnectionLimit int `mapstructure:"connection_limit"`

	// QueueSize specifies the maximum number or payloads allowed to be queued
	// in the sender.
	QueueSize int `mapstructure:"queue_size"`

	// FlushPeriodSeconds specifies the frequency at which the writer's buffer
	// will be flushed to the sender, in seconds. Fractions are permitted.
	FlushPeriodSeconds float64 `mapstructure:"flush_period_seconds"`
}

// FargateOrchestratorName is a Fargate orchestrator name.
type FargateOrchestratorName string

const (
	// OrchestratorECS represents AWS ECS
	OrchestratorECS FargateOrchestratorName = "ECS"
	// OrchestratorEKS represents AWS EKS
	OrchestratorEKS FargateOrchestratorName = "EKS"
	// OrchestratorUnknown is used when we cannot retrieve the orchestrator
	OrchestratorUnknown FargateOrchestratorName = "Unknown"
)

// ProfilingMainEndpointMode controls whether the profiling proxy forwards to
// the implicit main Datadog intake.
type ProfilingMainEndpointMode int

const (
	// ProfilingMainEndpointSend forwards profiles to the implicit main intake
	// in addition to any AdditionalEndpoints. This is the default (zero value).
	ProfilingMainEndpointSend ProfilingMainEndpointMode = iota
	// ProfilingMainEndpointSkip skips the implicit main intake; only
	// AdditionalEndpoints receive profiles.
	ProfilingMainEndpointSkip
)

// ProfilingProxyConfig ...
type ProfilingProxyConfig struct {
	// DDURL ...
	DDURL string
	// AdditionalEndpoints ...
	AdditionalEndpoints map[string][]string
	// MainEndpointMode controls forwarding to the implicit main intake.
	// Defaults to ProfilingMainEndpointSend.
	MainEndpointMode ProfilingMainEndpointMode
	// ReceiverTimeout is the timeout in seconds for profile upload requests
	ReceiverTimeout int
	// MaxRequestBytes is the maximum body size buffered when fanning out to
	// multiple profiling endpoints. Defaults to 50 MB.
	MaxRequestBytes int64
}

// EVPProxy contains the settings for the EVPProxy proxy.
type EVPProxy struct {
	// Enabled reports whether EVPProxy is enabled (true by default).
	Enabled bool
	// DDURL is the Datadog site to forward payloads to (defaults to the Site setting if not set).
	DDURL string
	// APIKey is the main API Key (defaults to the main API key).
	APIKey string `json:"-"` // Never marshal this field
	// ApplicationKey is the top-level application key (app_key). Only the AI Guard proxy uses it.
	ApplicationKey string `json:"-"` // Never marshal this field
	// AdditionalEndpoints is a map of additional Datadog sites to API keys.
	AdditionalEndpoints map[string][]string
	// MaxPayloadSize indicates the size at which payloads will be rejected, in bytes.
	MaxPayloadSize int64
	// ReceiverTimeout indicates the maximum time an EVPProxy request can take. Value in seconds.
	ReceiverTimeout int
	// ReceiverTimeoutDuration overrides ReceiverTimeout when non-zero; allows sub-second values in tests.
	ReceiverTimeoutDuration time.Duration
}

// OpenLineageProxy contains the settings for the OpenLineageProxy proxy.
type OpenLineageProxy struct {
	// Enabled reports whether OpenLineageProxy is enabled (true by default).
	Enabled bool
	// DDURL is the Datadog site to forward payloads to (defaults to the Site setting if not set).
	DDURL string
	// APIKey is the main API Key (defaults to the main API key).
	APIKey string `json:"-"` // Never marshal this field
	// AdditionalEndpoints is a map of additional Datadog sites to API keys.
	AdditionalEndpoints map[string][]string
	// APIVersion indicates what version the OpenLineageProxy uses for the DO-intake API.
	APIVersion int
}

// InstallSignatureConfig contains the information on how the agent was installed
// and a unique identifier that distinguishes this agent from others.
type InstallSignatureConfig struct {
	Found       bool   `json:"-"`
	InstallID   string `json:"install_id"`
	InstallType string `json:"install_type"`
	InstallTime int64  `json:"install_time"`
}

// DebuggerProxyConfig ...
type DebuggerProxyConfig struct {
	// DDURL ...
	DDURL string
	// APIKey ...
	APIKey string `json:"-"` // Never marshal this field
	// AdditionalEndpoints is a map of additional Datadog sites to API keys.
	AdditionalEndpoints map[string][]string `json:"-"` // Never marshal this field
}

// SymDBProxyConfig ...
type SymDBProxyConfig struct {
	// DDURL ...
	DDURL string
	// APIKey ...
	APIKey string `json:"-"` // Never marshal this field
	// AdditionalEndpoints is a map of additional Datadog endpoints to API keys.
	AdditionalEndpoints map[string][]string `json:"-"` // Never marshal this field
}

// AgentConfig handles the interpretation of the configuration (with default
// behaviors) in one place. It is also a simple structure to share across all
// the Agent components, with 100% safe and reliable values.
// It is exposed with expvar, so make sure to exclude any sensible field
// from JSON encoding. Use New() to create an instance.
type AgentConfig struct {
	Features map[string]struct{}

	Enabled      bool
	AgentVersion string
	GitCommit    string
	Site         string // the intake site to use (e.g. "datadoghq.com")

	// FargateOrchestrator specifies the name of the Fargate orchestrator. e.g. "ECS", "EKS", "Unknown"
	FargateOrchestrator FargateOrchestratorName

	// Global
	Hostname   string
	DefaultEnv string // the traces will default to this environment
	ConfigPath string // the source of this config, if any

	// Endpoints specifies the set of hosts and API keys where traces and stats
	// will be uploaded to. The first endpoint is the main configuration endpoint;
	// any following ones are read from the 'additional_endpoints' parts of the
	// configuration file, if present.
	Endpoints []*Endpoint

	// OnAdditionalEndpointsUpdate, when set, subscribes cb to runtime changes of the
	// apm_config.additional_endpoints setting (e.g. delegated-auth key writeback), delivering
	// the host and its current API keys in config order. Keys are trimmed and pending
	// DELA[...] slots are empty. Nil means runtime updates are unavailable.
	OnAdditionalEndpointsUpdate func(cb func(host string, apiKeys []string)) `json:"-"`

	// SkipMainEndpoint makes the trace and stats writers skip the main endpoint
	// (Endpoints[0], derived from api_key and apm_config.apm_dd_url) and send
	// only to the endpoints configured through apm_config.additional_endpoints
	// (plus the Multi-Region Failover endpoint when failover is active). It is
	// set when apm_config.traces_send_to_main_endpoint is false. Endpoints itself is
	// left untouched so that APIKey() and the proxies that rely on the main
	// endpoint's key (EVP, debugger, symdb, profiling main, ...) keep working.
	// It is the traces/stats sibling of ProfilingProxy.MainEndpointMode.
	SkipMainEndpoint bool

	// Concentrator
	BucketInterval         time.Duration // the size of our pre-aggregation per bucket
	ExtraAggregators       []string      // DEPRECATED
	PeerTagsAggregation    bool          // enables/disables stats aggregation for peer entity tags, used by Concentrator and ClientStatsAggregator
	ComputeStatsBySpanKind bool          // enables/disables the computing of stats based on a span's `span.kind` field
	PeerTags               []string      // additional tags to use for peer entity stats aggregation
	// PeerTagsK8sScope enables the peer.k8s.cluster.uid and peer.k8s.namespace peer tags on stats of
	// peers addressed by a fully qualified in-cluster hostname. It has no effect when PeerTagsAggregation is disabled.
	PeerTagsK8sScope bool
	// KubeClusterUID returns the UID of the Kubernetes cluster the Agent runs in, or "" while it is
	// not known. It must not block. It is nil outside of Kubernetes, which disables PeerTagsK8sScope.
	KubeClusterUID func() string `json:"-"`
	// Deprecated/Experimental: only populated when the agent runs in a serverless
	// context (Datadog AAS extension or cmd/serverless-init). See
	// ConfiguredSpanDerivedPrimaryTagKeys.
	SpanDerivedPrimaryTagKeys []string

	// Sampler configuration
	ExtraSampleRate float64
	TargetTPS       float64
	ErrorTPS        float64
	MaxEPS          float64
	MaxRemoteTPS    float64

	// Rare Sampler configuration
	RareSamplerEnabled        bool
	RareSamplerTPS            int
	RareSamplerCooldownPeriod time.Duration
	RareSamplerCardinality    int

	// Probabilistic Sampler configuration
	ProbabilisticSamplerEnabled            bool
	ProbabilisticSamplerHashSeed           uint32
	ProbabilisticSamplerSamplingPercentage float32

	// Error Tracking Standalone
	ErrorTrackingStandalone bool

	// Receiver
	ReceiverEnabled         bool // specifies whether Receiver listeners are enabled. Unless OTLPReceiver is used, this should always be true.
	ReceiverHost            string
	ReceiverPort            int
	ReceiverSocket          string // if not empty, UDS will be enabled on unix://<receiver_socket>
	ConnectionLimit         int    // for rate-limiting, how many unique connections to allow in a lease period (30s)
	ReceiverTimeout         int
	ReceiverTimeoutDuration time.Duration // overrides ReceiverTimeout when non-zero; allows sub-second values in tests
	ReceiverIdleTimeout     time.Duration // idle timeout for keepalive connections.
	MaxRequestBytes         int64         // specifies the maximum allowed request size for incoming trace payloads
	TraceBuffer             int           // specifies the number of traces to buffer before blocking.
	Decoders                int           // specifies the number of traces that can be concurrently decoded.
	MaxConnections          int           // specifies the maximum number of concurrent incoming connections allowed.
	DecoderTimeout          int           // specifies the maximum time in milliseconds that the decoders will wait for a turn to accept a payload before returning 429

	// OnReceiverServing, if set, is called at the end of the receiver's Start
	// once at least one listener is serving. It is not called if the receiver
	// is disabled or no listener could be started. It must not block.
	OnReceiverServing func() `json:"-"`

	WindowsPipeName        string
	PipeBufferSize         int
	PipeSecurityDescriptor string

	// Writers
	SynchronousFlushing     bool // Mode where traces are only submitted when FlushAsync is called, used for Serverless Extension
	StatsWriter             *WriterConfig
	TraceWriter             *WriterConfig
	ConnectionResetInterval time.Duration // frequency at which outgoing connections are reset. 0 means no reset is performed
	// MaxSenderRetries is the maximum number of retries that a sender will perform
	// before giving up. Note that the sender may not perform all MaxSenderRetries if
	// the agent is under load and the outgoing payload queue is full. In that
	// case, the sender will drop failed payloads when it is unable to enqueue
	// them for another retry.
	MaxSenderRetries int
	// APIKeyRefreshThrottleInterval is the minimum time between API key refresh attempts.
	APIKeyRefreshThrottleInterval time.Duration
	// HTTP Transport used in writer connections. If nil, default transport values will be used.
	HTTPTransportFunc func() *http.Transport `json:"-"`
	// ClientStatsFlushInterval specifies the frequency at which the client stats aggregator will flush its buffer.
	ClientStatsFlushInterval time.Duration

	// internal telemetry
	StatsdEnabled  bool
	StatsdHost     string
	StatsdPort     int
	StatsdPipeName string // for Windows Pipes
	StatsdSocket   string // for UDS Sockets
	// StatsdBufferSize is dogstatsd_buffer_size, the largest datagram
	// DogStatsD reads. The DogStatsD proxy packs lines up to this size.
	StatsdBufferSize int

	// logging
	LogFilePath string

	// watchdog
	MaxMemory        float64       // MaxMemory is the threshold (bytes allocated) above which program panics and exits, to be restarted
	MaxCPU           float64       // MaxCPU is the max UserAvg CPU the program should consume
	WatchdogInterval time.Duration // WatchdogInterval is the delay between 2 watchdog checks

	// http/s proxying
	ProxyURL          *url.URL
	SkipSSLValidation bool

	// filtering
	Ignore map[string][]string

	// ReplaceTags is used to filter out sensitive information from tag values.
	// It maps tag keys to a set of replacements. Only supported in A6.
	// It must not contain rules named "env": the span env can be used as the env
	// for sampling and stats, so config loading drops them.
	ReplaceTags []*ReplaceRule

	// GlobalTags list metadata that will be added to all spans
	GlobalTags map[string]string

	// transaction analytics
	AnalyzedRateByServiceLegacy map[string]float64
	AnalyzedSpansByService      map[string]map[string]float64

	// infrastructure agent binary
	DDAgentBin string

	// Obfuscation holds sensitive data obufscator's configuration.
	Obfuscation *ObfuscationConfig

	// SQLObfuscationMode holds obfuscator mode.
	SQLObfuscationMode string

	// MaxResourceLen the maximum length the resource can have
	MaxResourceLen int

	// RequireTags specifies a list of tags which must be present on the root span in order for a trace to be accepted.
	RequireTags []*Tag

	// RejectTags specifies a list of tags which must be absent on the root span in order for a trace to be accepted.
	RejectTags []*Tag

	// RequireTagsRegex specifies a list of regexp for tags which must be present on the root span in order for a trace to be accepted.
	RequireTagsRegex []*TagRegex

	// RejectTagsRegex specifies a list of regexp for tags which must be absent on the root span in order for a trace to be accepted.
	RejectTagsRegex []*TagRegex

	// OTLPReceiver holds the configuration for OpenTelemetry receiver.
	OTLPReceiver *OTLP

	// ProfilingProxy specifies settings for the profiling proxy.
	ProfilingProxy ProfilingProxyConfig

	// Telemetry settings
	TelemetryConfig *TelemetryConfig

	// EVPProxy contains the settings for the EVPProxy proxy.
	EVPProxy EVPProxy

	// OpenLineageProxy contains the settings for the OpenLineageProxy proxy;
	OpenLineageProxy OpenLineageProxy

	// DebuggerProxy contains the settings for the Live Debugger proxy.
	DebuggerProxy DebuggerProxyConfig

	// DebuggerIntakeProxy contains the settings for the Live Debugger intake proxy.
	DebuggerIntakeProxy DebuggerProxyConfig

	// DebuggerLogsEnabled indicates whether logs are enabled at the agent level.
	// When false, debugger proxy endpoints drop incoming data to respect the
	// customer's intent of having the Logs product disabled.
	DebuggerLogsEnabled bool

	// SymDBProxy contains the settings for the Symbol Database proxy.
	SymDBProxy SymDBProxyConfig

	// Proxy specifies a function to return a proxy for a given Request.
	// See (net/http.Transport).Proxy for more details.
	Proxy func(*http.Request) (*url.URL, error) `json:"-"`

	// MaxCatalogEntries specifies the maximum number of services to be added to the priority sampler's
	// catalog. If not set (0) it will default to 5000.
	MaxCatalogEntries int

	// RemoteConfigClient retrieves sampling updates from the remote config backend
	RemoteConfigClient RemoteClient `json:"-"`
	// MRFRemoteConfigClient retrieves MRF updates from the remote config DC.
	MRFRemoteConfigClient RemoteClient `json:"-"`

	// RemoteConfigAPMSamplingEnabled gates the trace-agent's APM_SAMPLING subscription.
	RemoteConfigAPMSamplingEnabled bool
	// RemoteConfigAgentConfigEnabled gates the trace-agent's AGENT_CONFIG subscription.
	// When the user has not set remote_configuration.agent_config.enabled explicitly,
	// this is initialised by inheriting remote_configuration.apm_sampling.enabled.
	RemoteConfigAgentConfigEnabled bool
	// RemoteConfigAPMSemanticsEnabled gates the trace-agent's APM_SEMANTIC_CORE_DD subscription.
	RemoteConfigAPMSemanticsEnabled bool

	// ContainerTags ...
	ContainerTags func(cid string) ([]string, error) `json:"-"`
	// ContainerTagsWithCompleteness returns the tags for a given container ID
	// along with a completeness flag indicating whether all expected tag
	// sources have reported data for this container.
	ContainerTagsWithCompleteness func(cid string) ([]string, bool, error) `json:"-"`
	// ContainerTagsBuffer enables buffering of payloads until full container tags extraction
	ContainerTagsBuffer bool

	// ContainerIDFromOriginInfo ...
	ContainerIDFromOriginInfo func(originInfo origindetection.OriginInfo) (string, error) `json:"-"`

	// HasContainerFeatures indicates whether any container feature is present in the environment.
	// When false, the trace API uses a noop IDProvider that does not read HTTP headers or call ContainerIDFromOriginInfo.
	HasContainerFeatures bool

	// ContainerProcRoot is the root dir for `proc` info
	ContainerProcRoot string

	// DebugServerPort defines the port used by the debug server
	DebugServerPort int

	// DebugServerHost is the loopback address the debug server binds.
	// Empty and "localhost" use 127.0.0.1, so the default cmd_host does not dial ::1.
	DebugServerHost string

	// Install Signature
	InstallSignature InstallSignatureConfig

	// Additional profile tags are statically defined tags to attach to proxied profiles, this is primarily used by serverless
	AdditionalProfileTags map[string]string

	// AuthToken is the auth token for the agent
	AuthToken string `json:"-"`

	// IPC TLS client config
	IPCTLSClientConfig *tls.Config `json:"-"`

	// IPC TLS server config
	IPCTLSServerConfig *tls.Config `json:"-"`

	MRFFailoverAPMDefault bool
	// MRFFailoverAPMRC is failover_apm set by remote config, `nil` if not configured.
	// Set it with SetMRFFailoverAPMRC: MRFFailoverAPM reads it on the request and
	// send paths while remote config updates it.
	MRFFailoverAPMRC *bool

	// DebugV1Payloads enables debug logging for V1 payloads when they fail to decode
	DebugV1Payloads bool

	// SendAllInternalStats enables all internal stats to be published, otherwise some less-frequently-used stats will be omitted when zero to save costs
	SendAllInternalStats bool

	// APMMode specifies whether using "edge" APM mode. May support other modes in the future. If unset, it has no impact.
	APMMode string

	// OTelGateway indicates whether the agent is configured as an OTel gateway.
	// When true, the tag "_dd.otel.gateway" will be attached to the AgentPayload.
	OTelGateway bool

	// EnableOPMFetch controls whether the trace-agent will make a background
	// request to the /api/v2/validate intake endpoint to derive an Org
	// Propagation Marker (OPM) and expose it in the /info endpoint.
	// Disabled by default so library users of pkg/trace are unaffected.
	EnableOPMFetch bool

	// OPMValidateURL is the full URL of the /api/v2/validate endpoint used by
	// the OPM background fetch. Derived from dd_url / site via utils.GetMainEndpoint.
	// Empty when EnableOPMFetch is false.
	OPMValidateURL string

	// SecretsRefreshFn is called when a 403 response is received to trigger
	// API key refresh from the secrets backend. It blocks until the refresh
	// completes and returns a message and any error encountered.
	SecretsRefreshFn func() (string, error) `json:"-"`

	// APIKeyIsFromSecretFn reports whether an API key value was resolved from a
	// secret handle (and can therefore be changed by a refresh).
	APIKeyIsFromSecretFn func(apiKey string) bool `json:"-"`
}

// DebugServerAddr returns the host:port the debug server binds and that in-process clients dial.
// "localhost" is rewritten to 127.0.0.1. Dialing the name also tries ::1, which stalls when that address drops SYNs.
func (c *AgentConfig) DebugServerAddr() string {
	host := c.DebugServerHost
	if host == "" || host == "localhost" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, strconv.Itoa(c.DebugServerPort))
}

// RemoteClient client is used to APM Sampling Updates from a remote source.
// This is an interface around the client provided by pkg/config/remote to allow for easier testing.
type RemoteClient interface {
	Close()
	Start()
	Subscribe(string, func(update map[string]state.RawConfig, applyStateCallback func(string, state.ApplyStatus)))
	UpdateApplyStatus(cfgPath string, status state.ApplyStatus)
}

// Tag represents a key/value pair.
type Tag struct {
	K, V string
}

// TagRegex represents a key/value regex pattern pair.
type TagRegex struct {
	K string
	V *regexp.Regexp
}

// New returns a configuration with the default values.
func New() *AgentConfig {
	return &AgentConfig{
		Enabled:             true,
		DefaultEnv:          "none",
		Endpoints:           []*Endpoint{{Host: "https://trace.agent.datadoghq.com"}},
		FargateOrchestrator: OrchestratorUnknown,
		Site:                "datadoghq.com",
		MaxCatalogEntries:   5000,

		BucketInterval: time.Duration(10) * time.Second,

		ExtraSampleRate: 1.0,
		TargetTPS:       10,
		ErrorTPS:        10,
		MaxEPS:          200,
		MaxRemoteTPS:    100,

		RareSamplerEnabled:        false,
		RareSamplerTPS:            5,
		RareSamplerCooldownPeriod: 5 * time.Minute,
		RareSamplerCardinality:    200,

		ErrorTrackingStandalone: false,

		ReceiverEnabled:     true,
		ReceiverHost:        "localhost",
		ReceiverPort:        8126,
		ReceiverIdleTimeout: 60 * time.Second,
		MaxRequestBytes:     25 * 1024 * 1024, // 25MB
		ProfilingProxy: ProfilingProxyConfig{
			MaxRequestBytes: 50 * 1024 * 1024, // 50MB
		},
		PipeBufferSize:         1_000_000,
		PipeSecurityDescriptor: "D:AI(A;;GA;;;WD)",

		StatsWriter:             new(WriterConfig),
		TraceWriter:             new(WriterConfig),
		ConnectionResetInterval: 0, // disabled
		MaxSenderRetries:        4,
		// opt in via secret_refresh_on_api_key_failure_interval (0 = disabled)
		APIKeyRefreshThrottleInterval: 0,
		ClientStatsFlushInterval:      2 * time.Second, // bucket duration (2s)

		StatsdHost:       "localhost",
		StatsdPort:       8125,
		StatsdBufferSize: 8192,
		StatsdEnabled:    true,

		MaxMemory:        5e8, // 500 Mb, should rarely go above 50 Mb
		MaxCPU:           0.5, // 50%, well behaving agents keep below 5%
		WatchdogInterval: 10 * time.Second,

		Ignore:                      make(map[string][]string),
		AnalyzedRateByServiceLegacy: make(map[string]float64),
		AnalyzedSpansByService:      make(map[string]map[string]float64),
		Obfuscation:                 &ObfuscationConfig{},
		SQLObfuscationMode:          "",
		MaxResourceLen:              5000,

		GlobalTags: computeGlobalTags(),

		Proxy:                         http.ProxyFromEnvironment,
		OTLPReceiver:                  &OTLP{},
		ContainerTags:                 noopContainerTagsFunc,
		ContainerTagsWithCompleteness: noopContainerTagsWithCompletenessFunc,
		ContainerTagsBuffer:           false, // disabled here for otlp collector exporter, enabled in comp/trace-agent
		ContainerIDFromOriginInfo:     NoopContainerIDFromOriginInfoFunc,
		HasContainerFeatures:          true, // default so remote/standalone trace-agent keeps full container ID resolution until setup sets it from env

		TelemetryConfig: &TelemetryConfig{
			Endpoints:               []*Endpoint{{Host: TelemetryEndpointPrefix + "datadoghq.com"}},
			BatchSizeThresholdBytes: TelemetryDefaultBatchSizeThreshold,
			MaxInflightMemoryBytes:  TelemetryDefaultMaxInflightBytes,
		},
		EVPProxy: EVPProxy{
			Enabled:        true,
			MaxPayloadSize: 10 * 1024 * 1024,
		},
		OpenLineageProxy: OpenLineageProxy{
			Enabled:    true,
			APIVersion: 2,
		},

		Features:               make(map[string]struct{}),
		PeerTagsAggregation:    true,
		PeerTagsK8sScope:       true,
		ComputeStatsBySpanKind: true,
	}
}

func computeGlobalTags() map[string]string {
	if inAzureAppServices() {
		return traceutil.GetAppServicesTags()
	}

	tags := make(map[string]string)
	if inECSManagedInstancesSidecar() {
		tags["_dd.origin"] = "ecs_managed_instances"
	}
	return tags
}

// ErrContainerTagsFuncNotDefined is returned when the containerTags function is not defined.
var ErrContainerTagsFuncNotDefined = errors.New("containerTags function not defined")

func noopContainerTagsFunc(_ string) ([]string, error) {
	return nil, ErrContainerTagsFuncNotDefined
}

func noopContainerTagsWithCompletenessFunc(_ string) ([]string, bool, error) {
	return nil, false, ErrContainerTagsFuncNotDefined
}

// ErrContainerIDFromOriginInfoFuncNotDefined is returned when the ContainerIDFromOriginInfo function is not defined.
var ErrContainerIDFromOriginInfoFuncNotDefined = errors.New("ContainerIDFromOriginInfo function not defined")

// NoopContainerIDFromOriginInfoFunc is used when the ContainerIDFromOriginInfo function is not defined.
func NoopContainerIDFromOriginInfoFunc(_ origindetection.OriginInfo) (string, error) {
	return "", ErrContainerIDFromOriginInfoFuncNotDefined
}

// APIKey returns the first (main) endpoint's API key.
func (c *AgentConfig) APIKey() string {
	if len(c.Endpoints) == 0 {
		return ""
	}
	return c.Endpoints[0].APIKey
}

// UpdateAPIKey updates the API Key associated with the main endpoint.
func (c *AgentConfig) UpdateAPIKey(val string) {
	if len(c.Endpoints) == 0 {
		return
	}
	c.Endpoints[0].APIKey = val
}

// UpdateApplicationKey updates the application key the AI Guard proxy sends to Datadog, so that
// rotating app_key does not need a restart. Assigned in place like UpdateAPIKey above: this
// struct is copied by value into the /info payload, so it cannot hold a lock.
func (c *AgentConfig) UpdateApplicationKey(val string) {
	c.EVPProxy.ApplicationKey = val
}

// WriterEndpoints returns the endpoints the trace and stats writers send
// payloads to: Endpoints, minus the main endpoint (Endpoints[0]) when
// SkipMainEndpoint is set. Configuration validation guarantees that at least
// one non-failover endpoint remains when the main endpoint is skipped.
func (c *AgentConfig) WriterEndpoints() []*Endpoint {
	if !c.SkipMainEndpoint || len(c.Endpoints) == 0 {
		return c.Endpoints
	}
	return c.Endpoints[1:]
}

// HasWriterDestination reports whether at least one non-failover endpoint
// would receive traces and stats, taking SkipMainEndpoint into account.
func (c *AgentConfig) HasWriterDestination() bool {
	for _, e := range c.WriterEndpoints() {
		// A pending delegated-auth endpoint counts: a key is on its way.
		if e != nil && !e.IsMRF && e.Host != "" && (e.APIKey != "" || e.HasPendingDelegatedAuth) {
			return true
		}
	}
	return false
}

// NewHTTPClient returns a new http.Client to be used for outgoing connections to the
// Datadog API.
func (c *AgentConfig) NewHTTPClient() *ResetClient {
	return NewResetClient(c.ConnectionResetInterval, func() *http.Client {
		return &http.Client{
			Timeout:   10 * time.Second,
			Transport: c.NewHTTPTransport(),
		}
	})
}

// NewHTTPTransport returns a new http.Transport to be used for outgoing connections to
// the Datadog API.
func (c *AgentConfig) NewHTTPTransport() *http.Transport {
	if c.HTTPTransportFunc != nil {
		return c.HTTPTransportFunc()
	}
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: c.SkipSSLValidation},
		// below field values are from http.DefaultTransport (go1.12)
		Proxy: c.Proxy,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          100,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return transport
}

// HasFeature returns true if the agent has the given feature flag.
func (c *AgentConfig) HasFeature(feat string) bool {
	_, ok := c.Features[feat]
	return ok
}

// AllFeatures returns a slice of all the feature flags the agent has.
func (c *AgentConfig) AllFeatures() []string {
	feats := []string{}
	for feat := range c.Features {
		feats = append(feats, feat)
	}
	return feats
}

// mrfFailoverAPMMu protects AgentConfig.MRFFailoverAPMRC. It is a package-level
// lock, not a field, because AgentConfig is copied by value (for example to
// publish a scrubbed copy of the config).
var mrfFailoverAPMMu sync.RWMutex

// MRFFailoverAPM determines whether APM data should be failed over to the secondary (MRF) DC.
func (c *AgentConfig) MRFFailoverAPM() bool {
	mrfFailoverAPMMu.RLock()
	rc := c.MRFFailoverAPMRC
	mrfFailoverAPMMu.RUnlock()
	if rc != nil {
		return *rc
	}
	return c.MRFFailoverAPMDefault
}

// SetMRFFailoverAPMRC sets the failover_apm value received through remote config.
// nil means that remote config does not set it. It is safe to call while
// MRFFailoverAPM runs on other goroutines.
func (c *AgentConfig) SetMRFFailoverAPMRC(v *bool) {
	mrfFailoverAPMMu.Lock()
	c.MRFFailoverAPMRC = v
	mrfFailoverAPMMu.Unlock()
}

// ConfiguredPeerTags returns the set of peer tags that should be used
// for aggregation based on the various config values and the base set of tags.
// For callers that need to cache the result against the live semantic registry
// version (e.g. the Concentrator's hot path), use PeerTagsCache instead.
func (c *AgentConfig) ConfiguredPeerTags() []string {
	return c.PeerTagsCache().Keys
}

// ConfiguredSpanDerivedPrimaryTagKeys returns the configured span-derived primary
// tag keys used for stats aggregation.
//
// Deprecated/Experimental: this is only populated in serverless contexts (the
// Datadog AAS extension, or cmd/serverless-init for Cloud Run / Container Apps /
// Cloud Run Functions). Tracers should send additional_metric_tags instead.
func (c *AgentConfig) ConfiguredSpanDerivedPrimaryTagKeys() []string {
	if len(c.SpanDerivedPrimaryTagKeys) == 0 {
		return nil
	}
	return preparePeerTags(c.SpanDerivedPrimaryTagKeys)
}

func inAzureAppServices() bool {
	_, existsLinux := os.LookupEnv("WEBSITE_STACK")
	_, existsWin := os.LookupEnv("WEBSITE_APPSERVICEAPPLOGS_TRACE_ENABLED")
	return existsLinux || existsWin
}

func inECSManagedInstancesSidecar() bool {
	return os.Getenv("DD_ECS_DEPLOYMENT_MODE") == "sidecar" && os.Getenv("AWS_EXECUTION_ENV") == "AWS_ECS_MANAGED_INSTANCES"
}
