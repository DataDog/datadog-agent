// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package servicefilter

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/tagset"
)

func TestNewAllowlistEmptyReturnsNil(t *testing.T) {
	assert.Nil(t, NewAllowlist(nil))
	assert.Nil(t, NewAllowlist([]string{}))
	assert.Nil(t, NewAllowlist([]string{"", "   ", "\t"}))
}

func TestNilAllowlistAllowsAll(t *testing.T) {
	var allowlist *Allowlist
	assert.True(t, allowlist.AllowsService(""))
	assert.True(t, allowlist.AllowsService("api"))
	assert.True(t, allowlist.AllowsTags(nil))
	assert.True(t, allowlist.AllowsTags([]string{"env:prod"}))
	assert.True(t, allowlist.AllowsCompositeTags(tagset.CompositeTags{}))
}

func TestAllowlistTrimmingAndDeduplication(t *testing.T) {
	allowlist := NewAllowlist([]string{" api ", "api", "", "web", "\tweb\n"})
	require.NotNil(t, allowlist)
	assert.Equal(t, []string{"api", "web"}, allowlist.services)
	assert.Equal(t, []string{"service:api", "service:web"}, allowlist.serviceTags)
	assert.Nil(t, allowlist.serviceSet)
	assert.Nil(t, allowlist.serviceTagSet)
}

func TestAllowlistMatchingSliceAndMapPaths(t *testing.T) {
	largeServices := make([]string, 0, 10)
	for idx := 0; idx < 10; idx++ {
		largeServices = append(largeServices, fmt.Sprintf("svc-%d", idx))
	}

	cases := []struct {
		name     string
		services []string
		allowed  string
		expect   func(*testing.T, *Allowlist)
	}{
		{
			name:     "small slice path",
			services: []string{"api", "worker"},
			allowed:  "api",
			expect: func(t *testing.T, allowlist *Allowlist) {
				assert.Nil(t, allowlist.serviceSet)
			},
		},
		{
			name:     "large map path",
			services: largeServices,
			allowed:  "svc-7",
			expect: func(t *testing.T, allowlist *Allowlist) {
				assert.NotNil(t, allowlist.serviceSet)
				assert.NotNil(t, allowlist.serviceTagSet)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			allowlist := NewAllowlist(tc.services)
			require.NotNil(t, allowlist)
			tc.expect(t, allowlist)

			assert.True(t, allowlist.AllowsService(tc.allowed))
			assert.False(t, allowlist.AllowsService(""))
			assert.False(t, allowlist.AllowsService("unknown"))
			assert.False(t, allowlist.AllowsService("API"))

			assert.True(t, allowlist.AllowsTags([]string{"env:prod", "service:" + tc.allowed}))
			assert.True(t, allowlist.AllowsTags([]string{"service:other", "service:" + tc.allowed}))
			assert.False(t, allowlist.AllowsTags([]string{"env:prod", "service:other"}))
			assert.False(t, allowlist.AllowsTags([]string{"service:"}))
			assert.False(t, allowlist.AllowsTags([]string{"source:" + tc.allowed}))
			assert.False(t, allowlist.AllowsTags([]string{"env:prod"}))
			assert.False(t, allowlist.AllowsTags(nil))

			assert.True(t, allowlist.AllowsCompositeTags(tagset.NewCompositeTags([]string{"service:" + tc.allowed}, []string{"env:prod"})))
			assert.True(t, allowlist.AllowsCompositeTags(tagset.NewCompositeTags([]string{"env:prod"}, []string{"service:" + tc.allowed})))
			assert.False(t, allowlist.AllowsCompositeTags(tagset.NewCompositeTags([]string{"env:prod"}, []string{"host:node-1"})))
			assert.False(t, allowlist.AllowsCompositeTags(tagset.CompositeTags{}))
		})
	}
}

func TestAllowlistZeroAllocs(t *testing.T) {
	small := NewAllowlist([]string{"api", "web"})
	large := NewAllowlist([]string{"s1", "s2", "s3", "s4", "s5", "s6", "s7", "s8", "s9", "s10"})
	tags := []string{"env:prod", "kube_namespace:default", "pod_name:web-1", "service:other"}
	composite := tagset.NewCompositeTags([]string{"env:prod", "host:h1"}, []string{"service:other", "team:core"})

	for _, tc := range []struct {
		name      string
		allowlist *Allowlist
	}{
		{name: "small", allowlist: small},
		{name: "large", allowlist: large},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, float64(0), testing.AllocsPerRun(100, func() {
				_ = tc.allowlist.AllowsService("other")
			}))
			assert.Equal(t, float64(0), testing.AllocsPerRun(100, func() {
				_ = tc.allowlist.AllowsTags(tags)
			}))
			assert.Equal(t, float64(0), testing.AllocsPerRun(100, func() {
				_ = tc.allowlist.AllowsCompositeTags(composite)
			}))
		})
	}
}
