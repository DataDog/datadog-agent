// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package config

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"

	tlsutil "github.com/DataDog/datadog-agent/comp/logs-library/utils/tls"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/logs/types"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Logs source types
const (
	TCPType           = "tcp"
	UDPType           = "udp"
	FileType          = "file"
	DockerType        = "docker"
	ContainerdType    = "containerd"
	JournaldType      = "journald"
	IntegrationType   = "integration"
	WindowsEventType  = "windows_event"
	StringChannelType = "string_channel"

	// SyslogFormat for syslog-formatted log files (format: syslog)
	SyslogFormat string = "syslog"

	// UTF16BE for UTF-16 Big endian encoding
	UTF16BE string = "utf-16-be"
	// UTF16LE for UTF-16 Little Endian encoding
	UTF16LE string = "utf-16-le"
	// SHIFTJIS for Shift JIS (Japanese) encoding
	SHIFTJIS string = "shift-jis"
)

// LogsConfig represents a log source config, which can be for instance
// a file to tail or a port to listen to.
type LogsConfig struct {
	Type string

	IntegrationName string

	Port           int    `mapstructure:"port" json:"port" yaml:"port"`                                  // Network (tcp, udp)
	BindHost       string `mapstructure:"bind_host" json:"bind_host" yaml:"bind_host"`                   // Network (tcp, udp)
	IdleTimeout    string `mapstructure:"idle_timeout" json:"idle_timeout" yaml:"idle_timeout"`          // Network (tcp)
	MaxConnections int    `mapstructure:"max_connections" json:"max_connections" yaml:"max_connections"` // Network (tcp)
	// TLS is under active security review and is not ready for general use.
	TLS        *TLSListenerConfig `mapstructure:"tls" json:"tls,omitempty" yaml:"tls,omitempty"`
	AllowedIPs StringSliceField   `mapstructure:"allowed_ips" json:"allowed_ips,omitempty" yaml:"allowed_ips,omitempty"` // Network (tcp, udp)
	DeniedIPs  StringSliceField   `mapstructure:"denied_ips" json:"denied_ips,omitempty" yaml:"denied_ips,omitempty"`    // Network (tcp, udp)
	Path       string             // File, Journald

	Encoding     string           `mapstructure:"encoding" json:"encoding" yaml:"encoding"`                   // File
	ExcludePaths StringSliceField `mapstructure:"exclude_paths" json:"exclude_paths" yaml:"exclude_paths"`    // File
	TailingMode  string           `mapstructure:"start_position" json:"start_position" yaml:"start_position"` // File
	Format       string           `mapstructure:"format" json:"format" yaml:"format"`                         // Parsing format: "syslog" or "" (unstructured)

	ConfigID           string           `mapstructure:"config_id" json:"config_id" yaml:"config_id"`                            // Journald
	IncludeSystemUnits StringSliceField `mapstructure:"include_units" json:"include_units" yaml:"include_units"`                // Journald
	ExcludeSystemUnits StringSliceField `mapstructure:"exclude_units" json:"exclude_units" yaml:"exclude_units"`                // Journald
	IncludeUserUnits   StringSliceField `mapstructure:"include_user_units" json:"include_user_units" yaml:"include_user_units"` // Journald
	ExcludeUserUnits   StringSliceField `mapstructure:"exclude_user_units" json:"exclude_user_units" yaml:"exclude_user_units"` // Journald
	IncludeMatches     StringSliceField `mapstructure:"include_matches" json:"include_matches" yaml:"include_matches"`          // Journald
	ExcludeMatches     StringSliceField `mapstructure:"exclude_matches" json:"exclude_matches" yaml:"exclude_matches"`          // Journald
	ContainerMode      bool             `mapstructure:"container_mode" json:"container_mode" yaml:"container_mode"`             // Journald
	// Intentionally nillable string, as journald will decide on non-standard defaults if the field is not set.
	DefaultApplicationName *string `mapstructure:"default_application_name" json:"default_application_name" yaml:"default_application_name"` // Journald

	Image string // Docker
	Label string // Docker
	// Name contains the container name
	Name string // Docker
	// Identifier contains the container ID.  This is also set for File sources and used to
	// determine the appropriate tags for the logs.
	Identifier string // Docker, File

	ChannelPath string `mapstructure:"channel_path" json:"channel_path" yaml:"channel_path"` // Windows Event
	Query       string // Windows Event

	// used as input only by the Channel tailer.
	// could have been unidirectional but the tailer could not close it in this case.
	Channel chan *ChannelMessage

	// ChannelTags are the tags attached to messages on Channel; unlike Tags this can be
	// modified at runtime (as long as ChannelTagsMutex is held).
	ChannelTags StringSliceField

	// ChannelTagsMutex guards ChannelTags.
	ChannelTagsMutex sync.Mutex

	Service         string
	Source          string
	SourceCategory  string
	Tags            StringSliceField
	ProcessingRules []*ProcessingRule `mapstructure:"log_processing_rules" json:"log_processing_rules" yaml:"log_processing_rules"`
	// TagFilters removes matching tags from this source's logs before they reach the intake.
	// See logs_config.tag_filters for the pattern grammar.
	TagFilters *TagFilters `mapstructure:"tag_filters" json:"tag_filters" yaml:"tag_filters"`
	// ProcessRawMessage is used to process the raw message instead of only the content part of the message.
	ProcessRawMessage *bool `mapstructure:"process_raw_message" json:"process_raw_message" yaml:"process_raw_message"`

	// AttributeParsing controls whether the full syslog parser is active for
	// this source. When true, incoming lines are parsed into structured syslog
	// messages with metadata extraction, CEF/LEEF detection, and processing
	// rule support (e.g. remap_source). When false, a no-op parser is used
	// and lines pass through as raw text. When nil (unconfigured), it is
	// auto-enabled if any remap_source processing rule is defined, and
	// defaults to off otherwise. See IsAttributeParsingEnabled().
	AttributeParsing *bool `mapstructure:"attribute_parsing" json:"attribute_parsing" yaml:"attribute_parsing"`

	// DebugAttrParsing controls whether the syslog parser renders structured
	// JSON output (with "message", "syslog", and optionally "siem" keys) or
	// passes through the original log line as-is. When false (the default),
	// only the raw message is sent to intake. Set to true to include the full
	// structured envelope.
	DebugAttrParsing *bool `mapstructure:"debug_attr_parsing" json:"debug_attr_parsing" yaml:"debug_attr_parsing"`

	AutoMultiLine               *bool   `mapstructure:"auto_multi_line_detection" json:"auto_multi_line_detection" yaml:"auto_multi_line_detection"`
	AutoMultiLineSampleSize     int     `mapstructure:"auto_multi_line_sample_size" json:"auto_multi_line_sample_size" yaml:"auto_multi_line_sample_size"`
	AutoMultiLineMatchThreshold float64 `mapstructure:"auto_multi_line_match_threshold" json:"auto_multi_line_match_threshold" yaml:"auto_multi_line_match_threshold"`
	// AutoMultiLineOptions provides detailed configuration for auto multi-line detection specific to this source.
	// It maps to the 'auto_multi_line' key in the YAML configuration.
	AutoMultiLineOptions *SourceAutoMultiLineOptions `mapstructure:"auto_multi_line" json:"auto_multi_line" yaml:"auto_multi_line"`
	// ExperimentalAdaptiveSampling provides per-source overrides for the experimental adaptive sampler.
	// It maps to the 'experimental_adaptive_sampling' key in the YAML configuration.
	ExperimentalAdaptiveSampling *SourceAdaptiveSamplingOptions `mapstructure:"experimental_adaptive_sampling" json:"experimental_adaptive_sampling" yaml:"experimental_adaptive_sampling"`
	// ExperimentalNoisyLogDetection overrides the global noisy log detection toggle for this source when set.
	ExperimentalNoisyLogDetection *bool `mapstructure:"experimental_noisy_log_detection" json:"experimental_noisy_log_detection" yaml:"experimental_noisy_log_detection"`
	// ExperimentalNoisyLogDetectionShadowEnabled overrides shadow observation for this source.
	ExperimentalNoisyLogDetectionShadowEnabled *bool `mapstructure:"experimental_noisy_log_detection_shadow_enabled" json:"experimental_noisy_log_detection_shadow_enabled" yaml:"experimental_noisy_log_detection_shadow_enabled"`
	// CustomSamples holds the raw string content of the 'auto_multi_line_detection_custom_samples' YAML block.
	// Downstream code will be responsible for parsing this string.
	AutoMultiLineSamples []*AutoMultilineSample   `mapstructure:"auto_multi_line_detection_custom_samples" json:"auto_multi_line_detection_custom_samples" yaml:"auto_multi_line_detection_custom_samples"`
	FingerprintConfig    *types.FingerprintConfig `mapstructure:"fingerprint_config" json:"fingerprint_config" yaml:"fingerprint_config"`

	// MaxMessageSizeBytes overrides the global logs_config.max_message_size_bytes for this source.
	// If nil, the global setting is used.
	MaxMessageSizeBytes *int `mapstructure:"max_message_size_bytes" json:"max_message_size_bytes" yaml:"max_message_size_bytes"`

	// IntegrationSource is the source of the integration file that contains this source.
	IntegrationSource string `mapstructure:"integration_source" json:"integration_source" yaml:"integration_source"`
	// IntegrationFileIndex is the index of the integration file that contains this source.
	IntegrationSourceIndex int `mapstructure:"integration_source_index" json:"integration_source_index" yaml:"integration_source_index"`

	// NoFollow rejects symbolic links in every path component. It is set internally
	// and cannot be enabled through user configuration.
	NoFollow bool `json:"-" yaml:"-" mapstructure:"-"`
}

