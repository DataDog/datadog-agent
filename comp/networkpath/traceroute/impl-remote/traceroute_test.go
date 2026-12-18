// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package remoteimpl

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	sysprobeconfig "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"
	"github.com/DataDog/datadog-agent/pkg/networkpath/payload"
	"github.com/DataDog/datadog-agent/pkg/networkpath/traceroute/config"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
)

type mockRoundTripper struct {
	statusCode      int
	capturedRequest *http.Request
}

func (m *mockRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	m.capturedRequest = req

	return &http.Response{
		StatusCode: m.statusCode,
		Body:       http.NoBody,
		Header:     make(http.Header),
	}, nil
}

type mockTransport struct {
	RoundTripFunc func(req *http.Request) (*http.Response, error)
}

func (m *mockTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return m.RoundTripFunc(req)
}

func TestGetTraceroute(t *testing.T) {
	hostnameComponent, _ := hostnameinterface.NewMock("test-agent-hostname")

	expectedDest := payload.NetworkPathDestination{
		Hostname: "example.com",
		Port:     80,
	}

	expectedPath := payload.NetworkPath{
		Timestamp:   1234567890,
		Protocol:    payload.ProtocolTCP,
		Destination: expectedDest,
	}

	jsonBytes, err := json.Marshal(expectedPath)
	require.NoError(t, err)

	// Update expectedPath with the expected source hostname
	expectedPath.Source.Hostname = "test-agent-hostname"

	client := &http.Client{
		Transport: &mockTransport{
			RoundTripFunc: func(req *http.Request) (*http.Response, error) {
				assert.Contains(t, req.URL.Path, "/traceroute/example.com")
				assert.Equal(t, clientID, req.URL.Query().Get("client_id"))
				assert.Equal(t, "80", req.URL.Query().Get("port"))
				assert.Equal(t, "TCP", req.URL.Query().Get("protocol"))

				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader(jsonBytes)),
					Header:     make(http.Header),
				}, nil
			},
		},
	}

	cfg := config.Config{
		DestHostname: "example.com",
		DestPort:     80,
		Protocol:     payload.ProtocolTCP,
		Timeout:      5 * time.Second,
		MaxTTL:       30,
	}

	rt := &remoteTraceroute{sysprobeClient: client, log: logmock.New(t), hostname: hostnameComponent}
	path, err := rt.Run(context.Background(), cfg)
	require.NoError(t, err)
	assert.Equal(t, expectedPath, path)
}

func TestGetTracerouteError(t *testing.T) {
	hostnameComponent, _ := hostnameinterface.NewMock("test-agent-hostname")

	client := &http.Client{
		Transport: &mockTransport{
			RoundTripFunc: func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Body:       io.NopCloser(bytes.NewReader([]byte("internal server error"))),
					Header:     make(http.Header),
				}, nil
			},
		},
	}

	cfg := config.Config{
		DestHostname: "example.com",
		DestPort:     80,
		Protocol:     payload.ProtocolTCP,
	}

	rt := &remoteTraceroute{sysprobeClient: client, log: logmock.New(t), hostname: hostnameComponent}
	_, err := rt.Run(context.Background(), cfg)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "traceroute request failed")
}

func TestGetTracerouteInvalidJSON(t *testing.T) {
	hostnameComponent, _ := hostnameinterface.NewMock("test-agent-hostname")

	client := &http.Client{
		Transport: &mockTransport{
			RoundTripFunc: func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader([]byte("invalid json"))),
					Header:     make(http.Header),
				}, nil
			},
		},
	}

	cfg := config.Config{
		DestHostname: "example.com",
		DestPort:     80,
		Protocol:     payload.ProtocolTCP,
	}

	rt := &remoteTraceroute{sysprobeClient: client, log: logmock.New(t), hostname: hostnameComponent}
	_, err := rt.Run(context.Background(), cfg)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "error unmarshalling response")
}

