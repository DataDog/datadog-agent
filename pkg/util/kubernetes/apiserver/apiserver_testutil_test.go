// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver && test

package apiserver_test

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
)

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// serverConfig is the configuration of an API server without a network, that counts its requests.
func serverConfig(host string, requests *atomic.Int32) func() (*rest.Config, error) {
	return func() (*rest.Config, error) {
		return &rest.Config{Host: host, Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			requests.Add(1)
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: req}, nil
		})}, nil
	}
}

// listNodes sends a request with the shared API client, and returns the client.
func listNodes(t *testing.T) *apiserver.APIClient {
	t.Helper()
	apiCl, err := apiserver.GetAPIClient()
	require.NoError(t, err)
	_, err = apiCl.Cl.CoreV1().Nodes().List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	return apiCl
}

func clientConfigHost(t *testing.T) string {
	t.Helper()
	config, err := apiserver.GetClientConfig(time.Second, 1, 1)
	require.NoError(t, err)
	return config.Host
}

// TestSetBaseClientConfigNested checks that the shared API client sends its requests through the configuration of the test,
// that each call gets new clients, and that a subtest leaves its parent with the configuration of the parent.
func TestSetBaseClientConfigNested(t *testing.T) {
	configmock.New(t)

	var parentRequests, childRequests atomic.Int32
	apiserver.SetBaseClientConfig(t, serverConfig("https://parent", &parentRequests))
	parentClient := listNodes(t)
	assert.Equal(t, "https://parent", clientConfigHost(t))
	require.EqualValues(t, 1, parentRequests.Load(), "the clients must use the configuration of the test")

	t.Run("subtest", func(t *testing.T) {
		apiserver.SetBaseClientConfig(t, serverConfig("https://child", &childRequests))
		assert.Equal(t, "https://child", clientConfigHost(t))
		assert.NotSame(t, parentClient, listNodes(t), "the subtest must get clients of its own")
		assert.EqualValues(t, 1, childRequests.Load(), "the clients of the subtest must use its configuration")
	})

	assert.Equal(t, "https://parent", clientConfigHost(t), "the cleanup of the subtest must restore the configuration of its parent")
	assert.NotSame(t, parentClient, listNodes(t), "the parent must get new clients when the subtest ends")
	assert.EqualValues(t, 2, parentRequests.Load(), "the new clients of the parent must use its configuration")
}

func TestSetBaseClientConfigCopiesTheConfiguration(t *testing.T) {
	configmock.New(t)

	// A function that returns the same configuration each time.
	shared := &rest.Config{Host: "https://shared"}
	apiserver.SetBaseClientConfig(t, func() (*rest.Config, error) { return shared, nil })

	first, err := apiserver.GetClientConfig(time.Second, 5, 10)
	require.NoError(t, err)
	second, err := apiserver.GetClientConfig(time.Minute, 20, 40)
	require.NoError(t, err)

	assert.NotSame(t, first, second)
	assert.Equal(t, time.Second, first.Timeout)
	assert.Equal(t, time.Minute, second.Timeout)

	// GetClientConfig changes the configuration that it gets, and must not change the one of the function.
	assert.Zero(t, shared.Timeout)
	assert.Zero(t, shared.QPS)
	assert.Zero(t, shared.Burst)
	assert.Nil(t, shared.WrapTransport)
}
