// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	pkgconfigutils "github.com/DataDog/datadog-agent/pkg/config/utils"
)

type EndpointsTestSuite struct {
	suite.Suite
	config config.Component
}

func (suite *EndpointsTestSuite) SetupTest() {
	suite.config = config.NewMock(suite.T())
}

func (suite *EndpointsTestSuite) TestLogsEndpointConfig() {
	suite.Equal("agent-intake.logs.datadoghq.com.", pkgconfigutils.GetMainEndpoint(suite.config, tcpEndpointPrefix, "logs_config.dd_url"))
	endpoints, err := BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	suite.Equal("agent-intake.logs.datadoghq.com.", endpoints.Main.Host)
	suite.Equal(10516, endpoints.Main.Port)

	suite.config.SetInTest("site", "datadoghq.com")
	suite.Equal("agent-intake.logs.datadoghq.com.", pkgconfigutils.GetMainEndpoint(suite.config, tcpEndpointPrefix, "logs_config.dd_url"))
	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	suite.Equal("agent-intake.logs.datadoghq.com.", endpoints.Main.Host)
	suite.Equal(10516, endpoints.Main.Port)

	suite.config.SetInTest("site", "datadoghq.eu")
	suite.Equal("agent-intake.logs.datadoghq.eu.", pkgconfigutils.GetMainEndpoint(suite.config, tcpEndpointPrefix, "logs_config.dd_url"))
	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	suite.Equal("agent-intake.logs.datadoghq.eu.", endpoints.Main.Host)
	suite.Equal(443, endpoints.Main.Port)

	suite.config.SetInTest("logs_config.dd_url", "custom.logs.datadoghq.co.jp")
	suite.Equal("custom.logs.datadoghq.co.jp", pkgconfigutils.GetMainEndpoint(suite.config, tcpEndpointPrefix, "logs_config.dd_url"))
	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	suite.Equal("custom.logs.datadoghq.co.jp", endpoints.Main.Host)
	suite.Equal(10516, endpoints.Main.Port)

	suite.config.SetInTest("logs_config.logs_dd_url", "azure.logs.datadoghq.co.uk:1234")
	suite.Equal("azure.logs.datadoghq.co.uk:1234", pkgconfigutils.GetMainEndpoint(suite.config, tcpEndpointPrefix, "logs_config.logs_dd_url"))
	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	suite.Equal("azure.logs.datadoghq.co.uk", endpoints.Main.Host)
	suite.Equal(1234, endpoints.Main.Port)
}

func (suite *EndpointsTestSuite) TestBuildEndpointsShouldSucceedWithDefaultAndValidOverride() {
	var endpoints *Endpoints

	var err error
	var endpoint Endpoint

	suite.config.SetInTest("api_key", "azerty")
	suite.config.SetInTest("logs_config.socks5_proxy_address", "boz:1234")

	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	endpoint = endpoints.Main
	suite.Equal("azerty", endpoint.GetAPIKey())
	suite.Equal("agent-intake.logs.datadoghq.com.", endpoint.Host)
	suite.Equal(10516, endpoint.Port)
	suite.True(endpoint.UseSSL())
	suite.Equal("boz:1234", endpoint.ProxyAddress)
	suite.Equal(1, len(endpoints.Endpoints))

	suite.config.SetInTest("logs_config.use_port_443", true)
	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	endpoint = endpoints.Main
	suite.Equal("azerty", endpoint.GetAPIKey())
	suite.Equal("agent-443-intake.logs.datadoghq.com", endpoint.Host)
	suite.Equal(443, endpoint.Port)
	suite.True(endpoint.UseSSL())
	suite.Equal("boz:1234", endpoint.ProxyAddress)
	suite.Equal(1, len(endpoints.Endpoints))

	suite.config.SetInTest("logs_config.logs_dd_url", "host:1234")
	suite.config.SetInTest("logs_config.logs_no_ssl", true)
	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	endpoint = endpoints.Main
	suite.Equal("azerty", endpoint.GetAPIKey())
	suite.Equal("host", endpoint.Host)
	suite.Equal(1234, endpoint.Port)
	suite.False(endpoint.UseSSL())
	suite.Equal("boz:1234", endpoint.ProxyAddress)
	suite.Equal(1, len(endpoints.Endpoints))

	suite.config.SetInTest("logs_config.logs_dd_url", ":1234")
	suite.config.SetInTest("logs_config.logs_no_ssl", false)
	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	endpoint = endpoints.Main
	suite.Equal("azerty", endpoint.GetAPIKey())
	suite.Equal("", endpoint.Host)
	suite.Equal(1234, endpoint.Port)
	suite.True(endpoint.UseSSL())
	suite.Equal("boz:1234", endpoint.ProxyAddress)
	suite.Equal(1, len(endpoints.Endpoints))
}

func (suite *EndpointsTestSuite) TestBuildEndpointsShouldSucceedWithValidHTTPConfig() {
	var endpoints *Endpoints
	var endpoint Endpoint
	var err error

	suite.config.SetInTest("logs_config.use_http", true)

	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	suite.True(endpoints.UseHTTP)
	suite.Equal(endpoints.BatchWait, 5*time.Second)

	endpoint = endpoints.Main
	suite.True(endpoint.UseSSL())
	suite.Equal("agent-http-intake.logs.datadoghq.com.", endpoint.Host)
}

func (suite *EndpointsTestSuite) TestBuildEndpointsShouldSucceedWithValidHTTPConfigAndCompression() {
	var endpoints *Endpoints
	var endpoint Endpoint
	var err error

	suite.config.SetInTest("logs_config.use_http", true)
	suite.config.SetInTest("logs_config.use_compression", true)

	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	suite.True(endpoints.UseHTTP)

	endpoint = endpoints.Main
	suite.True(endpoint.UseCompression)
	suite.Equal(endpoint.CompressionLevel, ZstdCompressionLevel)
}

func (suite *EndpointsTestSuite) TestBuildEndpointsShouldSucceedWithValidHTTPConfigAndCompressionAndOverride() {
	var endpoints *Endpoints
	var endpoint Endpoint
	var err error

	zstdCompressionLevel := 2

	suite.config.SetInTest("logs_config.use_http", true)
	suite.config.SetInTest("logs_config.use_compression", true)
	suite.config.SetInTest("logs_config.zstd_compression_level", zstdCompressionLevel)

	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	suite.True(endpoints.UseHTTP)

	endpoint = endpoints.Main
	suite.True(endpoint.UseCompression)
	suite.Equal(endpoint.CompressionLevel, zstdCompressionLevel)
}

func (suite *EndpointsTestSuite) TestBuildEndpointsShouldSucceedWithValidHTTPConfigAndOverride() {
	var endpoints *Endpoints
	var endpoint Endpoint
	var err error

	suite.config.SetInTest("logs_config.use_http", true)
	suite.config.SetInTest("logs_config.dd_url", "foo")
	suite.config.SetInTest("logs_config.batch_wait", 9)

	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	suite.True(endpoints.UseHTTP)
	suite.Equal(endpoints.BatchWait, 9*time.Second)

	endpoint = endpoints.Main
	suite.True(endpoint.UseSSL())
	suite.Equal("foo", endpoint.Host)
}

func (suite *EndpointsTestSuite) TestBuildEndpointsShouldSucceedWithValidProxyConfig() {
	var endpoints *Endpoints
	var endpoint Endpoint
	var err error

	suite.config.SetInTest("logs_config.use_http", true)
	suite.config.SetInTest("logs_config.logs_dd_url", "foo:1234")

	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	suite.True(endpoints.UseHTTP)

	endpoint = endpoints.Main
	suite.True(endpoint.UseSSL())
	suite.Equal("foo", endpoint.Host)
	suite.Equal(1234, endpoint.Port)
}

