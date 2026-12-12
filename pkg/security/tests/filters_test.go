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
	"sync/atomic"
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

func TestFilterOpenExtensionApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	// without the leading dot, which the rule comparison adds
	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.extension == "yaml"`,
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{rule}, withDynamicOpts(dynamicTestOpts{disableBundledRules: true}))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	var fd1, fd2 int
	var testFile1, testFile2 string

	testFile1, _, err = test.Path("test-oea-1.yaml")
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

	testFile2, _, err = test.Path("test-oea-2.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile2)

	err = waitForOpenProbeEvent(test, func() error {
		fd2, err = openTestFile(test, testFile2, syscall.O_CREAT)
		if err != nil {
			return err
		}
		return syscall.Close(fd2)
	}, testFile2)
	if _, ok := err.(ErrTimeout); !ok {
		t.Fatalf("shouldn't get an event: %v", err)
	}
}

func TestFilterOpenParentBasenameApprover(t *testing.T) {
	SkipIfNotAvailable(t)

	// generate a basename up to the current limit of the agent
	basename := strings.Repeat("a", model.MaxSegmentLength)
	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.path =~ "{{.Root}}/test/*"`,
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
			Expression: `bind.addr.port == 4241`,
		},
		{
			ID:         "test_rule_sampler_connect",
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
	// a discarder is created).
	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.path =~ "{{.Root}}/no-parent-*/*-no-approver-*" && open.flags & (O_CREAT | O_SYNC) > 0`,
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

func testFilterDiscarderApplied(t *testing.T, test *testModule, eventType model.EventType, testFile string, action func() error) {
	pathField := eventType.String() + ".file.path"

	if err := test.GetEventDiscarder(t, action, func(event eval.Event, _ eval.Field, discarderEventType eval.EventType) bool {
		if event == nil || discarderEventType != eventType.String() {
			return false
		}
		v, _ := event.GetFieldValue(pathField)
		return v == testFile
	}); err != nil {
		t.Fatal(err)
	}

	// a reused inode ignores new discarders for probe.DiscardRetention after an unlink, and user space pushes them again on each event
	assert.Eventually(t, func() bool {
		_, discarded := waitForProbeEvent(test, action, eventType, eventKeyValueFilter{key: pathField, value: testFile}).(ErrTimeout)
		return discarded
	}, probe.DiscardRetention+2*getEventTimeout, time.Second, "shouldn't get an event")
}

// TestFilterDiscarderBeforeApproval checks that the kernel applies the discarders of the event types whose path is
// resolved before their approvers run, or that have no approver.
func TestFilterDiscarderBeforeApproval(t *testing.T) {
	SkipIfNotAvailable(t)

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_rule_setxattr",
			Expression: `setxattr.file.path == "{{.Root}}/test-dba-match"`,
		},
		{
			ID:         "test_rule_removexattr",
			Expression: `removexattr.file.path == "{{.Root}}/test-dba-match"`,
		},
		{
			// neither a basename nor a parent basename approver, so that the events below reach user space through the flags approvers
			ID:         "test_rule_mmap",
			Expression: `mmap.file.path =~ "/**/*-no-approver-*" && mmap.flags & MAP_POPULATE > 0`,
		},
		{
			ID:         "test_rule_splice",
			Expression: `splice.file.path =~ "/**/*-no-approver-*" && splice.pipe_entry_flag & PIPE_BUF_FLAG_CAN_MERGE > 0`,
		},
	}

	// tmpfs only supports user xattrs on recent kernels
	testDrive, err := newTestDrive(t, "xfs", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	defer testDrive.Close()

	test, err := newTestModule(t, nil, ruleDefs, withDynamicOpts(dynamicTestOpts{testDir: testDrive.Root(), disableBundledRules: true}))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	// files are kept until the drive is released, so that no inode gets reused, and retained, during the test
	createTestFile := func(t *testing.T, name string, content []byte) string {
		testFile, _, err := test.Path(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(testFile, content, 0600); err != nil {
			t.Fatal(err)
		}
		return testFile
	}

	t.Run("setxattr", func(t *testing.T) {
		testFile := createTestFile(t, "test-dba-setxattr", nil)

		testFilterDiscarderApplied(t, test, model.FileSetXAttrEventType, testFile, func() error {
			return unix.Setxattr(testFile, "user.test_xattr", []byte("value"), 0)
		})
	})

	t.Run("removexattr", func(t *testing.T) {
		testFile := createTestFile(t, "test-dba-removexattr", nil)

		testFilterDiscarderApplied(t, test, model.FileRemoveXAttrEventType, testFile, func() error {
			if err := unix.Setxattr(testFile, "user.test_xattr", []byte("value"), 0); err != nil {
				return err
			}
			return unix.Removexattr(testFile, "user.test_xattr")
		})
	})

	t.Run("mmap", func(t *testing.T) {
		testFile := createTestFile(t, "test-dba-mmap", make([]byte, os.Getpagesize()))

		testFilterDiscarderApplied(t, test, model.MMapEventType, testFile, func() error {
			f, err := os.Open(testFile)
			if err != nil {
				return err
			}
			defer f.Close()

			data, err := unix.Mmap(int(f.Fd()), 0, os.Getpagesize(), unix.PROT_READ, unix.MAP_SHARED|unix.MAP_POPULATE)
			if err != nil {
				return err
			}
			return unix.Munmap(data)
		})
	})

	t.Run("splice", func(t *testing.T) {
		checkKernelCompatibility(t, "PIPE_BUF_FLAG_CAN_MERGE needs Linux 5.8", func(kv *kernel.Version) bool {
			return kv.Code < kernel.Kernel5_8
		})

		testFile := createTestFile(t, "test-dba-splice", []byte("splice me\n"))

		testFilterDiscarderApplied(t, test, model.SpliceEventType, testFile, func() error {
			fd, err := unix.Open(testFile, unix.O_RDONLY, 0)
			if err != nil {
				return err
			}
			defer unix.Close(fd)

			var p [2]int
			if err := unix.Pipe(p[:]); err != nil {
				return err
			}
			defer unix.Close(p[0])
			defer unix.Close(p[1])

			// the buffer of a pipe write can merge, which is what the entry flag approver matches
			if _, err := unix.Write(p[1], []byte{0}); err != nil {
				return err
			}
			_, err = unix.Splice(fd, nil, p[1], nil, 10, 0)
			return err
		})
	})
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

// TestFilterOpenAUIDApproverOverBasename checks that an open approved both by a basename and by an auid approver
// bypasses the leaf discarder of its file, which is discovered without the approver-only rule.
func TestFilterOpenAUIDApproverOverBasename(t *testing.T) {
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
			Expression: `open.file.path != "/tmp/test-auid-never" && process.auid == 1012`,
		},
		{
			ID:         "test_rule_basename",
			Expression: `open.file.path == "{{.Root}}/other/test-auid-basename"`,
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

	// the test root is bind mounted in the container: the discarder and the opens have to be on the same mount
	testFile, _, err := test.Path("test-auid-basename")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(testFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(testFile)

	cmdWrapper, err := test.StartADocker()
	if err != nil {
		t.Fatal(err)
	}
	defer cmdWrapper.stop()

	// an open approved by the basename, matching no rule: the leaf discarder of the file is discovered on it
	if err := test.GetEventDiscarder(t, func() error {
		return cmdWrapper.Command("cat", []string{testFile}, []string{}).Run()
	}, func(event eval.Event, field eval.Field, eventType eval.EventType) bool {
		if event == nil || eventType != "open" || field != "open.file.path" {
			return false
		}
		v, _ := event.GetFieldValue("open.file.path")
		return v == testFile
	}); err != nil {
		t.Fatal(err)
	}

	test.WaitSignalFromRule(t, func() error {
		args := []string{
			"-login-uid-test",
			"-login-uid-event-type", "open",
			"-login-uid-path", testFile,
			"-login-uid-value", "1012",
		}
		return cmdWrapper.Command(goSyscallTester, args, []string{}).Run()
	}, func(event *model.Event, _ *rules.Rule) {
		assertFieldEqual(t, event, "open.file.path", testFile)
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
	// a discarder is created).
	rule := &rules.RuleDefinition{
		ID:         "test_rule",
		Expression: `open.file.path =~ "{{.Root}}/parent*/*-no-approver-*" && open.flags & (O_CREAT | O_SYNC) > 0`,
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

	test.WaitSignalFromRule(t, func() error {
		return runSyscallTesterFunc(
			context.Background(),
			t,
			syscallTester,
			"connect",
			"AF_INET",
			"any",
			"udp",
			"4241",
		)
	}, func(event *model.Event, rule *rules.Rule) {
		assertTriggeredRule(t, rule, "test_connect")
		assert.False(t, event.IsSavedByActivityDumps(), "matching connect should be approved by port approver, not sampler")
	}, "test_connect")

	err = test.GetProbeEvent(func() error {
		if err := runSyscallTesterFunc(
			context.Background(),
			t,
			syscallTester,
			"connect",
			"AF_UNIX",
			socketPath,
			"tcp",
			"4241",
		); err != nil {
			return err
		}
		return runSyscallTesterFunc(
			context.Background(),
			t,
			syscallTester,
			"connect",
			"AF_INET",
			"any",
			"udp",
			"4242",
		)
	}, func(event *model.Event) bool {
		if event.IsSavedByActivityDumps() {
			return false
		}

		addressFamilyIntf, err := event.GetFieldValue("connect.addr.family")
		if !assert.NoError(t, err) {
			return false
		}
		addressFamily, ok := addressFamilyIntf.(int)
		if !assert.True(t, ok) {
			return false
		}
		assert.Containsf(t, []int{unix.AF_INET, unix.AF_INET6}, addressFamily, "should not get a connect event with address family other than AF_INET or AF_INET6")

		portIntf, err := event.GetFieldValue("connect.addr.port")
		if !assert.NoError(t, err) {
			return false
		}
		port, ok := portIntf.(int)
		if !assert.True(t, ok) {
			return false
		}
		assert.Equalf(t, 4241, port, "should not get a connect event with port other than 4241")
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

	test.WaitSignalFromRule(t, func() error {
		return runSyscallTesterFunc(
			context.Background(),
			t,
			syscallTester,
			"bind",
			"AF_INET",
			"any",
			"tcp",
			"4241",
		)
	}, func(event *model.Event, rule *rules.Rule) {
		assertTriggeredRule(t, rule, "test_bind")
		assert.False(t, event.IsSavedByActivityDumps(), "matching bind should be approved by port approver, not sampler")
	}, "test_bind")

	err = test.GetProbeEvent(func() error {
		if err := runSyscallTesterFunc(
			context.Background(),
			t,
			syscallTester,
			"bind",
			"AF_UNIX",
		); err != nil {
			return err
		}
		return runSyscallTesterFunc(
			context.Background(),
			t,
			syscallTester,
			"bind",
			"AF_INET",
			"any",
			"tcp",
			"4242",
		)
	}, func(event *model.Event) bool {
		if event.IsSavedByActivityDumps() {
			return false
		}

		addressFamilyIntf, err := event.GetFieldValue("bind.addr.family")
		if !assert.NoError(t, err) {
			return false
		}
		addressFamily, ok := addressFamilyIntf.(int)
		if !assert.True(t, ok) {
			return false
		}
		assert.Containsf(t, []int{unix.AF_INET, unix.AF_INET6}, addressFamily, "should not get a bind event with address family other than AF_INET or AF_INET6")

		portIntf, err := event.GetFieldValue("bind.addr.port")
		if !assert.NoError(t, err) {
			return false
		}
		port, ok := portIntf.(int)
		if !assert.True(t, ok) {
			return false
		}
		assert.Equalf(t, 4241, port, "should not get a bind event with port other than 4241")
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

	// 2. Re-open testFile : event should be discarded now. The sampler of the workload profiles may still let it
	// reach user space, but then it is flagged as saved by the profiles, so that the rules don't evaluate it.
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
		if event.IsSavedByActivityDumps() {
			return false
		}
		v, _ := event.GetFieldValue("open.file.path")
		return v == testFile
	}, 3*time.Second, model.FileOpenEventType)
	assert.Error(t, err, "Event should have been discarded by auid discarder")
}

var _ = declareInlineConfig(TestAuidDiscarderWorkloadProfile)

// TestAuidDiscarderWorkloadProfile reproduces the interaction between process.auid discarders and workload profiles.
//
// A process.auid discarder is checked at the very beginning of the syscall hooks (see is_auid_discarder in
// pkg/security/ebpf/c/include/hooks/open.h). The event must not be dropped there: it is flagged
// (RESOLVER_FLAG_WORKLOAD_PROFILE_ONLY) and submitted to the sampler of the workload profiles, which decides if it
// reaches user space. A sampled event is flagged as saved by the profiles, so that the rules don't evaluate it.
//
// The test expects the workload profile to learn the open whatever the discarders.
func TestAuidDiscarderWorkloadProfile(t *testing.T) {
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

	const (
		discardedAUID = "1005" // the auid for which a discarder is pushed
		controlAUID   = "2000" // an auid never discarded, to check that the workload profile works
	)

	// The rule can only match with auid 424242: any other auid is a discarder candidate. The path is an approver, so
	// that the open pushing the discarder reaches user space.
	rule := &rules.RuleDefinition{
		ID:         "test_rule_auid_discarder_profile",
		Expression: `open.file.path == "{{.Root}}/auid_discarder_push" && process.auid == 424242`,
	}

	tagger := NewFakeManualTagger()
	opts := workloadProfileTestOpts(t.TempDir(), tagger)
	// the sampler admits the opens against a global budget: without the unlimited rate, the open of the discarded auid
	// can be refused by the sampler when the budget is exhausted, and the profile doesn't learn it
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
	goSyscallTester, err := loadSyscallTester(t, test, "syscall_go_tester")
	if err != nil {
		t.Fatal(err)
	}

	p, ok := test.probe.PlatformProbe.(*probe.EBPFProbe)
	if !ok {
		t.Skip("not supported")
	}

	dockerInstance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, newWorkloadProfileImage(), "v1")

	loginUIDOpenArgs := func(auid, path string) []string {
		return []string{
			"-login-uid-test",
			"-login-uid-event-type", "open",
			"-login-uid-path", path,
			"-login-uid-value", auid,
		}
	}

	// openInContainer opens path from a process of the container whose login uid is auid
	openInContainer := func(auid, path string) error {
		out, err := dockerInstance.Command(goSyscallTester, loginUIDOpenArgs(auid, path), []string{}).CombinedOutput()
		if err != nil {
			return fmt.Errorf("open of %s with auid %s failed: %w (%s)", path, auid, err, string(out))
		}
		return nil
	}

	// learnOpen opens path from the container until the workload profile contains it
	learnOpen := func(auid, path string) error {
		return retry(t, func() error {
			if err := openInContainer(auid, path); err != nil {
				return backoff.Permanent(err)
			}
			snapshot := getWorkloadProfile(t, test, selector)
			if snapshot == nil || !profileHasFile(snapshot, filepath.Base(path)) {
				return fmt.Errorf("the open of %s with auid %s isn't in the workload profile", path, auid)
			}
			return nil
		}, backoff.WithBackOff(backoff.NewConstantBackOff(time.Second)), backoff.WithMaxTries(15))
	}

	// 1. push a process.auid discarder for discardedAUID: a process running outside of any workload profile opens the
	// file approved by the rule with this auid, which doesn't match the rule.
	pushPath := filepath.Join(test.Root(), "auid_discarder_push")
	if err := test.GetEventDiscarder(t, func() error {
		out, err := exec.Command(goSyscallTester, loginUIDOpenArgs(discardedAUID, pushPath)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("couldn't open %s with auid %s: %w (%s)", pushPath, discardedAUID, err, string(out))
		}
		return nil
	}, func(event eval.Event, field eval.Field, eventType eval.EventType) bool {
		if eventType != "open" || field != "process.auid" {
			return false
		}
		v, _ := event.(*model.Event).GetFieldValue("open.file.path")
		return v == pushPath
	}); err != nil {
		t.Fatalf("expected a process.auid discarder to be pushed for auid %s: %v", discardedAUID, err)
	}

	// 2. control: an open of the container with an auid that is not discarded is learned by the workload profile,
	// which proves that the workload profile is up and running
	if err := learnOpen(controlAUID, "/tmp/auid-wp-control"); err != nil {
		t.Fatalf("the workload profile should learn the open of the control auid: %v", err)
	}

	// 3. the same open from the container, with the discarded auid. Once the sentinel is received, the events of the
	// action have all been processed by user space and by the workload profile.
	discardedPath := "/tmp/auid-wp-discarded"
	var reachedUserSpace, withoutProfileOnlyFlag atomic.Int32
	runUntilSentinel(t, test, dockerInstance, func() error {
		return openInContainer(discardedAUID, discardedPath)
	}, func(event *model.Event) {
		if event.GetEventType() != model.FileOpenEventType {
			return
		}
		if v, _ := event.GetFieldValue("open.file.path"); v == discardedPath {
			reachedUserSpace.Add(1)
			if !event.IsSavedByActivityDumps() {
				withoutProfileOnlyFlag.Add(1)
			}
		}
	})

	snapshot := getWorkloadProfile(t, test, selector)
	learned := snapshot != nil && profileHasFile(snapshot, filepath.Base(discardedPath))
	t.Logf("open events of the discarded auid %s that reached user space: %d, learned by the workload profile: %v",
		discardedAUID, reachedUserSpace.Load(), learned)

	assert.True(t, learned, "the open of the discarded auid %s should be learned by the workload profile: "+
		"the auid discarder drops it in kernel space before it can reach the workload profile", discardedAUID)
	// the event only reaches user space for the workload profiles: it must be flagged so that the rules don't evaluate it
	assert.Zero(t, withoutProfileOnlyFlag.Load(), "the open events of the discarded auid %s that reach user space must be flagged as saved by the profiles", discardedAUID)

	// 4. causality: once the discarders are flushed, the very same open is learned, so the auid discarder is the only
	// reason why the workload profile missed it
	if err := p.FlushDiscarders(); err != nil {
		t.Fatal(err)
	}
	if err := learnOpen(discardedAUID, "/tmp/auid-wp-after-flush"); err != nil {
		t.Fatalf("the workload profile should learn the open of auid %s once the discarders are flushed: %v", discardedAUID, err)
	}
}
