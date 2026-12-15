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
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2/google"
)

type capturedRequest struct {
	method       string
	path         string
	rawQuery     string
	filter       string
	pageToken    string
	quotaProject string
	hasQuotaHdr  bool
}

func TestFindOpenshiftInstance(t *testing.T) {
	const (
		project = "test-project"
		zone    = "us-central1-a"
		filter  = "(labels.managed-by=pulumi) (labels.stack=my-stack) (labels.kube-provider=openshift)"
	)

	t.Run("success and query encoding without quota project", func(t *testing.T) {
		var (
			mu   sync.Mutex
			reqs []capturedRequest
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, hasHdr := r.Header["X-Goog-User-Project"]
			mu.Lock()
			reqs = append(reqs, capturedRequest{
				method:       r.Method,
				path:         r.URL.Path,
				rawQuery:     r.URL.RawQuery,
				filter:       r.URL.Query().Get("filter"),
				pageToken:    r.URL.Query().Get("pageToken"),
				quotaProject: r.Header.Get("X-Goog-User-Project"),
				hasQuotaHdr:  hasHdr,
			})
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[{"name":"openshift-vm-1","networkInterfaces":[{"networkIP":"10.128.0.42"}]}]}`))
		}))
		defer srv.Close()

		vmName, vmIP, err := findOpenshiftInstance(context.Background(), srv.Client(), srv.URL, project, zone, filter, "")
		require.NoError(t, err)
		assert.Equal(t, "openshift-vm-1", vmName)
		assert.Equal(t, "10.128.0.42", vmIP)

		mu.Lock()
		defer mu.Unlock()
		require.Len(t, reqs, 1)
		assert.Equal(t, http.MethodGet, reqs[0].method)
		assert.Equal(t, "/projects/test-project/zones/us-central1-a/instances", reqs[0].path)
		assert.Equal(t, "filter="+url.QueryEscape(filter), reqs[0].rawQuery)
		assert.Equal(t, filter, reqs[0].filter)
		assert.False(t, reqs[0].hasQuotaHdr)
	})

	t.Run("forwards X-Goog-User-Project when quota project is set", func(t *testing.T) {
		var (
			mu   sync.Mutex
			reqs []capturedRequest
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, hasHdr := r.Header["X-Goog-User-Project"]
			mu.Lock()
			reqs = append(reqs, capturedRequest{
				quotaProject: r.Header.Get("X-Goog-User-Project"),
				hasQuotaHdr:  hasHdr,
			})
			mu.Unlock()
			_, _ = w.Write([]byte(`{"items":[{"name":"openshift-vm-qp","networkInterfaces":[{"networkIP":"10.128.0.7"}]}]}`))
		}))
		defer srv.Close()

		vmName, vmIP, err := findOpenshiftInstance(context.Background(), srv.Client(), srv.URL, project, zone, filter, "billing-quota-proj")
		require.NoError(t, err)
		assert.Equal(t, "openshift-vm-qp", vmName)
		assert.Equal(t, "10.128.0.7", vmIP)

		mu.Lock()
		defer mu.Unlock()
		require.Len(t, reqs, 1)
		assert.True(t, reqs[0].hasQuotaHdr)
		assert.Equal(t, "billing-quota-proj", reqs[0].quotaProject)
	})

	t.Run("follows nextPageToken across empty pages", func(t *testing.T) {
		var (
			mu   sync.Mutex
			reqs []capturedRequest
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			pt := r.URL.Query().Get("pageToken")
			mu.Lock()
			reqs = append(reqs, capturedRequest{
				filter:       r.URL.Query().Get("filter"),
				pageToken:    pt,
				quotaProject: r.Header.Get("X-Goog-User-Project"),
			})
			mu.Unlock()
			if pt == "" {
				_, _ = w.Write([]byte(`{"nextPageToken":"page-2-token"}`))
				return
			}
			_, _ = w.Write([]byte(`{"items":[{"name":"openshift-vm-page2","networkInterfaces":[{"networkIP":"10.128.0.99"}]}]}`))
		}))
		defer srv.Close()

		vmName, vmIP, err := findOpenshiftInstance(context.Background(), srv.Client(), srv.URL, project, zone, filter, "quota-proj")
		require.NoError(t, err)
		assert.Equal(t, "openshift-vm-page2", vmName)
		assert.Equal(t, "10.128.0.99", vmIP)

		mu.Lock()
		defer mu.Unlock()
		require.Len(t, reqs, 2)
		assert.Equal(t, filter, reqs[0].filter)
		assert.Empty(t, reqs[0].pageToken)
		assert.Equal(t, "quota-proj", reqs[0].quotaProject)
		assert.Equal(t, filter, reqs[1].filter)
		assert.Equal(t, "page-2-token", reqs[1].pageToken)
		assert.Equal(t, "quota-proj", reqs[1].quotaProject)
	})

	t.Run("empty items list", func(t *testing.T) {
		for _, body := range []string{`{}`, `{"items":[]}`} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()

			_, _, err := findOpenshiftInstance(context.Background(), srv.Client(), srv.URL, project, zone, filter, "")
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

		_, _, err := findOpenshiftInstance(context.Background(), srv.Client(), srv.URL, project, zone, filter, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "the VM openshift-vm-no-nic has 0 interfaces")
	})

	t.Run("nil network interface", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"items":[{"name":"openshift-vm-nil-nic","networkInterfaces":[null]}]}`))
		}))
		defer srv.Close()

		_, _, err := findOpenshiftInstance(context.Background(), srv.Client(), srv.URL, project, zone, filter, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "the VM openshift-vm-nil-nic has 1 interface but it's nil")
	})

	t.Run("empty network IP", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"items":[{"name":"openshift-vm-empty-ip","networkInterfaces":[{}]}]}`))
		}))
		defer srv.Close()

		vmName, vmIP, err := findOpenshiftInstance(context.Background(), srv.Client(), srv.URL, project, zone, filter, "")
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

		_, _, err := findOpenshiftInstance(context.Background(), srv.Client(), srv.URL, project, zone, filter, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to find the VM running openshift")
		assert.Contains(t, err.Error(), "403 Forbidden")
		assert.Contains(t, err.Error(), "Access denied")
	})
}

func TestQuotaProjectID(t *testing.T) {
	t.Run("from credentials JSON", func(t *testing.T) {
		t.Setenv("GOOGLE_CLOUD_QUOTA_PROJECT", "")
		creds := &google.Credentials{JSON: []byte(`{"type":"authorized_user","quota_project_id":"adc-quota-proj"}`)}
		assert.Equal(t, "adc-quota-proj", quotaProjectID(creds))
	})

	t.Run("env var overrides JSON", func(t *testing.T) {
		t.Setenv("GOOGLE_CLOUD_QUOTA_PROJECT", "env-quota-proj")
		creds := &google.Credentials{JSON: []byte(`{"type":"authorized_user","quota_project_id":"adc-quota-proj"}`)}
		assert.Equal(t, "env-quota-proj", quotaProjectID(creds))
	})

	t.Run("empty when absent", func(t *testing.T) {
		t.Setenv("GOOGLE_CLOUD_QUOTA_PROJECT", "")
		assert.Empty(t, quotaProjectID(&google.Credentials{}))
		assert.Empty(t, quotaProjectID(nil))
	})
}