func (suite *EndpointsTestSuite) TestBuildEndpointsShouldFailWithInvalidProxyConfig() {
	var err error

	suite.config.SetInTest("logs_config.use_http", true)
	suite.config.SetInTest("logs_config.logs_dd_url", "foo")

	_, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.NotNil(err)
}

func (suite *EndpointsTestSuite) TestBuildEndpointsShouldFailWithInvalidOverride() {
	invalidURLs := []string{
		"host:foo",
		"host",
	}
	for _, url := range invalidURLs {
		suite.config.SetInTest("logs_config.logs_dd_url", url)
		_, err := BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
		suite.NotNil(err)
	}
}

func (suite *EndpointsTestSuite) TestBuildEndpointsShouldFallbackOnDefaultWithInvalidBatchWait() {
	suite.config.SetInTest("logs_config.use_http", true)

	invalidBatchWaits := []int{-1, 0, 11}
	for _, batchWait := range invalidBatchWaits {
		suite.config.SetInTest("logs_config.batch_wait", batchWait)
		endpoints, err := BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
		suite.Nil(err)
		suite.Equal(endpoints.BatchWait, time.Duration(constants.DefaultBatchWait)*time.Second)
	}
}

// When migrating the agent v5 to v6, logs_dd_url is set to empty. Default to the dd_url/site already set instead.
func (suite *EndpointsTestSuite) TestBuildEndpointsShouldSucceedWhenMigratingToAgentV6() {
	suite.config.SetInTest("logs_config.logs_dd_url", "")
	endpoints, err := BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	suite.Equal("agent-intake.logs.datadoghq.com.", endpoints.Main.Host)
	suite.Equal(10516, endpoints.Main.Port)
}

func (suite *EndpointsTestSuite) TestBuildEndpointsShouldTakeIntoAccountHTTPConnectivity() {

	resetHTTPConfigValuesToFalse := func() {
		suite.config.SetInTest("logs_config.use_tcp", false)
		suite.config.SetInTest("logs_config.force_use_tcp", false)
		suite.config.SetInTest("logs_config.use_http", false)
		suite.config.SetInTest("logs_config.force_use_http", false)
		suite.config.SetInTest("logs_config.socks5_proxy_address", "")
		suite.config.SetInTest("logs_config.additional_endpoints", []map[string]interface{}{})
	}

	suite.Run("When use_http is true always create HTTP endpoints", func() {
		defer resetHTTPConfigValuesToFalse()
		suite.config.SetInTest("logs_config.use_http", true)
		endpoints, err := BuildEndpoints(suite.config, HTTPConnectivitySuccess, "test-track", "test-proto", "test-source")
		suite.Nil(err)
		suite.True(endpoints.UseHTTP)
		endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
		suite.Nil(err)
		suite.True(endpoints.UseHTTP)
	})

	suite.Run("When force_use_http is true always create HTTP endpoints", func() {
		defer resetHTTPConfigValuesToFalse()
		suite.config.SetInTest("logs_config.force_use_http", true)
		endpoints, err := BuildEndpoints(suite.config, HTTPConnectivitySuccess, "test-track", "test-proto", "test-source")
		suite.Nil(err)
		suite.True(endpoints.UseHTTP)
		endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
		suite.Nil(err)
		suite.True(endpoints.UseHTTP)
	})

	suite.Run("When use_tcp is true always create TCP endpoints", func() {
		defer resetHTTPConfigValuesToFalse()
		suite.config.SetInTest("logs_config.use_tcp", true)
		endpoints, err := BuildEndpoints(suite.config, HTTPConnectivitySuccess, "test-track", "test-proto", "test-source")
		suite.Nil(err)
		suite.False(endpoints.UseHTTP)
		endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
		suite.Nil(err)
		suite.False(endpoints.UseHTTP)
	})

	suite.Run("When force_use_tcp is true always create TCP endpoints", func() {
		defer resetHTTPConfigValuesToFalse()
		suite.config.SetInTest("logs_config.force_use_tcp", true)
		endpoints, err := BuildEndpoints(suite.config, HTTPConnectivitySuccess, "test-track", "test-proto", "test-source")
		suite.Nil(err)
		suite.False(endpoints.UseHTTP)
		endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
		suite.Nil(err)
		suite.False(endpoints.UseHTTP)
	})

	suite.Run("When (force_)use_http & (force_)use_tcp are false create HTTP endpoints if HTTP connectivity is successful", func() {
		defer resetHTTPConfigValuesToFalse()
		endpoints, err := BuildEndpoints(suite.config, HTTPConnectivitySuccess, "test-track", "test-proto", "test-source")
		suite.Nil(err)
		suite.True(endpoints.UseHTTP)
		endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
		suite.Nil(err)
		suite.False(endpoints.UseHTTP)
	})

	suite.Run("When socks5_proxy_address is set always create TCP endpoints", func() {
		defer resetHTTPConfigValuesToFalse()
		suite.config.SetInTest("logs_config.socks5_proxy_address", "my-address")
		endpoints, err := BuildEndpoints(suite.config, HTTPConnectivitySuccess, "test-track", "test-proto", "test-source")
		suite.Nil(err)
		suite.False(endpoints.UseHTTP)
		endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
		suite.Nil(err)
		suite.False(endpoints.UseHTTP)
		suite.config.SetInTest("logs_config.socks5_proxy_address", "")
	})

	suite.Run("When additional_endpoints is not empty always create TCP endpoints", func() {
		defer resetHTTPConfigValuesToFalse()
		suite.config.SetInTest("logs_config.additional_endpoints", []map[string]interface{}{{"host": "foo", "api_key": "1234", "use_compression": true, "compression_level": 1}})

		endpoints, err := BuildEndpoints(suite.config, HTTPConnectivitySuccess, "test-track", "test-proto", "test-source")
		suite.Nil(err)
		suite.False(endpoints.UseHTTP)
		endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
		suite.Nil(err)
		suite.False(endpoints.UseHTTP)
	})
}

func (suite *EndpointsTestSuite) TestIsSetAndNotEmpty() {
	suite.config.SetInTest("bob", "vanilla")
	suite.config.SetInTest("empty", "")
	suite.True(isSetAndNotEmpty(suite.config, "bob"))
	suite.False(isSetAndNotEmpty(suite.config, "empty"))
	suite.False(isSetAndNotEmpty(suite.config, "wassup"))
}

func (suite *EndpointsTestSuite) TestDefaultApiKey() {
	suite.config.SetInTest("api_key", "wassupkey")

	apiKey, path := defaultLogsConfigKeys(suite.config).getMainAPIKey()
	assert.Equal(suite.T(), "wassupkey", apiKey)
	assert.Equal(suite.T(), "api_key", path)
	endpoints, err := BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	suite.Equal("wassupkey", endpoints.Main.GetAPIKey())
}

func (suite *EndpointsTestSuite) TestOverrideApiKey() {
	suite.config.SetInTest("api_key", "wassupkey")
	suite.config.SetInTest("logs_config.api_key", "wassuplogskey")

	apiKey, path := defaultLogsConfigKeys(suite.config).getMainAPIKey()
	assert.Equal(suite.T(), "wassuplogskey", apiKey)
	assert.Equal(suite.T(), "logs_config.api_key", path)
	endpoints, err := BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	suite.Equal("wassuplogskey", endpoints.Main.GetAPIKey())
}

