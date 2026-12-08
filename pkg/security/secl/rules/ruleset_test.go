// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package rules holds rules related files
package rules

import (
	"math"
	"path"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/parser"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model/sharedconsts"
)

type testFieldValues map[eval.Field][]interface{}

type testHandler struct {
	filters map[eval.EventType]testFieldValues
}

func (f *testHandler) Reset() {
	f.filters = make(map[eval.EventType]testFieldValues)
}

func (f *testHandler) RuleMatch(_ *eval.Context, _ *Rule, _ eval.Event) bool {
	return true
}

func (f *testHandler) EventDiscarderFound(_ *RuleSet, event eval.Event, field eval.Field, _ eval.EventType) {
	values, ok := f.filters[event.GetType()]
	if !ok {
		values = make(testFieldValues)
		f.filters[event.GetType()] = values
	}

	discarders, ok := values[field]
	if !ok {
		discarders = []interface{}{}
	}

	var m model.Model
	evaluator, _ := m.GetEvaluator(field, "", 0)

	ctx := eval.NewContext(event)

	value := evaluator.Eval(ctx)

	found := false
	for _, d := range discarders {
		if d == value {
			found = true
		}
	}

	if !found {
		discarders = append(discarders, evaluator.Eval(ctx))
	}
	values[field] = discarders
}

func newFakeEvent() eval.Event {
	return model.NewFakeEvent()
}

func newRuleSet() *RuleSet {
	ruleOpts, evalOpts := NewBothOpts(map[eval.EventType]bool{"*": true})

	ruleOpts.WithSupportedDiscarders(map[eval.Field][]eval.Field{
		"open.file.path":  {"open.file.path", "open.file.name", "open.file.extension"},
		"mkdir.file.path": {"mkdir.file.path", "mkdir.file.name"},
		"process.uid":     {"process.uid"},
	})

	return NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
}

func TestRuleBuckets(t *testing.T) {
	exprs := []string{
		`(open.filename =~ "/sbin/*" || open.filename =~ "/usr/sbin/*") && process.uid != 0 && open.flags & O_CREAT > 0`,
		`(mkdir.filename =~ "/sbin/*" || mkdir.filename =~ "/usr/sbin/*") && process.uid != 0`,
	}

	rs := newRuleSet()
	AddTestRuleExpr(t, rs, exprs...)

	if bucket, ok := rs.eventRuleBuckets["open"]; !ok || len(bucket.rules) != 1 {
		t.Fatal("unable to find `open` rules or incorrect number of rules")
	}
	if bucket, ok := rs.eventRuleBuckets["mkdir"]; !ok || len(bucket.rules) != 1 {
		t.Fatal("unable to find `mkdir` rules or incorrect number of rules")
	}
}

func TestRuleSetDiscarders(t *testing.T) {
	handler := &testHandler{
		filters: make(map[string]testFieldValues),
	}

	rs := newRuleSet()
	rs.AddListener(handler)

	exprs := []string{
		`open.file.path == "/etc/passwd" && process.uid != 0`,
		`(open.file.path =~ "/sbin/*" || open.file.path =~ "/usr/sbin/*") && process.uid != 0 && open.flags & O_CREAT > 0`,
		`(open.file.path =~ "/var/run/*") && open.flags & O_CREAT > 0 && process.uid != 0`,
		`(mkdir.file.path =~ "/var/run/*") && process.uid != 0`,
	}

	AddTestRuleExpr(t, rs, exprs...)
	prepareDiscarders(t, rs, nil)

	ev1 := model.NewFakeEvent()
	ev1.Type = uint32(model.FileOpenEventType)
	ev1.SetFieldValue("open.file.path", "/usr/local/bin/rootkit")
	ev1.SetFieldValue("open.flags", syscall.O_RDONLY)
	ev1.SetFieldValue("process.uid", 0)

	ev2 := model.NewFakeEvent()
	ev2.Type = uint32(model.FileMkdirEventType)
	ev2.SetFieldValue("mkdir.file.path", "/usr/local/bin/rootkit")
	ev2.SetFieldValue("mkdir.mode", 0777)
	ev2.SetFieldValue("process.uid", 0)

	if !rs.Evaluate(ev1) {
		rs.EvaluateDiscarders(ev1)
	}
	if !rs.Evaluate(ev2) {
		rs.EvaluateDiscarders(ev2)
	}

	expected := map[string]testFieldValues{
		"open": {
			"open.file.path": []interface{}{
				"/usr/local/bin/rootkit",
			},
			"process.uid": []interface{}{
				0,
			},
		},
		"mkdir": {
			"mkdir.file.path": []interface{}{
				"/usr/local/bin/rootkit",
			},
			"process.uid": []interface{}{
				0,
			},
		},
	}

	if !reflect.DeepEqual(expected, handler.filters) {
		t.Fatalf("unable to find expected discarders, expected: `%v`, got: `%v`", expected, handler.filters)
	}
}

