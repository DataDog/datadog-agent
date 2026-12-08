// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && functionaltests

// Package tests holds tests related files
package tests

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/cenkalti/backoff/v7"
	"github.com/cilium/ebpf"
	"github.com/stretchr/testify/assert"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/ebpf/kernel"
	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	"github.com/DataDog/datadog-agent/pkg/security/probe"
	"github.com/DataDog/datadog-agent/pkg/security/probe/kfilters"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
)

func openTestFile(test *testModule, testFile string, flags int) (int, error) {
	testFilePtr, err := syscall.BytePtrFromString(testFile)
	if err != nil {
		return 0, err
	}

	if dir := filepath.Dir(testFile); dir != test.Root() {
		if err := os.MkdirAll(dir, 0777); err != nil {
			return 0, fmt.Errorf("failed to create directory: %w", err)
		}
	}

	fd, _, errno := syscall.Syscall(syscall.SYS_OPENAT, 0, uintptr(unsafe.Pointer(testFilePtr)), uintptr(flags))
	if errno != 0 {
		return 0, error(errno)
	}

	return int(fd), nil
}

func TestFilterOpenBasenameApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	// generate a basename up to the current limit of the agent
	basename := strings.Repeat("a", model.MaxSegmentLength)
	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: fmt.Sprintf(`open.file.path == "{{.Root}}/%s"`, basename),
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule}, withDynamicOpts(dynamicTestOpts{disableBundledRules: true}))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	var fd1, fd2 int
	var testFile1, testFile2 string

	testFile1, _, err = test.Path(basename)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile1)

	if err := waitForOpenProbeEvent(test, func() error {
		fd1, err = openTestFile(test, testFile1, syscall.O_CREAT)
		if err != nil {
			return err
		}
		return syscall.Close(fd1)
	}, testFile1); err != nil {
		t.Fatal(err)
	}

	testFile2, _, err = test.Path("test-oba-2")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile2)

	// stats
	err = retry(t, func() error {
		test.eventMonitor.SendStats()
		defer test.statsdClient.Flush()
		if count := test.statsdClient.Get(metrics.MetricEventApproved + ":approver_type:basename"); count == 0 {
			return fmt.Errorf("expected metrics not found: %+v", test.statsdClient.GetByPrefix(metrics.MetricEventApproved))
		}

		if count := test.statsdClient.Get(metrics.MetricEventApproved + ":event_type:open"); count == 0 {
			return fmt.Errorf("expected metrics not found: %+v", test.statsdClient.GetByPrefix(metrics.MetricEventApproved))
		}

		return nil
	}, backoff.WithBackOff(backoff.NewConstantBackOff(1*time.Second)), backoff.WithMaxTries(5))
	assert.NoError(t, err)

	if err := waitForOpenProbeEvent(test, func() error {
		fd2, err = openTestFile(test, testFile2, syscall.O_CREAT)
		if err != nil {
			return err
		}
		return syscall.Close(fd2)
	}, testFile2); err == nil {
		t.Fatal("shouldn't get an event")
	}

	if err := waitForOpenProbeEvent(test, func() error {
		fd2, err = openTestFile(test, testFile2, syscall.O_RDONLY)
		if err != nil {
			return err
		}
		return syscall.Close(fd2)
	}, testFile2); err == nil {
		t.Fatal("shouldn't get an event")
	}
}

func TestFilterOpenBasenamePrefixApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	// generate a basename up to the current limit of the agent
	basename := strings.Repeat("a", model.MaxSegmentLength)
	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.path =~ "{{.Root}}/aaaaa*"`,
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule}, withDynamicOpts(dynamicTestOpts{disableBundledRules: true}))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	var fd1, fd2 int
	var testFile1, testFile2 string

	testFile1, _, err = test.Path(basename)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile1)

	if err := waitForOpenProbeEvent(test, func() error {
		fd1, err = openTestFile(test, testFile1, syscall.O_CREAT)
		if err != nil {
			return err
		}
		return syscall.Close(fd1)
	}, testFile1); err != nil {
		t.Fatal(err)
	}

	testFile2, _, err = test.Path("test-oba-2")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile2)

	// stats
	err = retry(t, func() error {
		test.eventMonitor.SendStats()
		defer test.statsdClient.Flush()
		if count := test.statsdClient.Get(metrics.MetricEventApproved + ":approver_type:basename"); count == 0 {
			return fmt.Errorf("expected metrics not found: %+v", test.statsdClient.GetByPrefix(metrics.MetricEventApproved))
		}

		if count := test.statsdClient.Get(metrics.MetricEventApproved + ":event_type:open"); count == 0 {
			return fmt.Errorf("expected metrics not found: %+v", test.statsdClient.GetByPrefix(metrics.MetricEventApproved))
		}

		return nil
	}, backoff.WithBackOff(backoff.NewConstantBackOff(1*time.Second)), backoff.WithMaxTries(5))
	assert.NoError(t, err)

	if err := waitForOpenProbeEvent(test, func() error {
		fd2, err = openTestFile(test, testFile2, syscall.O_CREAT)
		if err != nil {
			return err
		}
		return syscall.Close(fd2)
	}, testFile2); err == nil {
		t.Fatal("shouldn't get an event")
	}
}

func TestFilterOpenBasenameSuffixApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	// longer than the kernel basename buffer, so the suffix is only visible in the full dentry name
	basename := strings.Repeat("a", 64) + ".php"
	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.name =~ "*.php"`,
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule}, withDynamicOpts(dynamicTestOpts{disableBundledRules: true}))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	var fd1, fd2 int
	var testFile1, testFile2 string

	testFile1, _, err = test.Path(basename)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile1)

	if err := waitForOpenProbeEvent(test, func() error {
		fd1, err = openTestFile(test, testFile1, syscall.O_CREAT)
		if err != nil {
			return err
		}
		return syscall.Close(fd1)
	}, testFile1); err != nil {
		t.Fatal(err)
	}

	// stats
	err = retry(t, func() error {
		test.eventMonitor.SendStats()
		defer test.statsdClient.Flush()
		if count := test.statsdClient.Get(metrics.MetricEventApproved + ":approver_type:basename"); count == 0 {
			return fmt.Errorf("expected metrics not found: %+v", test.statsdClient.GetByPrefix(metrics.MetricEventApproved))
		}
		return nil
	}, backoff.WithBackOff(backoff.NewConstantBackOff(1*time.Second)), backoff.WithMaxTries(5))
	assert.NoError(t, err)

	testFile2, _, err = test.Path("test-obs-2.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile2)

	if err := waitForOpenProbeEvent(test, func() error {
		fd2, err = openTestFile(test, testFile2, syscall.O_CREAT)
		if err != nil {
			return err
		}
		return syscall.Close(fd2)
	}, testFile2); err == nil {
		t.Fatal("shouldn't get an event")
	}
}

// TestFilterOpenParentBasenameApprover checks that an open is approved on the basename of the
// parent directory of its file. The pattern isn't anchored at the root: an ancestor approver
// would be preferred.
func TestFilterOpenParentBasenameApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	// generate a basename up to the current limit of the agent
	basename := strings.Repeat("a", model.MaxSegmentLength)
	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.path =~ "*/test/*"`,
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule}, withDynamicOpts(dynamicTestOpts{disableBundledRules: true}))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	var fd1, fd2 int
	var testDir, testFile1, testFile2 string

	testDir, _, err = test.Path("test")
	if err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Dir(testDir), 0777); err != nil {
		t.Fatal(err)
	}

	testFile1, _, err = test.Path("test/" + basename)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile1)

	if err := waitForOpenProbeEvent(test, func() error {
		fd1, err = openTestFile(test, testFile1, syscall.O_CREAT)
		if err != nil {
			return err
		}
		return syscall.Close(fd1)
	}, testFile1); err != nil {
		t.Fatal(err)
	}

	testDir2, _, err := test.Path("test-2")
	if err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Dir(testDir2), 0777); err != nil {
		t.Fatal(err)
	}

	testFile2, _, err = test.Path("test-2/" + basename)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile2)

	// stats
	err = retry(t, func() error {
		test.eventMonitor.SendStats()
		defer test.statsdClient.Flush()
		if count := test.statsdClient.Get(metrics.MetricEventApproved + ":approver_type:basename"); count == 0 {
			return fmt.Errorf("expected metrics not found: %+v", test.statsdClient.GetByPrefix(metrics.MetricEventApproved))
		}

		if count := test.statsdClient.Get(metrics.MetricEventApproved + ":event_type:open"); count == 0 {
			return fmt.Errorf("expected metrics not found: %+v", test.statsdClient.GetByPrefix(metrics.MetricEventApproved))
		}

		return nil
	}, backoff.WithBackOff(backoff.NewConstantBackOff(1*time.Second)), backoff.WithMaxTries(5))
	assert.NoError(t, err)

	if err := waitForOpenProbeEvent(test, func() error {
		fd2, err = openTestFile(test, testFile2, syscall.O_CREAT)
		if err != nil {
			return err
		}
		return syscall.Close(fd2)
	}, testFile2); err == nil {
		t.Fatal("shouldn't get an event")
	}
}

// TestFilterOpenBasenameFlagsApprover checks that an open is approved on the basename of its
// file and its flags together: neither the flags of an open of another file, nor another open
// of the file, are approved.
func TestFilterOpenBasenameFlagsApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.path == "{{.Root}}/test-obfa-1" && open.flags & O_CREAT > 0`,
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule}, withDynamicOpts(dynamicTestOpts{disableBundledRules: true}))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	testFile1, _, err := test.Path("test-obfa-1")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile1)

	testFile2, _, err := test.Path("test-obfa-2")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile2)

	open := func(testFile string, flags int) func() error {
		return func() error {
			fd, err := openTestFile(test, testFile, flags)
			if err != nil {
				return err
			}
			return syscall.Close(fd)
		}
	}

	if err := waitForOpenProbeEvent(test, open(testFile1, syscall.O_CREAT), testFile1); err != nil {
		t.Fatal(err)
	}

	err = retry(t, func() error {
		test.eventMonitor.SendStats()
		defer test.statsdClient.Flush()
		if count := test.statsdClient.Get(metrics.MetricEventApproved + ":approver_type:basename_flags"); count == 0 {
			return fmt.Errorf("expected metrics not found: %+v", test.statsdClient.GetByPrefix(metrics.MetricEventApproved))
		}
		return nil
	}, backoff.WithBackOff(backoff.NewConstantBackOff(1*time.Second)), backoff.WithMaxTries(5))
	assert.NoError(t, err)

	if err := waitForOpenProbeEvent(test, open(testFile1, syscall.O_RDONLY), testFile1); err == nil {
		t.Error("shouldn't get an event: the flags don't match")
	}

	if err := waitForOpenProbeEvent(test, open(testFile2, syscall.O_CREAT), testFile2); err == nil {
		t.Error("shouldn't get an event: the basename doesn't match")
	}
}

