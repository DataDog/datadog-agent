// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package eval

import (
	"testing"
)

// TestLabelsSharedWithPartials checks that the partial of a rule reads the
// labels of the rule, and the walk of the field cached in the context the rule
// was evaluated with
func TestLabelsSharedWithPartials(t *testing.T) {
	opts := newOptsWithParams(testConstants, nil)
	opts.LabelStore = NewLabelStore()

	// process.name matches, so that the evaluation of the rule doesn't stop
	// before reading open.filename
	expr := `open.filename in ["/etc/passwd", ~"/etc/ssh/*"] && process.name == "sshd"`
	rule, err := parseRule(expr, &testModel{}, opts)
	if err != nil {
		t.Fatal(err)
	}

	f := opts.LabelStore.fields["open.filename"]
	if f == nil {
		t.Fatal("open.filename isn't labelled")
	}
	labels, version := f.nLabels, f.version

	event := &testEvent{
		process: testProcess{name: "sshd"},
		open:    testOpen{filename: "/tmp/foo"},
	}

	ctx := NewContext(event)
	if rule.Eval(ctx) {
		t.Fatal("the rule shouldn't match")
	}
	if f.walks != 1 {
		t.Fatalf("the rule walked open.filename %d times, expected 1", f.walks)
	}

	// in a fresh context the partial walks the field: it is labelled
	result, err := rule.PartialEval(NewContext(event), "open.filename")
	if err != nil {
		t.Fatal(err)
	}
	if result {
		t.Fatal("open.filename should be a discarder")
	}
	if f.walks != 2 {
		t.Fatalf("the partial walked open.filename %d times in a fresh context, expected 1", f.walks-1)
	}

	// the partial has the labels of the rule
	if f.nLabels != labels || f.version != version {
		t.Fatalf("the partial added labels: %d labels at version %d, expected %d at version %d", f.nLabels, f.version, labels, version)
	}

	// in the context of the rule the partial reads the walk of the rule
	result, err = rule.PartialEval(ctx, "open.filename")
	if err != nil {
		t.Fatal(err)
	}
	if result {
		t.Fatal("open.filename should be a discarder")
	}
	if f.walks != 2 {
		t.Fatalf("the partial walked open.filename again in the context of the rule: %d walks, expected 2", f.walks)
	}
}
