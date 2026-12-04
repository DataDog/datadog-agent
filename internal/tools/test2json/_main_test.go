// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

type testEvent struct {
	Time    string   `json:"Time"`
	Action  string   `json:"Action"`
	Package string   `json:"Package"`
	Test    string   `json:"Test"`
	Elapsed *float64 `json:"Elapsed"`
	Output  string   `json:"Output"`
}

func decodeEvents(t *testing.T, raw string) []testEvent {
	t.Helper()
	var events []testEvent
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var e testEvent
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("failed to decode JSON line %q: %v", line, err)
		}
		events = append(events, e)
	}
	return events
}

func TestHelperProcess(t *testing.T) {
	mode := os.Getenv("TEST2JSON_HELPER_MODE")
	if mode == "" {
		return
	}
	switch mode {
	case "pass":
		fmt.Print("=== RUN   TestChildPass\n--- PASS: TestChildPass (0.01s)\nPASS\n")
		os.Exit(0)
	case "fail":
		fmt.Print("=== RUN   TestChildFail\n--- FAIL: TestChildFail (0.02s)\nFAIL\n")
		os.Exit(1)
	default:
		t.Fatalf("unknown helper mode %q", mode)
	}
}

func TestStdinMode(t *testing.T) {
	transcript := "=== RUN   TestAlpha\n--- PASS: TestAlpha (0.01s)\n=== RUN   TestBeta\n--- FAIL: TestBeta (0.02s)\nFAIL\n"
	var stdout, stderr bytes.Buffer

	code := run([]string{"-t", "-p", "example/pkg"}, strings.NewReader(transcript), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d (stderr=%q)", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr, got %q", stderr.String())
	}

	events := decodeEvents(t, stdout.String())
	var actions []string
	var outputs strings.Builder
	for _, e := range events {
		if e.Time == "" {
			t.Errorf("expected timestamp on event %+v", e)
		}
		if e.Package != "example/pkg" {
			t.Errorf("expected package example/pkg, got %q", e.Package)
		}
		if e.Action == "output" {
			outputs.WriteString(e.Output)
		} else {
			actions = append(actions, e.Action+":"+e.Test)
		}
	}

	wantActions := []string{
		"start:",
		"run:TestAlpha",
		"pass:TestAlpha",
		"run:TestBeta",
		"fail:TestBeta",
		"fail:",
	}
	if strings.Join(actions, ",") != strings.Join(wantActions, ",") {
		t.Fatalf("unexpected actions: got %v, want %v", actions, wantActions)
	}
	if outputs.String() != transcript {
		t.Fatalf("unexpected output text: got %q, want %q", outputs.String(), transcript)
	}
}

func TestCommandModePass(t *testing.T) {
	t.Setenv("TEST2JSON_HELPER_MODE", "pass")
	var stdout, stderr bytes.Buffer

	code := run(
		[]string{"-t", "-p", "example/cmd", os.Args[0], "-test.run=^TestHelperProcess$"},
		strings.NewReader(""),
		&stdout,
		&stderr,
	)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d (stderr=%q, stdout=%q)", code, stderr.String(), stdout.String())
	}

	events := decodeEvents(t, stdout.String())
	var sawPassTest, sawPassPkg bool
	for _, e := range events {
		if e.Package != "example/cmd" {
			t.Errorf("expected package example/cmd, got %q", e.Package)
		}
		if e.Action == "pass" && e.Test == "TestChildPass" {
			sawPassTest = true
		}
		if e.Action == "pass" && e.Test == "" {
			sawPassPkg = true
		}
	}
	if !sawPassTest || !sawPassPkg {
		t.Fatalf("missing pass events in %+v", events)
	}
}

func TestFramedHelperProcess(t *testing.T) {
	if os.Getenv("TEST2JSON_FRAMED_HELPER") == "" {
		return
	}
	t.Log("framed output line")
}

func TestCommandModeRealTestV(t *testing.T) {
	t.Setenv("TEST2JSON_FRAMED_HELPER", "1")
	var stdout, stderr bytes.Buffer

	code := run(
		[]string{"-t", "-p", "example/framed", os.Args[0], "-test.v=test2json", "-test.run=^TestFramedHelperProcess$"},
		strings.NewReader(""),
		&stdout,
		&stderr,
	)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d (stderr=%q, stdout=%q)", code, stderr.String(), stdout.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr, got %q", stderr.String())
	}

	events := decodeEvents(t, stdout.String())
	var sawStart, sawRun, sawOutput, sawPassTest, sawPassPkg bool
	for _, e := range events {
		if e.Time == "" {
			t.Errorf("expected timestamp on event %+v", e)
		}
		if e.Package != "example/framed" {
			t.Errorf("expected package example/framed, got %q", e.Package)
		}
		switch {
		case e.Action == "start" && e.Test == "":
			sawStart = true
		case e.Action == "run" && e.Test == "TestFramedHelperProcess":
			sawRun = true
		case e.Action == "output" && e.Test == "TestFramedHelperProcess" && strings.Contains(e.Output, "framed output line"):
			sawOutput = true
		case e.Action == "pass" && e.Test == "TestFramedHelperProcess":
			sawPassTest = true
		case e.Action == "pass" && e.Test == "":
			sawPassPkg = true
		}
	}
	if !sawStart || !sawRun || !sawOutput || !sawPassTest || !sawPassPkg {
		t.Fatalf(
			"missing expected events (start=%v run=%v output=%v passTest=%v passPkg=%v) in %+v",
			sawStart, sawRun, sawOutput, sawPassTest, sawPassPkg, events,
		)
	}
}

func TestCommandModeFail(t *testing.T) {
	t.Setenv("TEST2JSON_HELPER_MODE", "fail")
	var stdout, stderr bytes.Buffer

	code := run(
		[]string{"-p", "example/cmd", os.Args[0], "-test.run=^TestHelperProcess$"},
		strings.NewReader(""),
		&stdout,
		&stderr,
	)
	if code != 1 {
		t.Fatalf("expected exit 1, got %d (stderr=%q, stdout=%q)", code, stderr.String(), stdout.String())
	}

	events := decodeEvents(t, stdout.String())
	var sawFailTest, sawFailPkg bool
	for _, e := range events {
		if e.Time != "" {
			t.Errorf("expected no timestamp without -t, got %q", e.Time)
		}
		if e.Action == "fail" && e.Test == "TestChildFail" {
			sawFailTest = true
		}
		if e.Action == "fail" && e.Test == "" {
			sawFailPkg = true
		}
	}
	if !sawFailTest || !sawFailPkg {
		t.Fatalf("missing fail events in %+v", events)
	}
}
