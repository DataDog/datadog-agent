// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package config

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	pkgconfigutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/scrubber"
)

// EPIntakeVersion is the events platform intake API version
type EPIntakeVersion uint8

// IntakeTrackType indicates the type of an endpoint intake.
type IntakeTrackType string

// IntakeProtocol indicates the protocol to use for an endpoint intake.
type IntakeProtocol string

// IntakeOrigin indicates the log source to use for an endpoint intake.
type IntakeOrigin string

const (
	_ EPIntakeVersion = iota
	// EPIntakeVersion1 is version 1 of the events platform intake API
	EPIntakeVersion1
	// EPIntakeVersion2 is version 2 of the events platform intake API
	EPIntakeVersion2
)

// EmptyPathPrefix is the default path prefix for the endpoint.
const EmptyPathPrefix = ""

// DiagnosticProtocol specifies which protocol to use for diagnostic endpoints.
type DiagnosticProtocol int

const (
	// DiagnosticHTTP builds HTTP endpoints for diagnostic use
	DiagnosticHTTP DiagnosticProtocol = iota
	// DiagnosticTCP builds TCP endpoints for diagnostic use
	DiagnosticTCP
)

// Endpoint holds all the organization and network parameters to send logs to Datadog.
type Endpoint struct {
	isReliable bool
	useSSL     bool

	credential *atomic.Pointer[endpointCredential]
	// delegatedAuthDirective identifies the pending list entry across config updates.
	delegatedAuthDirective string
	// The path of the config used to get the API key. This path is used to listen for configuration updates from
	// the config.
	configSettingPath string
	// was this endpoint an "additional_endpoints"
	isAdditionalEndpoint bool
	// the index of this endpoint config within "additional_endpoints" settings. This is needed to not
	// wrongly update an endpoint when an API key is linked to multuple endpoints.
	additionalEndpointsIdx int
	// additionalEndpointsCount detects runtime insertions and removals that invalidate the index.
	additionalEndpointsCount int
	// additionalEndpointIdentity binds credential updates to the original endpoint route.
	additionalEndpointIdentity      [sha256.Size]byte
	additionalEndpointIdentityValid bool
	selector                        *endpointSelector
	// isObsPipelineWorker is true for an Observability Pipelines Worker endpoint, which intake routing never touches.
	isObsPipelineWorker bool
	// routedFrom is the configured host of an endpoint whose host was replaced by intake routing, or "".
	routedFrom string

	Host                    string `mapstructure:"host" json:"host"`
	Port                    int
	PathPrefix              string `mapstructure:"path_prefix" json:"path_prefix"`
	UseCompression          bool   `mapstructure:"use_compression" json:"use_compression"`
	CompressionKind         string `mapstructure:"compression_kind" json:"compression_kind"`
	CompressionLevel        int    `mapstructure:"compression_level" json:"compression_level"`
	ProxyAddress            string
	IsMRF                   bool `mapstructure:"-" json:"-"`
	ConnectionResetInterval time.Duration

	BackoffFactor    float64
	BackoffBase      float64
	BackoffMax       float64
	RecoveryInterval int
	RecoveryReset    bool

	Version   EPIntakeVersion
	TrackType IntakeTrackType
	Protocol  IntakeProtocol
	Origin    IntakeOrigin

	ExtraHTTPHeaders map[string]string
}

type endpointCredential struct {
	apiKey  string
	pending bool
	invalid bool
}

func (e *Endpoint) storeCredentialUnlessInvalid(credential *endpointCredential) bool {
	for {
		current := e.credential.Load()
		if current != nil && current.invalid {
			return false
		}
		if e.credential.CompareAndSwap(current, credential) {
			return true
		}
	}
}

func newEndpointCredential(apiKey string, pending bool) *atomic.Pointer[endpointCredential] {
	credential := &atomic.Pointer[endpointCredential]{}
	credential.Store(&endpointCredential{apiKey: apiKey, pending: pending})
	return credential
}

