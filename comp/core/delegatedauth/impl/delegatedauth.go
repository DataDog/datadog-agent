// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

// Package delegatedauthimpl implements the delegatedauth component interface
package delegatedauthimpl

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/cenkalti/backoff/v7"
	"github.com/spf13/cast"

	"github.com/DataDog/datadog-agent/comp/core/delegatedauth/api"
	"github.com/DataDog/datadog-agent/comp/core/delegatedauth/api/cloudauth/aws"
	cloudauthconfig "github.com/DataDog/datadog-agent/comp/core/delegatedauth/api/cloudauth/config"
	"github.com/DataDog/datadog-agent/comp/core/delegatedauth/api/cloudauth/oidc"
	"github.com/DataDog/datadog-agent/comp/core/delegatedauth/common"
	delegatedauth "github.com/DataDog/datadog-agent/comp/core/delegatedauth/def"
	"github.com/DataDog/datadog-agent/comp/core/status"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/aws/creds"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/scrubber"
)

//go:embed status_templates
var templatesFS embed.FS

const (
	// maxBackoffInterval is the maximum time to wait between retries (1 hour)
	maxBackoffInterval = time.Hour
	// backoffRandomizationFactor is the percentage of jitter to add to refresh intervals
	// This prevents all agents from hitting the intake-key API at the same time
	backoffRandomizationFactor = 0.10
	// Startup recovery retries quickly until the first key is available, then hands off to the
	// configured refresh cadence.
	startupRetryInitialInterval = 5 * time.Second
	startupRetryMaxInterval     = 5 * time.Minute
	startupRetryAttemptTimeout  = time.Minute
	// minSharedRefreshInterval floors the shortened interval an instance takes after reusing a
	// nearly-expired shared key, so anchoring can never spin the refresh loop.
	minSharedRefreshInterval = time.Minute
	// maxSharedExchangeAttempts bounds the passes an instance makes at a shared exchange,
	// counting the first: it re-enters only when the leader it waited on abandoned its attempt.
	maxSharedExchangeAttempts = 3
)

var (
	errWritebackBlocked       = errors.New("delegated auth config writeback did not take effect")
	errWritebackTargetChanged = errors.New("delegated auth config writeback target changed")
)

// endpointRegistration captures the immutable routing and writeback identity.
type endpointRegistration struct {
	orgUUID string
	// originalDirective is immutable and matches entries reverted by a racing write.
	originalDirective string
	// targetSite is the exchange site. Empty means use the primary site.
	targetSite string
	// additionalEndpointDomain routes map-shape writeback under additionalEndpointsConfigKey.
	additionalEndpointDomain     string
	additionalEndpointsConfigKey string
	// additionalEndpointKeyIndex is the original position in the domain's key list.
	additionalEndpointKeyIndex int
	// additionalEndpointsListConfigKey routes list-shape writeback, instead of the domain.
	additionalEndpointsListConfigKey string
	listEntryIndex                   int
	// additionalEndpointIdentity binds list writeback to the original route.
	additionalEndpointIdentity string
}

func endpointRegistrationFor(params delegatedauth.InstanceParams) endpointRegistration {
	return endpointRegistration{
		orgUUID:                          params.OrgUUID,
		originalDirective:                params.AdditionalEndpointDirective,
		targetSite:                       resolveTargetSite(params),
		additionalEndpointDomain:         params.AdditionalEndpointDomain,
		additionalEndpointsConfigKey:     params.AdditionalEndpointsConfigKey,
		additionalEndpointKeyIndex:       params.AdditionalEndpointKeyIndex,
		additionalEndpointsListConfigKey: params.AdditionalEndpointsListConfigKey,
		listEntryIndex:                   params.ListEntryIndex,
		additionalEndpointIdentity:       params.AdditionalEndpointIdentity,
	}
}

// credentialKey identifies an intake-key exchange. Two instances with the same key send an
// equivalent proof to the same endpoint and get back an interchangeable credential, so one
// exchange serves both. Config enrols one instance per DELA[...] directive, and an agent
// dual-shipping several pipelines to one org registers many directives that all reduce to a
// single key.
type credentialKey struct {
	orgUUID string
	// exchangeURL is the resolved intake-key URL, not the configured target. Pipeline hosts
	// differ per product (agent.datadoghq.com, agent-http-intake.logs.datadoghq.com,
	// intake.profile.datadoghq.eu, ...) but normalize to one API domain, so grouping on the raw
	// target would split instances that exchange against the very same endpoint.
	exchangeURL string
	// fingerprint distinguishes provider configurations that produce different credentials.
	// Never empty for a shareable instance; see providerFingerprint.
	fingerprint string
}

// credentialCell holds one group's key and the exchange currently producing the next one.
//
// Instances that wake together share a single request: the first becomes the leader and the rest
// wait on its result rather than queuing their own attempts behind it. Sharing the outcome, and
// not just the slot, is what keeps a failing endpoint from turning N concurrent refreshes into N
// sequential ones - at a 30s HTTP timeout, twenty directives queued one behind another would put
// the last instance ten minutes past due for no extra chance of success.
//
// mu guards every field and is never held across the exchange itself.
type credentialCell struct {
	mu        sync.Mutex
	inflight  *exchangeAttempt
	apiKey    string
	fetchedAt time.Time
}

// exchangeAttempt is one in-flight exchange, and the result every instance waiting on it receives.
// Its fields are written once, before done is closed, and only read afterwards.
type exchangeAttempt struct {
	done      chan struct{}
	apiKey    string
	fetchedAt time.Time
	err       error
	// abandoned means the leader stopped because its own context ended, so err describes the
	// leader's lifecycle rather than the endpoint and a live waiter should try again itself.
	abandoned bool
}

// errExchangeInterrupted is what waiters see if the leader never reached the end of its exchange,
// which outside a panic should not happen.
var errExchangeInterrupted = errors.New("delegated auth exchange did not complete")

