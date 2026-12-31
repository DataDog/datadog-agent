// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

package guiimpl

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	securejoin "github.com/cyphar/filepath-securejoin"

	"github.com/DataDog/datadog-agent/comp/api/api/apiimpl/observability"
	api "github.com/DataDog/datadog-agent/comp/api/api/def"
	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/flare"
	guidef "github.com/DataDog/datadog-agent/comp/core/gui/def"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	"github.com/DataDog/datadog-agent/comp/core/status"
	sysprobeconfig "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/pkg/api/security"
	template "github.com/DataDog/datadog-agent/pkg/template/html"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/util/system"
)

// intentTokenTTL bounds how long a single-use intent token stays valid. Intent
// tokens are handed to the OS URL-opener as part of a query string and can end
// up exposed in a child process's argv (e.g. /proc/<pid>/cmdline); a short TTL
// limits how long that exposure is exploitable.
const intentTokenTTL = 30 * time.Second

// authPageTemplate keeps the access token in origin-scoped storage: unlike a
// cookie, the browser does not send it to other ports on the same host.
var authPageTemplate = template.Must(template.New("auth").Parse(`<!DOCTYPE html>
<html><head><meta charset="UTF-8"></head><body><script>
try { localStorage.setItem("accessToken", {{.}}); } finally { window.location.replace("/"); }
</script></body></html>`))

type gui struct {
	logger log.Component

	host      string
	port      string
	address   string
	listeners []net.Listener
	running   atomic.Bool
	router    http.Handler

	auth         authenticator
	intentTokens map[string]time.Time // token -> expiration time
	intentMu     sync.Mutex

	sysprobeConfig sysprobeconfig.Component

	// To compute uptime
	startTimestamp int64
}

//go:embed views/templates
var templatesFS embed.FS

// Payload struct is for the JSON messages received from a client POST request
type Payload struct {
	Config string `json:"config"`
	Email  string `json:"email"`
	CaseID string `json:"caseID"`
}

// Requires defines the dependencies of the gui component.
type Requires struct {
	compdef.In

	Log            log.Component
	Config         config.Component
	Flare          flare.Component
	Status         status.Component
	Lc             compdef.Lifecycle
	Hostname       hostnameinterface.Component
	Ipc            ipc.Component
	SysprobeConfig sysprobeconfig.Component
	Recorder       observability.TelemetryMiddlewareFactory
}

// Provides defines the output of the gui component.
type Provides struct {
	compdef.Out

	Comp     option.Option[guidef.Component]
	Endpoint api.AgentEndpointProvider
}

// NewComponent creates a new GUI component.
func NewComponent(deps Requires) Provides {

	p := Provides{
		Comp: option.None[guidef.Component](),
	}
	guiPort := deps.Config.GetString("GUI_port")

	if guiPort == "-1" {
		deps.Log.Infof("GUI server port -1 specified: not starting the GUI.")
		return p
	}

	guiHost, err := system.IsLocalAddress(deps.Config.GetString("GUI_host"))
	if err != nil {
		deps.Log.Errorf("GUI server host is not a local address: %s", err)
		return p
	}

	g := gui{
		host:           guiHost,
		port:           guiPort,
		address:        net.JoinHostPort(guiHost, guiPort),
		logger:         deps.Log,
		intentTokens:   make(map[string]time.Time),
		sysprobeConfig: deps.SysprobeConfig,
	}

	publicRouter := http.NewServeMux()

	// Fetch the authentication token (persists across sessions)
	authToken, e := security.FetchAuthToken(deps.Config)
	if e != nil {
		g.logger.Error("GUI server initialization failed (unable to get the AuthToken): ", e)
		return p
	}

	sessionExpiration := deps.Config.GetDuration("GUI_session_expiration")
	g.auth = newAuthenticator(authToken, sessionExpiration)
	socketPath := deps.SysprobeConfig.GetString("system_probe_config.sysprobe_socket")

	publicRouter.Handle("GET /{$}", observability.WithRouteTemplate("/", http.HandlerFunc(g.renderIndexPage)))
	observability.WrapWithRouteTemplate(publicRouter, "GET", "/auth", http.HandlerFunc(g.getAccessToken))
	// Mount our filesystem at the view/{path} route
	publicRouter.Handle("/view/", observability.WithRouteTemplate("/view/", http.StripPrefix("/view/", http.HandlerFunc(serveAssets))))

	// Set up handlers for the API, guarded by auth middleware
	agentMux := http.NewServeMux()
	agentHandler(agentMux, deps.Flare, deps.Status, deps.Config, deps.Hostname, g.startTimestamp, deps.Ipc.GetAuthToken, socketPath)

	checkMux := http.NewServeMux()
	checkHandler(checkMux)

	securedMux := http.NewServeMux()
	securedMux.Handle("/agent/", observability.MountWithPrefix("/agent", agentMux))
	securedMux.Handle("/checks/", observability.MountWithPrefix("/checks", checkMux))
	// The catch-all is not an endpoint: only unmatched requests use an unknown path label.
	publicRouter.Handle("/", observability.WithFallbackRouteTemplate("unknown", g.authMiddleware(securedMux)))
	g.router = deps.Recorder.Middleware("GUI")(publicRouter)

	deps.Lc.Append(compdef.Hook{
		OnStart: g.start,
		OnStop:  g.stop})

	p.Comp = option.New[guidef.Component](&g)
	p.Endpoint = api.NewAgentEndpointProvider(g.getIntentToken, "/gui/intent", "GET")

	return p
}

