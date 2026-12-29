// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2017-present Datadog, Inc.

//go:build kubeapiserver

package custommetrics

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"

	datadogclient "github.com/DataDog/datadog-agent/comp/autoscaling/datadogclient/def"
	datadogclientmock "github.com/DataDog/datadog-agent/comp/autoscaling/datadogclient/mock"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/status/health"
	as "github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/leaderelection"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

const (
	readinessName      = "external-metrics-server-test"
	configMapPath      = "/api/v1/namespaces/default/configmaps/datadog-custom-metrics"
	datadogMetricsPath = "/apis/datadoghq.com/v1alpha1/datadogmetrics"
)

var kubeAPIResponses = map[string]string{
	"/api":                 `{"kind":"APIVersions","versions":["v1"]}`,
	"/api/v1":              `{"kind":"APIResourceList","groupVersion":"v1","resources":[]}`,
	"/apis":                `{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":"autoscaling","versions":[{"groupVersion":"autoscaling/v2","version":"v2"}]}]}`,
	"/apis/autoscaling/v2": `{"kind":"APIResourceList","groupVersion":"autoscaling/v2","resources":[{"name":"horizontalpodautoscalers","namespaced":true,"kind":"HorizontalPodAutoscaler"}]}`,
	"/apis/autoscaling/v2/horizontalpodautoscalers": `{"kind":"HorizontalPodAutoscalerList","apiVersion":"autoscaling/v2","metadata":{"resourceVersion":"1"},"items":[]}`,
	configMapPath: `{"kind":"ConfigMap","apiVersion":"v1","metadata":{"name":"datadog-custom-metrics","namespace":"default"}}`,
	"/api/v1/namespaces/default/configmaps/datadog-leader-election": `{"kind":"ConfigMap","apiVersion":"v1","metadata":{"name":"datadog-leader-election","namespace":"default"}}`,
	datadogMetricsPath: `{"kind":"DatadogMetricList","apiVersion":"datadoghq.com/v1alpha1","metadata":{"resourceVersion":"1"},"items":[{"kind":"DatadogMetric","apiVersion":"datadoghq.com/v1alpha1","metadata":{"name":"m","namespace":"default"},"spec":{"query":"avg:foo{*}"}}]}`,
}

