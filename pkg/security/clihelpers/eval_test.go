// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package clihelpers

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/hashicorp/go-multierror"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
)

type fakeProvider struct {
	data []byte
}

func (p *fakeProvider) LoadPolicies(macroFilters []rules.MacroFilter, ruleFilters []rules.RuleFilter) ([]*rules.Policy, *multierror.Error) {
	pInfo := &rules.PolicyInfo{
		Name:         "default.policy",
		Source:       "fake",
		InternalType: "fake",
	}

	var (
		errs     *multierror.Error
		policies []*rules.Policy
	)

	reader := bytes.NewReader(p.data)
	policy, err := rules.LoadPolicy(pInfo, reader, macroFilters, ruleFilters)
	if err != nil {
		errs = multierror.Append(errs, err)
	} else {
		policies = append(policies, policy)
	}

	return policies, errs
}

func (p *fakeProvider) SetOnNewPoliciesReadyCb(_ func(silent bool)) {}

func (p *fakeProvider) Start() {}

func (p *fakeProvider) Close() error {
	return nil
}

func (p *fakeProvider) Type() string {
	return "fake"
}

func TestParseVariableEntry(t *testing.T) {
	t.Run("old format direct value", func(t *testing.T) {
		v, opts, err := parseVariableEntry("hello")
		if err != nil {
			t.Fatal(err)
		}
		if v != "hello" {
			t.Fatalf("expected 'hello', got %v", v)
		}
		if opts.Private {
			t.Fatal("expected private=false")
		}
	})

	t.Run("new format value only", func(t *testing.T) {
		v, opts, err := parseVariableEntry(map[string]any{"value": "hello"})
		if err != nil {
			t.Fatal(err)
		}
		if v != "hello" {
			t.Fatalf("expected 'hello', got %v", v)
		}
		if opts.Private {
			t.Fatal("expected private=false")
		}
	})

	t.Run("new format with private", func(t *testing.T) {
		v, opts, err := parseVariableEntry(map[string]any{"value": "secret", "private": true})
		if err != nil {
			t.Fatal(err)
		}
		if v != "secret" {
			t.Fatalf("expected 'secret', got %v", v)
		}
		if !opts.Private {
			t.Fatal("expected private=true")
		}
	})

	t.Run("new format missing value", func(t *testing.T) {
		_, _, err := parseVariableEntry(map[string]any{"private": true})
		if err == nil {
			t.Fatal("expected error for missing 'value' field")
		}
	})
}

func TestEvalRule(t *testing.T) {
	var policy = `
rules:
  - id: IMDS
    expression: imds.cloud_provider == "aws" && process.file.name not in ${imds_v1_usage_services}
    actions:
      - set:
          name: imds_v1_usage_services
          field: process.file.name
          ttl: 10000000000
          append: true
`

	provider := &fakeProvider{
		data: []byte(policy),
	}

	t.Run("ok", func(t *testing.T) {
		var testData = `
		{
			"type": "imds",
			"values": {
				"imds.cloud_provider": "aws",
				"process.file.name": "curl"
			},
			"variables": {
				"imds_v1_usage_services": ["curl"]
			}
		}
	`

		decoder := json.NewDecoder(bytes.NewBufferString(testData))

		report, err := evalRule(provider, decoder, EvalRuleParams{})
		if err != nil {
			t.Fatalf("error evaluating rule: %s", err)
		}

		if report.Succeeded {
			t.Fatalf("expected rule to fail")
		}
	})

	t.Run("ko", func(t *testing.T) {
		var testData = `
		{
			"type": "imds",
			"values": {
				"imds.cloud_provider": "aws",
				"process.file.name": "curl"
			},
			"variables": {
				"imds_v1_usage_services": ["wget"]
			}
		}
	`

		decoder := json.NewDecoder(bytes.NewBufferString(testData))

		report, err := evalRule(provider, decoder, EvalRuleParams{})
		if err != nil {
			t.Fatalf("error evaluating rule: %s", err)
		}

		if report.Succeeded {
			t.Fatalf("expected rule to fail")
		}
	})

	t.Run("new variable format with private", func(t *testing.T) {
		var testData = `
		{
			"type": "imds",
			"values": {
				"imds.cloud_provider": "aws",
				"process.file.name": "curl"
			},
			"variables": {
				"imds_v1_usage_services": {
					"value": ["curl"],
					"private": true
				}
			}
		}
	`

		decoder := json.NewDecoder(bytes.NewBufferString(testData))

		report, err := evalRule(provider, decoder, EvalRuleParams{})
		if err != nil {
			t.Fatalf("error evaluating rule: %s", err)
		}

		if report.Succeeded {
			t.Fatalf("expected rule to fail")
		}
	})

}

