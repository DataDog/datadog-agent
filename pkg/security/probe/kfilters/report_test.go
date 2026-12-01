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
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/probe/config"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/ast"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model/sharedconsts"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
)

func TestDiscarderReport(t *testing.T) {
	enabled := map[eval.EventType]bool{"*": true}

	ruleOpts, evalOpts := rules.NewBothOpts(enabled)
	ruleOpts.WithSupportedDiscarders(map[eval.Field][]eval.Field{
		"open.file.path":  {"open.file.path", "open.file.name"},
		"chmod.file.path": {"chmod.file.path", "chmod.file.name"},
	})

	cfg := &config.Config{
		EnableKernelFilters: true,
		EnableApprovers:     true,
	}

	t.Run("one-field-ok", func(t *testing.T) {
		rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
		rules.AddTestRuleExpr(t, rs, `open.file.path == "/etc/passwd"`)

		report, err := ComputeFilters(cfg, rs)
		if err != nil {
			t.Fatal(err)
		}

		if len(report.DiscardersReport.Supported) != 1 {
			t.Errorf("expected 1 supported discarder, got %d", len(report.DiscardersReport.Supported))
		}
	})

	t.Run("no-discarder-ok-1", func(t *testing.T) {
		rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)

		// Both rules can generate a discarder, the name being known with the path
		rules.AddTestRuleExpr(t, rs, `open.file.path =~ "/etc/**" && open.file.name == "cron"`)
		rules.AddTestRuleExpr(t, rs, `open.file.name == "group"`)

		report, err := ComputeFilters(cfg, rs)
		if err != nil {
			t.Fatal(err)
		}

		if len(report.DiscardersReport.Supported) != 1 {
			t.Errorf("expected 1 supported discarder, got %d", len(report.DiscardersReport.Supported))
		}

		if len(report.DiscardersReport.Invalid) != 0 {
			t.Errorf("expected 0 invalid discarder, got %d", len(report.DiscardersReport.Invalid))
		}

		if len(report.ApproverReports["open"].ApproversOnly) != 0 {
			t.Errorf("expected 0 approvers only, got %+v", report.ApproverReports["open"].ApproversOnly)
		}
	})

	t.Run("no-discarder-ok-2", func(t *testing.T) {
		rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)

		// The three rules can generate a discarder. The third one is approved by
		// process.auid, an approver only capability
		rules.AddTestRuleExpr(t, rs, `open.file.path =~ "/etc/**" && open.file.name == "cron"`)
		rules.AddTestRuleExpr(t, rs, `open.file.name == "group"`)
		// "g*" has a prefix too short for a basename approver, so auid is its only approver
		rules.AddTestRuleExpr(t, rs, `open.file.name =~ "g*" && process.auid == 244`)

		report, err := ComputeFilters(cfg, rs)
		if err != nil {
			t.Fatal(err)
		}

		if len(report.DiscardersReport.Supported) != 1 {
			t.Errorf("expected 1 supported discarder, got %d", len(report.DiscardersReport.Supported))
		}

		if len(report.DiscardersReport.Invalid) != 0 {
			t.Errorf("expected 0 invalid discarder, got %d", len(report.DiscardersReport.Invalid))
		}

		if len(report.ApproverReports["open"].ApproversOnly) != 1 {
			t.Errorf("expected 1 approvers only, got %+v", report.ApproverReports["open"].ApproversOnly)
		}
	})

	t.Run("no-discarder-auid", func(t *testing.T) {
		rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)

		// The second rule can't generate a discarder, but its auid approver
		// bypasses the discarders. The chmod rule has no approver, its
		// discarder is invalid
		rules.AddTestRuleExpr(t, rs, `open.file.path == "/etc/passwd"`)
		rules.AddTestRuleExpr(t, rs, `open.retval == EACCES && process.auid >= 1000`)
		rules.AddTestRuleExpr(t, rs, `chmod.file.destination.mode & S_IXUSR > 0`)

		report, err := ComputeFilters(cfg, rs)
		if err != nil {
			t.Fatal(err)
		}

		if !slices.Equal(report.DiscardersReport.Supported, []eval.Field{"open.file.path"}) {
			t.Errorf("expected open.file.path supported discarder, got %+v", report.DiscardersReport.Supported)
		}

		if len(report.DiscardersReport.Invalid) != 1 {
			t.Errorf("expected 1 invalid discarder, got %d", len(report.DiscardersReport.Invalid))
		}

		if !slices.Equal(report.ApproverReports["open"].ApproversOnly, []eval.Field{"process.auid"}) {
			t.Errorf("expected process.auid approvers only, got %+v", report.ApproverReports["open"].ApproversOnly)
		}
	})

	t.Run("no-discarder-ko", func(t *testing.T) {
		rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)

		// The first rule can generate a discarder, the second one can't
		// As the second can't be in approver only, we can't generate discarders
		rules.AddTestRuleExpr(t, rs, `open.file.path == "/etc/passwd"`)
		rules.AddTestRuleExpr(t, rs, `open.mode == 0444`)

		report, err := ComputeFilters(cfg, rs)
		if err != nil {
			t.Fatal(err)
		}

		if len(report.DiscardersReport.Supported) != 0 {
			t.Errorf("expected 0 supported discarder, got %d", len(report.DiscardersReport.Supported))
		}

		if len(report.DiscardersReport.Invalid) == 0 {
			t.Errorf("expected 1 invalid discarder, got %d", len(report.DiscardersReport.Invalid))
		}

		if len(report.ApproverReports["open"].ApproversOnly) != 0 {
			t.Errorf("expected 0 approvers only, got %+v", report.ApproverReports["open"].ApproversOnly)
		}
	})
}

