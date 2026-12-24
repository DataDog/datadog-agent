// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// CWS is not supported on AIX.
//go:build !aix

// Package monitor holds rules related files
package monitor

import (
	"encoding/json"
	"math"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/Masterminds/semver/v3"
	gocmp "github.com/google/go-cmp/cmp"

	multierror "github.com/hashicorp/go-multierror"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/rules/filtermodel"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
)

type testPolicy struct {
	info rules.PolicyInfo
	def  rules.PolicyDef
}

type testCase struct {
	name                 string
	policies             []*testPolicy
	expectedPolicyStates []*PolicyState
	model                *model.Model
	eventTypeEnabled     map[eval.EventType]bool
}

func TestPolicyMonitorPolicyState(t *testing.T) {

	testCases := []*testCase{
		{
			name:                 "no policy",
			policies:             nil,
			expectedPolicyStates: nil,
		},
		{
			name: "single policy",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:   "Policy A",
						Source: "test",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy A",
						Source: "test",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
						},
					},
				},
			},
		},
		{
			// the capture pattern is what distinguishes an action storing part of a
			// field from one storing the whole of it, so it has to be reported
			name: "rule with a capture set action",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:   "Policy A",
						Source: "test",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
								Actions: []*rules.ActionDefinition{
									{
										Set: &rules.SetDefinition{
											Name:    "artifact",
											Field:   "process.file.path", // use field available for both Linux and Windows
											Capture: "/orchestration/([^/]+)/",
											Scope:   "process",
										},
									},
								},
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy A",
						Source: "test",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
							Actions: []RuleAction{
								{
									Status: ActionStatusLoaded,
									Set: &RuleSetAction{
										Name:    "artifact",
										Field:   "process.file.path",
										Capture: "/orchestration/([^/]+)/",
										Scope:   "process",
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "rule with an invalid action",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:   "Policy A",
						Source: "test",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
								Actions: []*rules.ActionDefinition{
									{
										Kill: &rules.KillDefinition{
											Signal: "SIGKILL",
										},
										Hash: &rules.HashDefinition{},
									},
									{
										Log: &rules.LogDefinition{
											Level:   "info",
											Message: "hello",
										},
									},
								},
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy A",
						Source: "test",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
							Actions: []RuleAction{
								{
									Status: ActionStatusLoaded,
									Log: &LogAction{
										Level:   "info",
										Message: "hello",
									},
								},
								{
									Status:  ActionStatusRejected,
									Message: "only one action can be specified",
									Kill: &RuleKillAction{
										Signal: "SIGKILL",
									},
									Hash: &HashAction{
										Enabled: true,
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "rule with no expression",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:   "Policy A",
						Source: "test",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID: "rule_a",
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy A",
						Source: "test",
					},
					Status: PolicyStatusFullyRejected,
					Rules: []*RuleState{
						{
							ID:      "rule_a",
							Status:  "error",
							Message: rules.ErrRuleWithoutExpression.Error(),
						},
					},
				},
			},
		},
		{
			name: "empty policy",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:   "Empty Policy",
						Source: "test",
					},
					def: rules.PolicyDef{},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Empty Policy",
						Source: "test",
					},
					Status:  PolicyStatusError,
					Message: rules.ErrPolicyIsEmpty.Error(),
				},
			},
		},
		{
			name: "multiple policies with same erroneous rule",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:   "Policy A",
						Source: "test",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.foo.bar == "/etc/foo/bar"`,
							},
							{
								ID:         "rule_b",
								Expression: `foo.bar.path == "/etc/foo/bar"`,
							},
						},
					},
				},
				{
					info: rules.PolicyInfo{
						Name:   "Policy B",
						Source: "test",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.foo.bar == "/etc/foo/bar"`,
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy A",
						Source: "test",
					},
					Status: PolicyStatusFullyRejected,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.foo.bar == "/etc/foo/bar"`,
							Status:     "error",
							Message:    "rule compilation error: field `exec.foo.bar` not found",
						},
						{
							ID:         "rule_b",
							Expression: `foo.bar.path == "/etc/foo/bar"`,
							Status:     "error",
							Message:    "rule compilation error: field `foo.bar.path` not found",
						},
					},
				},
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy B",
						Source: "test",
					},
					Status: PolicyStatusFullyRejected,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.foo.bar == "/etc/foo/bar"`,
							Status:     "error",
							Message:    "rule compilation error: field `exec.foo.bar` not found",
						},
					},
				},
			},
		},
		{
			name: "partially loaded policy",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:   "Policy A",
						Source: "test",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.foo.bar == "/etc/foo/bar"`,
							},
							{
								ID:         "rule_b",
								Expression: `exec.file.path == "/etc/foo/bar"`,
							},
						},
					},
				},
				{
					info: rules.PolicyInfo{
						Name:   "Policy B",
						Source: "test",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.foo.bar == "/etc/foo/bar"`,
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy A",
						Source: "test",
					},
					Status: PolicyStatusPartiallyLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_b",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
						},
						{
							ID:         "rule_a",
							Expression: `exec.foo.bar == "/etc/foo/bar"`,
							Status:     "error",
							Message:    "rule compilation error: field `exec.foo.bar` not found",
						},
					},
				},
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy B",
						Source: "test",
					},
					Status: PolicyStatusFullyRejected,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.foo.bar == "/etc/foo/bar"`,
							Status:     "error",
							Message:    "rule compilation error: field `exec.foo.bar` not found",
						},
					},
				},
			},
		},
		{
			name: "policy with one filtered rule",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:   "Policy A",
						Source: "test",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
							},
							{
								ID:                     "rule_b",
								Expression:             `exec.file.path == "/etc/foo/baz"`,
								AgentVersionConstraint: "< 0.0.1",
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy A",
						Source: "test",
					},
					Status: PolicyStatusPartiallyFiltered,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
						},
						{
							ID:                     "rule_b",
							Expression:             `exec.file.path == "/etc/foo/baz"`,
							Status:                 "filtered",
							Message:                "this agent version doesn't support this rule",
							FilterType:             string(rules.FilterTypeAgentVersion),
							AgentVersionConstraint: "< 0.0.1",
						},
					},
				},
			},
		},
		{
			name: "policy with only filtered rules",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:   "Policy A",
						Source: "test",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:                     "rule_a",
								Expression:             `exec.file.path == "/etc/foo/bar"`,
								AgentVersionConstraint: "< 0.0.1",
							},
							{
								ID:                     "rule_b",
								Expression:             `exec.file.path == "/etc/foo/baz"`,
								AgentVersionConstraint: "< 0.0.2",
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy A",
						Source: "test",
					},
					Status: PolicyStatusFullyFiltered,
					Rules: []*RuleState{
						{
							ID:                     "rule_a",
							Expression:             `exec.file.path == "/etc/foo/bar"`,
							Status:                 "filtered",
							Message:                "this agent version doesn't support this rule",
							FilterType:             string(rules.FilterTypeAgentVersion),
							AgentVersionConstraint: "< 0.0.1",
						},
						{
							ID:                     "rule_b",
							Expression:             `exec.file.path == "/etc/foo/baz"`,
							Status:                 "filtered",
							Message:                "this agent version doesn't support this rule",
							FilterType:             string(rules.FilterTypeAgentVersion),
							AgentVersionConstraint: "< 0.0.2",
						},
					},
				},
			},
		},
		{
			// a `null` entry in the YAML actions list yields a nil action definition
			name: "filtered rule with a null action",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:   "Policy A",
						Source: "test",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:                     "rule_a",
								Expression:             `exec.file.path == "/etc/foo/bar"`,
								AgentVersionConstraint: "< 0.0.1",
								Actions: []*rules.ActionDefinition{
									nil,
									{
										Kill: &rules.KillDefinition{
											Signal: "SIGKILL",
										},
									},
								},
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy A",
						Source: "test",
					},
					Status: PolicyStatusFullyFiltered,
					Rules: []*RuleState{
						{
							ID:                     "rule_a",
							Expression:             `exec.file.path == "/etc/foo/bar"`,
							Status:                 "filtered",
							Message:                "this agent version doesn't support this rule",
							FilterType:             string(rules.FilterTypeAgentVersion),
							AgentVersionConstraint: "< 0.0.1",
							Actions: []RuleAction{
								{
									Status: ActionStatusRejected,
									Kill: &RuleKillAction{
										Signal: "SIGKILL",
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "multiple rules with one agent constraint passing",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:   "Policy A",
						Source: "test",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:                     "rule_a",
								Expression:             `exec.file.path == "/etc/foo/bar"`,
								AgentVersionConstraint: "< 0.0.1",
							},
							{
								ID:                     "rule_a",
								Expression:             `exec.file.path == "/etc/foo/bar" && exec.file.name == "bar"`,
								AgentVersionConstraint: "< 0.0.2",
							},
							{
								ID:                     "rule_a",
								Expression:             `exec.file.path == "/etc/foo/bar" && exec.file.name == "bar" && exec.pid == 42`,
								AgentVersionConstraint: "~7.x",
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy A",
						Source: "test",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:                     "rule_a",
							Expression:             `exec.file.path == "/etc/foo/bar" && exec.file.name == "bar" && exec.pid == 42`,
							Status:                 "loaded",
							AgentVersionConstraint: "~7.x",
						},
					},
				},
			},
		},
		{
			name: "multiple policies with same rules but different constraints",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:   "Policy A",
						Source: "test",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:                     "rule_a",
								Expression:             `exec.file.path == "/etc/foo/bar"`,
								AgentVersionConstraint: "< 0.0.1",
							},
							{
								ID:                     "rule_b",
								Expression:             `exec.file.path == "/etc/foo/baz"`,
								AgentVersionConstraint: "< 0.0.2",
							},
						},
					},
				},
				{
					info: rules.PolicyInfo{
						Name:   "Policy B",
						Source: "test",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:                     "rule_a",
								Expression:             `exec.file.path == "/etc/foo/bar" && exec.pid == 42`,
								AgentVersionConstraint: "~7.x",
							},
							{
								ID:                     "rule_b",
								Expression:             `exec.file.path == "/etc/foo/baz"`,
								AgentVersionConstraint: "< 0.0.2",
							},
							{
								ID:                     "rule_c",
								Expression:             `exec.file.path == "/etc/foo/qwak"`,
								AgentVersionConstraint: ">= 7.42.0",
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy A",
						Source: "test",
					},
					Status: PolicyStatusFullyFiltered,
					Rules: []*RuleState{
						{
							ID:                     "rule_a",
							Expression:             `exec.file.path == "/etc/foo/bar"`,
							Status:                 "filtered",
							Message:                "this agent version doesn't support this rule",
							FilterType:             string(rules.FilterTypeAgentVersion),
							AgentVersionConstraint: "< 0.0.1",
						},
						{
							ID:                     "rule_b",
							Expression:             `exec.file.path == "/etc/foo/baz"`,
							Status:                 "filtered",
							Message:                "this agent version doesn't support this rule",
							FilterType:             string(rules.FilterTypeAgentVersion),
							AgentVersionConstraint: "< 0.0.2",
						},
					},
				},
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy B",
						Source: "test",
					},
					Status: PolicyStatusPartiallyFiltered,
					Rules: []*RuleState{
						{
							ID:                     "rule_a",
							Expression:             `exec.file.path == "/etc/foo/bar" && exec.pid == 42`,
							Status:                 "loaded",
							AgentVersionConstraint: "~7.x",
						},
						{
							ID:                     "rule_c",
							Expression:             `exec.file.path == "/etc/foo/qwak"`,
							Status:                 "loaded",
							AgentVersionConstraint: ">= 7.42.0",
						},
						// this rule in error will be reported at the end of the policies list
						{
							ID:                     "rule_b",
							Expression:             `exec.file.path == "/etc/foo/baz"`,
							Status:                 "filtered",
							Message:                "this agent version doesn't support this rule",
							FilterType:             string(rules.FilterTypeAgentVersion),
							AgentVersionConstraint: "< 0.0.2",
						},
					},
				},
			},
		},
		{
			name: "multiple policies with rules with different priorities",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:         "Policy A",
						Source:       "test",
						InternalType: rules.CustomPolicyType,
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
								Priority:   500,
							},
							{
								ID:         "rule_b",
								Expression: `exec.file.path == "/etc/foo/baz"`,
								Priority:   999,
							},
						},
					},
				},
				{
					info: rules.PolicyInfo{
						Name:         "Policy B",
						Source:       "test",
						InternalType: rules.DefaultPolicyType,
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_c",
								Expression: `exec.file.path == "/etc/foo/bar" && exec.pid == 42`,
								Priority:   500,
							},
							{
								ID:         "rule_e",
								Expression: `exec.file.path == "/etc/foo/baz"`,
								Priority:   999,
							},
							{
								ID:         "rule_f",
								Expression: `exec.file.path == "/etc/foo/qwak"`,
								Priority:   100,
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy A",
						Source: "test",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_b",
							Expression: `exec.file.path == "/etc/foo/baz"`,
							Status:     "loaded",
							Priority:   999,
						},
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
							Priority:   500,
						},
					},
				},
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy B",
						Source: "test",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_e",
							Expression: `exec.file.path == "/etc/foo/baz"`,
							Status:     "loaded",
							Priority:   999,
						},
						{
							ID:         "rule_c",
							Expression: `exec.file.path == "/etc/foo/bar" && exec.pid == 42`,
							Status:     "loaded",
							Priority:   500,
						},
						{
							ID:         "rule_f",
							Expression: `exec.file.path == "/etc/foo/qwak"`,
							Status:     "loaded",
							Priority:   100,
						},
					},
				},
			},
		},
		{
			name: "multiple policies with the same rule",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:   "Policy A",
						Source: "test",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
							},
						},
					},
				},
				{
					info: rules.PolicyInfo{
						Name:   "Policy B",
						Source: "test",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy A",
						Source: "test",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
						},
					},
				},
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy B",
						Source: "test",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
						},
					},
				},
			},
		},
		{
			name: "rule disabled in default policy and enabled by a custom one",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:         "Policy A",
						Source:       "test",
						InternalType: rules.DefaultPolicyType,
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
								Disabled:   true,
							},
						},
					},
				},
				{
					info: rules.PolicyInfo{
						Name:         "Policy B",
						Source:       "test",
						InternalType: rules.CustomPolicyType,
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
								Disabled:   false,
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy A",
						Source: "test",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
							ModifiedBy: []*PolicyMetadata{
								{
									Name:   "Policy B",
									Source: "test",
								},
							},
						},
					},
				},
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy B",
						Source: "test",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
						},
					},
				},
			},
		},
		{
			name: "rule enabled in default policy and disabled by a custom one",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:         "Policy A",
						Source:       "test",
						InternalType: rules.DefaultPolicyType,
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
							},
							{
								ID:         "other_rule", // this rule should be untouched by the custom policy
								Expression: `exec.file.path == "/etc/foo/baz"`,
							},
						},
					},
				},
				{
					info: rules.PolicyInfo{
						Name:         "Policy B",
						Source:       "test",
						InternalType: rules.CustomPolicyType,
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
								Disabled:   true,
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy A",
						Source: "test",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "other_rule",
							Expression: `exec.file.path == "/etc/foo/baz"`,
							Status:     "loaded",
						},
					},
				},
			},
		},
		{
			name: "default rule with custom override adding kill action",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:         "Policy A",
						Source:       "test",
						InternalType: rules.DefaultPolicyType,
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
							},
						},
					},
				},
				{
					info: rules.PolicyInfo{
						Name:         "Policy B",
						Source:       "test",
						InternalType: rules.CustomPolicyType,
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
								Combine:    rules.OverridePolicy,
								OverrideOptions: rules.OverrideOptions{
									Fields: []rules.OverrideField{rules.OverrideActionFields},
								},
								Actions: []*rules.ActionDefinition{
									{
										Kill: &rules.KillDefinition{
											Signal: "SIGKILL",
										},
									},
								},
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy A",
						Source: "test",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
							Actions: []RuleAction{
								{
									Status: ActionStatusLoaded,
									Kill: &RuleKillAction{
										Signal: "SIGKILL",
									},
								},
							},
							ModifiedBy: []*PolicyMetadata{
								{
									Name:   "Policy B",
									Source: "test",
								},
							},
						},
					},
				},
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy B",
						Source: "test",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
							Actions: []RuleAction{
								{
									Status: ActionStatusLoaded,
									Kill: &RuleKillAction{
										Signal: "SIGKILL",
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "default rule modified by two custom policies",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:         "Policy A",
						Source:       "test",
						InternalType: rules.DefaultPolicyType,
						Version:      "0.0.1",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
							},
						},
					},
				},
				{
					info: rules.PolicyInfo{
						Name:         "Policy B",
						Source:       "test",
						InternalType: rules.CustomPolicyType,
						Version:      "0.0.2",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
								Combine:    rules.OverridePolicy,
								OverrideOptions: rules.OverrideOptions{
									Fields: []rules.OverrideField{rules.OverrideActionFields},
								},
								Actions: []*rules.ActionDefinition{
									{
										Kill: &rules.KillDefinition{
											Signal: "SIGKILL",
											Scope:  "container",
										},
									},
								},
							},
							{
								ID:         "other_rule_in_policy_b",
								Expression: `exec.file.path == "/etc/foo/baz"`,
							},
						},
					},
				},
				{
					info: rules.PolicyInfo{
						Name:         "Policy C",
						Source:       "test",
						InternalType: rules.CustomPolicyType,
						Version:      "0.0.3",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
								Combine:    rules.OverridePolicy,
								OverrideOptions: rules.OverrideOptions{
									Fields: []rules.OverrideField{rules.OverrideActionFields},
								},
								Actions: []*rules.ActionDefinition{
									{
										Hash: &rules.HashDefinition{
											Field: "exec.file",
										},
									},
								},
							},
							{
								ID:         "other_rule_in_policy_c",
								Expression: `exec.file.path == "/etc/foo/baz"`,
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:    "Policy A",
						Source:  "test",
						Version: "0.0.1",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
							Version:    "0.0.3",
							Actions: []RuleAction{
								{
									Status: ActionStatusLoaded,
									Kill: &RuleKillAction{
										Signal: "SIGKILL",
										Scope:  "container",
									},
								},
								{
									Status: ActionStatusLoaded,
									Hash: &HashAction{
										Enabled: true,
										Field:   "exec.file",
									},
								},
							},
							ModifiedBy: []*PolicyMetadata{
								{
									Name:    "Policy B",
									Source:  "test",
									Version: "0.0.2",
								},
								{
									Name:    "Policy C",
									Source:  "test",
									Version: "0.0.3",
								},
							},
						},
					},
				},
				{
					PolicyMetadata: PolicyMetadata{
						Name:    "Policy B",
						Source:  "test",
						Version: "0.0.2",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
							Version:    "0.0.3",
							Actions: []RuleAction{
								{
									Status: ActionStatusLoaded,
									Kill: &RuleKillAction{
										Signal: "SIGKILL",
										Scope:  "container",
									},
								},
								{
									Status: ActionStatusLoaded,
									Hash: &HashAction{
										Enabled: true,
										Field:   "exec.file",
									},
								},
							},
							ModifiedBy: []*PolicyMetadata{
								{
									Name:    "Policy C",
									Source:  "test",
									Version: "0.0.3",
								},
							},
						},
						{
							ID:         "other_rule_in_policy_b",
							Version:    "0.0.2",
							Expression: `exec.file.path == "/etc/foo/baz"`,
							Status:     "loaded",
						},
					},
				},
				{
					PolicyMetadata: PolicyMetadata{
						Name:    "Policy C",
						Source:  "test",
						Version: "0.0.3",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
							Version:    "0.0.3",
							Actions: []RuleAction{
								{
									Status: ActionStatusLoaded,
									Kill: &RuleKillAction{
										Signal: "SIGKILL",
										Scope:  "container",
									},
								},
								{
									Status: ActionStatusLoaded,
									Hash: &HashAction{
										Enabled: true,
										Field:   "exec.file",
									},
								},
							},
							ModifiedBy: []*PolicyMetadata{
								{
									Name:    "Policy B",
									Source:  "test",
									Version: "0.0.2",
								},
							},
						},
						{
							ID:         "other_rule_in_policy_c",
							Expression: `exec.file.path == "/etc/foo/baz"`,
							Version:    "0.0.3",
							Status:     "loaded",
						},
					},
				},
			},
		},
		{
			name: "same default rule and custom rules with conflicting set action fields",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:         "Default-A",
						Source:       "test",
						InternalType: rules.DefaultPolicyType,
						Version:      "0.0.3",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
								Actions: []*rules.ActionDefinition{
									{
										Filter: &[]string{"process.pid != 0 "}[0],
										Set: &rules.SetDefinition{
											Name:    "rtl_process_path_qwuUJ",
											Field:   "process.file.path", // use field available for both Linux and Windows
											TTL:     &rules.HumanReadableDuration{Duration: 3600000000000},
											Append:  true,
											Scope:   "process",
											Private: true,
										},
									},
									{
										Filter: &[]string{"process.pid != 0 "}[0],
										Set: &rules.SetDefinition{
											Name:    "rtl_process_parent_qwuUJ",
											Field:   "process.parent.file.path",
											TTL:     &rules.HumanReadableDuration{Duration: 3600000000000},
											Append:  true,
											Scope:   "process",
											Private: true,
										},
									},
								},
							},
						},
					},
				},
				{
					info: rules.PolicyInfo{
						Name:         "Custom-B",
						Source:       "test",
						InternalType: rules.CustomPolicyType,
						Version:      "0.0.2",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
								Combine:    "override",
								OverrideOptions: rules.OverrideOptions{
									Fields: []rules.OverrideField{
										"actions",
									},
								},
								Actions: []*rules.ActionDefinition{
									{
										Filter: &[]string{"process.pid != 0 "}[0],
										Set: &rules.SetDefinition{
											Name:    "rtl_process_path_qwuUJ",
											Field:   "process.file.path", // use field available for both Linux and Windows
											TTL:     &rules.HumanReadableDuration{Duration: 3600000000000},
											Append:  false,
											Scope:   "process",
											Private: true,
										},
									},
									{
										Filter: &[]string{"process.pid != 0 "}[0],
										Set: &rules.SetDefinition{
											Name:    "rtl_process_parent_qwuUJ",
											Field:   "process.parent.file.path",
											TTL:     &rules.HumanReadableDuration{Duration: 3600000000000},
											Append:  false,
											Scope:   "process",
											Private: true,
										},
									},
								},
							},
						},
					},
				},
				{
					info: rules.PolicyInfo{
						Name:         "Custom-C",
						Source:       "test",
						InternalType: rules.CustomPolicyType,
						Version:      "0.0.1",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
								Combine:    "override",
								OverrideOptions: rules.OverrideOptions{
									Fields: []rules.OverrideField{
										"actions",
									},
								},
								Actions: []*rules.ActionDefinition{
									{
										Filter: &[]string{"process.pid != 0 "}[0],
										Set: &rules.SetDefinition{
											Name:    "rtl_process_path_qwuUJ",
											Field:   "process.file.path", // use field available for both Linux and Windows
											TTL:     &rules.HumanReadableDuration{Duration: 3600000000000},
											Append:  false,
											Scope:   "process",
											Private: true,
										},
									},
									{
										Filter: &[]string{"process.pid != 0 "}[0],
										Set: &rules.SetDefinition{
											Name:    "rtl_process_parent_qwuUJ",
											Field:   "process.parent.file.path",
											TTL:     &rules.HumanReadableDuration{Duration: 3600000000000},
											Append:  false,
											Scope:   "process",
											Private: true,
										},
									},
								},
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:    "Custom-B",
						Source:  "test",
						Version: "0.0.2",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
							Version:    "0.0.2",
							ModifiedBy: []*PolicyMetadata{
								{
									Name:    "Custom-C",
									Source:  "test",
									Version: "0.0.1",
								},
							},
							Actions: []RuleAction{
								{
									Status: ActionStatusLoaded,
									Filter: &[]string{"process.pid != 0 "}[0],
									Set: &RuleSetAction{
										Name:    "rtl_process_path_qwuUJ",
										Field:   "process.file.path", // use field available for both Linux and Windows
										TTL:     "1h0m0s",
										Append:  true,
										Scope:   "process",
										Private: true,
									},
								},
								{
									Status: ActionStatusLoaded,
									Filter: &[]string{"process.pid != 0 "}[0],
									Set: &RuleSetAction{
										Name:    "rtl_process_parent_qwuUJ",
										Field:   "process.parent.file.path",
										TTL:     "1h0m0s",
										Append:  true,
										Scope:   "process",
										Private: true,
									},
								},
								{
									Status:  ActionStatusRejected,
									Message: "conflicting types for variable 'process.rtl_process_path_qwuUJ': *eval.ScopedStringVariable != *eval.ScopedStringArrayVariable",
									Filter:  &[]string{"process.pid != 0 "}[0],
									Set: &RuleSetAction{
										Name:    "rtl_process_path_qwuUJ",
										Field:   "process.file.path",
										TTL:     "1h0m0s",
										Scope:   "process",
										Private: true,
									},
								},
								{
									Status:  ActionStatusRejected,
									Message: "conflicting types for variable 'process.rtl_process_parent_qwuUJ': *eval.ScopedStringVariable != *eval.ScopedStringArrayVariable",
									Filter:  &[]string{"process.pid != 0 "}[0],
									Set: &RuleSetAction{
										Name:    "rtl_process_parent_qwuUJ",
										Field:   "process.parent.file.path",
										TTL:     "1h0m0s",
										Scope:   "process",
										Private: true,
									},
								},
							},
						},
					},
				},
				{
					PolicyMetadata: PolicyMetadata{
						Name:    "Custom-C",
						Source:  "test",
						Version: "0.0.1",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
							Version:    "0.0.2",
							ModifiedBy: []*PolicyMetadata{
								{
									Name:    "Custom-B",
									Source:  "test",
									Version: "0.0.2",
								},
							},
							Actions: []RuleAction{
								{
									Status: ActionStatusLoaded,
									Filter: &[]string{"process.pid != 0 "}[0],
									Set: &RuleSetAction{
										Name:    "rtl_process_path_qwuUJ",
										Field:   "process.file.path", // use field available for both Linux and Windows
										TTL:     "1h0m0s",
										Append:  true,
										Scope:   "process",
										Private: true,
									},
								},
								{
									Status: ActionStatusLoaded,
									Filter: &[]string{"process.pid != 0 "}[0],
									Set: &RuleSetAction{
										Name:    "rtl_process_parent_qwuUJ",
										Field:   "process.parent.file.path",
										TTL:     "1h0m0s",
										Append:  true,
										Scope:   "process",
										Private: true,
									},
								},
								{
									Status:  ActionStatusRejected,
									Message: "conflicting types for variable 'process.rtl_process_path_qwuUJ': *eval.ScopedStringVariable != *eval.ScopedStringArrayVariable",
									Filter:  &[]string{"process.pid != 0 "}[0],
									Set: &RuleSetAction{
										Name:    "rtl_process_path_qwuUJ",
										Field:   "process.file.path",
										TTL:     "1h0m0s",
										Scope:   "process",
										Private: true,
									},
								},
								{
									Status:  ActionStatusRejected,
									Message: "conflicting types for variable 'process.rtl_process_parent_qwuUJ': *eval.ScopedStringVariable != *eval.ScopedStringArrayVariable",
									Filter:  &[]string{"process.pid != 0 "}[0],
									Set: &RuleSetAction{
										Name:    "rtl_process_parent_qwuUJ",
										Field:   "process.parent.file.path",
										TTL:     "1h0m0s",
										Scope:   "process",
										Private: true,
									},
								},
							},
						},
					},
				},
				{
					PolicyMetadata: PolicyMetadata{
						Name:    "Default-A",
						Source:  "test",
						Version: "0.0.3",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
							Version:    "0.0.2",
							ModifiedBy: []*PolicyMetadata{
								{
									Name:    "Custom-B",
									Source:  "test",
									Version: "0.0.2",
								},
								{
									Name:    "Custom-C",
									Source:  "test",
									Version: "0.0.1",
								},
							},
							Actions: []RuleAction{
								{
									Status: ActionStatusLoaded,
									Filter: &[]string{"process.pid != 0 "}[0],
									Set: &RuleSetAction{
										Name:    "rtl_process_path_qwuUJ",
										Field:   "process.file.path", // use field available for both Linux and Windows
										TTL:     "1h0m0s",
										Append:  true,
										Scope:   "process",
										Private: true,
									},
								},
								{
									Status: ActionStatusLoaded,
									Filter: &[]string{"process.pid != 0 "}[0],
									Set: &RuleSetAction{
										Name:    "rtl_process_parent_qwuUJ",
										Field:   "process.parent.file.path",
										TTL:     "1h0m0s",
										Append:  true,
										Scope:   "process",
										Private: true,
									},
								},
								{
									Status:  ActionStatusRejected,
									Message: "conflicting types for variable 'process.rtl_process_path_qwuUJ': *eval.ScopedStringVariable != *eval.ScopedStringArrayVariable",
									Filter:  &[]string{"process.pid != 0 "}[0],
									Set: &RuleSetAction{
										Name:    "rtl_process_path_qwuUJ",
										Field:   "process.file.path",
										TTL:     "1h0m0s",
										Scope:   "process",
										Private: true,
									},
								},
								{
									Status:  ActionStatusRejected,
									Message: "conflicting types for variable 'process.rtl_process_parent_qwuUJ': *eval.ScopedStringVariable != *eval.ScopedStringArrayVariable",
									Filter:  &[]string{"process.pid != 0 "}[0],
									Set: &RuleSetAction{
										Name:    "rtl_process_parent_qwuUJ",
										Field:   "process.parent.file.path",
										TTL:     "1h0m0s",
										Scope:   "process",
										Private: true,
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "same default rule and custom rules with stale private flag on set actions",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:         "Default-A",
						Source:       "test",
						InternalType: rules.DefaultPolicyType,
						Version:      "0.0.3",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
								Actions: []*rules.ActionDefinition{
									{
										Filter: &[]string{"process.pid != 0 "}[0],
										Set: &rules.SetDefinition{
											Name:    "rtl_process_path_qwuUJ",
											Field:   "process.file.path", // use field available for both Linux and Windows
											TTL:     &rules.HumanReadableDuration{Duration: 3600000000000},
											Append:  true,
											Scope:   "process",
											Private: true,
										},
									},
									{
										Filter: &[]string{"process.pid != 0 "}[0],
										Set: &rules.SetDefinition{
											Name:    "rtl_process_parent_qwuUJ",
											Field:   "process.parent.file.path",
											TTL:     &rules.HumanReadableDuration{Duration: 3600000000000},
											Append:  true,
											Scope:   "process",
											Private: true,
										},
									},
								},
							},
						},
					},
				},
				{
					info: rules.PolicyInfo{
						Name:         "Custom-B",
						Source:       "test",
						InternalType: rules.CustomPolicyType,
						Version:      "0.0.2",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
								Combine:    "override",
								OverrideOptions: rules.OverrideOptions{
									Fields: []rules.OverrideField{
										"actions",
									},
								},
								Actions: []*rules.ActionDefinition{
									{
										Filter: &[]string{"process.pid != 0 "}[0],
										Set: &rules.SetDefinition{
											Name:    "rtl_process_path_qwuUJ",
											Field:   "process.file.path", // use field available for both Linux and Windows
											TTL:     &rules.HumanReadableDuration{Duration: 3600000000000},
											Append:  true,
											Scope:   "process",
											Private: false,
										},
									},
									{
										Filter: &[]string{"process.pid != 0 "}[0],
										Set: &rules.SetDefinition{
											Name:    "rtl_process_parent_qwuUJ",
											Field:   "process.parent.file.path",
											TTL:     &rules.HumanReadableDuration{Duration: 3600000000000},
											Append:  true,
											Scope:   "process",
											Private: false,
										},
									},
								},
							},
						},
					},
				},
				{
					info: rules.PolicyInfo{
						Name:         "Custom-C",
						Source:       "test",
						InternalType: rules.CustomPolicyType,
						Version:      "0.0.1",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
								Combine:    "override",
								OverrideOptions: rules.OverrideOptions{
									Fields: []rules.OverrideField{
										"actions",
									},
								},
								Actions: []*rules.ActionDefinition{
									{
										Filter: &[]string{"process.pid != 0 "}[0],
										Set: &rules.SetDefinition{
											Name:    "rtl_process_path_qwuUJ",
											Field:   "process.file.path", // use field available for both Linux and Windows
											TTL:     &rules.HumanReadableDuration{Duration: 3600000000000},
											Append:  true,
											Scope:   "process",
											Private: false,
										},
									},
									{
										Filter: &[]string{"process.pid != 0 "}[0],
										Set: &rules.SetDefinition{
											Name:    "rtl_process_parent_qwuUJ",
											Field:   "process.parent.file.path",
											TTL:     &rules.HumanReadableDuration{Duration: 3600000000000},
											Append:  true,
											Scope:   "process",
											Private: false,
										},
									},
								},
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:    "Custom-B",
						Source:  "test",
						Version: "0.0.2",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
							Version:    "0.0.2",
							ModifiedBy: []*PolicyMetadata{
								{
									Name:    "Custom-C",
									Source:  "test",
									Version: "0.0.1",
								},
							},
							Actions: []RuleAction{
								{
									Status: ActionStatusLoaded,
									Filter: &[]string{"process.pid != 0 "}[0],
									Set: &RuleSetAction{
										Name:    "rtl_process_path_qwuUJ",
										Field:   "process.file.path", // use field available for both Linux and Windows
										TTL:     "1h0m0s",
										Append:  true,
										Scope:   "process",
										Private: true,
									},
								},
								{
									Status: ActionStatusLoaded,
									Filter: &[]string{"process.pid != 0 "}[0],
									Set: &RuleSetAction{
										Name:    "rtl_process_parent_qwuUJ",
										Field:   "process.parent.file.path",
										TTL:     "1h0m0s",
										Append:  true,
										Scope:   "process",
										Private: true,
									},
								},
							},
						},
					},
				},
				{
					PolicyMetadata: PolicyMetadata{
						Name:    "Custom-C",
						Source:  "test",
						Version: "0.0.1",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
							Version:    "0.0.2",
							ModifiedBy: []*PolicyMetadata{
								{
									Name:    "Custom-B",
									Source:  "test",
									Version: "0.0.2",
								},
							},
							Actions: []RuleAction{
								{
									Status: ActionStatusLoaded,
									Filter: &[]string{"process.pid != 0 "}[0],
									Set: &RuleSetAction{
										Name:    "rtl_process_path_qwuUJ",
										Field:   "process.file.path", // use field available for both Linux and Windows
										TTL:     "1h0m0s",
										Append:  true,
										Scope:   "process",
										Private: true,
									},
								},
								{
									Status: ActionStatusLoaded,
									Filter: &[]string{"process.pid != 0 "}[0],
									Set: &RuleSetAction{
										Name:    "rtl_process_parent_qwuUJ",
										Field:   "process.parent.file.path",
										TTL:     "1h0m0s",
										Append:  true,
										Scope:   "process",
										Private: true,
									},
								},
							},
						},
					},
				},
				{
					PolicyMetadata: PolicyMetadata{
						Name:    "Default-A",
						Source:  "test",
						Version: "0.0.3",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
							Version:    "0.0.2",
							ModifiedBy: []*PolicyMetadata{
								{
									Name:    "Custom-B",
									Source:  "test",
									Version: "0.0.2",
								},
								{
									Name:    "Custom-C",
									Source:  "test",
									Version: "0.0.1",
								},
							},
							Actions: []RuleAction{
								{
									Status: ActionStatusLoaded,
									Filter: &[]string{"process.pid != 0 "}[0],
									Set: &RuleSetAction{
										Name:    "rtl_process_path_qwuUJ",
										Field:   "process.file.path", // use field available for both Linux and Windows
										TTL:     "1h0m0s",
										Append:  true,
										Scope:   "process",
										Private: true,
									},
								},
								{
									Status: ActionStatusLoaded,
									Filter: &[]string{"process.pid != 0 "}[0],
									Set: &RuleSetAction{
										Name:    "rtl_process_parent_qwuUJ",
										Field:   "process.parent.file.path",
										TTL:     "1h0m0s",
										Append:  true,
										Scope:   "process",
										Private: true,
									},
								},
							},
						},
					},
				},
			},
		},
		{
			// an invalid set action (here an unknown scope) is not loaded but doesn't prevent the rule
			// from loading, so the rule must be reported as loaded and the action as an error
			name: "rule loaded despite an invalid set action scope",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:   "Policy A",
						Source: "test",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
								Actions: []*rules.ActionDefinition{
									{
										Set: &rules.SetDefinition{
											Name:  "my_var",
											Value: "foo",
											Scope: "invalid_scope",
										},
									},
								},
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:   "Policy A",
						Source: "test",
					},
					Status: PolicyStatusLoaded,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "loaded",
							Actions: []RuleAction{
								{
									Status:  ActionStatusRejected,
									Message: "invalid scope 'invalid_scope'",
									Set: &RuleSetAction{
										Name:  "my_var",
										Value: "foo",
										Scope: "invalid_scope",
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "rule with variable type error",
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:         "Policy A",
						Source:       "test",
						InternalType: rules.CustomPolicyType,
						Version:      "0.0.1",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar" && exec.file.path != ${ratelimiter_var}`,
								Actions: []*rules.ActionDefinition{
									{
										Set: &rules.SetDefinition{
											Name:         "ratelimiter_var",
											Field:        "exec.file.path",
											DefaultValue: "",
											TTL:          &rules.HumanReadableDuration{Duration: 10 * time.Minute},
											Append:       true,
										},
									},
								},
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:    "Policy A",
						Version: "0.0.1",
						Source:  "test",
					},
					Status: PolicyStatusFullyRejected,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar" && exec.file.path != ${ratelimiter_var}`,
							Status:     "syntax_error",
							Message:    "rule syntax error: string expected: 1:55: exec.file.path == \"/etc/foo/bar\" && exec.file.path != ${ratelimiter_var}\n                                                      ^",
							Version:    "0.0.1",
							Actions: []RuleAction{
								{
									Status: ActionStatusLoaded,
									Set: &RuleSetAction{
										Name:         "ratelimiter_var",
										Field:        "exec.file.path",
										DefaultValue: "",
										TTL:          "10m0s",
										Append:       true,
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "rule with disabled event type",
			model: &model.Model{
				ExtraValidateFieldFnc: func(field eval.Field, _ eval.FieldValue) error {
					if field == "exec.file.path" {
						return rules.ErrEventTypeNotEnabled
					}
					return nil
				},
			},
			policies: []*testPolicy{
				{
					info: rules.PolicyInfo{
						Name:         "Policy A",
						Source:       "test",
						InternalType: rules.CustomPolicyType,
						Version:      "0.0.1",
					},
					def: rules.PolicyDef{
						Rules: []*rules.RuleDefinition{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
							},
						},
					},
				},
			},
			expectedPolicyStates: []*PolicyState{
				{
					PolicyMetadata: PolicyMetadata{
						Name:    "Policy A",
						Version: "0.0.1",
						Source:  "test",
					},
					Status: PolicyStatusFullyRejected,
					Rules: []*RuleState{
						{
							ID:         "rule_a",
							Expression: `exec.file.path == "/etc/foo/bar"`,
							Status:     "event_type_disabled",
							Message:    "rule compilation error: event type not enabled",
							Version:    "0.0.1",
						},
					},
				},
			},
		},
	}

	if runtime.GOOS == "linux" {
		testCases = append(testCases, []*testCase{
			{
				name: "rule targeting an event type disabled by its feature flag",
				eventTypeEnabled: map[eval.EventType]bool{
					model.ExecEventType.String():         true,
					model.CapabilitiesEventType.String(): false,
				},
				policies: []*testPolicy{
					{
						info: rules.PolicyInfo{
							Name:   "Policy A",
							Source: "test",
						},
						def: rules.PolicyDef{
							Rules: []*rules.RuleDefinition{
								{
									ID:         "rule_a",
									Expression: `exec.file.path == "/etc/foo/bar"`,
								},
								{
									ID:         "rule_b",
									Expression: `capabilities.used > 0`,
								},
							},
						},
					},
				},
				expectedPolicyStates: []*PolicyState{
					{
						PolicyMetadata: PolicyMetadata{
							Name:   "Policy A",
							Source: "test",
						},
						Status: PolicyStatusPartiallyLoaded,
						Rules: []*RuleState{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
								Status:     "loaded",
							},
							{
								ID:         "rule_b",
								Expression: `capabilities.used > 0`,
								Status:     string(rules.EventTypeNotEnabledErrType),
								Message:    rules.ErrEventTypeNotEnabled.Error(),
							},
						},
					},
				},
			},
			{
				name: "policy with os filters",
				policies: []*testPolicy{
					{
						info: rules.PolicyInfo{
							Name:   "Policy A",
							Source: "test",
						},
						def: rules.PolicyDef{
							Rules: []*rules.RuleDefinition{
								{
									ID:         "rule_a",
									Expression: `exec.file.path == "/etc/foo/bar"`,
									Filters:    []string{"os == \"linux\""},
								},
								{
									ID:         "rule_b",
									Expression: `exec.file.path == "/etc/foo/baz"`,
									Filters:    []string{"os == \"windows\""},
								},
							},
						},
					},
				},
				expectedPolicyStates: []*PolicyState{
					{
						PolicyMetadata: PolicyMetadata{
							Name:   "Policy A",
							Source: "test",
						},
						Status: PolicyStatusPartiallyFiltered,
						Rules: []*RuleState{
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
								Status:     "loaded",
								Filters:    []string{"os == \"linux\""},
							},
							{
								ID:         "rule_b",
								Expression: `exec.file.path == "/etc/foo/baz"`,
								Status:     "filtered",
								Message:    "none of the rule filters matched the host or configuration of this agent",
								FilterType: string(rules.FilterTypeRuleFilter),
								Filters:    []string{"os == \"windows\""},
							},
						},
					},
				},
			},
		}...)
	} else if runtime.GOOS == "windows" {
		testCases = append(testCases, []*testCase{
			{
				name: "policy with os filters",
				policies: []*testPolicy{
					{
						info: rules.PolicyInfo{
							Name:   "Policy A",
							Source: "test",
						},
						def: rules.PolicyDef{
							Rules: []*rules.RuleDefinition{
								{
									ID:         "rule_a",
									Expression: `exec.file.path == "/etc/foo/bar"`,
									Filters:    []string{"os == \"linux\""},
								},
								{
									ID:         "rule_b",
									Expression: `exec.file.path == "/etc/foo/baz"`,
									Filters:    []string{"os == \"windows\""},
								},
							},
						},
					},
				},
				expectedPolicyStates: []*PolicyState{
					{
						PolicyMetadata: PolicyMetadata{
							Name:   "Policy A",
							Source: "test",
						},
						Status: PolicyStatusPartiallyFiltered,
						Rules: []*RuleState{
							{
								ID:         "rule_b",
								Expression: `exec.file.path == "/etc/foo/baz"`,
								Status:     "loaded",
								Filters:    []string{"os == \"windows\""},
							},
							{
								ID:         "rule_a",
								Expression: `exec.file.path == "/etc/foo/bar"`,
								Status:     "filtered",
								Message:    "none of the rule filters matched the host or configuration of this agent",
								FilterType: string(rules.FilterTypeRuleFilter),
								Filters:    []string{"os == \"linux\""},
							},
						},
					},
				},
			},
		}...)
	}

	var macroFilters []rules.MacroFilter
	var ruleFilters []rules.RuleFilter

	rfmCfg := filtermodel.RuleFilterEventConfig{
		COREEnabled: false,
		Origin:      "ebpf",
	}

	hostname, _ := os.Hostname()

	ruleFilterModel, err := filtermodel.NewRuleFilterModel(rfmCfg, hostname, runtime.GOOS)
	if err != nil {
		t.Fatal("failed to create rule filter:", err)
	}
	seclRuleFilter := rules.NewSECLRuleFilter(ruleFilterModel)

	macroFilters = append(macroFilters, seclRuleFilter)
	ruleFilters = append(ruleFilters, seclRuleFilter)

	agentVersionFilter, err := rules.NewAgentVersionFilter(semver.MustParse("7.42.0"))
	if err != nil {
		t.Fatal("failed to create agent version filter:", err)
	} else {
		macroFilters = append(macroFilters, agentVersionFilter)
		ruleFilters = append(ruleFilters, agentVersionFilter)
	}

	eventCtor := func() eval.Event {
		return &model.Event{}
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			m := tc.model
			if m == nil {
				m = &model.Model{}
			}
			eventTypeEnabled := tc.eventTypeEnabled
			if eventTypeEnabled == nil {
				eventTypeEnabled = map[eval.EventType]bool{"*": true}
			}
			ruleOpts, evalOpts := rules.NewBothOpts(eventTypeEnabled)
			rs := rules.NewRuleSet(m, eventCtor, ruleOpts, evalOpts)
			loader := rules.NewPolicyLoader(newTestPolicyProvider(tc.policies...))
			filteredRules, errs := rs.LoadPolicies(loader, rules.PolicyLoaderOpts{MacroFilters: macroFilters, RuleFilters: ruleFilters})
			policyStates := NewPoliciesState(rs, filteredRules, errs, false, nil)

			assert.True(t, gocmp.Equal(tc.expectedPolicyStates, policyStates), gocmp.Diff(tc.expectedPolicyStates, policyStates))
		})
	}
}