// startServer runs RunServer against a fake Kubernetes API that calls onRequest before it answers.
// It returns the address of the External Metrics server and the channel that gets the result of RunServer.
func startServer(t *testing.T, useCRD bool, onRequest http.HandlerFunc) (string, <-chan error) {
	kubeAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("sendInitialEvents") != "" {
			// Not supported, so that informers list instead.
			http.Error(w, "", http.StatusUnprocessableEntity)
			return
		}
		if r.URL.Query().Get("watch") != "" {
			<-r.Context().Done()
			return
		}
		onRequest(w, r)
		w.Header().Set("Content-Type", "application/json")
		body, found := kubeAPIResponses[r.URL.Path]
		if !found {
			w.WriteHeader(http.StatusNotFound)
			body = `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(kubeAPI.Close)

	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfig, fmt.Appendf(nil, `{"kind":"Config","apiVersion":"v1","current-context":"c",
"clusters":[{"name":"c","cluster":{"server":%q}}],"contexts":[{"name":"c","context":{"cluster":"c"}}]}`, kubeAPI.URL), 0o600))

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())

	t.Setenv("DD_POD_NAME", "cluster-agent")
	cfg := configmock.New(t)
	cfg.SetInTest("kube_resources_namespace", "default")
	cfg.SetInTest("leader_election_default_resource", "configmap")
	cfg.SetInTest("external_metrics_provider.enabled", true)
	cfg.SetInTest("external_metrics_provider.use_datadogmetric_crd", useCRD)
	cfg.SetInTest("external_metrics_provider.startup_retries", 1)
	cfg.SetInTest("external_metrics_provider.port", port)
	cfg.SetInTest("external_metrics_provider.config", map[string]string{
		"bind-address":               "127.0.0.1",
		"cert-dir":                   t.TempDir(),
		"lister-kubeconfig":          kubeconfig,
		"authentication-kubeconfig":  kubeconfig,
		"authentication-skip-lookup": "true",
		"authorization-kubeconfig":   kubeconfig,
	})

	as.SetBaseClientConfig(t, func() (*rest.Config, error) { return &rest.Config{Host: kubeAPI.URL}, nil })
	apiCl, err := as.GetAPIClient()
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	leaderelection.ResetGlobalLeaderEngine()
	leaderelection.CreateGlobalLeaderEngine(ctx)
	t.Cleanup(leaderelection.ResetGlobalLeaderEngine)

	readiness := health.RegisterReadiness(readinessName)
	done := make(chan error, 1)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		done <- RunServer(ctx, apiCl, option.New[datadogclient.Component](datadogclientmock.New(t).Comp), readiness)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), done
}

// isServing expects an HTTP 200, because the port accepts connections before the server starts.
func isServing(address string) bool {
	client := http.Client{
		Timeout:   time.Second,
		Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	}
	resp, err := client.Get("https://" + address + "/livez")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func TestRunServerHoldsReadiness(t *testing.T) {
	for _, tt := range []struct {
		name        string
		useCRD      bool
		blockedPath string
		// requests to blockedPath that are answered before it blocks
		answered int32
		// whether the server is expected to serve while blockedPath is blocked
		serves bool
	}{
		{name: "ConfigMap setup", blockedPath: configMapPath},
		{name: "ConfigMap store", blockedPath: configMapPath, answered: 1, serves: true},
		{name: "DatadogMetric setup", useCRD: true, blockedPath: "/apis"},
		{name: "DatadogMetric store", useCRD: true, blockedPath: datadogMetricsPath, serves: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			blocked := make(chan struct{}, 10)
			release := make(chan struct{})
			var requests atomic.Int32
			address, done := startServer(t, tt.useCRD, func(_ http.ResponseWriter, r *http.Request) {
				if r.URL.Path == tt.blockedPath && requests.Add(1) > tt.answered {
					blocked <- struct{}{}
					select {
					case <-release:
					case <-r.Context().Done():
					}
				}
			})

			select {
			case <-blocked:
			case err := <-done:
				require.FailNow(t, "RunServer returned early", "%v", err)
			case <-time.After(10 * time.Second):
				require.FailNow(t, "the Kubernetes API never got the expected request")
			}
			if tt.serves {
				require.Eventually(t, func() bool { return isServing(address) }, 10*time.Second, 10*time.Millisecond)
			}
			assert.Never(t, func() bool {
				return !slices.Contains(health.GetReady().Unhealthy, readinessName)
			}, 200*time.Millisecond, 10*time.Millisecond)
			assert.NotContains(t, health.GetLive().Unhealthy, readinessName)

			close(release)
			require.Eventually(t, func() bool { return !slices.Contains(health.GetReady().Unhealthy, readinessName) }, 10*time.Second, 10*time.Millisecond)
			assert.True(t, isServing(address))
		})
	}
}

func TestRunServerReleasesReadinessOnFailure(t *testing.T) {
	_, done := startServer(t, false, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == configMapPath {
			w.WriteHeader(http.StatusForbidden)
		}
	})
	require.Error(t, <-done)
	assert.NotContains(t, health.GetReady().Unhealthy, readinessName)
}

func TestReadinessWaitIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		readiness := health.RegisterReadiness(readinessName)
		defer releaseAfterTimeout(readiness).Stop()

		time.Sleep(readinessTimeout - time.Second)
		assert.Contains(t, health.GetReady().Unhealthy, readinessName)
		time.Sleep(2 * time.Second)
		assert.NotContains(t, health.GetReady().Unhealthy, readinessName)
	})
}

// TestRetrySetup_SucceedsImmediately tests that the retrySetup function succeeds immediately.
func TestRetrySetup_SucceedsImmediately(t *testing.T) {
	backoff := wait.Backoff{Steps: 3, Duration: time.Millisecond, Factor: 2.0, Jitter: 0.0}
	calls := 0
	err := retrySetup(t.Context(), backoff, func(_ context.Context) error {
		calls++
		return nil
	})
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 call, got %d", calls)
	}
}

// TestRetrySetup_SucceedsAfterTransientFailures tests that the retrySetup function succeeds after transient failures.
func TestRetrySetup_SucceedsAfterTransientFailures(t *testing.T) {
	backoff := wait.Backoff{Steps: 5, Duration: time.Millisecond, Factor: 2.0, Jitter: 0.0}
	transient := errors.New("apiserver unavailable")
	calls := 0
	err := retrySetup(t.Context(), backoff, func(_ context.Context) error {
		calls++
		if calls < 3 {
			return transient
		}
		return nil
	})
	if err != nil {
		t.Fatalf("expected nil error after retries, got %v", err)
	}
	if calls != 3 {
		t.Fatalf("expected 3 calls, got %d", calls)
	}
}

// TestRetrySetup_ExhaustsRetries tests that the retrySetup function exhausts retries.
func TestRetrySetup_ExhaustsRetries(t *testing.T) {
	backoff := wait.Backoff{Steps: 3, Duration: time.Millisecond, Factor: 2.0, Jitter: 0.0}
	setupErr := errors.New("permanent-looking apiserver failure")
	calls := 0
	err := retrySetup(t.Context(), backoff, func(_ context.Context) error {
		calls++
		return setupErr
	})
	if err == nil {
		t.Fatal("expected error after exhausting retries, got nil")
	}
	if calls != 3 {
		t.Fatalf("expected 3 calls, got %d", calls)
	}
	if !errors.Is(err, setupErr) {
		t.Fatalf("expected wrapped setup error, got %v", err)
	}
}