// TestFilterOpenBasenameFlagsParentApprover checks that an open whose basename is approved on
// other flags is still approved on the basename of its parent directory.
func TestFilterOpenBasenameFlagsParentApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_rule_flags",
			Expression: `open.file.path == "{{.Root}}/test-obfp/test-obfp-1" && open.flags & O_CREAT > 0`,
		},
		{
			ID:         "test_rule_parent",
			Expression: `open.file.path =~ "{{.Root}}/test-obfp/*"`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs, withDynamicOpts(dynamicTestOpts{disableBundledRules: true}))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	testFile, _, err := test.Path("test-obfp/test-obfp-1")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Dir(testFile))

	// the file is created out of the directory, and moved in: an approved open creating it
	// could be reported late, as if it were the read-only open
	tmpFile, _, err := test.Path("test-obfp-tmp")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tmpFile, nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(testFile), 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpFile, testFile); err != nil {
		t.Fatal(err)
	}

	if err := waitForOpenProbeEvent(test, func() error {
		fd, err := openTestFile(test, testFile, syscall.O_RDONLY)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, testFile); err != nil {
		t.Fatal(err)
	}
}

// TestFilterOpenAncestorApprover checks that an open is approved on a folder of the path of its
// file, deeper than its parent, combined with the flags of the rule.
func TestFilterOpenAncestorApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.path =~ "{{.Root}}/test-oaa/**" && open.flags & O_CREAT > 0`,
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule}, withDynamicOpts(dynamicTestOpts{disableBundledRules: true}))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	dir, _, err := test.Path("test-oaa/a/b")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Dir(filepath.Dir(dir)))
	testFile := filepath.Join(dir, "test-oaa-1")

	open := func(testFile string, flags int) func() error {
		return func() error {
			fd, err := openTestFile(test, testFile, flags)
			if err != nil {
				return err
			}
			return syscall.Close(fd)
		}
	}

	if err := waitForOpenProbeEvent(test, open(testFile, syscall.O_CREAT), testFile); err != nil {
		t.Fatal(err)
	}

	err = retry(t, func() error {
		test.eventMonitor.SendStats()
		defer test.statsdClient.Flush()
		if count := test.statsdClient.Get(metrics.MetricEventApproved + ":approver_type:" + kfilters.AncestorFlagsApproverType); count == 0 {
			return fmt.Errorf("expected metrics not found: %+v", test.statsdClient.GetByPrefix(metrics.MetricEventApproved))
		}
		return nil
	}, backoff.WithBackOff(backoff.NewConstantBackOff(1*time.Second)), backoff.WithMaxTries(5))
	assert.NoError(t, err)

	if err := waitForOpenProbeEvent(test, open(testFile, syscall.O_RDONLY), testFile); err == nil {
		t.Error("shouldn't get an event: the flags don't match")
	}
}

// TestFilterOpenAncestorAfterLongerFolderApprover checks that the name of a folder is looked up
// alone when a deeper folder with a longer name was read before it.
func TestFilterOpenAncestorAfterLongerFolderApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_rule",
			Expression: `open.file.path =~ "{{.Root}}/test-oal/**"`,
		},
		{
			// the folders of the files of the first rule are read down to the depth of this one
			ID:         "test_rule_deeper",
			Expression: `open.file.path =~ "{{.Root}}/test-oal-other/aaa/bbb/ccc/**"`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs, withDynamicOpts(dynamicTestOpts{disableBundledRules: true}))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	dir, _, err := test.Path("test-oal/a-folder-longer-than-test-oal")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Dir(dir))
	testFile := filepath.Join(dir, "test-oal-1")

	if err := waitForOpenProbeEvent(test, func() error {
		fd, err := openTestFile(test, testFile, syscall.O_CREAT)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, testFile); err != nil {
		t.Fatal(err)
	}
}

// TestFilterOpenAncestorBindMountApprover checks that the folders of the path of a file are
// read across a bind mount: below it, the dentries are the ones of the source of the mount.
func TestFilterOpenAncestorBindMountApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.path =~ "{{.Root}}/test-oab/mnt/**"`,
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule}, withDynamicOpts(dynamicTestOpts{disableBundledRules: true}))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	source, _, err := test.Path("test-oab-source/sub")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Dir(source))

	mountPoint, _, err := test.Path("test-oab/mnt")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(mountPoint, 0o755); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(filepath.Dir(mountPoint))

	if err := unix.Mount(filepath.Dir(source), mountPoint, "", unix.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	defer unix.Unmount(mountPoint, unix.MNT_DETACH)

	testFile := filepath.Join(mountPoint, "sub", "test-oab-1")
	open := func() error {
		fd, err := openTestFile(test, testFile, syscall.O_CREAT)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}

	if err := waitForOpenProbeEvent(test, open, testFile); err != nil {
		t.Fatal(err)
	}

	err = retry(t, func() error {
		test.eventMonitor.SendStats()
		defer test.statsdClient.Flush()
		if count := test.statsdClient.Get(metrics.MetricEventApproved + ":approver_type:" + kfilters.AncestorApproverType); count == 0 {
			return fmt.Errorf("expected metrics not found: %+v", test.statsdClient.GetByPrefix(metrics.MetricEventApproved))
		}
		return nil
	}, backoff.WithBackOff(backoff.NewConstantBackOff(1*time.Second)), backoff.WithMaxTries(5))
	assert.NoError(t, err)
}