// wait blocks until the attempt finishes, giving up if ctx is done first.
func (a *exchangeAttempt) wait(ctx context.Context) error {
	select {
	case <-a.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func newCredentialCell() *credentialCell {
	return &credentialCell{}
}

// providerFingerprint identifies a provider configuration for credential sharing, and returns
// "" for a configuration that must not share.
//
// Sharing is safe only when the proof inputs are stable for the life of the process, as they are
// for AWS (role identity plus region). OIDC deliberately re-reads its token file on every
// exchange so that an out-of-band rotation is picked up at the next refresh; reusing a sibling's
// key by age would defeat that, so OIDC always exchanges for itself. A provider added later
// falls through to "" and does not share until someone makes that call deliberately.
func providerFingerprint(config common.ProviderConfig) string {
	switch cfg := config.(type) {
	case *cloudauthconfig.AWSProviderConfig:
		return cloudauthconfig.ProviderAWS + "|" + cfg.Region
	default:
		return ""
	}
}

// credentialKeyFor returns the instance's exchange identity and whether it may share at all.
// The URL is resolved per call rather than cached on the instance, so that a change to the
// primary site moves instances onto a new cell instead of reusing a key minted against the old one.
func (d *delegatedAuthComponent) credentialKeyFor(instance *authInstance) (credentialKey, bool) {
	if instance.credentialFingerprint == "" {
		return credentialKey{}, false
	}
	exchangeURL, err := api.ResolveTokenURL(d.config, instance.targetSite)
	if err != nil || exchangeURL == "" {
		// An unresolvable target has no sound identity to group on. Fall back to exchanging
		// alone; authenticate reports the real error.
		return credentialKey{}, false
	}
	return credentialKey{
		orgUUID:     instance.orgUUID,
		exchangeURL: normalizeExchangeURL(exchangeURL),
		fingerprint: instance.credentialFingerprint,
	}, true
}

// normalizeExchangeURL canonicalizes a resolved exchange URL for use as a grouping identity, so
// that two spellings of one endpoint land on one cell. It is never used for the request itself.
//
// An instance registered from a bare DELA[...] directive has no target site, so its URL comes
// from GetInfraEndpoint, which returns well-known sites in FQDN form with a trailing dot
// (convert_dd_site_fqdn, on by default). An additional_endpoints instance carries the domain from
// config, which has no trailing dot. Without this, the agent's primary api_key directive and an
// additional_endpoints directive for the same org never share - which is the case this whole
// mechanism exists for.
func normalizeExchangeURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return raw
	}
	host := strings.ToLower(parsed.Host)
	if bare, port, splitErr := net.SplitHostPort(host); splitErr == nil {
		host = net.JoinHostPort(strings.TrimSuffix(bare, "."), port)
	} else {
		host = strings.TrimSuffix(host, ".")
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = host
	return parsed.String()
}

type startupRecovery struct {
	ctx                 context.Context
	cancel              context.CancelFunc
	done                chan struct{}
	consecutiveFailures int
	lastError           error
	nextRetry           time.Time
	registration        endpointRegistration
}

// detectAWSCredentialSource is a seam for tests. The real detection probes IMDS as its last step,
// which succeeds on an AWS CI runner, so a test asserting the "no credential source" path cannot
// force a failure through configuration alone. The URLs it probes live in
// pkg/util/aws/creds/internal, which this package cannot import.
var detectAWSCredentialSource = creds.DetectAWSCredentialSource

var errDelegatedAuthDisabled = errors.New("delegated auth disabled: no supported cloud provider")

// authInstance holds the state for a single delegated auth configuration (one API key target).
type authInstance struct {
	endpointRegistration

	apiKey          *string
	provider        common.Provider
	authConfig      *common.AuthConfig
	refreshInterval time.Duration
	apiKeyConfigKey string // Configuration key where the API key should be written
	providerName    string
	providerRegion  string
	// credentialFingerprint groups instances whose exchange yields an interchangeable key.
	// Empty means this instance always exchanges for itself.
	credentialFingerprint string
	// lastWrittenValue is the value most recently written to the target, starting with the
	// DELA[...] directive text. Used to find-and-replace this instance's own entry on each refresh.
	lastWrittenValue string

	// Exponential backoff for retry intervals
	backoff *backoff.ExponentialBackOff

	// writebackPending means apiKey was fetched but has not reached its config target.
	writebackPending bool

	// consecutiveFailures tracks failures for status reporting
	consecutiveFailures int

	// keyFetchedAt is when the key this instance currently holds was exchanged, by this instance
	// or by a sibling sharing its cell. It is what distinguishes a sibling's newer exchange from
	// the instance's own key. Written only by the instance's owner (addInstanceOnce, then its
	// refresh goroutine) under d.mu.
	keyFetchedAt time.Time

	// lastRefresh, nextRefresh, and lastError are for status reporting only.
	lastRefresh time.Time
	nextRefresh time.Time
	lastError   error

	// Context and cancellation for background refresh goroutine
	refreshCtx    context.Context
	refreshCancel context.CancelFunc

	// done is closed when the background refresh goroutine exits
	done chan struct{}
}

// delegatedAuthComponent implements the delegatedauth.Component interface.
//
// Thread-safety: This struct uses sync.RWMutex (mu) to protect concurrent access to all
// mutable fields.
type delegatedAuthComponent struct {
	// startupMu serializes the stop, synchronous attempt, and recovery registration transition.
	startupMu sync.Mutex

	// addInstanceMu serializes construction and replacement without blocking status reads.
	addInstanceMu sync.Mutex

	// Mutable fields (protected by mu)
	mu                sync.RWMutex
	config            pkgconfigmodel.ReaderWriter
	instances         map[string]*authInstance // Map of APIKeyConfigKey -> authInstance
	startupRecoveries map[string]*startupRecovery
	rejected          map[string]error      // Unusable configurations by APIKeyConfigKey, for status display
	initialized       bool                  // Whether Initialize() has been called
	providerConfig    common.ProviderConfig // Resolved provider configuration
	resolvedProvider  string                // Resolved provider name (e.g., "aws") - for status display
	// disabledReason explains why no provider was resolved, for status display.
	disabledReason string

	// additionalEndpointsMu guards each instance's lastWrittenValue across writeback, target
	// validation, and replacement handoff. Separate from mu to avoid deadlocking with OnUpdate callbacks.
	additionalEndpointsMu sync.Mutex

	// credentialsMu guards the credentials map itself, not the cells in it; a cell is held for
	// the duration of a network exchange, so it must not block lookups for other keys. The map
	// is bounded by the distinct exchanges the config declares and is not pruned.
	credentialsMu sync.Mutex
	credentials   map[credentialKey]*credentialCell

	clock              clock.Clock
	addInstanceAttempt func(context.Context, delegatedauth.InstanceParams) error
	// exchangeAPIKey is a seam for tests, which cannot reach the real intake-key endpoint.
	exchangeAPIKey func(context.Context, *authInstance) (*string, error)
	// onSharedExchangeWait, when set, is called just before an instance parks on a sibling's
	// in-flight exchange. A seam for tests that need every waiter queued before releasing the
	// leader, so they can assert on the join path without sleeping.
	onSharedExchangeWait func()
}

// Provides list the provided interfaces from the delegatedauth Component
type Provides struct {
	Comp           delegatedauth.Component
	StatusProvider status.InformationProvider
}

// NewComponent creates a new delegated auth Component
func NewComponent() Provides {
	comp := &delegatedAuthComponent{
		instances:         make(map[string]*authInstance),
		startupRecoveries: make(map[string]*startupRecovery),
		credentials:       make(map[credentialKey]*credentialCell),
		clock:             clock.New(),
	}

	return Provides{
		Comp:           comp,
		StatusProvider: status.NewInformationProvider(comp),
	}
}

// newBackoff creates a delegated-auth retry backoff with the given initial and maximum intervals.
func newBackoff(initialInterval, maxInterval time.Duration) *backoff.ExponentialBackOff {
	b := backoff.NewExponentialBackOff()
	b.InitialInterval = initialInterval
	b.MaxInterval = maxInterval
	b.Multiplier = 2.0
	b.RandomizationFactor = backoffRandomizationFactor
	b.Reset()
	return b
}

func (d *delegatedAuthComponent) componentClock() clock.Clock {
	if d.clock != nil {
		return d.clock
	}
	return clock.New()
}

// initializeIfNeeded performs lazy initialization on first AddInstance call.
// Returns the provider config if initialized, or nil if not available.
// This function performs cloud detection without holding locks to avoid blocking during network I/O.
func (d *delegatedAuthComponent) initializeIfNeeded(ctx context.Context, params delegatedauth.InstanceParams) (common.ProviderConfig, error) {
	d.mu.Lock()
	if d.config == nil {
		d.config = params.Config
	} else if d.config != params.Config {
		log.Warn("AddInstance called with a different Config; using the first Config")
	}
	d.mu.Unlock()

	// Quick check with read lock - if already initialized, return current config
	d.mu.RLock()
	if d.initialized {
		providerConfig := d.providerConfig
		d.mu.RUnlock()
		return providerConfig, nil
	}
	d.mu.RUnlock()
	if params.ProviderConfig != nil {
		return params.ProviderConfig, nil
	}

	// Need to initialize - first detect the cloud provider WITHOUT holding the lock
	// to avoid blocking during IMDS network calls
	var detectedConfig common.ProviderConfig
	var resolvedProvider string
	var disabledReason string

	source, err := detectAWSCredentialSource(ctx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		disabledReason = fmt.Sprintf("no supported cloud provider detected: %v", err)
		log.Warnf("Delegated authentication is configured but no supported cloud provider was detected: %v", err)
	} else {
		log.Infof("Auto-detected AWS as cloud provider for delegated auth (credential source: %s)", source)
		awsRegion := params.Config.GetString("delegated_auth.aws.region")
		if awsRegion != "" {
			log.Infof("Using configured AWS region for delegated auth: %s", awsRegion)
		} else if region, err := creds.GetAWSRegion(ctx); err != nil {
			log.Warnf("Failed to auto-detect AWS region: %v. Will use default region.", err)
		} else if region != "" {
			awsRegion = region
			log.Infof("Auto-detected AWS region: %s", awsRegion)
		}
		detectedConfig = &cloudauthconfig.AWSProviderConfig{Region: awsRegion}
		resolvedProvider = cloudauthconfig.ProviderAWS
	}

	// Now acquire write lock to update state
	d.mu.Lock()
	defer d.mu.Unlock()

	// Double-check pattern - another goroutine might have initialized while we were detecting
	if d.initialized {
		return d.providerConfig, nil
	}

	// Store the detected provider.
	d.providerConfig = detectedConfig
	d.resolvedProvider = resolvedProvider
	d.disabledReason = disabledReason
	d.initialized = true

	return d.providerConfig, nil
}

// AddInstance configures delegated auth for a specific API key.
// On the first call, it detects the cloud provider and initializes the component.
// The context is used for the initial API key fetch and cloud provider detection.
func (d *delegatedAuthComponent) AddInstance(ctx context.Context, params delegatedauth.InstanceParams) error {
	// Validate required parameters first
	if params.Config == nil {
		return errors.New("config is required")
	}
	if params.OrgUUID == "" {
		return errors.New("org_uuid is required")
	}
	if params.APIKeyConfigKey == "" {
		return errors.New("api_key_config_key is required")
	}
	if params.AdditionalEndpointDomain != "" {
		if params.AdditionalEndpointDirective == "" {
			return errors.New("additional_endpoint_directive is required when additional_endpoint_domain is set")
		}
		if params.AdditionalEndpointsConfigKey == "" {
			return errors.New("additional_endpoints_config_key is required when additional_endpoint_domain is set")
		}
	}
	if params.AdditionalEndpointsListConfigKey != "" && params.AdditionalEndpointDirective == "" {
		return errors.New("additional_endpoint_directive is required when additional_endpoints_list_config_key is set")
	}
	if params.AdditionalEndpointsListConfigKey != "" && params.AdditionalEndpointIdentity == "" {
		return errors.New("additional_endpoint_identity is required when additional_endpoints_list_config_key is set")
	}
	if params.AdditionalEndpointDomain != "" && params.AdditionalEndpointsListConfigKey != "" {
		return errors.New("additional_endpoint_domain and additional_endpoints_list_config_key are mutually exclusive")
	}

	d.startupMu.Lock()
	defer d.startupMu.Unlock()

	d.mu.Lock()
	delete(d.rejected, params.APIKeyConfigKey)
	d.mu.Unlock()

	// Re-registering the same endpoint directive (e.g. the endpoint scan re-running after a
	// config merge) is a no-op: the existing instance or its background recovery stays as it
	// is, so a late scan cannot restart a fetch or extend startup during an auth outage.
	if d.hasEquivalentEndpointRegistration(params) {
		return nil
	}

	if err := d.stopStartupRecovery(ctx, params.APIKeyConfigKey); err != nil {
		return err
	}

	err := d.tryAddInstance(ctx, params)
	if errors.Is(err, errDelegatedAuthDisabled) {
		return nil
	}
	if err == nil || !params.AllowAsyncStartup || errors.Is(err, context.Canceled) {
		return err
	}

	if errors.Is(err, context.DeadlineExceeded) {
		d.writeFallbackForUnattemptedInstance(params)
	}
	d.startStartupRecovery(params, err)
	return nil
}

// RejectInstance records why a configuration can't be used, for the status page.
func (d *delegatedAuthComponent) RejectInstance(apiKeyConfigKey string, reason error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.rejected == nil {
		d.rejected = make(map[string]error)
	}
	d.rejected[apiKeyConfigKey] = reason
}

// writeFallbackForUnattemptedInstance covers an instance whose turn never came within the startup deadline.
// It registers the instance so that the retry can find the fallback key it has to replace.
func (d *delegatedAuthComponent) writeFallbackForUnattemptedInstance(params delegatedauth.InstanceParams) {
	if params.FallbackAPIKey == "" {
		return
	}
	d.mu.Lock()
	if d.instances[params.APIKeyConfigKey] != nil {
		d.mu.Unlock()
		return
	}
	if d.config == nil {
		d.config = params.Config
	}
	instance := newAuthInstance(params, params.ProviderConfig)
	instance.refreshInterval = time.Duration(params.RefreshInterval) * time.Minute
	d.instances[params.APIKeyConfigKey] = instance
	d.mu.Unlock()

	if err := d.writeAPIKeyToTarget(instance, params.FallbackAPIKey, true); err != nil {
		log.Errorf("Failed to write fallback API key for '%s': %v", params.APIKeyConfigKey, err)
	}
}

// hasEquivalentEndpointRegistration reports whether an instance or startup recovery is already
// registered under the same key with the same routing and writeback identity.
func (d *delegatedAuthComponent) hasEquivalentEndpointRegistration(params delegatedauth.InstanceParams) bool {
	if params.AdditionalEndpointDirective == "" {
		return false
	}
	registration := endpointRegistrationFor(params)
	d.mu.RLock()
	defer d.mu.RUnlock()
	// A pending recovery owns the latest registration, even if an older instance remains.
	if recovery := d.startupRecoveries[params.APIKeyConfigKey]; recovery != nil {
		return recovery.registration == registration
	}
	if existing := d.instances[params.APIKeyConfigKey]; existing != nil {
		return existing.endpointRegistration == registration
	}
	return false
}

func (d *delegatedAuthComponent) tryAddInstance(ctx context.Context, params delegatedauth.InstanceParams) error {
	if d.addInstanceAttempt != nil {
		return d.addInstanceAttempt(ctx, params)
	}
	return d.addInstanceOnce(ctx, params)
}

func (d *delegatedAuthComponent) addInstanceOnce(ctx context.Context, params delegatedauth.InstanceParams) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	d.addInstanceMu.Lock()
	defer d.addInstanceMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	// Initialize on first call - this detects cloud provider without holding locks.
	// An explicit provider configuration belongs to this instance, so it can override
	// the process-wide detected/default configuration.
	providerConfig, err := d.initializeIfNeeded(ctx, params)
	if err != nil {
		return err
	}
	providerConfig = providerConfigForInstance(providerConfig, params.ProviderConfig)

	// No provider: skip this instance and keep the statically configured key. Write the fallback
	// now if set, so dual-shipping still works. No retry — detection only runs once.
	if providerConfig == nil {
		log.Warnf("Delegated auth is not available on this host, so '%s' will keep its statically configured value", params.APIKeyConfigKey)
		d.mu.RLock()
		existing := d.instances[params.APIKeyConfigKey]
		d.mu.RUnlock()
		if err := d.replaceInstance(ctx, params.APIKeyConfigKey, nil); err != nil {
			return err
		}
		if params.FallbackAPIKey != "" {
			instance := newAuthInstance(params, params.ProviderConfig)
			// The fallback may already have replaced the directive; without its value this write finds no target.
			if existing != nil && existing.originalDirective == instance.originalDirective {
				d.additionalEndpointsMu.Lock()
				instance.lastWrittenValue = existing.lastWrittenValue
				d.additionalEndpointsMu.Unlock()
			}
			if err := d.writeAPIKeyToTarget(instance, params.FallbackAPIKey, true); err != nil {
				return fmt.Errorf("failed to write fallback API key: %w", err)
			}
		}
		return errDelegatedAuthDisabled
	}

	apiKeyConfigKey := params.APIKeyConfigKey

	refreshInterval := time.Duration(params.RefreshInterval) * time.Minute
	if refreshInterval <= 0 {
		// Default to 60 minutes if refresh interval was set to 0 or negative
		// This prevents panics from time.NewTicker with non-positive duration
		refreshInterval = 60 * time.Minute
		log.Warnf("Refresh interval was set to %d for '%s', defaulting to 60 minutes", params.RefreshInterval, apiKeyConfigKey)
	}

	// Create the appropriate provider based on the provider config type
	var tokenProvider common.Provider
	switch cfg := providerConfig.(type) {
	case *cloudauthconfig.AWSProviderConfig:
		tokenProvider = aws.NewAWSAuth(cfg)
	case *cloudauthconfig.OIDCProviderConfig:
		oidcAuth, err := oidc.NewOIDCAuth(cfg)
		if err != nil {
			return fmt.Errorf("invalid oidc delegated auth configuration: %w", err)
		}
		tokenProvider = oidcAuth
	default:
		return fmt.Errorf("unsupported delegated auth provider config type: %T", providerConfig)
	}

	authConfig := &common.AuthConfig{
		OrgUUID: params.OrgUUID,
	}
	// Create a context for the background refresh goroutine
	refreshCtx, refreshCancel := context.WithCancel(context.Background())

	// Create new auth instance with backoff configured
	instance := newAuthInstance(params, providerConfig)
	instance.provider = tokenProvider
	instance.authConfig = authConfig
	instance.refreshInterval = refreshInterval
	instance.backoff = newBackoff(refreshInterval, maxBackoffInterval)
	instance.refreshCtx = refreshCtx
	instance.refreshCancel = refreshCancel
	instance.done = make(chan struct{})

	if err := d.replaceInstance(ctx, apiKeyConfigKey, instance); err != nil {
		refreshCancel()
		return err
	}

	log.Infof("Delegated authentication is enabled for '%s', fetching initial API key...", apiKeyConfigKey)

	// Fetch the initial API key synchronously using the caller's context
	apiKey, initialKeyAge, err := d.refreshAndGetAPIKey(ctx, instance, false)
	if err != nil {
		log.Errorf("Failed to get initial delegated API key for '%s': %v", apiKeyConfigKey, err)
		// Write the fallback before deciding whether to retry in the background.
		if params.FallbackAPIKey != "" {
			if fallbackErr := d.writeAPIKeyToTarget(instance, params.FallbackAPIKey, true); fallbackErr != nil {
				log.Errorf("Failed to write fallback API key for '%s': %v", apiKeyConfigKey, fallbackErr)
			}
		}
		// Record the failure so the status page shows it immediately.
		d.mu.Lock()
		instance.consecutiveFailures++
		instance.lastError = err
		d.mu.Unlock()
		refreshCancel()
		close(instance.done)
		return err
	}

	if writeErr := d.applyAPIKey(instance, *apiKey); writeErr != nil {
		log.Errorf("Fetched initial delegated API key for '%s' but could not write it to config: %v", apiKeyConfigKey, writeErr)
	} else {
		log.Infof("Successfully fetched and set initial delegated API key for '%s'", apiKeyConfigKey)
	}

	// The first key is available; steady-state refresh now uses the configured cadence, anchored
	// to when the key was minted in case this instance picked up a sibling's.
	d.startBackgroundRefresh(instance, initialKeyAge)

	return nil
}

