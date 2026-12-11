// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !functionaltests

// Package tests holds tests related files
package tests

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGitAncestorOnMain(t *testing.T) {
	orig := GitAncestorOnMain
	t.Cleanup(func() {
		GitAncestorOnMain = orig
	})

	t.Run("default is main when env is empty", func(t *testing.T) {
		t.Setenv("DD_CWS_GIT_ANCESTOR_ON_MAIN", "")
		assert.Equal(t, "main", GitAncestorOnMain)
		assert.Equal(t, "main", gitAncestorOnMain())
	})

	testCases := []struct {
		name     string
		env      string
		compiled string
		want     string
	}{
		{
			name:     "env overrides compiled variable",
			env:      "1111111111111111111111111111111111111111",
			compiled: "2222222222222222222222222222222222222222",
			want:     "1111111111111111111111111111111111111111",
		},
		{
			name:     "env overrides default main",
			env:      "1111111111111111111111111111111111111111",
			compiled: "main",
			want:     "1111111111111111111111111111111111111111",
		},
		{
			name:     "trims surrounding whitespace from env",
			env:      "  1111111111111111111111111111111111111111  ",
			compiled: "2222222222222222222222222222222222222222",
			want:     "1111111111111111111111111111111111111111",
		},
		{
			name:     "empty env falls back to compiled variable",
			env:      "",
			compiled: "2222222222222222222222222222222222222222",
			want:     "2222222222222222222222222222222222222222",
		},
		{
			name:     "whitespace env falls back to compiled variable",
			env:      "   ",
			compiled: "2222222222222222222222222222222222222222",
			want:     "2222222222222222222222222222222222222222",
		},
		{
			name:     "falls back to main when both env and compiled variable are empty",
			env:      "",
			compiled: "",
			want:     "main",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			GitAncestorOnMain = tc.compiled
			t.Setenv("DD_CWS_GIT_ANCESTOR_ON_MAIN", tc.env)
			assert.Equal(t, tc.want, gitAncestorOnMain())
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestResolveUpstreamEventSchemaUsesEnvRef(t *testing.T) {
	orig := GitAncestorOnMain
	t.Cleanup(func() {
		GitAncestorOnMain = orig
	})

	GitAncestorOnMain = "2222222222222222222222222222222222222222"
	t.Setenv("DD_CWS_GIT_ANCESTOR_ON_MAIN", "  1111111111111111111111111111111111111111  ")

	wantURL := "https://raw.githubusercontent.com/DataDog/datadog-agent/1111111111111111111111111111111111111111/docs/cloud-workload-security/backend_linux.schema.json"
	var probedMethod, probedURL string
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			probedMethod = req.Method
			probedURL = req.URL.String()
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       http.NoBody,
				Header:     make(http.Header),
			}, nil
		}),
	}

	got := resolveUpstreamEventSchemaWithClient(client)
	assert.Equal(t, http.MethodHead, probedMethod)
	assert.Equal(t, wantURL, probedURL)
	assert.Equal(t, wantURL, got)
}
