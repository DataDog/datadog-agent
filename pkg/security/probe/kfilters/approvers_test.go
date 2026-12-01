// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package kfilters holds kfilters related files
package kfilters

import (
	"fmt"
	"maps"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/pkg/security/ebpf"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model/sharedconsts"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
)

func newFakeEvent() eval.Event {
	return model.NewFakeEvent()
}

func TestApproverAncestors1(t *testing.T) {
	enabled := map[eval.EventType]bool{"*": true}

	ruleOpts, evalOpts := rules.NewBothOpts(enabled)

	rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
	rules.AddTestRuleExpr(t, rs, `open.file.path == "/etc/passwd" && process.ancestors.file.name == "vipw"`, `open.file.path == "/etc/shadow" && process.ancestors.file.name == "vipw"`)

	approverModel, exists := models["open"]
	if !exists {
		t.Fatal("no approver model for open")
	}

	approvers, _, _, err := rs.GetEventTypeApprovers("open", approverModel)
	if err != nil {
		t.Fatal(err)
	}

	if values, exists := approvers["open.file.path"]; !exists || len(values) != 2 {
		t.Fatalf("expected approver not found: %v", values)
	}

	var hasPasswdApprover, hasShadowApprover bool
	for _, value := range approvers["open.file.path"] {
		if value.Value.(string) == "/etc/passwd" {
			if test := value.Approver.Report(); test.Op != rules.ApproverOpEq {
				t.Fatalf("expected eq, got %v", test)
			}
			hasPasswdApprover = true
		}
		if value.Value.(string) == "/etc/shadow" {
			if test := value.Approver.Report(); test.Op != rules.ApproverOpEq {
				t.Fatalf("expected eq, got %v", test)
			}
			hasShadowApprover = true
		}
	}

	assert.Truef(t, hasPasswdApprover, "expected passwd approver not found")
	assert.Truef(t, hasShadowApprover, "expected shadow approver not found")
}

func TestApproverAncestors2(t *testing.T) {
	enabled := map[eval.EventType]bool{"*": true}

	ruleOpts, evalOpts := rules.NewBothOpts(enabled)

	rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
	rules.AddTestRuleExpr(t, rs, `(open.file.path == "/etc/shadow" || open.file.path == "/etc/gshadow") && process.ancestors.file.path not in ["/usr/bin/dpkg"]`)
	approverModel, exists := models["open"]
	if !exists {
		t.Fatal("no approver model for open")
	}
	approvers, _, _, err := rs.GetEventTypeApprovers("open", approverModel)
	if err != nil {
		t.Fatal(err)
	}
	if values, exists := approvers["open.file.path"]; !exists || len(values) != 2 {
		t.Fatalf("expected approver not found: %v", values)
	}

	var hasShadowApprover, hasGshadowApprover bool
	for _, value := range approvers["open.file.path"] {
		if value.Value.(string) == "/etc/shadow" {
			if test := value.Approver.Report(); test.Op != rules.ApproverOpEq {
				t.Fatalf("expected eq, got %v", test)
			}
			hasShadowApprover = true
		}
		if value.Value.(string) == "/etc/gshadow" {
			if test := value.Approver.Report(); test.Op != rules.ApproverOpEq {
				t.Fatalf("expected eq, got %v", test)
			}
			hasGshadowApprover = true
		}
	}

	assert.Truef(t, hasShadowApprover, "expected shadow approver not found")
	assert.Truef(t, hasGshadowApprover, "expected gshadow approver not found")
}

func TestApproverGlob(t *testing.T) {
	enabled := map[eval.EventType]bool{"*": true}

	ruleOpts, evalOpts := rules.NewBothOpts(enabled)

	rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
	rules.AddTestRuleExpr(t, rs, `open.file.path =~ "/var/run/secrets/eks.amazonaws.com/serviceaccount/*/token" && process.file.path not in ["/bin/kubectl"]`)
	approverModel, exists := models["open"]
	if !exists {
		t.Fatal("no approver model for open")
	}
	approvers, _, _, err := rs.GetEventTypeApprovers("open", approverModel)
	if err != nil {
		t.Fatal(err)
	}
	if values, exists := approvers["open.file.path"]; !exists || len(values) != 1 {
		t.Fatalf("expected approver not found: %v", values)
	}

	valueString, ok := approvers["open.file.path"][0].Value.(string)
	if !ok {
		t.Fatalf("expected string value, got %v", approvers["open.file.path"][0].Value)
	}

	assert.Equal(t, "/var/run/secrets/eks.amazonaws.com/serviceaccount/*/token", valueString)
	assert.Equal(t, rules.ApproverTest{Of: "basename", Op: rules.ApproverOpEq, Value: "token", Details: map[string]interface{}{"kind": "leaf_basename"}}, approvers["open.file.path"][0].Approver.Report())
}