func TestGetTracerouteStructuredError(t *testing.T) {
	tests := []struct {
		name         string
		errorCode    payload.TracerouteErrorCode
		errorMessage string
		expectedCode payload.TracerouteErrorCode
	}{
		{"DNS error", payload.TracerouteErrCodeDNS, "Failed to resolve the host name.", payload.TracerouteErrCodeDNS},
		{"timeout error", payload.TracerouteErrCodeTimeout, "The request timed out.", payload.TracerouteErrCodeTimeout},
		{"connection refused", payload.TracerouteErrCodeConnRefused, "The connection was refused by the remote host.", payload.TracerouteErrCodeConnRefused},
		{"host unreachable", payload.TracerouteErrCodeHostUnreach, "The remote host is unreachable.", payload.TracerouteErrCodeHostUnreach},
		{"network unreachable", payload.TracerouteErrCodeNetUnreach, "The remote server network is unreachable.", payload.TracerouteErrCodeNetUnreach},
		{"unknown error", payload.TracerouteErrCodeUnknown, "An unknown error occurred.", payload.TracerouteErrCodeUnknown},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hostnameComponent, _ := hostnameinterface.NewMock("test-agent-hostname")

			errResp := payload.TracerouteErrorResponse{Code: tt.errorCode, Message: tt.errorMessage}
			jsonBytes, err := json.Marshal(errResp)
			require.NoError(t, err)

			client := &http.Client{
				Transport: &mockTransport{
					RoundTripFunc: func(_ *http.Request) (*http.Response, error) {
						return &http.Response{
							StatusCode: http.StatusInternalServerError,
							Body:       io.NopCloser(bytes.NewReader(jsonBytes)),
							Header:     make(http.Header),
						}, nil
					},
				},
			}

			cfg := config.Config{
				DestHostname: "example.com",
				DestPort:     80,
				Protocol:     payload.ProtocolTCP,
			}

			rt := &remoteTraceroute{sysprobeClient: client, log: logmock.New(t), hostname: hostnameComponent}
			_, err = rt.Run(context.Background(), cfg)
			require.Error(t, err)

			var trErr *payload.TracerouteError
			require.ErrorAs(t, err, &trErr)
			assert.Equal(t, tt.expectedCode, trErr.Code)
			assert.Equal(t, tt.errorMessage, trErr.Message)
		})
	}
}

func TestGetTracerouteSACKNotSupported(t *testing.T) {
	const sackMessage = "sack traceroute failed: ReceiveProbe() failed: SACK not supported for this target/source: endpoint returned SACK-permitted but found no SACK options: sackDriver found no SACK options"
	const standardMessage = "SACK is not supported for this target/source."

	tests := []struct {
		name         string
		errorCode    payload.TracerouteErrorCode
		errorMessage string
		expectedCode payload.TracerouteErrorCode
		expectedMsg  string
	}{
		{
			name:         "SACK_NOT_SUPPORTED code is remapped with standard message",
			errorCode:    payload.TracerouteErrCodeSACKNotSupported,
			errorMessage: sackMessage,
			expectedCode: payload.TracerouteErrCodeSACKNotSupported,
			expectedMsg:  standardMessage,
		},
		{
			name:         "UNKNOWN code with SACK not supported message is remapped",
			errorCode:    payload.TracerouteErrCodeUnknown,
			errorMessage: sackMessage,
			expectedCode: payload.TracerouteErrCodeSACKNotSupported,
			expectedMsg:  standardMessage,
		},
		{
			name:         "UNKNOWN code with found no SACK options message is remapped",
			errorCode:    payload.TracerouteErrCodeUnknown,
			errorMessage: "endpoint returned SACK-permitted but found no SACK options",
			expectedCode: payload.TracerouteErrCodeSACKNotSupported,
			expectedMsg:  standardMessage,
		},
		{
			name:         "UNKNOWN code with unrelated message is not remapped",
			errorCode:    payload.TracerouteErrCodeUnknown,
			errorMessage: "some other unknown error",
			expectedCode: payload.TracerouteErrCodeUnknown,
			expectedMsg:  "some other unknown error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hostnameComponent, _ := hostnameinterface.NewMock("test-agent-hostname")

			errResp := payload.TracerouteErrorResponse{Code: tt.errorCode, Message: tt.errorMessage}
			jsonBytes, err := json.Marshal(errResp)
			require.NoError(t, err)

			client := &http.Client{
				Transport: &mockTransport{
					RoundTripFunc: func(_ *http.Request) (*http.Response, error) {
						return &http.Response{
							StatusCode: http.StatusInternalServerError,
							Body:       io.NopCloser(bytes.NewReader(jsonBytes)),
							Header:     make(http.Header),
						}, nil
					},
				},
			}

			cfg := config.Config{
				DestHostname: "example.com",
				DestPort:     80,
				Protocol:     payload.ProtocolTCP,
			}

			rt := &remoteTraceroute{sysprobeClient: client, log: logmock.New(t), hostname: hostnameComponent}
			_, err = rt.Run(context.Background(), cfg)
			require.Error(t, err)

			var trErr *payload.TracerouteError
			require.ErrorAs(t, err, &trErr)
			assert.Equal(t, tt.expectedCode, trErr.Code)
			assert.Equal(t, tt.expectedMsg, trErr.Message)
		})
	}
}

