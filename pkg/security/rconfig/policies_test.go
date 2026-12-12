// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package rconfig

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/config/remote/client"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
)

func TestLoadPoliciesSkipsUnparsablePolicy(t *testing.T) {
	c, err := client.NewClient(nil, client.WithoutTufVerification())
	require.NoError(t, err)

	validPolicy := []byte(`
version: 1.2.3
rules:
  - id: foo
    expression: open.file.path == "/etc/foo"
`)

	r := &RCPolicyProvider{
		client: c,
		lastDefaults: map[string]state.RawConfig{
			"datadog/2/CWS_DD/bad/config":  {Config: []byte("rules: {id: foo"), Metadata: state.Metadata{ID: "bad"}},
			"datadog/2/CWS_DD/good/config": {Config: validPolicy, Metadata: state.Metadata{ID: "good"}},
		},
	}

	policies, errs := r.LoadPolicies(nil, nil)

	assert.Error(t, errs.ErrorOrNil())
	require.Len(t, policies, 1)
	require.NotNil(t, policies[0])
	assert.Equal(t, "good", policies[0].Info.Name)
}

func TestLoadPoliciesSortsCustomPoliciesBySpecificityAndRecency(t *testing.T) {
	makePolicy := func(extra string) []byte {
		return []byte("version: 1.0.0\n" + extra + "rules:\n  - id: rule_1\n    expression: open.file.path == \"/etc/foo\"\n")
	}

	policyNames := func(t *testing.T, r *RCPolicyProvider) []string {
		t.Helper()
		policies, errs := r.LoadPolicies(nil, nil)
		require.NoError(t, errs.ErrorOrNil())
		names := make([]string, 0, len(policies))
		for _, p := range policies {
			names = append(names, p.Info.Name)
		}
		return names
	}

	t.Run("specificity ascending overrides cfgPath order", func(t *testing.T) {
		c, err := client.NewClient(nil, client.WithoutTufVerification())
		require.NoError(t, err)

		r := &RCPolicyProvider{
			client: c,
			lastCustoms: map[string]state.RawConfig{
				"datadog/2/CWS_CUSTOM/z-untargeted/config": {
					Config:   makePolicy("override_specificity: 0\nupdated_at: 300\n"),
					Metadata: state.Metadata{ID: "untargeted"},
				},
				"datadog/2/CWS_CUSTOM/y-tag-1/config": {
					Config:   makePolicy("override_specificity: 101\nupdated_at: 200\n"),
					Metadata: state.Metadata{ID: "tag-1"},
				},
				"datadog/2/CWS_CUSTOM/x-tag-2/config": {
					Config:   makePolicy("override_specificity: 102\nupdated_at: 100\n"),
					Metadata: state.Metadata{ID: "tag-2"},
				},
				"datadog/2/CWS_CUSTOM/a-host/config": {
					Config:   makePolicy("override_specificity: 1000\nupdated_at: 50\n"),
					Metadata: state.Metadata{ID: "host"},
				},
			},
		}

		assert.Equal(t, []string{"untargeted", "tag-1", "tag-2", "host"}, policyNames(t, r))
	})

	t.Run("recency breaks ties for same specificity", func(t *testing.T) {
		c, err := client.NewClient(nil, client.WithoutTufVerification())
		require.NoError(t, err)

		r := &RCPolicyProvider{
			client: c,
			lastCustoms: map[string]state.RawConfig{
				"datadog/2/CWS_CUSTOM/a-newer/config": {
					Config:   makePolicy("override_specificity: 101\nupdated_at: 200\n"),
					Metadata: state.Metadata{ID: "newer"},
				},
				"datadog/2/CWS_CUSTOM/z-older/config": {
					Config:   makePolicy("override_specificity: 101\nupdated_at: 100\n"),
					Metadata: state.Metadata{ID: "older"},
				},
			},
		}

		assert.Equal(t, []string{"older", "newer"}, policyNames(t, r))
	})

	t.Run("alphabetical cfgPath fallback when metadata omitted", func(t *testing.T) {
		c, err := client.NewClient(nil, client.WithoutTufVerification())
		require.NoError(t, err)

		r := &RCPolicyProvider{
			client: c,
			lastCustoms: map[string]state.RawConfig{
				"datadog/2/CWS_CUSTOM/c-policy/config": {
					Config:   makePolicy(""),
					Metadata: state.Metadata{ID: "c-policy"},
				},
				"datadog/2/CWS_CUSTOM/a-policy/config": {
					Config:   makePolicy(""),
					Metadata: state.Metadata{ID: "a-policy"},
				},
				"datadog/2/CWS_CUSTOM/b-policy/config": {
					Config:   makePolicy(""),
					Metadata: state.Metadata{ID: "b-policy"},
				},
			},
		}

		assert.Equal(t, []string{"a-policy", "b-policy", "c-policy"}, policyNames(t, r))
	})

	t.Run("defaults precede sorted customs which precede remediations", func(t *testing.T) {
		c, err := client.NewClient(nil, client.WithoutTufVerification())
		require.NoError(t, err)

		r := &RCPolicyProvider{
			client: c,
			lastDefaults: map[string]state.RawConfig{
				"datadog/2/CWS_DD/default/config": {
					Config:   makePolicy(""),
					Metadata: state.Metadata{ID: "default"},
				},
			},
			lastCustoms: map[string]state.RawConfig{
				"datadog/2/CWS_CUSTOM/a-host/config": {
					Config:   makePolicy("override_specificity: 1000\n"),
					Metadata: state.Metadata{ID: "host"},
				},
				"datadog/2/CWS_CUSTOM/z-untargeted/config": {
					Config:   makePolicy("override_specificity: 0\n"),
					Metadata: state.Metadata{ID: "untargeted"},
				},
			},
			lastRemediations: map[string]state.RawConfig{
				"datadog/2/CWS_REMEDIATION/rem/config": {
					Config:   makePolicy(""),
					Metadata: state.Metadata{ID: "remediation"},
				},
			},
		}

		assert.Equal(t, []string{"default", "untargeted", "host", "remediation"}, policyNames(t, r))
	})
}
