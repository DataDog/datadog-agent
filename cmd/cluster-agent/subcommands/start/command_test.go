// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !darwin && !windows && kubeapiserver

package start

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"k8s.io/client-go/rest"

	"github.com/DataDog/datadog-agent/cmd/agent/common/signals"
	"github.com/DataDog/datadog-agent/cmd/cluster-agent/command"
	autodiscovery "github.com/DataDog/datadog-agent/comp/core/autodiscovery/def"
	"github.com/DataDog/datadog-agent/pkg/status/health"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
)

func TestCommand(t *testing.T) {
	fxutil.TestOneShotSubcommand(t,
		Commands(newGlobalParamsTest(t)),
		[]string{"start"},
		start,
		func() {})
}

type autodiscoveryStub struct {
	autodiscovery.Component
	loadAndRun func()
}

func (a *autodiscoveryStub) LoadAndRun(context.Context) error {
	a.loadAndRun()
	return nil
}

func TestStartHoldsReadiness(t *testing.T) {
	const readinessName = "cluster-agent-startup"

	kubeAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if _, name, found := strings.Cut(r.URL.Path, "/configmaps/"); found {
			_, _ = io.WriteString(w, `{"kind":"ConfigMap","apiVersion":"v1","metadata":{"namespace":"default","name":"`+name+`"},"data":{"id":"00000000-0000-0000-0000-000000000000"}}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
	}))
	defer kubeAPI.Close()
	apiserver.SetBaseClientConfig(t, func() (*rest.Config, error) { return &rest.Config{Host: kubeAPI.URL}, nil })

	t.Setenv("DD_POD_NAME", "cluster-agent")
	globalParams := newGlobalParamsTest(t)
	require.NoError(t, os.WriteFile(globalParams.ConfFilePath, []byte(`
api_key: "00000000000000000000000000000000"
hostname: test
cluster_name: test
kube_resources_namespace: default
leader_election_default_resource: configmap
metrics_port: 0
cluster_agent:
  auth_token: "00000000000000000000000000000000"
  cmd_port: 0
admission_controller:
  enabled: false
remote_configuration:
  enabled: false
`), 0o600))

	startValue := reflect.ValueOf(start)
	var params []reflect.Type
	for i := range startValue.Type().NumIn() {
		params = append(params, startValue.Type().In(i))
	}

	// Runs during Fx construction, before lifecycle hooks start the health probe.
	verify := reflect.MakeFunc(reflect.FuncOf(params, nil, false), func(args []reflect.Value) []reflect.Value {
		loading := make(chan struct{})
		release := make(chan struct{})
		for i, param := range params {
			if param == reflect.TypeFor[autodiscovery.Component]() {
				args[i] = reflect.ValueOf(&autodiscoveryStub{
					Component: args[i].Interface().(autodiscovery.Component),
					loadAndRun: func() {
						close(loading)
						<-release
					},
				})
			}
		}

		assert.Contains(t, health.GetReady().Unhealthy, readinessName)
		stopped := make(chan any, 1)
		go func() { stopped <- startValue.Call(args)[0].Interface() }()
		select {
		case <-loading:
		case err := <-stopped:
			require.FailNow(t, "start returned early", "%v", err)
		}
		assert.Contains(t, health.GetReady().Unhealthy, readinessName)
		assert.NotContains(t, health.GetLive().Unhealthy, readinessName)

		close(release)
		require.Eventually(t, func() bool {
			return !slices.Contains(health.GetReady().Unhealthy, readinessName)
		}, 30*time.Second, 10*time.Millisecond)
		signals.Stopper <- true
		require.Nil(t, <-stopped)
		return nil
	})

	fxutil.TestOneShotSubcommand(t, Commands(globalParams), []string{"start"}, start, verify.Interface())
}

func newGlobalParamsTest(t *testing.T) *command.GlobalParams {
	// Because run uses fx.Invoke, demultiplexer, and workloadmeta component are built
	// which lead to build:
	//   - config.Component which requires a valid datadog.yaml
	config := path.Join(t.TempDir(), "datadog.yaml")
	err := os.WriteFile(config, []byte("hostname: test"), 0644)
	require.NoError(t, err)

	return &command.GlobalParams{
		ConfFilePath: config,
	}
}

func TestLoopbackOnly(t *testing.T) {
	handler := loopbackOnly(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "served")
	}))

	tests := []struct {
		name       string
		remoteAddr string
		wantServed bool
	}{
		{"IPv4 loopback", "127.0.0.1:34567", true},
		{"IPv4 loopback range", "127.0.0.5:34567", true},
		{"IPv6 loopback", "[::1]:34567", true},
		{"RemoteAddr without port", "127.0.0.1", true},
		{"private IPv4 off-pod", "10.0.0.5:34567", false},
		{"docker bridge gateway", "172.17.0.1:34567", false},
		{"pod IP", "192.168.49.2:34567", false},
		{"public IPv4", "8.8.8.8:34567", false},
		{"unparseable RemoteAddr", "garbage", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/debug/vars", nil)
			req.RemoteAddr = tc.remoteAddr
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if tc.wantServed {
				assert.Equal(t, http.StatusOK, rec.Code)
				assert.Equal(t, "served", rec.Body.String())
			} else {
				assert.Equal(t, http.StatusNotFound, rec.Code)
				assert.NotContains(t, rec.Body.String(), "served")
			}
		})
	}
}

// TestMetricsMuxRouting mirrors the mux wired in start(): /metrics is public on
// all interfaces, everything under /debug/ is loopback-only.
func TestMetricsMuxRouting(t *testing.T) {
	debug := http.NewServeMux()
	debug.HandleFunc("/debug/vars", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "vars")
	})
	debug.HandleFunc("/debug/pprof/", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "pprof")
	})

	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "metrics")
	})
	debugHandler := loopbackOnly(debug)
	mux.Handle("/debug", debugHandler)
	mux.Handle("/debug/", debugHandler)

	const offPod = "10.0.0.5:41000"
	const loopback = "127.0.0.1:41000"

	tests := []struct {
		name       string
		path       string
		remoteAddr string
		wantCode   int
		wantBody   string
	}{
		{"metrics reachable off-pod", "/metrics", offPod, http.StatusOK, "metrics"},
		{"metrics reachable loopback", "/metrics", loopback, http.StatusOK, "metrics"},
		{"debug root hidden off-pod", "/debug", offPod, http.StatusNotFound, ""},
		{"expvar hidden off-pod", "/debug/vars", offPod, http.StatusNotFound, ""},
		{"expvar served loopback", "/debug/vars", loopback, http.StatusOK, "vars"},
		{"pprof hidden off-pod", "/debug/pprof/heap", offPod, http.StatusNotFound, ""},
		{"pprof served loopback", "/debug/pprof/heap", loopback, http.StatusOK, "pprof"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.RemoteAddr = tc.remoteAddr
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			assert.Equal(t, tc.wantCode, rec.Code)
			if tc.wantBody != "" {
				assert.Equal(t, tc.wantBody, rec.Body.String())
			}
		})
	}
}