// SourceAutoMultiLineOptions defines per-source auto multi-line detection overrides.
// These settings allow for fine-grained control over auto multi-line detection
// for a specific log source, potentially overriding global configurations.
type SourceAutoMultiLineOptions struct {
	// EnableJSONDetection allows to enable or disable the detection of multi-line JSON logs for this source.
	EnableJSONDetection *bool `mapstructure:"enable_json_detection" json:"enable_json_detection,omitempty" yaml:"enable_json_detection"`

	// EnableDatetimeDetection allows to enable or disable the detection of multi-lines based on leading datetime stamps for this source.
	EnableDatetimeDetection *bool `mapstructure:"enable_datetime_detection" json:"enable_datetime_detection,omitempty" yaml:"enable_datetime_detection"`

	// MatchThreshold sets the similarity threshold to consider a pattern match for this source.
	TimestampDetectorMatchThreshold *float64 `mapstructure:"timestamp_detector_match_threshold" json:"timestamp_detector_match_threshold,omitempty" yaml:"timestamp_detector_match_threshold"`

	// TokenizerMaxInputBytes sets the maximum number of bytes the tokenizer will read for this source.
	TokenizerMaxInputBytes *int `mapstructure:"tokenizer_max_input_bytes" json:"tokenizer_max_input_bytes,omitempty" yaml:"tokenizer_max_input_bytes"`

	// PatternTableMaxSize sets the number of patterns auto multi line can use
	PatternTableMaxSize *int `mapstructure:"pattern_table_max_size" json:"pattern_table_max_size,omitempty" yaml:"pattern_table_max_size"`

	// PatternTableMatchThreshold sets the threshold for pattern table match for this source.
	PatternTableMatchThreshold *float64 `mapstructure:"pattern_table_match_threshold" json:"pattern_table_match_threshold,omitempty" yaml:"pattern_table_match_threshold"`

	// EnableJSONAggregation allows to enable or disable the aggregation of multi-line JSON logs for this source.
	EnableJSONAggregation *bool `mapstructure:"enable_json_aggregation" json:"enable_json_aggregation,omitempty" yaml:"enable_json_aggregation"`

	// TagAggregatedJSON allows to enable or disable the tagging of aggregated JSON logs for this source.
	TagAggregatedJSON *bool `mapstructure:"tag_aggregated_json" json:"tag_aggregated_json,omitempty" yaml:"tag_aggregated_json"`

	// StackTraceParsers overrides the list of enabled stack trace parsers for this source.
	// Valid names match keys in the parser registry (e.g. "go"). An empty list disables
	// stack trace aggregation for this source.
	StackTraceParsers *[]string `mapstructure:"stack_trace_parsers" json:"stack_trace_parsers,omitempty" yaml:"stack_trace_parsers"`
}