func TestCheckPoliciesLocal(t *testing.T) {
	dir := t.TempDir()
	policy := `rules:
  - id: open_passwd
    expression: open.file.path == "/etc/passwd"
  - id: open_creat
    expression: open.flags & O_CREAT > 0
  - id: exec_ls
    expression: exec.file.path == "/bin/ls"
  - id: fim_shadow
    expression: fim.write.file.path == "/etc/shadow"
  - id: fim_auid
    expression: fim.write.file.uid == 0 && process.auid == 1000
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "test.policy"), []byte(policy), 0o644))

	var output bytes.Buffer
	require.NoError(t, CheckPoliciesLocal(CheckPoliciesLocalParams{Dir: dir}, &output))

	type test struct {
		Of    string      `json:"of"`
		Op    string      `json:"op"`
		Value interface{} `json:"value"`
	}
	type filterValue struct {
		Field  string      `json:"field"`
		Value  interface{} `json:"value"`
		Test   test        `json:"test"`
		Weight int         `json:"weight"`
	}
	var report struct {
		Approvers map[string]struct {
			Mode       string                   `json:"mode"`
			ModeReason string                   `json:"mode_reason"`
			Approvers  map[string][]filterValue `json:"approvers"`
		} `json:"approvers"`
		Policies []struct {
			Name  string `json:"name"`
			Rules []struct {
				ID         string                              `json:"id"`
				Status     string                              `json:"status"`
				EventTypes []string                            `json:"event_types"`
				Approvers  map[string]map[string][]filterValue `json:"approvers"`
			} `json:"rules"`
		} `json:"policies"`
	}
	require.NoError(t, json.Unmarshal(output.Bytes(), &report), output.String())

	open := report.Approvers["open"]
	assert.Equal(t, "deny", open.Mode)
	assert.Equal(t, "approvers", open.ModeReason)
	assert.Contains(t, open.Approvers, "open.file.path")
	assert.Contains(t, open.Approvers, "open.flags")

	exec := report.Approvers["exec"]
	assert.Equal(t, "accept", exec.Mode)
	assert.Equal(t, "no_approver_model", exec.ModeReason)

	require.Len(t, report.Policies, 1)
	states := make(map[string]int)
	for i, rule := range report.Policies[0].Rules {
		states[rule.ID] = i
		assert.Equal(t, "loaded", rule.Status, rule.ID)
	}
	passwd := report.Policies[0].Rules[states["open_passwd"]]
	assert.Equal(t, []string{"open"}, passwd.EventTypes)
	assert.Equal(t, []filterValue{{Field: "open.file.path", Value: "/etc/passwd", Test: test{Of: "basename", Op: "eq", Value: "passwd"}, Weight: 300}}, passwd.Approvers["open"]["open.file.path"])
	ls := report.Policies[0].Rules[states["exec_ls"]]
	assert.Equal(t, []string{"exec"}, ls.EventTypes)
	assert.Empty(t, ls.Approvers)

	// a fim rule is a rule per event type, two of them for rename
	require.Len(t, report.Policies[0].Rules, 5)
	shadow := report.Policies[0].Rules[states["fim_shadow"]]
	assert.Equal(t, []string{"chmod", "chown", "link", "open", "rename", "unlink", "utimes"}, shadow.EventTypes)
	assert.ElementsMatch(t, []string{"chmod", "chown", "link", "open", "rename", "unlink", "utimes"}, slices.Collect(maps.Keys(shadow.Approvers)))
	shadowTest := test{Of: "basename", Op: "eq", Value: "shadow"}
	assert.Equal(t, []filterValue{{Field: "open.file.path", Value: "/etc/shadow", Test: shadowTest, Weight: 300}}, shadow.Approvers["open"]["open.file.path"])
	assert.Equal(t, []filterValue{{Field: "rename.file.path", Value: "/etc/shadow", Test: shadowTest, Weight: 300}}, shadow.Approvers["rename"]["rename.file.path"])
	assert.Equal(t, []filterValue{{Field: "rename.file.destination.path", Value: "/etc/shadow", Test: shadowTest, Weight: 300}}, shadow.Approvers["rename"]["rename.file.destination.path"])

	// both rename rules have the same approver
	auid := report.Policies[0].Rules[states["fim_auid"]]
	assert.Equal(t, []filterValue{{Field: "process.auid", Value: 1000., Test: test{Op: "eq", Value: 1000.}, Weight: 100}}, auid.Approvers["rename"]["process.auid"])
}

func TestCheckPoliciesLocalWindowsModel(t *testing.T) {
	dir := t.TempDir()
	policy := `rules:
  - id: create_exe
    expression: create.file.name == "x.exe"
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "test.policy"), []byte(policy), 0o644))

	var output bytes.Buffer
	require.NoError(t, CheckPoliciesLocal(CheckPoliciesLocalParams{Dir: dir, UseWindowsModel: true}, &output))

	var report map[string]interface{}
	require.NoError(t, json.Unmarshal(output.Bytes(), &report), output.String())
	assert.NotContains(t, report, "approvers")
	assert.Contains(t, output.String(), `"create_exe"`)
	assert.Contains(t, output.String(), `"loaded"`)
}
