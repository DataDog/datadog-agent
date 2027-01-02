// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package foldspace

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	// maxOpenBuffers is how many routes can accumulate a batch at once. The
	// library counts every open buffer against max_inflight_payloads, so the
	// Agent sets the pool itself and sizes that bound around it.
	maxOpenBuffers       = 2
	defaultPipelineDepth = 8
	// defaultStateRequest is the protocol's state limit, which the library's
	// default pattern, dictionary and retraction budgets are sized for. The
	// ABI takes no state budget, so the library is never told the grant;
	// asking for less without lowering dictionary_budget_bytes and
	// pattern_budget_bytes would only let an intake that honors the request
	// end streams the library considers within bounds.
	defaultStateRequest = 10 * 1024 * 1024
	// maxIntakeStateRequest is the most stream state the intake grants
	// (stateful.default.max-state-bytes). A request above it is still sent
	// as configured.
	maxIntakeStateRequest  = 20 * 1024 * 1024
	defaultShutdownTimeout = 15 * time.Second
	// grpc-go and Netty servers both reject pings more frequent than every five
	// minutes by default, answering with GOAWAY too_many_pings.
	defaultKeepaliveTime    = 5 * time.Minute
	defaultKeepaliveTimeout = 20 * time.Second
	// The intake acks only after a durable write, and failing a stream that is
	// merely slow costs a resend of its whole window plus a backoff step, so
	// this sits well above http_timeout's default.
	defaultAckTimeout = 30 * time.Second
	// Mirrors the library's own stream lifetime, since a zero value there means
	// rotate on every open rather than use the default.
	defaultStreamLifetime = 15 * time.Minute

	// maxProtocolBatchBytes is the stateful protocol's batch cap. The library
	// refuses a max_payload_bytes above it, so a batch_max_content_size past it
	// is held to it.
	maxProtocolBatchBytes = 5 * 1024 * 1024

	// libraryDictionaryBudget, libraryPatternBudget and
	// libraryRetractionBudget are the vendored library's defaults for the
	// state it keeps, which StateBudgets reports and the state check adds up.
	// TestNativeConfigKeepsLibraryBudgets holds the first two to
	// foldspace_default_config. The binding pins the retraction budget and
	// exposes it nowhere, so a re-vendor has to check that one by hand.
	libraryDictionaryBudget = 1280 * 1024
	libraryPatternBudget    = 4352 * 1024
	libraryRetractionBudget = 2 * 1024 * 1024
	// maxTableBudget caps dictionary_budget_bytes and pattern_budget_bytes. It
	// is past any state the intake grants, so a larger value can only be a
	// mistake.
	maxTableBudget = 64 * 1024 * 1024

	// jsplitStreamStateRequest, jsplitStreamDictionaryBudget and
	// jsplitStreamPatternBudget are the settings foldspace-internal#232
	// measured JSplitStream at: 3 MiB of stream state, with 256 KiB and 768 KiB
	// table budgets. They replace the defaults of state_request_bytes,
	// dictionary_budget_bytes and pattern_budget_bytes when compression_kind
	// is jsplit-stream and the key is unset. The same measurements used
	// 15-minute streams, stream_lifetime's default for every kind, and two
	// pipelines, which is logs_config.pipelines and is left to it.
	jsplitStreamStateRequest     = 3 * 1024 * 1024
	jsplitStreamDictionaryBudget = 256 * 1024
	jsplitStreamPatternBudget    = 768 * 1024
)

// The configuration keys that size the state a stream keeps at the intake.
const (
	dictionaryBudgetKey = "logs_config.foldspace.dictionary_budget_bytes"
	patternBudgetKey    = "logs_config.foldspace.pattern_budget_bytes"
	stateRequestKey     = "logs_config.foldspace.state_request_bytes"
	compressionKindKey  = "logs_config.foldspace.compression_kind"
)

// stateDefaults is what the state keys take when they are unset. A budget of
// zero is the library's own.
type stateDefaults struct {
	StateRequestBytes int
	DictionaryBudget  int
	PatternBudget     int
}