func (suite *EndpointsTestSuite) TestAdditionalEndpoints() {
	var (
		endpoints *Endpoints
		endpoint  Endpoint
		err       error
	)

	suite.config.SetInTest("logs_config.additional_endpoints", []map[string]interface{}{{"host": "foo", "api_key": "1234", "use_compression": false, "compression_level": 4}})

	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	suite.Len(endpoints.Endpoints, 2)

	endpoint = endpoints.Endpoints[1]
	suite.Equal("foo", endpoint.Host)
	suite.Equal("1234", endpoint.GetAPIKey())
	suite.True(endpoint.UseSSL())

	suite.config.SetInTest("logs_config.use_http", true)
	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	suite.Len(endpoints.Endpoints, 2)

	endpoint = endpoints.Endpoints[1]
	suite.Equal("foo", endpoint.Host)
	suite.Equal("1234", endpoint.GetAPIKey())

	// Main should override the compression settings
	suite.True(endpoint.UseCompression)
	suite.Equal(6, endpoint.CompressionLevel)

	suite.True(endpoint.UseSSL())
}

func (suite *EndpointsTestSuite) TestAdditionalEndpointsMappedCorrectly() {
	var (
		endpoints *Endpoints
		endpoint  Endpoint
		err       error
	)

	suite.config.SetInTest("logs_config.additional_endpoints", []map[string]interface{}{{"host": "a", "api_key": "1", "is_reliable": false}, {"host": "b", "api_key": "2", "is_reliable": true}, {"host": "c", "api_key": "3", "is_reliable": false}})

	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	suite.Len(endpoints.Endpoints, 4)
	suite.Len(endpoints.GetUnReliableEndpoints(), 2)
	suite.Len(endpoints.GetReliableEndpoints(), 2)

	endpoint = endpoints.GetUnReliableEndpoints()[0]
	suite.Equal("a", endpoint.Host)
	suite.Equal("1", endpoint.GetAPIKey())

	endpoint = endpoints.GetUnReliableEndpoints()[1]
	suite.Equal("c", endpoint.Host)
	suite.Equal("3", endpoint.GetAPIKey())

	endpoint = endpoints.GetReliableEndpoints()[1]
	suite.Equal("b", endpoint.Host)
	suite.Equal("2", endpoint.GetAPIKey())
}

func (suite *EndpointsTestSuite) TestPrimaryEndpointSelectorYAML() {
	for _, tc := range []struct {
		selector string
		valid    bool
	}{
		{`{ottl: 'body == "notice"'}`, true},
		{`{ottl: true}`, false},
		{`{}`, false},
		{`null`, false},
	} {
		suite.Run(tc.selector, func() {
			yaml := "logs_config:\n  primary_endpoint:\n    experimental:\n      include_if: " + tc.selector + "\n"
			cfg := config.NewMockFromYAML(suite.T(), yaml)
			suite.True(HasEndpointOTTLSelectors(cfg))
			_, configured, err := PrimaryEndpointSelector(cfg)
			suite.True(configured)
			if tc.valid {
				suite.NoError(err)
			} else {
				suite.Error(err)
			}
		})
	}
}

func (suite *EndpointsTestSuite) TestPrimaryEndpointSelector() {
	_, configured, err := PrimaryEndpointSelector(suite.config)
	suite.NoError(err)
	suite.False(configured)

	suite.config.SetInTest(primaryEndpointSelectorKey, map[string]any{})
	_, configured, err = PrimaryEndpointSelector(suite.config)
	suite.True(configured)
	suite.Error(err)

	suite.config.SetInTest(primaryEndpointSelectorKey, map[string]any{"experimental": map[string]any{"include_if": map[string]any{"ottl": `body == "notice"`}}})
	expression, configured, err := PrimaryEndpointSelector(suite.config)
	suite.NoError(err)
	suite.True(configured)
	suite.Equal(`body == "notice"`, expression)
}

func (suite *EndpointsTestSuite) TestAdditionalEndpointSelectorKeyRotation() {
	cfg := config.NewMockFromYAML(suite.T(), `
logs_config:
  force_use_http: true
  additional_endpoints:
    - host: a
      api_key: old-key
      experimental:
        include_if:
          ottl: 'body == "notice"'
`)
	endpoints, err := BuildEndpoints(cfg, HTTPConnectivitySuccess, "test-track", "test-proto", "test-source")
	suite.Require().NoError(err)
	suite.Require().Len(endpoints.Endpoints, 2)
	endpoint := endpoints.Endpoints[1]
	expression, configured, err := endpoint.OTTLSelector()
	suite.NoError(err)
	suite.True(configured)
	suite.Equal(`body == "notice"`, expression)
	suite.Equal("old-key", endpoint.GetAPIKey())
	cfg.(model.Config).Set("logs_config.additional_endpoints", `[{"host":"a","api_key":"new-key","experimental":{"include_if":{"ottl":"body == \"notice\""}}}]`, model.SourceAgentRuntime)
	updated, _ := defaultLogsConfigKeys(cfg).getAdditionalEndpoints()
	suite.Require().Len(updated, 1)
	suite.Equal("new-key", updated[0].APIKey)
	identity, valid := endpointRoutingIdentity(updated[0])
	suite.True(valid)
	suite.Equal(endpoint.additionalEndpointIdentity, identity)
	suite.Eventually(func() bool { return endpoint.GetAPIKey() == "new-key" }, time.Second, 10*time.Millisecond)
}

func (suite *EndpointsTestSuite) TestAdditionalEndpointSelectors() {
	for _, tc := range []struct {
		name    string
		value   any
		invalid bool
	}{
		{"decoded YAML", []map[string]any{{"host": "a", "api_key": "1", "experimental": map[string]any{"include_if": map[string]any{"ottl": `body == "notice"`}}}}, false},
		{"JSON", `[{"host":"a","api_key":"1","experimental":{"include_if":{"ottl":"body == \"notice\""}}}]`, false},
		{"empty experimental block", `[{"host":"a","api_key":"1","experimental":{}}]`, true},
		{"misspelled selector", `[{"host":"a","api_key":"1","experimental":{"includeIf":{"ottl":"true"}}}]`, true},
		{"null selector", `[{"host":"a","api_key":"1","experimental":{"include_if":null}}]`, true},
		{"non-string expression", `[{"host":"a","api_key":"1","experimental":{"include_if":{"ottl":true}}}]`, true},
	} {
		suite.Run(tc.name, func() {
			suite.config.SetInTest("logs_config.additional_endpoints", tc.value)
			suite.True(HasEndpointOTTLSelectors(suite.config))
			suite.config.SetInTest("logs_config.force_use_http", true)
			endpoints, err := BuildEndpoints(suite.config, HTTPConnectivitySuccess, "test-track", "test-proto", "test-source")
			suite.Require().NoError(err)
			suite.Require().True(endpoints.UseHTTP)
			suite.Require().Len(endpoints.Endpoints, 2)
			expression, configured, err := endpoints.Endpoints[1].OTTLSelector()
			suite.True(configured)
			if tc.invalid {
				suite.Error(err)
			} else {
				suite.NoError(err)
				suite.Equal(`body == "notice"`, expression)
			}
		})
	}
}