func TestApproverGlobWithWildcard(t *testing.T) {
	enabled := map[eval.EventType]bool{"*": true}

	ruleOpts, evalOpts := rules.NewBothOpts(enabled)

	rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
	rules.AddTestRuleExpr(t, rs, `open.file.path =~ "/var/run/secrets/eks.amazonaws.com/serviceaccount/*/token*" && process.file.path not in ["/bin/kubectl"]`)
	approverModel, exists := models["open"]
	if !exists {
		t.Fatal("no approver model for open")
	}
	approvers, _, _, err := rs.GetEventTypeApprovers("open", approverModel)
	if err != nil {
		t.Fatal(err)
	}
	if values, exists := approvers["open.file.path"]; !exists || len(values) != 1 {
		t.Fatalf("expected approver not found: %v", values)
	}

	valueString, ok := approvers["open.file.path"][0].Value.(string)
	if !ok {
		t.Fatalf("expected string value, got %v", approvers["open.file.path"][0].Value)
	}

	assert.Equal(t, "/var/run/secrets/eks.amazonaws.com/serviceaccount/*/token*", valueString)
	assert.Equal(t, rules.ApproverTest{Of: "basename", Op: rules.ApproverOpPrefix, Value: "tok", Details: map[string]interface{}{"kind": "leaf_basename_prefix"}}, approvers["open.file.path"][0].Approver.Report())
}

func TestApproverFlags(t *testing.T) {
	enabled := map[eval.EventType]bool{"*": true}

	ruleOpts, evalOpts := rules.NewBothOpts(enabled)

	rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
	rules.AddTestRuleExpr(t, rs, `open.flags & (O_SYNC | O_NOCTTY) > 0`)
	approverModel, exists := models["open"]
	if !exists {
		t.Fatal("no approver model for open")
	}
	approvers, _, _, err := rs.GetEventTypeApprovers("open", approverModel)
	if err != nil {
		t.Fatal(err)
	}
	if values, exists := approvers["open.flags"]; !exists || len(values) != 1 {
		t.Fatalf("expected approver not found: %v", values)
	}

	valueInt, ok := approvers["open.flags"][0].Value.(int)
	if !ok {
		t.Fatalf("expected int value, got %v", approvers["open.flags"][0].Value)
	}

	assert.Equal(t, unix.O_SYNC|unix.O_NOCTTY, valueInt, "expected flags O_SYNC|O_NOCTTY, got %d", valueInt)
	assert.Equal(t, rules.ApproverOpAnyBit, approvers["open.flags"][0].Approver.Report().Op)
}

func TestApproverWildcardBasename(t *testing.T) {
	enabled := map[eval.EventType]bool{"*": true}

	ruleOpts, evalOpts := rules.NewBothOpts(enabled)

	rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
	rules.AddTestRuleExpr(t, rs, `open.file.path =~ "/var/run/secrets/*"`)
	approverModel, exists := models["open"]
	if !exists {
		t.Fatal("no approver model for open")
	}
	approvers, _, _, err := rs.GetEventTypeApprovers("open", approverModel)
	if err != nil {
		t.Fatal(err)
	}
	if values, exists := approvers["open.file.path"]; !exists || len(values) != 1 {
		t.Fatalf("expected approver not found: %v", values)
	}
}

func TestApproverParentWildcardBasename(t *testing.T) {
	enabled := map[eval.EventType]bool{"*": true}

	ruleOpts, evalOpts := rules.NewBothOpts(enabled)

	rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
	rules.AddTestRuleExpr(t, rs, `open.file.path =~ "/var/run/test-*/*"`)
	approverModel, exists := models["open"]
	if !exists {
		t.Fatal("no approver model for open")
	}
	approvers, _, _, err := rs.GetEventTypeApprovers("open", approverModel)
	if err != nil {
		t.Fatal(err)
	}
	if values, exists := approvers["open.file.path"]; exists || len(values) != 0 {
		t.Fatalf("unexpected approver found: %v", values)
	}
}

// TestApproverParentBasenameWeightVsFlags ensures that a coarse parent-basename path
// approver (which can only push the parent directory name to the kernel) does not shadow
// a more selective flags approver. The path field weight is lowered to 20 via
// FilterWeightFnc, so open.flags (weight 100) is preferred over the path field.
func TestApproverParentBasenameWeightVsFlags(t *testing.T) {
	enabled := map[eval.EventType]bool{"*": true}

	ruleOpts, evalOpts := rules.NewBothOpts(enabled)

	rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
	rules.AddTestRuleExpr(t, rs, `open.file.path =~ "/var/run/secrets/*" && open.flags & O_CREAT > 0`)
	approverModel, exists := models["open"]
	if !exists {
		t.Fatal("no approver model for open")
	}
	approvers, _, _, err := rs.GetEventTypeApprovers("open", approverModel)
	if err != nil {
		t.Fatal(err)
	}

	if values, exists := approvers["open.file.path"]; exists {
		t.Fatalf("expected no path approver, the flags approver should be preferred: %v", values)
	}

	values, exists := approvers["open.flags"]
	if !exists || len(values) != 1 {
		t.Fatalf("expected flags approver not found: %v", values)
	}

	valueInt, ok := values[0].Value.(int)
	if !ok {
		t.Fatalf("expected int value, got %v", values[0].Value)
	}
	assert.Equal(t, unix.O_CREAT, valueInt, "expected O_CREAT flags approver, got %d", valueInt)
}