// stateDefaultsFor returns the state defaults for compression. Only
// JSplitStream departs from the library's.
func stateDefaultsFor(compression Compression) stateDefaults {
	if compression == JSplitStream {
		return stateDefaults{
			StateRequestBytes: jsplitStreamStateRequest,
			DictionaryBudget:  jsplitStreamDictionaryBudget,
			PatternBudget:     jsplitStreamPatternBudget,
		}
	}
	return stateDefaults{StateRequestBytes: defaultStateRequest}
}

// SenderSpec is one foldspace sender derived from a logs endpoint.
type SenderSpec struct {
	ID       SenderID
	Address  string
	Class    SenderClass
	APIKey   func() string
	UseTLS   bool
	IsMRF    bool
	Endpoint config.Endpoint
	// CredentialState reports whether APIKey holds a key to dial with and,
	// when it does not, whether delegated auth is still to write one. Nil
	// means the key is always ready.
	CredentialState func() (ready, awaiting bool)
}

// DestinationConfig is the driver-facing view of logs_config.foldspace plus
// the HTTP endpoint list.
type DestinationConfig struct {
	Senders           []SenderSpec
	Core              Config
	PipelineDepth     int
	ConnectTimeout    time.Duration
	SendTimeout       time.Duration
	ShutdownTimeout   time.Duration
	StateRequestBytes int
	DualShip          bool
	// KeepaliveTime is how long a connection may go without reading anything
	// before it pings the intake, and KeepaliveTimeout how long it then waits for
	// the ping ack before closing the connection. They detect a dead peer or path;
	// an intake whose transport still answers pings is not detected by them.
	KeepaliveTime    time.Duration
	KeepaliveTimeout time.Duration
	// AckTimeout is how long a stream may hold unacked batches with no ack
	// arriving before it is failed, catching an intake that still answers
	// pings but has stopped acknowledging.
	AckTimeout time.Duration
	// BatchWait bounds how long a partial batch is held. The core seals on record
	// count and content size; without a time bound a partial batch waits for
	// enough further records to seal it, however long that takes.
	BatchWait time.Duration
	// StreamMethod is the full gRPC method path every stream opens, in the form
	// /<package>.<Service>/<Method>.
	StreamMethod string
	// ExtraHeaders is gRPC metadata added when every sender opens a stream, from
	// logs_config.foldspace.extra_headers. Keys are lowercase and validated.
	ExtraHeaders map[string]string
	// Budgets is the stream state each core is configured to keep, with the
	// library's defaults filled in where Core leaves a budget at zero.
	Budgets StateBudgets
}

// StateBudgets is the stream state one core keeps and asks the intake for, in
// bytes, as the logs-foldspace expvar reports it.
type StateBudgets struct {
	// DictionaryBytes and PatternBytes are the eviction budgets of the core's
	// dictionary and pattern tables. They are in the bytes the library charges,
	// which count every container holding a rule, so they overstate what the
	// same rules cost at the intake.
	DictionaryBytes int
	PatternBytes    int
	// RetractionBytes is the state the intake may hold before a stream sends
	// the deletes it owes for rules the core has evicted. The binding pins it.
	RetractionBytes int
	// MaxPayloadBytes is the largest payload, which bounds the new rules one
	// payload can add to the intake's state.
	MaxPayloadBytes int
	// StateRequestBytes is what each stream asks the intake for.
	StateRequestBytes int
	// PeakStateBytes bounds what the intake can hold for one stream: the
	// larger of RetractionBytes and the live rules, which DictionaryBytes plus
	// PatternBytes bound, plus one payload's new rules.
	PeakStateBytes int
}

// newStateBudgets fills in the library's defaults for the budgets Config left
// at zero, and the peak state they allow.
func newStateBudgets(core Config, stateRequest int) StateBudgets {
	b := StateBudgets{
		DictionaryBytes:   core.DictionaryBudgetBytes,
		PatternBytes:      core.PatternBudgetBytes,
		RetractionBytes:   libraryRetractionBudget,
		MaxPayloadBytes:   core.MaxPayloadBytes,
		StateRequestBytes: stateRequest,
	}
	if b.DictionaryBytes <= 0 {
		b.DictionaryBytes = libraryDictionaryBudget
	}
	if b.PatternBytes <= 0 {
		b.PatternBytes = libraryPatternBudget
	}
	b.PeakStateBytes = max(b.RetractionBytes, b.DictionaryBytes+b.PatternBytes) + b.MaxPayloadBytes
	return b
}