func (d *delegatedAuthComponent) startStartupRecovery(params delegatedauth.InstanceParams, initialErr error) {
	ctx, cancel := context.WithCancel(context.Background())
	recovery := &startupRecovery{
		ctx:                 ctx,
		cancel:              cancel,
		done:                make(chan struct{}),
		consecutiveFailures: 1,
		lastError:           initialErr,
		registration:        endpointRegistrationFor(params),
	}

	d.mu.Lock()
	if d.startupRecoveries == nil {
		d.startupRecoveries = make(map[string]*startupRecovery)
	}
	d.startupRecoveries[params.APIKeyConfigKey] = recovery
	d.mu.Unlock()

	go d.runStartupRecovery(params, recovery)
}

func (d *delegatedAuthComponent) runStartupRecovery(params delegatedauth.InstanceParams, recovery *startupRecovery) {
	defer func() {
		d.mu.Lock()
		if d.startupRecoveries[params.APIKeyConfigKey] == recovery {
			delete(d.startupRecoveries, params.APIKeyConfigKey)
		}
		d.mu.Unlock()
		close(recovery.done)
	}()

	clk := d.componentClock()
	retryBackoff := newBackoff(startupRetryInitialInterval, startupRetryMaxInterval)
	for {
		nextInterval := retryBackoff.NextBackOff()
		retryTimer := clk.Timer(nextInterval)
		d.mu.Lock()
		recovery.nextRetry = clk.Now().Add(nextInterval)
		attempt := recovery.consecutiveFailures
		lastErr := recovery.lastError
		d.mu.Unlock()

		log.Errorf("Delegated auth startup for '%s' failed (attempt %d): %v. Next retry in %v",
			params.APIKeyConfigKey, attempt, lastErr, nextInterval)

		select {
		case <-recovery.ctx.Done():
			retryTimer.Stop()
			return
		case <-retryTimer.C:
		}

		d.mu.Lock()
		recovery.nextRetry = time.Time{}
		d.mu.Unlock()

		attemptCtx, cancel := clk.WithTimeout(recovery.ctx, startupRetryAttemptTimeout)
		err := d.tryAddInstance(attemptCtx, params)
		cancel()
		if errors.Is(err, errDelegatedAuthDisabled) {
			log.Warnf("Delegated auth startup recovery stopped for '%s': no supported cloud provider is available", params.APIKeyConfigKey)
			return
		}
		if err == nil {
			log.Infof("Delegated auth startup recovery succeeded for '%s'", params.APIKeyConfigKey)
			return
		}
		if recovery.ctx.Err() != nil {
			return
		}

		d.mu.Lock()
		recovery.consecutiveFailures++
		recovery.lastError = err
		d.mu.Unlock()
	}
}