var reportConfig = &config.Config{EnableKernelFilters: true, EnableApprovers: true}

// newReportRuleSet returns a rule set of rules, "id:expression"
func newReportRuleSet(t *testing.T, defs ...string) *rules.RuleSet {
	t.Helper()
	ruleOpts, evalOpts := rules.NewBothOpts(map[eval.EventType]bool{"*": true})
	rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
	var policyRules []*rules.PolicyRule
	for _, def := range defs {
		id, expr, ok := strings.Cut(def, ":")
		require.True(t, ok, def)
		policyRules = append(policyRules, &rules.PolicyRule{Def: &rules.RuleDefinition{ID: id, Expression: expr, Tags: map[string]string{}}})
	}
	require.NoError(t, rs.AddRules(policyRules).ErrorOrNil())
	return rs
}

// checkApprover returns an error if an approver of an event type has no
// reportable kernel filter
func checkApprover(eventType eval.EventType, value rules.FilterValue) error {
	approvers := rules.Approvers{value.Field: {value}}
	rule := &rules.Rule{Rule: &eval.Rule{ID: "rule"}}
	kfilters, err := reportKFilters(eventType, approvers, []ruleApprovers{{rule: rule, approvers: approvers}})
	if err == nil && len(kfilters) == 0 {
		err = fmt.Errorf("no kernel filter for %T", value.Approver)
	}
	return err
}