// TestApproverLeafBasenameWeightVsFlags ensures that a precise leaf-basename path approver
// still wins over a flags approver. The basename wildcard has a long enough prefix to be a
// useful kernel approver, so the path field keeps the prefix weight (200) and is preferred
// over open.flags (weight 100).
func TestApproverLeafBasenameWeightVsFlags(t *testing.T) {
	enabled := map[eval.EventType]bool{"*": true}

	ruleOpts, evalOpts := rules.NewBothOpts(enabled)

	rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
	rules.AddTestRuleExpr(t, rs, `open.file.path =~ "/var/run/secret*" && open.flags & O_CREAT > 0`)
	approverModel, exists := models["open"]
	if !exists {
		t.Fatal("no approver model for open")
	}
	approvers, _, _, err := rs.GetEventTypeApprovers("open", approverModel)
	if err != nil {
		t.Fatal(err)
	}

	if values, exists := approvers["open.flags"]; exists {
		t.Fatalf("expected no flags approver, the path approver should be preferred: %v", values)
	}

	values, exists := approvers["open.file.path"]
	if !exists || len(values) != 1 {
		t.Fatalf("expected path approver not found: %v", values)
	}

	valueString, ok := values[0].Value.(string)
	if !ok {
		t.Fatalf("expected string value, got %v", values[0].Value)
	}
	assert.Equal(t, "/var/run/secret*", valueString)
}

func TestApproverInUpperLayer(t *testing.T) {
	enabled := map[eval.EventType]bool{"*": true}

	ruleOpts, evalOpts := rules.NewBothOpts(enabled)

	t.Run("in_upper_layer-ok-1", func(t *testing.T) {
		rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
		rules.AddTestRuleExpr(t, rs, `open.file.in_upper_layer`)
		approverModel, exists := models["open"]
		if !exists {
			t.Fatal("no approver model for open")
		}
		approvers, _, _, err := rs.GetEventTypeApprovers("open", approverModel)
		if err != nil {
			t.Fatal(err)
		}
		if values, exists := approvers["open.file.in_upper_layer"]; !exists || len(values) != 1 {
			t.Fatalf("expected approver not found: %v", values)
		}
		valueBool, ok := approvers["open.file.in_upper_layer"][0].Value.(bool)
		if !ok {
			t.Fatalf("expected bool value, got %v", approvers["open.file.in_upper_layer"][0].Value)
		}
		assert.Truef(t, valueBool, "expected in_upper_layer approver to be true")
	})

	t.Run("in_upper_layer-ok-2", func(t *testing.T) {
		rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
		rules.AddTestRuleExpr(t, rs, `open.file.in_upper_layer == true`)
		approverModel, exists := models["open"]
		if !exists {
			t.Fatal("no approver model for open")
		}
		approvers, _, _, err := rs.GetEventTypeApprovers("open", approverModel)
		if err != nil {
			t.Fatal(err)
		}
		if values, exists := approvers["open.file.in_upper_layer"]; !exists || len(values) != 1 {
			t.Fatalf("expected approver not found: %v", values)
		}
		valueBool, ok := approvers["open.file.in_upper_layer"][0].Value.(bool)
		if !ok {
			t.Fatalf("expected bool value, got %v", approvers["open.file.in_upper_layer"][0].Value)
		}
		assert.Truef(t, valueBool, "expected in_upper_layer approver to be true")
	})

	t.Run("in_upper_layer-ko", func(t *testing.T) {
		rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
		rules.AddTestRuleExpr(t, rs, `!open.file.in_upper_layer`)
		approverModel, exists := models["open"]
		if !exists {
			t.Fatal("no approver model for open")
		}
		approvers, _, _, err := rs.GetEventTypeApprovers("open", approverModel)
		if err != nil {
			t.Fatal(err)
		}
		if values, exists := approvers["open.file.in_upper_layer"]; exists || len(values) != 0 {
			t.Fatalf("expected approver not found: %v", values)
		}
	})
}

// The intersection of a conjunction with a disjunction keeps the audit uids of
// the disjunction in the range of the conjunction.
func TestApproverAUIDIntersection(t *testing.T) {
	ruleOpts, evalOpts := rules.NewBothOpts(map[eval.EventType]bool{"*": true})
	rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
	rules.AddTestRuleExpr(t, rs, `open.file.path != "" && (process.auid >= 1000 || process.auid == 0 || process.auid == AUDIT_AUID_UNSET) && process.auid != AUDIT_AUID_UNSET`)

	approvers, _, _, err := rs.GetEventTypeApprovers("open", models["open"])
	if err != nil {
		t.Fatal(err)
	}
	kfilters, err := NewKFilters("open", approvers)
	if err != nil {
		t.Fatal(err)
	}

	assert.Len(t, kfilters, 2)
	assert.Contains(t, kfilters, makeKFilterKey(auidApproversTable, ebpf.Uint32MapItem(0)))
	if entry, ok := kfilters[makeKFilterKey(auidRangeApproversTable, model.FileOpenEventType)].(*hashKFilter); assert.True(t, ok) {
		assert.Equal(t, &ebpf.UInt32RangeMapItem{Min: 1000, Max: sharedconsts.AuditUIDUnset - 1}, entry.value)
	}
}

