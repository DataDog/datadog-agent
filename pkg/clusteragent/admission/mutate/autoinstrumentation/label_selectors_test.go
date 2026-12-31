// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package autoinstrumentation_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/common"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/autoinstrumentation"
	mutatecommon "github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/common"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/common/testutil"
)

func NewFakeLabelSelector() *autoinstrumentation.LabelSelectors {
	return autoinstrumentation.NewLabelSelectors(&autoinstrumentation.LabelSelectorsConfig{
		Enabled:            false,
		OnDemand:           false,
		MutateUnlabelled:   false,
		DisabledNamespaces: []string{},
	})
}

func TestLabelSelectorsConfig(t *testing.T) {
	tests := map[string]struct {
		config   map[string]any
		expected *autoinstrumentation.LabelSelectorsConfig
	}{
		"default values match expected": {
			expected: &autoinstrumentation.LabelSelectorsConfig{
				Enabled:            false,
				OnDemand:           true,
				MutateUnlabelled:   false,
				APMBasic:           true,
				DisabledNamespaces: []string{},
			},
		},
		"overridden values match expected": {
			config: map[string]any{
				"apm_config.instrumentation.enabled":             true,
				"apm_config.instrumentation.on_demand":           false,
				"admission_controller.mutate_unlabelled":         true,
				"admission_controller.add_aks_selectors":         true,
				"apm_config.instrumentation.disabled_namespaces": []string{"foo"},
				"apm_config.instrumentation.apm_basic.enabled":   false,
				"instrumentation_crd_controller.enabled":         true,
			},
			expected: &autoinstrumentation.LabelSelectorsConfig{
				Enabled:            true,
				OnDemand:           false,
				MutateUnlabelled:   true,
				APMBasic:           false,
				DisabledNamespaces: []string{"foo"},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			mockConfig := testutil.FakeConfigWithValues(t, test.config)
			actual := autoinstrumentation.NewLabelSelectorsConfig(mockConfig)
			require.Equal(t, test.expected, actual)
		})
	}
}

func TestAPMBasicDefaultObjectSelector(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		name := "default enabled"
		if disabled {
			name = "explicitly disabled"
		}
		t.Run(name, func(t *testing.T) {
			values := map[string]any{
				"apm_config.instrumentation.enabled":     false,
				"apm_config.instrumentation.on_demand":   false,
				"admission_controller.mutate_unlabelled": false,
				"gpu.tracing.enabled":                    false,
			}
			if disabled {
				values["apm_config.instrumentation.apm_basic.enabled"] = false
			}
			cfg := autoinstrumentation.NewLabelSelectorsConfig(testutil.FakeConfigWithValues(t, values))
			_, objectSelector := autoinstrumentation.NewLabelSelectors(cfg).Get(false)
			require.NotNil(t, objectSelector)
			selector, err := metav1.LabelSelectorAsSelector(objectSelector)
			require.NoError(t, err)

			for _, tc := range []struct {
				name   string
				labels labels.Set
				want   bool
			}{
				{name: "no admission label", labels: labels.Set{}, want: !disabled},
				{name: "APM Basic label only", labels: labels.Set{"admission.datadoghq.com/apm-basic.enabled": "true"}, want: !disabled},
				{name: "general admission opt-in", labels: labels.Set{common.EnabledLabelKey: "true"}, want: true},
				{name: "explicit opt-out", labels: labels.Set{common.EnabledLabelKey: "false"}, want: false},
				{name: "opt-out overrides APM Basic label", labels: labels.Set{common.EnabledLabelKey: "false", "admission.datadoghq.com/apm-basic.enabled": "true"}, want: false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					require.Equal(t, tc.want, selector.Matches(tc.labels))
				})
			}
		})
	}
}