func (suite *EndpointsTestSuite) TestIsReliableDefaultTrue() {
	var (
		endpoints *Endpoints
		err       error
	)

	suite.config.SetInTest("logs_config.additional_endpoints", []map[string]interface{}{{"host": "a", "api_key": "1"}, {"host": "b", "api_key": "2", "is_reliable": true}, {"host": "c", "api_key": "3", "is_reliable": false}})

	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.NoError(err)
	suite.Len(endpoints.Endpoints, 4)
	suite.Len(endpoints.GetUnReliableEndpoints(), 1)
	suite.Equal("c", endpoints.GetUnReliableEndpoints()[0].Host)
	suite.Len(endpoints.GetReliableEndpoints(), 3)
}

func (suite *EndpointsTestSuite) TestAdditionalEndpointsUseSSLTCPMainEndpointTrue() {
	var (
		endpoints *Endpoints
		err       error
	)

	suite.config.SetInTest("logs_config.logs_no_ssl", true)
	suite.config.SetInTest("logs_config.logs_dd_url", "rand_url.com:1")

	suite.config.SetInTest("logs_config.additional_endpoints", []map[string]interface{}{{"host": "a", "api_key": "1"}, {"host": "b", "api_key": "2", "use_ssl": true}, {"host": "c", "api_key": "3", "use_ssl": false}})

	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	suite.Len(endpoints.Endpoints, 4)
	suite.False(endpoints.Endpoints[1].UseSSL())
	suite.True(endpoints.Endpoints[2].UseSSL())
	suite.False(endpoints.Endpoints[3].UseSSL())
}

func (suite *EndpointsTestSuite) TestAdditionalEndpointsUseSSLTCPMainEndpointFalse() {
	var (
		endpoints *Endpoints
		err       error
	)

	suite.config.SetInTest("logs_config.logs_no_ssl", false)
	suite.config.SetInTest("logs_config.logs_dd_url", "rand_url.com:1")

	suite.config.SetInTest("logs_config.additional_endpoints", []map[string]interface{}{{"host": "a", "api_key": "1"}, {"host": "b", "api_key": "2", "use_ssl": true}, {"host": "c", "api_key": "3", "use_ssl": false}})

	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivityFailure, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	suite.Len(endpoints.Endpoints, 4)
	suite.True(endpoints.Endpoints[1].UseSSL())
	suite.True(endpoints.Endpoints[2].UseSSL())
	suite.False(endpoints.Endpoints[3].UseSSL())
}

func (suite *EndpointsTestSuite) TestAdditionalEndpointsUseSSLHTTPMainEndpointTrue() {
	var (
		endpoints *Endpoints
		err       error
	)

	suite.config.SetInTest("logs_config.logs_no_ssl", true)
	suite.config.SetInTest("logs_config.use_http", true)
	suite.config.SetInTest("logs_config.logs_dd_url", "http://rand_url.com:1")

	suite.config.SetInTest("logs_config.additional_endpoints", []map[string]interface{}{{"host": "a", "api_key": "1"}, {"host": "b", "api_key": "2", "use_ssl": true}, {"host": "c", "api_key": "3", "use_ssl": false}})

	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivitySuccess, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	suite.Len(endpoints.Endpoints, 4)
	suite.False(endpoints.Endpoints[1].UseSSL())
	suite.True(endpoints.Endpoints[2].UseSSL())
	suite.False(endpoints.Endpoints[3].UseSSL())
}

func (suite *EndpointsTestSuite) TestAdditionalEndpointsUseSSLHTTPMainEndpointFalse() {
	var (
		endpoints *Endpoints
		err       error
	)

	suite.config.SetInTest("logs_config.logs_no_ssl", false)
	suite.config.SetInTest("logs_config.use_http", true)
	suite.config.SetInTest("logs_config.logs_dd_url", "http://rand_url.com:1")

	suite.config.SetInTest("logs_config.additional_endpoints", []map[string]interface{}{{"host": "a", "api_key": "1"}, {"host": "b", "api_key": "2", "use_ssl": true}, {"host": "c", "api_key": "3", "use_ssl": false}})

	endpoints, err = BuildEndpoints(suite.config, HTTPConnectivitySuccess, "test-track", "test-proto", "test-source")
	suite.Nil(err)
	suite.Len(endpoints.Endpoints, 4)
	suite.False(endpoints.Endpoints[1].UseSSL())
	suite.True(endpoints.Endpoints[2].UseSSL())
	suite.False(endpoints.Endpoints[3].UseSSL())
}

func (suite *EndpointsTestSuite) TestMainApiKeyRotation() {
	suite.config.SetInTest("api_key", "1234")
	logsConfig := defaultLogsConfigKeys(suite.config)

	tcp := newTCPEndpoint(logsConfig, true)
	http := newHTTPEndpoint(logsConfig, true)

	suite.Equal("1234", tcp.GetAPIKey())
	suite.Equal("1234", http.GetAPIKey())

	// change API key at runtime
	suite.config.SetInTest("api_key", "5678")
	suite.Equal("5678", tcp.GetAPIKey())
	suite.Equal("5678", http.GetAPIKey())
}

func (suite *EndpointsTestSuite) TestLogCompressionKind() {
	suite.config.SetInTest("logs_config.compression_kind", "gzip")
	logsConfig := defaultLogsConfigKeys(suite.config)
	suite.Equal(logsConfig.compressionKind(), "gzip")

	suite.config.SetInTest("logs_config.compression_kind", "zstd")
	suite.Equal(logsConfig.compressionKind(), "zstd")

	suite.config.SetInTest("logs_config.compression_kind", "")
	suite.Equal(logsConfig.compressionKind(), constants.DefaultLogCompressionKind)

	// Invalid compression should fall back to the default log agent compression kind
	suite.config.SetInTest("logs_config.compression_kind", "notgzip")
	suite.Equal(logsConfig.compressionKind(), constants.DefaultLogCompressionKind)
}

func (suite *EndpointsTestSuite) TestLogsConfigApiKeyRotation() {
	suite.config.SetInTest("api_key", "abcd")
	suite.config.SetInTest("logs_config.api_key", "1234")
	logsConfig := defaultLogsConfigKeys(suite.config)

	tcp := newTCPEndpoint(logsConfig, true)
	http := newHTTPEndpoint(logsConfig, true)

	suite.Equal("1234", tcp.GetAPIKey())
	suite.Equal("1234", http.GetAPIKey())

	// change API key at runtime
	suite.config.SetInTest("api_key", "5678")
	suite.Equal("1234", tcp.GetAPIKey())
	suite.Equal("1234", http.GetAPIKey())

	// change API key at runtime
	suite.config.SetInTest("logs_config.api_key", "5678")
	suite.Equal("5678", tcp.GetAPIKey())
	suite.Equal("5678", http.GetAPIKey())
}

