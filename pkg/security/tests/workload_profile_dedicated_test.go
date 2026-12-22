// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && functionaltests

// Package tests holds tests related files
package tests

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DataDog/datadog-agent/pkg/ebpf/ksyms"
	"github.com/DataDog/datadog-agent/pkg/security/ebpf/kernel"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
	activity_tree "github.com/DataDog/datadog-agent/pkg/security/security_profile/activity_tree"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The tests of this file only run in the KMT job dedicated to the workload profiles (test set cws_wprofiles), the
// others are skipped by skipIfNoWorkloadProfileEnv. The TestWorkloadProfileDedicated prefix is the one selected by
// cws_wprofiles.json: the workload profile tests that run in every job are in workload_profile_test.go.

// Profile content

var _ = declareInlineConfig(TestWorkloadProfileDedicatedContent)

// TestWorkloadProfileDedicatedContent checks, for each event type, the content of the profile (selector, version context,
// learned activity), and the capabilities learned for a process.
func TestWorkloadProfileDedicatedContent(t *testing.T) {
	skipIfNoWorkloadProfileEnv(t)

	tagger := NewFakeManualTagger()
	opts := workloadProfileTestOpts(t.TempDir(), tagger)
	opts.capabilitiesMonitoringPeriod = time.Second
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(opts))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	for _, et := range workloadProfileEventTypes() {
		t.Run(et.name, func(t *testing.T) {
			et.skipIfUnsupported(t)

			image := newWorkloadProfileImage()
			dockerInstance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, image, "v1")

			et.trigger(t, dockerInstance, "known")

			p, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
				return et.hasNode(p, "known")
			})
			if err != nil {
				t.Fatal(err)
			}

			// the profile is shared by all the tags of the image and holds a version context for the tag
			assert.Equal(t, selector, *p.GetWorkloadSelector())
			assert.Equal(t, []string{"v1"}, p.GetVersions())
			versionContext, ok := p.GetVersionContext("v1")
			if assert.True(t, ok, "missing version context for tag v1") {
				assert.Contains(t, versionContext.Tags, "image_name:"+image)
				assert.Contains(t, versionContext.Tags, "image_tag:v1")
			}
			assert.False(t, et.hasNode(p, "new"), "unexpected %s node in the profile", et.name)
		})
	}

	t.Run("capabilities", func(t *testing.T) {
		checkKernelCompatibility(t, "Missing bpf_for_each_map_elem helper", func(kv *kernel.Version) bool {
			return !kv.HasBPFForEachMapElemHelper()
		})

		dockerInstance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, newWorkloadProfileImage(), "v1")

		execPath := workloadProfileExecPath("capabilities")
		cmd := dockerInstance.Command(execPath, []string{"chroot", "/tmp", ";", "acct"}, []string{})
		_, _ = cmd.CombinedOutput() // ignore error, as the `acct` command is expected to fail

		_, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
			var chroot, pacct bool
			for _, node := range walkProfileProcesses(p, func(node *activity_tree.ProcessNode) bool {
				return strings.HasSuffix(node.Process.FileEvent.PathnameStr, "/wp-exec-capabilities")
			}) {
				for _, capabilityNode := range node.Capabilities {
					switch capabilityNode.Capability {
					case unix.CAP_SYS_CHROOT:
						chroot = chroot || capabilityNode.Capable
					case unix.CAP_SYS_PACCT:
						pacct = pacct || !capabilityNode.Capable
					}
				}
			}
			return chroot && pacct
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

var _ = declareInlineConfig(TestWorkloadProfileDedicatedSyscalls)

// TestWorkloadProfileDedicatedSyscalls checks that the syscalls of a process are learned, and that a new syscall triggers
// an anomaly.
func TestWorkloadProfileDedicatedSyscalls(t *testing.T) {
	skipIfNoWorkloadProfileEnv(t)
	checkKernelCompatibility(t, "Missing bpf_for_each_map_elem helper", func(kv *kernel.Version) bool {
		return !kv.HasBPFForEachMapElemHelper()
	})

	tagger := NewFakeManualTagger()
	opts := workloadProfileTestOpts(t.TempDir(), tagger)
	opts.workloadProfileEventTypes = []string{"exec", "open", "dns", "bind", "connect", "capabilities", "syscalls"}
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(opts))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}
	execPath := workloadProfileExecPath("syscalls")
	run := func(dockerInstance *dockerCmdWrapper, args ...string) func() error {
		return func() error {
			_, _ = dockerInstance.Command(execPath, args, []string{}).CombinedOutput()
			return nil
		}
	}
	syscallAnomalies := func(anomalies []workloadProfileAnomaly) []workloadProfileAnomaly {
		var out []workloadProfileAnomaly
		for _, anomaly := range anomalies {
			if anomaly.eventType == model.SyscallsEventType && strings.Contains(anomaly.json, "wp-exec-syscalls") {
				out = append(out, anomaly)
			}
		}
		return out
	}

	dockerInstance, _ := startWorkloadProfileContainer(t, test, tagger, syscallTester, newWorkloadProfileImage(), "v1")

	anomalies := collectAnomalies(t, test, run(dockerInstance, "sleep", "1"), dockerInstance)
	assert.NotEmpty(t, syscallAnomalies(anomalies), "the syscalls of the first run should trigger anomalies")

	anomalies = collectAnomalies(t, test, run(dockerInstance, "sleep", "1"), dockerInstance)
	assert.Empty(t, syscallAnomalies(anomalies), "known syscalls shouldn't trigger an anomaly")

	anomalies = collectAnomalies(t, test, run(dockerInstance, "chroot", "/tmp"), dockerInstance)
	var chroot bool
	for _, anomaly := range syscallAnomalies(anomalies) {
		chroot = chroot || strings.Contains(anomaly.json, `"chroot"`)
	}
	assert.True(t, chroot, "a new syscall should trigger an anomaly: %+v", anomalies)

	// seccomp runs before the raw_syscalls tracepoints: a syscall that it blocks is reported apart from the syscalls used
	t.Run("blocked-by-seccomp", func(t *testing.T) {
		if missing, err := ksyms.VerifyKernelFuncs("__seccomp_filter"); err != nil || len(missing) > 0 {
			t.Skipf("__seccomp_filter can't be hooked on this kernel: %v %v", missing, err)
		}

		dockerInstance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, newWorkloadProfileImage(), "v1")
		if out, err := dockerInstance.Command(execPath, []string{"seccomp-block-chroot"}, []string{}).CombinedOutput(); err != nil {
			t.Fatalf("seccomp-block-chroot failed: %v (%s)", err, string(out))
		}

		_, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
			for _, node := range walkProfileProcesses(p, func(node *activity_tree.ProcessNode) bool {
				return strings.HasSuffix(node.Process.FileEvent.PathnameStr, "/wp-exec-syscalls")
			}) {
				_, blocked := node.BlockedSyscalls[int(model.SysChroot)]
				_, used := node.Syscalls[int(model.SysChroot)]
				// installing the filter goes through prctl, which must be reported as used, not blocked
				_, prctlUsed := node.Syscalls[int(model.SysPrctl)]
				_, prctlBlocked := node.BlockedSyscalls[int(model.SysPrctl)]
				if blocked && !used && prctlUsed && !prctlBlocked {
					return true
				}
			}
			return false
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	// the usual case: the container runtime applies a seccomp profile to the whole container
	t.Run("blocked-by-docker-seccomp-profile", func(t *testing.T) {
		if missing, err := ksyms.VerifyKernelFuncs("__seccomp_filter"); err != nil || len(missing) > 0 {
			t.Skipf("__seccomp_filter can't be hooked on this kernel: %v %v", missing, err)
		}

		// everything is allowed but chroot, that docker would otherwise allow with its default CAP_SYS_CHROOT
		seccompProfile := filepath.Join(t.TempDir(), "seccomp.json")
		if err := os.WriteFile(seccompProfile, []byte(`{
	"defaultAction": "SCMP_ACT_ALLOW",
	"syscalls": [
		{"names": ["chroot"], "action": "SCMP_ACT_ERRNO", "errnoRet": 1}
	]
}`), 0o644); err != nil {
			t.Fatal(err)
		}

		// the wrapper runs its containers with seccomp=unconfined: docker keeps the last seccomp option
		dockerInstance, selector := startWorkloadProfileContainerWithRunArgs(t, test, tagger, syscallTester, newWorkloadProfileImage(), "v1",
			[]string{"--security-opt", "seccomp=" + seccompProfile})
		out, err := dockerInstance.Command(execPath, []string{"chroot", "/"}, []string{}).CombinedOutput()
		if err == nil || !strings.Contains(string(out), "Operation not permitted") {
			t.Fatalf("chroot should be denied by the seccomp profile of the container: %v (%s)", err, string(out))
		}

		_, err = waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
			for _, node := range walkProfileProcesses(p, func(node *activity_tree.ProcessNode) bool {
				return strings.HasSuffix(node.Process.FileEvent.PathnameStr, "/wp-exec-syscalls")
			}) {
				_, chrootBlocked := node.BlockedSyscalls[int(model.SysChroot)]
				_, chrootUsed := node.Syscalls[int(model.SysChroot)]
				// perror reports the denial with write, allowed by the profile
				_, writeUsed := node.Syscalls[int(model.SysWrite)]
				_, writeBlocked := node.BlockedSyscalls[int(model.SysWrite)]
				if chrootBlocked && !chrootUsed && writeUsed && !writeBlocked {
					return true
				}
			}
			return false
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

var _ = declareInlineConfig(TestWorkloadProfileDedicatedSyscallsReporting)

// TestWorkloadProfileDedicatedSyscallsReporting checks that the syscalls of a process land on its process node when they
// are reported while it runs, and when it execs, and that a syscall used again is refreshed. The report on exit is
// checked by TestWorkloadProfileDedicatedSyscalls.
func TestWorkloadProfileDedicatedSyscallsReporting(t *testing.T) {
	skipIfNoWorkloadProfileEnv(t)
	checkKernelCompatibility(t, "Missing bpf_for_each_map_elem helper", func(kv *kernel.Version) bool {
		return !kv.HasBPFForEachMapElemHelper()
	})

	const (
		refreshPeriod   = time.Second
		syscallInterval = 3 * time.Second
	)

	tagger := NewFakeManualTagger()
	opts := workloadProfileTestOpts(t.TempDir(), tagger)
	opts.workloadProfileEventTypes = []string{"exec", "syscalls"}
	opts.securityProfileSampleRefreshPeriod = refreshPeriod
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(opts))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	// each subtest gets its own image, and so its own profile
	t.Run("running-process", func(t *testing.T) {
		dockerInstance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, newWorkloadProfileImage(), "latest")

		// the process still sleeps when its syscalls are checked, so they can only come from the
		// periodic report
		cmd := dockerInstance.Command(workloadProfileSyscallTester, []string{"prctl-setname", "sampled", ";", "sleep", "30"}, nil)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}()

		expectProfileSyscalls(t, test, selector, func(syscalls profileSyscalls) error {
			return syscalls.expect(workloadProfileSyscallTester, model.SysPrctl)
		})
	})

	t.Run("exec", func(t *testing.T) {
		dockerInstance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, newWorkloadProfileImage(), "latest")

		// the process execs right after the syscall, before the first periodic report: the syscall
		// belongs to the node of the process before the exec, not to the executed binary
		if out, err := dockerInstance.Command(workloadProfileSyscallTester, []string{"prctl-setname", "sampled", ";", "exec", "/bin/true"}, nil).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v", out, err)
		}

		expectProfileSyscalls(t, test, selector, func(syscalls profileSyscalls) error {
			if err := syscalls.expect(workloadProfileSyscallTester, model.SysPrctl, model.SysExecve); err != nil {
				return err
			}
			if err := syscalls.expect("/bin/true", model.SysExitGroup); err != nil {
				return err
			}
			if syscalls["/bin/true"][int(model.SysPrctl)] {
				return errors.New("prctl was reported on the node of the executed binary")
			}
			return nil
		})
	})

	t.Run("refresh", func(t *testing.T) {
		dockerInstance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, newWorkloadProfileImage(), "latest")

		// the second round uses no new syscall and the process exits after the profile checks: only the refresh can
		// report the second prctl
		args := []string{"prctl-setname", "first", ";", "sleep", strconv.Itoa(int(syscallInterval.Seconds())), ";", "prctl-setname", "second", ";", "sleep", "60"}
		cmd := dockerInstance.Command(workloadProfileSyscallTester, args, nil)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}()

		p, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
			firstSeen, lastSeen, found := profileSyscallSeenTimes(p, workloadProfileSyscallTester, model.SysPrctl, "latest")
			return found && lastSeen.Sub(firstSeen) >= refreshPeriod
		})
		if err != nil {
			if p == nil {
				t.Fatal(err)
			}
			firstSeen, lastSeen, found := profileSyscallSeenTimes(p, workloadProfileSyscallTester, model.SysPrctl, "latest")
			t.Fatalf("the second prctl should refresh the last seen timestamp of the syscall (found: %v, first seen: %s, last seen: %s): %v", found, firstSeen, lastSeen, err)
		}
	})
}