// TestFilterOpenAncestorOverlayApprover checks that an open of a file of an overlay mounted below
// the root is approved: userspace also matches its path relative to the mount point of the
// overlay, where its folders are at other depths than the ones of the walk.
func TestFilterOpenAncestorOverlayApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.path =~ "/test-oao/**"`,
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule}, withDynamicOpts(dynamicTestOpts{disableBundledRules: true}))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	root, _, err := test.Path("test-oao-overlay")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)

	dirs := map[string]string{}
	for _, name := range []string{"lower", "upper", "work", "merged"} {
		dirs[name] = filepath.Join(root, name)
		if err := os.MkdirAll(dirs[name], 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dirs["lower"], "test-oao"), 0o755); err != nil {
		t.Fatal(err)
	}

	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", dirs["lower"], dirs["upper"], dirs["work"])
	if err := unix.Mount("overlay", dirs["merged"], "overlay", 0, opts); err != nil {
		t.Skipf("overlayfs not available: %v", err)
	}
	defer unix.Unmount(dirs["merged"], unix.MNT_DETACH)

	testFile := filepath.Join(dirs["merged"], "test-oao", "test-oao-1")
	open := func() error {
		fd, err := openTestFile(test, testFile, syscall.O_CREAT)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}

	if err := waitForOpenProbeEvent(test, open, testFile); err != nil {
		t.Fatal(err)
	}

	err = retry(t, func() error {
		test.eventMonitor.SendStats()
		defer test.statsdClient.Flush()
		if count := test.statsdClient.Get(metrics.MetricEventApproved + ":approver_type:" + kfilters.AncestorFallbackApproverType); count == 0 {
			return fmt.Errorf("expected metrics not found: %+v", test.statsdClient.GetByPrefix(metrics.MetricEventApproved))
		}
		return nil
	}, backoff.WithBackOff(backoff.NewConstantBackOff(1*time.Second)), backoff.WithMaxTries(5))
	assert.NoError(t, err)
}

// TestFilterOpenAncestorContainerApprover checks that an open in a container is approved on a
// folder of its path from the root of the container: its root overlay is mounted on the root of
// a hidden rootfs, its path isn't the one of an overlay mounted below the root.
func TestFilterOpenAncestorContainerApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	if testEnvironment == DockerEnvironment {
		t.Skip("Skip test spawning docker containers on docker")
	}

	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.path =~ "/test-oac/**"`,
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule}, withDynamicOpts(dynamicTestOpts{disableBundledRules: true}))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	// fails when the docker binary is missing or its daemon doesn't answer, as on suse_12.5
	dockerWrapper, err := newDockerCmdWrapper(t, test.Root(), test.Root(), "ubuntu", "")
	if err != nil {
		t.Skipf("Skip test where docker is unavailable: %v", err)
	}

	dockerWrapper.Run(t, "root-overlay", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		if out, err := cmdFunc("mkdir", []string{"-p", "/test-oac"}, nil).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}

		test.WaitSignalFromRule(t, func() error {
			return cmdFunc("touch", []string{"/test-oac/test-oac-1"}, nil).Run()
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_rule")
			assertFieldEqual(t, event, "open.file.path", "/test-oac/test-oac-1")
		}, "test_rule")

		err = retry(t, func() error {
			test.eventMonitor.SendStats()
			defer test.statsdClient.Flush()
			if count := test.statsdClient.Get(metrics.MetricEventApproved + ":approver_type:" + kfilters.AncestorApproverType); count == 0 {
				return fmt.Errorf("expected metrics not found: %+v", test.statsdClient.GetByPrefix(metrics.MetricEventApproved))
			}
			return nil
		}, backoff.WithBackOff(backoff.NewConstantBackOff(1*time.Second)), backoff.WithMaxTries(5))
		assert.NoError(t, err)
	})
}

// TestFilterLinkParentBasename checks that the links into the directory of a link rule are
// reported, from either side of the link, when its glob has no usable basename.
func TestFilterLinkParentBasename(t *testing.T) {
	SkipIfNotAvailable(t)

	// one rule per test module: a rule without approvers would put the links in accept mode for the others
	link := func(t *testing.T, expression, source, destination string) {
		rule := &rules.RuleDefinition{ID: "test_rule", Expression: expression}
		test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule}, withDynamicOpts(dynamicTestOpts{disableBundledRules: true}))
		if err != nil {
			t.Fatal(err)
		}
		defer test.CloseTest()

		sourcePath, _, err := test.Path(source)
		if err != nil {
			t.Fatal(err)
		}
		destinationPath, _, err := test.Path(destination)
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range []string{sourcePath, destinationPath} {
			if err := os.MkdirAll(filepath.Dir(file), 0777); err != nil {
				t.Fatal(err)
			}
		}

		if _, _, err := test.Create(source); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(sourcePath)
		defer os.Remove(destinationPath)

		test.WaitSignalFromRule(t, func() error {
			return os.Link(sourcePath, destinationPath)
		}, func(event *model.Event, _ *rules.Rule) {
			assertFieldEqual(t, event, "link.file.path", sourcePath)
			assertFieldEqual(t, event, "link.file.destination.path", destinationPath)
		}, "test_rule")
	}

	t.Run("source", func(t *testing.T) {
		link(t, `link.file.path =~ "{{.Root}}/link-source/*"`, "link-source/source-file", "destination-file")
	})

	t.Run("destination", func(t *testing.T) {
		link(t, `link.file.name == "watched" || link.file.destination.path =~ "{{.Root}}/link-target/*"`, "source-file", "link-target/destination-file")
	})
}

func TestFilterOpenLeafDiscarder(t *testing.T) {
	SkipIfNotAvailable(t)

	// We need to write a rule with no approver on the file path, and that won't match the real opened file (so that
	// a discarder is created).
	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.path =~ "{{.Root}}/*-no-approver-*" && open.flags & (O_CREAT | O_SYNC) > 0`,
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule})
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	var fd int
	var testFile string

	testFile, _, err = test.Path("test-obc-2")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile)

	if err := test.GetEventDiscarder(t, func() error {
		// The policy file inode is likely to be reused by the kernel after deletion. On deletion, the inode discarder will
		// be marked as retained in kernel space and will therefore no longer discard events. By waiting for the discard
		// retention period to expire, we're making sure that a newly created discarder will properly take effect.
		time.Sleep(probe.DiscardRetention)

		fd, err = openTestFile(test, testFile, syscall.O_CREAT|syscall.O_SYNC)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, func(event eval.Event, _ eval.Field, eventType eval.EventType) bool {
		if event == nil || (eventType != "open") {
			return false
		}
		v, _ := event.GetFieldValue("open.file.path")
		return v == testFile
	}); err != nil {
		inode := getInode(t, testFile)
		parentInode := getInode(t, path.Dir(testFile))

		t.Fatalf("event inode: %d, parent inode: %d, error: %v", inode, parentInode, err)
	}

	if err := waitForOpenProbeEvent(test, func() error {
		fd, err = openTestFile(test, testFile, syscall.O_CREAT|syscall.O_SYNC)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, testFile); err == nil {
		t.Fatal("shouldn't get an event")
	}
}

var _ = declareInlineConfig(TestFilterOpenLeafDiscarderWorkloadProfile)

// TestFilterOpenLeafDiscarderWorkloadProfile checks that an open hidden by a leaf discarder (rule without approver)
// is still forwarded to user space, so that the workload profile learns it for each process opening the file.
func TestFilterOpenLeafDiscarderWorkloadProfile(t *testing.T) {
	SkipIfNotAvailable(t)

	// skip test that are about to be run on docker (to avoid trying spawning docker in docker)
	if testEnvironment == DockerEnvironment {
		t.Skip("Skip test spawning docker containers on docker")
	}
	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	checkKernelCompatibility(t, "broken containerd support on Suse 12", func(kv *kernel.Version) bool {
		return kv.IsSuse12Kernel()
	})

	// We need to write a rule with no approver on the file path, and that won't match the real opened file (so that
	// a discarder is created).
	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.filename =~ "/*mp/*-no-approver-*"`,
	}

	// in accept mode, every open of the host goes through the sampler: the opens of the container runtime could
	// exhaust the global open sampling rate before cat opens the discarded file.
	tagger := NewFakeManualTagger()
	opts := workloadProfileTestOpts(t.TempDir(), tagger)
	opts.eventSamplingOpenRateUnlimited = true
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule}, withStaticOpts(opts))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	dockerInstance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, newWorkloadProfileImage(), "v1")

	cmd := dockerInstance.Command("mkdir", []string{"/tmp/test"}, []string{})
	if _, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err)
	}

	testFile := "/tmp/test/test-obc-2"

	if err := test.GetEventDiscarder(t, func() error {
		cmd := dockerInstance.Command("touch", []string{testFile}, []string{})
		if _, err = cmd.CombinedOutput(); err != nil {
			t.Fatal(err)
		}
		return nil
	}, func(event eval.Event, _ eval.Field, _ eval.EventType) bool {
		e := event.(*model.Event)
		if e == nil || e.GetEventType() != model.FileOpenEventType {
			return false
		}
		v, _ := e.GetFieldValue("open.file.path")
		return v == testFile
	}); err != nil {
		t.Fatal(err)
	}

	// the open that created the discarder was learned by the workload profile, under the touch process
	if _, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
		return profileHasFileOpenedBy(p, "touch", filepath.Base(testFile))
	}); err != nil {
		t.Fatalf("the open of touch should be in the workload profile: %v", err)
	}

	// another process opening the discarded file should be learned too, under its own process node. cat runs from a
	// shell ("; true" keeps it from being exec'd in place) so that its parent, and so its sampler key, differs from touch.
	cmd = dockerInstance.Command("sh", []string{"-c", "cat " + testFile + "; true"}, []string{})
	if _, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err)
	}
	if _, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
		return profileHasFileOpenedBy(p, "cat", filepath.Base(testFile))
	}); err != nil {
		t.Fatalf("the open of cat should be in the workload profile despite the discarder: %v", err)
	}
}

var _ = declareInlineConfig(TestFilterOpenNoDiscarderWorkloadProfile)