func (suite *EndpointsTestSuite) TestEndpointOnUpdate() {
	loadAdditionalEndpoints := map[string]func(Endpoint, *LogsConfigKeys) []Endpoint{
		"http": func(main Endpoint, l *LogsConfigKeys) []Endpoint {
			return loadHTTPAdditionalEndpoints(main, l, "", "", "", true)
		},
		"tcp": func(main Endpoint, l *LogsConfigKeys) []Endpoint { return loadTCPAdditionalEndpoints(main, l, true) },
	}

	for endpointType, additionalEndpointsLoader := range loadAdditionalEndpoints {
		suite.Run(endpointType, func() {
			logsConfig := defaultLogsConfigKeys(suite.config)

			// We configure 3 endpoints: 1 main + 2 additional
			suite.config.SetInTest("api_key", "top_key")
			suite.config.SetInTest("logs_config.api_key", "1234")
			suite.config.SetInTest("logs_config.additional_endpoints", `[{
			"api_key":           "abcd",
			"Host":              "localhost1",
			"Port":              1234,
			"is_reliable":       true,
			"use_compression":   true,
			"compression_level": 12
			},
			{
			"api_key":     "defg",
			"Host":        "localhost2",
			"Port":        5678,
			"use_ssl":     false,
			"is_reliable": false
			}]`)

			mainEndpoint := newHTTPEndpoint(logsConfig, true)
			additionalEndpoints := additionalEndpointsLoader(mainEndpoint, logsConfig)
			suite.Suite.Require().Len(additionalEndpoints, 2)

			suite.Equal("1234", mainEndpoint.GetAPIKey())
			suite.Equal("abcd", additionalEndpoints[0].GetAPIKey())
			suite.Equal("defg", additionalEndpoints[1].GetAPIKey())

			// Setting new values in the config will notify the endpoints and update them
			suite.config.SetInTest("logs_config.api_key", "1234_updated")
			suite.config.SetInTest("logs_config.additional_endpoints", `[{
			"api_key":           "abcd_updated",
			"Host":              "localhost1",
			"Port":              1234,
			"is_reliable":       true,
			"use_compression":   true,
			"compression_level": 12
			},
			{
			"api_key":     "defg_updated",
			"Host":        "localhost2",
			"Port":        5678,
			"use_ssl":     false,
			"is_reliable": false
			}]`)

			suite.Equal("1234_updated", mainEndpoint.GetAPIKey())
			suite.Equal("abcd_updated", additionalEndpoints[0].GetAPIKey())
			suite.Equal("defg_updated", additionalEndpoints[1].GetAPIKey())

			// We trigger an unrelated update and verify that it was correctly ignored
			suite.config.SetInTest("api_key", "top_key_update")

			suite.Equal("1234_updated", mainEndpoint.GetAPIKey())
			suite.Equal("abcd_updated", additionalEndpoints[0].GetAPIKey())
			suite.Equal("defg_updated", additionalEndpoints[1].GetAPIKey())

			// We trigger an update with an invalid type. 'logs_config.api_key' is a
			// string setting, so a scalar like a float would be coerced to a string;
			// we use a slice, which cannot be coerced, to exercise the rejection path.
			suite.config.SetInTest("logs_config.api_key", []string{"0.1"})

			suite.Equal("1234_updated", mainEndpoint.GetAPIKey())
			suite.Equal("abcd_updated", additionalEndpoints[0].GetAPIKey())
			suite.Equal("defg_updated", additionalEndpoints[1].GetAPIKey())
		})
	}
}

func (suite *EndpointsTestSuite) TestHTTPAdditionalEndpointWaitsForDelegatedAuthWriteback() {
	logsConfig := defaultLogsConfigKeys(suite.config)
	suite.config.SetInTest("logs_config.additional_endpoints", `[{
		"api_key": "DELA[some-org-uuid, aws]",
		"host": "localhost1",
		"port": 1234
	}]`)

	endpoints := loadHTTPAdditionalEndpoints(Endpoint{}, logsConfig, "", "", "", true)
	suite.Require().Len(endpoints, 1)
	suite.Empty(endpoints[0].GetAPIKey())
	suite.True(endpoints[0].IsWaitingForDelegatedAuth())
	suite.True(endpoints[0].IsReliable())

	suite.config.SetInTest("logs_config.additional_endpoints", `[{
		"api_key": "resolved-real-key",
		"host": "localhost1",
		"port": 1234
	}]`)

	suite.Equal("resolved-real-key", endpoints[0].GetAPIKey())
	suite.False(endpoints[0].IsWaitingForDelegatedAuth())
	suite.True(endpoints[0].IsReliable())
}

func (suite *EndpointsTestSuite) TestHTTPAdditionalEndpointReconcilesWritebackBeforeSubscription() {
	logsConfig := defaultLogsConfigKeys(suite.config)
	suite.config.SetInTest("logs_config.additional_endpoints", `[{
		"api_key": "DELA[some-org-uuid, aws]",
		"host": "localhost1",
		"port": 1234
	}]`)

	endpoints := loadHTTPAdditionalEndpoints(Endpoint{}, logsConfig, "", "", "", false)
	suite.Require().Len(endpoints, 1)
	suite.True(endpoints[0].IsWaitingForDelegatedAuth())

	// Resolve the key after the endpoint snapshot but before callback registration.
	suite.config.SetInTest("logs_config.additional_endpoints", `[{
		"api_key": "resolved-real-key",
		"host": "localhost1",
		"port": 1234
	}]`)
	endpoints[0].onConfigUpdate(logsConfig)

	suite.Equal("resolved-real-key", endpoints[0].GetAPIKey())
	suite.False(endpoints[0].IsWaitingForDelegatedAuth())
}

func (suite *EndpointsTestSuite) TestInvalidAdditionalEndpointCredentialCannotBeRevived() {
	endpoint := Endpoint{credential: newEndpointCredential("old-key", false)}
	endpoint.credential.Store(&endpointCredential{pending: true, invalid: true})

	stored := endpoint.storeCredentialUnlessInvalid(&endpointCredential{apiKey: "stale-key"})

	suite.False(stored)
	credential := endpoint.credential.Load()
	suite.True(credential.invalid)
	suite.True(credential.pending)
	suite.Empty(credential.apiKey)
}

func (suite *EndpointsTestSuite) TestTCPAdditionalEndpointRejectsDelegatedAuth() {
	logsConfig := defaultLogsConfigKeys(suite.config)
	suite.config.SetInTest("logs_config.additional_endpoints", `[{
		"api_key": "DELA[some-org-uuid, aws]",
		"host": "localhost1",
		"port": 1234
	}]`)

	suite.Empty(loadTCPAdditionalEndpoints(Endpoint{}, logsConfig, true))
}

func (suite *EndpointsTestSuite) TestRuntimeDelegatedAuthModeChangeFailsClosed() {
	logsConfig := defaultLogsConfigKeys(suite.config)
	suite.config.SetInTest("logs_config.additional_endpoints", `[{
		"api_key": "static-key",
		"host": "localhost1",
		"port": 1234
	}]`)

	endpoints := loadHTTPAdditionalEndpoints(Endpoint{}, logsConfig, "", "", "", true)
	suite.Require().Len(endpoints, 1)

	suite.config.SetInTest("logs_config.additional_endpoints", `[{
		"api_key": "DELA[some-org-uuid, aws]",
		"host": "localhost1",
		"port": 1234
	}]`)

	suite.Empty(endpoints[0].GetAPIKey())
	suite.True(endpoints[0].IsWaitingForDelegatedAuth())
}