var _ = declareInlineConfig(TestWorkloadProfileDedicatedDifferentiateArgs)

// TestWorkloadProfileDedicatedDifferentiateArgs checks that, when enabled, the same executable run with different arguments
// gets one process node per set of arguments.
func TestWorkloadProfileDedicatedDifferentiateArgs(t *testing.T) {
	skipIfNoWorkloadProfileEnv(t)

	tagger := NewFakeManualTagger()
	opts := workloadProfileTestOpts(t.TempDir(), tagger)
	opts.workloadProfileDifferentiateArgs = true
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(opts))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}
	execPath := workloadProfileExecPath("args")
	run := func(dockerInstance *dockerCmdWrapper, args ...string) func() error {
		return func() error {
			_, _ = dockerInstance.Command(execPath, args, []string{}).CombinedOutput()
			return nil
		}
	}
	execAnomalyWithArg := func(anomalies []workloadProfileAnomaly, arg string) bool {
		for _, anomaly := range anomalies {
			if anomaly.eventType == model.ExecEventType && strings.Contains(anomaly.json, "wp-exec-args") && strings.Contains(anomaly.json, `"`+arg+`"`) {
				return true
			}
		}
		return false
	}

	dockerInstance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, newWorkloadProfileImage(), "v1")

	anomalies := collectAnomalies(t, test, func() error {
		_ = run(dockerInstance, "sleep", "1")()
		return run(dockerInstance, "sleep", "2")()
	}, dockerInstance)
	assert.True(t, execAnomalyWithArg(anomalies, "1"), "the first set of arguments should trigger an anomaly")
	assert.True(t, execAnomalyWithArg(anomalies, "2"), "the second set of arguments should trigger an anomaly")

	_, err = waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
		nodes := walkProfileProcesses(p, func(node *activity_tree.ProcessNode) bool {
			return strings.HasSuffix(node.Process.FileEvent.PathnameStr, "/wp-exec-args")
		})
		var args1, args2 bool
		for _, node := range nodes {
			args1 = args1 || slices.Equal(node.Process.Argv, []string{"sleep", "1"})
			args2 = args2 || slices.Equal(node.Process.Argv, []string{"sleep", "2"})
		}
		return len(nodes) == 2 && args1 && args2
	})
	if err != nil {
		t.Fatal(err)
	}

	anomalies = collectAnomalies(t, test, run(dockerInstance, "sleep", "1"), dockerInstance)
	assert.False(t, execAnomalyWithArg(anomalies, "1"), "known arguments shouldn't trigger an anomaly")

	anomalies = collectAnomalies(t, test, run(dockerInstance, "sleep", "3"), dockerInstance)
	assert.True(t, execAnomalyWithArg(anomalies, "3"), "new arguments should trigger an anomaly")
}