func TestRuleSetDiscardersWithName(t *testing.T) {
	for _, test := range []struct {
		name        string
		expr        string
		path        string
		isDiscarder bool
	}{
		{"name and-ed with the path", `open.file.path =~ "/etc/*" && open.file.name == "passwd"`, "/etc/shadow", true},
		{"name and-ed with the path, matching", `open.file.path =~ "/etc/*" && open.file.name == "passwd"`, "/etc/passwd", false},
		{"name alone", `open.file.name == "core_pattern" && process.uid == 0`, "/tmp/core", true},
		{"name alone, matching", `open.file.name == "core_pattern" && process.uid == 0`, "/proc/sys/kernel/core_pattern", false},
		{"name or-ed with the path", `open.file.path == "/etc/passwd" || open.file.name == "shadow"`, "/tmp/passwd", true},
		{"name or-ed with the path, matching", `open.file.path == "/etc/passwd" || open.file.name == "shadow"`, "/tmp/shadow", false},
		{"name compared to another field", `open.file.name == process.file.name`, "/tmp/sh", false},
		{"extension alone", `open.file.extension == "php"`, "/var/www/index.html", true},
		{"extension alone, matching", `open.file.extension == "php"`, "/var/www/index.php", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			rs := newRuleSet()
			AddTestRuleExpr(t, rs, test.expr)
			prepareDiscarders(t, rs, nil)

			event := model.NewFakeEvent()
			event.Type = uint32(model.FileOpenEventType)
			fields := []eval.Field{"open.file.path", "open.file.name", "open.file.extension"}
			values := []string{test.path, path.Base(test.path), path.Ext(test.path)}
			for i, field := range fields {
				if err := event.SetFieldValue(field, values[i]); err != nil {
					t.Fatal(err)
				}
			}

			if isDiscarder := isPreparedDiscarder(rs, event, fields[0]); isDiscarder != test.isDiscarder {
				t.Errorf("expected discarder %v for the event, got %v", test.isDiscarder, isDiscarder)
			}
		})
	}
}

// A rule that is always false discards all the events of its type, but on the
// fields of that type only.
func TestRuleSetDiscardersOfEventTypeFields(t *testing.T) {
	rs := newRuleSet()
	AddTestRuleExpr(t, rs, `open.file.path == "/a" && false`)
	prepareDiscarders(t, rs, nil)

	var fields []eval.Field
	for _, d := range rs.discarders["open"] {
		fields = append(fields, d.field)
	}
	slices.Sort(fields)

	if expected := []eval.Field{"open.file.path", "process.uid"}; !slices.Equal(fields, expected) {
		t.Errorf("expected the discarders %v for open events, got %v", expected, fields)
	}
}

// The approvers are computed with the name of the file unknown: the value of a
// path approver is a pattern, not the path of a file.
func TestRuleSetApproversWithName(t *testing.T) {
	rs := newRuleSet()
	AddTestRuleExpr(t, rs, `open.file.path == "/etc/passwd" || (open.file.path =~ "/var/log/*" && open.file.name == "auth.log")`)

	caps := testModel(
		testCap{
			Field: "open.file.path",
			Types: eval.ScalarValueType | eval.PatternValueType | eval.GlobValueType,
		},
	)

	approvers, _, _, err := rs.GetEventTypeApprovers("open", caps)
	if err != nil {
		t.Fatal(err)
	}

	if values := approvers["open.file.path"]; len(values) != 2 {
		t.Fatalf("expected the 2 paths as approvers, got %+v", values)
	}
}