func TestRulesetLoadedEventUnserializableSetValues(t *testing.T) {
	policy := &testPolicy{
		info: rules.PolicyInfo{
			Name:   "Policy A",
			Source: "test",
		},
		def: rules.PolicyDef{
			Rules: []*rules.RuleDefinition{
				{
					ID:         "rule_a",
					Expression: `exec.file.path == "/etc/foo/bar"`,
					Actions: []*rules.ActionDefinition{
						{
							Set: &rules.SetDefinition{
								Name:  "nan_value",
								Value: math.NaN(),
							},
						},
						{
							Set: &rules.SetDefinition{
								Name:  "map_value",
								Value: map[interface{}]interface{}{true: "a"},
							},
						},
					},
				},
			},
		},
	}

	ruleOpts, evalOpts := rules.NewBothOpts(map[eval.EventType]bool{"*": true})
	rs := rules.NewRuleSet(&model.Model{}, func() eval.Event { return &model.Event{} }, ruleOpts, evalOpts)
	loader := rules.NewPolicyLoader(newTestPolicyProvider(policy))
	filteredRules, errs := rs.LoadPolicies(loader, rules.PolicyLoaderOpts{})

	evt := RulesetLoadedEvent{Policies: NewPoliciesState(rs, filteredRules, errs, false, nil)}
	data, err := evt.ToJSON()
	require.NoError(t, err)

	var decoded RulesetLoadedEvent
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.Len(t, decoded.Policies, 1)
	require.Len(t, decoded.Policies[0].Rules, 1)

	rule := decoded.Policies[0].Rules[0]
	assert.Equal(t, "loaded", rule.Status)
	require.Len(t, rule.Actions, 2)
	for _, action := range rule.Actions {
		assert.Equal(t, ActionStatusRejected, action.Status)
		assert.NotEmpty(t, action.Message)
		require.NotNil(t, action.Set)
		assert.IsType(t, "", action.Set.Value)
	}
	assert.Equal(t, "NaN", rule.Actions[0].Set.Value)
	assert.Equal(t, "map[true:a]", rule.Actions[1].Set.Value)
}