// Anomaly detection

var _ = declareInlineConfig(TestWorkloadProfileDedicatedAnomalyDetection)

// TestWorkloadProfileDedicatedAnomalyDetection checks, for each event type, that the first activity and a new activity
// trigger an anomaly, and that a known activity doesn't.
func TestWorkloadProfileDedicatedAnomalyDetection(t *testing.T) {
	skipIfNoWorkloadProfileEnv(t)

	tagger := NewFakeManualTagger()
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(workloadProfileTestOpts(t.TempDir(), tagger)))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	for _, et := range workloadProfileEventTypes() {
		t.Run(et.name, func(t *testing.T) {
			et.skipIfUnsupported(t)

			dockerInstance, _ := startWorkloadProfileContainer(t, test, tagger, syscallTester, newWorkloadProfileImage(), "v1")

			anomalies := collectAnomalies(t, test, func() error {
				et.trigger(t, dockerInstance, "known")
				return nil
			}, dockerInstance)
			assert.True(t, et.hasAnomalyFor(anomalies, "known"), "the first %s activity should trigger an anomaly as soon as the profile starts", et.name)

			anomalies = collectAnomalies(t, test, func() error {
				et.trigger(t, dockerInstance, "known")
				return nil
			}, dockerInstance)
			assert.False(t, et.hasAnomalyFor(anomalies, "known"), "a known %s activity shouldn't trigger an anomaly", et.name)

			anomalies = collectAnomalies(t, test, func() error {
				et.trigger(t, dockerInstance, "new")
				return nil
			}, dockerInstance)
			assert.True(t, et.hasAnomalyFor(anomalies, "new"), "a new %s activity should trigger an anomaly", et.name)
		})
	}
}

var _ = declareInlineConfig(TestWorkloadProfileDedicatedEventCooldown)

const (
	// cooldownNoSampling is sampling off. Filters are off too, so that the kernel delivers every event.
	cooldownNoSampling = "no-sampling"
	// cooldownSampling is sampling on and no matching rule. The kernel sampler drops the repeats of a known sample
	// key. When the cooldown of a node expires, its sample keys are deleted from the kernel, so that the next event
	// reaches userspace.
	cooldownSampling = "sampling"
	// cooldownSamplingRule is sampling on, and a rule that approves the activity is loaded after its first sampled
	// emit. The approver runs before the sampler, so that the next events reach userspace.
	cooldownSamplingRule = "sampling-rule"

	// workloadProfileCooldownExpiryPeriod must match the period at which the security profile manager deletes the
	// kernel sample keys of the nodes whose cooldown has expired
	workloadProfileCooldownExpiryPeriod = 10 * time.Second
)

// TestWorkloadProfileDedicatedEventCooldown checks, for every event type and sampling mode, that an activity triggers
// an anomaly, that repeating it during the event cooldown doesn't, and that repeating it once the cooldown has
// expired does again.
func TestWorkloadProfileDedicatedEventCooldown(t *testing.T) {
	skipIfNoWorkloadProfileEnv(t)

	for _, mode := range []string{cooldownNoSampling, cooldownSampling, cooldownSamplingRule} {
		t.Run(mode, func(t *testing.T) {
			runWorkloadProfileCooldownMode(t, mode)
		})
	}
}

func runWorkloadProfileCooldownMode(t *testing.T, mode string) {
	t.Helper()

	// The repeat, and the policy reload before it in the sampling-rule mode, must run inside it
	const eventCooldown = 10 * time.Second

	tagger := NewFakeManualTagger()
	opts := workloadProfileTestOpts(t.TempDir(), tagger)
	opts.anomalyDetectionEventCooldown = eventCooldown
	opts.capabilitiesMonitoringEnabled = true
	opts.capabilitiesMonitoringPeriod = time.Second
	opts.workloadProfileEventTypes = []string{"exec", "open", "dns", "bind", "connect", "capabilities", "mount", "syscalls"}
	if mode == cooldownNoSampling {
		opts.disableEventSampling = true
		opts.disableFilters = true
	}

	// The policy file outlives the test module, and an empty rule list does not rewrite it. Always write one, so
	// the rules of a previous test cannot approve the activity.
	ruleDefs := []*rules.RuleDefinition{{
		ID:         "test_wp_cooldown_unused",
		Expression: `open.file.path == "/tmp/wp-cooldown-unused"`,
	}}

	test, err := newTestModule(t, nil, ruleDefs, withStaticOpts(opts))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	for _, et := range workloadProfileEventCooldownTypes() {
		t.Run(et.name, func(t *testing.T) {
			switch mode {
			case cooldownNoSampling:
				if !eventTypeHasKernelSampler(et.eventType) {
					t.Skip("the event type has no sampler, the sampling mode already covers it")
				}
			case cooldownSamplingRule:
				if !eventTypeHasKernelSampler(et.eventType) || workloadProfileCooldownRule(et) == nil {
					t.Skip("needs both a sampled event type and a rule that can approve the activity")
				}
			}
			et.skipIfUnsupported(t)

			dockerInstance, _ := startWorkloadProfileContainerWithRunArgs(t, test, tagger, syscallTester, newWorkloadProfileImage(), "v1", et.containerRunArgs)
			trigger := func() []workloadProfileAnomaly {
				return collectAnomalies(t, test, func() error {
					et.trigger(t, dockerInstance, "known")
					return nil
				}, dockerInstance, et.matchProbeEvent)
			}

			started := time.Now()
			first := trigger()
			firstSent := time.Now()
			require.True(t, et.hasAnomalyFor(first, "known"), "the first %s activity should trigger an anomaly", et.name)

			if mode == cooldownSamplingRule {
				ruleDefs = append(ruleDefs, workloadProfileCooldownRule(et))
				require.NoError(t, setTestPolicy(commonCfgDir, nil, ruleDefs))
				require.NoError(t, test.reloadPolicies())
			}

			repeat := trigger()
			require.Less(t, time.Since(started), eventCooldown, "the repeat must run inside the event cooldown")
			require.False(t, et.hasAnomalyFor(repeat, "known"), "the %s repeat shouldn't trigger an anomaly during the event cooldown", et.name)

			// with sampling on, the kernel delivers the activity again once the expired cooldown has released its
			// sample keys
			wait := eventCooldown + time.Second
			if mode != cooldownNoSampling {
				wait += workloadProfileCooldownExpiryPeriod
			}
			time.Sleep(time.Until(firstSent.Add(wait)))

			again := trigger()
			require.True(t, et.hasAnomalyFor(again, "known"), "the %s activity should trigger an anomaly again once the event cooldown has expired", et.name)
		})
	}
}

// eventTypeHasKernelSampler reports whether the kernel samples this event type
func eventTypeHasKernelSampler(eventType model.EventType) bool {
	switch eventType {
	case model.FileOpenEventType, model.BindEventType, model.ConnectEventType:
		return true
	default:
		return false
	}
}

// workloadProfileCooldownRule is the rule that approves the "known" activity of et.
// nil means the event type cannot be matched by a SECL rule.
func workloadProfileCooldownRule(et workloadProfileEventType) *rules.RuleDefinition {
	var expression string
	switch et.name {
	case "open":
		expression = `open.file.path == "/tmp/wp-open-known"`
	case "exec":
		expression = `exec.file.name == "wp-exec-known"`
	case "bind":
		expression = `bind.addr.family == AF_INET && bind.addr.port == 4251`
	case "connect":
		expression = `connect.addr.family == AF_INET && connect.addr.port == 4251`
	case "dns":
		expression = `dns.question.name == "one.one.one.one"`
	case "capabilities":
		expression = `capabilities.used == CAP_SYS_CHROOT && process.file.name == "wp-exec-capabilities"`
	case "mount":
		expression = `mount.mountpoint.path == "/tmp/wp-mount-dst-known"`
	default:
		return nil
	}
	return &rules.RuleDefinition{ID: "test_wp_cooldown_" + et.name, Expression: expression}
}