// TestFilterOpenNoDiscarderWorkloadProfile checks that, with discarders disabled, every open of the file reaches
// user space and is learned by the workload profile for each process opening it.
func TestFilterOpenNoDiscarderWorkloadProfile(t *testing.T) {
	SkipIfNotAvailable(t)

	// skip test that are about to be run on docker (to avoid trying spawning docker in docker)
	if testEnvironment == DockerEnvironment {
		t.Skip("Skip test spawning docker containers on docker")
	}
	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	checkKernelCompatibility(t, "broken containerd support on Suse 12", func(kv *kernel.Version) bool {
		return kv.IsSuse12Kernel()
	})

	// same rule as TestFilterOpenLeafDiscarderWorkloadProfile, without approver on the file path
	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.filename =~ "/*mp/*-no-approver-*"`,
	}

	tagger := NewFakeManualTagger()
	opts := workloadProfileTestOpts(t.TempDir(), tagger)
	opts.disableDiscarders = true
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule}, withStaticOpts(opts))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	dockerInstance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, newWorkloadProfileImage(), "v1")

	cmd := dockerInstance.Command("mkdir", []string{"/tmp/test"}, []string{})
	if _, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err)
	}

	testFile := "/tmp/test/test-obc-2"

	cmd = dockerInstance.Command("touch", []string{testFile}, []string{})
	if _, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err)
	}
	if _, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
		return profileHasFileOpenedBy(p, "touch", filepath.Base(testFile))
	}); err != nil {
		t.Fatalf("the open of touch should be in the workload profile: %v", err)
	}

	// another busybox applet opening the same file should be learned under its own process node
	cmd = dockerInstance.Command("cat", []string{testFile}, []string{})
	if _, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err)
	}
	if _, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
		return profileHasFileOpenedBy(p, "cat", filepath.Base(testFile))
	}); err != nil {
		t.Fatalf("the open of cat should be in the workload profile: %v", err)
	}
}

var _ = declareInlineConfig(TestFilterOpenApproverWorkloadProfile)

// TestFilterOpenApproverWorkloadProfile checks that the opens rejected by the approvers of a rule are forwarded by
// the workload profile sampler, so that each process opening the file is learned by the workload profile.
func TestFilterOpenApproverWorkloadProfile(t *testing.T) {
	SkipIfNotAvailable(t)

	// skip test that are about to be run on docker (to avoid trying spawning docker in docker)
	if testEnvironment == DockerEnvironment {
		t.Skip("Skip test spawning docker containers on docker")
	}
	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	checkKernelCompatibility(t, "broken containerd support on Suse 12", func(kv *kernel.Version) bool {
		return kv.IsSuse12Kernel()
	})

	// a rule with an approver on the file path, that the opened file doesn't match
	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.path == "/tmp/test/test-approved"`,
	}

	// in deny mode, every rejected open of the host goes through the sampler: the opens of the container runtime
	// could exhaust the global open sampling rate before touch and cat open the file.
	tagger := NewFakeManualTagger()
	opts := workloadProfileTestOpts(t.TempDir(), tagger)
	opts.eventSamplingOpenRateUnlimited = true
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule}, withStaticOpts(opts))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	dockerInstance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, newWorkloadProfileImage(), "v1")

	cmd := dockerInstance.Command("mkdir", []string{"/tmp/test"}, []string{})
	if _, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err)
	}

	testFile := "/tmp/test/test-obc-2"

	// The sampler deduplicates the opens on the parent pid, the executable, the comm and the file: run both busybox
	// applets from the same shell so that only their comm differs, whatever the container runtime does on `docker exec`.
	// The trailing builtin keeps the shell from exec'ing cat in place of itself, which would change its parent.
	var lock sync.Mutex
	ppids := make(map[string]any)
	runUntilSentinel(t, test, dockerInstance, func() error {
		cmd := dockerInstance.Command("sh", []string{"-c", "touch " + testFile + " && cat " + testFile + " && true"}, []string{})
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%s: %w", string(out), err)
		}
		return nil
	}, func(event *model.Event) {
		if event.GetEventType() != model.ExecEventType {
			return
		}
		argv0, _ := event.GetFieldValue("exec.argv0")
		if argv0 != "touch" && argv0 != "cat" {
			return
		}
		ppid, _ := event.GetFieldValue("process.ppid")
		lock.Lock()
		ppids[argv0.(string)] = ppid
		lock.Unlock()
	})
	lock.Lock()
	t.Logf("parent pid of touch: %v, parent pid of cat: %v", ppids["touch"], ppids["cat"])
	lock.Unlock()

	if _, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
		return profileHasFileOpenedBy(p, "touch", filepath.Base(testFile))
	}); err != nil {
		t.Fatalf("the open of touch should be in the workload profile: %v", err)
	}

	// another busybox applet opening the same file should be learned under its own process node
	if _, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
		return profileHasFileOpenedBy(p, "cat", filepath.Base(testFile))
	}); err != nil {
		t.Fatalf("the open of cat should be in the workload profile: %v", err)
	}
}

// In deny mode, every rejected open of the host goes through the sampler: the global open sampling rate could be
// exhausted by the opens of the container runtime before the syscall tester runs.
var _ = declare(TestFilterSavedByWorkloadProfileSampler, testOpts{eventSamplingOpenRateUnlimited: true})

// TestFilterSavedByWorkloadProfileSampler checks that an event rejected by the approvers is still forwarded
// to user space when the workload profile sampler samples it, flagged so that the rule engine doesn't evaluate it,
// and that the sampler then drops the same event for the same process.
func TestFilterSavedByWorkloadProfileSampler(t *testing.T) {
	SkipIfNotAvailable(t)

	// skip test that are about to be run on docker (to avoid trying spawning docker in docker)
	if testEnvironment == DockerEnvironment {
		t.Skip("Skip test spawning docker containers on docker")
	}
	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	checkKernelCompatibility(t, "broken containerd support on Suse 12", func(kv *kernel.Version) bool {
		return kv.IsSuse12Kernel()
	})

	// The sampler is only reached in deny mode, when the approvers of the event type reject the event: each rule
	// needs an approver that the sampled event doesn't match.
	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_rule_sampler_open",
			Expression: `open.file.path == "{{.Root}}/test-sampler-approved"`,
		},
		{
			ID:         "test_rule_sampler_bind",
			Expression: `bind.addr.family == AF_INET6`,
		},
		{
			ID:         "test_rule_sampler_connect",
			Expression: `connect.addr.family == AF_INET6`,
		},
	}
	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	dockerInstance, err := test.StartADocker()
	if err != nil {
		t.Fatal(err)
	}
	defer dockerInstance.stop()

	// forwardedEvents runs the syscall tester in the container and returns whether each of its forwarded events
	// that match the filter is flagged as saved by the sampler. The test files are on the host and can be opened
	// by other processes too, which are sampled under their own key.
	forwardedEvents := func(t *testing.T, eventType model.EventType, filter eventKeyValueFilter, args ...string) []bool {
		var (
			lock  sync.Mutex
			saved []bool
		)
		runUntilSentinel(t, test, dockerInstance, func() error {
			cmd := dockerInstance.Command("sh", append([]string{"-c", `"$@" && true`, "--", syscallTester}, args...), []string{})
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("%s: %w", string(out), err)
			}
			return nil
		}, func(event *model.Event) {
			if event.GetEventType() != eventType || event.ProcessContext.FileEvent.PathnameStr != syscallTester {
				return
			}
			if v, _ := event.GetFieldValue(filter.key); v == filter.value {
				lock.Lock()
				saved = append(saved, event.IsSavedByActivityDumps())
				lock.Unlock()
			}
		})
		lock.Lock()
		defer lock.Unlock()
		return saved
	}

	testFile, _, err := test.Path("test-sampler-sampled")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile)

	for _, tc := range []struct {
		name      string
		eventType model.EventType
		filter    eventKeyValueFilter
		// args make the syscall tester emit the event twice from the same process, with the same sample key
		args []string
	}{
		{
			name:      "open",
			eventType: model.FileOpenEventType,
			filter:    eventKeyValueFilter{key: "open.file.path", value: testFile},
			args:      []string{"open", testFile, testFile},
		},
		{
			name:      "bind",
			eventType: model.BindEventType,
			filter:    eventKeyValueFilter{key: "bind.addr.port", value: 4255},
			args:      []string{"bind", "AF_INET", "any", "udp", "4255", ";", "bind", "AF_INET", "any", "udp", "4255"},
		},
		{
			name:      "connect",
			eventType: model.ConnectEventType,
			filter:    eventKeyValueFilter{key: "connect.addr.port", value: 4254},
			args:      []string{"connect", "AF_INET", "any", "udp", "4254", "2"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved := forwardedEvents(t, tc.eventType, tc.filter, tc.args...)
			if assert.Len(t, saved, 1, "the kernel should forward the first %s, and drop the second one", tc.name) {
				assert.True(t, saved[0], "the first %s should be saved by the sampler", tc.name)
			}
		})
	}
}

var _ = declareInlineConfig(TestFilterOpenSampleRefreshWorkloadProfile)