func (suite *EndpointsTestSuite) TestDelegatedAuthRouteChangeFailsClosed() {
	tests := []struct {
		name   string
		update string
	}{
		{
			name:   "port",
			update: `{"api_key":"resolved-key","host":"logs.datadoghq.com","port":8443,"use_ssl":true,"ProxyAddress":"proxy-a","path_prefix":"/a"}`,
		},
		{
			name:   "TLS",
			update: `{"api_key":"resolved-key","host":"logs.datadoghq.com","port":443,"use_ssl":false,"ProxyAddress":"proxy-a","path_prefix":"/a"}`,
		},
		{
			name:   "proxy",
			update: `{"api_key":"resolved-key","host":"logs.datadoghq.com","port":443,"use_ssl":true,"ProxyAddress":"proxy-b","path_prefix":"/a"}`,
		},
		{
			name:   "path",
			update: `{"api_key":"resolved-key","host":"logs.datadoghq.com","port":443,"use_ssl":true,"ProxyAddress":"proxy-a","path_prefix":"/b"}`,
		},
	}

	for _, test := range tests {
		suite.Run(test.name, func() {
			logsConfig := defaultLogsConfigKeys(suite.config)
			suite.config.SetInTest("logs_config.additional_endpoints", `[
				{"api_key":"DELA[org-a, aws]","host":"logs.datadoghq.com","port":443,"use_ssl":true,"ProxyAddress":"proxy-a","path_prefix":"/a"}
			]`)
			endpoints := loadHTTPAdditionalEndpoints(Endpoint{}, logsConfig, "", "", "", true)
			suite.Require().Len(endpoints, 1)

			suite.config.SetInTest("logs_config.additional_endpoints", "["+test.update+"]")

			suite.Empty(endpoints[0].GetAPIKey())
			suite.True(endpoints[0].IsWaitingForDelegatedAuth())
		})
	}
}

func (suite *EndpointsTestSuite) TestDelegatedAuthReorderFailsClosedForSharedHost() {
	logsConfig := defaultLogsConfigKeys(suite.config)
	suite.config.SetInTest("logs_config.additional_endpoints", `[
		{"api_key":"DELA[org-a, aws]","host":"shared.datadoghq.com","port":443},
		{"api_key":"DELA[org-b, aws]","host":"shared.datadoghq.com","port":443}
	]`)
	endpoints := loadHTTPAdditionalEndpoints(Endpoint{}, logsConfig, "", "", "", true)
	suite.Require().Len(endpoints, 2)

	suite.config.SetInTest("logs_config.additional_endpoints", `[
		{"api_key":"DELA[org-b, aws]","host":"shared.datadoghq.com","port":443},
		{"api_key":"DELA[org-a, aws]","host":"shared.datadoghq.com","port":443}
	]`)
	suite.config.SetInTest("logs_config.additional_endpoints", `[
		{"api_key":"resolved-b","host":"shared.datadoghq.com","port":443},
		{"api_key":"resolved-a","host":"shared.datadoghq.com","port":443}
	]`)

	for _, endpoint := range endpoints {
		suite.Empty(endpoint.GetAPIKey())
		suite.True(endpoint.IsWaitingForDelegatedAuth())
	}
}

func (suite *EndpointsTestSuite) TestResolvedDelegatedAuthReorderFailsClosedForSharedRoute() {
	logsConfig := defaultLogsConfigKeys(suite.config)
	suite.config.SetInTest("logs_config.additional_endpoints", `[
		{"api_key":"DELA[org-a, aws]","host":"shared.datadoghq.com","port":443},
		{"api_key":"DELA[org-b, aws]","host":"shared.datadoghq.com","port":443}
	]`)
	endpoints := loadHTTPAdditionalEndpoints(Endpoint{}, logsConfig, "", "", "", true)
	suite.Require().Len(endpoints, 2)

	suite.config.SetInTest("logs_config.additional_endpoints", `[
		{"api_key":"resolved-a","host":"shared.datadoghq.com","port":443},
		{"api_key":"resolved-b","host":"shared.datadoghq.com","port":443}
	]`)
	suite.Equal("resolved-a", endpoints[0].GetAPIKey())
	suite.Equal("resolved-b", endpoints[1].GetAPIKey())

	suite.config.SetInTest("logs_config.additional_endpoints", `[
		{"api_key":"resolved-b","host":"shared.datadoghq.com","port":443},
		{"api_key":"resolved-a","host":"shared.datadoghq.com","port":443}
	]`)
	for _, endpoint := range endpoints {
		suite.Empty(endpoint.GetAPIKey())
		suite.True(endpoint.IsWaitingForDelegatedAuth())
	}
}

func (suite *EndpointsTestSuite) TestPreResolvedEndpointReorderFailsClosedForSharedRoute() {
	logsConfig := defaultLogsConfigKeys(suite.config)
	suite.config.SetInTest("logs_config.additional_endpoints", `[
		{"api_key":"resolved-a","host":"shared.datadoghq.com","port":443},
		{"api_key":"resolved-b","host":"shared.datadoghq.com","port":443}
	]`)
	endpoints := loadHTTPAdditionalEndpoints(Endpoint{}, logsConfig, "", "", "", true)
	suite.Require().Len(endpoints, 2)
	suite.Empty(endpoints[0].delegatedAuthDirective)
	suite.Empty(endpoints[1].delegatedAuthDirective)

	suite.config.SetInTest("logs_config.additional_endpoints", `[
		{"api_key":"resolved-b","host":"shared.datadoghq.com","port":443},
		{"api_key":"resolved-a","host":"shared.datadoghq.com","port":443}
	]`)
	for _, endpoint := range endpoints {
		suite.Empty(endpoint.GetAPIKey())
		suite.True(endpoint.IsWaitingForDelegatedAuth())
	}
}

func (suite *EndpointsTestSuite) TestDuplicateHostAndDirectiveWithDifferentRoutesRemainIndependent() {
	logsConfig := defaultLogsConfigKeys(suite.config)
	suite.config.SetInTest("logs_config.additional_endpoints", `[
		{"api_key":"DELA[org-a, aws]","host":"shared.datadoghq.com","port":443},
		{"api_key":"DELA[org-a, aws]","host":"shared.datadoghq.com","port":8443}
	]`)
	endpoints := loadHTTPAdditionalEndpoints(Endpoint{}, logsConfig, "", "", "", true)
	suite.Require().Len(endpoints, 2)

	suite.config.SetInTest("logs_config.additional_endpoints", `[
		{"api_key":"resolved-a","host":"shared.datadoghq.com","port":443},
		{"api_key":"DELA[org-a, aws]","host":"shared.datadoghq.com","port":8443}
	]`)

	key, ready := endpoints[0].GetAPIKeyIfReady()
	suite.Equal("resolved-a", key)
	suite.True(ready)
	suite.True(endpoints[1].IsWaitingForDelegatedAuth())
}

func (suite *EndpointsTestSuite) TestRemovedDelegatedAuthEndpointFailsClosed() {
	logsConfig := defaultLogsConfigKeys(suite.config)
	suite.config.SetInTest("logs_config.additional_endpoints", `[
		{"api_key":"DELA[org-a, aws]","host":"logs.datadoghq.com","port":443}
	]`)
	endpoints := loadHTTPAdditionalEndpoints(Endpoint{}, logsConfig, "", "", "", true)
	suite.Require().Len(endpoints, 1)

	suite.config.SetInTest("logs_config.additional_endpoints", `[
		{"api_key":"resolved-a","host":"logs.datadoghq.com","port":443}
	]`)
	suite.Equal("resolved-a", endpoints[0].GetAPIKey())

	suite.config.SetInTest("logs_config.additional_endpoints", `[]`)
	suite.Empty(endpoints[0].GetAPIKey())
	suite.True(endpoints[0].IsWaitingForDelegatedAuth())
}