var _ = declareInlineConfig(TestWorkloadProfileDedicatedAnomalyDetectionVariables)

// TestWorkloadProfileDedicatedAnomalyDetectionVariables checks that the variables set by a rule are present in the anomaly
// detection event raised on the same event.
func TestWorkloadProfileDedicatedAnomalyDetectionVariables(t *testing.T) {
	skipIfNoWorkloadProfileEnv(t)

	// When both the rule and the anomaly detection fire on the same event, the variable set by the
	// rule should be present in the anomaly detection event.
	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_wp_variable_rule",
			Expression: `exec.file.name == "wp-exec-new"`,
			Actions: []*rules.ActionDefinition{
				{
					Set: &rules.SetDefinition{
						Name:  "wp_test_var",
						Value: true,
					},
				},
			},
		},
	}

	tagger := NewFakeManualTagger()
	test, err := newTestModule(t, nil, ruleDefs, withStaticOpts(workloadProfileTestOpts(t.TempDir(), tagger)))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}
	var exec workloadProfileEventType
	for _, et := range workloadProfileEventTypes() {
		if et.eventType == model.ExecEventType {
			exec = et
		}
	}

	dockerInstance, _ := startWorkloadProfileContainer(t, test, tagger, syscallTester, newWorkloadProfileImage(), "v1")
	exec.trigger(t, dockerInstance, "known")

	anomalies := collectAnomalies(t, test, func() error {
		exec.trigger(t, dockerInstance, "new")
		return nil
	}, dockerInstance)

	var found bool
	for _, anomaly := range anomalies {
		if anomaly.eventType == model.ExecEventType && exec.matchAnomaly(anomaly, "new") {
			found = true
			assert.Contains(t, anomaly.json, `"wp_test_var"`, "the anomaly detection event should contain the variable set by the rule")
		}
	}
	assert.True(t, found, "the new exec should trigger an anomaly")
}

var _ = declareInlineConfig(TestWorkloadProfileDedicatedMatchedRules)

func TestWorkloadProfileDedicatedMatchedRules(t *testing.T) {
	skipIfNoWorkloadProfileEnv(t)

	var ruleDefs []*rules.RuleDefinition
	for _, et := range workloadProfileEventTypes() {
		ruleDefs = append(ruleDefs, &rules.RuleDefinition{
			ID:         "test_wp_matched_rule_" + et.name,
			Expression: et.ruleExpression("known"),
		})
	}

	tagger := NewFakeManualTagger()
	opts := workloadProfileTestOpts(t.TempDir(), tagger)
	opts.eventSamplingOpenRateUnlimited = true
	test, err := newTestModule(t, nil, ruleDefs, withStaticOpts(opts))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	for _, et := range workloadProfileEventTypes() {
		t.Run(et.name, func(t *testing.T) {
			et.skipIfUnsupported(t)

			ruleID := "test_wp_matched_rule_" + et.name
			dockerInstance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, newWorkloadProfileImage(), "v1")

			anomalies, ruleEvents := collectAnomaliesAndRuleEvents(t, test, func() error {
				et.trigger(t, dockerInstance, "known")
				return nil
			}, dockerInstance)
			assert.Contains(t, ruleEvents, ruleID, "the %s rule should fire on the first matching activity", et.name)

			var matchedKnownAnomaly bool
			for _, anomaly := range anomalies {
				if anomaly.eventType == et.eventType && et.matchAnomaly(anomaly, "known") {
					matchedKnownAnomaly = true
					assert.Contains(t, anomalyMatchedRuleIDs(t, anomaly), ruleID, "the %s anomaly should record the matched rule", et.name)
				}
			}
			assert.True(t, matchedKnownAnomaly, "the first %s activity should trigger an anomaly", et.name)

			if _, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
				return et.hasNode(p, "known") && et.hasMatchedRule(p, "known", ruleID)
			}); err != nil {
				t.Fatal(err)
			}

			anomalies, ruleEvents = collectAnomaliesAndRuleEvents(t, test, func() error {
				et.trigger(t, dockerInstance, "known")
				return nil
			}, dockerInstance)
			assert.False(t, et.hasAnomalyFor(anomalies, "known"), "a learned %s activity shouldn't trigger an anomaly", et.name)
			assert.Contains(t, ruleEvents, ruleID, "the %s rule should still fire when the activity is already in the profile", et.name)

			anomalies, ruleEvents = collectAnomaliesAndRuleEvents(t, test, func() error {
				et.trigger(t, dockerInstance, "new")
				return nil
			}, dockerInstance)
			assert.NotContains(t, ruleEvents, ruleID, "an unmatched %s activity shouldn't fire the rule", et.name)

			var matchedNewAnomaly bool
			for _, anomaly := range anomalies {
				if anomaly.eventType == et.eventType && et.matchAnomaly(anomaly, "new") {
					matchedNewAnomaly = true
					assert.NotContains(t, anomalyMatchedRuleIDs(t, anomaly), ruleID, "an unmatched %s anomaly shouldn't carry the rule", et.name)
				}
			}
			assert.True(t, matchedNewAnomaly, "a new %s activity should trigger an anomaly", et.name)

			p, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
				return et.hasNode(p, "new")
			})
			if err != nil {
				t.Fatal(err)
			}
			assert.False(t, et.hasMatchedRule(p, "new", ruleID), "an unmatched %s node shouldn't carry the rule in the profile", et.name)
		})
	}
}

// Image tags

var _ = declareInlineConfig(TestWorkloadProfileDedicatedImageTags)

// TestWorkloadProfileDedicatedImageTags checks, for each event type, that the tags of an image share one profile and
// that, with anomaly_detection.per_image_tag, each tag has its own new activities: the first time a tag does an
// activity that another tag learned, it is an anomaly for it, and the next time it is not.
func TestWorkloadProfileDedicatedImageTags(t *testing.T) {
	testWorkloadProfileImageTags(t, false)
}

var _ = declareInlineConfig(TestWorkloadProfileDedicatedImageTagsPerImageName)

// TestWorkloadProfileDedicatedImageTagsPerImageName checks, for each event type, that by default (without
// anomaly_detection.per_image_tag), what one tag of an image learned is known to the others: it is never an anomaly
// for them.
func TestWorkloadProfileDedicatedImageTagsPerImageName(t *testing.T) {
	testWorkloadProfileImageTags(t, true)
}

func testWorkloadProfileImageTags(t *testing.T, perImageName bool) {
	skipIfNoWorkloadProfileEnv(t)

	tagger := NewFakeManualTagger()
	opts := workloadProfileTestOpts(t.TempDir(), tagger)
	opts.anomalyDetectionPerImageTag = !perImageName
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(opts))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	for _, et := range workloadProfileEventTypes() {
		t.Run(et.name, func(t *testing.T) {
			et.skipIfUnsupported(t)

			image := newWorkloadProfileImage()
			v1Instance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, image, "v1")
			anomalies := collectAnomalies(t, test, func() error {
				et.trigger(t, v1Instance, "known")
				return nil
			}, v1Instance)
			assert.True(t, et.hasAnomalyFor(anomalies, "known"), "the first %s activity of the image should trigger an anomaly", et.name)

			// a second tag of the same image shares the profile
			v2Instance, _ := startWorkloadProfileContainer(t, test, tagger, syscallTester, image, "v2")
			anomalies = collectAnomalies(t, test, func() error {
				et.trigger(t, v2Instance, "known")
				return nil
			}, v2Instance)
			if perImageName {
				assert.False(t, et.hasAnomalyFor(anomalies, "known"), "a %s activity learned under another tag shouldn't trigger an anomaly", et.name)
			} else {
				assert.True(t, et.hasAnomalyFor(anomalies, "known"), "a %s activity that only another tag learned is new for the second tag", et.name)
			}

			p, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
				versions := p.GetVersions()
				return slices.Contains(versions, "v1") && slices.Contains(versions, "v2")
			})
			if err != nil {
				t.Fatal(err)
			}
			assert.True(t, et.hasNode(p, "known"), "the %s activity should be in the profile", et.name)

			if !perImageName {
				anomalies = collectAnomalies(t, test, func() error {
					et.trigger(t, v2Instance, "known")
					return nil
				}, v2Instance)
				assert.False(t, et.hasAnomalyFor(anomalies, "known"), "the second tag learned the %s activity: no anomaly the next time", et.name)
			}

			anomalies = collectAnomalies(t, test, func() error {
				et.trigger(t, v2Instance, "new")
				return nil
			}, v2Instance)
			assert.True(t, et.hasAnomalyFor(anomalies, "new"), "a new %s activity should trigger an anomaly under the second tag", et.name)
		})
	}
}