// ErrWindowing is returned when max_inflight_payloads cannot hold every
// sender's full window beside the open buffers: S × pipeline_depth + open
// buffers.
type ErrWindowing struct {
	Senders       int
	PipelineDepth int
	OpenBuffers   int
	MaxInflight   int
}

func (e ErrWindowing) Error() string {
	return fmt.Sprintf("logs_config.foldspace.max_inflight_payloads (%d) must be >= sender count (%d) × pipeline_depth (%d) + open buffers (%d)",
		e.MaxInflight, e.Senders, e.PipelineDepth, e.OpenBuffers)
}

// BuildDestinationConfig maps Endpoints onto foldspace senders.
//
// Input is Endpoints.Endpoints in order: main first, then additional_endpoints
// (and OPW dual-ship extras, which that builder already prepends). MRF entries
// become ordinary senders with IsMRF set; the driver's route bitset, not this
// builder, decides whether a given record reaches them. foldspace.dd_url
// overrides only the main host.
func BuildDestinationConfig(cfg pkgconfigmodel.Reader, endpoints *config.Endpoints) (*DestinationConfig, error) {
	if endpoints == nil || len(endpoints.Endpoints) == 0 {
		return nil, errors.New("foldspace requires at least one HTTP endpoint")
	}

	pipelineDepth := cfg.GetInt("logs_config.foldspace.pipeline_depth")
	if pipelineDepth <= 0 {
		pipelineDepth = defaultPipelineDepth
	}
	maxInflight := cfg.GetInt("logs_config.foldspace.max_inflight_payloads")
	compression, zstdLevel, err := parseCompression(cfg, endpoints.Main)
	if err != nil {
		return nil, err
	}
	defaults := stateDefaultsFor(compression)
	stateBytes := cfg.GetInt(stateRequestKey)
	if stateBytes <= 0 || !cfg.IsConfigured(stateRequestKey) {
		stateBytes = defaults.StateRequestBytes
	}
	if stateBytes > maxIntakeStateRequest {
		log.Warnf("%s is %d bytes, above the %d the intake grants a stream", stateRequestKey, stateBytes, maxIntakeStateRequest)
	}
	shutdown := cfg.GetDuration("logs_config.foldspace.shutdown_timeout")
	if shutdown <= 0 {
		shutdown = defaultShutdownTimeout
	}
	// http_timeout bounds a whole HTTP request, so it bounds both halves of one
	// here: dialing the stream and writing a batch to it.
	httpTimeout := time.Duration(cfg.GetInt("logs_config.http_timeout")) * time.Second
	if httpTimeout <= 0 {
		httpTimeout = 10 * time.Second
	}
	keepaliveTime := cfg.GetDuration("logs_config.foldspace.keepalive_time")
	if keepaliveTime <= 0 {
		keepaliveTime = defaultKeepaliveTime
	}
	keepaliveTimeout := cfg.GetDuration("logs_config.foldspace.keepalive_timeout")
	if keepaliveTimeout <= 0 {
		keepaliveTimeout = defaultKeepaliveTimeout
	}
	ackTimeout := cfg.GetDuration("logs_config.foldspace.ack_timeout")
	if ackTimeout <= 0 {
		ackTimeout = defaultAckTimeout
	}

	streamMethod, err := parseStreamMethod(cfg.GetString("logs_config.foldspace.grpc_method"))
	if err != nil {
		return nil, fmt.Errorf("logs_config.foldspace.grpc_method: %w", err)
	}

	mainOverride := strings.TrimSpace(cfg.GetString("logs_config.foldspace.dd_url"))

	var senders []SenderSpec
	for i, ep := range endpoints.Endpoints {
		host := ep.Host
		port := ep.Port
		// Port 0, configured or chosen by intake routing, is the scheme's default.
		if port == 0 {
			port = 443
			if !ep.UseSSL() {
				port = 80
			}
		}
		if i == 0 && mainOverride != "" {
			h, p, err := parseHostPort(mainOverride, port)
			if err != nil {
				return nil, fmt.Errorf("logs_config.foldspace.dd_url: %w", err)
			}
			host, port = h, p
		}
		class := Reliable
		if !ep.IsReliable() {
			class = Unreliable
		}
		endpoint := ep
		senders = append(senders, SenderSpec{
			ID:       SenderID(len(senders)),
			Address:  net.JoinHostPort(host, strconv.Itoa(port)),
			Class:    class,
			APIKey:   func() string { return endpoint.GetAPIKey() },
			UseTLS:   endpoint.UseSSL(),
			IsMRF:    ep.IsMRF,
			Endpoint: endpoint,
			CredentialState: func() (bool, bool) {
				_, ready := endpoint.GetAPIKeyIfReady()
				return ready, endpoint.AwaitsDelegatedAuthKey()
			},
		})
	}
	if len(senders) == 0 {
		return nil, errors.New("foldspace requires at least one endpoint")
	}
	// Unset, the bound is exactly what every sender's full window and the open
	// buffers need. Set, it has to hold at least that much.
	windows := len(senders)*pipelineDepth + maxOpenBuffers
	if maxInflight <= 0 {
		maxInflight = windows
	}
	if windows > maxInflight {
		return nil, ErrWindowing{Senders: len(senders), PipelineDepth: pipelineDepth, OpenBuffers: maxOpenBuffers, MaxInflight: maxInflight}
	}

	coreEndpoints := make([]Endpoint, len(senders))
	for i, s := range senders {
		coreEndpoints[i] = Endpoint{Address: s.Address, Class: s.Class}
	}

	batchCapacity := endpoints.BatchMaxSize
	if batchCapacity <= 0 {
		batchCapacity = 100
	}
	maxPayload := endpoints.BatchMaxContentSize
	if maxPayload <= 0 {
		maxPayload = 1024 * 1024
	}
	maxPayload = min(maxPayload, maxProtocolBatchBytes)
	batchWait := endpoints.BatchWait
	if batchWait <= 0 {
		batchWait = 5 * time.Second
	}

	// Stream rotation is not connection recycling. A rotation ends an interning
	// epoch, so its cost is re-sending every live string and its bound is what the
	// intake enforces; connection_reset_interval answers none of that, and its
	// zero value means "never" where a zero lifetime here means "rotate on every
	// open". Keep the library's default unless an explicit positive duration is
	// configured, for example to scale epochs in an accelerated replay.
	streamLifetime := defaultStreamLifetime
	const lifetimeKey = "logs_config.foldspace.stream_lifetime"
	if cfg.IsConfigured(lifetimeKey) {
		streamLifetime, err = time.ParseDuration(strings.TrimSpace(cfg.GetString(lifetimeKey)))
		if err != nil || streamLifetime <= 0 {
			return nil, errors.New(lifetimeKey + " must be a positive duration with units (e.g. 15m or 90s)")
		}
	}
	log.Infof("foldspace stream lifetime: %s (%d ns)", streamLifetime, streamLifetime.Nanoseconds())

	extraHeaders, err := parseExtraHeaders(cfg.GetStringMapString("logs_config.foldspace.extra_headers"))
	if err != nil {
		return nil, fmt.Errorf("logs_config.foldspace.extra_headers: %w", err)
	}

	core := Config{
		Endpoints:              coreEndpoints,
		MaxInflightPayloads:    maxInflight,
		MaxOpenBuffers:         maxOpenBuffers,
		BatchCapacity:          batchCapacity,
		MaxPayloadBytes:        maxPayload,
		Compression:            compression,
		ZstdLevel:              zstdLevel,
		ReconnectBackoffBase:   time.Duration(cfg.GetFloat64("logs_config.sender_backoff_base") * float64(time.Second)),
		ReconnectBackoffFactor: uint32(cfg.GetInt("logs_config.sender_backoff_factor")),
		ReconnectBackoffCap:    time.Duration(cfg.GetFloat64("logs_config.sender_backoff_max") * float64(time.Second)),
		DrainTimeout:           5 * time.Second,
		StreamLifetime:         streamLifetime,
		DictionaryBudgetBytes:  tableBudget(cfg, dictionaryBudgetKey, defaults.DictionaryBudget),
		PatternBudgetBytes:     tableBudget(cfg, patternBudgetKey, defaults.PatternBudget),
	}
	budgets := newStateBudgets(core, stateBytes)
	checkStateBudgets(cfg, budgets)

	return &DestinationConfig{
		Senders:           senders,
		Core:              core,
		PipelineDepth:     pipelineDepth,
		ConnectTimeout:    httpTimeout,
		SendTimeout:       httpTimeout,
		ShutdownTimeout:   shutdown,
		StateRequestBytes: stateBytes,
		DualShip:          cfg.GetBool("logs_config.foldspace.dual_ship"),
		KeepaliveTime:     keepaliveTime,
		KeepaliveTimeout:  keepaliveTimeout,
		AckTimeout:        ackTimeout,
		BatchWait:         batchWait,
		StreamMethod:      streamMethod,
		ExtraHeaders:      extraHeaders,
		Budgets:           budgets,
	}, nil
}

