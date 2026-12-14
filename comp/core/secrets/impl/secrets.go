// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package secretsimpl implements for the secrets component interface
package secretsimpl

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	stdmaps "maps"
	"math/rand"
	"net/http"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/benbjohnson/clock"
	yaml "go.yaml.in/yaml/v3"

	api "github.com/DataDog/datadog-agent/comp/api/api/def"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	"github.com/DataDog/datadog-agent/comp/core/secrets/utils"
	"github.com/DataDog/datadog-agent/comp/core/status"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	template "github.com/DataDog/datadog-agent/pkg/template/text"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
	"github.com/DataDog/datadog-agent/pkg/util/filesystem"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/scrubber"
)

const auditFileBasename = "secret-audit-file.json"

var newClock = clock.New

//go:embed status_templates
var templatesFS embed.FS

// this is overridden by tests when needed
var checkRightsFunc = filesystem.CheckRights

// Provides list the provided interfaces from the secrets Component
type Provides struct {
	Comp            secrets.Component
	FlareProvider   flaretypes.Provider
	InfoEndpoint    api.AgentEndpointProvider
	RefreshEndpoint api.AgentEndpointProvider
	StatusProvider  status.InformationProvider
}

// Requires list the required object to initializes the secrets Component
type Requires struct {
	Telemetry telemetry.Component
}

type secretContext struct {
	// origin is the configuration name where a handle was found
	origin string
	// path is the key associated with the secret in the YAML configuration,
	// represented as a list of field names
	// Example: in this yaml: '{"service": {"token": "ENC[my_token]"}}', ['service', 'token'] is the path and 'my_token' is the handle.
	path []string
}

type handleToContext map[string][]secretContext

type secretResolver struct {
	lock  sync.Mutex
	cache map[string]string
	clk   clock.Clock

	// list of handles and where they were found
	origin handleToContext
	// originNames maps an origin to its readable name (ex: the integration name)
	originNames map[string]string

	// resolvedSecretValues is an append-only set of all secret values ever returned by the backend.
	// old values are retained for IsValueFromSecret lookups.
	resolvedSecretValues map[string]struct{}

	// secretBackendMethod is set by Configure to the active secret method
	// ("secret_backend_command", "secret_backend_type", or "multi_secret_backends").
	// Empty means no backend is configured; Resolve exits early in that case.
	secretBackendMethod             string
	backendType                     string
	backendConfig                   map[string]interface{}
	multiBackends                   map[string]secrets.SecretBackendConfig
	backendCommand                  string
	backendArguments                []string
	backendTimeout                  int
	commandAllowGroupExec           bool
	embeddedBackendPermissiveRights bool
	removeTrailingLinebreak         bool
	// responseMaxSize defines max size of the JSON output from a secrets reader backend
	responseMaxSize int
	// refresh secrets at a regular interval
	refreshInterval        time.Duration
	refreshIntervalScatter bool
	scatterDuration        time.Duration
	// filename to write audit records to
	auditFilename    string
	auditFileMaxSize int
	auditRotRecs     *rotatingNDRecords
	// subscriptions want to be notified about changes to the secrets
	subscriptions []secrets.SecretChangeCallback

	// can be overridden for testing purposes
	commandHookFunc func(string) ([]byte, error)
	versionHookFunc func() (string, error)
	fetchHookFunc   func([]string) (map[string]string, error)
	scrubHookFunc   func([]string)

	// secret access limitation on k8s.
	scopeIntegrationToNamespace bool
	allowedNamespace            []string
	imageToHandle               map[string][]string

	unresolvedSecrets map[string]struct{}

	// Telemetry
	tlmSecretBackendElapsed telemetry.Gauge
	tlmSecretUnmarshalError telemetry.Counter
	tlmSecretResolveError   telemetry.Counter

	// Secret refresh throttling
	apiKeyFailureRefreshInterval time.Duration
	lastThrottledRefresh         time.Time

	refreshTrigger chan struct{}
}

var _ secrets.Component = (*secretResolver)(nil)

func newEnabledSecretResolver(telemetry telemetry.Component) *secretResolver {
	return &secretResolver{
		cache:                   make(map[string]string),
		origin:                  make(handleToContext),
		originNames:             make(map[string]string),
		resolvedSecretValues:    make(map[string]struct{}),
		tlmSecretBackendElapsed: telemetry.NewGauge("secret_backend", "elapsed_ms", []string{"command", "exit_code"}, "Elapsed time of secret backend invocation"),
		tlmSecretUnmarshalError: telemetry.NewCounter("secret_backend", "unmarshal_errors_count", []string{}, "Count of errors when unmarshalling the output of the secret binary"),
		tlmSecretResolveError:   telemetry.NewCounter("secret_backend", "resolve_errors_count", []string{"error_kind", "handle"}, "Count of errors when resolving a secret"),
		clk:                     newClock(),
		unresolvedSecrets:       make(map[string]struct{}),
		refreshTrigger:          make(chan struct{}, 1),
		secretBackendMethod:     "secret_backend_command",
	}
}