var _ = declareInlineConfig(TestWorkloadProfileDedicatedVersionContextTags)

// TestWorkloadProfileDedicatedVersionContextTags checks that the version context of each image tag holds its own image tag,
// and no container of another tag.
func TestWorkloadProfileDedicatedVersionContextTags(t *testing.T) {
	skipIfNoWorkloadProfileEnv(t)

	tagger := NewFakeManualTagger()
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(workloadProfileTestOpts(t.TempDir(), tagger)))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	v1Instance, v2Instance, p := startTwoImageTagsWorkload(t, test, tagger, syscallTester)

	for _, tc := range []struct {
		tag      string
		instance *dockerCmdWrapper
		other    *dockerCmdWrapper
	}{
		{tag: "v1", instance: v1Instance, other: v2Instance},
		{tag: "v2", instance: v2Instance, other: v1Instance},
	} {
		versionContext, ok := p.GetVersionContext(tc.tag)
		if !assert.True(t, ok, "missing version context for tag %s", tc.tag) {
			continue
		}
		assert.Equal(t, []string{tc.tag}, tagValues(versionContext.Tags, "image_tag"), "the version context of tag %s should hold its own image tag", tc.tag)
		assert.NotContains(t, versionContext.Tags, "container_id:"+tc.other.containerID, "the version context of tag %s shouldn't hold the container id of a container of another tag", tc.tag)
	}
}

var _ = declareInlineConfig(TestWorkloadProfileDedicatedAnomalyTags)

// TestWorkloadProfileDedicatedAnomalyTags checks that the anomaly of a container holds the tags of its own image tag and
// container, not the ones of another tag.
func TestWorkloadProfileDedicatedAnomalyTags(t *testing.T) {
	skipIfNoWorkloadProfileEnv(t)

	tagger := NewFakeManualTagger()
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(workloadProfileTestOpts(t.TempDir(), tagger)))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	for _, et := range workloadProfileEventTypes() {
		t.Run(et.name, func(t *testing.T) {
			et.skipIfUnsupported(t)

			image := newWorkloadProfileImage()
			v1Instance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, image, "v1")
			et.trigger(t, v1Instance, "known")
			if _, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
				return et.hasNode(p, "known")
			}); err != nil {
				t.Fatal(err)
			}

			v2Instance, _ := startWorkloadProfileContainer(t, test, tagger, syscallTester, image, "v2")
			anomalies := collectAnomalies(t, test, func() error {
				et.trigger(t, v2Instance, "new")
				return nil
			}, v2Instance)

			var found bool
			for _, anomaly := range anomalies {
				if anomaly.eventType != et.eventType || !et.matchAnomaly(anomaly, "new") {
					continue
				}
				found = true
				tags := anomalySecurityProfileTags(t, anomaly)
				assert.Equal(t, []string{"v2"}, tagValues(tags, "image_tag"), "the %s anomaly of a v2 container should hold the v2 image tag", et.name)
				assert.NotContains(t, tags, "container_id:"+v1Instance.containerID, "the %s anomaly of a v2 container shouldn't hold the container id of the v1 container", et.name)
			}
			assert.True(t, found, "the new %s activity of the v2 container should trigger an anomaly", et.name)
		})
	}
}

var _ = declareInlineConfig(TestWorkloadProfileDedicatedTags)

// TestWorkloadProfileDedicatedTags checks that each version context of a profile shared by several image tags and
// containers holds the tags of its own containers, and that the tags sent with the profile cover all of them.
func TestWorkloadProfileDedicatedTags(t *testing.T) {
	skipIfNoWorkloadProfileEnv(t)

	tagger := NewFakeManualTagger()
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(workloadProfileTestOpts(t.TempDir(), tagger)))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	v1Instance, v2Instance, p := startTwoImageTagsWorkload(t, test, tagger, syscallTester)

	m, err := getManagerV2(test)
	if err != nil {
		t.Fatal(err)
	}
	live := m.GetProfile(*p.GetWorkloadSelector())
	if live == nil {
		t.Fatal("no live profile")
	}
	for imageTag, instance := range map[string]*dockerCmdWrapper{"v1": v1Instance, "v2": v2Instance} {
		versionTags, ok := live.GetVersionContextTags(imageTag)
		if !assert.True(t, ok, "the profile should hold the %s version", imageTag) {
			continue
		}
		assert.Equal(t, []string{imageTag}, tagValues(versionTags, "image_tag"), "the %s version should only hold its own image tag", imageTag)
		assert.Equal(t, []string{instance.containerID}, tagValues(versionTags, "container_id"), "the %s version should only hold the container id of its container", imageTag)
	}

	tags := live.GetDumpTags()
	if !assert.NotEmpty(t, tags, "the profile should be sent with tags") {
		return
	}
	if imageTags := tagValues(tags, "image_tag"); len(imageTags) > 0 {
		assert.ElementsMatch(t, []string{"v1", "v2"}, imageTags, "the tags of a profile shared by several image tags shouldn't only hold the image tag of its first container")
	}
	if containerIDs := tagValues(tags, "container_id"); len(containerIDs) > 0 {
		assert.ElementsMatch(t, []string{v1Instance.containerID, v2Instance.containerID}, containerIDs, "the tags of a profile shared by several containers shouldn't only hold the container id of its first container")
	}
}

var _ = declareInlineConfig(TestWorkloadProfileDedicatedEvictedVersionTags)

// TestWorkloadProfileDedicatedEvictedVersionTags checks that, once the max number of image tags is reached, the tags
// of the evicted image tag and of its container are no longer sent with the profile.
func TestWorkloadProfileDedicatedEvictedVersionTags(t *testing.T) {
	skipIfNoWorkloadProfileEnv(t)

	tagger := NewFakeManualTagger()
	opts := workloadProfileTestOpts(t.TempDir(), tagger)
	opts.securityProfileMaxImageTags = 2
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(opts))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}
	m, err := getManagerV2(test)
	if err != nil {
		t.Fatal(err)
	}
	execType := workloadProfileEventTypeByName(t, "exec")

	// the v1 container stays idle once v2 is started: any later event of it would bring v1 back and evict v2
	v1Instance, v2Instance, p := startTwoImageTagsWorkload(t, test, tagger, syscallTester)
	selector := *p.GetWorkloadSelector()

	dumpTags := func() []string {
		live := m.GetProfile(selector)
		if live == nil {
			t.Fatal("no live profile")
		}
		return live.GetDumpTags()
	}

	tags := dumpTags()
	assert.ElementsMatch(t, []string{"v1", "v2"}, tagValues(tags, "image_tag"))
	assert.ElementsMatch(t, []string{v1Instance.containerID, v2Instance.containerID}, tagValues(tags, "container_id"))

	v3Instance, _ := startWorkloadProfileContainer(t, test, tagger, syscallTester, selector.Image, "v3")
	execType.trigger(t, v3Instance, "known")
	if _, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
		return slices.Contains(p.GetVersions(), "v3")
	}); err != nil {
		t.Fatal(err)
	}

	assert.ElementsMatch(t, []string{"v2", "v3"}, m.GetProfile(selector).GetVersions(), "v1 should have been evicted")
	tags = dumpTags()
	assert.ElementsMatch(t, []string{"v2", "v3"}, tagValues(tags, "image_tag"), "the image tag of the evicted version shouldn't be sent with the profile")
	assert.ElementsMatch(t, []string{v2Instance.containerID, v3Instance.containerID}, tagValues(tags, "container_id"), "the container id of the evicted version shouldn't be sent with the profile")
}