func TestApproverAUIDRange(t *testing.T) {
	enabled := map[eval.EventType]bool{"*": true}

	ruleOpts, evalOpts := rules.NewBothOpts(enabled)

	assert := func(t *testing.T, ruleDefs []string, min, max uint32) {
		t.Helper()

		rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
		rules.AddTestRuleExpr(t, rs, ruleDefs...)

		approverModel, exists := models["open"]
		if !exists {
			t.Fatal("no approver model for open")
		}
		approvers, _, _, err := rs.GetEventTypeApprovers("open", approverModel)
		if err != nil {
			t.Fatal(err)
		}
		if values, exists := approvers["process.auid"]; !exists {
			t.Fatalf("expected approver not found: %+v", values)
		}

		kfilters, err := NewKFilters("open", approvers)
		if err != nil {
			t.Fatal(err)
		}
		if len(kfilters) != 1 {

			if min != 0 && max != 0 {
				t.Fatalf("expected kfilter not found: %+v", kfilters)
			} else {
				// no kfilter expected
				return
			}
		}

		key := makeKFilterKey(auidRangeApproversTable, model.FileOpenEventType)
		entry := kfilters[key]
		if entry == nil {
			t.Fatalf("expected kfilter not found: %+v => %+v", key, kfilters)
		}

		value := entry.(*hashKFilter).value.(*ebpf.UInt32RangeMapItem)
		if value.Min != min || value.Max != max {
			t.Fatalf("expected kfilter not found: %+v => %+v", kfilters, value)
		}
	}

	// the intersection of the ranges of a conjunction
	assert(t, []string{`open.file.path =~ "/*mp/*" && process.auid > 1000 && process.auid < 2000`}, 1001, 1999)
	assert(t, []string{`open.file.path =~ "/*mp/*" && process.auid > 1000`}, 1001, sharedconsts.AuditUIDUnset)
	assert(t, []string{`open.file.path =~ "/*mp/*" && process.auid < 1000`}, 0, 999)
	assert(t, []string{`open.file.path =~ "/*mp/*" && process.auid >= 1000 && process.auid <= 2000`}, 1000, 2000)
	assert(t, []string{`open.file.path != "" && process.auid >= 1000 && process.auid != AUDIT_AUID_UNSET`}, 1000, sharedconsts.AuditUIDUnset-1)
	assert(t, []string{`open.file.path != "" && process.auid != AUDIT_AUID_UNSET && process.auid >= 1000`}, 1000, sharedconsts.AuditUIDUnset-1)
	assert(t, []string{`open.file.path =~ "/*mp/*" && process.auid >= 1000`}, 1000, sharedconsts.AuditUIDUnset)
	assert(t, []string{`open.file.path =~ "/*mp/*" && process.auid <= 1000`}, 0, 1000)

	assert(t, []string{
		`open.file.path =~ "/*mp/*" && process.auid > 1000`,
		`open.file.path =~ "/*mp/*" && process.auid < 500`,
	}, 0, sharedconsts.AuditUIDUnset)
	assert(t, []string{
		`open.file.path =~ "/*mp/*" && process.auid >= 1000`,
		`open.file.path =~ "/*mp/*" && process.auid > 1500`,
	}, 1000, sharedconsts.AuditUIDUnset)
	assert(t, []string{
		`open.file.path =~ "/*mp/*" && process.auid < 1000`,
		`open.file.path =~ "/*mp/*" && process.auid < 500`,
	}, 0, 999)
	assert(t, []string{
		`open.file.path =~ "/*mp/*" && process.auid != AUDIT_AUID_UNSET`,
	}, 0, sharedconsts.AuditUIDUnset-1)
}