// NewEnabledResolver creates a new secrets resolver that uses the real secrets
// backend without the FX dependency graph. The telemetry component is used only
// for internal metrics; pass noopsimpl.GetCompatComponent() when Prometheus
// metrics are not needed (e.g. for one-shot config resolution before FX starts).
func NewEnabledResolver(t telemetry.Component) secrets.Component {
	return newEnabledSecretResolver(t)
}

// NewComponent returns the implementation for the secrets component
func NewComponent(deps Requires) Provides {
	resolver := newEnabledSecretResolver(deps.Telemetry)
	return Provides{
		Comp:            resolver,
		FlareProvider:   flaretypes.NewProvider(resolver.fillFlare),
		InfoEndpoint:    api.NewAgentEndpointProvider(resolver.writeDebugInfo, "/secrets", "GET"),
		RefreshEndpoint: api.NewAgentEndpointProvider(resolver.handleRefresh, "/secret/refresh", "GET"),
		StatusProvider:  status.NewInformationProvider(resolver),
	}
}

// Name returns the name of the component for status reporting
func (r *secretResolver) Name() string {
	return "Secrets"
}

// Section returns the section name for status reporting
func (r *secretResolver) Section() string {
	return "secrets"
}

// JSON populates the status map
func (r *secretResolver) JSON(_ bool, stats map[string]interface{}) error {
	r.getDebugInfo(stats, false)
	return nil
}

// Text renders the text output
func (r *secretResolver) Text(_ bool, buffer io.Writer) error {
	stats := make(map[string]interface{})
	return status.RenderText(templatesFS, "info.tmpl", buffer, r.getDebugInfo(stats, false))
}

// HTML renders the HTML output
func (r *secretResolver) HTML(_ bool, buffer io.Writer) error {
	stats := make(map[string]interface{})
	return status.RenderHTML(templatesFS, "infoHTML.tmpl", buffer, r.getDebugInfo(stats, false))
}

// fillFlare add secrets information to flares
func (r *secretResolver) fillFlare(_ context.Context, fb flaretypes.FlareBuilder) error {
	var buffer bytes.Buffer
	stats := make(map[string]interface{})
	err := status.RenderText(templatesFS, "info.tmpl", &buffer, r.getDebugInfo(stats, true))
	if err != nil {
		return fmt.Errorf("error rendering secrets debug info: %w", err)
	}
	fb.AddFile("secrets.log", buffer.Bytes())
	fb.CopyFile(r.auditFilename)
	return nil
}

func (r *secretResolver) writeDebugInfo(w http.ResponseWriter, _ *http.Request) {
	stats := make(map[string]interface{})
	err := status.RenderText(templatesFS, "info.tmpl", w, r.getDebugInfo(stats, true))
	if err != nil {
		// bad request
		setJSONError(w, err, 400)
		return
	}
}

func (r *secretResolver) handleRefresh(w http.ResponseWriter, _ *http.Request) {
	result, err := r.RefreshNow()
	if err != nil {
		log.Infof("could not refresh secrets: %s", err)
		setJSONError(w, err, 500)
		return
	}
	w.Write([]byte(result))
}

// setJSONError writes a server error as JSON with the correct http error code
// NOTE: this is copied from comp/api/api/utils to avoid requiring that to be a go module
func setJSONError(w http.ResponseWriter, err error, errorCode int) {
	w.Header().Set("Content-Type", "application/json")
	body, _ := json.Marshal(map[string]string{"error": err.Error()})
	http.Error(w, string(body), errorCode)
}

// assocate with the handle itself the origin (filename or hash) and path where the handle appears
func (r *secretResolver) registerSecretOrigin(handle string, origin string, path []string) {
	for _, info := range r.origin[handle] {
		if info.origin == origin && slices.Equal(info.path, path) {
			// The secret was used twice in the same configuration under the same key: nothing to do
			return
		}
	}

	if len(path) != 0 {
		lastElem := path[len(path)-1:]
		// work around a bug in the scrubber: if the last element looks like an
		// index into a slice, remove it and use the element before
		if _, err := strconv.Atoi(lastElem[0]); err == nil && len(path) >= 2 {
			lastElem = path[len(path)-2 : len(path)-1]
		}
		if r.scrubHookFunc != nil {
			// hook used only for tests
			r.scrubHookFunc(lastElem)
		} else {
			scrubber.AddStrippedKeys(lastElem)
		}
	}

	// clone the path to take ownership of it, otherwise callers may
	// modify the original object and corrupt data in the origin map
	path = slices.Clone(path)

	r.origin[handle] = append(
		r.origin[handle],
		secretContext{
			origin: origin,
			path:   path,
		})
}