// unmarshalEndpoint is used to load additional endpoints from the configuration which stored as JSON/mapstructure.
// A different type is used than Endpoint since we want some fields to be private in Endpoint (APIKey, IsReliable, ...).
type unmarshalEndpoint struct {
	Experimental any    `mapstructure:"experimental" json:"experimental,omitempty"`
	APIKey       string `mapstructure:"api_key" json:"api_key"`
	IsReliable   *bool  `mapstructure:"is_reliable" json:"is_reliable"`
	UseSSL       *bool  `mapstructure:"use_ssl" json:"use_ssl"`

	// ConnectionResetIntervalSeconds is the per-endpoint connection reset interval in seconds.
	// A nil value means "not set" and will inherit the main endpoint's value.
	// A zero value explicitly disables connection resets for this endpoint.
	ConnectionResetIntervalSeconds *int `mapstructure:"connection_reset_interval" json:"connection_reset_interval"`

	Endpoint `mapstructure:",squash"`
}

type endpointSelector struct {
	value any
}

func (e unmarshalEndpoint) selectorConfig() *endpointSelector {
	if e.Experimental == nil {
		return nil
	}
	block, ok := endpointSelectorObject(e.Experimental)
	if !ok {
		return &endpointSelector{}
	}
	if selector, configured := block["include_if"]; configured {
		return &endpointSelector{value: selector}
	}
	return nil
}

const primaryEndpointSelectorKey = "logs_config.primary_endpoint"

func hasPrimaryEndpointSelector(cfg model.Reader) bool {
	return cfg.IsConfigured(primaryEndpointSelectorKey)
}

// PrimaryEndpointSelector returns the selector for the existing primary destination.
func PrimaryEndpointSelector(cfg model.Reader) (string, bool, error) {
	if !hasPrimaryEndpointSelector(cfg) {
		return "", false, nil
	}
	block, _ := endpointSelectorObject(cfg.Get(primaryEndpointSelectorKey))
	selector := (unmarshalEndpoint{Experimental: block["experimental"]}).selectorConfig()
	if selector == nil {
		return "", true, fmt.Errorf("primary_endpoint must contain experimental.include_if")
	}
	return (Endpoint{selector: selector}).OTTLSelector()
}

// OTTLSelector returns the configured selector, including an explicitly empty selector.
func (e Endpoint) OTTLSelector() (string, bool, error) {
	if e.selector == nil {
		return "", false, nil
	}
	block, ok := endpointSelectorObject(e.selector.value)
	if !ok {
		return "", true, fmt.Errorf("include_if must be an object with an ottl string")
	}
	expression, ok := block["ottl"].(string)
	if !ok || len(block) != 1 {
		return "", true, fmt.Errorf("include_if must contain only an ottl string")
	}
	return expression, true, nil
}

// YAML may preserve nested maps with interface keys. Do not convert values to strings.
func endpointSelectorObject(value any) (map[string]any, bool) {
	switch object := value.(type) {
	case map[string]any:
		return object, true
	case map[any]any:
		result := make(map[string]any, len(object))
		for key, value := range object {
			name, ok := key.(string)
			if !ok {
				return nil, false
			}
			result[name] = value
		}
		return result, true
	default:
		return nil, false
	}
}

