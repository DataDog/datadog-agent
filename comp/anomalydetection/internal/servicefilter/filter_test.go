// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package servicefilter

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/tagset"
	pkglog "github.com/DataDog/datadog-agent/pkg/util/log"
)

type stubConfigReader struct {
	pkgconfigmodel.Reader
	strings map[string]string
	slices  map[string][]string
}

func (r *stubConfigReader) GetString(key string) string {
	return r.strings[key]
}

func (r *stubConfigReader) GetStringSlice(key string) []string {
	return r.slices[key]
}

func captureWarnLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	logger, err := pkglog.LoggerFromWriterWithMinLevelAndMsgFormat(&buf, pkglog.WarnLvl)
	require.NoError(t, err)
	pkglog.SetupLogger(logger, "warn")
	t.Cleanup(func() {
		pkglog.SetupLogger(pkglog.Default(), "off")
	})
	return &buf
}

func TestParsePolicy(t *testing.T) {
	policy, err := ParsePolicy("")
	require.NoError(t, err)
	assert.Equal(t, PolicyAllow, policy)

	policy, err = ParsePolicy("  ALLOW ")
	require.NoError(t, err)
	assert.Equal(t, PolicyAllow, policy)

	policy, err = ParsePolicy(" block ")
	require.NoError(t, err)
	assert.Equal(t, PolicyBlock, policy)

	policy, err = ParsePolicy("deny")
	require.Error(t, err)
	assert.Equal(t, PolicyAllow, policy)
}

func TestParseUntaggedPolicy(t *testing.T) {
	untagged, err := ParseUntaggedPolicy("")
	require.NoError(t, err)
	assert.Equal(t, UntaggedInherit, untagged)

	untagged, err = ParseUntaggedPolicy(" inherit ")
	require.NoError(t, err)
	assert.Equal(t, UntaggedInherit, untagged)

	untagged, err = ParseUntaggedPolicy("ALLOW")
	require.NoError(t, err)
	assert.Equal(t, UntaggedAllow, untagged)

	untagged, err = ParseUntaggedPolicy(" block ")
	require.NoError(t, err)
	assert.Equal(t, UntaggedBlock, untagged)

	untagged, err = ParseUntaggedPolicy("drop")
	require.Error(t, err)
	assert.Equal(t, UntaggedInherit, untagged)
}

func TestNewFilterStates(t *testing.T) {
	assert.Nil(t, NewFilter(PolicyAllow, UntaggedInherit, nil))
	assert.Nil(t, NewFilter(PolicyAllow, UntaggedAllow, []string{"", "   ", "\t"}))

	allowExceptUntagged := NewFilter(PolicyAllow, UntaggedBlock, nil)
	require.NotNil(t, allowExceptUntagged)
	assert.False(t, allowExceptUntagged.AllowsAll())
	assert.False(t, allowExceptUntagged.BlocksAll())
	assert.False(t, allowExceptUntagged.AllowsUntagged())
	assert.True(t, allowExceptUntagged.AllowsService("api"))
	assert.False(t, allowExceptUntagged.AllowsService(""))
	assert.False(t, allowExceptUntagged.AllowsTags([]string{"env:prod"}))
	assert.False(t, allowExceptUntagged.AllowsTags([]string{"service:"}))

	blockAll := NewFilter(PolicyBlock, UntaggedInherit, nil)
	require.NotNil(t, blockAll)
	assert.True(t, blockAll.BlocksAll())
	assert.False(t, blockAll.AllowsAll())
	assert.False(t, blockAll.AllowsUntagged())
	assert.False(t, blockAll.AllowsService("api"))
	assert.False(t, blockAll.AllowsService(""))

	blockTaggedAllowUntagged := NewFilter(PolicyBlock, UntaggedAllow, []string{"", "  "})
	require.NotNil(t, blockTaggedAllowUntagged)
	assert.False(t, blockTaggedAllowUntagged.BlocksAll())
	assert.False(t, blockTaggedAllowUntagged.AllowsAll())
	assert.True(t, blockTaggedAllowUntagged.AllowsUntagged())
	assert.True(t, blockTaggedAllowUntagged.AllowsService(""))
	assert.False(t, blockTaggedAllowUntagged.AllowsService("api"))
	assert.True(t, blockTaggedAllowUntagged.AllowsTags([]string{"env:prod"}))
	assert.False(t, blockTaggedAllowUntagged.AllowsTags([]string{"service:api"}))
}

func TestNilFilterAllowsAll(t *testing.T) {
	var filter *Filter
	assert.True(t, filter.AllowsAll())
	assert.False(t, filter.BlocksAll())
	assert.Equal(t, PolicyAllow, filter.Policy())
	assert.True(t, filter.AllowsUntagged())
	assert.True(t, filter.AllowsService(""))
	assert.True(t, filter.AllowsService("api"))
	assert.True(t, filter.AllowsTags(nil))
	assert.True(t, filter.AllowsTags([]string{"env:prod"}))
	assert.True(t, filter.AllowsCompositeTags(tagset.CompositeTags{}))
}

