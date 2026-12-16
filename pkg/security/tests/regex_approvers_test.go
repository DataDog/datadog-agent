// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && functionaltests

// Package tests holds tests related files
package tests

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	sprobe "github.com/DataDog/datadog-agent/pkg/security/probe"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
)

// regexApproversOpts is the static config of the regex approver tests.
var regexApproversOpts = testOpts{enableRegexApprovers: true}

// newRegexApproversTestModule returns a test module with the regex approvers enabled (each test declares
// regexApproversOpts), skipping the test when the probe doesn't run in fentry mode, the only one the kernel
// matcher is built for.
func newRegexApproversTestModule(t *testing.T, ruleDefs ...*rules.RuleDefinition) *testModule {
	t.Helper()

	test, err := newTestModule(t, nil, ruleDefs, withDynamicOpts(dynamicTestOpts{disableBundledRules: true}))
	if err != nil {
		t.Fatal(err)
	}

	if p, ok := test.probe.PlatformProbe.(*sprobe.EBPFProbe); !ok || !p.GetUseFentry() {
		test.CloseTest()
		t.Skip("regex approvers require fentry")
	}
	return test
}

func openAndClose(test *testModule, testFile string) func() error {
	return func() error {
		fd, err := openTestFile(test, testFile, syscall.O_CREAT)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}
}

func assertRegexApproverMetric(t *testing.T, test *testModule) {
	t.Helper()

	err := retry(t, func() error {
		test.eventMonitor.SendStats()
		defer test.statsdClient.Flush()
		if count := test.statsdClient.Get(metrics.MetricEventApproved + ":approver_type:regex"); count == 0 {
			return fmt.Errorf("expected metrics not found: %+v", test.statsdClient.GetByPrefix(metrics.MetricEventApproved))
		}
		return nil
	}, backoff.WithBackOff(backoff.NewConstantBackOff(1*time.Second)), backoff.WithMaxTries(5))
	assert.NoError(t, err)
}

var _ = declare(TestFilterOpenRegexApprover, regexApproversOpts)

func TestFilterOpenRegexApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	test := newRegexApproversTestModule(t, &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.name =~ r"^regex-ok-[0-9]+\.(php|phtml)$"`,
	})
	defer test.CloseTest()

	t.Run("approved", func(t *testing.T) {
		testFile, _, err := test.Path("regex-ok-12.phtml")
		if err != nil {
			t.Fatal(err)
		}
		defer os.Remove(testFile)

		if err := waitForOpenProbeEvent(test, openAndClose(test, testFile), testFile); err != nil {
			t.Fatal(err)
		}
		assertRegexApproverMetric(t, test)
	})

	t.Run("discarded", func(t *testing.T) {
		for _, name := range []string{"regex-ko-12.php", "regex-ok-12.php5", "regex-ok-.php"} {
			testFile, _, err := test.Path(name)
			if err != nil {
				t.Fatal(err)
			}
			defer os.Remove(testFile)

			if err := waitForOpenProbeEvent(test, openAndClose(test, testFile), testFile); err == nil {
				t.Errorf("shouldn't get an event for %s", name)
			}
		}
	})
}

// The kernel only sees the first bytes of a long name: it approves it unless they already
// rule out a match.
var _ = declare(TestFilterOpenRegexApproverLongName, regexApproversOpts)

func TestFilterOpenRegexApproverLongName(t *testing.T) {
	SkipIfNotAvailable(t)

	test := newRegexApproversTestModule(t,
		&rules.RuleDefinition{
			ID:         "test_rule_suffix",
			Expression: `open.file.name =~ r"\.php$"`,
		},
		&rules.RuleDefinition{
			ID:         "test_rule_prefix",
			Expression: `open.file.name =~ r"^regex-prefix-"`,
		},
	)
	defer test.CloseTest()

	t.Run("truncated", func(t *testing.T) {
		testFile, _, err := test.Path(strings.Repeat("a", 64) + ".php")
		if err != nil {
			t.Fatal(err)
		}
		defer os.Remove(testFile)

		if err := waitForOpenProbeEvent(test, openAndClose(test, testFile), testFile); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("rejected", func(t *testing.T) {
		// short enough for the kernel to see the whole name, which neither regular expression matches
		testFile, _, err := test.Path("z" + strings.Repeat("a", 20) + ".txt")
		if err != nil {
			t.Fatal(err)
		}
		defer os.Remove(testFile)

		if err := waitForOpenProbeEvent(test, openAndClose(test, testFile), testFile); err == nil {
			t.Fatal("shouldn't get an event")
		}
	})
}

// The regular expressions of all the event types are merged into one automaton.
var _ = declare(TestFilterRegexApproverEventTypes, regexApproversOpts)

func TestFilterRegexApproverEventTypes(t *testing.T) {
	SkipIfNotAvailable(t)

	test := newRegexApproversTestModule(t,
		&rules.RuleDefinition{
			ID:         "test_rule_open",
			Expression: `open.file.name =~ r"^regex-open-"`,
		},
		&rules.RuleDefinition{
			ID:         "test_rule_chmod",
			Expression: `chmod.file.name =~ r"^regex-chmod-"`,
		},
	)
	defer test.CloseTest()

	chmodFile, _, err := test.Path("regex-chmod-1")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(chmodFile)

	// the open regular expression doesn't approve the open of the chmod file
	if err := waitForOpenProbeEvent(test, openAndClose(test, chmodFile), chmodFile); err == nil {
		t.Fatal("shouldn't get an open event")
	}

	if err := waitForProbeEvent(test, func() error {
		return os.Chmod(chmodFile, 0o600)
	}, model.FileChmodEventType, eventKeyValueFilter{key: "chmod.file.path", value: chmodFile}); err != nil {
		t.Fatal(err)
	}
	assertRegexApproverMetric(t, test)
}
