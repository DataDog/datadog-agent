// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package remoteimpl

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/DataDog/datadog-agent/comp/core/config"
	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	nooptelemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/impl/noops"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	configmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

// TestNewComponent tests that the Remote Tagger can be instantiated and started.
func TestNewComponent(t *testing.T) {
	// Instantiate the component.
	req := Requires{
		Lc:     compdef.NewTestLifecycle(t),
		Config: configmock.New(t),
		Log:    logmock.New(t),
		Params: tagger.NewRemoteParams(
			tagger.WithRemoteTarget(func(config.Component) (string, error) { return ":5001", nil }),
		),
		Telemetry: nooptelemetry.GetCompatComponent(),
		IPC:       ipcmock.New(t),
	}
	_, err := NewComponent(req)
	require.NoError(t, err)
}

// TestNewComponentNonBlocking tests that the Remote Tagger instantiation does not block when the gRPC server is not available.
func TestNewComponentNonBlocking(t *testing.T) {
	// Instantiate the component.
	req := Requires{
		Lc:     compdef.NewTestLifecycle(t),
		Config: configmock.New(t),
		Log:    logmock.New(t),
		Params: tagger.NewRemoteParams(
			tagger.WithRemoteTarget(func(config.Component) (string, error) { return ":5001", nil }),
		),
		Telemetry: nooptelemetry.GetCompatComponent(),
		IPC:       ipcmock.New(t),
	}
	_, err := NewComponent(req)
	require.NoError(t, err)
}

// TestNewComponentSetsTaggerListEndpoint tests the Remote Tagger tagger-list endpoint.
func TestNewComponentSetsTaggerListEndpoint(t *testing.T) {
	// Instantiate the component.
	req := Requires{
		Lc:     compdef.NewTestLifecycle(t),
		Config: configmock.New(t),
		Log:    logmock.New(t),
		Params: tagger.NewRemoteParams(
			tagger.WithRemoteTarget(func(config.Component) (string, error) { return ":5001", nil }),
		),
		Telemetry: nooptelemetry.GetCompatComponent(),
		IPC:       ipcmock.New(t),
	}
	provides, err := NewComponent(req)
	require.NoError(t, err)

	endpointProvider := provides.Endpoint.Provider

	assert.Equal(t, []string{"GET"}, endpointProvider.Methods())
	assert.Equal(t, "/tagger-list", endpointProvider.Route())

	// Create a test server with the endpoint handler
	server := httptest.NewServer(endpointProvider.HandlerFunc())
	defer server.Close()

	// Make a request to the endpoint
	resp, err := http.Get(server.URL + "/tagger-list")
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	var response types.TaggerListResponse
	err = json.NewDecoder(resp.Body).Decode(&response)
	require.NoError(t, err)
	assert.NotNil(t, response.Entities)
}

// TestNewComponentWithOverride tests the Remote Tagger initialization with overrides for TLS and auth token.
func TestNewComponentWithOverride(t *testing.T) {
	// Create a mock IPC component
	ipcComp := ipcmock.New(t)

	// Create a test server with the endpoint handler
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()

	t.Run("auth token getter blocks 2s and succeeds", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			req := Requires{
				Lc:     compdef.NewTestLifecycle(t),
				Config: configmock.New(t),
				Log:    logmock.New(t),
				Params: tagger.NewRemoteParams(
					tagger.WithRemoteTarget(func(config.Component) (string, error) { return server.URL, nil }),
					tagger.WithOverrideTLSConfigGetter(func() (*tls.Config, error) {
						return &tls.Config{
							InsecureSkipVerify: true,
						}, nil
					}),
					tagger.WithOverrideAuthTokenGetter(func(_ configmodel.Reader) (string, error) {
						time.Sleep(2 * time.Second)
						return "test-token", nil
					}),
				),
				Telemetry: nooptelemetry.GetCompatComponent(),
				IPC:       ipcComp,
			}
			_, err := NewComponent(req)
			elapsed := time.Since(start)
			require.NoError(t, err)
			assert.GreaterOrEqual(t, elapsed, 2*time.Second, "NewComponent should wait for auth token getter")
		})
	})

	t.Run("auth token getter blocks >10s and fails", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			req := Requires{
				Lc:     compdef.NewTestLifecycle(t),
				Config: configmock.New(t),
				Log:    logmock.New(t),
				Params: tagger.NewRemoteParams(
					tagger.WithRemoteTarget(func(config.Component) (string, error) { return server.URL, nil }),
					tagger.WithOverrideTLSConfigGetter(func() (*tls.Config, error) {
						return &tls.Config{
							InsecureSkipVerify: true,
						}, nil
					}),

					tagger.WithOverrideAuthTokenGetter(func(_ configmodel.Reader) (string, error) {
						return "", errors.New("auth token getter always fails")
					})),
				Telemetry: nooptelemetry.GetCompatComponent(),
				IPC:       ipcComp,
			}
			_, err := NewComponent(req)
			elapsed := time.Since(start)
			assert.Error(t, err, "NewComponent should fail if auth token getter blocks too long")
			assert.GreaterOrEqual(t, elapsed, 10*time.Second, "Should wait at least 10s before failing")
			assert.Less(t, elapsed, 15*time.Second, "Should not wait excessively long")
		})
	})
}

type hostnameServer struct {
	pb.UnimplementedAgentServer
}

func (hostnameServer) GetHostname(context.Context, *pb.HostnameRequest) (*pb.HostnameReply, error) {
	return &pb.HostnameReply{Hostname: strings.Repeat("a", 2048)}, nil
}

func TestMaxMessageSize(t *testing.T) {
	for name, tc := range map[string]struct {
		maxMessageSize int
		expected       codes.Code
	}{
		"above message size": {4096, codes.OK},
		"below message size": {1024, codes.ResourceExhausted},
	} {
		t.Run(name, func(t *testing.T) {
			ipcComp := ipcmock.New(t)
			server := grpc.NewServer(grpc.Creds(credentials.NewTLS(ipcComp.GetTLSServerConfig())))
			pb.RegisterAgentServer(server, hostnameServer{})
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			go func() { _ = server.Serve(lis) }()
			t.Cleanup(server.Stop)

			cfg := configmock.New(t)
			cfg.SetInTest("agent_ipc.grpc_metadata_max_message_size", tc.maxMessageSize)

			params := tagger.NewRemoteParams(
				tagger.WithRemoteTarget(func(config.Component) (string, error) { return lis.Addr().String(), nil }),
			)
			remoteTagger, err := newRemoteTagger(params, cfg, logmock.New(t), nooptelemetry.GetCompatComponent(), ipcComp)
			require.NoError(t, err)
			require.NoError(t, start(remoteTagger))
			t.Cleanup(func() { _ = stop(remoteTagger) })
			conn := remoteTagger.conn

			_, err = pb.NewAgentClient(conn).GetHostname(t.Context(), &pb.HostnameRequest{})
			require.Equal(t, tc.expected, status.Code(err), "%v", err)
		})
	}
}