func TestFilterTrimmingAndDeduplication(t *testing.T) {
	filter := NewFilter(PolicyBlock, UntaggedInherit, []string{" api ", "api", "", "web", "\tweb\n"})
	require.NotNil(t, filter)
	assert.Equal(t, map[string]struct{}{"api": {}, "web": {}}, filter.serviceSet)
}

func TestFilterMatchingPolicies(t *testing.T) {
	largeServices := make([]string, 0, 10)
	for idx := 0; idx < 10; idx++ {
		largeServices = append(largeServices, fmt.Sprintf("svc-%d", idx))
	}

	cases := []struct {
		name        string
		policy      Policy
		untagged    UntaggedPolicy
		services    []string
		service     string
		expectMatch bool
		expectOther bool
		expectNoTag bool
	}{
		{
			name:        "block policy inherit untagged",
			policy:      PolicyBlock,
			untagged:    UntaggedInherit,
			services:    []string{"api", "worker"},
			service:     "api",
			expectMatch: true,
			expectOther: false,
			expectNoTag: false,
		},
		{
			name:        "block policy allow untagged",
			policy:      PolicyBlock,
			untagged:    UntaggedAllow,
			services:    largeServices,
			service:     "svc-7",
			expectMatch: true,
			expectOther: false,
			expectNoTag: true,
		},
		{
			name:        "allow policy inherit untagged",
			policy:      PolicyAllow,
			untagged:    UntaggedInherit,
			services:    []string{"db", "cache"},
			service:     "db",
			expectMatch: false,
			expectOther: true,
			expectNoTag: true,
		},
		{
			name:        "allow policy block untagged",
			policy:      PolicyAllow,
			untagged:    UntaggedBlock,
			services:    []string{"db"},
			service:     "db",
			expectMatch: false,
			expectOther: true,
			expectNoTag: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			filter := NewFilter(tc.policy, tc.untagged, tc.services)
			require.NotNil(t, filter)

			assert.Equal(t, tc.expectMatch, filter.AllowsService(tc.service))
			assert.Equal(t, tc.expectOther, filter.AllowsService("unknown"))
			assert.Equal(t, tc.expectOther, filter.AllowsService("API"))
			assert.Equal(t, tc.expectNoTag, filter.AllowsService(""))

			assert.Equal(t, tc.expectMatch, filter.AllowsTags([]string{"env:prod", "service:" + tc.service}))
			assert.Equal(t, tc.expectMatch, filter.AllowsTags([]string{"service:other", "service:" + tc.service}))
			assert.Equal(t, tc.expectOther, filter.AllowsTags([]string{"env:prod", "service:other"}))
			assert.Equal(t, tc.expectNoTag, filter.AllowsTags([]string{"service:"}))
			assert.Equal(t, tc.expectNoTag, filter.AllowsTags([]string{"source:" + tc.service}))
			assert.Equal(t, tc.expectNoTag, filter.AllowsTags([]string{"env:prod"}))
			assert.Equal(t, tc.expectNoTag, filter.AllowsTags(nil))

			assert.Equal(t, tc.expectMatch, filter.AllowsCompositeTags(tagset.NewCompositeTags([]string{"service:" + tc.service}, []string{"env:prod"})))
			assert.Equal(t, tc.expectMatch, filter.AllowsCompositeTags(tagset.NewCompositeTags([]string{"env:prod"}, []string{"service:" + tc.service})))
			assert.Equal(t, tc.expectMatch, filter.AllowsCompositeTags(tagset.NewCompositeTags([]string{"service:other"}, []string{"service:" + tc.service})))
			assert.Equal(t, tc.expectOther, filter.AllowsCompositeTags(tagset.NewCompositeTags([]string{"service:other"}, []string{"env:prod"})))
			assert.Equal(t, tc.expectNoTag, filter.AllowsCompositeTags(tagset.NewCompositeTags([]string{"env:prod"}, []string{"host:node-1"})))
			assert.Equal(t, tc.expectNoTag, filter.AllowsCompositeTags(tagset.CompositeTags{}))
		})
	}
}