// parseCompression picks the encoding foldspace applies to each batch, and
// its zstd level. An empty compression_kind follows the main endpoint's
// compression; jsplit and jsplit-stream name the library's JSON split
// encodings, to which no level applies.
func parseCompression(cfg pkgconfigmodel.Reader, main config.Endpoint) (Compression, int, error) {
	switch kind := strings.TrimSpace(cfg.GetString(compressionKindKey)); {
	case kind == "":
	case strings.EqualFold(kind, "jsplit"):
		return JSplit, 0, nil
	case strings.EqualFold(kind, "jsplit-stream"):
		return JSplitStream, 0, nil
	default:
		return Identity, 0, errors.New(compressionKindKey + ` must be empty, "jsplit" or "jsplit-stream"`)
	}
	if main.UseCompression && strings.EqualFold(main.CompressionKind, "zstd") {
		return Zstd, main.CompressionLevel, nil
	}
	// gzip is not a library encoding; extras inherit identity and the agent
	// still compresses nothing extra on this path.
	return Identity, 0, nil
}

// tableBudget reads one table's eviction budget. Unset, it is fallback, the
// compression kind's default; zero keeps the library's default. A negative
// budget falls back and one past maxTableBudget is held to it, each with a
// warning, rather than turning foldspace off over a budget.
func tableBudget(cfg pkgconfigmodel.Reader, key string, fallback int) int {
	if !cfg.IsConfigured(key) {
		return fallback
	}
	budget := cfg.GetInt(key)
	switch {
	case budget < 0 && fallback > 0:
		log.Warnf("%s is %d; a budget cannot be negative, so the %d byte default for %s applies", key, budget, fallback, compressionKindKey)
		return fallback
	case budget < 0:
		log.Warnf("%s is %d; a budget cannot be negative, so the foldspace library's default applies", key, budget)
		return 0
	case budget > maxTableBudget:
		log.Warnf("%s is %d bytes, above the %d byte maximum, so it is held to the maximum", key, budget, maxTableBudget)
		return maxTableBudget
	}
	return budget
}