func TestGetTraceroutePlainTextErrorFallback(t *testing.T) {
	hostnameComponent, _ := hostnameinterface.NewMock("test-agent-hostname")

	client := &http.Client{
		Transport: &mockTransport{
			RoundTripFunc: func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Body:       io.NopCloser(bytes.NewReader([]byte("plain text error"))),
					Header:     make(http.Header),
				}, nil
			},
		},
	}

	cfg := config.Config{
		DestHostname: "example.com",
		DestPort:     80,
		Protocol:     payload.ProtocolTCP,
	}

	rt := &remoteTraceroute{sysprobeClient: client, log: logmock.New(t), hostname: hostnameComponent}
	_, err := rt.Run(context.Background(), cfg)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "traceroute request failed")
	assert.Contains(t, err.Error(), "plain text error")
}

func TestGetTracerouteURL(t *testing.T) {
	tests := []struct {
		name                            string
		host                            string
		clientID                        string
		port                            uint16
		protocol                        payload.Protocol
		tcpMethod                       payload.TCPMethod
		tcpSynParisTracerouteMode       bool
		disableWindowsDriver            bool
		reverseDNS                      bool
		disableSourcePublicIPCollection bool
		maxTTL                          uint8
		timeout                         time.Duration
		tracerouteQueries               int
		e2eQueries                      int
		expectedParams                  map[string]string
	}{
		{
			name:                            "validate URL",
			host:                            "google.com",
			clientID:                        "test-client",
			port:                            80,
			protocol:                        payload.ProtocolTCP,
			tcpMethod:                       payload.TCPConfigPreferSACK,
			tcpSynParisTracerouteMode:       true,
			disableWindowsDriver:            false,
			reverseDNS:                      true,
			disableSourcePublicIPCollection: false,
			maxTTL:                          30,
			timeout:                         5 * time.Second,
			tracerouteQueries:               3,
			e2eQueries:                      50,
			expectedParams: map[string]string{
				"client_id":                           "test-client",
				"port":                                "80",
				"max_ttl":                             "30",
				"timeout":                             "5000000000",
				"protocol":                            "TCP",
				"tcp_method":                          "prefer_sack",
				"tcp_syn_paris_traceroute_mode":       "true",
				"reverse_dns":                         "true",
				"disable_source_public_ip_collection": "false",
				"traceroute_queries":                  "3",
				"e2e_queries":                         "50",
				"disable_windows_driver":              "false",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a mock HTTP client that captures the request
			mockTransport := &mockRoundTripper{
				statusCode: http.StatusOK,
			}
			mockClient := &http.Client{
				Transport: mockTransport,
			}

			hostnameComponent, _ := hostnameinterface.NewMock("test-agent-hostname")
			rt := &remoteTraceroute{sysprobeClient: mockClient, log: logmock.New(t), hostname: hostnameComponent}
			_, err := rt.getTracerouteFromSysProbe(
				context.TODO(),
				tt.clientID,
				tt.host,
				tt.port,
				tt.protocol,
				tt.tcpMethod,
				tt.tcpSynParisTracerouteMode,
				tt.disableWindowsDriver,
				tt.reverseDNS,
				tt.disableSourcePublicIPCollection,
				tt.maxTTL,
				tt.timeout,
				tt.tracerouteQueries,
				tt.e2eQueries,
			)

			require.NoError(t, err)
			require.NotNil(t, mockTransport.capturedRequest, "HTTP request should have been captured")

			capturedURL := mockTransport.capturedRequest.URL
			require.NotNil(t, capturedURL, "Captured request should have a URL")

			expectedPathPrefix := "/traceroute/" + tt.host
			assert.Contains(t, capturedURL.Path, expectedPathPrefix, "URL path should contain the host")
			assert.Equal(t, "GET", mockTransport.capturedRequest.Method, "Should use GET method")
			assert.Equal(t, "application/json", mockTransport.capturedRequest.Header.Get("Accept"), "Should set Accept header")

			query := capturedURL.Query()

			expectedParamCount := len(tt.expectedParams)
			actualParamCount := len(query)
			assert.Equal(t, expectedParamCount, actualParamCount, "Should have exactly %d query parameters", expectedParamCount)

			for key, expectedValue := range tt.expectedParams {
				actualValue := query.Get(key)
				assert.Equal(t, expectedValue, actualValue, "Query parameter %s should match expected value", key)
			}
		})
	}
}