func (d *delegatedAuthComponent) stopStartupRecovery(ctx context.Context, key string) error {
	d.mu.RLock()
	recovery := d.startupRecoveries[key]
	d.mu.RUnlock()
	if recovery == nil {
		return nil
	}

	recovery.cancel()
	select {
	case <-recovery.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// replaceInstance stops the old refresh loop before publishing its replacement.
// A nil replacement removes the existing instance.
func (d *delegatedAuthComponent) replaceInstance(ctx context.Context, key string, replacement *authInstance) error {
	d.mu.RLock()
	existing := d.instances[key]
	d.mu.RUnlock()

	if existing != nil {
		log.Infof("Replacing existing delegated auth configuration for '%s'", key)
		if existing.refreshCancel != nil {
			existing.refreshCancel()
		}
		if existing.done != nil {
			select {
			case <-existing.done:
			case <-ctx.Done():
				if replacement != nil && replacement.refreshCancel != nil {
					replacement.refreshCancel()
				}
				return ctx.Err()
			}
		}
	}
	if err := ctx.Err(); err != nil {
		if replacement != nil && replacement.refreshCancel != nil {
			replacement.refreshCancel()
		}
		return err
	}
	if replacement != nil && existing != nil && replacement.originalDirective != "" && replacement.originalDirective == existing.originalDirective {
		d.additionalEndpointsMu.Lock()
		replacement.lastWrittenValue = existing.lastWrittenValue
		d.additionalEndpointsMu.Unlock()
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if replacement == nil {
		delete(d.instances, key)
	} else {
		d.instances[key] = replacement
	}
	return nil
}

// providerConfigForInstance applies a directive-specific provider configuration after shared
// initialization. This lets multiple delegated-auth instances use distinct provider settings.
func providerConfigForInstance(initialized, instance common.ProviderConfig) common.ProviderConfig {
	if instance != nil {
		return instance
	}
	return initialized
}

func providerStatus(config common.ProviderConfig) (name, region string) {
	if config == nil {
		return "", ""
	}
	name = config.ProviderName()
	if awsConfig, ok := config.(*cloudauthconfig.AWSProviderConfig); ok {
		region = awsConfig.Region
	}
	return name, region
}

// refreshAndGetAPIKey returns this instance's API key, obtaining one when forceRefresh is set or
// nothing is cached yet. The returned age is how old that key is: zero when this call exchanged
// it, non-zero when it came from a sibling instance's exchange, so the caller can schedule the
// next refresh against the key's real age rather than against the moment it observed it.
func (d *delegatedAuthComponent) refreshAndGetAPIKey(ctx context.Context, instance *authInstance, forceRefresh bool) (*string, time.Duration, error) {
	// If not forcing refresh, check if we already have a cached key
	if !forceRefresh {
		d.mu.RLock()
		apiKey := instance.apiKey
		d.mu.RUnlock()

		if apiKey != nil {
			return apiKey, 0, nil
		}
	}

	// Double-check pattern with brief lock - another goroutine might be refreshing
	d.mu.RLock()
	if !forceRefresh && instance.apiKey != nil {
		apiKey := instance.apiKey
		d.mu.RUnlock()
		return apiKey, 0, nil
	}
	d.mu.RUnlock()

	log.Infof("Fetching delegated API key for '%s'", instance.apiKeyConfigKey)

	// Obtain the key WITHOUT holding the lock, to avoid blocking other goroutines during
	// network I/O. This either exchanges a new key or reuses one a sibling already exchanged.
	apiKey, fetchedAt, err := d.fetchSharedAPIKey(ctx, instance)
	if err != nil {
		log.Errorf("Failed to obtain delegated API key for '%s': %v", instance.apiKeyConfigKey, err)
		return nil, 0, err
	}

	age := d.componentClock().Now().Sub(fetchedAt)
	if age < 0 {
		age = 0
	}

	// Now acquire write lock briefly to update state
	d.mu.Lock()
	instance.apiKey = &apiKey
	instance.keyFetchedAt = fetchedAt
	// Report when the key was exchanged, not when this instance picked it up.
	instance.lastRefresh = fetchedAt
	d.mu.Unlock()

	return &apiKey, age, nil
}

// credentialCellFor returns the cell shared by every instance with the same exchange identity,
// creating it on first use. It returns nil for an instance that must not share.
func (d *delegatedAuthComponent) credentialCellFor(instance *authInstance) *credentialCell {
	key, shareable := d.credentialKeyFor(instance)
	if !shareable {
		return nil
	}

	d.credentialsMu.Lock()
	defer d.credentialsMu.Unlock()
	if d.credentials == nil {
		d.credentials = make(map[credentialKey]*credentialCell)
	}
	cell, ok := d.credentials[key]
	if !ok {
		cell = newCredentialCell()
		d.credentials[key] = cell
	}
	return cell
}

// fetchSharedAPIKey returns the group's API key and its age, exchanging a new one only when what
// the group holds has reached this instance's refresh interval. Siblings that wake while an
// exchange is in flight block on the cell and reuse its result rather than sending a second
// identical request, which is what collapses an agent's many DELA[...] directives for one org
// into a single call to the intake-key endpoint.
//
// Failures are deliberately not cached: a failing instance keeps retrying on its own backoff and
// leaves whatever the group last fetched in place for the others.
// It returns the time the returned key was exchanged, so the caller can tell a key it minted
// from one it adopted.
func (d *delegatedAuthComponent) fetchSharedAPIKey(ctx context.Context, instance *authInstance) (string, time.Time, error) {
	// Reusing a cached key skips authenticate, which is where the writeback target is normally
	// checked, so check it here too: a key must never be written into an endpoint config removed.
	if err := d.validateAdditionalEndpointTarget(instance); err != nil {
		return "", time.Time{}, err
	}

	cell := d.credentialCellFor(instance)
	if cell == nil {
		// This provider must not share; exchange for this instance alone, as before.
		return d.exchangeAlone(ctx, instance)
	}

	d.mu.RLock()
	held := instance.keyFetchedAt
	refreshInterval := instance.refreshInterval
	d.mu.RUnlock()

	// A leader that gives up because its own context ended hands its waiters an error that says
	// nothing about the endpoint. Rather than charge them a failure for a sibling being removed,
	// let them take another turn. Bounded, because a leader that is merely slow is waited on
	// rather than retried, so each extra pass costs a real abandonment.
	var lastErr error
	for attempt := 0; attempt < maxSharedExchangeAttempts; attempt++ {
		apiKey, fetchedAt, retry, err := d.exchangeOnceShared(ctx, instance, cell, held, refreshInterval)
		if !retry {
			return apiKey, fetchedAt, err
		}
		lastErr = err
	}
	return "", time.Time{}, fmt.Errorf("delegated auth exchange abandoned after %d attempts: %w", maxSharedExchangeAttempts, lastErr)
}

// exchangeOnceShared performs one pass at obtaining the group's key: reuse what the cell holds,
// join an exchange already in flight, or lead a new one. retry is true only when the leader
// abandoned its exchange because its own context ended, which says nothing about the endpoint
// and so must not be charged to a waiter that is still live.
func (d *delegatedAuthComponent) exchangeOnceShared(ctx context.Context, instance *authInstance, cell *credentialCell, held time.Time, refreshInterval time.Duration) (apiKey string, fetchedAt time.Time, retry bool, err error) {
	cell.mu.Lock()
	if d.cellSupersedes(cell, held, refreshInterval) {
		key, at := cell.apiKey, cell.fetchedAt
		cell.mu.Unlock()
		log.Debugf("Reusing delegated API key exchanged %v ago for '%s'",
			d.componentClock().Now().Sub(at), instance.apiKeyConfigKey)
		return key, at, false, nil
	}
	if joined := cell.inflight; joined != nil {
		cell.mu.Unlock()
		log.Debugf("Waiting on a sibling's in-flight delegated auth exchange for '%s'", instance.apiKeyConfigKey)
		if d.onSharedExchangeWait != nil {
			d.onSharedExchangeWait()
		}
		if waitErr := joined.wait(ctx); waitErr != nil {
			return "", time.Time{}, false, waitErr
		}
		if joined.err != nil {
			// abandoned is recorded by the leader from its own context, not inferred from the
			// error: a transport error can wrap context.Canceled when the server hangs up, and
			// treating that as an abandonment would retry against an endpoint already failing.
			return "", time.Time{}, joined.abandoned && ctx.Err() == nil, joined.err
		}
		return joined.apiKey, joined.fetchedAt, false, nil
	}

	// Pre-set to the interrupted state so that a panic unwinding through the deferred publish
	// leaves the cell usable: waiters are woken with an error, see an abandonment, and one of
	// them leads the next attempt. The old gate self-healed via defer; this must too.
	lead := &exchangeAttempt{done: make(chan struct{}), err: errExchangeInterrupted, abandoned: true}
	cell.inflight = lead
	cell.mu.Unlock()

	defer func() {
		cell.mu.Lock()
		cell.inflight = nil
		if lead.err == nil {
			cell.apiKey, cell.fetchedAt = lead.apiKey, lead.fetchedAt
		}
		cell.mu.Unlock()
		close(lead.done)
	}()

	key, at, exchangeErr := d.exchangeAlone(ctx, instance)
	lead.apiKey, lead.fetchedAt, lead.err = key, at, exchangeErr
	lead.abandoned = exchangeErr != nil && ctx.Err() != nil

	return key, at, false, exchangeErr
}

// exchangeAlone performs the exchange itself, without touching any cell.
func (d *delegatedAuthComponent) exchangeAlone(ctx context.Context, instance *authInstance) (string, time.Time, error) {
	apiKey, err := d.exchange(ctx, instance)
	if err != nil {
		return "", time.Time{}, err
	}
	if apiKey == nil {
		return "", time.Time{}, errors.New("delegated auth exchange returned no API key")
	}
	return *apiKey, d.componentClock().Now(), nil
}

// cellSupersedes reports whether the group's key is both newer than the one this instance
// already holds and still young enough to adopt.
//
// The "newer than mine" half is what keeps the instance's own cadence intact. Reuse cannot be
// decided on age alone: the refresh timer carries +/-10% jitter, so an instance often wakes
// while its own key is still younger than the refresh interval. Treating that as reusable would
// make the instance skip the exchange its timer just came due for and rewrite the key it already
// had, firing every config OnUpdate callback for nothing. An instance only ever adopts an
// exchange someone else performed since it last took a key.
func (d *delegatedAuthComponent) cellSupersedes(cell *credentialCell, held time.Time, refreshInterval time.Duration) bool {
	if cell.apiKey == "" || cell.fetchedAt.IsZero() || refreshInterval <= 0 {
		return false
	}
	if !cell.fetchedAt.After(held) {
		return false
	}
	// A negative age means the clock moved backwards; treat the key as unusable rather than
	// trusting an age that would push the next refresh further out.
	age := d.componentClock().Now().Sub(cell.fetchedAt)
	return age >= 0 && age < refreshInterval
}

// exchange performs the real intake-key exchange, or the test seam standing in for it.
func (d *delegatedAuthComponent) exchange(ctx context.Context, instance *authInstance) (*string, error) {
	if d.exchangeAPIKey != nil {
		return d.exchangeAPIKey(ctx, instance)
	}
	return d.authenticate(ctx, instance)
}

// anchoredInterval shortens an instance's next refresh so it falls due one interval after the key
// was fetched rather than one interval after this instance observed it. Without it, an instance
// that reused a sibling's key would let that key reach nearly twice the refresh interval before
// replacing it; with it, a group converges on one exchange per interval.
func anchoredInterval(interval, age time.Duration) time.Duration {
	if age <= 0 {
		return interval
	}
	// age is measured against the instance's refresh interval, while interval carries jitter, so
	// a reused key can already be older than interval. That is an overdue key, not a fresh one:
	// fall through to the floor rather than granting it another full interval, which would let it
	// reach nearly twice the configured cadence.
	if remaining := interval - age; remaining > minSharedRefreshInterval {
		return remaining
	}
	// Never shorten below the floor, and never stretch past the interval we were given.
	return min(minSharedRefreshInterval, interval)
}

// applyAPIKey writes a fetched key and records whether consumers can use it.
func (d *delegatedAuthComponent) applyAPIKey(instance *authInstance, apiKey string) error {
	err := d.updateConfigWithAPIKey(instance, apiKey)

	d.mu.Lock()
	defer d.mu.Unlock()
	instance.writebackPending = err != nil
	if err != nil {
		instance.consecutiveFailures++
		instance.lastError = err
		return err
	}

	instance.consecutiveFailures = 0
	instance.lastError = nil
	return nil
}

// refreshAndWriteAPIKey refreshes this instance's key and writes it into its own config slot.
// The write happens even when the key came from a sibling's exchange: sharing collapses the
// network request, not the per-instance writeback. It reports whether a write was attempted and
// how old the key written is.
func (d *delegatedAuthComponent) refreshAndWriteAPIKey(ctx context.Context, instance *authInstance) (bool, time.Duration, error) {
	apiKey, age, err := d.refreshAndGetAPIKey(ctx, instance, true)
	if err != nil || apiKey == nil {
		return false, 0, err
	}
	return true, age, d.applyAPIKey(instance, *apiKey)
}

// startBackgroundRefresh starts the background goroutine that periodically refreshes the API key
// with exponential backoff on failures
// initialKeyAge is the age of the key the instance already holds, so the first scheduled
// refresh is anchored the same way later ones are.
func (d *delegatedAuthComponent) startBackgroundRefresh(instance *authInstance, initialKeyAge time.Duration) {
	clk := d.componentClock()
	d.mu.Lock()
	nextInterval := anchoredInterval(instance.backoff.NextBackOff(), initialKeyAge)
	instance.nextRefresh = clk.Now().Add(nextInterval)
	d.mu.Unlock()

	// Driven by the component clock, not time.NewTicker, so the cadence this schedules is
	// observable in a test alongside the nextRefresh it stamps. Created before the goroutine
	// starts so that a caller holding a mock clock cannot advance it past the first tick.
	ticker := clk.Ticker(nextInterval)

	go func() {
		defer close(instance.done)
		defer ticker.Stop()

		for {
			select {
			case <-instance.refreshCtx.Done():
				log.Debugf("Background refresh goroutine for '%s' exiting due to context cancellation", instance.apiKeyConfigKey)
				return
			case <-ticker.C:
				writeAttempted, keyAge, attemptErr := d.refreshAndWriteAPIKey(instance.refreshCtx, instance)

				if instance.refreshCtx.Err() != nil {
					log.Debugf("Refresh for '%s' stopped due to context cancellation", instance.apiKeyConfigKey)
					return
				}

				d.mu.Lock()
				if attemptErr != nil {
					failureAction := "write"
					if !writeAttempted {
						failureAction = "refresh"
						instance.consecutiveFailures++
						instance.lastError = attemptErr
					}
					nextInterval = instance.backoff.NextBackOff()
					log.Errorf("Failed to %s delegated API key for '%s' (attempt %d): %v. Next retry in %v",
						failureAction, instance.apiKeyConfigKey, instance.consecutiveFailures, attemptErr, nextInterval)
				} else {
					instance.backoff.Reset()
					nextInterval = anchoredInterval(instance.backoff.NextBackOff(), keyAge)
				}
				instance.nextRefresh = clk.Now().Add(nextInterval)
				d.mu.Unlock()
				ticker.Reset(nextInterval)
			}
		}
	}()
}

// GetWorkloadToken uses the selected intake instance without changing its refresh state.
func (d *delegatedAuthComponent) GetWorkloadToken(ctx context.Context, apiKeyConfigKey string, request common.WorkloadTokenRequest) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	d.mu.RLock()
	instance := d.instances[apiKeyConfigKey]
	cfg := d.config
	var unavailableReason string
	if instance == nil {
		if recovery := d.startupRecoveries[apiKeyConfigKey]; recovery != nil {
			unavailableReason = "startup is retrying"
			if recovery.lastError != nil {
				unavailableReason += fmt.Sprintf(": %v", recovery.lastError)
			}
		} else if rejection := d.rejected[apiKeyConfigKey]; rejection != nil {
			unavailableReason = "invalid configuration: " + rejection.Error()
		} else if d.disabledReason != "" {
			unavailableReason = "provider detection: " + d.disabledReason
		} else {
			unavailableReason = "check delegated authentication configuration and Agent status"
		}
	}
	d.mu.RUnlock()
	if instance == nil {
		return "", fmt.Errorf("delegated auth instance %q is unavailable: %s", apiKeyConfigKey, unavailableReason)
	}
	// These instance fields are fixed at construction. Keep the selected instance
	// for this request and release the component lock before any network work.
	provider, ok := instance.provider.(common.WorkloadProvider)
	if !ok {
		return "", fmt.Errorf("delegated auth instance %q does not support workload tokens", apiKeyConfigKey)
	}
	if err := d.validateAdditionalEndpointTarget(instance); err != nil {
		return "", err
	}
	return api.GetWorkloadToken(ctx, cfg, provider, instance.authConfig, request, instance.targetSite)
}

// authenticate uses the configured provider to generate an auth proof, then exchanges it for an API key
func (d *delegatedAuthComponent) authenticate(ctx context.Context, instance *authInstance) (*string, error) {
	if err := d.validateAdditionalEndpointTarget(instance); err != nil {
		return nil, err
	}

	// Generate the cloud-specific auth proof
	authProof, err := instance.provider.GenerateAuthProof(ctx, d.config, instance.authConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to generate auth proof: %w", err)
	}

	// Exchange the proof for an API key. targetSite must be set for dual-shipping instances
	// targeting a different site than the agent's primary.
	key, err := api.GetAPIKey(ctx, d.config, authProof, instance.targetSite)
	if err != nil {
		return nil, fmt.Errorf("failed to exchange auth proof for API key: %w", err)
	}
	return key, nil
}

// validateAdditionalEndpointTarget prevents refreshes from using an endpoint removed from config.
func (d *delegatedAuthComponent) validateAdditionalEndpointTarget(instance *authInstance) error {
	d.additionalEndpointsMu.Lock()
	defer d.additionalEndpointsMu.Unlock()

	switch {
	case instance.additionalEndpointsListConfigKey != "":
		entries, ok := common.NormalizeListShapeEntries(d.config.Get(instance.additionalEndpointsListConfigKey))
		if !ok {
			return fmt.Errorf("%w: invalid value at %s", errWritebackTargetChanged, instance.additionalEndpointsListConfigKey)
		}
		if index, _ := findListEntry(instance, entries); index >= 0 {
			return nil
		}
		return fmt.Errorf("%w: previous value missing at %s", errWritebackTargetChanged, instance.additionalEndpointsListConfigKey)

	case instance.additionalEndpointDomain != "":
		keys := d.config.GetStringMapStringSlice(instance.additionalEndpointsConfigKey)[instance.additionalEndpointDomain]
		if findMapKey(instance, keys) >= 0 {
			return nil
		}
		return fmt.Errorf("%w: previous value missing for %s", errWritebackTargetChanged, instance.additionalEndpointDomain)
	}

	return nil
}

// resolveTargetSite returns TargetSite if set, else AdditionalEndpointDomain, else empty (use primary site).
func resolveTargetSite(params delegatedauth.InstanceParams) string {
	if params.TargetSite != "" {
		return params.TargetSite
	}
	return params.AdditionalEndpointDomain
}

// newAuthInstance initializes the shared routing and writeback state; callers add refresh state as needed.
func newAuthInstance(params delegatedauth.InstanceParams, providerConfig common.ProviderConfig) *authInstance {
	providerName, providerRegion := providerStatus(providerConfig)
	return &authInstance{
		endpointRegistration:  endpointRegistrationFor(params),
		apiKeyConfigKey:       params.APIKeyConfigKey,
		providerName:          providerName,
		providerRegion:        providerRegion,
		credentialFingerprint: providerFingerprint(providerConfig),
		lastWrittenValue:      params.AdditionalEndpointDirective,
	}
}

// findMapKey prefers the recorded index to distinguish equal keys, then scans for
// the last written value or the original directive restored by a racing write.
func findMapKey(instance *authInstance, keys []string) int {
	if instance.additionalEndpointKeyIndex >= 0 && instance.additionalEndpointKeyIndex < len(keys) {
		if value := keys[instance.additionalEndpointKeyIndex]; value == instance.lastWrittenValue || value == instance.originalDirective {
			return instance.additionalEndpointKeyIndex
		}
	}
	for index, value := range keys {
		if value == instance.lastWrittenValue || value == instance.originalDirective {
			return index
		}
	}
	return -1
}

// findListEntry prefers the recorded index, then scans matching credentials and route
// identities. Non-map entries are skipped; the API-key field retains its original casing.
func findListEntry(instance *authInstance, entries []any) (int, string) {
	if instance.listEntryIndex >= 0 && instance.listEntryIndex < len(entries) {
		if entry, ok := entries[instance.listEntryIndex].(map[string]any); ok {
			if field, matches := listEntryMatches(instance, entry); matches {
				return instance.listEntryIndex, field
			}
		}
	}
	for index, rawEntry := range entries {
		entry, ok := rawEntry.(map[string]any)
		if !ok {
			continue
		}
		if field, matches := listEntryMatches(instance, entry); matches {
			return index, field
		}
	}
	return -1, ""
}

func listEntryMatches(instance *authInstance, entry map[string]any) (string, bool) {
	field, value, ok := common.CaseInsensitiveStringFieldWithKey(entry, "api_key")
	if !ok || (value != instance.lastWrittenValue && value != instance.originalDirective) {
		return "", false
	}
	if instance.additionalEndpointIdentity == "" {
		return field, true
	}
	identity, ok := common.ListEntryIdentity(entry)
	return field, ok && identity == instance.additionalEndpointIdentity
}

// updateConfigWithAPIKey updates the config with a newly-fetched, real (non-fallback) API key.
func (d *delegatedAuthComponent) updateConfigWithAPIKey(instance *authInstance, apiKey string) error {
	return d.writeAPIKeyToTarget(instance, apiKey, false)
}

// writeAPIKeyToTarget writes apiKey to the configured target (list-shape, map-shape, or flat key).
// isFallback only affects the log message.
func (d *delegatedAuthComponent) writeAPIKeyToTarget(instance *authInstance, apiKey string, isFallback bool) error {
	switch {
	case instance.additionalEndpointsListConfigKey != "":
		return d.mergeIntoAdditionalEndpointsList(instance, apiKey, isFallback)
	case instance.additionalEndpointDomain != "":
		return d.mergeIntoAdditionalEndpoints(instance, apiKey, isFallback)
	default:
		// Update the config value using the Writer interface
		// This will trigger OnUpdate callbacks for any components listening to this config
		d.config.Set(instance.apiKeyConfigKey, apiKey, pkgconfigmodel.SourceAgentRuntime)
		if isFallback {
			log.Infof("Using fallback API key for '%s' (delegated auth unavailable), ending with: %s", instance.apiKeyConfigKey, scrubber.HideKeyExceptLastChars(apiKey))
		} else {
			log.Infof("Updated config key '%s' with new delegated API key ending with: %s", instance.apiKeyConfigKey, scrubber.HideKeyExceptLastChars(apiKey))
		}
		return nil
	}
}

// mergeIntoAdditionalEndpoints writes apiKey into the map-shape config at
// additionalEndpointsConfigKey under additionalEndpointDomain, replacing the previous value.
// The config write is atomic via config.SetWithLock. Writes at SourceSecret (not
// SourceAgentRuntime) to avoid permanently shadowing secret rotations.
func (d *delegatedAuthComponent) mergeIntoAdditionalEndpoints(instance *authInstance, apiKey string, isFallback bool) error {
	d.additionalEndpointsMu.Lock()
	defer d.additionalEndpointsMu.Unlock()

	configKey := instance.additionalEndpointsConfigKey
	domain := instance.additionalEndpointDomain
	var updateErr error
	wrote := false
	applied := d.config.SetWithLock(configKey, pkgconfigmodel.SourceSecret, func(currentValue interface{}, _ pkgconfigmodel.Source) (interface{}, bool) {
		endpoints, err := cast.ToStringMapStringSliceE(currentValue)
		if err != nil {
			updateErr = fmt.Errorf("%w: invalid value at %s", errWritebackTargetChanged, configKey)
			return nil, false
		}
		merged := make(map[string][]string, len(endpoints))
		for k, v := range endpoints {
			merged[k] = append([]string{}, v...)
		}

		keys := merged[domain]

		matchIndex := findMapKey(instance, keys)
		if matchIndex == -1 {
			updateErr = fmt.Errorf("%w: previous value missing for %s", errWritebackTargetChanged, domain)
			return nil, false
		}
		keys[matchIndex] = apiKey
		merged[domain] = keys
		wrote = true
		return merged, true
	})

	if updateErr != nil {
		log.Warnf("Could not update delegated auth value for additional endpoint '%s' at '%s': %v", domain, configKey, updateErr)
		return updateErr
	}
	if wrote {
		// The key is in the secret layer even when a higher layer shadows it; track it so the next
		// write, or the value that surfaces once the higher layer goes away, still matches.
		instance.lastWrittenValue = apiKey
	}
	if !applied {
		return fmt.Errorf("%w: %s", errWritebackBlocked, configKey)
	}
	if isFallback {
		log.Infof("Using fallback API key for additional endpoint '%s' at '%s' (delegated auth unavailable), ending with: %s", domain, configKey, scrubber.HideKeyExceptLastChars(apiKey))
	} else {
		log.Infof("Updated additional endpoint '%s' with new delegated API key ending with: %s", domain, scrubber.HideKeyExceptLastChars(apiKey))
	}
	return nil
}

// mergeIntoAdditionalEndpointsList writes apiKey into the list-shape config at
// additionalEndpointsListConfigKey, replacing the entry matching lastWrittenValue.
// Locking and write source mirror mergeIntoAdditionalEndpoints.
func (d *delegatedAuthComponent) mergeIntoAdditionalEndpointsList(instance *authInstance, apiKey string, isFallback bool) error {
	d.additionalEndpointsMu.Lock()
	defer d.additionalEndpointsMu.Unlock()

	configKey := instance.additionalEndpointsListConfigKey

	var updateErr error
	wrote := false
	applied := d.config.SetWithLock(configKey, pkgconfigmodel.SourceSecret, func(currentValue interface{}, _ pkgconfigmodel.Source) (interface{}, bool) {
		entries, ok := common.NormalizeListShapeEntries(currentValue)
		if !ok {
			updateErr = fmt.Errorf("%w: invalid value at %s", errWritebackTargetChanged, configKey)
			return nil, false
		}
		merged := make([]any, len(entries))
		copy(merged, entries)

		matchIndex, apiKeyField := findListEntry(instance, entries)
		if matchIndex == -1 {
			updateErr = fmt.Errorf("%w: previous value missing at %s", errWritebackTargetChanged, configKey)
			return nil, false
		}
		matchedEntry := entries[matchIndex].(map[string]any)
		newEntry := make(map[string]any, len(matchedEntry))
		maps.Copy(newEntry, matchedEntry)
		newEntry[apiKeyField] = apiKey
		merged[matchIndex] = newEntry
		wrote = true
		return merged, true
	})
	if updateErr != nil {
		log.Warnf("Could not update delegated auth value in list-shape additional endpoints at '%s': %v", configKey, updateErr)
		return updateErr
	}
	if wrote {
		// See mergeIntoAdditionalEndpoints: a shadowed write still lands in the secret layer.
		instance.lastWrittenValue = apiKey
	}
	if !applied {
		return fmt.Errorf("%w: %s", errWritebackBlocked, configKey)
	}

	if isFallback {
		log.Infof("Using fallback API key for additional endpoint entry at '%s' (delegated auth unavailable), ending with: %s", configKey, scrubber.HideKeyExceptLastChars(apiKey))
	} else {
		log.Infof("Updated additional endpoint entry at '%s' with new delegated API key ending with: %s", configKey, scrubber.HideKeyExceptLastChars(apiKey))
	}
	return nil
}

// Status Provider implementation for delegated auth

// Name returns the name for status sorting
func (d *delegatedAuthComponent) Name() string {
	return "Delegated Auth"
}

// Section returns the section name for status grouping
func (d *delegatedAuthComponent) Section() string {
	return "delegatedauth"
}

// JSON populates the status stats map
func (d *delegatedAuthComponent) JSON(_ bool, stats map[string]interface{}) error {
	d.populateStatusInfo(stats)
	return nil
}

// Text renders the text status output
func (d *delegatedAuthComponent) Text(_ bool, buffer io.Writer) error {
	stats := make(map[string]interface{})
	d.populateStatusInfo(stats)
	return status.RenderText(templatesFS, "delegatedauth.tmpl", buffer, stats)
}

// HTML renders the HTML status output
func (d *delegatedAuthComponent) HTML(_ bool, buffer io.Writer) error {
	stats := make(map[string]interface{})
	d.populateStatusInfo(stats)
	return status.RenderHTML(templatesFS, "delegatedauthHTML.tmpl", buffer, stats)
}

// populateStatusInfo gathers the current status information for delegated auth
func (d *delegatedAuthComponent) populateStatusInfo(stats map[string]interface{}) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	// Check if delegated auth is enabled, recovering from startup failure, or misconfigured.
	enabled := len(d.instances) > 0 || len(d.startupRecoveries) > 0 || len(d.rejected) > 0
	stats["enabled"] = enabled

	if !enabled {
		// Distinguish "configured but could not start" from "never configured".
		if d.disabledReason != "" {
			stats["disabledReason"] = d.disabledReason
		}
		return
	}

	// Add resolved provider information
	if d.initialized {
		stats["provider"] = d.resolvedProvider
		// Add provider-specific details
		if awsConfig, ok := d.providerConfig.(*cloudauthconfig.AWSProviderConfig); ok && awsConfig.Region != "" {
			stats["awsRegion"] = awsConfig.Region
		}
	}

	// Add information about each configured instance
	instances := make(map[string]map[string]interface{})
	for key, instance := range d.instances {
		instanceInfo := make(map[string]interface{})
		if instance.providerName != "" {
			instanceInfo["Provider"] = instance.providerName
		}
		if instance.providerRegion != "" {
			instanceInfo["AWSRegion"] = instance.providerRegion
		}

		// Status
		if instance.apiKey != nil && !instance.writebackPending {
			instanceInfo["Status"] = "Active"
		} else {
			instanceInfo["Status"] = "Pending"
		}

		// Refresh interval
		instanceInfo["RefreshInterval"] = instance.refreshInterval.String()

		// Refresh timestamps.
		if !instance.lastRefresh.IsZero() {
			instanceInfo["LastRefresh"] = instance.lastRefresh.Format(time.RFC3339)
		}
		if !instance.nextRefresh.IsZero() {
			instanceInfo["NextRefresh"] = instance.nextRefresh.Format(time.RFC3339)
		}

		// Credential source, reported for failed attempts too.
		if reporter, ok := instance.provider.(common.CredentialSourceReporter); ok {
			if source := reporter.LastCredentialSource(); source != "" {
				instanceInfo["CredentialSource"] = source
			}
		}

		// Additional endpoint domain, if this instance manages a dual-shipping key
		if instance.additionalEndpointDomain != "" {
			instanceInfo["AdditionalEndpointDomain"] = instance.additionalEndpointDomain
		}

		// Error info for consecutive failures.
		if instance.consecutiveFailures > 0 {
			if instance.lastError != nil {
				instanceInfo["Error"] = fmt.Sprintf("%d consecutive failures, last error: %v", instance.consecutiveFailures, instance.lastError)
			} else {
				instanceInfo["Error"] = fmt.Sprintf("%d consecutive failures", instance.consecutiveFailures)
			}
		}

		instances[key] = instanceInfo
	}
	for key, recovery := range d.startupRecoveries {
		instanceInfo := instances[key]
		if instanceInfo == nil {
			instanceInfo = make(map[string]interface{})
		}
		instanceInfo["Status"] = "Recovering"
		if !recovery.nextRetry.IsZero() {
			instanceInfo["NextRetry"] = recovery.nextRetry.Format(time.RFC3339)
		}
		if recovery.lastError != nil {
			instanceInfo["Error"] = fmt.Sprintf("%d consecutive startup failures, last error: %v",
				recovery.consecutiveFailures, recovery.lastError)
		}
		instances[key] = instanceInfo
	}
	for key, reason := range d.rejected {
		// An instance registered before a config merge broke its settings is still the one running.
		if instances[key] == nil {
			instances[key] = map[string]interface{}{"Status": "Invalid configuration", "Error": reason.Error()}
		}
	}
	stats["instances"] = instances
}