// SourceAdaptiveSamplingOptions defines per-source overrides for the experimental adaptive sampler.
type SourceAdaptiveSamplingOptions struct {
	// Enabled overrides the global adaptive sampling toggle for this source when set.
	Enabled *bool `mapstructure:"enabled" json:"enabled" yaml:"enabled"`

	// MaxPatterns overrides the maximum number of patterns tracked for this source when set.
	MaxPatterns *int `mapstructure:"max_patterns" json:"max_patterns" yaml:"max_patterns"`

	// RateLimit overrides the steady-state logs per second allowed per pattern for this source when set.
	RateLimit *float64 `mapstructure:"rate_limit" json:"rate_limit" yaml:"rate_limit"`

	// BurstSize overrides the maximum accumulated credits per pattern for this source when set.
	BurstSize *float64 `mapstructure:"burst_size" json:"burst_size" yaml:"burst_size"`

	// MatchThreshold overrides the token match threshold for this source when set.
	MatchThreshold *float64 `mapstructure:"match_threshold" json:"match_threshold" yaml:"match_threshold"`

	// TokenizerMaxInputBytes overrides the sampler tokenizer minimum input bytes for this source when set.
	TokenizerMaxInputBytes *int `mapstructure:"tokenizer_max_input_bytes" json:"tokenizer_max_input_bytes" yaml:"tokenizer_max_input_bytes"`

	// ProtectImportantLogs overrides whether important logs bypass adaptive sampling for this source when set.
	ProtectImportantLogs *bool `mapstructure:"protect_important_logs" json:"protect_important_logs" yaml:"protect_important_logs"`

	// TagPatternHash overrides whether logs are tagged with their sampler pattern hash for this source when set.
	TagPatternHash *bool `mapstructure:"tag_pattern_hash" json:"tag_pattern_hash" yaml:"tag_pattern_hash"`

	// Include limits adaptive sampling to logs matching at least one rule when set.
	Include []*AdaptiveSamplingRule `mapstructure:"include" json:"include" yaml:"include"`

	// Exclude prevents adaptive sampling from applying to logs matching any rule when set.
	Exclude []*AdaptiveSamplingRule `mapstructure:"exclude" json:"exclude" yaml:"exclude"`

	// SmartSeverityProfiles overrides smart severity profile behavior when the tailer starts and reloads it on ReplaceSource.
	SmartSeverityProfiles *SourceSmartSeverityProfilesOptions `mapstructure:"smart_severity_profiles" json:"smart_severity_profiles" yaml:"smart_severity_profiles"`
}

// SourceSmartSeverityProfilesOptions defines per-source overrides for smart severity profiles; requires logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled to be true globally.
// Applied when the tailer starts and reloaded if an active file tailer switches sources via ReplaceSource.
type SourceSmartSeverityProfilesOptions struct {
	// Enabled overrides whether smart severity profiles apply to this source when logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled is true globally (opting in under opt_in_only or overriding allow_services/block_services).
	Enabled *bool `mapstructure:"enabled" json:"enabled" yaml:"enabled"`

	// Medium overrides the Medium severity sampling profile for this source when set.
	Medium *SourceSmartSeverityProfileOptions `mapstructure:"medium" json:"medium" yaml:"medium"`

	// High overrides the High severity sampling profile for this source when set.
	High *SourceSmartSeverityProfileOptions `mapstructure:"high" json:"high" yaml:"high"`
}