type stubSysprobeConfig struct {
	sysprobeconfig.Component
	socket string
}

func (s *stubSysprobeConfig) GetString(key string) string {
	if key == "system_probe_config.sysprobe_socket" {
		return s.socket
	}
	return ""
}

func TestResolveSysProbeSocket(t *testing.T) {
	validEnv := "/env/sysprobe.sock"
	validAlias := "/env/alias.sock"
	validCfg := "/cfg/sysprobe.sock"
	if runtime.GOOS == "windows" {
		validEnv = `\\.\pipe\dd_env_sysprobe`
		validAlias = `\\.\pipe\dd_alias_sysprobe`
		validCfg = `\\.\pipe\dd_cfg_sysprobe`
	}

	t.Run("uses sysprobeconfig when provided", func(t *testing.T) {
		t.Setenv("DD_SYSTEM_PROBE_CONFIG_SYSPROBE_SOCKET", validEnv)
		t.Setenv("DD_SYSPROBE_SOCKET", validAlias)
		require.Equal(t, validCfg, resolveSysProbeSocket(&stubSysprobeConfig{socket: validCfg}))
	})

	t.Run("falls back to DD_SYSTEM_PROBE_CONFIG_SYSPROBE_SOCKET when sysprobeconfig is nil", func(t *testing.T) {
		t.Setenv("DD_SYSTEM_PROBE_CONFIG_SYSPROBE_SOCKET", validEnv)
		t.Setenv("DD_SYSPROBE_SOCKET", validAlias)
		require.Equal(t, validEnv, resolveSysProbeSocket(nil))
	})

	t.Run("falls back to DD_SYSPROBE_SOCKET when sysprobeconfig is nil", func(t *testing.T) {
		t.Setenv("DD_SYSTEM_PROBE_CONFIG_SYSPROBE_SOCKET", "")
		t.Setenv("DD_SYSPROBE_SOCKET", validAlias)
		require.Equal(t, validAlias, resolveSysProbeSocket(nil))
	})

	t.Run("ignores invalid relative env socket and falls back to default", func(t *testing.T) {
		t.Setenv("DD_SYSTEM_PROBE_CONFIG_SYSPROBE_SOCKET", "relative/sysprobe.sock")
		t.Setenv("DD_SYSPROBE_SOCKET", "sysprobe.sock")
		require.Equal(t, defaultpaths.GetDefaultSystemProbeAddress(), resolveSysProbeSocket(nil))
	})

	t.Run("falls back to default socket when all are unset", func(t *testing.T) {
		t.Setenv("DD_SYSTEM_PROBE_CONFIG_SYSPROBE_SOCKET", "")
		t.Setenv("DD_SYSPROBE_SOCKET", "")
		require.Equal(t, defaultpaths.GetDefaultSystemProbeAddress(), resolveSysProbeSocket(nil))
	})
}

func TestNewComponentWithoutSysprobeConfig(t *testing.T) {
	hostnameComponent, _ := hostnameinterface.NewMock("test-agent-hostname")
	provides, err := NewComponent(Requires{
		Log:      logmock.New(t),
		Hostname: hostnameComponent,
	})
	require.NoError(t, err)
	require.NotNil(t, provides.Comp)
}