func TestKFiltersReportCoverage(t *testing.T) {
	comparisons := []rules.Comparison{
		{Op: ast.ScalarEqual, Mask: -1, Value: ast.MakeString("/etc/passwd")},
		{Op: ast.ScalarEqual, Mask: -1, Value: ast.MakeString("/tmp/a_very_long_basename_longer_than_the_kernel_reads")},
		{Op: ast.ScalarEqual, Mask: -1, Value: ast.MakePattern("/etc/abc*")},
		{Op: ast.ScalarMatch, Mask: -1, Value: ast.MakeString("*.php")},
		{Op: ast.ScalarMatch, Mask: -1, Value: ast.MakeString("/var/log/*")},
		{Op: ast.ScalarEqual, Mask: -1, Value: ast.MakeBool(true)},
		{Op: ast.ScalarEqual, Mask: -1, Value: ast.MakeBool(false)},
		{Op: ast.ScalarEqual, Mask: -1, Value: ast.MakeInt(2)},
		{Op: ast.ScalarEqual, Mask: -1, Value: ast.MakeInt(0)},
		{Op: ast.ScalarEqual, Mask: -1, Value: ast.MakeIP("192.168.0.1")},
		{Op: ast.ScalarEqual, Mask: -1, Value: ast.MakeCIDR("10.0.0.0/8")},
		{Op: ast.ScalarGreaterOrEqual, Mask: -1, Value: ast.MakeInt(1000)},
		{Op: ast.ScalarNotEqual, Mask: -1, Value: ast.MakeInt(sharedconsts.AuditUIDUnset)},
		{Op: ast.ScalarGreater, Mask: 4, Value: ast.MakeInt(0)},
		{Op: ast.ScalarEqual, Mask: 3, Value: ast.MakeInt(0)},
		{Op: ast.ScalarLesser, Mask: -1, Value: ast.MakeInt(100)},
	}
	fields := model.NewFakeEvent().GetFields()

	for _, eventType := range slices.Sorted(maps.Keys(models)) {
		t.Run(eventType, func(t *testing.T) {
			approved := 0
			for _, field := range fields {
				if !strings.HasPrefix(field, eventType+".") && !strings.HasPrefix(field, "process.") {
					continue
				}
				for _, c := range comparisons {
					c.Field = field
					approvers, ok := models[eventType].Approvers(c)
					if !ok {
						continue
					}
					for _, approver := range approvers {
						value := rules.FilterValue{Field: field, Value: c.Value, Approver: approver}
						require.NoError(t, checkApprover(eventType, value), "%s %v", field, c)
						approved++
					}
				}
			}
			assert.NotZero(t, approved, "no approver of %s", eventType)
		})
	}
}

// kfilterOf returns the kernel filter of a table of an event type
func kfilterOf(t *testing.T, report *FilterReport, eventType eval.EventType, table string) KFilterReport {
	t.Helper()
	for _, kfilter := range report.ApproverReports[eventType].KFilters {
		if kfilter.Table == table {
			return kfilter
		}
	}
	t.Fatalf("no kernel filter %s for %s: %+v", table, eventType, report.ApproverReports[eventType].KFilters)
	return KFilterReport{}
}