func TestLoadFromConfigWarningsAndFallbacks(t *testing.T) {
	assert.Nil(t, LoadFromConfig(nil))

	t.Run("default empty config produces no warning", func(t *testing.T) {
		logs := captureWarnLogs(t)
		cfg := &stubConfigReader{
			strings: map[string]string{
				DefaultServicePolicyConfigKey: "allow",
				UntaggedPolicyConfigKey:       "inherit",
			},
			slices: map[string][]string{
				AllowedServicesConfigKey: {},
				BlockedServicesConfigKey: {},
			},
		}
		filter := LoadFromConfig(cfg)
		assert.Nil(t, filter)
		assert.Empty(t, logs.String())
	})

	t.Run("invalid policy falls back to allow and warns", func(t *testing.T) {
		logs := captureWarnLogs(t)
		cfg := &stubConfigReader{
			strings: map[string]string{
				DefaultServicePolicyConfigKey: "invalid",
				UntaggedPolicyConfigKey:       "bad",
			},
		}
		filter := LoadFromConfig(cfg)
		assert.Nil(t, filter)
		assert.Contains(t, logs.String(), DefaultServicePolicyConfigKey)
		assert.Contains(t, logs.String(), UntaggedPolicyConfigKey)
	})

	t.Run("opposing list warns and is ignored", func(t *testing.T) {
		logs := captureWarnLogs(t)
		cfg := &stubConfigReader{
			strings: map[string]string{
				DefaultServicePolicyConfigKey: "allow",
			},
			slices: map[string][]string{
				AllowedServicesConfigKey: {"api"},
				BlockedServicesConfigKey: {"db"},
			},
		}
		filter := LoadFromConfig(cfg)
		require.NotNil(t, filter)
		assert.True(t, filter.AllowsService("api"))
		assert.False(t, filter.AllowsService("db"))
		assert.Contains(t, logs.String(), AllowedServicesConfigKey)
	})

	t.Run("block policy with blocked_services warns and keeps allowed_services", func(t *testing.T) {
		logs := captureWarnLogs(t)
		cfg := &stubConfigReader{
			strings: map[string]string{
				DefaultServicePolicyConfigKey: "block",
				UntaggedPolicyConfigKey:       "allow",
			},
			slices: map[string][]string{
				AllowedServicesConfigKey: {"api"},
				BlockedServicesConfigKey: {"db"},
			},
		}
		filter := LoadFromConfig(cfg)
		require.NotNil(t, filter)
		assert.True(t, filter.AllowsService("api"))
		assert.False(t, filter.AllowsService("db"))
		assert.True(t, filter.AllowsService(""))
		assert.Contains(t, logs.String(), BlockedServicesConfigKey)
	})
}

func TestFilterZeroAllocs(t *testing.T) {
	blockFilter := NewFilter(PolicyBlock, UntaggedAllow, []string{"s1", "s2", "s3", "s4", "s5", "s6", "s7", "s8", "s9", "s10"})
	allowFilter := NewFilter(PolicyAllow, UntaggedBlock, []string{"db", "cache"})
	tags := []string{"env:prod", "kube_namespace:default", "pod_name:web-1", "service:other"}
	composite := tagset.NewCompositeTags([]string{"env:prod", "host:h1"}, []string{"service:other", "team:core"})

	for _, tc := range []struct {
		name   string
		filter *Filter
	}{
		{name: "block_allow_untagged", filter: blockFilter},
		{name: "allow_block_untagged", filter: allowFilter},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, float64(0), testing.AllocsPerRun(100, func() {
				_ = tc.filter.AllowsService("other")
			}))
			assert.Equal(t, float64(0), testing.AllocsPerRun(100, func() {
				_ = tc.filter.AllowsTags(tags)
			}))
			assert.Equal(t, float64(0), testing.AllocsPerRun(100, func() {
				_ = tc.filter.AllowsCompositeTags(composite)
			}))
		})
	}
}

func TestLoadConfigAndBuildFilter(t *testing.T) {
	cfg := &stubConfigReader{
		strings: map[string]string{
			DefaultServicePolicyConfigKey: "block",
			UntaggedPolicyConfigKey:       "allow",
		},
		slices: map[string][]string{
			AllowedServicesConfigKey: {" payments ", "", "auth", "payments"},
		},
	}

	loaded := LoadConfig(cfg)
	assert.Equal(t, PolicyBlock, loaded.DefaultPolicy)
	assert.Equal(t, UntaggedAllow, loaded.UntaggedPolicy)
	assert.Equal(t, []string{"auth", "payments"}, loaded.StaticServices)

	staticOnly := loaded.BuildFilter(nil)
	require.NotNil(t, staticOnly)
	assert.True(t, staticOnly.AllowsService("auth"))
	assert.True(t, staticOnly.AllowsService("payments"))
	assert.False(t, staticOnly.AllowsService("billing"))
	assert.True(t, staticOnly.AllowsUntagged())

	withDynamic := loaded.BuildFilter([]string{"billing", "payments"})
	require.NotNil(t, withDynamic)
	assert.True(t, withDynamic.AllowsService("auth"))
	assert.True(t, withDynamic.AllowsService("payments"))
	assert.True(t, withDynamic.AllowsService("billing"))
	assert.False(t, withDynamic.AllowsService("orders"))
}

func TestExtractServicesFromTags(t *testing.T) {
	tags := []string{
		"env:prod",
		"service:",
		"service:   ",
		"service:payments",
		"service:auth",
		"service:payments",
		"source:containerd",
	}
	assert.Equal(t, []string{"auth", "payments"}, ExtractServicesFromTags(tags))
	assert.Nil(t, ExtractServicesFromTags([]string{"env:prod", "service:"}))
}
