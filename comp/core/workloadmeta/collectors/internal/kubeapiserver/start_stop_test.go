// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver && test

package kubeapiserver_test

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"k8s.io/client-go/rest"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/internal/kubeapiserver"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafx "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/autoscalinggate"
	"github.com/DataDog/datadog-agent/pkg/status/health"
	"github.com/DataDog/datadog-agent/pkg/util/common"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
)

// fakeAPIServer is an API server without a network: the clients of the test call it as their transport.
//
// The collector gets its clients from the shared API client, which builds them from a REST configuration.
// A fake clientset cannot stand behind a REST configuration, so the test needs a server that answers requests.
// The server is a round tripper and not an httptest server.
// A synctest bubble moves its clock forward only when its goroutines wait for something that the bubble controls, and a network read is not one.
//
// It answers what the collector asks for with the default configuration, and it has no objects:
//   - the version of the server, because the clients retry with a back-off until they get a valid answer,
//   - the discovery of the API resources,
//   - the list of the nodes, and a watch that lasts until its request ends.
type fakeAPIServer struct {
	// blockLists makes the lists of objects wait until their request ends, so that the stores never sync.
	blockLists bool
}

func (s *fakeAPIServer) RoundTrip(req *http.Request) (*http.Response, error) {
	respond := func(code int, body string) (*http.Response, error) {
		return &http.Response{
			StatusCode: code,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	}
	if req.URL.Query().Get("watch") != "" {
		// A watch does not end until its request ends.
		pr, pw := io.Pipe()
		go func() {
			<-req.Context().Done()
			pw.Close()
		}()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: pr, Request: req}, nil
	}
	switch req.URL.Path {
	case "/version":
		return respond(http.StatusOK, `{"major":"1","minor":"30","gitVersion":"v1.30.0"}`)
	case "/api":
		return respond(http.StatusOK, `{"kind":"APIVersions","versions":["v1"]}`)
	case "/apis":
		return respond(http.StatusOK, `{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`)
	case "/api/v1":
		return respond(http.StatusOK, `{"kind":"APIResourceList","groupVersion":"v1","resources":[{"name":"nodes","kind":"Node","namespaced":false,"verbs":["list","watch"]}]}`)
	case "/api/v1/nodes":
		if s.blockLists {
			<-req.Context().Done()
			return nil, errors.New("the request ended")
		}
		return respond(http.StatusOK, `{"kind":"NodeList","apiVersion":"v1","metadata":{"resourceVersion":"1"},"items":[]}`)
	}
	return respond(http.StatusNotFound, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
}

// startupCheck is the name of the startup health check of the collector.
const startupCheck = "workloadmeta-kubeapiserver"

// registeredChecks returns the names of the components that are registered for readiness.
func registeredChecks() []string {
	status := health.GetReady()
	return append(status.Healthy, status.Unhealthy...)
}

// TestCollectorStopsWithContext starts the collector with the workloadmeta store, as the cluster agent does,
// against a fake API server in a synctest bubble, and ends the main context, which the store gives to its collectors.
// A bubble does not end while a goroutine of it is blocked, so synctest.Test fails with
// "deadlock: main bubble goroutine has exited but blocked goroutines remain" when the collector leaves a goroutine.
//
// The collector registers a startup health check. The health catalog is global, and it runs a goroutine while a check is
// registered, which the bubble sees only when the check is the first one. The test fails when another check is registered
// at its start, and when the startup check of the collector is still registered when its context ends.
// The workloadmeta store registers checks of its own, which stay until the test stops it.
func TestCollectorStopsWithContext(t *testing.T) {
	for _, tc := range []struct {
		name string
		// stores sync is whether the stores of the collector sync before the context ends.
		storesSync bool
		// unreachable is whether the collector never gets an API client.
		unreachable bool
	}{
		{name: "context ends while the API server is unreachable", unreachable: true},
		{name: "context ends before the stores sync", storesSync: false},
		{name: "context ends after the stores sync", storesSync: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				require.Empty(t, registeredChecks(), "a health check is registered already, so the bubble could not see the goroutine of the startup check")

				// The main context is global, and WLM uses it: a test outside the bubble must not get the one of this bubble.
				common.ResetMainCtx()
				t.Cleanup(common.ResetMainCtx)
				_, cancelMainCtx := common.GetMainCtxCancel()
				defer cancelMainCtx()

				server := &fakeAPIServer{blockLists: !tc.storesSync}
				apiserver.SetBaseClientConfig(t, func() (*rest.Config, error) {
					if tc.unreachable {
						return nil, errors.New("unreachable")
					}
					return &rest.Config{Host: "https://api.test", Transport: server}, nil
				})
				cfg := coreconfig.NewMock(t)

				fxutil.Test[workloadmeta.Component](t, fx.Options(
					fx.Provide(func() log.Component { return logmock.New(t) }),
					fx.Provide(func() coreconfig.Component { return cfg }),
					fx.Supply(autoscalinggate.New()),
					kubeapiserver.GetFxOptions(),
					workloadmetafx.Module(workloadmeta.Params{AgentType: workloadmeta.ClusterAgent}),
				))

				// The check looks at the stores each second, and the health catalog looks at the check every 15 seconds.
				time.Sleep(20 * time.Second)
				synctest.Wait()
				require.Contains(t, registeredChecks(), startupCheck, "the collector must register its startup health check")
				require.Equal(t, !tc.storesSync, slices.Contains(health.GetReady().Unhealthy, startupCheck), "the startup health check must pass only when the stores sync")

				cancelMainCtx()
				synctest.Wait()
				require.NotContains(t, registeredChecks(), startupCheck, "the startup health check must be deregistered when the context ends")
			})
		})
	}
}
