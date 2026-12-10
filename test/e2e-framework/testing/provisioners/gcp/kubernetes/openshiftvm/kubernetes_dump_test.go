// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package gcpopenshiftvm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFindOpenshiftInstance(t *testing.T) {
	const (
		project = "test-project"
		zone    = "us-central1-a"
		filter  = "(labels.managed-by=pulumi) (labels.stack=my-stack) (labels.kube-provider=openshift)"
	)

	t.Run("success and query encoding", func(t *testing.T) {
		var gotMethod, gotPath, gotRawQuery, gotFilter string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotRawQuery = r.URL.RawQuery
			gotFilter = r.URL.Query().Get("filter")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[{"name":"openshift-vm-1","networkInterfaces":[{"networkIP":"10.128.0.42"}]}]}`))
		}))
		defer srv.Close()

		vmName, vmIP, err := findOpenshiftInstance(context.Background(), srv.Client(), srv.URL, project, zone, filter)
		require.NoError(t, err)
		assert.Equal(t, "openshift-vm-1", vmName)
		assert.Equal(t, "10.128.0.42", vmIP)
		assert.Equal(t, http.MethodGet, gotMethod)
		assert.Equal(t, "/projects/test-project/zones/us-central1-a/instances", gotPath)
		assert.Equal(t, "filter="+url.QueryEscape(filter), gotRawQuery)
		assert.Equal(t, filter, gotFilter)
	})

	t.Run("empty items list", func(t *testing.T) {
		for _, body := range []string{`{}`, `{"items":[]}`} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()

			_, _, err := findOpenshiftInstance(context.Background(), srv.Client(), srv.URL, project, zone, filter)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "no vm found")
			assert.Contains(t, err.Error(), filter)
			assert.Contains(t, err.Error(), project)
			assert.Contains(t, err.Error(), zone)
		}
	})

	t.Run("missing network interface", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"items":[{"name":"openshift-vm-no-nic","networkInterfaces":[]}]}`))
		}))
		defer srv.Close()

		_, _, err := findOpenshiftInstance(context.Background(), srv.Client(), srv.URL, project, zone, filter)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "the VM openshift-vm-no-nic has 0 interfaces")
	})

	t.Run("nil network interface", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"items":[{"name":"openshift-vm-nil-nic","networkInterfaces":[null]}]}`))
		}))
		defer srv.Close()

		_, _, err := findOpenshiftInstance(context.Background(), srv.Client(), srv.URL, project, zone, filter)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "the VM openshift-vm-nil-nic has 1 interface but it's nil")
	})

	t.Run("empty network IP", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"items":[{"name":"openshift-vm-empty-ip","networkInterfaces":[{}]}]}`))
		}))
		defer srv.Close()

		vmName, vmIP, err := findOpenshiftInstance(context.Background(), srv.Client(), srv.URL, project, zone, filter)
		require.NoError(t, err)
		assert.Equal(t, "openshift-vm-empty-ip", vmName)
		assert.Empty(t, vmIP)
	})

	t.Run("non-200 HTTP error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Access denied"}}`))
		}))
		defer srv.Close()

		_, _, err := findOpenshiftInstance(context.Background(), srv.Client(), srv.URL, project, zone, filter)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to find the VM running openshift")
		assert.Contains(t, err.Error(), "403 Forbidden")
		assert.Contains(t, err.Error(), "Access denied")
	})
}