// Profile lifecycle

var _ = declareInlineConfig(TestWorkloadProfileDedicatedStartupDelay)

// TestWorkloadProfileDedicatedStartupDelay checks that the activities within the profiling startup delay are ignored, and
// that the profile starts once the delay is over.
func TestWorkloadProfileDedicatedStartupDelay(t *testing.T) {
	skipIfNoWorkloadProfileEnv(t)

	const startupDelay = 30 * time.Second

	tagger := NewFakeManualTagger()
	opts := workloadProfileTestOpts(t.TempDir(), tagger)
	opts.profilingStartupDelay = startupDelay
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(opts))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}
	m, err := getManagerV2(test)
	if err != nil {
		t.Fatal(err)
	}
	var exec workloadProfileEventType
	for _, et := range workloadProfileEventTypes() {
		if et.eventType == model.ExecEventType {
			exec = et
		}
	}
	dockerInstance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, newWorkloadProfileImage(), "v1")

	// within the startup delay, the activity is ignored: no anomaly, no profile entry
	const ignoredActivityDuration = 3 * time.Second
	if remaining := m.ProfilingStartupDelayRemaining(); remaining < ignoredActivityDuration {
		t.Fatalf("only %s left of the %s profiling startup delay once the module and the container are started", remaining, startupDelay)
	}
	anomalies := collectAnomalies(t, test, func() error {
		exec.trigger(t, dockerInstance, "known")
		return nil
	}, dockerInstance)
	assert.Positive(t, m.ProfilingStartupDelayRemaining(), "the startup delay ran out while the activity was running")
	assert.False(t, exec.hasAnomalyFor(anomalies, "known"), "no anomaly should be sent during the profiling startup delay")
	if p := getWorkloadProfile(t, test, selector); p != nil {
		assert.False(t, exec.hasNode(p, "known"), "the activity of the profiling startup delay shouldn't be in the profile")
	}

	// once the delay is over, the profile starts and sends anomalies
	time.Sleep(m.ProfilingStartupDelayRemaining() + time.Second)

	anomalies = collectAnomalies(t, test, func() error {
		exec.trigger(t, dockerInstance, "new")
		return nil
	}, dockerInstance)
	assert.True(t, exec.hasAnomalyFor(anomalies, "new"), "a new activity should trigger an anomaly after the profiling startup delay")
	if _, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
		return exec.hasNode(p, "new")
	}); err != nil {
		t.Error(err)
	}

	anomalies = collectAnomalies(t, test, func() error {
		exec.trigger(t, dockerInstance, "known")
		return nil
	}, dockerInstance)
	assert.True(t, exec.hasAnomalyFor(anomalies, "known"), "the activity of the profiling startup delay wasn't learned, it should trigger an anomaly")
}

var _ = declareInlineConfig(TestWorkloadProfileDedicatedWaitFirstPersistence)

// TestWorkloadProfileDedicatedWaitFirstPersistence checks that, when waiting for the first persistence, the activities are
// learned but no anomaly is sent until the profile has been persisted once.
func TestWorkloadProfileDedicatedWaitFirstPersistence(t *testing.T) {
	skipIfNoWorkloadProfileEnv(t)

	tagger := NewFakeManualTagger()
	storageDir := t.TempDir()
	opts := workloadProfileTestOpts(storageDir, tagger)
	opts.profileReportingWaitPersistence = true
	// the container runtime can exhaust the global open sampling rate before the test opens its file
	opts.eventSamplingOpenRateUnlimited = true
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(opts))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}
	m, err := getManagerV2(test)
	if err != nil {
		t.Fatal(err)
	}
	eventTypes := supportedWorkloadProfileEventTypes(t)

	// step 1: the profile starts
	image := newWorkloadProfileImage()
	dockerInstance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, image, "v1")

	// step 2: activities go into the profile, but no anomaly is sent until the first persistence
	anomalies := collectAnomalies(t, test, func() error {
		for _, et := range eventTypes {
			et.trigger(t, dockerInstance, "known")
		}
		return nil
	}, dockerInstance)
	if p := m.GetProfile(selector); p == nil {
		t.Fatalf("no profile for %s", image)
	} else if p.HasAlreadyBeenSent() {
		t.Fatal("the profile shouldn't have been persisted before the explicit persistence")
	}
	for _, et := range eventTypes {
		assert.False(t, et.hasAnomalyFor(anomalies, "known"), "no %s anomaly should be sent before the first persistence", et.name)
	}
	snapshot := getWorkloadProfile(t, test, selector)
	for _, et := range eventTypes {
		assert.True(t, et.hasNode(snapshot, "known"), "the %s activity should be in the profile before the first persistence", et.name)
	}

	// step 3: the first persistence of the profile opens the anomaly detection
	m.PersistAllProfiles()
	if p := m.GetProfile(selector); p == nil || !p.HasAlreadyBeenSent() {
		t.Fatalf("the profile of %s should have been marked as sent after its persistence", image)
	}
	files, err := os.ReadDir(storageDir)
	if err != nil {
		t.Fatal(err)
	}
	assert.NotEmpty(t, files, "the profile should be persisted in the local storage")

	// step 4: the learned activities don't trigger an anomaly, the new ones do
	for _, et := range eventTypes {
		t.Run(et.name, func(t *testing.T) {
			anomalies := collectAnomalies(t, test, func() error {
				et.trigger(t, dockerInstance, "known")
				return nil
			}, dockerInstance)
			assert.False(t, et.hasAnomalyFor(anomalies, "known"), "a %s activity learned before the first persistence shouldn't trigger an anomaly", et.name)

			anomalies = collectAnomalies(t, test, func() error {
				et.trigger(t, dockerInstance, "new")
				return nil
			}, dockerInstance)
			assert.True(t, et.hasAnomalyFor(anomalies, "new"), "a new %s activity should trigger an anomaly after the first persistence", et.name)
		})
	}
}

var _ = declareInlineConfig(TestWorkloadProfileDedicatedPersistence)