// start function is provided to fx as OnStart lifecycle hook, it run the GUI server
func (g *gui) start(ctx context.Context) error {
	// Set start time...
	g.startTimestamp = time.Now().Unix()

	listeners, e := listenGUI(ctx, g.host, g.port)
	if e != nil {
		g.logger.Error("GUI server didn't achieved to start: ", e)
		return nil
	}
	g.listeners = listeners
	g.running.Store(true)

	addrs := make([]string, 0, len(listeners))
	for _, ln := range listeners {
		addrs = append(addrs, ln.Addr().String())
		go http.Serve(ln, g.router) //nolint:errcheck
	}
	g.logger.Infof("GUI server is listening at %s (%s)", g.address, strings.Join(addrs, ", "))
	return nil
}

func (g *gui) stop(_ context.Context) error {
	g.running.Store(false)
	closeListeners(g.listeners)
	g.listeners = nil
	return nil
}

// Generate a single use IntentToken (32 random chars base64 encoded)
func (g *gui) getIntentToken(w http.ResponseWriter, _ *http.Request) {
	if !g.running.Load() {
		http.Error(w, "GUI server is not running", http.StatusServiceUnavailable)
		return
	}
	key := make([]byte, 32)
	_, e := rand.Read(key)
	if e != nil {
		http.Error(w, e.Error(), http.StatusInternalServerError)
		return
	}

	token := base64.RawURLEncoding.EncodeToString(key)
	g.intentMu.Lock()
	defer g.intentMu.Unlock()
	g.purgeExpiredIntentTokensLocked()
	g.intentTokens[token] = time.Now().Add(intentTokenTTL)
	w.Write([]byte(token))
}

// purgeExpiredIntentTokensLocked removes expired intent tokens. Callers must hold intentMu.
func (g *gui) purgeExpiredIntentTokensLocked() {
	now := time.Now()
	for token, expiresAt := range g.intentTokens {
		if now.After(expiresAt) {
			delete(g.intentTokens, token)
		}
	}
}

func (g *gui) renderIndexPage(w http.ResponseWriter, _ *http.Request) {
	data, err := templatesFS.ReadFile("views/templates/index.tmpl")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	t, e := template.New("index.tmpl").Parse(string(data))
	if e != nil {
		http.Error(w, e.Error(), http.StatusInternalServerError)
		return
	}

	t, e = t.Parse(instructionTemplate)
	if e != nil {
		http.Error(w, e.Error(), http.StatusInternalServerError)
		return
	}

	e = t.Execute(w, struct {
		RestartEnabled bool
		DocURL         template.URL
	}{
		RestartEnabled: restartEnabled(g.sysprobeConfig),
		DocURL:         docURL,
	})
	if e != nil {
		http.Error(w, e.Error(), http.StatusInternalServerError)
		return
	}
}

func serveAssets(w http.ResponseWriter, req *http.Request) {
	serveAssetsFromDir(w, req, path.Join(defaultpaths.GetDistPath(), "views"))
}

func serveAssetsFromDir(w http.ResponseWriter, req *http.Request, viewsDir string) {
	// checking against path traversal
	path, err := securejoin.SecureJoin(viewsDir, req.URL.Path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			http.Error(w, err.Error(), http.StatusNotFound)
		} else {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}
	ctype := mime.TypeByExtension(filepath.Ext(path))
	if ctype == "" {
		ctype = http.DetectContentType(data)
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Write(data)
}

func (g *gui) getAccessToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// intentToken is present in the query when the GUI is opened from the CLI
	intentToken := r.URL.Query().Get("intent")
	if intentToken == "" {
		http.Error(w, "missing intentToken", http.StatusUnauthorized)
		return
	}
	g.intentMu.Lock()
	expiresAt, ok := g.intentTokens[intentToken]
	// Remove single use token from map (atomic with validation), whether or not it's expired
	delete(g.intentTokens, intentToken)
	g.intentMu.Unlock()
	if !ok || time.Now().After(expiresAt) {
		http.Error(w, "invalid intentToken", http.StatusUnauthorized)
		return
	}

	// generate accessToken
	accessToken := g.auth.GenerateAccessToken()

	// Remove the cookie set by earlier versions, which still accept it.
	http.SetCookie(w, &http.Cookie{Name: "accessToken", Path: "/", MaxAge: -1})
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if e := authPageTemplate.Execute(w, accessToken); e != nil {
		http.Error(w, e.Error(), http.StatusInternalServerError)
	}
}

// Middleware which blocks access to secured files from unauthorized clients
func (g *gui) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Disable caching
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")

		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if origin := r.Header.Get("Origin"); origin != "" {
				expectedFromListener := "http://" + g.address
				expectedFromRequest := "http://" + r.Host
				if origin != expectedFromListener && origin != expectedFromRequest {
					http.Error(w, "invalid origin", http.StatusForbidden)
					return
				}
			}
		}

		accessToken, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || accessToken == "" {
			http.Error(w, "missing accessToken", http.StatusUnauthorized)
			return
		}

		// check accessToken is valid (same key, same sessionId)
		err := g.auth.ValidateToken(accessToken)
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}

		// Token was valid: serve the requested resource
		next.ServeHTTP(w, r)
	})
}

// Helper function which unmarshals a POST requests data into a Payload object
func parseBody(r *http.Request) (Payload, error) {
	var p Payload
	body, e := io.ReadAll(r.Body)
	if e != nil {
		return p, e
	}

	e = json.Unmarshal(body, &p)
	if e != nil {
		return p, e
	}

	return p, nil
}