// TestFilterOpenSampleRefreshWorkloadProfile checks that a deduplicated open refreshes the last seen timestamp of the
// file in the workload profile.
func TestFilterOpenSampleRefreshWorkloadProfile(t *testing.T) {
	SkipIfNotAvailable(t)

	// skip test that are about to be run on docker (to avoid trying spawning docker in docker)
	if testEnvironment == DockerEnvironment {
		t.Skip("Skip test spawning docker containers on docker")
	}
	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	checkKernelCompatibility(t, "broken containerd support on Suse 12", func(kv *kernel.Version) bool {
		return kv.IsSuse12Kernel()
	})

	// deny mode: the approver rejects the opened file, so its opens go through the sampler
	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.path == "/tmp/wp-open-approved"`,
	}

	const (
		refreshPeriod = time.Second
		openInterval  = 3 * time.Second
	)

	tagger := NewFakeManualTagger()
	opts := workloadProfileTestOpts(t.TempDir(), tagger)
	opts.securityProfileSampleRefreshPeriod = refreshPeriod
	opts.eventSamplingOpenRateUnlimited = true
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule}, withStaticOpts(opts))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	dockerInstance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, newWorkloadProfileImage(), "v1")

	// the sample cookie is only registered if the profile exists when the first open is inserted
	execType := workloadProfileEventTypeByName(t, "exec")
	execType.trigger(t, dockerInstance, "known")
	if _, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
		return execType.hasNode(p, "known")
	}); err != nil {
		t.Fatal(err)
	}

	// node eviction is disabled so the sample never goes stale: only the refresh of the second open can update the profile
	testFile := "/tmp/wp-open-refresh"
	args := []string{"-c", `"$@" && true`, "--", workloadProfileSyscallTester, "open", testFile, ";", "sleep", strconv.Itoa(int(openInterval.Seconds())), ";", "open", testFile}
	if out, err := dockerInstance.Command("sh", args, []string{}).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v", string(out), err)
	}

	execBasename, fileBasename := filepath.Base(workloadProfileSyscallTester), filepath.Base(testFile)
	p, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
		firstSeen, lastSeen, found := profileFileSeenTimes(p, execBasename, fileBasename, "v1")
		return found && lastSeen.Sub(firstSeen) >= openInterval-refreshPeriod
	})
	if err != nil {
		if p == nil {
			t.Fatal(err)
		}
		firstSeen, lastSeen, found := profileFileSeenTimes(p, execBasename, fileBasename, "v1")
		t.Fatalf("the second open should refresh the last seen timestamp of the file (found: %v, first seen: %s, last seen: %s): %v", found, firstSeen, lastSeen, err)
	}
}

func testFilterOpenParentDiscarder(t *testing.T, parents ...string) {
	// We need to write a rule with no approver on the file path, and that won't match the real opened file (so that
	// a discarder is created). The prefix of the folder is too short for an ancestor approver: the open is approved
	// on a folder of the root of the test.
	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.path =~ "{{.Root}}/no*/*-no-approver-*" && open.flags & (O_CREAT | O_SYNC) > 0`,
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule})
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	var fd int
	var testFile string

	testFile, _, err = test.Path(append(parents, "test-obd-2")...)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile)

	if err := test.GetEventDiscarder(t, func() error {
		// The policy file inode is likely to be reused by the kernel after deletion. On deletion, the inode discarder will
		// be marked as retained in kernel space and will therefore no longer discard events. By waiting for the discard
		// retention period to expire, we're making sure that a newly created discarder will properly take effect.
		time.Sleep(probe.DiscardRetention)

		fd, err = openTestFile(test, testFile, syscall.O_CREAT|syscall.O_SYNC)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, func(event eval.Event, _ eval.Field, eventType eval.EventType) bool {
		if event == nil || (eventType != "open") {
			return false
		}
		v, _ := event.GetFieldValue("open.file.path")
		return v == testFile
	}); err != nil {
		inode := getInode(t, testFile)
		parentInode := getInode(t, path.Dir(testFile))

		t.Fatalf("event inode: %d, parent inode: %d, error: %v", inode, parentInode, err)
	}

	testFile, _, err = test.Path(append(parents, "test-obd-3")...)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile)

	if err := waitForOpenProbeEvent(test, func() error {
		fd, err = openTestFile(test, testFile, syscall.O_CREAT|syscall.O_SYNC)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, testFile); err == nil {
		t.Fatal("shouldn't get an event")
	}
}

func TestFilterOpenParentDiscarder(t *testing.T) {
	SkipIfNotAvailable(t)

	testFilterOpenParentDiscarder(t, "parent")
}

func TestFilterOpenGrandParentDiscarder(t *testing.T) {
	SkipIfNotAvailable(t)

	testFilterOpenParentDiscarder(t, "grandparent", "parent")
}

func runAUIDTest(t *testing.T, test *testModule, goSyscallTester string, eventType model.EventType, field eval.Field, path string, auidOK, auidKO string) {
	var cmdWrapper *dockerCmdWrapper
	cmdWrapper, err := test.StartADocker()
	if err != nil {
		t.Fatal(err)
	}
	defer cmdWrapper.stop()

	// reset stats
	test.statsdClient.Flush()

	if err := waitForProbeEvent(test, func() error {
		args := []string{
			"-login-uid-test",
			"-login-uid-event-type", eventType.String(),
			"-login-uid-path", "/tmp/test-auid",
			"-login-uid-value", auidOK,
		}

		cmd := cmdWrapper.Command(goSyscallTester, args, []string{})
		return cmd.Run()
	}, eventType, eventKeyValueFilter{
		key:   field,
		value: path,
	}); err != nil {
		t.Fatal(err)
	}

	// stats
	err = retry(t, func() error {
		test.eventMonitor.SendStats()
		defer test.statsdClient.Flush()
		if count := test.statsdClient.Get(metrics.MetricEventApproved + ":approver_type:auid"); count == 0 {
			return fmt.Errorf("expected metrics not found: %+v", test.statsdClient.GetByPrefix(metrics.MetricEventApproved))
		}

		if count := test.statsdClient.Get(metrics.MetricEventApproved + ":event_type:" + eventType.String()); count == 0 {
			return fmt.Errorf("expected metrics not found: %+v", test.statsdClient.GetByPrefix(metrics.MetricEventApproved))
		}

		return nil
	}, backoff.WithBackOff(backoff.NewConstantBackOff(1*time.Second)), backoff.WithMaxTries(5))
	assert.NoError(t, err)

	if err := waitForProbeEvent(test, func() error {
		args := []string{
			"-login-uid-test",
			"-login-uid-event-type", eventType.String(),
			"-login-uid-path", "/tmp/test-auid",
			"-login-uid-value", auidKO,
		}

		cmd := cmdWrapper.Command(goSyscallTester, args, []string{})
		return cmd.Run()
	}, eventType, eventKeyValueFilter{
		key:   field,
		value: path,
	}); err == nil {
		t.Fatal("shouldn't get an event")
	}
}

func TestFilterOpenAUIDEqualApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	// skip test that are about to be run on docker (to avoid trying spawning docker in docker)
	if testEnvironment == DockerEnvironment {
		t.Skip("Skip test spawning docker containers on docker")
	}
	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	checkKernelCompatibility(t, "broken containerd support on Suse 12", func(kv *kernel.Version) bool {
		return kv.IsSuse12Kernel()
	})

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_equal_1",
			Expression: `open.file.path =~ "/tm*/*est-a*" && process.auid == 1005`,
		},
		{
			ID:         "test_equal_2",
			Expression: `open.file.path =~ "/tm*/*est-a*" && process.auid == 0`,
		},
		{
			ID:         "test_equal_3",
			Expression: `open.file.path =~ "/tm*/*est-a*" && process.auid == AUDIT_AUID_UNSET`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	goSyscallTester, err := loadSyscallTester(t, test, "syscall_go_tester")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("equal-fixed-value", func(t *testing.T) {
		runAUIDTest(t, test, goSyscallTester, model.FileOpenEventType, "open.file.path", "/tmp/test-auid", "1005", "6000")
	})

	t.Run("equal-zero", func(t *testing.T) {
		runAUIDTest(t, test, goSyscallTester, model.FileOpenEventType, "open.file.path", "/tmp/test-auid", "0", "6000")
	})

	t.Run("equal-unset", func(t *testing.T) {
		runAUIDTest(t, test, goSyscallTester, model.FileOpenEventType, "open.file.path", "/tmp/test-auid", "-1", "6000")
	})
}

func TestFilterOpenAUIDLesserApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	// skip test that are about to be run on docker (to avoid trying spawning docker in docker)
	if testEnvironment == DockerEnvironment {
		t.Skip("Skip test spawning docker containers on docker")
	}
	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	checkKernelCompatibility(t, "broken containerd support on Suse 12", func(kv *kernel.Version) bool {
		return kv.IsSuse12Kernel()
	})

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_range_lesser",
			Expression: `open.file.path =~ "/tm*/*est-a*" && process.auid < 500`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	goSyscallTester, err := loadSyscallTester(t, test, "syscall_go_tester")
	if err != nil {
		t.Fatal(err)
	}

	runAUIDTest(t, test, goSyscallTester, model.FileOpenEventType, "open.file.path", "/tmp/test-auid", "450", "605")
}

func TestFilterOpenAUIDGreaterApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	// skip test that are about to be run on docker (to avoid trying spawning docker in docker)
	if testEnvironment == DockerEnvironment {
		t.Skip("Skip test spawning docker containers on docker")
	}
	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	checkKernelCompatibility(t, "broken containerd support on Suse 12", func(kv *kernel.Version) bool {
		return kv.IsSuse12Kernel()
	})

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_range_greater",
			Expression: `open.file.path =~ "/tm*/*est-a*" && process.auid > 1000`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	goSyscallTester, err := loadSyscallTester(t, test, "syscall_go_tester")
	if err != nil {
		t.Fatal(err)
	}

	runAUIDTest(t, test, goSyscallTester, model.FileOpenEventType, "open.file.path", "/tmp/test-auid", "1500", "605")
}

func TestFilterOpenAUIDNotEqualUnsetApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	// skip test that are about to be run on docker (to avoid trying spawning docker in docker)
	if testEnvironment == DockerEnvironment {
		t.Skip("Skip test spawning docker containers on docker")
	}
	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	checkKernelCompatibility(t, "broken containerd support on Suse 12", func(kv *kernel.Version) bool {
		return kv.IsSuse12Kernel()
	})

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_equal_4",
			Expression: `open.file.path =~ "/tm*/*est-a*" && process.auid != AUDIT_AUID_UNSET`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	goSyscallTester, err := loadSyscallTester(t, test, "syscall_go_tester")
	if err != nil {
		t.Fatal(err)
	}

	runAUIDTest(t, test, goSyscallTester, model.FileOpenEventType, "open.file.path", "/tmp/test-auid", "6000", "-1")
}

func TestFilterUnlinkAUIDEqualApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	// skip test that are about to be run on docker (to avoid trying spawning docker in docker)
	if testEnvironment == DockerEnvironment {
		t.Skip("Skip test spawning docker containers on docker")
	}
	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	checkKernelCompatibility(t, "broken containerd support on Suse 12", func(kv *kernel.Version) bool {
		return kv.IsSuse12Kernel()
	})

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_equal_1",
			Expression: `unlink.file.path =~ "/tm*/*est-a*" && process.auid == 1009`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	goSyscallTester, err := loadSyscallTester(t, test, "syscall_go_tester")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("equal-fixed-value", func(t *testing.T) {
		runAUIDTest(t, test, goSyscallTester, model.FileUnlinkEventType, "unlink.file.path", "/tmp/test-auid", "1009", "6000")
	})
}

// TestFilterOpenAUIDDiscarderApproverOnly checks that the auid discarders don't drop the events
// of a rule approved on its auid only.
func TestFilterOpenAUIDDiscarderApproverOnly(t *testing.T) {
	SkipIfNotAvailable(t)

	// skip test that are about to be run on docker (to avoid trying spawning docker in docker)
	if testEnvironment == DockerEnvironment {
		t.Skip("Skip test spawning docker containers on docker")
	}
	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	checkKernelCompatibility(t, "broken containerd support on Suse 12", func(kv *kernel.Version) bool {
		return kv.IsSuse12Kernel()
	})

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_rule_auid",
			Expression: `open.file.path != "/tmp/test-auid-sample" && process.auid == 1009`,
		},
		{
			ID:         "test_rule_sample",
			Expression: `(open.file.path == "/tmp/test-auid-sample" || open.flags & O_WRONLY > 0) && process.auid != 1009`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs, withDynamicOpts(dynamicTestOpts{disableBundledRules: true}))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	goSyscallTester, err := loadSyscallTester(t, test, "syscall_go_tester")
	if err != nil {
		t.Fatal(err)
	}

	cmdWrapper, err := test.StartADocker()
	if err != nil {
		t.Fatal(err)
	}
	defer cmdWrapper.stop()

	open := func(path string) error {
		args := []string{
			"-login-uid-test",
			"-login-uid-event-type", "open",
			"-login-uid-path", path,
			"-login-uid-value", "1009",
		}
		return cmdWrapper.Command(goSyscallTester, args, []string{}).Run()
	}

	// an open matching no rule, the auid discarders of its auid being discovered on it
	if err := waitForOpenProbeEvent(test, func() error {
		return open("/tmp/test-auid-sample")
	}, "/tmp/test-auid-sample"); err != nil {
		t.Fatal(err)
	}

	test.WaitSignalFromRule(t, func() error {
		return open("/tmp/test-auid-other")
	}, func(event *model.Event, _ *rules.Rule) {
		assertFieldEqual(t, event, "open.file.path", "/tmp/test-auid-other")
	}, "test_rule_auid")
}

func TestFilterDiscarderMask(t *testing.T) {
	SkipIfNotAvailable(t)

	// use the same basename to have the basename approver letting pass both open and utimes event
	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_mask_open_rule",
			Expression: `open.file.path == "{{.Root}}/test-mask"`,
		},
		{
			ID:         "test_mask_utimes_rule",
			Expression: `utimes.file.path == "{{.Root}}/do_not_match/test-mask"`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	t.Run("mask", ifSyscallSupported("SYS_UTIME", func(t *testing.T, syscallNB uintptr) {
		var testFile string
		var testFilePtr unsafe.Pointer

		defer os.Remove(testFile)

		// not check that we still have the open allowed
		test.WaitSignalFromRule(t, func() error {
			// The policy file inode is likely to be reused by the kernel after deletion. On deletion, the inode discarder will
			// be marked as retained in kernel space and will therefore no longer discard events. By waiting for the discard
			// retention period to expire, we're making sure that a newly created discarder will properly take effect.
			time.Sleep(probe.DiscardRetention)

			testFile, testFilePtr, err = test.CreateWithOptions("test-mask", 98, 99, 0o447)
			return err
		}, func(_ *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_mask_open_rule")
		}, "test_mask_open_rule")

		utimbuf := &syscall.Utimbuf{
			Actime:  123,
			Modtime: 456,
		}

		if _, _, errno := syscall.Syscall(syscallNB, uintptr(testFilePtr), uintptr(unsafe.Pointer(utimbuf)), 0); errno != 0 {
			t.Fatal(error(errno))
		}
		if err := waitForProbeEvent(test, nil, model.FileUtimesEventType, eventKeyValueFilter{
			key:   "utimes.file.path",
			value: testFile,
		}); err != nil {
			t.Fatal("should get a utimes event")
		}

		// wait a bit and ensure utimes event has been discarded
		time.Sleep(2 * time.Second)

		if _, _, errno := syscall.Syscall(syscallNB, uintptr(testFilePtr), uintptr(unsafe.Pointer(utimbuf)), 0); errno != 0 {
			t.Fatal(error(errno))
		}
		if err := waitForProbeEvent(test, nil, model.FileUtimesEventType, eventKeyValueFilter{
			key:   "utimes.file.path",
			value: testFile,
		}); err == nil {
			t.Fatal("shouldn't get a utimes event")
		}

		// now check that we still have the open allowed
		test.WaitSignalFromRule(t, func() error {
			f, err := os.OpenFile(testFile, os.O_CREATE, 0)
			if err != nil {
				return err
			}
			return f.Close()
		}, func(_ *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_mask_open_rule")
		}, "test_mask_open_rule")
	}))
}