// SourceSmartSeverityProfileOptions defines per-source sampling overrides for one severity level.
type SourceSmartSeverityProfileOptions struct {
	// PassThrough overrides pass_through for this severity level when set.
	PassThrough *bool `mapstructure:"pass_through" json:"pass_through" yaml:"pass_through"`

	// RateLimit overrides rate_limit for this severity level when set.
	RateLimit *float64 `mapstructure:"rate_limit" json:"rate_limit" yaml:"rate_limit"`

	// BurstSize overrides burst_size for this severity level when set.
	BurstSize *float64 `mapstructure:"burst_size" json:"burst_size" yaml:"burst_size"`
}

// AdaptiveSamplingRule defines a log matching rule for adaptive sampler include/exclude filters.
type AdaptiveSamplingRule struct {
	// Regex is matched against the raw log content.
	Regex string `mapstructure:"regex,omitempty" json:"regex,omitempty" yaml:"regex,omitempty"`

	// Sample is tokenized and structurally matched against the log content.
	Sample string `mapstructure:"sample,omitempty" json:"sample,omitempty" yaml:"sample,omitempty"`
}

// AutoMultilineSample defines a sample used to create auto multiline detection
// rules
type AutoMultilineSample struct {
	// Sample is a raw log message sample used to aggregate logs.
	Sample string `mapstructure:"sample" json:"sample" yaml:"sample"`
	// MatchThreshold is the ratio of tokens that must match between the sample and the log message to consider it a match.
	// From a user perspective, this is how similar the log has to be to the sample to be considered a match.
	// Optional - Default value is 0.75.
	MatchThreshold *float64 `mapstructure:"match_threshold,omitempty" json:"match_threshold,omitempty"`
	// Regex is a pattern used to aggregate logs. NOTE that you can use either a sample or a regex, but not both.
	Regex string `mapstructure:"regex,omitempty" json:"regex,omitempty"`
	// Label is the label to apply to the log message if it matches the sample.
	// Optional - Default value is "start_group".
	Label *string `mapstructure:"label,omitempty" json:"label,omitempty"`
}

// TLSListenerConfig holds user-facing TLS settings for a TCP log listener,
// deserialized directly from YAML/JSON. String fields are validated and
// converted to typed values when building the TLS configuration.
type TLSListenerConfig struct {
	CertFile      string `mapstructure:"cert_file" json:"cert_file" yaml:"cert_file"`
	KeyFile       string `mapstructure:"key_file" json:"key_file" yaml:"key_file"`
	CAFile        string `mapstructure:"ca_file" json:"ca_file" yaml:"ca_file"`
	ClientAuth    string `mapstructure:"client_auth" json:"client_auth" yaml:"client_auth"`
	MinTLSVersion string `mapstructure:"min_tls_version" json:"min_tls_version" yaml:"min_tls_version"`
}

// BuildTLSConfig validates user-facing strings, converts them to typed values,
// and delegates to tlsutil.ServerConfig to build the *tls.Config.
func (t *TLSListenerConfig) BuildTLSConfig(ctx context.Context) (*tls.Config, error) {
	minVer, err := parseTLSVersion(t.MinTLSVersion)
	if err != nil {
		return nil, err
	}
	clientAuth, err := parseClientAuth(t.ClientAuth)
	if err != nil {
		return nil, err
	}
	cfg := &tlsutil.ServerConfig{
		CertFile:   t.CertFile,
		KeyFile:    t.KeyFile,
		CAFile:     t.CAFile,
		ClientAuth: clientAuth,
		MinVersion: minVer,
	}
	return cfg.BuildTLSConfig(ctx)
}

var validTLSVersions = map[string]uint16{
	"":        tls.VersionTLS12,
	"tlsv1.2": tls.VersionTLS12,
	"tlsv1.3": tls.VersionTLS13,
}

func parseTLSVersion(v string) (uint16, error) {
	ver, ok := validTLSVersions[strings.ToLower(v)]
	if !ok {
		return 0, fmt.Errorf("unrecognized min_tls_version %q; valid values: tlsv1.2, tlsv1.3", v)
	}
	return ver, nil
}

var validClientAuthModes = map[string]tls.ClientAuthType{
	"":         tls.NoClientCert,
	"none":     tls.NoClientCert,
	"optional": tls.VerifyClientCertIfGiven,
	"required": tls.RequireAndVerifyClientCert,
}

func parseClientAuth(s string) (tls.ClientAuthType, error) {
	auth, ok := validClientAuthModes[strings.ToLower(s)]
	if !ok {
		return 0, fmt.Errorf("unrecognized client_auth %q; valid values: none, optional, required", s)
	}
	return auth, nil
}

// StringSliceField is a custom type for unmarshalling comma-separated string values or typical yaml fields into a slice of strings.
type StringSliceField []string