func (suite *EndpointsTestSuite) TestloadTCPAdditionalEndpoints() {
	jsonString := `[{
			"api_key":           "apiKey2",
			"Host":              "localhost1",
			"Port":              1234,
			"is_reliable":       true,
			"use_compression":   true,
			"compression_level": 12
		},
		{
			"api_key":     "apiKey3",
			"Host":        "localhost2",
			"Port":        5678,
			"use_ssl":     false,
			"is_reliable": false
		}]`
	suite.config.SetInTest("logs_config.additional_endpoints", jsonString)

	expected1 := Endpoint{
		credential:               newEndpointCredential("apiKey2", false),
		configSettingPath:        "logs_config.additional_endpoints",
		isAdditionalEndpoint:     true,
		additionalEndpointsIdx:   0,
		additionalEndpointsCount: 2,
		isReliable:               true,
		useSSL:                   true,
		Host:                     "localhost1",
		Port:                     1234,
		UseCompression:           true,
		CompressionLevel:         12,
	}
	expected2 := Endpoint{
		credential:               newEndpointCredential("apiKey3", false),
		configSettingPath:        "logs_config.additional_endpoints",
		isAdditionalEndpoint:     true,
		additionalEndpointsIdx:   1,
		additionalEndpointsCount: 2,
		isReliable:               false,
		Host:                     "localhost2",
		Port:                     5678,
	}

	main := Endpoint{useSSL: true}
	logsConfig := defaultLogsConfigKeys(suite.config)
	endpoints := loadTCPAdditionalEndpoints(main, logsConfig, true)

	suite.Suite.Require().Len(endpoints, 2)
	compareEndpoint(suite.T(), expected1, endpoints[0])
	compareEndpoint(suite.T(), expected2, endpoints[1])
}

func (suite *EndpointsTestSuite) TestloadHTTPAdditionalEndpoints() {
	jsonString := `[{
			"api_key":           "apiKey2",
			"Host":              "localhost1",
			"Port":              1234,
			"is_reliable":       true,
			"version":           123
		},
		{
			"api_key":     "apiKey3",
			"Host":        "localhost2",
			"Port":        5678,
			"use_ssl":     false,
			"is_reliable": false
		}]`
	suite.config.SetInTest("logs_config.additional_endpoints", jsonString)
	suite.config.SetInTest("logs_config.compression_kind", "gzip") // has to set explicit compression kind to avoid fallback to defaults compression configs when additional endpoints are present

	expected1 := Endpoint{
		credential:               newEndpointCredential("apiKey2", false),
		configSettingPath:        "logs_config.additional_endpoints",
		isAdditionalEndpoint:     true,
		additionalEndpointsIdx:   0,
		additionalEndpointsCount: 2,
		isReliable:               true,
		useSSL:                   true,
		Host:                     "localhost1",
		Port:                     1234,
		UseCompression:           true, // compression from main overwrite the config
		CompressionLevel:         123,
		Version:                  123,
	}
	expected2 := Endpoint{
		credential:               newEndpointCredential("apiKey3", false),
		configSettingPath:        "logs_config.additional_endpoints",
		isAdditionalEndpoint:     true,
		additionalEndpointsIdx:   1,
		additionalEndpointsCount: 2,
		isReliable:               false,
		Host:                     "localhost2",
		Port:                     5678,
		UseCompression:           true,
		CompressionLevel:         123,
		Version:                  EPIntakeVersion2,
		// Those are enforce when EPIntakeVersion2 is used
		TrackType: "some track type",
		Protocol:  "some intake protocol",
		Origin:    "some intake origin",
	}

	main := Endpoint{
		useSSL:           true,
		UseCompression:   true,
		CompressionLevel: 123,
		Version:          EPIntakeVersion2,
	}

	logsConfig := defaultLogsConfigKeys(suite.config)
	endpoints := loadHTTPAdditionalEndpoints(
		main,
		logsConfig,
		"some track type",
		"some intake protocol",
		"some intake origin",
		true,
	)

	suite.Suite.Require().Len(endpoints, 2)
	compareEndpoint(suite.T(), expected1, endpoints[0])
	compareEndpoint(suite.T(), expected2, endpoints[1])
}

func (suite *EndpointsTestSuite) TestCompressionKindWithAdditionalEndpoints() {
	tests := []struct {
		name                string
		additionalEndpoints string
		compressionKind     string
		expectedMain        EndpointCompressionOptions
	}{
		{
			name:                "No additional endpoints - use default",
			additionalEndpoints: "",
			expectedMain: EndpointCompressionOptions{
				CompressionKind:  ZstdCompressionKind,
				CompressionLevel: ZstdCompressionLevel,
			},
		},
		{
			name:                "Additional endpoints without explicit compression - fallback to gzip",
			additionalEndpoints: `[{"api_key":"foo","host":"bar"}]`,
			expectedMain: EndpointCompressionOptions{
				CompressionKind:  GzipCompressionKind,
				CompressionLevel: GzipCompressionLevel,
			},
		},
		{
			name:                "Additional endpoints with explicit compression - use configured",
			additionalEndpoints: `[{"api_key":"foo","host":"bar"}]`,
			compressionKind:     "zstd",
			expectedMain: EndpointCompressionOptions{
				CompressionKind:  ZstdCompressionKind,
				CompressionLevel: ZstdCompressionLevel,
			},
		},
	}

	for _, tt := range tests {
		suite.Run(tt.name, func() {
			logsConfig := defaultLogsConfigKeys(suite.config)

			// Setup test config
			if tt.additionalEndpoints != "" {
				suite.config.SetInTest("logs_config.additional_endpoints", tt.additionalEndpoints)
			}
			if tt.compressionKind != "" {
				suite.config.SetInTest("logs_config.compression_kind", tt.compressionKind)
			}

			endpoints, err := BuildHTTPEndpointsWithConfig(
				suite.config,
				logsConfig,
				"", "", "", "",
			)
			suite.Nil(err)
			suite.Equal(tt.expectedMain.CompressionKind, endpoints.Main.CompressionKind)
			suite.Equal(tt.expectedMain.CompressionLevel, endpoints.Main.CompressionLevel)
		})
	}
}

func (suite *EndpointsTestSuite) TestMRFApiKeyUpdate() {
	testEntries := []struct {
		name           string
		endpointGetter func(cfg model.Reader) (*Endpoints, error)
	}{
		{
			name: "HTTP",
			endpointGetter: func(cfg model.Reader) (*Endpoints, error) {
				return BuildHTTPEndpoints(cfg, "", "", "")
			},
		},
		{
			name: "TCP",
			endpointGetter: func(cfg model.Reader) (*Endpoints, error) {
				return buildTCPEndpoints(cfg, defaultLogsConfigKeys(cfg), true)
			},
		},
	}

	for _, tt := range testEntries {
		suite.Run(tt.name, func() {
			suite.config.SetInTest("multi_region_failover.enabled", true)
			suite.config.SetInTest("multi_region_failover.site", "mrf_fake_site.com:12")
			suite.config.SetInTest("multi_region_failover.api_key", "1234")

			endpoints, err := tt.endpointGetter(suite.config)
			suite.Nil(err)

			mrfFound := false
			for _, endpoint := range endpoints.Endpoints {
				if endpoint.IsMRF {
					suite.False(mrfFound, "multiple MRF endpoints found")
					mrfFound = true
				}
			}
			suite.True(mrfFound, "MRF endpoint not found among endpoints")

			// update mrf API key
			suite.config.SetInTest("multi_region_failover.api_key", "5678")

			for _, endpoint := range endpoints.Endpoints {
				if endpoint.IsMRF {
					suite.Equal("5678", endpoint.GetAPIKey())
					break
				}
			}
		})
	}
}