// Configure initializes the executable command and other options of the secrets component
func (r *secretResolver) Configure(params secrets.ConfigParams) {
	r.backendType = params.Type
	r.backendConfig = params.Config
	r.backendCommand = params.Command
	if len(params.MultiBackends) > 0 {
		r.multiBackends = make(map[string]secrets.SecretBackendConfig, len(params.MultiBackends))
		for k, v := range params.MultiBackends {
			r.multiBackends[strings.ToLower(k)] = v
		}
	} else {
		r.multiBackends = params.MultiBackends
	}

	r.embeddedBackendPermissiveRights = false

	var activeMethod string
	var ignoredMethods []string
	r.secretBackendMethod = ""
	if r.backendCommand != "" {
		activeMethod = "secret_backend_command"
		if r.backendType != "" {
			ignoredMethods = append(ignoredMethods, "secret_backend_type")
		}
		if len(r.multiBackends) > 0 {
			ignoredMethods = append(ignoredMethods, "multi_secret_backends")
		}
		r.backendType = ""
		r.multiBackends = nil
	} else if r.backendType != "" {
		activeMethod = "secret_backend_type"
		if len(r.multiBackends) > 0 {
			ignoredMethods = append(ignoredMethods, "multi_secret_backends")
		}
		r.multiBackends = nil
	} else if len(r.multiBackends) > 0 {
		activeMethod = "multi_secret_backends"
	}
	r.secretBackendMethod = activeMethod
	if len(ignoredMethods) > 0 {
		log.Warnf("%s takes precedence over %s. Remove %s from datadog.yaml to switch. Docs: %s", activeMethod, strings.Join(ignoredMethods, " and "), activeMethod, secretsManagementDocsURL)
	}
	// use the embedded connector if a native backend is configured and no explicit command is set
	if activeMethod != "" && activeMethod != "secret_backend_command" {
		if runtime.GOOS == "windows" {
			r.backendCommand = filepath.Join(
				defaultpaths.GetEmbeddedBinPath(),
				"secret-generic-connector.exe",
			)
		} else if flavor.GetFlavor() == flavor.ClusterAgent {
			// The cluster-agent image isn't built via omnibus and has no "embedded/"
			// tree; the connector ships next to the binary under GetInstallPath()/bin.
			r.backendCommand = filepath.Join(defaultpaths.GetInstallPath(), "bin", "secret-generic-connector")
		} else {
			r.backendCommand = filepath.Join(
				defaultpaths.GetEmbeddedBinPath(),
				"secret-generic-connector",
			)
		}
		r.embeddedBackendPermissiveRights = true
	}
	r.backendArguments = params.Arguments
	r.backendTimeout = params.Timeout
	r.responseMaxSize = params.MaxSize

	r.refreshInterval = time.Duration(params.RefreshInterval) * time.Second
	r.refreshIntervalScatter = params.RefreshIntervalScatter

	r.commandAllowGroupExec = params.GroupExecPerm
	r.removeTrailingLinebreak = params.RemoveLinebreak
	if r.commandAllowGroupExec && !env.IsContainerized() {
		log.Warn("Agent configuration relax permissions constraint on the secret backend cmd, Group can read and exec")
	}
	r.auditFilename = filepath.Join(params.RunPath, auditFileBasename)
	r.auditFileMaxSize = params.AuditFileMaxSize

	r.scopeIntegrationToNamespace = params.ScopeIntegrationToNamespace
	r.allowedNamespace = params.AllowedNamespace
	r.imageToHandle = params.ImageToHandle

	r.apiKeyFailureRefreshInterval = time.Duration(params.APIKeyFailureRefreshInterval) * time.Minute

	// If either timed interval refresh, or invalid key refresh, are set then we need a goroutine
	if r.refreshInterval != 0 || r.apiKeyFailureRefreshInterval != 0 {
		log.Debug("Secrets refresh routine starting...")
		r.startRefreshRoutine(nil)
	} else {
		log.Debug("Secrets does not need refresh routine")
	}
}

func (r *secretResolver) setupRefreshInterval(rd *rand.Rand) *clock.Ticker {
	if r.refreshInterval <= 0 {
		log.Debug("Secrets refresh using no-op clock")
		// We need to return an actual Ticker object with a channel, so that the select block
		// below has something to query. However, we don't want to produce any actual ticks.
		// This pattern basically builds a no-op clock by setting a huge time delay of 1 year
		// and then calling Stop to prevent ticks from being produced.
		noopClock := clock.NewMock()
		neverTicker := noopClock.Ticker(time.Hour * 24 * 365)
		neverTicker.Stop()
		return neverTicker
	}

	if r.refreshIntervalScatter {
		var int63 int64
		if rd == nil {
			int63 = rand.Int63n(int64(r.refreshInterval))
		} else {
			int63 = rd.Int63n(int64(r.refreshInterval))
		}
		// Scatter when the refresh happens within the interval, with a minimum of 1 second
		r.scatterDuration = time.Duration(int63) + time.Second
		log.Debugf("Secrets refresh using scatter, first refresh will be in %d seconds", r.scatterDuration)
	} else {
		r.scatterDuration = r.refreshInterval
		log.Debugf("Secrets refresh not using scatter, refresh in %d seconds", r.scatterDuration)
	}

	return r.clk.Ticker(r.scatterDuration)
}

