// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package tcp

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/logs-library/client"
	"github.com/DataDog/datadog-agent/comp/logs-library/client/mock"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	"github.com/DataDog/datadog-agent/pkg/logs/status/statusinterface"
	"github.com/DataDog/datadog-agent/pkg/logs/util/testutils"
	httputils "github.com/DataDog/datadog-agent/pkg/util/http"
)

func newConnectionManagerForAddr(addr net.Addr) *ConnectionManager {
	host, port := AddrToHostPort(addr)
	return newConnectionManagerForHostPort(host, port)
}

func newConnectionManagerForHostPort(host string, port int) *ConnectionManager {
	endpoint := config.NewEndpoint("", "", host, port, config.EmptyPathPrefix, false)
	return NewConnectionManager(endpoint, statusinterface.NewStatusProviderMock())
}

func TestAddress(t *testing.T) {
	connManager := newConnectionManagerForHostPort("foo", 1234)
	assert.Equal(t, "foo:1234", connManager.address())
}

func TestNewConnection(t *testing.T) {
	l := mock.NewMockLogsIntake(t)
	defer l.Close()
	testutils.CreateSources([]*sources.LogSource{})
	destinationsCtx := client.NewDestinationsContext()

	connManager := newConnectionManagerForAddr(l.Addr())
	destinationsCtx.Start()
	defer destinationsCtx.Stop()

	conn, err := connManager.NewConnection(destinationsCtx.Context())
	assert.NotNil(t, conn)
	assert.NoError(t, err)
}

func TestNewConnectionReturnsWhenContextCancelled(t *testing.T) {
	destinationsCtx := client.NewDestinationsContext()
	connManager := newConnectionManagerForHostPort("foo", 0)

	destinationsCtx.Start()
	ctx := destinationsCtx.Context()

	wg := sync.WaitGroup{}
	wg.Add(1)
	go func() {
		conn, err := connManager.NewConnection(ctx)
		assert.Nil(t, conn)
		assert.Error(t, err)
		wg.Done()
	}()

	// This will cancel the context and should unblock new connection.
	destinationsCtx.Stop()

	// Make sure NewConnection really returns.
	wg.Wait()
}

func TestShouldReset(t *testing.T) {
	endpoint := config.Endpoint{ConnectionResetInterval: time.Duration(10) * time.Second}
	connManager := NewConnectionManager(endpoint, statusinterface.NewStatusProviderMock())

	assert.False(t, connManager.ShouldReset(time.Now().Add(-time.Duration(5)*time.Second)))
	assert.True(t, connManager.ShouldReset(time.Now().Add(-time.Duration(20)*time.Second)))
}

func TestShouldResetDisabled(t *testing.T) {
	endpoint := config.Endpoint{ConnectionResetInterval: 0}
	connManager := NewConnectionManager(endpoint, statusinterface.NewStatusProviderMock())

	assert.False(t, connManager.ShouldReset(time.Now().Add(-time.Duration(5)*time.Second)))
	assert.False(t, connManager.ShouldReset(time.Now().Add(-time.Duration(20)*time.Second)))
}

func TestNewConnectionTLSCipherSuites(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()

	offered := make(chan []uint16, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// Record the ClientHello, then abort the handshake.
		_ = tls.Server(conn, &tls.Config{
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				offered <- hello.CipherSuites
				return nil, errors.New("ClientHello recorded")
			},
		}).Handshake()
	}()

	host, port := AddrToHostPort(listener.Addr())
	endpoint := config.NewEndpoint("", "", host, port, config.EmptyPathPrefix, true)
	connManager := NewConnectionManager(endpoint, statusinterface.NewStatusProviderMock())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = connManager.NewConnection(ctx)
	}()

	var suites []uint16
	select {
	case suites = <-offered:
	case <-time.After(10 * time.Second):
		t.Fatal("no ClientHello received")
	}
	cancel()
	<-done

	var tls12Suites []uint16
	for _, suite := range suites {
		// TLS 1.3 suites (0x13xx) are not configurable and always offered.
		if suite>>8 != 0x13 {
			tls12Suites = append(tls12Suites, suite)
		}
	}
	require.NotEmpty(t, tls12Suites)
	assert.Subset(t, httputils.TLSCipherSuites(false), tls12Suites)
	assert.NotContains(t, tls12Suites, tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA)
	assert.NotContains(t, tls12Suites, tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA)
}