func TestExtractMonitoredFilesAndFolders(t *testing.T) {
	testCases := []struct {
		name       string
		expression string
		expected   []string
	}{
		{
			name:       "equal",
			expression: `open.file.path == "/etc/passwd"`,
			expected:   []string{"/etc/passwd"},
		},
		{
			name:       "disjunction with another field",
			expression: `open.file.path == "/etc/passwd" || process.uid == 0`,
			expected:   []string{"/etc/passwd"},
		},
		{
			name:       "negated",
			expression: `!(open.file.path == "/etc/passwd") && process.uid == 0`,
		},
		{
			name:       "not equal",
			expression: `open.file.path != "/etc/passwd"`,
		},
		{
			name:       "in",
			expression: `open.file.name in ["passwd", "shadow"]`,
			expected:   []string{"passwd", "shadow"},
		},
		{
			name:       "not in",
			expression: `open.file.name not in ["passwd", "shadow"]`,
		},
		{
			name:       "macro",
			expression: `open.file.path in sensitive_files`,
			expected:   []string{"/etc/shadow"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			policy := &testPolicy{
				info: rules.PolicyInfo{Name: "Policy A", Source: "test"},
				def: rules.PolicyDef{
					Macros: []*rules.MacroDefinition{{ID: "sensitive_files", Values: []string{"/etc/shadow"}}},
					Rules:  []*rules.RuleDefinition{{ID: "rule_a", Expression: tc.expression}},
				},
			}

			ruleOpts, evalOpts := rules.NewBothOpts(map[eval.EventType]bool{"*": true})
			rs := rules.NewRuleSet(&model.Model{}, func() eval.Event { return &model.Event{} }, ruleOpts, evalOpts)
			_, errs := rs.LoadPolicies(rules.NewPolicyLoader(newTestPolicyProvider(policy)), rules.PolicyLoaderOpts{})
			require.Nil(t, errs.ErrorOrNil())

			assert.ElementsMatch(t, tc.expected, extractMonitoredFilesAndFolders(rs))
		})
	}
}

type testPolicyProvider struct {
	policies []*testPolicy
}

func newTestPolicyProvider(policies ...*testPolicy) *testPolicyProvider {
	return &testPolicyProvider{
		policies: policies,
	}
}

func (p *testPolicyProvider) Type() string {
	return "test"
}

func (p *testPolicyProvider) LoadPolicies(macroFilters []rules.MacroFilter, ruleFilters []rules.RuleFilter) ([]*rules.Policy, *multierror.Error) {
	var policies []*rules.Policy
	var multiErr *multierror.Error

	for _, policy := range p.policies {
		p, err := rules.LoadPolicyFromDefinition(&policy.info, &policy.def, macroFilters, ruleFilters)
		if p != nil {
			policies = append(policies, p)
		}
		if err != nil {
			multiErr = multierror.Append(multiErr, err)
		}
	}

	return policies, multiErr
}

func (p *testPolicyProvider) Start() {
	// No-op for test provider
}

func (p *testPolicyProvider) Close() error {
	// No-op for test provider
	return nil
}

func (p *testPolicyProvider) SetOnNewPoliciesReadyCb(_ func(silent bool)) {
	// No-op for test provider
}