func (r *secretResolver) startRefreshRoutine(rd *rand.Rand) {
	refreshTicker := r.setupRefreshInterval(rd)

	go func() {
		for {
			select {
			case <-refreshTicker.C:
				log.Debug("Secrets refresh got tick, performing now")

				// scheduled refresh
				if _, err := r.performRefresh(); err != nil {
					log.Infof("Error with refreshing secrets: %s", err)
				}
				// we want to reset the refresh interval to the refreshInterval after the refreshing in case a scattered first refresh interval was configured
				// this is safe to do repeatedly, as the interval will always stay the same after being Reset
				refreshTicker.Reset(r.refreshInterval)
			// triggered refresh
			case <-r.refreshTrigger:
				log.Debug("Secrets refresh got async request")
				// disabled
				if r.apiKeyFailureRefreshInterval == 0 {
					log.Debug("Secrets refresh async request: disabled")
					continue
				}
				// throttle if last refresh was less than apiKeyFailureRefreshInterval ago
				if time.Since(r.lastThrottledRefresh) < r.apiKeyFailureRefreshInterval {
					log.Debug("Secrets refresh async request: throttled")
					continue
				}
				log.Debug("Secrets refresh async request, performing now")
				r.lastThrottledRefresh = time.Now()
				// throttled refresh
				if result, err := r.performRefresh(); err != nil {
					log.Debugf("Secret refresh after invalid API key failed: %v", err)
				} else if result != "" {
					log.Infof("Secret refresh after invalid API key completed")
				}
			}
		}
	}()
}

// SubscribeToChanges adds this callback to the list that get notified when secrets are resolved or refreshed
func (r *secretResolver) SubscribeToChanges(cb secrets.SecretChangeCallback) {
	r.lock.Lock()
	defer r.lock.Unlock()

	r.subscriptions = append(r.subscriptions, cb)
}

// shouldResolvedSecret limit which secrets can be access by which containers when running on k8s.
//
// We enforce 3 type of limitation (each giving different level of control to the user). These limitations
// are active when using either:
// `k8s_secret@namespace/secret-name/key`
// `namespace/secret-name;key` (for secret-generic-connector)
//
// The levels are:
// - secret_scope_integration_to_their_k8s_namespace: containers can only access secret from their own namespace
// - secret_allowed_k8s_namespace: containers can only access secrets from a set of namespaces
// - secret_image_to_handle: user provided mapping specifying which image can access which secrets
func (r *secretResolver) shouldResolvedSecret(handle string, origin string, imageName string, kubeNamespace string) bool {
	var secretNamespace string

	// When multi_secret_backends is in use and the backend for this handle is
	// k8s.secrets, strip the "backendID;" prefix before parsing the Kubernetes
	// namespace so "prodk8s;ns/secret;key" extracts "ns", not "prodk8s;ns/secret".
	// For other backend types (yaml, json, …) the prefix is left intact so the
	// k8s-format patterns below do not match erroneously.
	secretKey := handle
	if r.multiBackends != nil {
		backendID, key := splitSecretHandle(handle)
		if backend, ok := r.multiBackends[backendID]; ok && backend.Type == "k8s.secrets" {
			secretKey = key
		}
	}

	// format: k8s_secret@namespace/secret-name/key
	if secretName, found := strings.CutPrefix(secretKey, "k8s_secret@"); found && kubeNamespace != "" {
		secretNamespace = strings.Split(secretName, "/")[0]
	}

	// format: namespace/secret-name;key
	if secretNamespace == "" && kubeNamespace != "" {
		if parts := strings.SplitN(secretKey, ";", 2); len(parts) == 2 {
			secretNamespace = strings.SplitN(parts[0], "/", 2)[0]
		}
	}

	// apply restrictions if namespace was extracted from either format
	if secretNamespace != "" && kubeNamespace != "" {
		if r.scopeIntegrationToNamespace && kubeNamespace != secretNamespace {
			msg := fmt.Sprintf("'%s' from integration '%s': image '%s' from k8s namespace '%s' can't access secrets from other namespaces as per 'secret_scope_integration_to_their_k8s_namespace'",
				handle, origin, imageName, kubeNamespace)
			log.Warnf("secret not resolved: %s", msg)
			r.unresolvedSecrets[msg] = struct{}{}
			return false
		}

		if len(r.allowedNamespace) != 0 && !slices.Contains(r.allowedNamespace, secretNamespace) {
			msg := fmt.Sprintf("'%s' from integration '%s': image '%s' from k8s namespace '%s' can't access secrets from namespace '%s' as per 'secret_allowed_k8s_namespace'",
				handle, origin, imageName, kubeNamespace, secretNamespace)
			log.Warnf("secret not resolved: %s", msg)
			r.unresolvedSecrets[msg] = struct{}{}
			return false
		}
	}

	if len(r.imageToHandle) > 0 && imageName != "" {
		if allowedSecrets, found := r.imageToHandle[imageName]; !found || !slices.Contains(allowedSecrets, handle) {
			msg := fmt.Sprintf("'%s' from integration '%s': image '%s' can't access it as per 'secret_image_to_handle'",
				handle, origin, imageName)
			log.Warnf("secret not resolved: %s", msg)
			r.unresolvedSecrets[msg] = struct{}{}
			return false
		}
	}

	return true
}