func TestFilterRenameFileDiscarder(t *testing.T) {
	SkipIfNotAvailable(t)

	// We need to write a rule with no approver on the file path, and that won't match the real opened file (so that
	// a discarder is created).
	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.path =~ "{{.Root}}/a*/test"`,
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule})
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	var fd int
	var testFile string

	testFile, _, err = test.Path("b123/test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile)

	if err := test.GetEventDiscarder(t, func() error {
		// The policy file inode is likely to be reused by the kernel after deletion. On deletion, the inode discarder will
		// be marked as retained in kernel space and will therefore no longer discard events. By waiting for the discard
		// retention period to expire, we're making sure that a newly created discarder will properly take effect.
		time.Sleep(probe.DiscardRetention)

		fd, err = openTestFile(test, testFile, syscall.O_CREAT|syscall.O_SYNC)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, func(event eval.Event, _ eval.Field, eventType eval.EventType) bool {
		if event == nil || (eventType != "open") {
			return false
		}
		v, _ := event.GetFieldValue("open.file.path")
		return v == testFile
	}); err != nil {
		inode := getInode(t, testFile)
		parentInode := getInode(t, path.Dir(testFile))

		t.Fatalf("event inode: %d, parent inode: %d, error: %v", inode, parentInode, err)
	}

	if err := waitForOpenProbeEvent(test, func() error {
		fd, err = openTestFile(test, testFile, syscall.O_CREAT|syscall.O_SYNC)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, testFile); err == nil {
		t.Fatal("shouldn't get an event")
	}

	// rename the parent folder so that the discarder inode remains the same but now the rule should match
	newFile, _, err := test.Path("a123/test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(newFile)

	if err := os.MkdirAll(filepath.Dir(newFile), 0777); err != nil {
		t.Fatal(err)
	}

	// the next event on the file should now match the rule thus we should get an event, the inode should not anymore be discarded
	if err := os.Rename(testFile, newFile); err != nil {
		t.Fatal(err)
	}

	if err := waitForOpenProbeEvent(test, func() error {
		fd, err = openTestFile(test, newFile, syscall.O_CREAT|syscall.O_SYNC)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, newFile); err != nil {
		t.Fatal("should get an event")
	}
}

func TestFilterRenameFolderDiscarder(t *testing.T) {
	SkipIfNotAvailable(t)

	// We need to write a rule with no approver on the file path, and that won't match the real opened file (so that
	// a discarder is created).
	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.path =~ "{{.Root}}/a*/test"`,
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule})
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	var fd int
	var testFile string

	testFile, _, err = test.Path("b123/test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile)

	if err := test.GetEventDiscarder(t, func() error {
		// The policy file inode is likely to be reused by the kernel after deletion. On deletion, the inode discarder will
		// be marked as retained in kernel space and will therefore no longer discard events. By waiting for the discard
		// retention period to expire, we're making sure that a newly created discarder will properly take effect.
		time.Sleep(probe.DiscardRetention)

		fd, err = openTestFile(test, testFile, syscall.O_CREAT|syscall.O_SYNC)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, func(event eval.Event, _ eval.Field, eventType eval.EventType) bool {
		if event == nil || (eventType != "open") {
			return false
		}
		v, _ := event.GetFieldValue("open.file.path")
		return v == testFile
	}); err != nil {
		inode := getInode(t, testFile)
		parentInode := getInode(t, path.Dir(testFile))

		t.Fatalf("event inode: %d, parent inode: %d, error: %v", inode, parentInode, err)
	}

	if err := waitForOpenProbeEvent(test, func() error {
		fd, err = openTestFile(test, testFile, syscall.O_CREAT|syscall.O_SYNC)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, testFile); err == nil {
		t.Fatal("shouldn't get an event")
	}

	// rename the parent folder so that the discarder inode remains the same but now the rule should match
	newFile, _, err := test.Path("a123/test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(newFile)

	// the next event on the file should now match the rule thus we should get an event, the inode should not anymore be discarded
	if err := os.Rename(filepath.Dir(testFile), filepath.Dir(newFile)); err != nil {
		t.Fatal(err)
	}

	if err := waitForOpenProbeEvent(test, func() error {
		fd, err = openTestFile(test, newFile, syscall.O_CREAT|syscall.O_SYNC)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, newFile); err != nil {
		t.Fatal("should get an event")
	}
}

func TestFilterOpenFlagsApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.flags & (O_SYNC | O_NOCTTY) > 0`,
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule})
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	var fd int
	var testFile string

	testFile, _, err = test.Path("test-ofa-1")
	if err != nil {
		t.Fatal(err)
	}

	defer os.Remove(testFile)

	if err := waitForOpenProbeEvent(test, func() error {
		fd, err = openTestFile(test, testFile, syscall.O_CREAT|syscall.O_NOCTTY)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, testFile); err != nil {
		t.Fatal(err)
	}

	// stats
	err = retry(t, func() error {
		test.eventMonitor.SendStats()
		defer test.statsdClient.Flush()
		if count := test.statsdClient.Get(metrics.MetricEventApproved + ":approver_type:flag"); count == 0 {
			return fmt.Errorf("expected metrics not found: %+v", test.statsdClient.GetByPrefix(metrics.MetricEventApproved))
		}

		if count := test.statsdClient.Get(metrics.MetricEventApproved + ":event_type:open"); count == 0 {
			return fmt.Errorf("expected metrics not found: %+v", test.statsdClient.GetByPrefix(metrics.MetricEventApproved))
		}

		return nil
	}, backoff.WithBackOff(backoff.NewConstantBackOff(1*time.Second)), backoff.WithMaxTries(5))
	assert.NoError(t, err)

	if err := waitForOpenProbeEvent(test, func() error {
		fd, err = openTestFile(test, testFile, syscall.O_SYNC)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, testFile); err != nil {
		t.Fatal(err)
	}

	err = retry(t, func() error {
		test.eventMonitor.SendStats()
		defer test.statsdClient.Flush()
		if count := test.statsdClient.Get(metrics.MetricEventApproved + ":approver_type:flag"); count == 0 {
			return fmt.Errorf("expected metrics not found: %+v", test.statsdClient.GetByPrefix(metrics.MetricEventApproved))
		}

		if count := test.statsdClient.Get(metrics.MetricEventApproved + ":event_type:open"); count == 0 {
			return fmt.Errorf("expected metrics not found: %+v", test.statsdClient.GetByPrefix(metrics.MetricEventApproved))
		}

		return nil
	}, backoff.WithBackOff(backoff.NewConstantBackOff(1*time.Second)), backoff.WithMaxTries(5))
	assert.NoError(t, err)

	if err := waitForOpenProbeEvent(test, func() error {
		fd, err = openTestFile(test, testFile, syscall.O_RDONLY)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, testFile); err == nil {
		t.Fatal("shouldn't get an event")
	}
}

func TestFilterOpenRdOnlyApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `(open.flags & O_ACCMODE) == O_RDONLY`,
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule})
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	const testFile = "/dev/null"

	// test that O_RDONLY event is approved
	if err := waitForProbeEvent(test, func() error {
		fd, err := openTestFile(test, testFile, syscall.O_RDONLY)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, model.FileOpenEventType, []eventKeyValueFilter{
		{key: "open.file.path", value: testFile},
		{key: "process.comm", value: "testsuite"},
	}...); err != nil {
		t.Error(err)
	}

	// test that O_RDONLY and O_CLOEXEC event is also approved
	if err := waitForProbeEvent(test, func() error {
		fd, err := openTestFile(test, testFile, syscall.O_RDONLY|syscall.O_CLOEXEC)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, model.FileOpenEventType, []eventKeyValueFilter{
		{key: "open.file.path", value: testFile},
		{key: "process.comm", value: "testsuite"},
	}...); err != nil {
		t.Error(err)
	}

	// test that O_RDWR event isn't approved
	if err := waitForProbeEvent(test, func() error {
		fd, err := openTestFile(test, testFile, syscall.O_RDWR)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, model.FileOpenEventType, []eventKeyValueFilter{
		{key: "open.file.path", value: testFile},
		{key: "process.comm", value: "testsuite"},
	}...); err == nil {
		t.Error("shouldn't get an event")
	}
}

func TestFilterInUpperLayerApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	checkKernelCompatibility(t, "broken containerd support on Suse 12", func(kv *kernel.Version) bool {
		return kv.IsSuse12Kernel()
	})

	checkDockerCompatibility(t, "this test requires docker to use overlayfs", func(docker *dockerInfo) bool {
		return docker.Info["Storage Driver"] != "overlay2"
	})

	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.in_upper_layer`,
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule})
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	wrapper, err := newDockerCmdWrapper(t, test.Root(), test.Root(), "busybox", "")
	if err != nil {
		t.Fatalf("failed to start docker wrapper: %v", err)
	}

	wrapper.Run(t, "cat", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		if err := waitForOpenProbeEvent(test, func() error {
			cmd := cmdFunc("/bin/cat", []string{"/etc/nsswitch.conf"}, nil)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("%s: %w", out, err)
			}
			return nil
		}, "/etc/nsswitch.conf"); err == nil {
			t.Fatal("shouldn't get an event")
		}
	})

	test.statsdClient.Flush()

	wrapper.Run(t, "truncate", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		if err := waitForOpenProbeEvent(test, func() error {
			cmd := cmdFunc("/bin/truncate", []string{"-s", "0", "/etc/nsswitch.conf"}, nil)
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("%s: %w", out, err)
			}
			return nil
		}, "/etc/nsswitch.conf"); err != nil {
			t.Fatal(err)
		}
	})

	test.sendStats()
	defer test.statsdClient.Flush()

	if count := test.statsdClient.Get(metrics.MetricEventApproved + ":approver_type:in_upper_layer"); count == 0 {
		t.Errorf("expected metrics not found: %+v", test.statsdClient.GetByPrefix(metrics.MetricEventApproved))
	}
}