func TestLabelSelectors(t *testing.T) {
	tests := map[string]struct {
		config                    *autoinstrumentation.LabelSelectorsConfig
		useNamespaceSelector      bool
		expectedNamespaceSelector *metav1.LabelSelector
		expectedObjectSelector    *metav1.LabelSelector
	}{
		"by default, everything should be allowed except for disabled namespaces and disable labels": {
			config: &autoinstrumentation.LabelSelectorsConfig{
				Enabled: true,
			},
			useNamespaceSelector: false,
			expectedNamespaceSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      common.NamespaceLabelKey,
						Operator: metav1.LabelSelectorOpNotIn,
						Values:   mutatecommon.DefaultDisabledNamespaces(),
					},
				},
			},
			expectedObjectSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      common.EnabledLabelKey,
						Operator: metav1.LabelSelectorOpNotIn,
						Values:   []string{"false"},
					},
				},
			},
		},
		"by default, if we are using the namespace selector only, then both expressions should be in the namespace selector": {
			config: &autoinstrumentation.LabelSelectorsConfig{
				Enabled: true,
			},
			useNamespaceSelector: true,
			expectedNamespaceSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      common.EnabledLabelKey,
						Operator: metav1.LabelSelectorOpNotIn,
						Values:   []string{"false"},
					},
					{
						Key:      common.NamespaceLabelKey,
						Operator: metav1.LabelSelectorOpNotIn,
						Values:   mutatecommon.DefaultDisabledNamespaces(),
					},
				},
			},
			expectedObjectSelector: nil,
		},
		"when instrumentation is disabled and mutate unlabelled is also disabled, only enable labels should be selected": {
			config: &autoinstrumentation.LabelSelectorsConfig{
				Enabled:          false,
				OnDemand:         false,
				MutateUnlabelled: false,
			},
			useNamespaceSelector: false,
			expectedNamespaceSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      common.NamespaceLabelKey,
						Operator: metav1.LabelSelectorOpNotIn,
						Values:   mutatecommon.DefaultDisabledNamespaces(),
					},
				},
			},
			expectedObjectSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					common.EnabledLabelKey: "true",
				},
			},
		},
		"when on-demand instrumentation is enabled, everything except explicit opt-outs should be selected": {
			config: &autoinstrumentation.LabelSelectorsConfig{
				Enabled:          false,
				OnDemand:         true,
				MutateUnlabelled: false,
			},
			useNamespaceSelector: false,
			expectedNamespaceSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      common.NamespaceLabelKey,
						Operator: metav1.LabelSelectorOpNotIn,
						Values:   mutatecommon.DefaultDisabledNamespaces(),
					},
				},
			},
			expectedObjectSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      common.EnabledLabelKey,
						Operator: metav1.LabelSelectorOpNotIn,
						Values:   []string{"false"},
					},
				},
			},
		},
		"when instrumentation is disabled but mutate unlabelled is enabled, only enable labels should be selected": {
			config: &autoinstrumentation.LabelSelectorsConfig{
				Enabled:          false,
				MutateUnlabelled: true,
			},
			useNamespaceSelector: false,
			expectedNamespaceSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      common.NamespaceLabelKey,
						Operator: metav1.LabelSelectorOpNotIn,
						Values:   mutatecommon.DefaultDisabledNamespaces(),
					},
				},
			},
			expectedObjectSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      common.EnabledLabelKey,
						Operator: metav1.LabelSelectorOpNotIn,
						Values:   []string{"false"},
					},
				},
			},
		},
		"disabled namespaces should be appended to the default disabled namepsaces": {
			config: &autoinstrumentation.LabelSelectorsConfig{
				Enabled:            true,
				DisabledNamespaces: []string{"foo"},
			},
			useNamespaceSelector: false,
			expectedNamespaceSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      common.NamespaceLabelKey,
						Operator: metav1.LabelSelectorOpNotIn,
						Values:   append(mutatecommon.DefaultDisabledNamespaces(), "foo"),
					},
				},
			},
			expectedObjectSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{
					{
						Key:      common.EnabledLabelKey,
						Operator: metav1.LabelSelectorOpNotIn,
						Values:   []string{"false"},
					},
				},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			labelSelectors := autoinstrumentation.NewLabelSelectors(test.config)
			actualNamesapaceSelector, actualObjectSelector := labelSelectors.Get(test.useNamespaceSelector)
			require.Equal(t, test.expectedNamespaceSelector, actualNamesapaceSelector, "namespace selector does not match expected")
			require.Equal(t, test.expectedObjectSelector, actualObjectSelector, "object selector does not match expected")
		})
	}
}

func TestWebhookAKSSelectors(t *testing.T) {
	tests := map[string]struct {
		addAKSSelectors bool
	}{
		"AKS selectors disabled: no AKS-specific requirements on the registered webhook": {
			addAKSSelectors: false,
		},
		"AKS selectors enabled: the registered webhook carries the AKS-required exclusions": {
			addAKSSelectors: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			mockConfig := testutil.FakeConfigWithValues(t, map[string]any{
				"apm_config.instrumentation.enabled":     true,
				"admission_controller.add_aks_selectors": test.addAKSSelectors,
			})

			webhookConfig := autoinstrumentation.NewWebhookConfig(mockConfig)
			labelSelectors := autoinstrumentation.NewLabelSelectors(autoinstrumentation.NewLabelSelectorsConfig(mockConfig))
			webhook, err := autoinstrumentation.NewWebhook(webhookConfig, nil, labelSelectors)
			require.NoError(t, err)

			namespaceSelector, _ := webhook.LabelSelectors(false)
			finalSelector := common.EnsureAKSSelectors(namespaceSelector)

			for _, req := range common.AzureAKSLabelSelectorRequirement() {
				if test.addAKSSelectors {
					require.Contains(t, finalSelector.MatchExpressions, req)
				} else {
					require.NotContains(t, finalSelector.MatchExpressions, req)
				}
			}
		})
	}
}