func (r *secretResolver) registerError(origin string, err error) {
	// Unwrap per-handle errors from errors.Join so each appears as its own
	// bullet in the 'agent secret' status output.
	type multiErr interface{ Unwrap() []error }

	msg := []string{}
	if joined, ok := err.(multiErr); ok {
		for _, e := range joined.Unwrap() {
			msg = append(msg, fmt.Sprintf("'%s' %s", origin, e))
		}
	} else {
		msg = append(msg, fmt.Sprintf("from '%s': %s", origin, err))
	}

	for _, m := range msg {
		if _, ok := r.unresolvedSecrets[m]; !ok {
			r.unresolvedSecrets[m] = struct{}{}
			log.Error(m)
		}
		log.Flush()
	}
}

// Resolve replaces all encoded secrets in data by executing "secret_backend_command" once if all secrets aren't
// present in the cache.
func (r *secretResolver) Resolve(data []byte, origin string, imageName string, kubeNamespace string, notify bool) ([]byte, error) {
	r.lock.Lock()
	defer r.lock.Unlock()

	if data == nil || r.secretBackendMethod == "" {
		return data, nil
	}

	var config interface{}
	err := yaml.Unmarshal(data, &config)
	if err != nil {
		return nil, fmt.Errorf("could not Unmarshal config: %s", err)
	}

	// First we collect all new handles in the config
	newHandles := []string{}
	foundSecrets := map[string]struct{}{}

	w := &utils.Walker{
		Resolver: func(path []string, value string) (string, error) {
			if ok, handle := utils.IsEnc(value); ok {
				if !r.shouldResolvedSecret(handle, origin, imageName, kubeNamespace) {
					return value, nil
				}
				// Track the origin before resolving the handle so periodic refreshes
				// can retry handles that have never been successfully fetched.
				r.registerSecretOrigin(handle, origin, path)

				// Check if we already know this secret
				if secretValue, ok := r.cache[handle]; ok {
					log.Debugf("Secret '%s' was retrieved from cache", handle)

					if notify {
						for _, sub := range r.subscriptions {
							sub(handle, origin, path, value, secretValue)
						}
					}
					foundSecrets[handle] = struct{}{}
					return secretValue, nil
				}
				// only add handle to newHandles list if it wasn't seen yet
				if _, ok := foundSecrets[handle]; !ok {
					newHandles = append(newHandles, handle)
				}
				foundSecrets[handle] = struct{}{}
				return value, nil
			}
			return value, nil
		},
	}

	if err := w.Walk(&config); err != nil {
		return nil, err
	}

	// the configuration does not contain any secrets
	if len(foundSecrets) == 0 {
		return data, nil
	}

	// check if any new secrets need to be fetch
	var resolveErr error
	if len(newHandles) != 0 {
		var secretResponse map[string]string
		var fetchErr error
		if r.fetchHookFunc != nil {
			secretResponse, fetchErr = r.fetchHookFunc(newHandles)
		} else {
			secretResponse, fetchErr = r.fetchSecret(newHandles)
		}
		if fetchErr != nil {
			r.registerError(origin, fetchErr)
			resolveErr = errors.New("could not resolve secret handle(s), see 'agent secret' for details")
		}

		w.Resolver = func(_ []string, value string) (string, error) {
			if ok, handle := utils.IsEnc(value); ok {
				if !r.shouldResolvedSecret(handle, origin, imageName, kubeNamespace) {
					return value, nil
				}

				if secretValue, ok := secretResponse[handle]; ok {
					log.Debugf("Secret '%s' was successfully resolved", handle)
					return secretValue, nil
				}

				// Handle failed to resolve — leave the ENC[] value as-is so that
				// successfully resolved handles in the same config are still substituted.
				return value, nil
			}
			return value, nil
		}

		// Replace all newly resolved secrets in the config
		if err := w.Walk(&config); err != nil {
			return nil, err
		}

		// for Resolving secrets, always send notifications
		r.processSecretResponse(secretResponse, false, notify)
	}

	finalConfig, err := yaml.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("could not Marshal config after replacing encrypted secrets: %s", err)
	}
	return finalConfig, resolveErr
}

// Secret Refresh Notifications
// =============================
// Integrations: Notify for ALL secret changes (they can restart independently)
// Agent configs: Notify ONLY for secrets in allowListPaths (only certain settings support live refresh)
//
// Why the difference? Integrations can restart to apply any secret change. The Agent cannot
// partially restart, so we only notify for settings the code can update in-memory (currently
// API/APP keys and PAR credential values).
//
// To be noted: we send one notification per secret+origin unique pair.
var (
	// A list of origin for which we check the allowListPaths. Any origin different from the following list will
	// create notifications.
	allowListOrigin = []string{
		"datadog.yaml",
		"system-probe.yaml",
		"security-agent.yaml",
	}
	// allowListPaths restricts what config settings may be updated. A name without
	// dots allows refresh when it matches any component of the setting's path.
	//
	// For example, allowing "additional_endpoints" will trigger notifications for:
	//   - "additional_endpoints"
	//   - "logs_config.additional_endpoints"
	//   - "logs_config.additional_endpoints.url"
	//   - ...
	//
	// Dot-separated patterns match the complete path; "*" matches one path
	// component, including map keys containing dots or slashes.
	//
	// NOTE: Related feature to `AuthorizedConfigPathsCore` in `comp/api/api/def/component.go`
	allowListPaths = []string{
		"api_key",
		"app_key",
		"additional_endpoints",
		"orchestrator_additional_endpoints",
		"profiling_additional_endpoints",
		"debugger_additional_endpoints",
		"debugger_diagnostics_additional_endpoints",
		"symdb_additional_endpoints",
		"private_action_runner.credentials.values.*.value",
	}
)

