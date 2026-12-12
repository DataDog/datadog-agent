// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package config

import (
	"crypto/fips140"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/obfuscate"
	"github.com/DataDog/datadog-agent/pkg/trace/semantics"
)

const (
	WebsiteStack = "WEBSITE_STACK"
	AppLogsTrace = "WEBSITE_APPSERVICEAPPLOGS_TRACE_ENABLED"
)

func TestInAzureAppServices(t *testing.T) {
	os.Setenv(WebsiteStack, " ")
	isLinuxAzure := inAzureAppServices()
	os.Unsetenv(WebsiteStack)

	os.Setenv(AppLogsTrace, " ")
	isWindowsAzure := inAzureAppServices()
	os.Unsetenv(AppLogsTrace)

	isNotAzure := inAzureAppServices()

	assert.True(t, isLinuxAzure)
	assert.True(t, isWindowsAzure)
	assert.False(t, isNotAzure)
}

func TestSpanDerivedPrimaryTagKeys(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		cfg := New()
		assert.Empty(t, cfg.SpanDerivedPrimaryTagKeys)
		assert.Empty(t, cfg.ConfiguredSpanDerivedPrimaryTagKeys())
	})

	t.Run("configured", func(t *testing.T) {
		cfg := New()
		cfg.SpanDerivedPrimaryTagKeys = []string{"datacenter", "customer_tier", "availability_zone"}
		assert.Equal(t, []string{"availability_zone", "customer_tier", "datacenter"}, cfg.ConfiguredSpanDerivedPrimaryTagKeys())
	})

	t.Run("dedup", func(t *testing.T) {
		cfg := New()
		cfg.SpanDerivedPrimaryTagKeys = []string{"datacenter", "customer_tier", "datacenter"}
		assert.Equal(t, []string{"customer_tier", "datacenter"}, cfg.ConfiguredSpanDerivedPrimaryTagKeys())
	})
}

func TestMRFFailoverAPM(t *testing.T) {
	t.Run("undefined", func(t *testing.T) {
		cfg := New()
		assert.False(t, cfg.MRFFailoverAPM())
	})
	t.Run("default-true", func(t *testing.T) {
		cfg := New()
		cfg.MRFFailoverAPMDefault = true
		assert.True(t, cfg.MRFFailoverAPM())
	})
	t.Run("default-false", func(t *testing.T) {
		cfg := New()
		cfg.MRFFailoverAPMDefault = false
		assert.False(t, cfg.MRFFailoverAPM())
	})
	t.Run("rc-true", func(t *testing.T) {
		cfg := New()
		cfg.MRFFailoverAPMDefault = false
		val := true
		cfg.MRFFailoverAPMRC = &val
		assert.True(t, cfg.MRFFailoverAPM())
	})
	t.Run("rc-false", func(t *testing.T) {
		cfg := New()
		cfg.MRFFailoverAPMDefault = true
		val := false
		cfg.MRFFailoverAPMRC = &val
		assert.False(t, cfg.MRFFailoverAPM())
	})
	// Test that RC overrides can be removed (set to nil)
	t.Run("rc-unset", func(t *testing.T) {
		cfg := New()
		cfg.MRFFailoverAPMDefault = true
		val := false
		cfg.MRFFailoverAPMRC = &val
		assert.False(t, cfg.MRFFailoverAPM())
		cfg.MRFFailoverAPMRC = nil
		assert.True(t, cfg.MRFFailoverAPM())
	})
}

// TestMRFFailoverAPMConcurrentRemoteConfigUpdates checks that remote config can set
// and clear the failover override while senders read it (run with -race).
func TestMRFFailoverAPMConcurrentRemoteConfigUpdates(t *testing.T) {
	cfg := New()
	cfg.MRFFailoverAPMDefault = false
	on := true
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 1000 {
				_ = cfg.MRFFailoverAPM()
			}
		}()
	}
	for i := range 1000 {
		if i%2 == 0 {
			cfg.SetMRFFailoverAPMRC(&on)
		} else {
			cfg.SetMRFFailoverAPMRC(nil)
		}
	}
	wg.Wait()
	cfg.SetMRFFailoverAPMRC(nil)
	assert.False(t, cfg.MRFFailoverAPM())
	cfg.SetMRFFailoverAPMRC(&on)
	assert.True(t, cfg.MRFFailoverAPM())
}