func endpointRoutingIdentity(endpoint unmarshalEndpoint) ([sha256.Size]byte, bool) {
	endpoint.APIKey = ""
	// Use the validated selector, not the YAML decoder's nested map types.
	expression, configured, err := (Endpoint{selector: endpoint.selectorConfig()}).OTTLSelector()
	if err != nil {
		return [sha256.Size]byte{}, false
	}
	endpoint.Experimental = nil
	if configured {
		endpoint.Experimental = expression
	}
	encoded, err := json.Marshal(endpoint)
	if err != nil {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256(encoded), true
}

// EndpointCompressionOptions is the compression options for the endpoint
type EndpointCompressionOptions struct {
	CompressionKind  string
	CompressionLevel int
}

// NewEndpoint returns a new Endpoint with the minimal field initialized.
func NewEndpoint(apiKey string, apiKeyConfigPath string, host string, port int, pathPrefix string, useSSL bool) Endpoint {
	directive := ""
	if pkgconfigutils.IsDelaDirective(apiKey) {
		directive = strings.TrimSpace(apiKey)
	}
	apiKey, pending := delaAwareAPIKey(apiKey)
	return Endpoint{
		credential:             newEndpointCredential(apiKey, pending),
		delegatedAuthDirective: directive,
		configSettingPath:      apiKeyConfigPath,
		Host:                   host,
		Port:                   port,
		PathPrefix:             pathPrefix,
		useSSL:                 useSSL,
		isReliable:             true, // by default endpoints are reliable
	}
}

// delaAwareAPIKey replaces a DELA[...] placeholder with an empty key until write-back resolves it.
func delaAwareAPIKey(apiKey string) (string, bool) {
	if pkgconfigutils.IsDelaDirective(apiKey) {
		return "", true
	}
	return pkgconfigutils.SanitizeAPIKey(apiKey), false
}

// newTCPEndpoint returns a new TCP Endpoint based on LogsConfigKeys. The endpoint is by default reliable and will use
// socks proxy and SSL settings from the configuration.
// If registerCallback is true, the endpoint will register for config updates to receive API key rotations.
// Use registerCallback=false for transient/diagnostic endpoints that will be discarded after use.
func newTCPEndpoint(logsConfig *LogsConfigKeys, registerCallback bool) Endpoint {
	apiKey, configPath := logsConfig.getMainAPIKey()
	e := Endpoint{
		credential:              newEndpointCredential(apiKey, false),
		configSettingPath:       configPath,
		ProxyAddress:            logsConfig.socks5ProxyAddress(),
		ConnectionResetInterval: logsConfig.connectionResetInterval(),
		useSSL:                  !logsConfig.logsNoSSL(),
		isReliable:              true, // by default endpoints are reliable
	}
	if registerCallback {
		e.onConfigUpdate(logsConfig)
	}
	return e
}

// newHTTPEndpoint returns a new HTTP Endpoint based on LogsConfigKeys The endpoint is by default reliable and will use
// the settings related to HTTP from the configuration (compression, Backoff, recovery, ...).
// If registerCallback is true, the endpoint will register for config updates to receive API key rotations.
// Use registerCallback=false for transient/diagnostic endpoints that will be discarded after use.
func newHTTPEndpoint(logsConfig *LogsConfigKeys, registerCallback bool) Endpoint {

	apiKey, configPath := logsConfig.getMainAPIKey()
	e := Endpoint{
		credential:              newEndpointCredential(apiKey, false),
		configSettingPath:       configPath,
		UseCompression:          logsConfig.useCompression(),
		CompressionKind:         logsConfig.compressionKind(),
		CompressionLevel:        logsConfig.compressionLevel(),
		ConnectionResetInterval: logsConfig.connectionResetInterval(),
		BackoffBase:             logsConfig.senderBackoffBase(),
		BackoffMax:              logsConfig.senderBackoffMax(),
		BackoffFactor:           logsConfig.senderBackoffFactor(),
		RecoveryInterval:        logsConfig.senderRecoveryInterval(),
		RecoveryReset:           logsConfig.senderRecoveryReset(),
		useSSL:                  !logsConfig.logsNoSSL(),
		isReliable:              true, // by default endpoints are reliable
	}
	if registerCallback {
		e.onConfigUpdate(logsConfig)
	}
	return e
}

// The setting from 'logs_config.additional_endpoints' is directly unmarshalled from the configuration into a
// []unmarshalEndpoint and do not use the constructors. In this case, the Endpoint is initialized to returned the API
// key from the loaded data instead of 'api_key'/'logs_config.api_key'.
// If registerCallback is true, the endpoints will register for config updates to receive API key rotations.
// Use registerCallback=false for transient/diagnostic endpoints that will be discarded after use.
func loadTCPAdditionalEndpoints(main Endpoint, l *LogsConfigKeys, registerCallback bool) []Endpoint {
	additionals, configKeyUsed := l.getAdditionalEndpoints()

	newEndpoints := make([]Endpoint, 0, len(additionals))
	for idx, e := range additionals {
		if pkgconfigutils.IsDelaDirective(e.APIKey) {
			log.Warnf("Additional endpoint %q at %q uses delegated auth, which is not supported over TCP; this endpoint is disabled", e.Host, configKeyUsed)
			continue
		}
		newE := NewEndpoint(e.APIKey, configKeyUsed, e.Host, e.Port, EmptyPathPrefix, false)

		newE.isAdditionalEndpoint = true
		newE.additionalEndpointsIdx = idx
		newE.additionalEndpointsCount = len(additionals)
		newE.additionalEndpointIdentity, newE.additionalEndpointIdentityValid = endpointRoutingIdentity(e)

		newE.UseCompression = e.UseCompression
		newE.CompressionLevel = e.CompressionLevel
		newE.ProxyAddress = l.socks5ProxyAddress()
		newE.isReliable = e.IsReliable == nil || *e.IsReliable
		if e.ConnectionResetIntervalSeconds != nil {
			newE.ConnectionResetInterval = time.Duration(*e.ConnectionResetIntervalSeconds) * time.Second
		} else {
			newE.ConnectionResetInterval = main.ConnectionResetInterval
		}
		newE.BackoffFactor = e.BackoffFactor
		newE.BackoffBase = e.BackoffBase
		newE.BackoffMax = e.BackoffMax
		newE.RecoveryInterval = e.RecoveryInterval
		newE.RecoveryReset = e.RecoveryReset
		newE.Version = e.Version
		newE.TrackType = e.TrackType
		newE.Protocol = e.Protocol
		newE.Origin = e.Origin

		if e.UseSSL != nil {
			newE.useSSL = *e.UseSSL
		} else {
			newE.useSSL = main.useSSL
		}
		newEndpoints = append(newEndpoints, newE)
		if registerCallback {
			newE.onConfigUpdate(l)
		}
	}
	return newEndpoints
}

// loadHTTPAdditionalEndpoints loads additional HTTP endpoints from configuration.
// If registerCallback is true, the endpoints will register for config updates to receive API key rotations.
// Use registerCallback=false for transient/diagnostic endpoints that will be discarded after use.
func loadHTTPAdditionalEndpoints(main Endpoint, l *LogsConfigKeys, intakeTrackType IntakeTrackType, intakeProtocol IntakeProtocol, intakeOrigin IntakeOrigin, registerCallback bool) []Endpoint {
	additionals, configKeyUsed := l.getAdditionalEndpoints()

	newEndpoints := make([]Endpoint, 0, len(additionals))
	for idx, e := range additionals {
		newE := NewEndpoint(e.APIKey, configKeyUsed, e.Host, e.Port, e.PathPrefix, false)

		newE.isAdditionalEndpoint = true
		newE.additionalEndpointsIdx = idx
		newE.additionalEndpointsCount = len(additionals)
		newE.additionalEndpointIdentity, newE.additionalEndpointIdentityValid = endpointRoutingIdentity(e)
		newE.selector = e.selectorConfig()
		newE.UseCompression = main.UseCompression
		newE.CompressionKind = main.CompressionKind
		newE.CompressionLevel = main.CompressionLevel
		newE.ProxyAddress = e.ProxyAddress
		newE.isReliable = e.IsReliable == nil || *e.IsReliable
		if e.ConnectionResetIntervalSeconds != nil {
			newE.ConnectionResetInterval = time.Duration(*e.ConnectionResetIntervalSeconds) * time.Second
		} else {
			newE.ConnectionResetInterval = main.ConnectionResetInterval
		}
		newE.BackoffFactor = main.BackoffFactor
		newE.BackoffBase = main.BackoffBase
		newE.BackoffMax = main.BackoffMax
		newE.RecoveryInterval = main.RecoveryInterval
		newE.RecoveryReset = main.RecoveryReset
		newE.Version = e.Version
		newE.TrackType = e.TrackType
		newE.Protocol = e.Protocol
		newE.Origin = e.Origin

		if e.UseSSL != nil {
			newE.useSSL = *e.UseSSL
		} else {
			newE.useSSL = main.useSSL
		}

		if newE.Version == 0 {
			newE.Version = main.Version
		}
		if newE.Version == EPIntakeVersion2 {
			newE.TrackType = intakeTrackType
			newE.Protocol = intakeProtocol
			newE.Origin = intakeOrigin
		}

		newEndpoints = append(newEndpoints, newE)
		if registerCallback {
			newE.onConfigUpdate(l)
		}
	}
	return newEndpoints
}

// GetAPIKey returns the latest API Key for the Endpoint, including when the configuration gets updated at runtime
func (e *Endpoint) GetAPIKey() string {
	if e.credential == nil {
		return ""
	}
	credential := e.credential.Load()
	if credential == nil {
		return ""
	}
	return credential.apiKey
}

// GetAPIKeyIfReady atomically returns the credential and its delegated-auth readiness.
func (e *Endpoint) GetAPIKeyIfReady() (string, bool) {
	if e.credential == nil {
		return "", false
	}
	credential := e.credential.Load()
	if credential == nil {
		return "", false
	}
	return credential.apiKey, !credential.pending && !credential.invalid
}

// AwaitsDelegatedAuthKey reports whether this endpoint is waiting for a key delegated auth will write
// back. It is false once a runtime config change has disabled the endpoint until restart, and for
// directives in settings that nothing writes back: no key will ever arrive for those.
func (e *Endpoint) AwaitsDelegatedAuthKey() bool {
	if e.credential == nil || !model.IsDelaListEndpointsKey(e.configSettingPath) {
		return false
	}
	credential := e.credential.Load()
	return credential != nil && credential.pending && !credential.invalid
}

// IsWaitingForDelegatedAuth reports whether this endpoint must not send until config write-back.
func (e *Endpoint) IsWaitingForDelegatedAuth() bool {
	if e.credential == nil {
		return false
	}
	credential := e.credential.Load()
	return credential != nil && credential.pending
}

// UseSSL returns the useSSL config setting
func (e *Endpoint) UseSSL() bool {
	return e.useSSL
}

// GetStatus returns the endpoint status
func (e *Endpoint) GetStatus(prefix string, useHTTP bool) string {
	compression := "uncompressed"
	if e.UseCompression {
		compression = "compressed"
	}

	host := e.Host
	port := e.Port
	pathPrefix := e.PathPrefix
	redactedAPIKey := scrubber.HideKeyExceptLastChars(e.GetAPIKey())
	var protocol string
	if useHTTP {
		if e.UseSSL() {
			protocol = "HTTPS"
			if port == 0 {
				port = 443 // use default port
			}
		} else {
			protocol = "HTTP"
			// this case technically can't happens. In order to
			// disable SSL, user have to use a custom URL and
			// specify the port manually.
			if port == 0 {
				port = 80 // use default port
			}
		}
	} else {
		if e.UseSSL() {
			protocol = "SSL encrypted TCP"
		} else {
			protocol = "TCP"
		}
	}

	status := fmt.Sprintf("%sSending %s logs in %s to %s on port %d (API Key: %s)", prefix, compression, protocol, host, port, redactedAPIKey)
	if pathPrefix != EmptyPathPrefix {
		status = fmt.Sprintf("%s and path prefix \"%s\"", status, pathPrefix)
	}
	if e.routedFrom != "" {
		status = fmt.Sprintf("%s (intake routing; default host: %s)", status, e.routedFrom)
	}
	return status
}

// onConfigUpdate handles configuration change notification to update the internal API key of the Endpoint if needed
func (e *Endpoint) onConfigUpdate(l *LogsConfigKeys) {
	if e.isAdditionalEndpoint {
		e.onConfigUpdateAdditionalEndpoints(l)
	} else {
		e.onConfigUpdateFromReaderMainEndpoint(l.getConfig())
	}
}

// onConfigUpdateFromReaderMainEndpoint handles configuration change notification to update the internal API key of the
// endpoint if it is the main endpoint
func (e *Endpoint) onConfigUpdateFromReaderMainEndpoint(config model.Reader) {
	config.OnUpdate(func(key string, _ model.Source, oldVal interface{}, newVal interface{}, _ uint64, _ model.Source) {
		if key != e.configSettingPath {
			return
		}

		if newAPIKey, ok := newVal.(string); !ok {
			log.Errorf("new API key for '%s' is invalid (not a string) ignoring new value", e.configSettingPath)
		} else {
			if oldKey, ok := oldVal.(string); ok && oldKey != e.GetAPIKey() {
				// This should never happens as it means that an update from the config was
				// missed
				log.Warnf("old API key for '%s' doesn't match the one in this endpoints", e.configSettingPath)
			}
			log.Infof("rotating API key for '%s': %s -> %s",
				e.configSettingPath,
				scrubber.HideKeyExceptLastChars(e.GetAPIKey()),
				scrubber.HideKeyExceptLastChars(newAPIKey),
			)
			e.credential.Store(&endpointCredential{apiKey: newAPIKey})
		}
	})
}

// onConfigUpdateAdditionalEndpoints handles configuration change notification to update the internal API key of the
// endpoint, when the endpoint is an additional endpoint
func (e *Endpoint) onConfigUpdateAdditionalEndpoints(l *LogsConfigKeys) {
	var reconcileMu sync.Mutex
	reconcile := func() {
		reconcileMu.Lock()
		defer reconcileMu.Unlock()

		newAdditionalEndpoints, _ := l.getAdditionalEndpoints()
		if len(newAdditionalEndpoints) != e.additionalEndpointsCount || e.additionalEndpointsIdx >= len(newAdditionalEndpoints) {
			e.credential.Store(&endpointCredential{pending: true, invalid: true})
			log.Errorf("the number of additional endpoints changed at runtime in '%s'; sending is disabled until the Agent restarts", e.configSettingPath)
			return
		}

		updated := newAdditionalEndpoints[e.additionalEndpointsIdx]
		credential := e.credential.Load()
		if credential != nil && credential.invalid {
			return
		}
		identity, identityValid := endpointRoutingIdentity(updated)
		if !identityValid || !e.additionalEndpointIdentityValid || identity != e.additionalEndpointIdentity {
			e.credential.Store(&endpointCredential{pending: true, invalid: true})
			log.Errorf("additional endpoint route changed at runtime for '%s' number %d; sending is disabled until the Agent restarts", e.configSettingPath, e.additionalEndpointsIdx)
			return
		}
		for index, candidate := range newAdditionalEndpoints {
			if index == e.additionalEndpointsIdx {
				continue
			}
			candidateIdentity, valid := endpointRoutingIdentity(candidate)
			if !valid || candidateIdentity != e.additionalEndpointIdentity {
				continue
			}
			candidateKey := strings.TrimSpace(candidate.APIKey)
			matchesDirective := e.delegatedAuthDirective != "" && candidateKey == e.delegatedAuthDirective
			matchesCurrentKey := credential != nil && credential.apiKey != "" && candidateKey == credential.apiKey
			if matchesDirective || matchesCurrentKey {
				e.credential.Store(&endpointCredential{pending: true, invalid: true})
				log.Errorf("additional endpoint moved at runtime in '%s'; sending is disabled until the Agent restarts", e.configSettingPath)
				return
			}
		}
		if !strings.EqualFold(updated.Host, e.Host) {
			e.credential.Store(&endpointCredential{pending: true, invalid: true})
			log.Errorf("additional endpoint identity changed at runtime for '%s' number %d; sending is disabled until the Agent restarts", e.configSettingPath, e.additionalEndpointsIdx)
			return
		}

		rawAPIKey := strings.TrimSpace(updated.APIKey)
		newAPIKey, pending := delaAwareAPIKey(rawAPIKey)
		if pending {
			if e.delegatedAuthDirective != "" && rawAPIKey != e.delegatedAuthDirective {
				e.credential.Store(&endpointCredential{pending: true, invalid: true})
				log.Errorf("delegated auth identity changed at runtime for endpoint '%s' number %d; sending is disabled until the Agent restarts", e.configSettingPath, e.additionalEndpointsIdx)
				return
			}
			if e.delegatedAuthDirective != "" {
				e.storeCredentialUnlessInvalid(&endpointCredential{pending: true})
				return
			}
			e.credential.Store(&endpointCredential{pending: true, invalid: true})
			log.Warnf("delegated auth was enabled at runtime for endpoint '%s' number %d; sending is disabled until the Agent restarts", e.configSettingPath, e.additionalEndpointsIdx)
			return
		}
		oldAPIKey := e.GetAPIKey()
		if !e.storeCredentialUnlessInvalid(&endpointCredential{apiKey: newAPIKey}) {
			return
		}
		log.Infof("rotating API key for '%s' endpoints number %d: %s -> %s",
			e.configSettingPath,
			e.additionalEndpointsIdx,
			scrubber.HideKeyExceptLastChars(oldAPIKey),
			scrubber.HideKeyExceptLastChars(newAPIKey),
		)
	}

	l.getConfig().OnUpdate(func(key string, _ model.Source, _ interface{}, _ interface{}, _ uint64, _ model.Source) {
		if key == e.configSettingPath {
			reconcile()
		}
	})

	// Reconcile pending credentials after subscribing so a write between the initial snapshot
	// and callback registration cannot leave this endpoint permanently pending.
	if e.IsWaitingForDelegatedAuth() {
		reconcile()
	}
}

// IsReliable returns true if the endpoint is reliable. Endpoints are reliable by default.
func (e *Endpoint) IsReliable() bool {
	return e.isReliable
}

// Endpoints holds the main endpoint and additional ones to dualship logs.
type Endpoints struct {
	Main                   Endpoint
	Endpoints              []Endpoint
	UseProto               bool
	UseHTTP                bool
	BatchWait              time.Duration
	BatchMaxConcurrentSend int
	BatchMaxSize           int
	BatchMaxContentSize    int
	InputChanSize          int
}

// GetStatus returns the endpoints status, one line per endpoint
func (e *Endpoints) GetStatus() []string {
	result := make([]string, 0)
	for _, endpoint := range e.GetReliableEndpoints() {
		result = append(result, endpoint.GetStatus("Reliable: ", e.UseHTTP))
	}
	for _, endpoint := range e.GetUnReliableEndpoints() {
		result = append(result, endpoint.GetStatus("Unreliable: ", e.UseHTTP))
	}
	return result
}

// NewEndpoints returns a new endpoints composite with default batching settings
func NewEndpoints(main Endpoint, additionalEndpoints []Endpoint, useProto bool, useHTTP bool) *Endpoints {
	return NewEndpointsWithBatchSettings(
		main,
		additionalEndpoints,
		useProto,
		useHTTP,
		time.Duration(constants.DefaultBatchWait),
		constants.DefaultBatchMaxConcurrentSend,
		constants.DefaultBatchMaxSize,
		constants.DefaultBatchMaxContentSize,
		constants.DefaultInputChanSize,
	)
}

// NewEndpointsWithBatchSettings returns a new endpoints composite with non-default batching settings specified
func NewEndpointsWithBatchSettings(main Endpoint, additionalEndpoints []Endpoint, useProto bool, useHTTP bool, batchWait time.Duration, batchMaxConcurrentSend int, batchMaxSize int, batchMaxContentSize int, inputChanSize int) *Endpoints {
	return &Endpoints{
		Main:                   main,
		Endpoints:              append([]Endpoint{main}, additionalEndpoints...),
		UseProto:               useProto,
		UseHTTP:                useHTTP,
		BatchWait:              batchWait,
		BatchMaxConcurrentSend: batchMaxConcurrentSend,
		BatchMaxSize:           batchMaxSize,
		BatchMaxContentSize:    batchMaxContentSize,
		InputChanSize:          inputChanSize,
	}
}

// GetReliableEndpoints returns additional endpoints that can be failed over to and block the pipeline in the
// event of an outage and will retry errors. These endpoints are treated the same as the main endpoint.
func (e *Endpoints) GetReliableEndpoints() []Endpoint {
	endpoints := []Endpoint{}
	for _, endpoint := range e.Endpoints {
		if endpoint.IsReliable() {
			endpoints = append(endpoints, endpoint)
		}
	}
	return endpoints
}

// GetUnReliableEndpoints returns additional endpoints that do not guarantee logs are received in the event of an error.
func (e *Endpoints) GetUnReliableEndpoints() []Endpoint {
	endpoints := []Endpoint{}
	for _, endpoint := range e.Endpoints {
		if !endpoint.IsReliable() {
			endpoints = append(endpoints, endpoint)
		}
	}
	return endpoints
}