// UnmarshalYAML is a custom unmarshalling function is needed for string array fields to split comma-separated values.
func (t *StringSliceField) UnmarshalYAML(unmarshal func(interface{}) error) error {
	var str string
	if err := unmarshal(&str); err == nil {
		// note that we are intentionally avoiding the trimming of any spaces whilst splitting the string
		str = strings.ReplaceAll(str, "\n", "")
		*t = strings.Split(str, ",")
		return nil
	}

	var raw []interface{}
	if err := unmarshal(&raw); err == nil {
		for _, item := range raw {
			if str, ok := item.(string); ok {
				*t = append(*t, str)
			} else {
				return fmt.Errorf("cannot unmarshal %v into a string", item)
			}
		}
		return nil
	}
	return errors.New("could not parse YAML config, please double check the yaml files")
}

// Dump dumps the contents of this struct to a string, for debugging purposes.
func (c *LogsConfig) Dump(multiline bool) string {
	if c == nil {
		return "&LogsConfig(nil)"
	}

	var b strings.Builder
	ws := func(fmt string) string {
		if multiline {
			return "\n\t" + fmt
		}
		return " " + fmt
	}

	fmt.Fprint(&b, ws("&LogsConfig{"))
	fmt.Fprintf(&b, ws("Type: %#v,"), c.Type)
	switch c.Type {
	case TCPType:
		fmt.Fprintf(&b, ws("Port: %d,"), c.Port)
		fmt.Fprintf(&b, ws("IdleTimeout: %#v,"), c.IdleTimeout)
		if c.TLS != nil {
			fmt.Fprintf(&b, ws("TLS: {CertFile: %#v, KeyFile: %#v, CAFile: %#v, ClientAuth: %#v, MinTLSVersion: %#v},"),
				c.TLS.CertFile, c.TLS.KeyFile, c.TLS.CAFile, c.TLS.ClientAuth, c.TLS.MinTLSVersion)
		}
		if c.Format != "" {
			fmt.Fprintf(&b, ws("Format: %#v,"), c.Format)
		}
	case UDPType:
		fmt.Fprintf(&b, ws("Port: %d,"), c.Port)
		fmt.Fprintf(&b, ws("IdleTimeout: %#v,"), c.IdleTimeout)
		if c.Format != "" {
			fmt.Fprintf(&b, ws("Format: %#v,"), c.Format)
		}
	case FileType:
		fmt.Fprintf(&b, ws("Path: %#v,"), c.Path)
		fmt.Fprintf(&b, ws("Encoding: %#v,"), c.Encoding)
		fmt.Fprintf(&b, ws("Identifier: %#v,"), c.Identifier)
		fmt.Fprintf(&b, ws("ExcludePaths: %#v,"), c.ExcludePaths)
		fmt.Fprintf(&b, ws("TailingMode: %#v,"), c.TailingMode)
		if c.Format != "" {
			fmt.Fprintf(&b, ws("Format: %#v,"), c.Format)
		}
	case DockerType, ContainerdType:
		fmt.Fprintf(&b, ws("Image: %#v,"), c.Image)
		fmt.Fprintf(&b, ws("Label: %#v,"), c.Label)
		fmt.Fprintf(&b, ws("Name: %#v,"), c.Name)
		fmt.Fprintf(&b, ws("Identifier: %#v,"), c.Identifier)
		fmt.Fprintf(&b, ws("TailingMode: %#v,"), c.TailingMode)
	case JournaldType:
		fmt.Fprintf(&b, ws("Path: %#v,"), c.Path)
		fmt.Fprintf(&b, ws("IncludeSystemUnits: %#v,"), c.IncludeSystemUnits)
		fmt.Fprintf(&b, ws("ExcludeSystemUnits: %#v,"), c.ExcludeSystemUnits)
		fmt.Fprintf(&b, ws("IncludeUserUnits: %#v,"), c.IncludeUserUnits)
		fmt.Fprintf(&b, ws("ExcludeUserUnits: %#v,"), c.ExcludeUserUnits)
		fmt.Fprintf(&b, ws("ContainerMode: %t,"), c.ContainerMode)
	case WindowsEventType:
		fmt.Fprintf(&b, ws("ChannelPath: %#v,"), c.ChannelPath)
		fmt.Fprintf(&b, ws("Query: %#v,"), c.Query)
	case StringChannelType:
		fmt.Fprintf(&b, ws("Channel: %p,"), c.Channel)
		c.ChannelTagsMutex.Lock()
		fmt.Fprintf(&b, ws("ChannelTags: %#v,"), c.ChannelTags)
		c.ChannelTagsMutex.Unlock()
	}
	if len(c.AllowedIPs) > 0 {
		fmt.Fprintf(&b, ws("AllowedIPs: %#v,"), []string(c.AllowedIPs))
	}
	if len(c.DeniedIPs) > 0 {
		fmt.Fprintf(&b, ws("DeniedIPs: %#v,"), []string(c.DeniedIPs))
	}
	fmt.Fprintf(&b, ws("Service: %#v,"), c.Service)
	fmt.Fprintf(&b, ws("Source: %#v,"), c.Source)
	fmt.Fprintf(&b, ws("SourceCategory: %#v,"), c.SourceCategory)
	fmt.Fprintf(&b, ws("Tags: %#v,"), c.Tags)
	fmt.Fprintf(&b, ws("ProcessingRules: %#v,"), c.ProcessingRules)
	fmt.Fprintf(&b, ws("TagFilters: %#v,"), c.TagFilters)
	if c.ProcessRawMessage != nil {
		fmt.Fprintf(&b, ws("ProcessRawMessage: %t,"), *c.ProcessRawMessage)
	} else {
		fmt.Fprint(&b, ws("ProcessRawMessage: nil,"))
	}
	fmt.Fprintf(&b, ws("ShouldProcessRawMessage(): %#v,"), c.ShouldProcessRawMessage())
	if c.AutoMultiLine != nil {
		fmt.Fprintf(&b, ws("AutoMultiLine: %t,"), *c.AutoMultiLine)
	} else {
		fmt.Fprint(&b, ws("AutoMultiLine: nil,"))
	}
	fmt.Fprintf(&b, ws("AutoMultiLineSampleSize: %d,"), c.AutoMultiLineSampleSize)
	fmt.Fprintf(&b, ws("AutoMultiLineMatchThreshold: %f,"), c.AutoMultiLineMatchThreshold)
	if c.FingerprintConfig != nil {
		fmt.Fprintf(&b, ws("FingerprintConfig: %+v}"), c.FingerprintConfig)
	} else {
		fmt.Fprint(&b, ws("FingerprintConfig: nil}"))
	}
	return b.String()
}