func TestApproversConnect(t *testing.T) {
	enabled := map[eval.EventType]bool{"*": true}

	ruleOpts, evalOpts := rules.NewBothOpts(enabled)

	testCases := []struct {
		name            string
		ruleExpressions []string
		assertionsCb    func(_ *testing.T, _ *rules.RuleSet, _ rules.Approvers)
	}{
		{
			name:            "addr-family-af-inet",
			ruleExpressions: []string{`connect.addr.family == AF_INET`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				values, exists := approvers["connect.addr.family"]
				if !exists || len(values) != 1 {
					t.Fatal("expected approver values not found")
				}

				if values[0].Value != unix.AF_INET {
					t.Fatalf("expected AF_INET, got %v", values[0].Value)
				}
			},
		},
		{
			name:            "addr-port-approver",
			ruleExpressions: []string{`connect.addr.port == 8080`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				values, exists := approvers["connect.addr.port"]
				if !exists || len(values) != 1 || values[0].Value != 8080 {
					t.Fatalf("expected connect.addr.port == 8080 approver, got %v", approvers)
				}

				kfilters, err := NewKFilters("connect", approvers)
				if err != nil {
					t.Fatal(err)
				}
				if len(kfilters) != 1 {
					t.Fatalf("expected a single port kfilter, got %d", len(kfilters))
				}
				if kfilters[makeKFilterKey("connect_port_approvers", ebpf.Uint16MapItem(8080))] == nil {
					t.Fatalf("expected connect_port_approvers kfilter for port 8080, got %+v", kfilters)
				}
			},
		},
		{
			name:            "addr-port-preferred-over-family",
			ruleExpressions: []string{`connect.addr.family in [AF_INET, AF_INET6] && connect.addr.port == 443`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				if _, exists := approvers["connect.addr.family"]; exists {
					t.Fatalf("expected connect.addr.port to win over connect.addr.family, got %v", approvers)
				}
				values, exists := approvers["connect.addr.port"]
				if !exists || len(values) != 1 || values[0].Value != 443 {
					t.Fatalf("expected connect.addr.port == 443 approver, got %v", approvers)
				}

				kfilters, err := NewKFilters("connect", approvers)
				if err != nil {
					t.Fatal(err)
				}
				if len(kfilters) != 1 {
					t.Fatalf("expected a single port kfilter, got %d", len(kfilters))
				}
				if kfilters[makeKFilterKey("connect_port_approvers", ebpf.Uint16MapItem(443))] == nil {
					t.Fatalf("expected connect_port_approvers kfilter for port 443, got %+v", kfilters)
				}
			},
		},
		{
			name:            "addr-port-list",
			ruleExpressions: []string{`connect.addr.port in [80, 443]`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				values, exists := approvers["connect.addr.port"]
				if !exists || len(values) != 2 {
					t.Fatalf("expected 2 connect.addr.port approvers, got %v", approvers)
				}

				kfilters, err := NewKFilters("connect", approvers)
				if err != nil {
					t.Fatal(err)
				}
				if len(kfilters) != 2 {
					t.Fatalf("expected 2 port kfilters, got %d", len(kfilters))
				}
				for _, p := range []uint16{80, 443} {
					if kfilters[makeKFilterKey("connect_port_approvers", ebpf.Uint16MapItem(p))] == nil {
						t.Fatalf("expected connect_port_approvers kfilter for port %d, got %+v", p, kfilters)
					}
				}
			},
		},
		{
			name: "addr-port-overflow-fallback",
			ruleExpressions: func() []string {
				exprs := make([]string, maxPortApprovers+1)
				for i := range exprs {
					exprs[i] = fmt.Sprintf(`connect.addr.port == %d`, 1000+i)
				}
				return exprs
			}(),
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				kfilters, err := NewKFilters("connect", approvers)
				if err != nil {
					t.Fatal(err)
				}
				if len(kfilters) != 1 {
					t.Fatalf("expected fallback to single address family kfilter, got %d", len(kfilters))
				}
				if kfilters[makeKFilterKey("connect_addr_family_approvers", uint32(0))] == nil {
					t.Fatalf("expected connect_addr_family_approvers kfilter, got %+v", kfilters)
				}
				if kfilters[makeKFilterKey("bind_addr_family_approvers", uint32(0))] != nil {
					t.Fatalf("unexpected bind_addr_family_approvers kfilter in %+v", kfilters)
				}
			},
		},
		{
			name:            "zero-port-matches-non-inet",
			ruleExpressions: []string{`connect.addr.port in [0, 8080]`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				if len(approvers) != 0 {
					t.Fatalf("expected no approver, got %v", approvers)
				}
			},
		},
		{
			name:            "public-addr-matches-non-inet",
			ruleExpressions: []string{`connect.addr.is_public == true`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				if len(approvers) != 0 {
					t.Fatalf("expected no approver, got %v", approvers)
				}
			},
		},
		{
			name:            "private-addr-implies-af-inet",
			ruleExpressions: []string{`connect.addr.is_public == false`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				if _, exists := approvers["connect.addr.is_public"]; !exists {
					t.Fatal("expected connect.addr.is_public approver")
				}
				kfilters, err := NewKFilters("connect", approvers)
				if err != nil {
					t.Fatal(err)
				}
				if len(kfilters) != 1 || kfilters[makeKFilterKey("connect_addr_family_approvers", uint32(0))] == nil {
					t.Fatalf("expected connect_addr_family_approvers kfilter, got %+v", kfilters)
				}
			},
		},
		{
			name:            "hostname-implies-af-inet",
			ruleExpressions: []string{`connect.addr.hostname == "datadoghq.com"`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				if _, exists := approvers["connect.addr.hostname"]; !exists {
					t.Fatal("expected connect.addr.hostname approver")
				}
				kfilters, err := NewKFilters("connect", approvers)
				if err != nil {
					t.Fatal(err)
				}
				if len(kfilters) != 1 || kfilters[makeKFilterKey("connect_addr_family_approvers", uint32(0))] == nil {
					t.Fatalf("expected connect_addr_family_approvers kfilter, got %+v", kfilters)
				}
			},
		},
		{
			name:            "zero-port-with-family",
			ruleExpressions: []string{`connect.addr.family == AF_UNIX && connect.addr.port == 0`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				if _, exists := approvers["connect.addr.port"]; exists {
					t.Fatal("unexpected connect.addr.port approver")
				}
				values, exists := approvers["connect.addr.family"]
				if !exists || len(values) != 1 || values[0].Value != unix.AF_UNIX {
					t.Fatalf("expected AF_UNIX family approver, got %v", approvers)
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
			for _, expr := range tc.ruleExpressions {
				rules.AddTestRuleExpr(t, rs, expr)
			}

			approverModel, exists := models["connect"]
			if !exists {
				t.Fatal("no approver model for connect")
			}

			approvers, _, _, err := rs.GetEventTypeApprovers("connect", approverModel)
			if err != nil {
				t.Fatal(err)
			}

			tc.assertionsCb(t, rs, approvers)
		})
	}
}