func TestRuleSetApprovers1(t *testing.T) {
	rs := newRuleSet()
	AddTestRuleExpr(t, rs, `open.file.path in ["/etc/passwd", "/etc/shadow"] && (process.uid == 0 && process.gid == 0)`)

	caps := testModel(
		testCap{
			Field:  "process.uid",
			Types:  eval.ScalarValueType,
			Weight: 1,
		},
		testCap{
			Field:  "process.gid",
			Types:  eval.ScalarValueType,
			Weight: 2,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) == 0 {
		t.Fatal("should get an approver")
	}

	if values, exists := approvers["process.gid"]; !exists || len(values) != 1 {
		t.Fatal("expected approver not found")
	}

	if _, exists := approvers["process.uid"]; exists {
		t.Fatal("unexpected approver found")
	}

	if _, exists := approvers["open.file.path"]; exists {
		t.Fatal("unexpected approver found")
	}

	caps = testModel(
		testCap{
			Field: "open.file.path",
			Types: eval.ScalarValueType,
		},
	)

	approvers, _, _, _ = rs.GetEventTypeApprovers("open", caps)
	if len(approvers) == 0 {
		t.Fatal("should get an approver")
	}

	if values, exists := approvers["open.file.path"]; !exists || len(values) != 2 {
		t.Fatal("expected approver not found")
	}
}

func TestRuleSetApprovers2(t *testing.T) {
	exprs := []string{
		`open.file.path in ["/etc/passwd", "/etc/shadow"] && process.uid == 0`,
		`open.flags & O_CREAT > 0 && process.uid == 0`,
	}

	rs := newRuleSet()
	AddTestRuleExpr(t, rs, exprs...)

	caps := testModel(
		testCap{
			Field: "open.file.path",
			Types: eval.ScalarValueType,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 0 {
		t.Fatal("shouldn't get any approver")
	}

	caps = testModel(
		testCap{
			Field:  "open.file.path",
			Types:  eval.ScalarValueType,
			Weight: 3,
		},
		testCap{
			Field:  "process.uid",
			Types:  eval.ScalarValueType,
			Weight: 2,
		},
	)

	approvers, _, _, _ = rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 2 {
		t.Fatal("should get 2 field approvers")
	}

	if values, exists := approvers["open.file.path"]; !exists || len(values) != 2 {
		t.Fatalf("expected approver not found: %+v", values)
	}

	if _, exists := approvers["process.uid"]; !exists {
		t.Fatal("expected approver not found")
	}
}

func TestRuleSetApprovers3(t *testing.T) {
	rs := newRuleSet()
	AddTestRuleExpr(t, rs, `open.file.path in ["/etc/passwd", "/etc/shadow"] && (process.uid == process.gid)`)

	caps := testModel(
		testCap{
			Field: "open.file.path",
			Types: eval.ScalarValueType,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 1 {
		t.Fatal("should get only one field approver")
	}

	if values, exists := approvers["open.file.path"]; !exists || len(values) != 2 {
		t.Fatal("expected approver not found")
	}
}

func TestRuleSetApprovers4(t *testing.T) {
	rs := newRuleSet()
	AddTestRuleExpr(t, rs, `open.file.path =~ "/etc/passwd" && process.uid == 0`)

	caps := testModel(
		testCap{
			Field: "open.file.path",
			Types: eval.ScalarValueType,
		},
	)

	if approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps); len(approvers) != 0 {
		t.Fatalf("shouldn't get any approver, got: %+v", approvers)
	}

	caps = testModel(
		testCap{
			Field: "open.file.path",
			Types: eval.ScalarValueType | eval.GlobValueType,
		},
	)

	if approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps); len(approvers) == 0 {
		t.Fatal("expected approver not found")
	}
}

func TestRuleSetApprovers5(t *testing.T) {
	rs := newRuleSet()
	AddTestRuleExpr(t, rs, `(open.flags & O_CREAT > 0 || open.flags & O_EXCL > 0) && open.flags & O_RDWR > 0`)

	caps := testModel(
		testCap{
			Field: "open.flags",
			Types: eval.ScalarValueType | eval.BitmaskValueType,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) == 0 {
		t.Fatal("expected approver not found")
	}

	for _, value := range approvers["open.flags"] {
		if value.Value.(int)&syscall.O_RDWR == 0 {
			t.Fatal("expected approver not found")
		}
	}
}

func TestRuleSetApprovers6(t *testing.T) {
	rs := newRuleSet()
	AddTestRuleExpr(t, rs, `open.file.name == "123456"`)

	caps := testModel(
		testCap{
			Field: "open.file.name",
			Types: eval.ScalarValueType,
			Validate: func(value interface{}) bool {
				return strings.HasSuffix(value.(string), "456")
			},
		},
	)

	if approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps); len(approvers) == 0 {
		t.Fatal("expected approver not found")
	}

	caps = testModel(
		testCap{
			Field: "open.file.name",
			Types: eval.ScalarValueType,
			Validate: func(value interface{}) bool {
				return strings.HasSuffix(value.(string), "777")
			},
		},
	)

	if approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps); len(approvers) > 0 {
		t.Fatal("shouldn't get any approver")
	}
}

func TestRuleSetApprovers7(t *testing.T) {
	rs := newRuleSet()
	AddTestRuleExpr(t, rs, `open.flags & (O_CREAT | O_EXCL) == O_CREAT`)

	caps := testModel(
		testCap{
			Field: "open.flags",
			Types: eval.ScalarValueType | eval.BitmaskValueType,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) == 0 {
		t.Fatal("expected approver not found")
	}

	if len(approvers["open.flags"]) != 1 || approvers["open.flags"][0].Value.(int)&syscall.O_CREAT == 0 {
		t.Fatal("expected approver not found")
	}
}

func TestRuleSetApprovers8(t *testing.T) {
	rs := newRuleSet()
	AddTestRuleExpr(t, rs, `open.flags & (O_CREAT | O_EXCL) == O_CREAT && open.file.path in ["/etc/passwd", "/etc/shadow"]`)

	caps := testModel(
		testCap{
			Field: "open.flags",
			Types: eval.ScalarValueType,
		},
		testCap{
			Field:  "open.file.path",
			Types:  eval.ScalarValueType,
			Weight: 3,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) == 0 {
		t.Fatal("expected approver not found")
	}

	if values, exists := approvers["open.file.path"]; !exists || len(values) != 2 {
		t.Fatal("expected approver not found")
	}

	if _, exists := approvers["open.flags"]; exists {
		t.Fatal("shouldn't get an approver for `open.flags`")
	}
}

func TestRuleSetApprovers9(t *testing.T) {
	rs := newRuleSet()
	AddTestRuleExpr(t, rs, `open.flags & (O_CREAT | O_EXCL) == O_CREAT && open.file.path not in ["/etc/passwd", "/etc/shadow"]`)

	caps := testModel(
		testCap{
			Field: "open.flags",
			Types: eval.ScalarValueType | eval.BitmaskValueType,
		},
		testCap{
			Field:  "open.file.path",
			Types:  eval.ScalarValueType,
			Weight: 3,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) == 0 {
		t.Fatal("expected approver not found")
	}

	if _, exists := approvers["open.file.path"]; exists {
		t.Fatal("shouldn't get an approver for `open.file.path`")
	}

	if _, exists := approvers["open.flags"]; !exists {
		t.Fatal("expected approver not found")
	}
}

func TestRuleSetApprovers10(t *testing.T) {
	rs := newRuleSet()
	AddTestRuleExpr(t, rs, `open.file.path in [~"/etc/passwd", "/etc/shadow"]`)

	caps := testModel(
		testCap{
			Field:  "open.file.path",
			Types:  eval.ScalarValueType,
			Weight: 3,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 0 {
		t.Fatal("shouldn't get an approver for `open.file.path`")
	}
}

func TestRuleSetApprovers11(t *testing.T) {
	rs := newRuleSet()
	AddTestRuleExpr(t, rs, `open.file.path in [~"/etc/passwd", "/etc/shadow"]`)

	caps := testModel(
		testCap{
			Field:  "open.file.path",
			Types:  eval.ScalarValueType | eval.GlobValueType,
			Weight: 3,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) == 0 {
		t.Fatal("expected approver not found")
	}
}

func TestRuleSetApprovers12(t *testing.T) {
	exprs := []string{
		`open.file.path in ["/etc/passwd", "/etc/shadow"]`,
		`open.file.path in [~"/etc/httpd", "/etc/nginx"]`,
	}

	rs := newRuleSet()
	AddTestRuleExpr(t, rs, exprs...)

	caps := testModel(
		testCap{
			Field:  "open.file.path",
			Types:  eval.ScalarValueType,
			Weight: 3,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 0 {
		t.Fatal("shouldn't get an approver for `open.file.path`")
	}
}

func TestRuleSetApprovers13(t *testing.T) {
	rs := newRuleSet()
	AddTestRuleExpr(t, rs, `open.flags & (O_CREAT | O_EXCL) == O_RDWR`)

	caps := testModel(
		testCap{
			Field: "open.flags",
			Types: eval.ScalarValueType | eval.BitmaskValueType,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 0 {
		t.Fatal("shouldn't get an approver for `open.file.flags`")
	}
}

func TestRuleSetApprovers14(t *testing.T) {
	exprs := []string{
		`open.file.path == "/etc/passwd"`,
		`open.file.path =~ "/etc/*/httpd"`,
	}

	rs := newRuleSet()
	AddTestRuleExpr(t, rs, exprs...)

	caps := testModel(
		testCap{
			Field:  "open.file.path",
			Types:  eval.ScalarValueType | eval.GlobValueType,
			Weight: 3,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 1 || len(approvers["open.file.path"]) != 2 {
		t.Fatalf("should get an approver for `open.file.path`: %v", approvers)
	}
}

func TestRuleSetApprovers15(t *testing.T) {
	exprs := []string{
		`open.file.name =~ "*.dll"`,
	}

	rs := newRuleSet()
	AddTestRuleExpr(t, rs, exprs...)

	caps := testModel(
		testCap{
			Field:  "open.file.name",
			Types:  eval.ScalarValueType | eval.PatternValueType,
			Weight: 3,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 1 || len(approvers["open.file.name"]) != 1 {
		t.Fatalf("should get an approver for `open.file.name`: %v", approvers)
	}
}

func ruleListToMap(rules []*Rule) map[eval.RuleID]bool {
	m := make(map[eval.RuleID]bool, len(rules))
	for _, rule := range rules {
		m[rule.ID] = true
	}
	return m
}

func TestRuleSetApprovers16(t *testing.T) {
	exprs := []string{
		`open.file.path == "/etc/httpd.conf"`,
		`open.file.path != "" && open.retval == -1 && process.auid == 1000`,
	}

	handler := &testHandler{
		filters: make(map[string]testFieldValues),
	}

	rs := newRuleSet()
	rs.AddListener(handler)

	AddTestRuleExpr(t, rs, exprs...)

	caps := testModel(
		testCap{
			Field:  "open.file.path",
			Types:  eval.ScalarValueType | eval.PatternValueType,
			Weight: 3,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 0 {
		t.Fatal("shouldn't get an approver")
	}

	caps = testModel(
		testCap{
			Field:  "open.file.oath",
			Types:  eval.ScalarValueType | eval.PatternValueType,
			Weight: 3,
		},
		testCap{
			Field: "process.auid",
			Types: eval.ScalarValueType,
		},
	)

	approvers, _, _, _ = rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 0 {
		t.Fatal("shouldn't get an approver")
	}

	// shouldn't generate a discarder
	prepareDiscarders(t, rs, nil)
	ev := model.NewFakeEvent()
	ev.Type = uint32(model.FileOpenEventType)
	ev.SetFieldValue("open.file.path", "/usr/local/bin/rootkit")

	if !rs.Evaluate(ev) {
		rs.EvaluateDiscarders(ev)
	}

	if _, ok := handler.filters["open.file.path"]; ok {
		t.Fatalf("shouldn't have a discarder for `open.file.path`")
	}

	// change the approver mode, now should have an approver + a discader
	caps = testModel(
		testCap{
			Field:  "open.file.path",
			Types:  eval.ScalarValueType | eval.PatternValueType,
			Weight: 3,
		},
		testCap{
			Field:        "process.auid",
			Types:        eval.ScalarValueType,
			ApproverOnly: true,
		},
	)

	approvers, _, noDiscarderRules, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 2 || len(approvers["open.file.path"]) != 1 || len(approvers["process.auid"]) != 1 {
		t.Fatalf("should get an approver`: %v", approvers)
	}

	prepareDiscarders(t, rs, ruleListToMap(noDiscarderRules))

	if !rs.Evaluate(ev) {
		rs.EvaluateDiscarders(ev)
	}

	if _, ok := handler.filters["open"]; !ok {
		t.Fatalf("should have a discarder for `open.file.path`: %v", handler.filters)
	}
}

// The rules excluded from the discarders still take part in the discarders of
// the fields the rule set keeps them for.
func TestRuleSetExcludedRuleDiscarderFields(t *testing.T) {
	excludedExpr := `open.file.path != "/tmp/sample" && process.auid == 1000`

	rs := newRuleSet()
	rs.opts.SupportedDiscarders["process.auid"] = []eval.Field{"process.auid"}
	AddTestRuleExpr(t, rs, excludedExpr, `open.file.path == "/tmp/sample" && process.auid != 1000`)

	excluded := make(map[eval.RuleID]bool)
	for _, rule := range rs.GetBucket("open").GetRules() {
		if rule.Rule.Expression == excludedExpr {
			excluded[rule.Rule.ID] = true
		}
	}

	event := model.NewFakeEvent()
	event.Type = uint32(model.FileOpenEventType)
	if err := event.SetFieldValue("process.auid", 1000); err != nil {
		t.Fatal(err)
	}
	prepareDiscarders(t, rs, excluded)
	if !isPreparedDiscarder(rs, event, "process.auid") {
		t.Error("expected a discarder without the excluded rule")
	}

	prepareDiscarders(t, rs, excluded, "process.auid")
	if isPreparedDiscarder(rs, event, "process.auid") {
		t.Error("expected no discarder with the excluded rule")
	}
}

// prepareDiscarders prepares the discarders of the rule set and sets them
func prepareDiscarders(t *testing.T, rs *RuleSet, excluded map[eval.RuleID]bool, excludedFields ...eval.Field) {
	t.Helper()
	report, err := rs.PrepareDiscarders(excluded, excludedFields...)
	if err != nil {
		t.Fatal(err)
	}
	rs.SetDiscarders(report)
}

// isPreparedDiscarder returns whether the prepared discarder of the field is
// found for the event
func isPreparedDiscarder(rs *RuleSet, event eval.Event, field eval.Field) bool {
	ctx := eval.NewContext(event)
	return slices.ContainsFunc(rs.discarders[event.GetType()], func(d *discarder) bool {
		return d.field == field && d.isDiscarder(ctx)
	})
}

func TestRuleSetApprovers17(t *testing.T) {
	exprs := []string{
		`open.file.path in ["/etc/passwd", "/etc/shadow"] && open.file.path != ~"/var/*"`,
		`open.file.path == "/var/lib/httpd"`,
	}

	rs := newRuleSet()
	AddTestRuleExpr(t, rs, exprs...)

	caps := testModel(
		testCap{
			Field:  "open.file.path",
			Types:  eval.ScalarValueType | eval.GlobValueType,
			Weight: 3,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 1 || len(approvers["open.file.path"]) != 3 {
		t.Fatalf("should get an approver for `open.file.path`: %v", approvers)
	}
}

func TestRuleSetApprovers18(t *testing.T) {
	exprs := []string{
		`open.file.path in ["/etc/passwd", "/etc/shadow"] && open.file.path != ~"/var/*"`,
		`open.flags == O_RDONLY`,
	}

	rs := newRuleSet()
	AddTestRuleExpr(t, rs, exprs...)

	caps := testModel(
		testCap{
			Field:  "open.file.path",
			Types:  eval.ScalarValueType | eval.GlobValueType,
			Weight: 3,
		},
		testCap{
			Field: "open.flags",
			Types: eval.ScalarValueType | eval.BitmaskValueType,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 2 || len(approvers["open.file.path"]) != 2 || len(approvers["open.flags"]) != 1 {
		t.Fatalf("should get approvers: %v", approvers)
	}
}

func TestRuleSetApprovers19(t *testing.T) {
	exprs := []string{
		`open.file.path in ["/etc/passwd", "/etc/shadow"] && open.file.path != ~"/var/*"`,
		`open.flags == O_RDONLY`,
	}

	rs := newRuleSet()
	AddTestRuleExpr(t, rs, exprs...)

	caps := testModel(
		testCap{
			Field:  "open.file.path",
			Types:  eval.ScalarValueType | eval.GlobValueType,
			Weight: 3,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 0 {
		t.Fatal("shouldn't get an approver")
	}
}

func TestRuleSetApprovers20(t *testing.T) {
	exprs := []string{
		`open.file.path in ["/etc/passwd", "/etc/shadow"] && open.file.path != ~"/var/*"`,
		`unlink.file.name == "test"`,
	}

	rs := newRuleSet()
	AddTestRuleExpr(t, rs, exprs...)

	caps := testModel(
		testCap{
			Field:  "open.file.path",
			Types:  eval.ScalarValueType | eval.GlobValueType,
			Weight: 3,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 1 || len(approvers["open.file.path"]) != 2 {
		t.Fatalf("should get approvers: %v", approvers)
	}
}

func TestRuleSetApprovers21(t *testing.T) {
	exprs := []string{
		`open.flags&1 > 0 || open.flags&2 > 0`,
	}

	rs := newRuleSet()
	AddTestRuleExpr(t, rs, exprs...)

	caps := testModel(
		testCap{
			Field:  "open.flags",
			Types:  eval.ScalarValueType | eval.BitmaskValueType,
			Weight: 3,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 1 {
		t.Fatalf("should get approvers: %v", approvers)
	}
}

func TestRuleSetApprovers22(t *testing.T) {
	exprs := []string{
		`open.flags&1 > 0 || open.flags > 0`,
	}

	rs := newRuleSet()
	AddTestRuleExpr(t, rs, exprs...)

	caps := testModel(
		testCap{
			Field:  "open.flags",
			Types:  eval.ScalarValueType | eval.BitmaskValueType,
			Weight: 3,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 0 {
		t.Fatalf("shouldn't get approvers: %v", approvers)
	}
}

func TestRuleSetApprovers23(t *testing.T) {
	exprs := []string{
		`open.flags&1 > 0 && open.flags > 0`,
	}

	rs := newRuleSet()
	AddTestRuleExpr(t, rs, exprs...)

	caps := testModel(
		testCap{
			Field:  "open.flags",
			Types:  eval.ScalarValueType | eval.BitmaskValueType,
			Weight: 3,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 1 {
		t.Fatalf("should get approvers: %v", approvers)
	}
}

func TestRuleSetApprovers24(t *testing.T) {
	exprs := []string{
		`open.flags&1 > 0 && open.flags > 2`,
	}

	rs := newRuleSet()
	AddTestRuleExpr(t, rs, exprs...)

	caps := testModel(
		testCap{
			Field:  "open.flags",
			Types:  eval.ScalarValueType | eval.BitmaskValueType,
			Weight: 3,
		},
	)

	// `open.flags > 2` has no approvers, the rule has the ones of `open.flags&1 > 0`
	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 1 || len(approvers["open.flags"]) != 1 || approvers["open.flags"][0].Value != 1 {
		t.Fatalf("expected the approver of the bitmask: %v", approvers)
	}
}

func TestRuleSetApprovers25(t *testing.T) {
	exprs := []string{
		`open.flags&(O_CREAT|O_WRONLY) == (O_CREAT|O_WRONLY)`,
	}

	rs := newRuleSet()
	AddTestRuleExpr(t, rs, exprs...)

	caps := testModel(
		testCap{
			Field:  "open.flags",
			Types:  eval.ScalarValueType | eval.BitmaskValueType,
			Weight: 3,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 1 {
		t.Fatalf("should get approvers: %v", approvers)
	}
}

func TestRuleSetApprovers26(t *testing.T) {
	exprs := []string{
		`open.file.path in [~"/proc/*/mem"] && open.file.path not in ["/proc/${process.pid}/mem", "/proc/self/mem"]`,
	}

	rs := newRuleSet()
	AddTestRuleExpr(t, rs, exprs...)

	caps := testModel(
		testCap{
			Field:  "open.file.path",
			Types:  eval.ScalarValueType | eval.GlobValueType,
			Weight: 3,
		},
	)

	approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
	if len(approvers) != 1 {
		t.Fatalf("should get approvers: %v", approvers)
	}
}

func TestRuleSetAUDApprovers(t *testing.T) {
	caps := testModel(
		testCap{
			Field: "open.file.path",
			Types: eval.ScalarValueType | eval.PatternValueType,
		},
		testCap{
			Field: "open.flags",
			Types: eval.ScalarValueType | eval.BitmaskValueType,
		},
		testCap{
			Field:        "process.auid",
			Types:        eval.ScalarValueType | eval.RangeValueType,
			ApproverOnly: true,
			Range:        &RangeFilterValue{Min: 0, Max: sharedconsts.AuditUIDUnset - 1},
			Weight:       10,
		},
	)

	getApprovers := func(exprs []string) Approvers {
		handler := &testHandler{
			filters: make(map[string]testFieldValues),
		}

		rs := newRuleSet()
		rs.AddListener(handler)

		AddTestRuleExpr(t, rs, exprs...)

		approvers, _, _, _ := rs.GetEventTypeApprovers("open", caps)
		return approvers
	}

	t.Run("equal", func(t *testing.T) {
		exprs := []string{
			`open.file.path != "" && process.auid == 1000`,
		}

		approvers := getApprovers(exprs)
		if len(approvers) != 1 || len(approvers["process.auid"]) != 1 || approvers["process.auid"][0].Value != 1000 {
			t.Fatalf("should get an approver`: %v", approvers)
		}
	})

	t.Run("not-equal", func(t *testing.T) {
		exprs := []string{
			`open.file.path != "" && process.auid != 1000`,
		}

		approvers := getApprovers(exprs)
		if len(approvers) != 0 {
			t.Fatalf("shouldn't get an approver`: %v", approvers)
		}
	})

	t.Run("lesser-equal-than", func(t *testing.T) {
		exprs := []string{
			`open.file.path != "" && process.auid <= 1000`,
		}

		approvers := getApprovers(exprs)
		if len(approvers) != 1 || len(approvers["process.auid"]) != 1 {
			t.Fatalf("should get an approver`: %v", approvers)
		}

		rge := approvers["process.auid"][0].Value.(RangeFilterValue)
		if rge.Min != 0 || rge.Max != 1000 {
			t.Fatalf("unexpected range")
		}
	})

	t.Run("lesser-than", func(t *testing.T) {
		exprs := []string{
			`open.file.path != "" && process.auid < 1000`,
		}

		approvers := getApprovers(exprs)
		if len(approvers) != 1 || len(approvers["process.auid"]) != 1 {
			t.Fatalf("should get an approver`: %v", approvers)
		}

		rge := approvers["process.auid"][0].Value.(RangeFilterValue)
		if rge.Min != 0 || rge.Max != 999 {
			t.Fatalf("unexpected range")
		}
	})

	t.Run("greater-equal-than", func(t *testing.T) {
		exprs := []string{
			`open.file.path != "" && process.auid >= 1000`,
		}

		approvers := getApprovers(exprs)
		if len(approvers) != 1 || len(approvers["process.auid"]) != 1 {
			t.Fatalf("should get an approver`: %v", approvers)
		}

		rge := approvers["process.auid"][0].Value.(RangeFilterValue)
		if rge.Min != 1000 || rge.Max != math.MaxUint32-1 {
			t.Fatalf("unexpected range")
		}
	})

	t.Run("greater-than", func(t *testing.T) {
		exprs := []string{
			`open.file.path != "" && process.auid > 1000`,
		}

		approvers := getApprovers(exprs)
		if len(approvers) != 1 || len(approvers["process.auid"]) != 1 {
			t.Fatalf("should get an approver`: %v", approvers)
		}

		rge := approvers["process.auid"][0].Value.(RangeFilterValue)
		if rge.Min != 1001 || rge.Max != math.MaxUint32-1 {
			t.Fatalf("unexpected range")
		}
	})

	t.Run("greater-equal-than-and", func(t *testing.T) {
		exprs := []string{
			`open.file.path != "" && process.auid >= 1000 && process.auid != AUDIT_AUID_UNSET`,
			`open.flags&O_WRONLY > 0`,
		}

		approvers := getApprovers(exprs)
		if len(approvers) != 2 || len(approvers["process.auid"]) != 2 && len(approvers["open.flags"]) != 1 {
			t.Fatalf("should get an approver`: %v", approvers)
		}

		rge := approvers["process.auid"][0].Value.(RangeFilterValue)
		if rge.Min != 1000 || rge.Max != math.MaxUint32-1 {
			t.Fatalf("unexpected range")
		}
	})

	t.Run("lesser-and-greater", func(t *testing.T) {
		exprs := []string{
			`open.file.path != "" && process.auid > 1000 && process.auid < 4000`,
		}

		// the approvers of one side of the conjunction
		approvers := getApprovers(exprs)
		if len(approvers) != 1 || len(approvers["process.auid"]) != 1 {
			t.Fatalf("should get an approver`: %v", approvers)
		}

		rge := approvers["process.auid"][0].Value.(RangeFilterValue)
		if rge.Min != 1001 || rge.Max != math.MaxUint32-1 {
			t.Fatalf("unexpected range")
		}
	})
}

func TestGetRuleEventType(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		pc := parser.NewParsingContext(false)
		rule, err := eval.NewRule("aaa", `open.file.name == "test"`, pc, &eval.Opts{})
		if err != nil {
			t.Fatal(err)
		}

		if err := rule.GenEvaluator(&model.Model{}); err != nil {
			t.Fatal(err)
		}

		eventType, err := GetRuleEventType(rule)
		if err != nil {
			t.Fatalf("should get an event type: %s", err)
		}

		event := model.NewFakeEvent()
		fieldEventType, _, _, isArray, err := event.GetFieldMetadata("open.file.name")
		if err != nil {
			t.Fatal("should get a field event type")
		}

		if eventType != fieldEventType {
			t.Fatal("unexpected event type")
		}

		if isArray {
			t.Fatal("shouldn't be an array")
		}
	})

	t.Run("ko", func(t *testing.T) {
		pc := parser.NewParsingContext(false)
		rule, err := eval.NewRule("aaa", `open.file.name == "test" && unlink.file.name == "123"`, pc, &eval.Opts{})
		if err != nil {
			t.Fatal(err)
		}

		if err := rule.GenEvaluator(&model.Model{}); err == nil {
			t.Fatalf("shouldn't get an evaluator, multiple event types: %s", err)
		}

		if _, err := GetRuleEventType(rule); err == nil {
			t.Fatalf("shouldn't get an event type: %s", err)
		}
	})
}

func TestMacroConflictsWithConstant(t *testing.T) {
	rs := newRuleSet()

	for _, def := range []*MacroDefinition{
		{ID: "O_RDONLY", Expression: `open.flags == 1`},
		{ID: "O_RDONLY", Values: []string{"a"}},
	} {
		if _, err := rs.AddMacro(&PolicyMacro{Def: def}); err == nil || !strings.Contains(err.Error(), "conflicts with constant") {
			t.Errorf("expected a conflict with a constant, got %v", err)
		}
	}
}