// PublicJSON serialize the structure to make sure we only export fields that can be relevant to customers.
// This is used to send the logs config to the backend as part of the metadata payload.
func (c *LogsConfig) PublicJSON() ([]byte, error) {
	// Export only fields that are explicitly documented in the public documentation
	return json.Marshal(&struct {
		Type                        string                      `json:"type,omitempty"`
		Port                        int                         `json:"port,omitempty"`           // Network
		Path                        string                      `json:"path,omitempty"`           // File, Journald
		Encoding                    string                      `json:"encoding,omitempty"`       // File
		ExcludePaths                []string                    `json:"exclude_paths,omitempty"`  // File
		TailingMode                 string                      `json:"start_position,omitempty"` // File
		Format                      string                      `json:"format,omitempty"`         // Parsing format
		ChannelPath                 string                      `json:"channel_path,omitempty"`   // Windows Event
		Query                       string                      `json:"query,omitempty"`          // Windows Event
		Service                     string                      `json:"service,omitempty"`
		Source                      string                      `json:"source,omitempty"`
		SourceCategory              string                      `json:"source_category,omitempty"`
		Tags                        []string                    `json:"tags,omitempty"`
		ProcessingRules             []*ProcessingRule           `json:"log_processing_rules,omitempty"`
		ProcessRawMessage           *bool                       `json:"process_raw_message,omitempty"`
		AttributeParsing            *bool                       `json:"attribute_parsing,omitempty"`
		DebugAttrParsing            *bool                       `json:"debug_attr_parsing,omitempty"`
		AutoMultiLine               *bool                       `json:"auto_multi_line_detection,omitempty"`
		AutoMultiLineSampleSize     int                         `json:"auto_multi_line_sample_size,omitempty"`
		AutoMultiLineMatchThreshold float64                     `json:"auto_multi_line_match_threshold,omitempty"`
		AutoMultiLineOptions        *SourceAutoMultiLineOptions `json:"auto_multi_line,omitempty"`
		MaxMessageSizeBytes         *int                        `json:"max_message_size_bytes,omitempty"`
		FingerprintConfig           *types.FingerprintConfig    `json:"fingerprint_config,omitempty"`
	}{
		Type:                        c.Type,
		Port:                        c.Port,
		Path:                        c.Path,
		Encoding:                    c.Encoding,
		ExcludePaths:                c.ExcludePaths,
		TailingMode:                 c.TailingMode,
		Format:                      c.Format,
		ChannelPath:                 c.ChannelPath,
		Query:                       c.Query,
		Service:                     c.Service,
		Source:                      c.Source,
		SourceCategory:              c.SourceCategory,
		Tags:                        c.Tags,
		ProcessingRules:             c.ProcessingRules,
		ProcessRawMessage:           c.ProcessRawMessage,
		AttributeParsing:            c.AttributeParsing,
		DebugAttrParsing:            c.DebugAttrParsing,
		AutoMultiLine:               c.AutoMultiLine,
		AutoMultiLineSampleSize:     c.AutoMultiLineSampleSize,
		AutoMultiLineMatchThreshold: c.AutoMultiLineMatchThreshold,
		AutoMultiLineOptions:        c.AutoMultiLineOptions,
		MaxMessageSizeBytes:         c.MaxMessageSizeBytes,
		FingerprintConfig:           c.FingerprintConfig,
	})
}

// TailingMode type
type TailingMode uint8

// Tailing Modes
const (
	ForceBeginning = iota
	ForceEnd
	Beginning
	End
)

var tailingModeTuples = []struct {
	s string
	m TailingMode
}{
	{"forceBeginning", ForceBeginning},
	{"forceEnd", ForceEnd},
	{"beginning", Beginning},
	{"end", End},
}

// TailingModeFromString parses a string and returns a corresponding tailing mode, default to End if not found
func TailingModeFromString(mode string) (TailingMode, bool) {
	for _, t := range tailingModeTuples {
		if t.s == mode {
			return t.m, true
		}
	}
	return End, false
}

// TailingModeToString returns seelog string representation for a specified tailing mode. Returns "" for invalid tailing mode.
func (mode TailingMode) String() string {
	for _, t := range tailingModeTuples {
		if t.m == mode {
			return t.s
		}
	}
	return ""
}