// checkStateBudgets logs the state a stream can reach at the intake, and warns
// when that can exceed what the stream asks for, because the intake ends a
// stream whose state outgrows its grant with STATE_TOO_LARGE.
//
// The peak is an upper bound: the table budgets are in the library's measure,
// which counts every container holding a rule, while the intake counts only a
// rule's own bytes. The library's defaults are sized for the protocol's 10 MiB
// in the intake's measure, and with a 5 MB payload, the logs default, their
// bound passes the default request by about 275 KiB. The warning is therefore
// reserved for a configuration that sets one of the three keys, so it is never
// logged for the defaults.
func checkStateBudgets(cfg pkgconfigmodel.Reader, b StateBudgets) {
	log.Infof("foldspace state budgets: dictionary %d, pattern %d, retraction %d bytes; with one %d byte payload a stream's intake state can reach %d bytes, and it requests %d",
		b.DictionaryBytes, b.PatternBytes, b.RetractionBytes, b.MaxPayloadBytes, b.PeakStateBytes, b.StateRequestBytes)
	if b.PeakStateBytes <= b.StateRequestBytes {
		return
	}
	if !cfg.IsConfigured(dictionaryBudgetKey) && !cfg.IsConfigured(patternBudgetKey) && !cfg.IsConfigured(stateRequestKey) {
		return
	}
	log.Warnf("foldspace: a stream's intake state can reach %d bytes, above the %d it requests (%s), so the intake can end streams with STATE_TOO_LARGE. "+
		"The peak is the dictionary (%d) and pattern (%d) budgets, or the %d byte retraction budget when larger, plus one %d byte payload. "+
		"Raise %s (the intake grants up to %d) or lower the budgets",
		b.PeakStateBytes, b.StateRequestBytes, stateRequestKey,
		b.DictionaryBytes, b.PatternBytes, b.RetractionBytes, b.MaxPayloadBytes,
		stateRequestKey, maxIntakeStateRequest)
}