func TestSQLObfuscationMode(t *testing.T) {
	t.Run("normalize_only", func(t *testing.T) {
		cfg := New()
		cfg.SQLObfuscationMode = "normalize_only"
		assert.Equal(t, obfuscate.NormalizeOnly, obfuscationMode(cfg, false))
	})
	t.Run("obfuscate_only", func(t *testing.T) {
		cfg := New()
		cfg.SQLObfuscationMode = "obfuscate_only"
		assert.Equal(t, obfuscate.ObfuscateOnly, obfuscationMode(cfg, false))
	})
	t.Run("obfuscate_and_normalize", func(t *testing.T) {
		cfg := New()
		cfg.SQLObfuscationMode = "obfuscate_and_normalize"
		assert.Equal(t, obfuscate.ObfuscateAndNormalize, obfuscationMode(cfg, false))
	})
	t.Run("empty", func(t *testing.T) {
		cfg := New()
		assert.Equal(t, obfuscate.ObfuscationMode(""), obfuscationMode(cfg, false))
	})
	t.Run("sqlexer", func(t *testing.T) {
		cfg := New()
		assert.Equal(t, obfuscate.ObfuscateOnly, obfuscationMode(cfg, true))
	})
}

func TestEffectiveSQLObfuscationMode(t *testing.T) {
	t.Run("sqllexer_enabled_no_explicit_mode", func(t *testing.T) {
		cfg := New()
		cfg.Features = map[string]struct{}{"sqllexer": {}}
		// SQLObfuscationMode is empty; effective mode must be obfuscate_only
		assert.Equal(t, obfuscate.ObfuscateOnly, cfg.EffectiveSQLObfuscationMode())
	})
	t.Run("explicit_mode_takes_precedence", func(t *testing.T) {
		cfg := New()
		cfg.Features = map[string]struct{}{"sqllexer": {}}
		cfg.SQLObfuscationMode = string(obfuscate.ObfuscateAndNormalize)
		assert.Equal(t, obfuscate.ObfuscateAndNormalize, cfg.EffectiveSQLObfuscationMode())
	})
	t.Run("no_sqllexer_no_explicit_mode", func(t *testing.T) {
		cfg := New()
		assert.Equal(t, obfuscate.ObfuscationMode(""), cfg.EffectiveSQLObfuscationMode())
	})
}

func TestInECSManagedInstancesSidecar(t *testing.T) {
	t.Setenv("DD_ECS_DEPLOYMENT_MODE", "sidecar")
	t.Setenv("AWS_EXECUTION_ENV", "AWS_ECS_MANAGED_INSTANCES")
	isSidecar := inECSManagedInstancesSidecar()

	assert.True(t, isSidecar)
}

func TestDefaultAPMMode(t *testing.T) {
	t.Run("default-empty", func(t *testing.T) {
		cfg := New()
		assert.Empty(t, cfg.APMMode)
	})
}

func TestEnableOPMFetchDefault(t *testing.T) {
	cfg := New()
	assert.False(t, cfg.EnableOPMFetch, "EnableOPMFetch must default to false so library users of pkg/trace are unaffected")
	assert.Empty(t, cfg.OPMValidateURL, "OPMValidateURL must default to empty when EnableOPMFetch is false")
}

func TestConfiguredPeerTagsUsesLiveRegistry(t *testing.T) {
	// Custom registry: ConceptPeerService maps to "x.custom.peer" instead of "peer.service".
	customJSON := `{"version":"test","metadata":{"content_hash":"hash-a"},"concepts":{"peer.service":{"canonical":"peer.service","fallbacks":[{"name":"x.custom.peer","provider":"datadog","type":"string"}]}}}`
	custom, err := semantics.NewRegistryFromJSON([]byte(customJSON))
	require.NoError(t, err)
	original, err := semantics.NewEmbeddedRegistry()
	require.NoError(t, err)
	t.Cleanup(func() { semantics.UpdateRegistry(original) })

	semantics.UpdateRegistry(custom)

	cfg := New()
	tags := cfg.ConfiguredPeerTags()
	assert.Contains(t, tags, "x.custom.peer")
	assert.NotContains(t, tags, "peer.service")
}

