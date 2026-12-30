// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package kfilters holds kfilters related files
package kfilters

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/probe/config"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model/sharedconsts"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
)

// panickingApprover is an approver the report of which panics
type panickingApprover struct{ upperLayer }

func (panickingApprover) Report() rules.ApproverTest { panic("no report") }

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

// reportedTests returns the tests of filter values
func reportedTests(values rules.FilterValues) []rules.ApproverTest {
	var tests []rules.ApproverTest
	for _, value := range values {
		tests = append(tests, value.Approver.Report())
	}
	return tests
}

func TestApproverReport(t *testing.T) {
	t.Run("flag-approvers", func(t *testing.T) {
		rs := newReportRuleSet(t, "creat:open.flags & O_CREAT > 0", "trunc:open.flags & O_TRUNC > 0")
		report, err := ComputeFilters(reportConfig, rs)
		require.NoError(t, err)

		open := report.ApproverReports["open"]
		assert.Equal(t, PolicyModeDeny, open.Mode)
		assert.Equal(t, ModeReasonApprovers, open.ModeReason)
		var tests []rules.ApproverTest
		for _, value := range open.Approvers["open.flags"] {
			tests = append(tests, value.Approver.Report())
			assert.Equal(t, 100, value.Weight())
		}
		assert.ElementsMatch(t, []rules.ApproverTest{
			{Op: rules.ApproverOpAnyBit, Value: unix.O_CREAT, Details: map[string]interface{}{"names": "O_CREAT"}},
			{Op: rules.ApproverOpAnyBit, Value: unix.O_TRUNC, Details: map[string]interface{}{"names": "O_TRUNC"}},
		}, tests)
	})

	t.Run("open-flag-names", func(t *testing.T) {
		// both access mode bits, without O_ACCMODE
		test := bits{bits: unix.O_WRONLY | unix.O_RDWR | unix.O_TRUNC, names: namedBy[model.OpenFlagBits]()}.Report()
		assert.Equal(t, map[string]interface{}{"names": "O_WRONLY | O_RDWR | O_TRUNC"}, test.Details)
	})

	t.Run("sysctl-action-names", func(t *testing.T) {
		rs := newReportRuleSet(t, "any:sysctl.action & (SYSCTL_READ | SYSCTL_WRITE) > 0")
		report, err := ComputeFilters(reportConfig, rs)
		require.NoError(t, err)
		assert.Equal(t, []rules.ApproverTest{
			{Op: rules.ApproverOpAnyBit, Value: 3, Details: map[string]interface{}{"names": "SYSCTL_READ | SYSCTL_WRITE"}},
		}, reportedTests(report.ApproverReports["sysctl"].Approvers["sysctl.action"]))
	})

	t.Run("longest-basename", func(t *testing.T) {
		// the kernel reads the same bytes of the longer names starting with it
		name := strings.Repeat("a", BasenameFilterSize-1)
		for kind, of := range map[uint8]string{leafBasename: "basename", parentBasename: "parent_basename"} {
			test := basename{key: basenameApprover{kind: kind, value: name}}.Report()
			assert.Equal(t, of, test.Of)
			assert.Equal(t, rules.ApproverOpPrefix, test.Op)
			assert.Equal(t, name, test.Value)
			assert.NotContains(t, test.Details, "truncated")

			test = basename{key: basenameApprover{kind: kind, value: name[1:]}}.Report()
			assert.Equal(t, rules.ApproverOpEq, test.Op)
		}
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
		assert.Equal(t, stats.AcceptModeRules["open"].Def.ID, open.AcceptModeRules[0].RuleID)
		assert.Contains(t, report.RuleApprovers, "passwd")
		assert.NotContains(t, report.RuleApprovers, "mode")
	})

	t.Run("accept-mode-fim-rule", func(t *testing.T) {
		// a fim rule is expanded into a rule per event type, two of them for rename
		rs := newReportRuleSet(t, "fim_uid:fim.write.file.uid == 0")
		report, err := ComputeFilters(reportConfig, rs)
		require.NoError(t, err)

		for _, eventType := range []eval.EventType{"chmod", "chown", "link", "rename", "unlink", "utimes"} {
			assert.Equal(t, []AcceptModeRule{{RuleID: "fim_uid"}}, report.ApproverReports[eventType].AcceptModeRules, eventType)
		}
	})

	t.Run("auid-value", func(t *testing.T) {
		// one range through two comparisons is one approver, whatever their order
		rs := newReportRuleSet(t,
			"min_unset:open.file.path != \"\" && process.auid >= 1000 && process.auid != AUDIT_AUID_UNSET",
			"unset_min:open.file.path != \"\" && process.auid != AUDIT_AUID_UNSET && process.auid >= 1000")
		report, err := ComputeFilters(reportConfig, rs)
		require.NoError(t, err)

		values := report.ApproverReports["open"].Approvers["process.auid"]
		require.Len(t, values, 1)
		assert.Equal(t, rules.RangeFilterValue{Min: 1000, Max: sharedconsts.AuditUIDUnset - 1}, values[0].Value)
		assert.Equal(t, values[0].Value, values[0].Approver.Report().Value)
	})

	t.Run("auid-selection", func(t *testing.T) {
		// both sides of the disjunction are the audit uid 1000, a single approver
		rs := newReportRuleSet(t, "auid:open.file.path != \"\" && (process.auid == 1000 || process.auid >= 1000) && process.auid == 1000 && open.flags & O_CREAT > 0")
		report, err := ComputeFilters(reportConfig, rs)
		require.NoError(t, err)

		approvers := report.ApproverReports["open"].Approvers
		assert.Len(t, approvers, 1)
		assert.Len(t, approvers["process.auid"], 1)
	})

	t.Run("auid-merged-ranges", func(t *testing.T) {
		rs := newReportRuleSet(t,
			"low:open.file.path != \"\" && process.auid < 1000",
			"high:open.file.path != \"\" && process.auid >= 2000 && process.auid <= 3000",
			"one:open.file.path != \"\" && process.auid == 5000")
		report, err := ComputeFilters(reportConfig, rs)
		require.NoError(t, err)

		merged := rules.ApproverTest{Op: rules.ApproverOpRange, Value: rules.RangeFilterValue{Min: 0, Max: 3000}}
		one := rules.ApproverTest{Op: rules.ApproverOpEq, Value: 5000}
		assert.ElementsMatch(t, []rules.ApproverTest{merged, one}, reportedTests(report.ApproverReports["open"].Approvers["process.auid"]))
		for id, test := range map[string]rules.ApproverTest{"low": merged, "high": merged, "one": one} {
			assert.Equal(t, []rules.ApproverTest{test}, reportedTests(report.RuleApprovers[id]["process.auid"]), id)
		}
	})

	t.Run("auid-32-bits", func(t *testing.T) {
		// the kernel reads -1 as the highest audit uid
		rs := newReportRuleSet(t, "negative:open.file.path != \"\" && process.auid < 0")
		report, err := ComputeFilters(reportConfig, rs)
		require.NoError(t, err)
		assert.Equal(t, []rules.ApproverTest{
			{Op: rules.ApproverOpRange, Value: rules.RangeFilterValue{Min: 0, Max: sharedconsts.AuditUIDUnset}},
		}, reportedTests(report.ApproverReports["open"].Approvers["process.auid"]))
	})

	for _, eventType := range []eval.EventType{"connect", "bind"} {
		field := eventType + ".addr.port"
		// a rule on the port 1, and another one on the next ports
		portRules := func(count int) []string {
			var ports []string
			for p := 2; p <= count; p++ {
				ports = append(ports, strconv.Itoa(p))
			}
			return []string{"first:" + field + " == 1", "others:" + field + " in [" + strings.Join(ports, ", ") + "]"}
		}

		t.Run(eventType+"-ports", func(t *testing.T) {
			report, err := ComputeFilters(reportConfig, newReportRuleSet(t, portRules(maxPortApprovers)...))
			require.NoError(t, err)

			values := report.ApproverReports[eventType].Approvers[field]
			assert.Len(t, values, maxPortApprovers)
			for _, value := range values {
				assert.Equal(t, rules.ApproverTest{Op: rules.ApproverOpEq, Value: value.Value}, value.Approver.Report())
				assert.Equal(t, 100, value.Weight())
			}
		})

		t.Run(eventType+"-too-many-ports", func(t *testing.T) {
			report, err := ComputeFilters(reportConfig, newReportRuleSet(t, portRules(maxPortApprovers+1)...))
			require.NoError(t, err)

			// the limit is on the ports of the event type, the rule on one port is concerned too
			values := report.ApproverReports[eventType].Approvers[field]
			assert.Len(t, values, maxPortApprovers+1)
			first := report.RuleApprovers["first"][field]
			require.Len(t, first, 1)
			assert.Equal(t, 1, first[0].Value)
			for _, value := range append(values, first...) {
				assert.Equal(t, inetFamily{}.Report(), value.Approver.Report())
				assert.Equal(t, 40, value.Weight())
			}

			// the kernel filters of the report are those of the approvers
			kfilters, err := NewKFilters(eventType, report.ApproverReports[eventType].Approvers)
			require.NoError(t, err)
			assert.Len(t, kfilters, 1)
			assert.Contains(t, kfilters, makeKFilterKey(eventType+"_addr_family_approvers", uint32(0)))
		})
	}

	t.Run("report-panic", func(t *testing.T) {
		chmod := models["chmod"]
		defer func() { models["chmod"] = chmod }()
		models["chmod"] = rules.On(rules.ApproverModel(func(rules.Comparison) ([]rules.Approver, bool) {
			return approvers(panickingApprover{})
		}), "chmod.file.path")

		rs := newReportRuleSet(t, "chmod:chmod.file.path == \"/etc/passwd\"")
		report, err := ComputeFilters(reportConfig, rs)
		require.NoError(t, err)
		assert.Contains(t, report.ApproverReports["chmod"].ReportError, "no report")

		content, err := json.Marshal(report)
		require.NoError(t, err)
		assert.Contains(t, string(content), `"value":"/etc/passwd"`)
		assert.NotContains(t, string(content), `"test"`)
	})

	t.Run("no-test", func(t *testing.T) {
		// a basename kind without a report
		approvers := rules.Approvers{"open.file.path": {{Field: "open.file.path", Approver: basename{key: basenameApprover{kind: 99, value: "passwd"}}}}}
		assert.ErrorContains(t, checkTests(&rules.Rule{Rule: &eval.Rule{ID: "rule"}}, approvers), "no test")
	})
}