// ApplyDefaults populates any zero-value fields with their intended defaults.
// This is called after the config is parsed but before Validate().
func (c *LogsConfig) ApplyDefaults(_ pkgconfigmodel.Reader) {
}

// Validate returns an error if the config is misconfigured
func (c *LogsConfig) Validate() error {
	switch {
	case c.Type == "":
		// user don't have to specify a logs-config type when defining
		// an autodiscovery label because so we must override it at some point,
		// this check is mostly used for sanity purposed to detect an override miss.
		return errors.New("a config must have a type")
	case c.Type == FileType:
		if c.Path == "" {
			return errors.New("file source must have a path")
		}
		err := c.validateTailingMode()
		if err != nil {
			return err
		}
	case c.Type == TCPType && c.Port == 0:
		return errors.New("tcp source must have a port")
	case c.Type == UDPType && c.Port == 0:
		return errors.New("udp source must have a port")
	}

	if err := c.validateTLS(); err != nil {
		return err
	}

	if err := c.validateIPFilter(); err != nil {
		return err
	}

	if c.Format != "" && c.Format != SyslogFormat {
		return fmt.Errorf("unsupported format %q (supported: %q or empty)", c.Format, SyslogFormat)
	}

	if c.Format == SyslogFormat && c.Encoding != "" {
		log.Warn("non-UTF-8 encodings are not currently supported by the syslog format. The encoding setting will be ignored.")
	}

	err := ValidateFingerprintConfig(c.FingerprintConfig)
	if err != nil {
		return err
	}

	err = ValidateProcessingRules(c.ProcessingRules)
	if err != nil {
		return err
	}
	return CompileProcessingRules(c.ProcessingRules)
}

func (c *LogsConfig) validateTailingMode() error {
	mode, found := TailingModeFromString(c.TailingMode)
	if !found && c.TailingMode != "" {
		return fmt.Errorf("invalid tailing mode '%v' for %v", c.TailingMode, c.Path)
	}

	isWildcardWithBeginning := ContainsWildcard(c.Path) && (mode == Beginning || mode == ForceBeginning)
	noFingerprinting := c.FingerprintConfig == nil || c.FingerprintConfig.FingerprintStrategy == "disabled"

	if isWildcardWithBeginning && noFingerprinting {
		log.Warnf("Using wildcard path %v with start_position: %v without fingerprinting may cause duplicate log reads during rotation.", c.Path, c.TailingMode)
	}
	return nil
}

func (c *LogsConfig) validateTLS() error {
	if c.TLS == nil {
		return nil
	}
	if c.Type != TCPType {
		return fmt.Errorf("tls configuration is only supported for %s sources, got %s", TCPType, c.Type)
	}
	if c.TLS.CertFile == "" || c.TLS.KeyFile == "" {
		return errors.New("tls requires both cert_file and key_file")
	}
	if _, err := parseTLSVersion(c.TLS.MinTLSVersion); err != nil {
		return err
	}
	auth, err := parseClientAuth(c.TLS.ClientAuth)
	if err != nil {
		return err
	}
	if tlsutil.ClientAuthRequiresVerification(auth) && c.TLS.CAFile == "" {
		return fmt.Errorf("tls client_auth %q requires ca_file to be set", c.TLS.ClientAuth)
	}
	tlsutil.WarnKeyFilePermissions(c.TLS.KeyFile)
	return nil
}

func (c *LogsConfig) validateIPFilter() error {
	if len(c.AllowedIPs) == 0 && len(c.DeniedIPs) == 0 {
		return nil
	}
	if c.Type != TCPType && c.Type != UDPType {
		return fmt.Errorf("allowed_ips/denied_ips are only supported for %s and %s sources, got %s", TCPType, UDPType, c.Type)
	}
	for _, entry := range c.AllowedIPs {
		if err := validateIPOrCIDR(entry); err != nil {
			return fmt.Errorf("invalid allowed_ips entry %q: %w", entry, err)
		}
	}
	for _, entry := range c.DeniedIPs {
		if err := validateIPOrCIDR(entry); err != nil {
			return fmt.Errorf("invalid denied_ips entry %q: %w", entry, err)
		}
	}
	return nil
}

func validateIPOrCIDR(s string) error {
	s = strings.TrimSpace(s)
	if _, err := netip.ParsePrefix(s); err == nil {
		return nil
	}
	if _, err := netip.ParseAddr(s); err == nil {
		return nil
	}
	return errors.New("not a valid IP address or CIDR")
}

// LegacyAutoMultiLineEnabled determines whether the agent has fallen back to legacy auto multi line detection
// for compatibility reasons.
func (c *LogsConfig) LegacyAutoMultiLineEnabled(coreConfig pkgconfigmodel.Reader) bool {

	// Handle explicit user initiated fallback to V1
	if coreConfig.GetBool("logs_config.force_auto_multi_line_detection_v1") {
		log.Info("Auto multi line detection falling back to legacy mode for log source:", c.Source, "because the force_auto_multi_line_detection_v1 is set to true.")
		return c.AutoMultiLineEnabled(coreConfig)
	}

	// Handle transparent fallback if V1 was explicitly configured.
	if c.AutoMultiLineSampleSize != 0 || coreConfig.IsConfigured("logs_config.auto_multi_line_default_sample_size") {
		log.Warn("Auto multi line detection falling back to legacy mode for log source:", c.Source, "because the sample size has been set to a non-default value.")
		return c.AutoMultiLineEnabled(coreConfig)
	}
	if c.AutoMultiLineMatchThreshold != 0 || coreConfig.IsConfigured("logs_config.auto_multi_line_default_match_threshold") {
		log.Warn("Auto multi line detection falling back to legacy mode for log source:", c.Source, "because the match threshold has been set to a non-default value.")
		return c.AutoMultiLineEnabled(coreConfig)
	}

	if coreConfig.IsConfigured("logs_config.auto_multi_line_default_match_timeout") {
		log.Warn("Auto multi line detection falling back to legacy mode for log source:", c.Source, "because the match timeout has been set to a non-default value.")
		return c.AutoMultiLineEnabled(coreConfig)
	}
	return false
}