func secretMatchesAllowlist(secretCtx secretContext) bool {
	// We allow refresh for all secrets found in integrations (ie: not datadog.yaml)
	// We currently only resolve secrets from datadog.yaml. We still check for system-probe.yaml since at some point
	// it will support secret too.
	if !slices.Contains(allowListOrigin, secretCtx.origin) {
		return true
	}

	for _, allowedKey := range allowListPaths {
		if !strings.Contains(allowedKey, ".") {
			if slices.Contains(secretCtx.path, allowedKey) {
				return true
			}
			continue
		}
		if slices.EqualFunc(strings.Split(allowedKey, "."), secretCtx.path, func(pattern, element string) bool {
			return pattern == "*" || pattern == element
		}) {
			return true
		}
	}
	return false
}

// matchesAllowlist returns whether the handle is allowed, by matching all setting paths that
// handle appears at against the allowlist
func (r *secretResolver) matchesAllowlist(handle string) bool {
	return slices.ContainsFunc(r.origin[handle], secretMatchesAllowlist)
}

// for all secrets returned by the backend command, notify subscribers (if allowlist lets them),
// and return the handles that have received new values compared to what was in the cache,
// and where those handles appear
func (r *secretResolver) processSecretResponse(secretResponse map[string]string, useAllowlist bool, notify bool) secretRefreshInfo {
	var handleInfoList []handleInfo

	// notify subscriptions about the changes to secrets
	for handle, secretValue := range secretResponse {
		oldValue := r.cache[handle]
		// if value hasn't changed, don't send notifications
		if oldValue == secretValue {
			continue
		}

		if useAllowlist && !r.matchesAllowlist(handle) {
			continue
		}

		log.Debugf("Secret %s has changed", handle)

		places := make([]handlePlace, 0, len(r.origin[handle]))
		for _, secretCtx := range r.origin[handle] {
			if notify {
				for _, sub := range r.subscriptions {
					if useAllowlist && !secretMatchesAllowlist(secretCtx) {
						// only update setting paths that match the allowlist
						continue
					}
					// notify subscribers that secret has changed
					sub(handle, secretCtx.origin, secretCtx.path, oldValue, secretValue)
				}
			}
			secretPath := strings.Join(secretCtx.path, "/")
			places = append(places, handlePlace{Context: secretCtx.origin, Path: secretPath})
		}
		handleInfoList = append(handleInfoList, handleInfo{Name: handle, Places: places})
	}
	// add results to the cache
	stdmaps.Copy(r.cache, secretResponse)
	// track all resolved values in an append-only set for IsValueFromSecret lookups
	for _, secretValue := range secretResponse {
		r.resolvedSecretValues[secretValue] = struct{}{}
	}
	// return info about the handles sorted by their name
	sort.Slice(handleInfoList, func(i, j int) bool {
		return handleInfoList[i].Name < handleInfoList[j].Name
	})
	return secretRefreshInfo{Handles: handleInfoList}
}

// Refresh schedules a throttled asynchronous secret refresh. Returns true if the
// secret refresh mechanism is enabled (backend configured and refresh interval set).
func (r *secretResolver) Refresh() bool {
	if r.apiKeyFailureRefreshInterval == 0 || r.backendCommand == "" {
		return false
	}
	// non-blocking send, max 1 at a time, others dropped
	select {
	case r.refreshTrigger <- struct{}{}:
	default:
	}
	return true
}

// RefreshNow performs an immediate blocking secret refresh and returns an informative message suitable for user display.
func (r *secretResolver) RefreshNow() (string, error) {
	return r.performRefresh()
}

// IsValueFromSecret returns true if the given value was ever resolved from a secret handle.
func (r *secretResolver) IsValueFromSecret(value string) bool {
	r.lock.Lock()
	defer r.lock.Unlock()
	_, ok := r.resolvedSecretValues[value]
	return ok
}

// SetOriginName associates an origin with a readable name for it (ex: the integration name)
func (r *secretResolver) SetOriginName(origin string, name string) {
	r.lock.Lock()
	defer r.lock.Unlock()

	r.originNames[origin] = name
}

// RemoveOrigin removes a origin from the cache
func (r *secretResolver) RemoveOrigin(origin string) {
	r.lock.Lock()
	defer r.lock.Unlock()

	delete(r.originNames, origin)

	for handle, origins := range r.origin {
		newList := []secretContext{}
		for _, item := range origins {
			if item.origin != origin {
				newList = append(newList, item)
			}
		}
		if len(newList) == 0 {
			delete(r.origin, handle)
		} else {
			r.origin[handle] = newList
		}
	}
}

// mainConfigOrigin is the origin of secrets found in the main Agent configuration
const coreAgentConfig = "datadog.yaml"