func TestWriterEndpoints(t *testing.T) {
	main := &Endpoint{Host: "https://main", APIKey: "k1"}
	additional := &Endpoint{Host: "https://additional", APIKey: "k2"}
	mrf := &Endpoint{Host: "https://mrf", APIKey: "k3", IsMRF: true}

	t.Run("default", func(t *testing.T) {
		c := &AgentConfig{Endpoints: []*Endpoint{main, additional}}
		assert.Equal(t, []*Endpoint{main, additional}, c.WriterEndpoints())
		assert.True(t, c.HasWriterDestination())
		assert.Equal(t, "k1", c.APIKey())
	})
	t.Run("skip-main", func(t *testing.T) {
		c := &AgentConfig{Endpoints: []*Endpoint{main, additional}, SkipMainEndpoint: true}
		assert.Equal(t, []*Endpoint{additional}, c.WriterEndpoints())
		assert.True(t, c.HasWriterDestination())
		// The main endpoint's key is still the one exposed to the proxies.
		assert.Equal(t, "k1", c.APIKey())
	})
	t.Run("skip-main-keeps-mrf-and-additional", func(t *testing.T) {
		c := &AgentConfig{Endpoints: []*Endpoint{main, mrf, additional}, SkipMainEndpoint: true}
		assert.Equal(t, []*Endpoint{mrf, additional}, c.WriterEndpoints())
		assert.True(t, c.HasWriterDestination())
	})
	t.Run("skip-main-pending-delegated-auth-is-destination", func(t *testing.T) {
		// A pending delegated-auth endpoint has no key yet, but a key is on its way:
		// the config must validate instead of failing with no writer destination.
		pending := &Endpoint{Host: "https://additional", HasPendingDelegatedAuth: true}
		c := &AgentConfig{Endpoints: []*Endpoint{main, pending}, SkipMainEndpoint: true}
		assert.True(t, c.HasWriterDestination())
	})
	t.Run("skip-main-no-destination", func(t *testing.T) {
		c := &AgentConfig{Endpoints: []*Endpoint{main}, SkipMainEndpoint: true}
		assert.Empty(t, c.WriterEndpoints())
		assert.False(t, c.HasWriterDestination())
	})
	t.Run("skip-main-mrf-only-is-not-a-destination", func(t *testing.T) {
		c := &AgentConfig{Endpoints: []*Endpoint{main, mrf}, SkipMainEndpoint: true}
		assert.Equal(t, []*Endpoint{mrf}, c.WriterEndpoints())
		assert.False(t, c.HasWriterDestination())
	})
	t.Run("empty", func(t *testing.T) {
		c := &AgentConfig{SkipMainEndpoint: true}
		assert.Empty(t, c.WriterEndpoints())
		assert.False(t, c.HasWriterDestination())
	})
}

// offeredTLS12CipherSuites returns the TLS 1.0-1.2 cipher suites in the ClientHello
// that the transport sends to a TLS server.
func offeredTLS12CipherSuites(t *testing.T, transport *http.Transport) []uint16 {
	offered := make(chan []uint16, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	server.TLS = &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			select {
			case offered <- slices.Clone(hello.CipherSuites):
			default:
			}
			return nil, nil
		},
	}
	server.StartTLS()
	defer server.Close()

	transport.TLSClientConfig.InsecureSkipVerify = true
	resp, err := (&http.Client{Transport: transport}).Get(server.URL)
	require.NoError(t, err)
	resp.Body.Close()

	// TLS 1.3 suites (0x13xx) are not configurable and always offered.
	return slices.DeleteFunc(<-offered, func(id uint16) bool { return id>>8 == 0x13 })
}

func TestNewHTTPTransportCipherSuites(t *testing.T) {
	cbcSuites := []uint16{
		tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA,
		tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
		tls.TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA,
		tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
	}

	t.Run("default", func(t *testing.T) {
		c := New()
		require.Nil(t, c.HTTPTransportFunc)
		transport := c.NewHTTPTransport()
		assert.Equal(t, policyTLSCipherSuites, transport.TLSClientConfig.CipherSuites)

		offered := offeredTLS12CipherSuites(t, transport)
		require.NotEmpty(t, offered)
		assert.Subset(t, policyTLSCipherSuites, offered)
		for _, suite := range cbcSuites {
			assert.NotContains(t, offered, suite, tls.CipherSuiteName(suite))
		}
	})

	t.Run("transports do not share the list", func(t *testing.T) {
		c := New()
		c.NewHTTPTransport().TLSClientConfig.CipherSuites[0] = tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA
		assert.NotContains(t, c.NewHTTPTransport().TLSClientConfig.CipherSuites, tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA)
	})

	t.Run("AllowLegacyTLSCipherSuites", func(t *testing.T) {
		c := New()
		c.AllowLegacyTLSCipherSuites = true
		transport := c.NewHTTPTransport()
		assert.Nil(t, transport.TLSClientConfig.CipherSuites)

		if fips140.Enabled() {
			t.Skip("FIPS mode never offers AES-CBC suites")
		}
		offered := offeredTLS12CipherSuites(t, transport)
		for _, suite := range cbcSuites {
			assert.Contains(t, offered, suite, tls.CipherSuiteName(suite))
		}
	})

	t.Run("HTTPTransportFunc takes precedence", func(t *testing.T) {
		c := New()
		custom := &http.Transport{TLSClientConfig: &tls.Config{}}
		c.HTTPTransportFunc = func() *http.Transport { return custom }
		assert.Same(t, custom, c.NewHTTPTransport())
	})
}
