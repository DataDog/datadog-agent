// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package admission

import (
	"context"
	"errors"
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func Test_discoverAPIServerFeatures(t *testing.T) {
	tests := []struct {
		name        string
		resources   []*metav1.APIResourceList
		failures    int
		canceled    bool
		wantErr     error
		wantErrMsg  string
		wantAttempt int
		wantElapsed time.Duration
	}{
		{
			name:        "succeeds first try",
			resources:   []*metav1.APIResourceList{{GroupVersion: "admissionregistration.k8s.io/v1"}},
			failures:    0,
			wantAttempt: 1,
		},
		{
			name:        "succeeds after transient failures",
			resources:   []*metav1.APIResourceList{{GroupVersion: "admissionregistration.k8s.io/v1"}},
			failures:    2,
			wantAttempt: 3,
		},
		// Attempts at 0, 1, 3, 7, 15 and 23s (plus jitter), then the 30s deadline.
		{
			name:        "fails when the deadline passes",
			resources:   []*metav1.APIResourceList{{GroupVersion: "admissionregistration.k8s.io/v1"}},
			failures:    math.MaxInt,
			wantErrMsg:  "apiserver unavailable",
			wantAttempt: 6,
			wantElapsed: apiServerDiscoveryTimeout,
		},
		{
			name:        "stops when canceled",
			resources:   []*metav1.APIResourceList{{GroupVersion: "admissionregistration.k8s.io/v1"}},
			failures:    math.MaxInt,
			canceled:    true,
			wantErrMsg:  "apiserver unavailable",
			wantAttempt: 1,
		},
		{
			name:        "fails fast when only v1beta1 is served",
			resources:   []*metav1.APIResourceList{{GroupVersion: "admissionregistration.k8s.io/v1beta1"}},
			wantErr:     errAdmissionV1Unsupported,
			wantAttempt: 1,
		},
		{
			name:        "fails fast when admissionregistration group is absent",
			wantErr:     errAdmissionV1Unsupported,
			wantAttempt: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := fake.NewSimpleClientset()
				discoveryCl := client.Discovery().(*fakediscovery.FakeDiscovery)
				discoveryCl.FakedServerVersion = &version.Info{Major: "1", Minor: "30", GitVersion: "v1.30.0"}
				discoveryCl.Resources = tt.resources

				attempts := 0
				client.PrependReactor("get", "group", func(k8stesting.Action) (bool, runtime.Object, error) {
					attempts++
					if attempts <= tt.failures {
						return true, nil, errors.New("apiserver unavailable")
					}
					return false, nil, nil
				})

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tt.canceled {
					cancel()
				}

				start := time.Now()
				features, err := discoverAPIServerFeatures(ctx, discoveryCl)
				assert.Equal(t, tt.wantAttempt, attempts)
				if tt.wantElapsed > 0 {
					assert.Equal(t, tt.wantElapsed, time.Since(start))
				}
				if tt.wantErr != nil {
					assert.Zero(t, time.Since(start))
					require.ErrorIs(t, err, tt.wantErr)
					return
				}
				if tt.wantErrMsg != "" {
					require.ErrorContains(t, err, tt.wantErrMsg)
					return
				}
				require.NoError(t, err)
				assert.True(t, features.matchConditionsSupported)
				assert.False(t, features.nsSelectorEnabled)
			})
		})
	}
}

func Test_shouldFallback(t *testing.T) {
	tests := []struct {
		name    string
		v       *version.Info
		want    bool
		wantErr bool
	}{
		{
			name:    "v1.10 => fallback",
			v:       &version.Info{Major: "1", Minor: "10"},
			want:    true,
			wantErr: false,
		},
		{
			name:    "v1.11 => fallback",
			v:       &version.Info{Major: "1", Minor: "11"},
			want:    true,
			wantErr: false,
		},
		{
			name:    "v1.12 => fallback",
			v:       &version.Info{Major: "1", Minor: "12"},
			want:    true,
			wantErr: false,
		},
		{
			name:    "v1.13 => fallback",
			v:       &version.Info{Major: "1", Minor: "13"},
			want:    true,
			wantErr: false,
		},
		{
			name:    "v1.14 => fallback",
			v:       &version.Info{Major: "1", Minor: "14"},
			want:    true,
			wantErr: false,
		},
		{
			name:    "v1.15 => no fallback",
			v:       &version.Info{Major: "1", Minor: "15+"},
			want:    false,
			wantErr: false,
		},
		{
			name:    "v1.9 => no fallback",
			v:       &version.Info{Major: "1", Minor: "9"},
			want:    false,
			wantErr: false,
		},
		{
			name:    "unsupported major #1",
			v:       &version.Info{Major: "0", Minor: "14"},
			want:    false,
			wantErr: false,
		},
		{
			name:    "unsupported major #2",
			v:       &version.Info{Major: "2", Minor: "14"},
			want:    false,
			wantErr: false,
		},
		{
			name:    "invalid minor",
			v:       &version.Info{Major: "1", Minor: "foo"},
			want:    false,
			wantErr: true,
		},
		{
			name:    "custom minor",
			v:       &version.Info{Major: "1", Minor: "10+"},
			want:    true,
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := shouldFallback(tt.v)
			assert.Equal(t, tt.wantErr, err != nil)
			assert.Equal(t, tt.want, got)
		})
	}
}