// GetPathsAndHandles returns the sanitized setting path and handle of every place a secret appears in the configuration
func (r *secretResolver) GetPathsAndHandles() ([]string, []string) {
	r.lock.Lock()
	defer r.lock.Unlock()

	type pathAndHandle struct {
		originName string
		path       []string
		handle     string
	}

	entries := []pathAndHandle{}
	for handle, contexts := range r.origin {
		for _, secretCtx := range contexts {
			// origins not registered through SetOriginName, such as the main configuration, are reported as is
			originName, found := r.originNames[secretCtx.origin]
			if !found {
				originName = secretCtx.origin
			}
			entries = append(entries, pathAndHandle{originName: originName, path: secretCtx.path, handle: handle})
		}
	}

	// sort for a deterministic output
	// NOTE: entries from datadog.yaml come first, followed by other origins sorted by name
	// NOTE: numeric indexes are compared numerically (example: "list.2" precedes "list.10")
	slices.SortStableFunc(entries, func(a, b pathAndHandle) int {
		if a.originName != b.originName {
			if a.originName == coreAgentConfig {
				return -1
			}
			if b.originName == coreAgentConfig {
				return 1
			}
			return strings.Compare(a.originName, b.originName)
		}
		for i := 0; i < len(a.path) && i < len(b.path); i++ {
			if a.path[i] == b.path[i] {
				continue
			}
			idxA, errA := strconv.Atoi(a.path[i])
			idxB, errB := strconv.Atoi(b.path[i])
			if errA == nil && errB == nil {
				return idxA - idxB
			}
			return strings.Compare(a.path[i], b.path[i])
		}
		if len(a.path) != len(b.path) {
			return len(a.path) - len(b.path)
		}
		return strings.Compare(a.handle, b.handle)
	})

	paths := make([]string, 0, len(entries))
	handles := make([]string, 0, len(entries))
	for _, entry := range entries {
		parts := slices.Clone(entry.path)
		for i := range parts {
			parts[i], _ = scrubber.ScrubString(parts[i])
		}
		path := strings.Join(parts, ".")
		// omit the datadog.yaml origin
		// other origins are integrations, prefixed by the name given to SetOriginName
		if entry.originName != coreAgentConfig {
			path = entry.originName + ":" + path
		}
		paths = append(paths, path)
		handles = append(handles, entry.handle)
	}
	return paths, handles
}

// GetHashValues returns the SHA-256 hash (hex encoded) of the cached secret value for each given handle. Handles
// without a value in the cache are omitted from the result.
func (r *secretResolver) GetHashValues(handles []string) map[string]string {
	r.lock.Lock()
	defer r.lock.Unlock()

	hashes := make(map[string]string, len(handles))
	for _, handle := range handles {
		secretValue, ok := r.cache[handle]
		if !ok {
			continue
		}
		sum := sha256.Sum256([]byte(secretValue))
		hashes[handle] = hex.EncodeToString(sum[:])
	}
	return hashes
}

// performRefresh executes the actual secret refresh operation
func (r *secretResolver) performRefresh() (string, error) {
	r.lock.Lock()
	defer r.lock.Unlock()

	// Refresh every handle that still has an active origin. This includes
	// unresolved handles that have not been added to the cache yet.
	newHandles := slices.Collect(stdmaps.Keys(r.origin))
	filteredHandles := make([]string, 0, len(newHandles))
	for _, handle := range newHandles {
		if r.matchesAllowlist(handle) {
			filteredHandles = append(filteredHandles, handle)
		}
	}
	newHandles = filteredHandles
	if len(newHandles) == 0 {
		return "", nil
	}

	log.Infof("Refreshing secrets for %d handles", len(newHandles))

	var secretResponse map[string]string
	var refreshErr error
	if r.fetchHookFunc != nil {
		// hook used only for tests (old signature: single error applied to all handles)
		var err error
		secretResponse, err = r.fetchHookFunc(newHandles)
		if err != nil {
			return "", err
		}
	} else {
		// Don't return early on error — apply successfully fetched secrets before reporting it.
		secretResponse, refreshErr = r.fetchSecret(newHandles)
	}

	var auditRecordErr error
	// when Refreshing secrets, only update what the allowlist allows by passing `true`
	refreshResult := r.processSecretResponse(secretResponse, true, true)
	if len(refreshResult.Handles) > 0 {
		// add the results to the audit file, if any secrets have new values
		if err := r.addToAuditFile(secretResponse); err != nil {
			log.Error(err)
			auditRecordErr = err
		}
	}

	// render a report
	t := template.New("secret_refresh")
	t, err := t.Parse(secretRefreshTmpl)
	if err != nil {
		return "", err
	}
	b := new(strings.Builder)
	if err = t.Execute(b, refreshResult); err != nil {
		return "", err
	}
	result := b.String()

	if auditRecordErr != nil {
		return result, auditRecordErr
	}
	return result, refreshErr
}

type auditRecord struct {
	Handle string `json:"handle"`
	Value  string `json:"value,omitempty"`
}