func TestFilterDiscarderRetention(t *testing.T) {
	SkipIfNotAvailable(t)

	// We need to write a rule with no approver on the file path, and that won't match the real opened file (so that
	// a discarder is created). The prefix of the folder is too short for an ancestor approver: the open is approved
	// on a folder of the root of the test.
	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.path =~ "{{.Root}}/pa*/*-no-approver-*" && open.flags & (O_CREAT | O_SYNC) > 0`,
	}

	testDrive, err := newTestDrive(t, "xfs", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	defer testDrive.Close()

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule}, withDynamicOpts(dynamicTestOpts{testDir: testDrive.Root()}))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	var fd int
	var testFile string

	testFile, _, err = test.Path("to_be_discarded/test-obc-2")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile)

	if err := test.GetEventDiscarder(t, func() error {
		// The policy file inode is likely to be reused by the kernel after deletion. On deletion, the inode discarder will
		// be marked as retained in kernel space and will therefore no longer discard events. By waiting for the discard
		// retention period to expire, we're making sure that a newly created discarder will properly take effect.
		time.Sleep(probe.DiscardRetention)

		fd, err = openTestFile(test, testFile, syscall.O_CREAT|syscall.O_SYNC)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, func(event eval.Event, _ eval.Field, _ eval.EventType) bool {
		e := event.(*model.Event)
		if e == nil || e.GetEventType() != model.FileOpenEventType {
			return false
		}

		v, _ := e.GetFieldValue("open.file.path")
		return v == testFile
	}); err != nil {
		inode := getInode(t, testFile)
		parentInode := getInode(t, path.Dir(testFile))

		t.Fatalf("event inode: %d, parent inode: %d, error: %v", inode, parentInode, err)
	}

	if err := waitForOpenProbeEvent(test, func() error {
		fd, err = openTestFile(test, testFile, syscall.O_CREAT|syscall.O_SYNC)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, testFile); err == nil {
		t.Fatal("shouldn't get an event")
	}

	// check the retention, we should have event during the retention period
	var discarded bool

	start := time.Now()
	end := start.Add(20 * time.Second)

	newFile, _, err := test.Path("test-obc-renamed")
	if err != nil {
		t.Fatal(err)
	}

	// rename to generate an invalidation of the discarder in kernel marking it as retained
	if err := os.Rename(testFile, newFile); err != nil {
		t.Fatal(err)
	}

	for time.Now().Before(end) {
		if err := waitForOpenProbeEvent(test, func() error {
			fd, err = openTestFile(test, newFile, syscall.O_CREAT|syscall.O_SYNC)
			if err != nil {
				return err
			}
			return syscall.Close(fd)
		}, newFile); err != nil {
			discarded = true
			break
		}
	}

	if !discarded {
		t.Fatal("should be discarded")
	}

	if diff := time.Since(start); uint64(diff) < uint64(probe.DiscardRetention)-uint64(time.Second) {
		t.Fatalf("discarder retention (%s) not reached: %s", time.Duration(uint64(probe.DiscardRetention)-uint64(time.Second)), diff)
	}
}

func TestFilterBpfCmd(t *testing.T) {
	SkipIfNotAvailable(t)

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	rule := &rules.RuleDefinition{
		ID:         "test_bpf_map_create",
		Expression: fmt.Sprintf(`bpf.cmd == BPF_MAP_CREATE && process.file.name == "%s"`, path.Base(executable)),
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule})
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	var m *ebpf.Map
	defer func() {
		if m != nil {
			m.Close()
		}
	}()

	test.WaitSignalFromRule(t, func() error {
		m, err = ebpf.NewMap(&ebpf.MapSpec{Name: "test_bpf_map", Type: ebpf.Array, KeySize: 4, ValueSize: 4, MaxEntries: 1})
		if err != nil {
			return err
		}
		return nil
	}, func(_ *model.Event, rule *rules.Rule) {
		assertTriggeredRule(t, rule, "test_bpf_map_create")
	}, "test_bpf_map_create")

	err = test.GetProbeEvent(func() error {
		if m.Update(uint32(0), uint32(1), ebpf.UpdateAny) != nil {
			return err
		}
		return nil
	}, func(event *model.Event) bool {
		cmdIntf, err := event.GetFieldValue("bpf.cmd")
		if !assert.NoError(t, err) {
			return false
		}
		cmdInt, ok := cmdIntf.(int)
		if !assert.True(t, ok) {
			return false
		}
		cmd := model.BPFCmd(uint64(cmdInt))
		return !assert.Equal(t, model.BpfMapCreateCmd, cmd, "should not get a bpf event with cmd other than BPF_MAP_CREATE")
	}, 1*time.Second, model.BPFEventType)
	if err != nil {
		if otherErr, ok := err.(ErrTimeout); !ok {
			t.Fatal(otherErr)
		}
	}
}

var _ = declare(TestFilterRuntimeDiscarded, testOpts{discardRuntime: true})

func TestFilterRuntimeDiscarded(t *testing.T) {
	SkipIfNotAvailable(t)

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_open",
			Expression: `open.file.path == "{{.Root}}/no-event"`,
		},
		{
			ID:         "test_unlink",
			Expression: `unlink.file.path == "{{.Root}}/no-event"`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	testFile, _, err := test.Path("no-event")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile)

	// test that we don't receive event from the kernel
	if err := waitForOpenProbeEvent(test, func() error {
		fd, err := openTestFile(test, testFile, syscall.O_CREAT)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, testFile); err == nil {
		t.Fatal("shouldn't get an event")
	}

	// unlink aren't discarded kernel side (inode invalidation) but should be discarded before the rule evaluation
	err = test.GetSignal(t, func() error {
		return os.Remove(testFile)
	}, func(_ *model.Event, _ *rules.Rule) {
		t.Errorf("shouldn't get an event")
	})

	if err == nil {
		t.Errorf("shouldn't get an event")
	}
}

func TestFilterConnectAddrFamily(t *testing.T) {
	SkipIfNotAvailable(t)

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_connect",
			Expression: `connect.addr.port == 4241`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	socketPath, _, err := test.Path("test-afunix.sock")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(socketPath)

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	go listener.Accept()

	err = test.GetProbeEvent(func() error {
		return runSyscallTesterFunc(
			context.Background(),
			t,
			syscallTester,
			"connect",
			"AF_UNIX",
			socketPath,
			"tcp",
			"4241",
		)
	}, func(event *model.Event) bool {
		addressFamilyIntf, err := event.GetFieldValue("connect.addr.family")
		if !assert.NoError(t, err) {
			return false
		}
		addressFamily, ok := addressFamilyIntf.(int)
		if !assert.True(t, ok) {
			return false
		}
		assert.Containsf(t, []int{unix.AF_INET, unix.AF_INET6}, addressFamily, "should not get a connect event with address family other than AF_INET or AF_INET6")
		return false
	}, 2*time.Second, model.ConnectEventType)
	if err != nil {
		if _, ok := err.(ErrTimeout); !ok {
			t.Fatal(err)
		}
	}
}

func TestFilterBindAddrFamily(t *testing.T) {
	SkipIfNotAvailable(t)

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_bind",
			Expression: `bind.addr.port == 4241`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	err = test.GetProbeEvent(func() error {
		return runSyscallTesterFunc(
			context.Background(),
			t,
			syscallTester,
			"bind",
			"AF_UNIX",
		)
	}, func(event *model.Event) bool {
		addressFamilyIntf, err := event.GetFieldValue("bind.addr.family")
		if !assert.NoError(t, err) {
			return false
		}
		addressFamily, ok := addressFamilyIntf.(int)
		if !assert.True(t, ok) {
			return false
		}
		assert.Containsf(t, []int{unix.AF_INET, unix.AF_INET6}, addressFamily, "should not get a bind event with address family other than AF_INET or AF_INET6")
		return false
	}, 2*time.Second, model.BindEventType)
	if err != nil {
		if _, ok := err.(ErrTimeout); !ok {
			t.Fatal(err)
		}
	}
}

func TestAuidDiscarder(t *testing.T) {
	SkipIfNotAvailable(t)

	// Rule that does not match (auid == 424242 is very unlikely)
	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_rule_auid_discarder",
			Expression: `open.file.path == "{{.Root}}/auid_discarder_test" && process.auid == 424242`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	testFile, _, err := test.Path("auid_discarder_test")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile)

	// 1. send first event not matching the rule to create a discarder.
	// it's expected that we receive the event
	err = test.GetProbeEvent(func() error {
		fd, err := openTestFile(test, testFile, syscall.O_CREAT|syscall.O_RDONLY)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, func(event *model.Event) bool {
		if event.GetEventType() != model.FileOpenEventType {
			return false
		}
		v, _ := event.GetFieldValue("open.file.path")
		return v == testFile
	}, 3*time.Second, model.FileOpenEventType)

	if err != nil {
		t.Fatal("Failed to get the first open event for auid discarder")
	}

	// 2. Re-open testFile : event should be discarded now
	err = test.GetProbeEvent(func() error {
		fd, err := openTestFile(test, testFile, syscall.O_RDONLY)
		if err != nil {
			return err
		}
		return syscall.Close(fd)
	}, func(event *model.Event) bool {
		if event.GetEventType() != model.FileOpenEventType {
			return false
		}
		v, _ := event.GetFieldValue("open.file.path")
		return v == testFile
	}, 3*time.Second, model.FileOpenEventType)
	assert.Error(t, err, "Event should have been discarded by auid discarder")
}
