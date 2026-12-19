// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && functionaltests

// Package tests holds tests related files
package tests

import (
	"context"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/ebpf/kernel"
	"github.com/DataDog/datadog-agent/pkg/security/probe"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
)

var _ = declare(TestCapabilitiesEvent, testOpts{
	capabilitiesMonitoringEnabled: true,
	// long enough that the flush-within-period case below can never be reported by the ticker
	capabilitiesMonitoringPeriod: 30 * time.Second,
})

func TestCapabilitiesEvent(t *testing.T) {
	SkipIfNotAvailable(t)
	// skip tests if we are running within a container
	if testEnvironment == DockerEnvironment {
		t.Skip("Skip test spawning docker containers on docker")
	}
	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}
	checkKernelCompatibility(t, "Missing bpf_for_each_map_elem helper", func(kv *kernel.Version) bool {
		return !kv.HasBPFForEachMapElemHelper()
	})

	checkKernelCompatibility(t, "broken containerd support on Suse 12", func(kv *kernel.Version) bool {
		return kv.IsSuse12Kernel()
	})

	checkKernelCompatibility(t, "no override_creds/restore_creds", func(kv *kernel.Version) bool {
		return !probe.IsCapabilitiesMonitoringSupported(kv)
	})

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_capabilities_used_exec_flush",
			Expression: `capabilities.used == CAP_SYS_CHROOT && process.file.name == "syscall_tester"`,
		},
		{
			ID:         "test_capabilities_used_exec_flush_other_binary",
			Expression: `capabilities.used == CAP_SETGID && process.file.name == "syscall_tester"`,
		},
		{
			ID:         "test_capabilities_attempted_exit_flush",
			Expression: `capabilities.attempted == CAP_SYS_PACCT && process.file.name == "syscall_tester"`,
		},
		{
			ID:         "test_capabilities_used_periodic_flush",
			Expression: `capabilities.used == CAP_CHOWN && process.file.name == "syscall_tester"`,
		},
		{
			ID:         "test_capabilities_host_userns_capable",
			Expression: `capabilities.used_host_userns == CAP_MKNOD && process.file.name == "syscall_tester"`,
		},
		{
			ID:         "test_capabilities_host_userns_netlink_capable",
			Expression: `capabilities.used_host_userns == CAP_AUDIT_WRITE && process.file.name == "syscall_tester"`,
		},
		{
			ID:         "test_capabilities_noaudit_check_failed",
			Expression: `capabilities.used == CAP_SYS_CHROOT && process.file.name == "syscall_tester" && process.argv in ["read-other-uid-proc-stat"]`,
		},
		{
			ID:         "test_capabilities_noaudit_check_succeeded",
			Expression: `capabilities.used & CAP_SYS_PTRACE > 0 && process.file.name == "syscall_tester"`,
		},
		{
			ID:         "test_capabilities_flush_within_period_first_report",
			Expression: `capabilities.attempted == CAP_SETUID && process.file.name == "syscall_tester"`,
		},
		{
			ID:         "test_capabilities_flush_within_period",
			Expression: `capabilities.attempted & CAP_SETUID > 0 && capabilities.attempted & CAP_SYS_PACCT > 0 && process.file.name == "syscall_tester"`,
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

	t.Run("used-exec-flush", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			return dockerInstance.Command(syscallTester, []string{"chroot", "/", ";", "self-exec", "self-exec", "check"}, []string{}).Run()
		}, func(event *model.Event, rule *rules.Rule) {
			assert.Equal(t, "capabilities", event.GetType(), "wrong event type")
			assert.Equal(t, "test_capabilities_used_exec_flush", rule.ID, "wrong rule ID")
			assert.Equal(t, uint64(1<<unix.CAP_SYS_CHROOT), event.CapabilitiesUsage.Attempted, "wrong capabilities attempted")
			assert.Equal(t, uint64(1<<unix.CAP_SYS_CHROOT), event.CapabilitiesUsage.Used, "wrong capabilities used")
			assert.Equal(t, uint64(1<<unix.CAP_SYS_CHROOT), event.ProcessCacheEntry.CapsAttempted&(1<<unix.CAP_SYS_CHROOT), "capabilities attempted should contain CAP_SYS_CHROOT")
			assert.Equal(t, uint64(1<<unix.CAP_SYS_CHROOT), event.ProcessCacheEntry.CapsUsed&(1<<unix.CAP_SYS_CHROOT), "capabilities used should contain CAP_SYS_CHROOT")
			// chroot goes through ns_capable(current_user_ns()), which follows the process into a
			// user namespace, so it must not show up as used in the initial one
			assert.Zero(t, event.CapabilitiesUsage.UsedHostUserNS, "CAP_SYS_CHROOT is not checked against the initial user namespace")
			assert.Zero(t, event.CapabilitiesUsage.AttemptedHostUserNS, "CAP_SYS_CHROOT is not checked against the initial user namespace")
		}, "test_capabilities_used_exec_flush")
	})

	// the exec flush runs once the new program image is in place: /proc, comm and the
	// kernel maps already describe the new program, so a resolver cache miss must drop
	// the event rather than report the usage against the program that took over the pid
	t.Run("used-exec-flush-other-binary", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			return dockerInstance.Command(syscallTester, []string{"setregid", ";", "exec", "/bin/sleep", "2"}, []string{}).Run()
		}, func(event *model.Event, rule *rules.Rule) {
			assert.Equal(t, "capabilities", event.GetType(), "wrong event type")
			assert.Equal(t, "test_capabilities_used_exec_flush_other_binary", rule.ID, "wrong rule ID")
			assert.Equal(t, uint64(1<<unix.CAP_SETGID), event.CapabilitiesUsage.Attempted, "wrong capabilities attempted")
			assert.Equal(t, uint64(1<<unix.CAP_SETGID), event.CapabilitiesUsage.Used, "wrong capabilities used")
			assert.Equal(t, "syscall_tester", event.ProcessContext.FileEvent.BasenameStr, "capabilities usage must be reported against the program that used them")
			// same here, the CAP_SETGID cap is only checked against the user namespace of the process so it should not show in the host userns fields.
			assert.Zero(t, event.CapabilitiesUsage.UsedHostUserNS, "CAP_SETGID is not checked against the initial user namespace")
			assert.Zero(t, event.CapabilitiesUsage.AttemptedHostUserNS, "CAP_SETGID is not checked against the initial user namespace")
		}, "test_capabilities_used_exec_flush_other_binary")
	})

	t.Run("attempted-exit-flush", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			_ = dockerInstance.Command(syscallTester, []string{"acct"}, []string{}).Run()
			// ignore the error here because the command is expected to fail
			return nil
		}, func(event *model.Event, rule *rules.Rule) {
			assert.Equal(t, "capabilities", event.GetType(), "wrong event type")
			assert.Equal(t, "test_capabilities_attempted_exit_flush", rule.ID, "wrong rule ID")
			assert.Equal(t, uint64(1<<unix.CAP_SYS_PACCT), event.CapabilitiesUsage.Attempted, "wrong capabilities attempted")
			assert.Equal(t, uint64(0), event.CapabilitiesUsage.Used, "wrong capabilities used")
			assert.Equal(t, uint64(1<<unix.CAP_SYS_PACCT), event.ProcessCacheEntry.CapsAttempted&(1<<unix.CAP_SYS_PACCT), "capabilities attempted should contain CAP_SYS_PACCT")
			assert.Equal(t, uint64(0), event.ProcessCacheEntry.CapsUsed&(1<<unix.CAP_SYS_PACCT), "capabilities used shouldn't contain CAP_SYS_PACCT")
			// CAP_SYS_PACCT is actually checked against the initial user namespace, but do not assert host userns fields here as this is not the goal of this test
		}, "test_capabilities_attempted_exit_flush")
	})

	t.Run("used-periodic-flush", func(t *testing.T) {
		var syscallTesterCmd *exec.Cmd
		defer func() {
			if syscallTesterCmd != nil {
				if syscallTesterCmd.Process != nil {
					_ = syscallTesterCmd.Process.Kill()
				}
				if err := syscallTesterCmd.Wait(); err != nil {
					t.Logf("syscall_tester command terminated: %v", err)
				}
			}
		}()
		test.WaitSignalFromRule(t, func() error {
			syscallTesterCmd = dockerInstance.Command(syscallTester, []string{"chown", "/etc/profile", "1001", "1001", ";", "pause"}, []string{})
			return syscallTesterCmd.Start()
		}, func(event *model.Event, rule *rules.Rule) {
			assert.Equal(t, "capabilities", event.GetType(), "wrong event type")
			assert.Equal(t, "test_capabilities_used_periodic_flush", rule.ID, "wrong rule ID")
			assert.Equal(t, uint64(1<<unix.CAP_CHOWN), event.CapabilitiesUsage.Attempted, "wrong capabilities attempted")
			assert.Equal(t, uint64(1<<unix.CAP_CHOWN), event.CapabilitiesUsage.Used, "wrong capabilities used")
			assert.Equal(t, uint64(1<<unix.CAP_CHOWN), event.ProcessCacheEntry.CapsAttempted&(1<<unix.CAP_CHOWN), "capabilities attempted should contain CAP_CHOWN")
			assert.Equal(t, uint64(1<<unix.CAP_CHOWN), event.ProcessCacheEntry.CapsUsed&(1<<unix.CAP_CHOWN), "capabilities used should contain CAP_CHOWN")
			assert.Zero(t, event.CapabilitiesUsage.UsedHostUserNS, "CAP_CHOWN is not checked against the initial user namespace")
			assert.Zero(t, event.CapabilitiesUsage.AttemptedHostUserNS, "CAP_CHOWN is not checked against the initial user namespace")
		}, "test_capabilities_used_periodic_flush")
	})

	// vfs_mknod gates character devices on capable(CAP_MKNOD) and docker grants CAP_MKNOD
	t.Run("host-userns-capable", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			return dockerInstance.Command(syscallTester, []string{"mknod-chardev", "/tmp/cws-caps-mknod"}, []string{}).Run()
		}, func(event *model.Event, rule *rules.Rule) {
			assert.Equal(t, "capabilities", event.GetType(), "wrong event type")
			assert.Equal(t, "test_capabilities_host_userns_capable", rule.ID, "wrong rule ID")
			assert.Equal(t, uint64(1<<unix.CAP_MKNOD), event.CapabilitiesUsage.Used, "wrong capabilities used")
			assert.Equal(t, uint64(1<<unix.CAP_MKNOD), event.CapabilitiesUsage.Attempted, "wrong capabilities attempted")
			assert.Equal(t, uint64(1<<unix.CAP_MKNOD), event.CapabilitiesUsage.UsedHostUserNS, "wrong capabilities used in the initial user namespace")
			assert.Equal(t, uint64(1<<unix.CAP_MKNOD), event.CapabilitiesUsage.AttemptedHostUserNS, "wrong capabilities attempted in the initial user namespace")
			assert.Equal(t, uint64(1<<unix.CAP_MKNOD), event.ProcessCacheEntry.CapsUsed&(1<<unix.CAP_MKNOD), "wrong capabilities used")
			assert.Equal(t, uint64(1<<unix.CAP_MKNOD), event.ProcessCacheEntry.CapsAttempted&(1<<unix.CAP_MKNOD), "wrong capabilities attempted")
			assert.Equal(t, uint64(1<<unix.CAP_MKNOD), event.ProcessCacheEntry.CapsUsedHostUserNS&(1<<unix.CAP_MKNOD), "wrong capabilities used in the initial user namespace")
			assert.Equal(t, uint64(1<<unix.CAP_MKNOD), event.ProcessCacheEntry.CapsAttemptedHostUserNS&(1<<unix.CAP_MKNOD), "wrong capabilities attempted in the initial user namespace")
		}, "test_capabilities_host_userns_capable")
	})

	// netlink_capable() reaches the same initial-namespace check without going through capable(),
	// and docker grants CAP_AUDIT_WRITE, which is checked by the AUDIT_USER netlink message
	t.Run("host-userns-netlink-capable", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			return dockerInstance.Command(syscallTester, []string{"netlink-audit-user"}, []string{}).Run()
		}, func(event *model.Event, rule *rules.Rule) {
			assert.Equal(t, "capabilities", event.GetType(), "wrong event type")
			assert.Equal(t, "test_capabilities_host_userns_netlink_capable", rule.ID, "wrong rule ID")
			assert.Equal(t, uint64(1<<unix.CAP_AUDIT_WRITE), event.CapabilitiesUsage.Used, "wrong capabilities used")
			assert.Equal(t, uint64(1<<unix.CAP_AUDIT_WRITE), event.CapabilitiesUsage.Attempted, "wrong capabilities attempted")
			assert.Equal(t, uint64(1<<unix.CAP_AUDIT_WRITE), event.CapabilitiesUsage.UsedHostUserNS, "wrong capabilities used in the initial user namespace")
			assert.Equal(t, uint64(1<<unix.CAP_AUDIT_WRITE), event.CapabilitiesUsage.AttemptedHostUserNS, "wrong capabilities attempted in the initial user namespace")
			assert.Equal(t, uint64(1<<unix.CAP_AUDIT_WRITE), event.ProcessCacheEntry.CapsUsed&(1<<unix.CAP_AUDIT_WRITE), "wrong capabilities used")
			assert.Equal(t, uint64(1<<unix.CAP_AUDIT_WRITE), event.ProcessCacheEntry.CapsAttempted&(1<<unix.CAP_AUDIT_WRITE), "wrong capabilities attempted")
			assert.Equal(t, uint64(1<<unix.CAP_AUDIT_WRITE), event.ProcessCacheEntry.CapsUsedHostUserNS&(1<<unix.CAP_AUDIT_WRITE), "wrong capabilities used in the initial user namespace")
			assert.Equal(t, uint64(1<<unix.CAP_AUDIT_WRITE), event.ProcessCacheEntry.CapsAttemptedHostUserNS&(1<<unix.CAP_AUDIT_WRITE), "wrong capabilities attempted in the initial user namespace")
		}, "test_capabilities_host_userns_netlink_capable")
	})

	// ptrace_may_access(PTRACE_MODE_NOAUDIT) checks CAP_SYS_PTRACE with CAP_OPT_NOAUDIT, which the process
	// drops first (the test containers are granted it): the failure is expected by the kernel and must
	// not be reported as an attempted capability
	t.Run("noaudit-check-failed", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			return dockerInstance.Command(syscallTester, []string{"read-other-uid-proc-stat", "drop-cap-sys-ptrace", ";", "chroot", "/"}, []string{}).Run()
		}, func(event *model.Event, rule *rules.Rule) {
			assert.Equal(t, "capabilities", event.GetType(), "wrong event type")
			assert.Equal(t, "test_capabilities_noaudit_check_failed", rule.ID, "wrong rule ID")
			assert.Equal(t, uint64(1<<unix.CAP_SYS_CHROOT), event.CapabilitiesUsage.Attempted, "a failed CAP_OPT_NOAUDIT check must not be reported as attempted")
			assert.Equal(t, uint64(1<<unix.CAP_SYS_CHROOT), event.CapabilitiesUsage.Used, "wrong capabilities used")
			assert.Zero(t, event.ProcessCacheEntry.CapsAttempted&(1<<unix.CAP_SYS_PTRACE), "a failed CAP_OPT_NOAUDIT check must not be reported as attempted")
		}, "test_capabilities_noaudit_check_failed")
	})

	// on the host, the same CAP_OPT_NOAUDIT check succeeds: it is then reported as both attempted and used
	t.Run("noaudit-check-succeeded", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			return runSyscallTesterFunc(context.Background(), t, syscallTester, "read-other-uid-proc-stat")
		}, func(event *model.Event, rule *rules.Rule) {
			assert.Equal(t, "capabilities", event.GetType(), "wrong event type")
			assert.Equal(t, "test_capabilities_noaudit_check_succeeded", rule.ID, "wrong rule ID")
			assert.Equal(t, uint64(1<<unix.CAP_SYS_PTRACE), event.CapabilitiesUsage.Attempted&(1<<unix.CAP_SYS_PTRACE), "a successful CAP_OPT_NOAUDIT check must be reported as attempted")
			assert.Equal(t, uint64(1<<unix.CAP_SYS_PTRACE), event.CapabilitiesUsage.Used&(1<<unix.CAP_SYS_PTRACE), "a successful CAP_OPT_NOAUDIT check must be reported as used")
		}, "test_capabilities_noaudit_check_succeeded")
	})

	// the monitoring period rate-limits the periodic ticker only: once the ticker has reported an
	// entry, a flush still has to report whatever was recorded since, even within the same period
	t.Run("flush-within-period", func(t *testing.T) {
		var syscallTesterCmd *exec.Cmd
		defer func() {
			if syscallTesterCmd != nil {
				// acct is expected to fail
				if err := syscallTesterCmd.Wait(); err != nil {
					t.Logf("syscall_tester command terminated: %v", err)
				}
			}
		}()

		// capabilities accumulate, so an attempted set holding CAP_SETUID alone can only have been
		// reported before acct ran: receiving it is what proves the period was already armed when
		// CAP_SYS_PACCT was recorded. The sleep only has to outlast one tick of the reporting
		// ticker, so that acct cannot race that first report.
		test.WaitSignalFromRule(t, func() error {
			syscallTesterCmd = dockerInstance.Command(syscallTester, []string{"setreuid", ";", "sleep", "2", ";", "acct"}, []string{})
			return syscallTesterCmd.Start()
		}, func(event *model.Event, rule *rules.Rule) {
			assert.Equal(t, "capabilities", event.GetType(), "wrong event type")
			assert.Equal(t, "test_capabilities_flush_within_period_first_report", rule.ID, "wrong rule ID")
			assert.Equal(t, uint64(1<<unix.CAP_SETUID), event.CapabilitiesUsage.Attempted, "wrong capabilities attempted")
		}, "test_capabilities_flush_within_period_first_report")

		test.WaitSignalFromRule(t, func() error {
			return nil
		}, func(event *model.Event, rule *rules.Rule) {
			assert.Equal(t, "capabilities", event.GetType(), "wrong event type")
			assert.Equal(t, "test_capabilities_flush_within_period", rule.ID, "wrong rule ID")
			assert.Equal(t, uint64(1<<unix.CAP_SETUID|1<<unix.CAP_SYS_PACCT), event.CapabilitiesUsage.Attempted, "wrong capabilities attempted")
			assert.Equal(t, uint64(1<<unix.CAP_SETUID), event.CapabilitiesUsage.Used, "wrong capabilities used")
		}, "test_capabilities_flush_within_period")
	})
}