// addToAuditFile adds records to the audit file based upon newly refreshed secrets
func (r *secretResolver) addToAuditFile(secretResponse map[string]string) error {
	if r.auditFilename == "" {
		return nil
	}
	if r.auditRotRecs == nil {
		r.auditRotRecs = newRotatingNDRecords(r.auditFilename, config{})
	}

	// iterate keys in deterministic order by sorting
	handles := make([]string, 0, len(secretResponse))
	for handle := range secretResponse {
		handles = append(handles, handle)
	}
	sort.Strings(handles)

	var newRows []auditRecord
	// add the newly refreshed secrets to the list of rows
	for _, handle := range handles {
		secretValue := secretResponse[handle]
		scrubbedValue := ""
		if isLikelyAPIOrAppKey(handle, secretValue, r.origin) {
			scrubbedValue = scrubber.HideKeyExceptLastChars(secretValue)
		}
		newRows = append(newRows, auditRecord{Handle: handle, Value: scrubbedValue})
	}

	return r.auditRotRecs.Add(time.Now().UTC(), newRows)
}

var apiKeyStringRegex = regexp.MustCompile(`^[[:xdigit:]]{32}(?:[[:xdigit]]{8})?$`)

// return whether the secret is likely an API key or App key based whether it is 32 or 40 hex
// characters, as well as the setting name where it is found in the config
func isLikelyAPIOrAppKey(handle, secretValue string, origin handleToContext) bool {
	if !apiKeyStringRegex.MatchString(secretValue) {
		return false
	}
	for _, secretCtx := range origin[handle] {
		lastElem := secretCtx.path[len(secretCtx.path)-1]
		if strings.HasSuffix(strings.ToLower(lastElem), "key") {
			return true
		}
	}
	return false
}

type secretRefreshInfo struct {
	Handles []handleInfo
}

type handleInfo struct {
	Name   string
	Places []handlePlace
}

type handlePlace struct {
	Context string
	Path    string
}

//go:embed status_templates/refresh.tmpl
var secretRefreshTmpl string

// getDebugInfo exposes debug informations about secrets to be included in a flare
func (r *secretResolver) getDebugInfo(stats map[string]interface{}, includeVersion bool) map[string]interface{} {
	if r.backendCommand == "" {
		stats["backendCommandSet"] = false
		stats["message"] = "No secret_backend_command set: secrets feature is not enabled"
		return stats
	}

	stats["backendCommandSet"] = true
	stats["executable"] = r.backendCommand
	stats["backendType"] = r.backendType
	stats["embeddedSecretBackend"] = r.embeddedBackendPermissiveRights
	if r.multiBackends != nil {
		names := make([]string, 0, len(r.multiBackends))
		for name := range r.multiBackends {
			names = append(names, name)
		}
		sort.Strings(names)
		stats["multiBackendNames"] = strings.Join(names, ", ")
	}

	// executableVersion: optional --version probe for status/flare.
	if includeVersion {
		if version, err := r.fetchSecretBackendVersion(); err == nil {
			stats["executableVersion"] = strings.TrimSpace(version)
		}
	}

	// Handle permissions
	permissions := "OK, the executable has the correct permissions"
	permissionsOK := true
	var permissionsError string

	if !r.embeddedBackendPermissiveRights {
		err := checkRightsFunc(r.backendCommand, r.commandAllowGroupExec)
		if err != nil {
			permissions = "error: the executable does not have the correct permissions"
			permissionsOK = false
			permissionsError = err.Error()
		}
	} else {
		permissions = "OK, native secret generic connector used"
	}

	stats["executablePermissions"] = permissions
	stats["executablePermissionsOK"] = permissionsOK

	if permissionsError != "" {
		stats["executablePermissionsError"] = permissionsError
	}

	// Skip permission details for embedded secret-generic-connector (templates hide that block too).
	if !r.embeddedBackendPermissiveRights {
		details, err := r.getExecutablePermissions()
		if err != nil {
			stats["executablePermissionsDetailsError"] = err.Error()
		} else {
			jsonDetails, _ := json.Marshal(details)
			var mapDetails map[string]interface{}
			_ = json.Unmarshal(jsonDetails, &mapDetails)
			stats["executablePermissionsDetails"] = mapDetails
		}
	}

	// Handle secrets handles
	handles := make(map[string][][]string)

	// Sort handles for consistent output
	orderedHandles := []string{}
	for handle := range r.origin {
		orderedHandles = append(orderedHandles, handle)
	}
	sort.Strings(orderedHandles)

	for _, handle := range orderedHandles {
		contexts := r.origin[handle]
		details := [][]string{}
		for _, context := range contexts {
			details = append(details, []string{context.origin, strings.Join(context.path, "/")})
		}
		handles[handle] = details
	}

	stats["handles"] = handles

	// Handle refresh interval information
	stats["refreshIntervalEnabled"] = r.refreshInterval > 0
	if r.refreshInterval > 0 {
		stats["refreshInterval"] = r.refreshInterval.String()
		stats["scatterDuration"] = fmt.Sprintf("%.2fs", r.scatterDuration.Seconds())
	}

	stats["unresolvedSecrets"] = r.unresolvedSecrets

	return stats
}
