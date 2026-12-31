// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package httpimpl

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/config"
	hostnamemock "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/spool"
	filterlistimpl "github.com/DataDog/datadog-agent/comp/filterlist/impl"
)

// newServer returns a server with the given config overrides, a listener on a
// free port and a spool in a temporary directory, unless overridden.
func newServer(t *testing.T, overrides map[string]interface{}) *server {
	t.Helper()

	overrides["dogstatsd_experimental_http.enabled"] = true
	if _, ok := overrides["dogstatsd_experimental_http.listen_address"]; !ok {
		overrides["dogstatsd_experimental_http.listen_address"] = "127.0.0.1:0"
	}
	if _, ok := overrides["dogstatsd_experimental_http.aggregation.spool.path"]; !ok {
		overrides["dogstatsd_experimental_http.aggregation.spool.path"] = t.TempDir()
	}

	hn, _ := hostnamemock.NewMock("my-hostname")
	return &server{
		config:     config.NewMockWithOverrides(t, overrides),
		log:        logmock.New(t),
		tagger:     newFakeTagger(t),
		hostname:   hn,
		filterList: filterlistimpl.NewNoopFilterList(),
		telemetry:  newTelemetryStore(telemetrymock.New(t)),
		out:        &drainingSerializer{},
	}
}

// startServer runs a server against the given config overrides and returns it
// once its http.Server has been built.
func startServer(t *testing.T, overrides map[string]interface{}) *server {
	t.Helper()
	s := newServer(t, overrides)
	ctx := t.Context()
	require.NoError(t, s.start(ctx))
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second) //nolint:usetesting
		defer cancel()
		require.NoError(t, s.stop(stopCtx))
	})
	return s
}

func requireSpoolClosed(t *testing.T, sp *spool.Spool) {
	t.Helper()
	_, err := sp.CreateTmp("0f8fad5b-d9cb-469f-a165-70867728950e")
	require.ErrorIs(t, err, os.ErrClosed, "the spool is closed")
}

func TestServerSpool(t *testing.T) {
	t.Run("started and stopped", func(t *testing.T) {
		s := newServer(t, map[string]interface{}{})
		ctx := context.Background()
		require.NoError(t, s.start(ctx))
		require.NotNil(t, s.spool)
		require.NoError(t, s.stop(ctx))
		requireSpoolClosed(t, s.spool)
	})

	t.Run("default capacity", func(t *testing.T) {
		cfg := config.NewMock(t)
		require.EqualValues(t, 128<<20, cfg.GetInt64("dogstatsd_experimental_http.aggregation.spool.capacity"))
	})

	t.Run("negative capacity", func(t *testing.T) {
		s := newServer(t, map[string]interface{}{"dogstatsd_experimental_http.aggregation.spool.capacity": -1})
		require.ErrorContains(t, s.start(context.Background()), "spool capacity -1 is negative")
	})

	t.Run("path is a file", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(file, nil, 0o600))
		s := newServer(t, map[string]interface{}{"dogstatsd_experimental_http.aggregation.spool.path": file})
		require.ErrorContains(t, s.start(context.Background()), "error opening the dogstatsd http spool")
	})

	t.Run("listen failure closes the spool", func(t *testing.T) {
		s := newServer(t, map[string]interface{}{"dogstatsd_experimental_http.listen_address": "256.0.0.1:0"})
		require.Error(t, s.start(context.Background()))
		requireSpoolClosed(t, s.spool)
	})
}

func TestServerStopDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sp, err := spool.New(t.TempDir(), spool.Options{})
		require.NoError(t, err)
		defer sp.Close()

		release := make(chan struct{})
		uploadErr := make(chan error, 1)
		ts := httptest.NewTestServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			<-release
			tmp, err := sp.CreateTmp("0f8fad5b-d9cb-469f-a165-70867728950e")
			if err == nil {
				err = tmp.Abort()
			}
			uploadErr <- err
		}))
		client := ts.Client()
		go func() {
			if resp, err := client.Get("http://localhost/"); err == nil {
				resp.Body.Close()
			}
		}()
		synctest.Wait()

		s := &server{http: ts.Config, spool: sp}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		require.ErrorIs(t, s.stop(ctx), context.DeadlineExceeded)

		close(release)
		require.NoError(t, <-uploadErr, "the spool is open while a request uses it")
	})
}

func TestServerTracker(t *testing.T) {
	t.Run("default limits", func(t *testing.T) {
		cfg := config.NewMock(t)
		require.Equal(t, 1000, cfg.GetInt("dogstatsd_experimental_http.aggregation.max_inflight_clients"))
		require.Equal(t, 100, cfg.GetInt("dogstatsd_experimental_http.aggregation.max_inflight_per_client"))
	})

	t.Run("invalid limit closes the spool", func(t *testing.T) {
		s := newServer(t, map[string]interface{}{"dogstatsd_experimental_http.aggregation.max_inflight_per_client": 0})
		require.ErrorContains(t, s.start(context.Background()), "tracker limits must be positive")
		require.Nil(t, s.spool)
		require.NoError(t, s.stop(context.Background()))
	})
}

func TestServerReadTimeout(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		s := startServer(t, map[string]interface{}{})
		require.NotZero(t, s.http.ReadTimeout)
	})

	t.Run("config", func(t *testing.T) {
		s := startServer(t, map[string]interface{}{
			"dogstatsd_experimental_http.read_timeout": "2500ms",
		})
		require.Equal(t, 2500*time.Millisecond, s.http.ReadTimeout)
	})

}