func TestApproversBind(t *testing.T) {
	enabled := map[eval.EventType]bool{"*": true}

	ruleOpts, evalOpts := rules.NewBothOpts(enabled)

	testCases := []struct {
		name            string
		ruleExpressions []string
		assertionsCb    func(_ *testing.T, _ *rules.RuleSet, _ rules.Approvers)
	}{
		{
			name:            "addr-family-af-inet",
			ruleExpressions: []string{`bind.addr.family == AF_INET`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				values, exists := approvers["bind.addr.family"]
				if !exists || len(values) != 1 {
					t.Fatal("expected approver values not found")
				}

				if values[0].Value != unix.AF_INET {
					t.Fatalf("expected AF_INET, got %v", values[0].Value)
				}
			},
		},
		{
			name:            "addr-port-approver",
			ruleExpressions: []string{`bind.addr.port == 8080`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				values, exists := approvers["bind.addr.port"]
				if !exists || len(values) != 1 || values[0].Value != 8080 {
					t.Fatalf("expected bind.addr.port == 8080 approver, got %v", approvers)
				}

				kfilters, err := NewKFilters("bind", approvers)
				if err != nil {
					t.Fatal(err)
				}
				if len(kfilters) != 1 {
					t.Fatalf("expected a single port kfilter, got %d", len(kfilters))
				}
				entry := kfilters[makeKFilterKey("bind_port_approvers", ebpf.Uint16MapItem(8080))]
				if entry == nil {
					t.Fatalf("expected bind_port_approvers kfilter for port 8080, got %+v", kfilters)
				}
			},
		},
		{
			name:            "addr-port-preferred-over-family",
			ruleExpressions: []string{`bind.addr.family in [AF_INET, AF_INET6] && bind.addr.port == 3389`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				if _, exists := approvers["bind.addr.family"]; exists {
					t.Fatalf("expected bind.addr.port to win over bind.addr.family, got %v", approvers)
				}
				values, exists := approvers["bind.addr.port"]
				if !exists || len(values) != 1 || values[0].Value != 3389 {
					t.Fatalf("expected bind.addr.port == 3389 approver, got %v", approvers)
				}

				kfilters, err := NewKFilters("bind", approvers)
				if err != nil {
					t.Fatal(err)
				}
				if len(kfilters) != 1 {
					t.Fatalf("expected a single port kfilter, got %d", len(kfilters))
				}
				if kfilters[makeKFilterKey("bind_port_approvers", ebpf.Uint16MapItem(3389))] == nil {
					t.Fatalf("expected bind_port_approvers kfilter for port 3389, got %+v", kfilters)
				}
			},
		},
		{
			name:            "addr-port-list",
			ruleExpressions: []string{`bind.addr.port in [80, 443]`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				values, exists := approvers["bind.addr.port"]
				if !exists || len(values) != 2 {
					t.Fatalf("expected 2 bind.addr.port approvers, got %v", approvers)
				}

				kfilters, err := NewKFilters("bind", approvers)
				if err != nil {
					t.Fatal(err)
				}
				if len(kfilters) != 2 {
					t.Fatalf("expected 2 port kfilters, got %d", len(kfilters))
				}
				for _, p := range []uint16{80, 443} {
					if kfilters[makeKFilterKey("bind_port_approvers", ebpf.Uint16MapItem(p))] == nil {
						t.Fatalf("expected bind_port_approvers kfilter for port %d, got %+v", p, kfilters)
					}
				}
			},
		},
		{
			name: "addr-port-overflow-fallback",
			ruleExpressions: func() []string {
				exprs := make([]string, maxPortApprovers+1)
				for i := range exprs {
					exprs[i] = fmt.Sprintf(`bind.addr.port == %d`, 1000+i)
				}
				return exprs
			}(),
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				kfilters, err := NewKFilters("bind", approvers)
				if err != nil {
					t.Fatal(err)
				}
				if len(kfilters) != 1 {
					t.Fatalf("expected fallback to single address family kfilter, got %d", len(kfilters))
				}
				if kfilters[makeKFilterKey("bind_addr_family_approvers", uint32(0))] == nil {
					t.Fatalf("expected bind_addr_family_approvers kfilter, got %+v", kfilters)
				}
			},
		},
		{
			name:            "zero-port-matches-non-inet",
			ruleExpressions: []string{`bind.addr.port in [0, 8080]`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				if len(approvers) != 0 {
					t.Fatalf("expected no approver, got %v", approvers)
				}
			},
		},
		{
			name:            "public-addr-matches-non-inet",
			ruleExpressions: []string{`bind.addr.is_public == true`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				if len(approvers) != 0 {
					t.Fatalf("expected no approver, got %v", approvers)
				}
			},
		},
		{
			name:            "private-addr-implies-af-inet",
			ruleExpressions: []string{`bind.addr.is_public == false`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				if _, exists := approvers["bind.addr.is_public"]; !exists {
					t.Fatal("expected bind.addr.is_public approver")
				}
			},
		},
		{
			name:            "zero-port-with-family",
			ruleExpressions: []string{`bind.addr.family == AF_UNIX && bind.addr.port == 0`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				if _, exists := approvers["bind.addr.port"]; exists {
					t.Fatal("unexpected bind.addr.port approver")
				}
				values, exists := approvers["bind.addr.family"]
				if !exists || len(values) != 1 || values[0].Value != unix.AF_UNIX {
					t.Fatalf("expected AF_UNIX family approver, got %v", approvers)
				}
			},
		},
		{
			name:            "no-approver",
			ruleExpressions: []string{`bind.protocol == 6`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				if len(approvers) != 0 {
					t.Fatalf("expected no approver, got %v", approvers)
				}
			},
		},
		{
			name: "one-rule-without-approver",
			ruleExpressions: []string{
				`bind.addr.family == AF_INET`,
				`bind.protocol == 6`,
			},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				if len(approvers) != 0 {
					t.Fatalf("expected no approver, got %v", approvers)
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
			for _, expr := range tc.ruleExpressions {
				rules.AddTestRuleExpr(t, rs, expr)
			}

			approverModel, exists := models["bind"]
			if !exists {
				t.Fatal("no approver model for bind")
			}

			approvers, _, _, err := rs.GetEventTypeApprovers("bind", approverModel)
			if err != nil {
				t.Fatal(err)
			}

			tc.assertionsCb(t, rs, approvers)
		})
	}
}