// TestWorkloadProfileDedicatedPersistence checks that a persisted profile is reloaded after a restart, and that the
// activities it holds are known.
func TestWorkloadProfileDedicatedPersistence(t *testing.T) {
	skipIfNoWorkloadProfileEnv(t)

	storageDir := t.TempDir()
	image := newWorkloadProfileImage()
	// the kernel sampling isn't tested here: it is turned off, with the filters, so that every event is delivered
	newOpts := func(tagger *FakeManualTagger) testOpts {
		opts := workloadProfileTestOpts(storageDir, tagger)
		opts.disableEventSampling = true
		opts.disableFilters = true
		return opts
	}

	// first run: learn an activity of each type, then persist the profile
	tagger := NewFakeManualTagger()
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(newOpts(tagger)))
	if err != nil {
		t.Fatal(err)
	}
	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		test.CloseTest()
		t.Fatal(err)
	}
	supported := supportedWorkloadProfileEventTypes(t)

	dockerInstance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, image, "v1")
	for _, et := range supported {
		et.trigger(t, dockerInstance, "known")
	}
	if _, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
		for _, et := range supported {
			if !et.hasNode(p, "known") {
				return false
			}
		}
		return true
	}); err != nil {
		test.CloseTest()
		t.Fatal(err)
	}
	m, err := getManagerV2(test)
	if err != nil {
		test.CloseTest()
		t.Fatal(err)
	}
	m.PersistAllProfiles()
	_, _ = dockerInstance.stop()
	test.CloseTest()

	// second run: the profile is reloaded from the local storage for a new container of the image
	tagger = NewFakeManualTagger()
	test, err = newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(newOpts(tagger)), withForceReload())
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()
	syscallTester, err = loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	dockerInstance, _ = startWorkloadProfileContainer(t, test, tagger, syscallTester, image, "v1")
	for _, et := range supportedWorkloadProfileEventTypes(t) {
		t.Run(et.name, func(t *testing.T) {
			anomalies := collectAnomalies(t, test, func() error {
				et.trigger(t, dockerInstance, "known")
				return nil
			}, dockerInstance)
			assert.False(t, et.hasAnomalyFor(anomalies, "known"), "a %s activity learned before the restart shouldn't trigger an anomaly", et.name)

			p, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
				return et.hasNode(p, "known")
			})
			if err != nil {
				t.Fatal(err)
			}
			assert.True(t, et.hasNode(p, "known"), "the reloaded profile should contain the %s activity", et.name)

			anomalies = collectAnomalies(t, test, func() error {
				et.trigger(t, dockerInstance, "new")
				return nil
			}, dockerInstance)
			assert.True(t, et.hasAnomalyFor(anomalies, "new"), "a new %s activity should trigger an anomaly after the restart", et.name)
		})
	}
}

var _ = declareInlineConfig(TestWorkloadProfileDedicatedEventCooldownPersistence)

// TestWorkloadProfileDedicatedEventCooldownPersistence checks that the event cooldown of an activity survives a
// restart. The first run learns the "known" activity without an anomaly, alerts on the "new" one, and persists the
// profile. Once the profile is reloaded, the alerted activity is held until its cooldown expires and then triggers
// exactly one anomaly, while the activity learned without an anomaly stays quiet.
func TestWorkloadProfileDedicatedEventCooldownPersistence(t *testing.T) {
	skipIfNoWorkloadProfileEnv(t)

	// covers the restart of the module and the repeats that follow it
	const eventCooldown = 2 * time.Minute

	storageDir := t.TempDir()
	image := newWorkloadProfileImage()
	eventTypes := supportedWorkloadProfileEventTypes(t)
	newOpts := func(tagger *FakeManualTagger, waitPersistence bool) testOpts {
		opts := workloadProfileTestOpts(storageDir, tagger)
		opts.anomalyDetectionEventCooldown = eventCooldown
		opts.profileReportingWaitPersistence = waitPersistence
		// the container runtime can exhaust the global open sampling rate before the test opens its file
		opts.eventSamplingOpenRateUnlimited = true
		return opts
	}
	trigger := func(t *testing.T, test *testModule, dockerInstance *dockerCmdWrapper, variants ...string) []workloadProfileAnomaly {
		return collectAnomalies(t, test, func() error {
			for _, et := range eventTypes {
				for _, variant := range variants {
					et.trigger(t, dockerInstance, variant)
				}
			}
			return nil
		}, dockerInstance)
	}

	// first run: the activities are learned without an anomaly until the first persistence
	var alertedBefore, alertedAfter time.Time
	func() {
		tagger := NewFakeManualTagger()
		test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(newOpts(tagger, true)))
		if err != nil {
			t.Fatal(err)
		}
		defer test.CloseTest()
		syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
		if err != nil {
			t.Fatal(err)
		}
		m, err := getManagerV2(test)
		if err != nil {
			t.Fatal(err)
		}

		dockerInstance, _ := startWorkloadProfileContainer(t, test, tagger, syscallTester, image, "v1")
		defer dockerInstance.stop()

		anomalies := trigger(t, test, dockerInstance, "known")
		for _, et := range eventTypes {
			require.False(t, et.hasAnomalyFor(anomalies, "known"), "no %s anomaly should be sent before the first persistence", et.name)
		}
		m.PersistAllProfiles()

		alertedBefore = time.Now()
		anomalies = trigger(t, test, dockerInstance, "new")
		alertedAfter = time.Now()
		for _, et := range eventTypes {
			require.True(t, et.hasAnomalyFor(anomalies, "new"), "a new %s activity should trigger an anomaly after the first persistence", et.name)
		}
		m.PersistAllProfiles()
	}()

	// second run: the profile is reloaded from the local storage, and reports right away
	tagger := NewFakeManualTagger()
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(newOpts(tagger, false)), withForceReload())
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()
	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}
	dockerInstance, _ := startWorkloadProfileContainer(t, test, tagger, syscallTester, image, "v1")

	anomalies := trigger(t, test, dockerInstance, "known", "new")
	require.Less(t, time.Since(alertedBefore), eventCooldown, "the repeats must run inside the event cooldown of the first run")
	for _, et := range eventTypes {
		assert.False(t, et.hasAnomalyFor(anomalies, "new"), "the %s activity alerted before the restart shouldn't trigger an anomaly during its event cooldown", et.name)
		assert.False(t, et.hasAnomalyFor(anomalies, "known"), "the %s activity learned without an anomaly shouldn't trigger one after the restart", et.name)
	}

	// the kernel sample keys of the repeats are released by the expiry ticker once the cooldown has expired
	time.Sleep(time.Until(alertedAfter.Add(eventCooldown + time.Second + workloadProfileCooldownExpiryPeriod)))

	// the cooldown is held by each profile node: a DNS resolution sends one request per query type (A and AAAA for
	// nslookup), and each request node alerts once
	anomalies = trigger(t, test, dockerInstance, "known", "new", "new")
	for _, et := range eventTypes {
		countPerNode := make(map[string]int)
		for _, anomaly := range anomalies {
			if anomaly.eventType == et.eventType && et.matchAnomaly(anomaly, "new") {
				countPerNode[workloadProfileAnomalyNode(anomaly)]++
			}
		}
		assert.NotEmpty(t, countPerNode, "the %s activity alerted before the restart should trigger an anomaly once its event cooldown has expired", et.name)
		for node, count := range countPerNode {
			assert.Equal(t, 1, count, "the %s activity alerted before the restart should trigger exactly one anomaly per node (%s) once its event cooldown has expired", et.name, node)
		}
		assert.False(t, et.hasAnomalyFor(anomalies, "known"), "the %s activity learned without an anomaly should stay quiet", et.name)
	}
}

var _ = declareInlineConfig(TestWorkloadProfileDedicatedNodeEviction)

// TestWorkloadProfileDedicatedNodeEviction checks that the inactive nodes are evicted from the profile while the node of a
// running process is kept, and that an evicted activity triggers an anomaly again.
func TestWorkloadProfileDedicatedNodeEviction(t *testing.T) {
	skipIfNoWorkloadProfileEnv(t)

	const evictionTimeout = 5 * time.Second

	tagger := NewFakeManualTagger()
	opts := workloadProfileTestOpts(t.TempDir(), tagger)
	opts.securityProfileNodeEvictionTimeout = evictionTimeout
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(opts))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}
	m, err := getManagerV2(test)
	if err != nil {
		t.Fatal(err)
	}

	for _, et := range workloadProfileEventTypes() {
		t.Run(et.name, func(t *testing.T) {
			et.skipIfUnsupported(t)

			dockerInstance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, newWorkloadProfileImage(), "v1")

			// a process alive during the eviction keeps its node
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			alive := dockerInstance.CommandContext(ctx, workloadProfileExecPath("alive"), []string{"sleep", "60"}, []string{})
			if err := alive.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				cancel()
				_ = alive.Wait()
			}()

			et.trigger(t, dockerInstance, "known")
			if _, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
				return et.hasNode(p, "known") && profileHasProcess(p, "wp-exec-alive")
			}); err != nil {
				t.Fatal(err)
			}

			time.Sleep(evictionTimeout + time.Second)
			m.EvictUnusedNodes()

			p := getWorkloadProfile(t, test, selector)
			if p == nil {
				t.Fatal("the profile shouldn't be removed by the node eviction")
			}
			assert.False(t, et.hasNode(p, "known"), "the inactive %s activity should be evicted", et.name)
			assert.True(t, profileHasProcess(p, "wp-exec-alive"), "the node of a running process shouldn't be evicted")

			anomalies := collectAnomalies(t, test, func() error {
				et.trigger(t, dockerInstance, "known")
				return nil
			}, dockerInstance)
			assert.True(t, et.hasAnomalyFor(anomalies, "known"), "an evicted %s activity should trigger an anomaly again", et.name)
		})
	}
}

