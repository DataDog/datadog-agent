// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package serializers

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/ast"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
)

// The envp entries matched by a rule are serialized with a value only for the
// keys of `envs_with_value`, an array operator reporting the whole array
// included.
func TestRuleContextEnvpValues(t *testing.T) {
	scrubber, err := utils.NewScrubber(nil, nil)
	require.NoError(t, err)
	scrubber.WithEnvsWithValue([]string{"PATH"})

	for _, expr := range []string{
		`process.envp in [~"AWS_SECRET*"]`,
		`process.envp == "AWS_SECRET_ACCESS_KEY=secret"`,
		`process.envp[1] == "AWS_SECRET_ACCESS_KEY=secret"`,
		`process.ancestors.envp in [~"AWS_SECRET*"]`,
	} {
		t.Run(expr, func(t *testing.T) {
			envp := []string{"PATH=/bin", "AWS_SECRET_ACCESS_KEY=secret"}
			event := model.NewFakeEvent()
			event.ProcessContext.Process.Envp = envp
			ancestor := &model.ProcessCacheEntry{}
			ancestor.Process.Envp = envp
			event.ProcessContext.Ancestor = ancestor

			m := &model.Model{}
			opts := (&eval.Opts{}).WithMacroStore(&eval.MacroStore{}).WithVariables(map[string]eval.SECLVariable{})
			evalRule, err := eval.NewRule("id", expr, ast.NewParsingContext(false), opts)
			require.NoError(t, err)
			require.NoError(t, evalRule.GenEvaluator(m))

			ctx := eval.NewContext(event)
			require.True(t, evalRule.Eval(ctx))
			event.RuleContext.MatchingSubExprs = ctx.GetMatchingSubExprs()

			ruleContext := newRuleContext(event, &rules.Rule{Rule: evalRule}, scrubber)
			require.NotEmpty(t, ruleContext.MatchingSubExprs)
			for _, subExpr := range ruleContext.MatchingSubExprs {
				if subExpr.Field == "" {
					// the value the field is compared to, written in the rule
					continue
				}
				assert.NotContains(t, subExpr.Value, "secret")
				if strings.Contains(subExpr.Value, "PATH") {
					assert.Contains(t, subExpr.Value, "PATH=/bin")
				}
			}
		})
	}
}

// The variables holding envp entries copied as is are serialized entry by entry,
// with a value only for the keys of `envs_with_value`.
func TestVariablesEnvpValues(t *testing.T) {
	store := &eval.VariableStore{}
	store.Add("entries", eval.NewStringArrayVariable([]string{"PATH=/bin", "AWS_SECRET_ACCESS_KEY=secret", "PATHX=secret", "NO_VALUE"}, eval.VariableOpts{EnvFiltered: true}))
	store.Add("listed", eval.NewStringVariable("PATH=/bin", eval.VariableOpts{EnvFiltered: true}))
	store.Add("unlisted", eval.NewStringVariable("TOKEN=secret", eval.VariableOpts{EnvFiltered: true}))
	store.Add("hidden", eval.NewStringVariable("TOKEN=secret", eval.VariableOpts{EnvFiltered: true, EnvKeyEvaluated: true}))
	store.Add("plain", eval.NewStringVariable("TOKEN=value", eval.VariableOpts{}))
	rule := &rules.Rule{Rule: &eval.Rule{Opts: &eval.Opts{VariableStore: store}}}

	scrubber, err := utils.NewScrubber(nil, nil)
	require.NoError(t, err)
	scrubber.WithEnvsWithValue([]string{"PATH"})

	for _, test := range []struct {
		name     string
		scrubber *utils.Scrubber
		entries  []string
		others   Variables
	}{
		{"listed", scrubber, []string{"PATH=/bin", "AWS_SECRET_ACCESS_KEY", "PATHX", "NO_VALUE"}, Variables{"listed": "PATH=/bin", "unlisted": "TOKEN", "plain": "TOKEN=value"}},
		// without the list, only the keys are serialized
		{"no-list", nil, []string{"PATH", "AWS_SECRET_ACCESS_KEY", "PATHX", "NO_VALUE"}, Variables{"listed": "PATH", "unlisted": "TOKEN", "plain": "TOKEN=value"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			variables := newVariablesContext(model.NewFakeEvent(), rule, "", test.scrubber)
			// the values of an array variable are unordered
			assert.ElementsMatch(t, test.entries, variables["entries"])
			delete(variables, "entries")
			assert.Equal(t, test.others, variables)
		})
	}
}
