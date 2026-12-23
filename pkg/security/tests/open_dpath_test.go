// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && functionaltests

// Package tests holds tests related files
package tests

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/pkg/security/ebpf/kernel"
	sprobe "github.com/DataDog/datadog-agent/pkg/security/probe"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
)

// TestOpenDPath checks that the kernel resolves the paths of the opens with bpf_d_path when they fit, and that the
// dentry resolver resolves the others, to the same path.
func TestOpenDPath(t *testing.T) {
	SkipIfNotAvailable(t)

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_rule_dpath",
			Expression: `open.file.name == "test-open-dpath" && open.flags & O_CREAT != 0`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	p, ok := test.probe.PlatformProbe.(*sprobe.EBPFProbe)
	if !ok || !p.GetUseFentry() || p.GetKernelVersion().Code < kernel.Kernel5_11 {
		t.Skip("bpf_d_path requires fentry and a kernel 5.11 or later")
	}

	openAndAssert := func(t *testing.T, testFile string, fromKernel bool) {
		t.Helper()
		defer os.Remove(testFile)

		test.WaitSignalFromRule(t, func() error {
			fd, err := syscall.Open(testFile, syscall.O_CREAT|syscall.O_RDWR, 0644)
			if err != nil {
				return err
			}
			return syscall.Close(fd)
		}, func(event *model.Event, _ *rules.Rule) {
			assertFieldEqual(t, event, "open.file.path", testFile)
			assertFieldEqual(t, event, "open.file.name", "test-open-dpath")
			if fromKernel {
				assert.Equal(t, testFile, event.Open.File.KernelPathnameStr, "the kernel should resolve the path")
			} else {
				assert.Empty(t, event.Open.File.KernelPathnameStr, "the dentry resolver should resolve the path")
			}
		}, "test_rule_dpath")
	}

	t.Run("short", func(t *testing.T) {
		testFile, _, err := test.Path("test-open-dpath")
		if err != nil {
			t.Fatal(err)
		}
		openAndAssert(t, testFile, true)
	})

	t.Run("too-long", func(t *testing.T) {
		dir, _, err := test.Path("dpath", strings.Repeat("a", 200), strings.Repeat("b", 100))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(filepath.Dir(filepath.Dir(dir)))

		openAndAssert(t, filepath.Join(dir, "test-open-dpath"), false)
	})
}