func TestApproversSetSockOpt(t *testing.T) {
	enabled := map[eval.EventType]bool{"*": true}

	ruleOpts, evalOpts := rules.NewBothOpts(enabled)

	testCases := []struct {
		name            string
		ruleExpressions []string
		assertionsCb    func(_ *testing.T, _ *rules.RuleSet, _ rules.Approvers)
	}{
		{
			name:            "setsockopt-level",
			ruleExpressions: []string{`setsockopt.level == SOL_SOCKET`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				values, exists := approvers["setsockopt.level"]
				if !exists || len(values) != 1 {
					t.Fatal("expected approver values not found")
				}

				if values[0].Value != unix.SOL_SOCKET {
					t.Fatalf("expected SOL_SOCKET, got %v", values[0].Value)
				}
			},
		},
		{
			name:            "setsockopt-optname",
			ruleExpressions: []string{`setsockopt.optname == SO_ATTACH_FILTER`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				values, exists := approvers["setsockopt.optname"]
				if !exists || len(values) != 1 {
					t.Fatal("expected approver values not found")
				}

				if values[0].Value != unix.SO_ATTACH_FILTER {
					t.Fatalf("expected SO_ATTACH_FILTER, got %v", values[0].Value)
				}
			},
		},
		{
			name:            "setsockopt-level-and-optname",
			ruleExpressions: []string{`setsockopt.level == SOL_SOCKET`, `setsockopt.optname == SO_ATTACH_FILTER`},
			assertionsCb: func(t *testing.T, _ *rules.RuleSet, approvers rules.Approvers) {
				levelValues, levelExists := approvers["setsockopt.level"]
				if !levelExists || len(levelValues) != 1 {
					t.Fatal("expected level approver values not found")
				}

				if levelValues[0].Value != unix.SOL_SOCKET {
					t.Fatalf("expected SOL_SOCKET, got %v", levelValues[0].Value)
				}
				optnameValues, optnameExists := approvers["setsockopt.optname"]
				if !optnameExists || len(optnameValues) != 1 {
					t.Fatal("expected optname approver values not found")
				}

				if optnameValues[0].Value != unix.SO_ATTACH_FILTER {
					t.Fatalf("expected SO_ATTACH_FILTER, got %v", optnameValues[0].Value)
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
			for _, expr := range tc.ruleExpressions {
				rules.AddTestRuleExpr(t, rs, expr)
			}

			approverModel, exists := models["setsockopt"]
			if !exists {
				t.Fatal("no approver model for setsockopt")
			}

			approvers, _, _, err := rs.GetEventTypeApprovers("setsockopt", approverModel)
			if err != nil {
				t.Fatal(err)
			}

			tc.assertionsCb(t, rs, approvers)
		})
	}
}

func TestApproverFlagsRdOnlyScalar(t *testing.T) {
	enabled := map[eval.EventType]bool{"*": true}

	ruleOpts, evalOpts := rules.NewBothOpts(enabled)

	rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
	rules.AddTestRuleExpr(t, rs, `open.flags == O_RDONLY`)
	approverModel, exists := models["open"]
	if !exists {
		t.Fatal("no approver model for open")
	}
	approvers, _, _, err := rs.GetEventTypeApprovers("open", approverModel)
	if err != nil {
		t.Fatal(err)
	}
	if values, exists := approvers["open.flags"]; !exists || len(values) != 1 {
		t.Fatalf("expected approver not found: %v", values)
	}

	valueInt, ok := approvers["open.flags"][0].Value.(int)
	if !ok {
		t.Fatalf("expected int value, got %v", approvers["open.flags"][0].Value)
	}

	assert.Equal(t, unix.O_RDONLY, valueInt, "expected O_RDONLY, got %d", valueInt)
	assert.Equal(t, rules.ApproverTest{Op: rules.ApproverOpNoBits, Value: unix.O_ACCMODE}, approvers["open.flags"][0].Approver.Report())
}

func TestApproverFlagsRdOnlyWithMask(t *testing.T) {
	enabled := map[eval.EventType]bool{"*": true}

	ruleOpts, evalOpts := rules.NewBothOpts(enabled)

	rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
	rules.AddTestRuleExpr(t, rs, `open.flags & O_ACCMODE == O_RDONLY`)
	approverModel, exists := models["open"]
	if !exists {
		t.Fatal("no approver model for open")
	}
	approvers, _, _, err := rs.GetEventTypeApprovers("open", approverModel)
	if err != nil {
		t.Fatal(err)
	}
	if values, exists := approvers["open.flags"]; !exists || len(values) != 1 {
		t.Fatalf("expected approver not found: %v", values)
	}

	valueInt, ok := approvers["open.flags"][0].Value.(int)
	if !ok {
		t.Fatalf("expected int value, got %v", approvers["open.flags"][0].Value)
	}

	assert.Equal(t, unix.O_RDONLY, valueInt, "expected O_RDONLY, got %d", valueInt)
	assert.Equal(t, rules.ApproverTest{Op: rules.ApproverOpNoBits, Value: unix.O_ACCMODE}, approvers["open.flags"][0].Approver.Report())
}

func TestApproverFlagsMixedScalarAndMask(t *testing.T) {
	enabled := map[eval.EventType]bool{"*": true}

	ruleOpts, evalOpts := rules.NewBothOpts(enabled)

	rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
	rules.AddTestRuleExpr(t, rs, `(open.flags & O_CREAT > 0)`, `(open.flags & O_ACCMODE == O_RDONLY)`)

	approverModel, exists := models["open"]
	if !exists {
		t.Fatal("no approver model for open")
	}
	approvers, _, _, err := rs.GetEventTypeApprovers("open", approverModel)
	if err != nil {
		t.Fatal(err)
	}

	if values, exists := approvers["open.flags"]; !exists || len(values) != 2 {
		t.Fatalf("expected 2 approvers, found: %v", values)
	}

	// Should have both a bitmask approver for O_CREAT and a scalar approver for O_RDONLY
	var hasBitmaskApprover, hasScalarApprover bool
	for _, value := range approvers["open.flags"] {
		if value.Approver.Report().Op == rules.ApproverOpAnyBit {
			hasBitmaskApprover = true
			if value.Value.(int) != unix.O_CREAT {
				t.Fatalf("expected O_CREAT bitmask approver, got %v", value.Value)
			}
		}
		if value.Approver.Report().Op == rules.ApproverOpNoBits {
			hasScalarApprover = true
			if value.Value != unix.O_RDONLY {
				t.Fatalf("expected O_RDONLY scalar approver, got %v", value.Value)
			}
		}
	}

	assert.Truef(t, hasBitmaskApprover, "expected bitmask approver for O_CREAT")
	assert.Truef(t, hasScalarApprover, "expected scalar approver for O_RDONLY")
}

func TestApproverFlagsZeroValueFlag(t *testing.T) {
	enabled := map[eval.EventType]bool{"*": true}

	ruleOpts, evalOpts := rules.NewBothOpts(enabled)

	rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
	rules.AddTestRuleExpr(t, rs, `open.flags & (O_CREAT|O_RDONLY) > 0`)
	approverModel, exists := models["open"]
	if !exists {
		t.Fatal("no approver model for open")
	}
	approvers, _, _, err := rs.GetEventTypeApprovers("open", approverModel)
	if err != nil {
		t.Fatal(err)
	}
	if values, exists := approvers["open.flags"]; !exists || len(values) != 1 {
		t.Fatalf("expected approver not found: %v", values)
	}

	valueInt, ok := approvers["open.flags"][0].Value.(int)
	if !ok {
		t.Fatalf("expected int value, got %v", approvers["open.flags"][0].Value)
	}

	assert.Equal(t, unix.O_CREAT, valueInt, "expected O_CREAT, got %d", valueInt)
	assert.Equal(t, rules.ApproverOpAnyBit, approvers["open.flags"][0].Approver.Report().Op)
}

func TestApproversUnshare(t *testing.T) {
	enabled := map[eval.EventType]bool{"*": true}

	testCases := []struct {
		name           string
		ruleExpression string
		expectedValue  int
		expectedOp     rules.ApproverOp
	}{
		{
			name:           "unshare-single-flag",
			ruleExpression: `unshare.flags & CLONE_NEWNET > 0`,
			expectedValue:  unix.CLONE_NEWNET,
			expectedOp:     rules.ApproverOpAnyBit,
		},
		{
			name:           "unshare-flag-mask",
			ruleExpression: `unshare.flags & (CLONE_NEWUSER | CLONE_NEWNET) > 0`,
			expectedValue:  unix.CLONE_NEWUSER | unix.CLONE_NEWNET,
			expectedOp:     rules.ApproverOpAnyBit,
		},
		{
			// a flag not in the removed kernel-side allowlist still has to reach the kernel
			name:           "unshare-non-allowlisted-flag",
			ruleExpression: `unshare.flags & CLONE_NEWUTS > 0`,
			expectedValue:  unix.CLONE_NEWUTS,
			expectedOp:     rules.ApproverOpAnyBit,
		},
		{
			name:           "unshare-scalar",
			ruleExpression: `unshare.flags == CLONE_NEWPID`,
			expectedValue:  unix.CLONE_NEWPID,
			expectedOp:     rules.ApproverOpAnyBit,
		},
	}

	approverModel, exists := models["unshare"]
	if !exists {
		t.Fatal("no approver model for unshare")
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ruleOpts, evalOpts := rules.NewBothOpts(enabled)

			rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
			rules.AddTestRuleExpr(t, rs, tc.ruleExpression)

			approvers, _, _, err := rs.GetEventTypeApprovers("unshare", approverModel)
			if err != nil {
				t.Fatal(err)
			}

			values, exists := approvers["unshare.flags"]
			if !exists || len(values) != 1 {
				t.Fatalf("expected approver not found: %v", values)
			}

			valueInt, ok := values[0].Value.(int)
			if !ok {
				t.Fatalf("expected int value, got %v", values[0].Value)
			}

			assert.Equal(t, tc.expectedValue, valueInt)
			assert.Equal(t, tc.expectedOp, values[0].Approver.Report().Op)

			kfilters, err := NewKFilters("unshare", approvers)
			if err != nil {
				t.Fatal(err)
			}
			assert.Len(t, kfilters, 1)
		})
	}
}

func TestLastApproverEventType(t *testing.T) {
	approversCopy := maps.Clone(models)

	for eventType := model.FirstEventType; eventType <= model.LastApproverEventType; eventType++ {
		delete(approversCopy, eventType.String())
	}

	var approverTypesNotInRange []string

	for eventType := range approversCopy {
		approverTypesNotInRange = append(approverTypesNotInRange, eventType)
	}

	assert.Len(t, approverTypesNotInRange, 0, "event types %q are not part the [FirstEventType; LastApproverEventType] range", approverTypesNotInRange)
}