// AutoMultiLineStatus returns whether auto multi line detection is enabled for this config
// and whether the result comes from the agent's built-in default (i.e. no per-source override
// and no explicit global configuration). The isDefault flag is true only when changing the
// built-in default would alter this source's behavior.
func (c *LogsConfig) AutoMultiLineStatus(coreConfig pkgconfigmodel.Reader) (enabled bool, isDefault bool) {
	if c.AutoMultiLine != nil {
		return *c.AutoMultiLine, false
	}
	if coreConfig.IsConfigured("logs_config.experimental_auto_multi_line_detection") {
		log.Warn("logs_config.experimental_auto_multi_line_detection is deprecated, use logs_config.auto_multi_line_detection instead")
	}
	isDefault = !coreConfig.IsConfigured("logs_config.auto_multi_line_detection") &&
		!coreConfig.IsConfigured("logs_config.experimental_auto_multi_line_detection")
	return coreConfig.GetBool("logs_config.auto_multi_line_detection") || coreConfig.GetBool("logs_config.experimental_auto_multi_line_detection"), isDefault
}

// AutoMultiLineEnabled determines whether auto multi line detection is enabled for this config,
// considering both the agent-wide logs_config.auto_multi_line_detection and any config for this
// particular log source.
func (c *LogsConfig) AutoMultiLineEnabled(coreConfig pkgconfigmodel.Reader) bool {
	enabled, isDefault := c.AutoMultiLineStatus(coreConfig)
	if c.Type == UDPType {
		if isDefault {
			// UDP datagrams are documented as complete messages; don't let them
			// silently inherit the global auto-multi-line default.
			return false
		}
		if enabled {
			log.Warn("Auto multi line detection is not supported for UDP sources, but it has been enabled for log source:", c.Source)
		}
	}
	return enabled
}

// ShouldProcessRawMessage returns if the raw message should be processed instead
// of only the message content.
// This is tightly linked to how messages are transmitted through the pipeline.
// If returning true, tailers using structured message (journald, windowsevents)
// will fall back to original behavior of sending the whole message (e.g. JSON
// for journald) for post-processing.
// Otherwise, the message content is extracted from the structured message and
// only this part is post-processed and sent to the intake.
func (c *LogsConfig) ShouldProcessRawMessage() bool {
	if c.ProcessRawMessage != nil {
		return *c.ProcessRawMessage
	}
	return true // default behaviour when nothing's been configured
}

// IsAttributeParsingEnabled returns whether the full syslog parser should be
// active for this source. When AttributeParsing is explicitly set, that value
// is used. When nil (unconfigured), it is auto-enabled if debug_attr_parsing is
// on or if any remap_source processing rule — either per-source or global — is
// defined, and defaults to false otherwise.
func (c *LogsConfig) IsAttributeParsingEnabled(coreConfig pkgconfigmodel.Reader) bool {
	if c.AttributeParsing != nil {
		return *c.AttributeParsing
	}
	// Debug rendering requires the syslog parser to run: enabling
	// debug_attr_parsing without attribute_parsing would otherwise install the
	// noop parser and silently emit raw text instead of the structured envelope.
	if c.DebugAttrParsing != nil && *c.DebugAttrParsing {
		return true
	}
	for _, rule := range c.ProcessingRules {
		if rule.Type == RemapSource {
			return true
		}
	}
	globalRules, _ := GlobalProcessingRules(coreConfig)
	for _, rule := range globalRules {
		if rule.Type == RemapSource {
			return true
		}
	}
	return false
}

// IsDebugAttrParsingEnabled returns whether the syslog parser should render
// the full structured JSON envelope (message + syslog + siem keys). When nil
// (unconfigured), it defaults to false — only the raw message is rendered.
func (c *LogsConfig) IsDebugAttrParsingEnabled() bool {
	if c.DebugAttrParsing != nil {
		return *c.DebugAttrParsing
	}
	return false
}

// GetMaxMessageSizeBytes returns the per-source max message size if configured,
// or falls back to the global logs_config.max_message_size_bytes setting.
func (c *LogsConfig) GetMaxMessageSizeBytes(coreConfig pkgconfigmodel.Reader) int {
	if c.MaxMessageSizeBytes != nil {
		return *c.MaxMessageSizeBytes
	}
	return MaxMessageSizeBytes(coreConfig)
}

// ContainsWildcard returns true if the path contains any wildcard character
func ContainsWildcard(path string) bool {
	return strings.ContainsAny(path, "*?[")
}