// Path patterns

var _ = declareInlineConfig(TestWorkloadProfileDedicatedPathPatternsInsert)

// TestWorkloadProfileDedicatedPathPatternsInsert checks that the siblings of a directory with more children than the
// insert-time threshold are merged into a pattern node, and that a new sibling matching the pattern is known.
func TestWorkloadProfileDedicatedPathPatternsInsert(t *testing.T) {
	skipIfNoWorkloadProfileEnv(t)

	tagger := NewFakeManualTagger()
	opts := workloadProfileTestOpts(t.TempDir(), tagger)
	// the merge needs every open of the family: none can be dropped by the open sampling rate
	opts.eventSamplingOpenRateUnlimited = true
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(opts))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	dockerInstance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, newWorkloadProfileImage(), "v1")

	const dir = "/tmp/wp-patterns"
	mkdirInContainer(t, dockerInstance, dir)

	var family []string
	for i := 1; i <= activity_tree.DefaultPathPatternConfig().MaxChildren+1; i++ {
		family = append(family, fmt.Sprintf("%s/sess-%d", dir, i))
	}
	runUntilSentinel(t, test, dockerInstance, openInContainer(dockerInstance, family...), nil)

	p, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
		pattern := profileDirChildren(p, dir)["sess-<num>"]
		return pattern != nil && pattern.IsPattern
	})
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, []string{"sess-<num>"}, slices.Sorted(maps.Keys(profileDirChildren(p, dir))), "every sibling should be merged into the pattern node")

	anomalies := collectAnomalies(t, test, openInContainer(dockerInstance, dir+"/sess-42"), dockerInstance)
	assert.False(t, hasOpenAnomaly(anomalies, dir+"/sess-42"), "a new sibling matching the pattern shouldn't trigger an anomaly")

	anomalies = collectAnomalies(t, test, openInContainer(dockerInstance, dir+"/other"), dockerInstance)
	assert.True(t, hasOpenAnomaly(anomalies, dir+"/other"), "a new sibling not matching the pattern should trigger an anomaly")
}

var _ = declareInlineConfig(TestWorkloadProfileDedicatedPathPatternsReload)

// TestWorkloadProfileDedicatedPathPatternsReload checks that the siblings merged when a profile is persisted are still
// known after a restart, and that a file named like a pattern stays a literal entry, before and after the restart.
func TestWorkloadProfileDedicatedPathPatternsReload(t *testing.T) {
	skipIfNoWorkloadProfileEnv(t)

	const (
		jobsDir    = "/tmp/wp-patterns-jobs"
		literalDir = "/tmp/wp-patterns-literal"
	)
	storageDir := t.TempDir()
	image := newWorkloadProfileImage()
	newOpts := func(tagger *FakeManualTagger) testOpts {
		opts := workloadProfileTestOpts(storageDir, tagger)
		// the merge needs every open of the family: none can be dropped by the open sampling rate
		opts.eventSamplingOpenRateUnlimited = true
		return opts
	}

	// first run: learn a family of siblings and a file named like a pattern, then persist the profile
	func() {
		tagger := NewFakeManualTagger()
		test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(newOpts(tagger)))
		if err != nil {
			t.Fatal(err)
		}
		defer test.CloseTest()
		syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
		if err != nil {
			t.Fatal(err)
		}

		dockerInstance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, image, "v1")
		defer dockerInstance.stop()
		mkdirInContainer(t, dockerInstance, jobsDir, literalDir)

		runUntilSentinel(t, test, dockerInstance, openInContainer(dockerInstance, jobsDir+"/job-1.log", jobsDir+"/job-2.log", jobsDir+"/job-3.log", literalDir+"/<num>"), nil)
		if _, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
			return len(profileDirChildren(p, jobsDir)) == 3 && profileDirChildren(p, literalDir)["<num>"] != nil
		}); err != nil {
			t.Fatal(err)
		}

		anomalies := collectAnomalies(t, test, openInContainer(dockerInstance, literalDir+"/42"), dockerInstance)
		assert.True(t, hasOpenAnomaly(anomalies, literalDir+"/42"), "a file named like a pattern shouldn't match its siblings")

		m, err := getManagerV2(test)
		if err != nil {
			t.Fatal(err)
		}
		m.PersistAllProfiles()
		p := getWorkloadProfile(t, test, selector)
		if p == nil {
			t.Fatal("no profile after the persistence")
		}
		assert.Equal(t, []string{"job-<num>.log"}, slices.Sorted(maps.Keys(profileDirChildren(p, jobsDir))), "the siblings should be merged when the profile is persisted")
		literal := profileDirChildren(p, literalDir)["<num>"]
		assert.True(t, literal != nil && !literal.IsPattern, "a file named like a pattern should stay a literal entry")
	}()

	// second run: the profile is reloaded from the local storage for a new container of the image
	tagger := NewFakeManualTagger()
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(newOpts(tagger)), withForceReload())
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()
	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	dockerInstance, _ := startWorkloadProfileContainer(t, test, tagger, syscallTester, image, "v1")
	mkdirInContainer(t, dockerInstance, jobsDir, literalDir)

	// first: its anomaly shows that the detection runs, so that job-4.log raising none means the pattern was reloaded
	anomalies := collectAnomalies(t, test, openInContainer(dockerInstance, literalDir+"/43"), dockerInstance)
	assert.True(t, hasOpenAnomaly(anomalies, literalDir+"/43"), "a file named like a pattern shouldn't match its siblings after the restart")

	anomalies = collectAnomalies(t, test, openInContainer(dockerInstance, jobsDir+"/job-4.log"), dockerInstance)
	assert.False(t, hasOpenAnomaly(anomalies, jobsDir+"/job-4.log"), "a sibling matching a pattern merged before the restart shouldn't trigger an anomaly")
}

// mkdirInContainer creates the directories in the container
func mkdirInContainer(t *testing.T, dockerInstance *dockerCmdWrapper, dirs ...string) {
	t.Helper()
	if out, err := dockerInstance.Command("mkdir", append([]string{"-p"}, dirs...), []string{}).CombinedOutput(); err != nil {
		t.Fatalf("couldn't create %v: %v (%s)", dirs, err, string(out))
	}
}

// openInContainer returns an action opening the files, in a single run of the syscall tester of the container
func openInContainer(dockerInstance *dockerCmdWrapper, paths ...string) func() error {
	return func() error {
		args := append([]string{"open"}, paths...)
		if out, err := dockerInstance.Command(workloadProfileSyscallTester, args, []string{}).CombinedOutput(); err != nil {
			return fmt.Errorf("%s: %w", string(out), err)
		}
		return nil
	}
}

// hasOpenAnomaly returns true if one of the anomalies was triggered by an open of path
func hasOpenAnomaly(anomalies []workloadProfileAnomaly, path string) bool {
	for _, anomaly := range anomalies {
		if anomaly.eventType == model.FileOpenEventType && strings.Contains(anomaly.json, path+`"`) {
			return true
		}
	}
	return false
}