// reservedStreamHeaders are set by the transport itself or by grpc-go and
// HTTP/2, so extra_headers may not override or duplicate them.
// x-dd-logs-routing is reserved for the primary endpoint's routing header.
var reservedStreamHeaders = map[string]struct{}{
	"dd-api-key":             {},
	"dd-content-encoding":    {},
	"dd-state-request-bytes": {},
	"x-dd-logs-routing":      {},
	"content-type":           {},
	"user-agent":             {},
	"te":                     {},
	"host":                   {},
	"connection":             {},
	"keep-alive":             {},
	"proxy-connection":       {},
	"transfer-encoding":      {},
	"upgrade":                {},
}

// parseExtraHeaders lowercases and validates extra stream metadata against the
// gRPC wire spec: keys are 0-9 a-z _ - . (no grpc- prefix, no binary -bin
// suffix) and values are printable ASCII. Empty input yields nil.
func parseExtraHeaders(raw map[string]string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	headers := make(map[string]string, len(raw))
	for k, v := range raw {
		key := strings.ToLower(strings.TrimSpace(k))
		if key == "" {
			return nil, errors.New("header name must not be empty")
		}
		for _, c := range key {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' && c != '.' {
				return nil, fmt.Errorf("header name %q may contain only 0-9, a-z, '_', '-' and '.' characters", k)
			}
		}
		if strings.HasPrefix(key, "grpc-") || strings.HasSuffix(key, "-bin") {
			return nil, fmt.Errorf("header name %q may not use the grpc- prefix or -bin suffix", k)
		}
		if _, ok := reservedStreamHeaders[key]; ok {
			return nil, fmt.Errorf("header name %q is set by the agent or gRPC and cannot be overridden", k)
		}
		if _, dup := headers[key]; dup {
			return nil, fmt.Errorf("header name %q is configured more than once", key)
		}
		for i := 0; i < len(v); i++ {
			if v[i] < 0x20 || v[i] > 0x7e {
				return nil, fmt.Errorf("value of header %q must be printable ASCII", key)
			}
		}
		headers[key] = v
	}
	return headers, nil
}

// parseStreamMethod validates a full gRPC method path. Empty selects the
// agent's own StatefulIntake/StatefulStream.
func parseStreamMethod(raw string) (string, error) {
	method := strings.TrimSpace(raw)
	if method == "" {
		return statefulStreamFullMethod, nil
	}
	service, name, ok := strings.Cut(strings.TrimPrefix(method, "/"), "/")
	if !strings.HasPrefix(method, "/") || !ok || service == "" || name == "" || strings.Contains(name, "/") {
		return "", fmt.Errorf("%q is not a gRPC method path of the form /<package>.<Service>/<Method>", method)
	}
	return method, nil
}

func parseHostPort(raw string, defaultPort int) (string, int, error) {
	raw = strings.TrimPrefix(strings.TrimPrefix(raw, "https://"), "http://")
	if !strings.Contains(raw, ":") {
		return raw, defaultPort, nil
	}
	host, portStr, err := net.SplitHostPort(raw)
	if err != nil {
		return "", 0, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", 0, err
	}
	return host, port, nil
}