func (suite *EndpointsTestSuite) TestConnectionResetIntervalInheritedByAdditionalEndpoints() {
	suite.config.SetInTest("logs_config.connection_reset_interval", 600)

	suite.config.SetInTest("logs_config.additional_endpoints", []map[string]interface{}{
		{
			"host":    "additional.endpoint",
			"api_key": "456",
		},
	})

	logsConfig := defaultLogsConfigKeys(suite.config)

	suite.Run("TCP additional endpoints inherit connection_reset_interval from main", func() {
		main := newTCPEndpoint(logsConfig, false)
		suite.Equal(600*time.Second, main.ConnectionResetInterval)

		endpoints := loadTCPAdditionalEndpoints(main, logsConfig, false)
		suite.Require().Len(endpoints, 1)
		suite.Equal(600*time.Second, endpoints[0].ConnectionResetInterval)
	})

	suite.Run("HTTP additional endpoints inherit connection_reset_interval from main", func() {
		main := newHTTPEndpoint(logsConfig, false)
		suite.Equal(600*time.Second, main.ConnectionResetInterval)

		endpoints := loadHTTPAdditionalEndpoints(main, logsConfig, "", "", "", false)
		suite.Require().Len(endpoints, 1)
		suite.Equal(600*time.Second, endpoints[0].ConnectionResetInterval)
	})
}

func (suite *EndpointsTestSuite) TestConnectionResetIntervalPerEndpointOverride() {
	suite.config.SetInTest("logs_config.connection_reset_interval", 600)

	suite.config.SetInTest("logs_config.additional_endpoints", `[
		{"api_key": "456", "host": "additional.endpoint", "connection_reset_interval": 300}
	]`)

	logsConfig := defaultLogsConfigKeys(suite.config)

	suite.Run("TCP additional endpoint overrides connection_reset_interval", func() {
		main := newTCPEndpoint(logsConfig, false)
		endpoints := loadTCPAdditionalEndpoints(main, logsConfig, false)
		suite.Require().Len(endpoints, 1)
		suite.Equal(300*time.Second, endpoints[0].ConnectionResetInterval)
	})

	suite.Run("HTTP additional endpoint overrides connection_reset_interval", func() {
		main := newHTTPEndpoint(logsConfig, false)
		endpoints := loadHTTPAdditionalEndpoints(main, logsConfig, "", "", "", false)
		suite.Require().Len(endpoints, 1)
		suite.Equal(300*time.Second, endpoints[0].ConnectionResetInterval)
	})
}

func (suite *EndpointsTestSuite) TestConnectionResetIntervalZeroWhenNotConfigured() {
	suite.config.SetInTest("logs_config.additional_endpoints", []map[string]interface{}{
		{
			"host":    "additional.endpoint",
			"api_key": "456",
		},
	})

	logsConfig := defaultLogsConfigKeys(suite.config)

	suite.Run("TCP additional endpoints get zero when main is zero", func() {
		main := newTCPEndpoint(logsConfig, false)
		suite.Equal(time.Duration(0), main.ConnectionResetInterval)

		endpoints := loadTCPAdditionalEndpoints(main, logsConfig, false)
		suite.Require().Len(endpoints, 1)
		suite.Equal(time.Duration(0), endpoints[0].ConnectionResetInterval)
	})

	suite.Run("HTTP additional endpoints get zero when main is zero", func() {
		main := newHTTPEndpoint(logsConfig, false)
		suite.Equal(time.Duration(0), main.ConnectionResetInterval)

		endpoints := loadHTTPAdditionalEndpoints(main, logsConfig, "", "", "", false)
		suite.Require().Len(endpoints, 1)
		suite.Equal(time.Duration(0), endpoints[0].ConnectionResetInterval)
	})
}

func (suite *EndpointsTestSuite) TestConnectionResetIntervalExplicitZeroDisables() {
	suite.config.SetInTest("logs_config.connection_reset_interval", 600)

	suite.config.SetInTest("logs_config.additional_endpoints", `[
		{"api_key": "456", "host": "additional.endpoint", "connection_reset_interval": 0}
	]`)

	logsConfig := defaultLogsConfigKeys(suite.config)

	suite.Run("TCP additional endpoint with explicit zero disables reset", func() {
		main := newTCPEndpoint(logsConfig, false)
		suite.Equal(600*time.Second, main.ConnectionResetInterval)

		endpoints := loadTCPAdditionalEndpoints(main, logsConfig, false)
		suite.Require().Len(endpoints, 1)
		suite.Equal(time.Duration(0), endpoints[0].ConnectionResetInterval)
	})

	suite.Run("HTTP additional endpoint with explicit zero disables reset", func() {
		main := newHTTPEndpoint(logsConfig, false)
		suite.Equal(600*time.Second, main.ConnectionResetInterval)

		endpoints := loadHTTPAdditionalEndpoints(main, logsConfig, "", "", "", false)
		suite.Require().Len(endpoints, 1)
		suite.Equal(time.Duration(0), endpoints[0].ConnectionResetInterval)
	})
}

func (suite *EndpointsTestSuite) TestMRFHTTPEndpointConnectionResetInterval() {
	suite.config.SetInTest("api_key", "123")
	suite.config.SetInTest("logs_config.connection_reset_interval", 600)
	suite.config.SetInTest("multi_region_failover.enabled", true)
	suite.config.SetInTest("multi_region_failover.site", "mrf_fake_site.com:12")
	suite.config.SetInTest("multi_region_failover.api_key", "mrf_key")

	endpoints, err := BuildHTTPEndpoints(suite.config, "", "", "")
	suite.Nil(err)

	mrfFound := false
	for _, endpoint := range endpoints.Endpoints {
		if endpoint.IsMRF {
			mrfFound = true
			suite.Equal(600*time.Second, endpoint.ConnectionResetInterval,
				"HTTP MRF endpoint should inherit connection_reset_interval from config")
		}
	}
	suite.True(mrfFound, "MRF endpoint not found")
}

func TestAwaitsDelegatedAuthKey(t *testing.T) {
	const directive = "DELA[org-uuid, aws]"

	pending := NewEndpoint(directive, "logs_config.additional_endpoints", "intake", 443, EmptyPathPrefix, true)
	assert.True(t, pending.AwaitsDelegatedAuthKey(), "pending on the write-back setting")

	for _, key := range []string{
		model.DelaCWSEndpointsKey,
		model.DelaComplianceEndpointsKey,
		model.DelaActivityDumpEndpointsKey,
		model.DelaAgentTelemetryEndpointsKey,
		model.DelaNetworkPcapEndpointsKey,
	} {
		pending := NewEndpoint(directive, key, "intake", 443, EmptyPathPrefix, true)
		assert.True(t, pending.AwaitsDelegatedAuthKey(), "pending on the %s write-back setting", key)
	}

	// Unregistered settings never receive delegated-auth write-back.
	other := NewEndpoint(directive, "unregistered.additional_endpoints", "intake", 443, EmptyPathPrefix, true)
	assert.False(t, other.AwaitsDelegatedAuthKey(), "nothing writes keys back to this setting")

	disabled := NewEndpoint(directive, "logs_config.additional_endpoints", "intake", 443, EmptyPathPrefix, true)
	disabled.credential.Store(&endpointCredential{pending: true, invalid: true})
	assert.False(t, disabled.AwaitsDelegatedAuthKey(), "disabled until restart")

	static := NewEndpoint("static-key", "logs_config.additional_endpoints", "intake", 443, EmptyPathPrefix, true)
	assert.False(t, static.AwaitsDelegatedAuthKey(), "already has a key")
}

func TestEndpointsTestSuite(t *testing.T) {
	suite.Run(t, new(EndpointsTestSuite))
}
