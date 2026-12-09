// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package http

import (
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/http/httpproxy"

	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

var (
	keyLogWriterInit sync.Once
	keyLogWriter     io.Writer
)

func logSafeURLString(url *url.URL) string {
	if url == nil {
		return ""
	}
	return url.Scheme + "://" + url.Host
}

// minTLSVersionFromConfig determines the minimum TLS version defined by the given
// config, accounting for defaults and deprecated configuration parameters.
//
// The returned result is one of the `tls.VersionTLSxxx` constants.
func minTLSVersionFromConfig(cfg pkgconfigmodel.Reader) uint16 {
	var min uint16
	minTLSVersion := cfg.GetString("min_tls_version")
	switch strings.ToLower(minTLSVersion) {
	case "tlsv1.0":
		min = tls.VersionTLS10
	case "tlsv1.1":
		min = tls.VersionTLS11
	case "tlsv1.2":
		min = tls.VersionTLS12
	case "tlsv1.3":
		min = tls.VersionTLS13
	default:
		min = tls.VersionTLS12
		if minTLSVersion != "" {
			log.Warnf("Invalid `min_tls_version` %#v; using default", minTLSVersion)
		}
	}
	return min
}

// policyTLSCipherSuites lists the TLS 1.2 cipher suites the Agent offers on its
// outbound connections: ECDHE key exchange with an AEAD cipher only. Go's default
// list also offers ECDHE suites with AES-CBC and HMAC-SHA1, which are left out.
// TLS 1.3 suites are not configurable in Go and are not affected.
// In FIPS builds, Go further keeps only the FIPS-approved (AES-GCM) suites from this list.
var policyTLSCipherSuites = []uint16{
	tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
	tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
	tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
	tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
	tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
	tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
}

// TLSCipherSuites returns the TLS 1.2 cipher suites to set in the `CipherSuites`
// field of a client `tls.Config`.
//
// If `allowLegacy` is true it returns nil, so Go's default list is used.
func TLSCipherSuites(allowLegacy bool) []uint16 {
	if allowLegacy {
		return nil
	}
	return slices.Clone(policyTLSCipherSuites)
}

// tlsCipherSuitesFromConfig returns the TLS 1.2 cipher suites defined by the given config.
func tlsCipherSuitesFromConfig(cfg pkgconfigmodel.Reader) []uint16 {
	return TLSCipherSuites(cfg.GetBool("allow_legacy_tls_cipher_suites"))
}

// CreateHTTPTransport creates an *http.Transport for use in the agent
func CreateHTTPTransport(cfg pkgconfigmodel.Reader, transportOptions ...func(*http.Transport)) *http.Transport {
	// It’s OK to reuse the same file for all the http.Transport objects we create
	// because all the writes to that file are protected by a global mutex.
	// See https://github.com/golang/go/blob/go1.17.3/src/crypto/tls/common.go#L1316-L1318
	keyLogWriterInit.Do(func() {
		sslKeyLogFile := cfg.GetString("sslkeylogfile")
		if sslKeyLogFile != "" {
			var err error
			keyLogWriter, err = os.OpenFile(sslKeyLogFile, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
			if err != nil {
				log.Warnf("Failed to open %s for writing NSS keys: %v", sslKeyLogFile, err)
			}
		}
	})

	tlsConfig := &tls.Config{
		KeyLogWriter:       keyLogWriter,
		InsecureSkipVerify: cfg.GetBool("skip_ssl_validation"),
	}

	tlsConfig.MinVersion = minTLSVersionFromConfig(cfg)
	tlsConfig.CipherSuites = tlsCipherSuitesFromConfig(cfg)

	// Most of the following timeouts are a copy of Golang http.DefaultTransport
	// They are mostly used to act as safeguards in case we forget to add a general
	// timeout to our http clients.  Setting DialContext and TLSClientConfig has the
	// desirable side-effect of disabling http/2; if removing those fields then
	// consider the implication of the protocol switch for intakes and other http
	// servers. See ForceAttemptHTTP2 in https://pkg.go.dev/net/http#Transport.

	tlsHandshakeTimeout := cfg.GetDuration("tls_handshake_timeout")

	// Control whether to disable RFC 6555 Fast Fallback ("Happy Eyeballs")
	// By default this is disabled (set to a negative value).
	// It can be set to 0 to use the default value, or an explicit duration.
	fallbackDelay := cfg.GetDuration("http_dial_fallback_delay")

	transport := &http.Transport{
		TLSClientConfig: tlsConfig,
		DialContext: (&net.Dialer{
			Timeout: 30 * time.Second,
			// Enables TCP keepalives to detect broken connections
			KeepAlive:     30 * time.Second,
			FallbackDelay: fallbackDelay,
		}).DialContext,
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 5,
		// This parameter is set to avoid connections sitting idle in the pool indefinitely
		IdleConnTimeout:       45 * time.Second,
		TLSHandshakeTimeout:   tlsHandshakeTimeout,
		ExpectContinueTimeout: 1 * time.Second,
	}

	if proxies := cfg.GetProxies(); proxies != nil {
		transport.Proxy = GetProxyTransportFunc(proxies, cfg)
	}

	for _, transportOption := range transportOptions {
		transportOption(transport)
	}

	return transport
}

// GetProxyTransportFunc return a proxy function for a http.Transport that
// would return the right proxy depending on the configuration.
func GetProxyTransportFunc(p *pkgconfigmodel.Proxy, cfg pkgconfigmodel.Reader) func(*http.Request) (*url.URL, error) {
	proxyConfig := &httpproxy.Config{
		HTTPProxy:  p.HTTP,
		HTTPSProxy: p.HTTPS,
		NoProxy:    strings.Join(p.NoProxy, ","),
	}

	if cfg.GetBool("no_proxy_nonexact_match") {
		return func(r *http.Request) (*url.URL, error) {
			return proxyConfig.ProxyFunc()(r.URL)
		}
	}

	return func(r *http.Request) (*url.URL, error) {
		url, err := func(r *http.Request) (*url.URL, error) {
			// check no_proxy list first
			for _, host := range p.NoProxy {
				if r.URL.Host == host {
					log.Debugf("URL '%s' matches no_proxy list item '%s': not using any proxy", r.URL, host)
					return nil, nil
				}
			}

			// check proxy by scheme
			confProxy := ""
			if r.URL.Scheme == "http" {
				confProxy = p.HTTP
			} else if r.URL.Scheme == "https" {
				confProxy = p.HTTPS
			} else {
				log.Warnf("Proxy configuration do not support scheme '%s'", r.URL.Scheme)
			}

			if confProxy != "" {
				proxyURL, err := url.Parse(confProxy)
				if err != nil {
					err := fmt.Errorf("Could not parse the proxy URL for scheme %s from configuration: %s", r.URL.Scheme, err)
					log.Error(err.Error())
					return nil, err
				}
				userInfo := ""
				if proxyURL.User != nil {
					if _, isSet := proxyURL.User.Password(); isSet {
						userInfo = "*****:*****@"
					} else {
						userInfo = "*****@"
					}
				}
				logSafeURL := r.URL.Scheme + "://" + r.URL.Host
				log.Debugf("Using proxy %s://%s%s for URL '%s'", proxyURL.Scheme, userInfo, proxyURL.Host, logSafeURL)
				return proxyURL, nil
			}

			// no proxy set for this request
			return nil, nil
		}(r)

		// Test the new proxy function to see if the behavior will change in the future
		newURL, _ := proxyConfig.ProxyFunc()(r.URL)

		if url == nil && newURL == nil {
			return url, err
		}

		logSafeURL := logSafeURLString(r.URL)

		// Print a warning if the url would ignore the proxy when no_proxy_nonexact_match is true
		if url != nil && newURL == nil {
			warnOnce(noProxyIgnoredWarningMap, logSafeURL, "Deprecation warning: the HTTP request to %s uses proxy %s but will ignore the proxy when the Agent configuration option no_proxy_nonexact_match defaults to true in a future agent version. Please adapt the Agent’s proxy configuration accordingly", logSafeURL, url.String())
			return url, err
		}

		var newURLString string
		if newURL != nil {
			newURLString = newURL.String()
		}

		// There are no known cases that will trigger the below warnings but because they are logically possible we should still include them.

		// Print a warning if the url does not use the proxy - but will for some reason when no_proxy_nonexact_match is true
		if url == nil && newURL != nil {
			warnOnce(noProxyUsedInFuture, logSafeURL, "Deprecation warning: the HTTP request to %s does not use a proxy but will use: %s when the Agent configuration option no_proxy_nonexact_match defaults to true in a future agent version.", logSafeURL, logSafeURLString(newURL))
			return url, err
		}

		// Print a warning if the url uses the proxy and still will when no_proxy_nonexact_match is true but for some reason is different
		if url.String() != newURLString {
			warnOnce(noProxyChanged, logSafeURL, "Deprecation warning: the HTTP request to %s uses proxy %s but will change to %s when the Agent configuration option no_proxy_nonexact_match defaults to true", logSafeURL, url.String(), logSafeURLString(newURL))
			return url, err
		}

		return url, err
	}
}

// WithHTTP2 returns a http2 as a transport option
func WithHTTP2() func(*http.Transport) {
	return func(transport *http.Transport) {
		transport.Protocols = new(http.Protocols)
		transport.Protocols.SetHTTP1(true)
		transport.Protocols.SetHTTP2(true)
		transport.HTTP2 = &http.HTTP2Config{
			SendPingTimeout: 30 * time.Second,
		}
	}
}

// MaxConnsPerHost configures the maximum number of connections that can be created
// per host on the http transport
func MaxConnsPerHost(maxConns int) func(*http.Transport) {
	return func(transport *http.Transport) {
		transport.MaxConnsPerHost = maxConns
	}
}