func TestKFiltersReport(t *testing.T) {
	t.Run("shared-flags", func(t *testing.T) {
		rs := newReportRuleSet(t, "creat:open.flags & O_CREAT > 0", "trunc:open.flags & O_TRUNC > 0")
		report, err := ComputeFilters(reportConfig, rs)
		require.NoError(t, err)

		open := report.ApproverReports["open"]
		assert.Equal(t, PolicyModeDeny, open.Mode)
		assert.Equal(t, ModeReasonApprovers, open.ModeReason)
		require.Len(t, open.KFilters, 1)
		assert.Equal(t, KFilterReport{
			ID:           "open/open_flags_approvers/0",
			ApproverType: FlagApproverType,
			Table:        "open_flags_approvers",
			Sources: []KFilterSource{
				{RuleID: "creat", Field: "open.flags", Value: unix.O_CREAT, Test: rules.ApproverTest{Op: rules.ApproverOpAnyBit, Value: unix.O_CREAT, Details: map[string]interface{}{"names": "O_CREAT"}}, Weight: 100},
				{RuleID: "trunc", Field: "open.flags", Value: unix.O_TRUNC, Test: rules.ApproverTest{Op: rules.ApproverOpAnyBit, Value: unix.O_TRUNC, Details: map[string]interface{}{"names": "O_TRUNC"}}, Weight: 100},
			},
		}, open.KFilters[0])
	})

	t.Run("open-flag-names", func(t *testing.T) {
		// both access mode bits, without O_ACCMODE
		test := bits{bits: unix.O_WRONLY | unix.O_RDWR | unix.O_TRUNC, names: namedBy[model.OpenFlagBits]()}.Report()
		assert.Equal(t, map[string]interface{}{"names": "O_WRONLY | O_RDWR | O_TRUNC"}, test.Details)
	})

	t.Run("truncated-basename", func(t *testing.T) {
		name := "a_very_long_basename_longer_than_the_kernel_reads"
		assert.Equal(t, rules.ApproverTest{
			Of:      "basename",
			Op:      rules.ApproverOpPrefix,
			Value:   name[:BasenameFilterSize-1],
			Details: map[string]interface{}{"kind": "leaf_basename", "truncated": true},
		}, basename{key: basenameApprover{kind: leafBasename, value: name}}.Report())
	})

	t.Run("auid-ranges", func(t *testing.T) {
		rs := newReportRuleSet(t, "low:open.file.path != \"\" && process.auid < 100", "high:open.file.path != \"\" && process.auid > 2000")
		report, err := ComputeFilters(reportConfig, rs)
		require.NoError(t, err)

		require.Len(t, report.ApproverReports["open"].KFilters, 1)
		kfilter := kfilterOf(t, report, "open", auidRangeApproversTable)
		assert.Equal(t, &rules.ApproverTest{Op: rules.ApproverOpRange, Value: rules.RangeFilterValue{Min: 0, Max: sharedconsts.AuditUIDUnset}}, kfilter.Effective)
		require.Len(t, kfilter.Sources, 2)
		assert.Equal(t, rules.ApproverTest{Op: rules.ApproverOpRange, Value: rules.RangeFilterValue{Min: 0, Max: 99}}, kfilter.Sources[0].Test)
		assert.Equal(t, rules.ApproverTest{Op: rules.ApproverOpRange, Value: rules.RangeFilterValue{Min: 2001, Max: sharedconsts.AuditUIDUnset}}, kfilter.Sources[1].Test)
	})

	t.Run("accept-mode-rules", func(t *testing.T) {
		rs := newReportRuleSet(t, "passwd:open.file.path == \"/etc/passwd\"", "mode:open.mode == 0444", "group:open.file.name == \"group\"", "retval:open.retval == -1")
		report, err := ComputeFilters(reportConfig, rs)
		require.NoError(t, err)

		_, stats, _, err := rs.GetApprovers(models)
		require.NoError(t, err)

		open := report.ApproverReports["open"]
		assert.Equal(t, PolicyModeAccept, open.Mode)
		assert.Equal(t, ModeReasonRulesWithoutApprovers, open.ModeReason)
		assert.Equal(t, []AcceptModeRule{{RuleID: "mode"}, {RuleID: "retval"}}, open.AcceptModeRules)
		assert.Equal(t, stats.AcceptModeRules["open"].ID, open.AcceptModeRules[0].RuleID)
		assert.Empty(t, open.KFilters)
		assert.Contains(t, report.RuleApprovers, "passwd")
		assert.NotContains(t, report.RuleApprovers, "mode")
	})

	t.Run("kfilters-error", func(t *testing.T) {
		// the kernel can't approve both no protection and some protection
		rs := newReportRuleSet(t, "none:mmap.protection == 0", "exec:mmap.protection & PROT_EXEC > 0")
		report, err := ComputeFilters(reportConfig, rs)
		require.NoError(t, err)
		assert.Contains(t, report.ApproverReports["mmap"].KFiltersError, "no flags and some flags")
		assert.Empty(t, report.ApproverReports["mmap"].KFilters)
	})

	t.Run("no-test", func(t *testing.T) {
		// a basename kind without a report
		value := rules.FilterValue{Field: "open.file.path", Approver: basename{key: basenameApprover{kind: 99, value: "passwd"}}}
		assert.ErrorContains(t, checkApprover("open", value), "no test")
	})
}
