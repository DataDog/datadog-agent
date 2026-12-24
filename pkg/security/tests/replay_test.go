// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && functionaltests

package tests

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.uber.org/atomic"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/ebpf/kernel"
	sprobe "github.com/DataDog/datadog-agent/pkg/security/probe"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model/sharedconsts"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
)

var _ = declareInlineConfig(TestReplay)

func TestReplay(t *testing.T) {
	SkipIfNotAvailable(t)

	t.Run("host-event", func(t *testing.T) {
		ruleDefs := []*rules.RuleDefinition{
			{
				ID:         "test_rule_replay_host",
				Expression: `exec.comm in ["testsuite"]`,
			},
		}

		gotEvent := atomic.NewBool(false)

		test, err := newTestModule(t, nil, ruleDefs, withStaticOpts(testOpts{
			ruleMatchHandler: func(testMod *testModule, e *model.Event, r *rules.Rule) {
				assertTriggeredRule(t, r, "test_rule_replay_host")
				testMod.validateExecSchema(t, e)
				validateProcessContext(t, e)

				// validate that pid 1 is reported as an exec
				ancestor := e.ProcessContext.Ancestor
				for ancestor != nil {
					if ancestor.Pid == 1 && !ancestor.IsExec {
						t.Errorf("pid1 should be reported as an Exec: %+v", e)
					}
					ancestor = ancestor.Ancestor
				}

				gotEvent.Store(true)
			},
		}))

		if err != nil {
			t.Fatal(err)
		}
		defer test.CloseTest()

		assert.Eventually(t, func() bool { return gotEvent.Load() }, 10*time.Second, 100*time.Millisecond, "didn't get the event from snapshot")
	})

	// A FUSE file system whose daemon hangs holds each walk into it: that of the
	// path of a file mapped ahead of the mount, and that of a script that a
	// process waits to read. The replay gives the mapped file to the rules, and
	// the script to the usage recorder, which waits for its stat.
	t.Run("hung-mount", func(t *testing.T) {
		if ebpfLessEnabled {
			t.Skip("requires the eBPF process snapshot")
		}
		if testEnvironment == DockerEnvironment || utils.Getpid() != uint32(os.Getpid()) {
			t.Skip("requires the test process PID to be visible through the host procfs")
		}

		dir := t.TempDir()
		lib, script := filepath.Join(dir, "libhung.so"), filepath.Join(dir, "daemon.sh")
		if err := os.WriteFile(lib, make([]byte, os.Getpagesize()), 0o755); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(lib)
		if err != nil {
			t.Fatal(err)
		}
		// The inode is 0 before Linux 4.11, which lacks statx, in the replayed
		// event too.
		var stat unix.Statx_t
		if err := unix.Statx(int(f.Fd()), "", unix.AT_EMPTY_PATH, unix.STATX_INO, &stat); err != nil && !errors.Is(err, unix.ENOSYS) {
			t.Fatal(err)
		}
		mapping, err := unix.Mmap(int(f.Fd()), 0, os.Getpagesize(), unix.PROT_READ|unix.PROT_EXEC, unix.MAP_PRIVATE)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unix.Munmap(mapping) }()

		fuse, err := unix.Open("/dev/fuse", unix.O_RDWR|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Skipf("requires FUSE: %v", err)
		}
		abort := sync.OnceFunc(func() { _ = unix.Close(fuse) })
		defer func() { _ = unix.Unmount(dir, unix.MNT_DETACH) }()
		defer abort()
		if err := unix.Mount("hung", dir, "fuse", 0, fmt.Sprintf("fd=%d,rootmode=40000,user_id=0,group_id=0", fuse)); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", script)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = cmd.Process.Kill()
			abort()
			_ = cmd.Wait()
		}()

		held := atomic.NewBool(false)
		timer := time.AfterFunc(3*time.Minute, func() {
			held.Store(true)
			abort()
		})
		defer timer.Stop()
		replayed := make(chan uint64, 1)
		test, err := newTestModule(t, nil, []*rules.RuleDefinition{{
			ID:         "test_rule_replay_hung_mount_mapping",
			Expression: fmt.Sprintf(`event.source == "replay" && open.file.path == "%s"`, lib),
		}, {
			ID:         "test_rule_replay_hung_mount",
			Expression: `open.file.path == "{{.Root}}/test-replay-hung-mount" && open.flags & O_CREAT != 0`,
		}}, withStaticOpts(testOpts{
			enableSBOMUsage: true,
			ruleMatchHandler: func(_ *testModule, e *model.Event, r *rules.Rule) {
				if r.ID == "test_rule_replay_hung_mount_mapping" {
					select {
					case replayed <- e.Open.File.Inode:
					default:
					}
				}
			},
		}))
		if err != nil {
			t.Fatal(err)
		}
		defer test.CloseTest()
		select {
		case inode := <-replayed:
			assert.Equal(t, stat.Ino, inode, "the replay gave another file for the mapping of %s", lib)
		case <-time.After(10 * time.Second):
			t.Errorf("the replay missed the mapping of %s", lib)
		}
		if err := test.reloadPolicies(); err != nil {
			t.Fatal(err)
		}
		file, _, err := test.Path("test-replay-hung-mount")
		if err != nil {
			t.Fatal(err)
		}
		test.WaitSignalFromRule(t, func() error {
			f, err := os.Create(file)
			if err != nil {
				return err
			}
			return f.Close()
		}, func(_ *model.Event, r *rules.Rule) {
			assertTriggeredRule(t, r, "test_rule_replay_hung_mount")
		}, "test_rule_replay_hung_mount")
		p, ok := test.probe.PlatformProbe.(*sprobe.EBPFProbe)
		if !ok {
			t.Fatal("the usage recorder runs with the eBPF probe")
		}
		assert.Equal(t, script, p.Resolvers.UsageRecorder.WaitingScripts()[uint32(cmd.Process.Pid)], "the replay missed the script of the process")
		assert.False(t, held.Load(), "a hung path held the replay")
	})

	t.Run("process-credentials", func(t *testing.T) {
		if ebpfLessEnabled {
			t.Skip("requires the eBPF process snapshot")
		}
		if testEnvironment == DockerEnvironment || utils.Getpid() != uint32(os.Getpid()) {
			t.Skip("requires the test process PID to be visible through the host procfs")
		}
		if os.Geteuid() != 0 {
			t.Skip("requires root to set process credentials")
		}

		const (
			uid   = 42401
			euid  = 0
			suid  = 42403
			fsuid = 42404
			gid   = 42501
			egid  = 0
			sgid  = 42503
			fsgid = 42504
		)
		// All values in each status line are distinct, so an incorrect index
		// in the UID/GID mapping cannot pass this test.

		// Start this process before the module so it can only enter the cache
		// through EBPFResolvers.Snapshot -> SyncCache -> enrichEventFromProcfs.
		syscallTester, err := syscallTesterFS.ReadFile("syscall_tester/bin/syscall_tester")
		if err != nil {
			t.Fatal(err)
		}
		snapshotTester := filepath.Join(t.TempDir(), "syscall_tester")
		if err := os.WriteFile(snapshotTester, syscallTester, 0o700); err != nil {
			t.Fatal(err)
		}

		snapshotArgs := []string{
			"snapshot-credentials",
			strconv.Itoa(uid), strconv.Itoa(euid), strconv.Itoa(suid), strconv.Itoa(fsuid),
			strconv.Itoa(gid), strconv.Itoa(egid), strconv.Itoa(sgid), strconv.Itoa(fsgid),
		}
		cmd := exec.Command(snapshotTester, snapshotArgs...)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})

		var expectedCredentials model.Credentials
		if !assert.Eventually(t, func() bool {
			var err error
			expectedCredentials, err = readProcSnapshotCredentials(uint32(cmd.Process.Pid))
			return err == nil &&
				expectedCredentials.UID == uid && expectedCredentials.EUID == euid && expectedCredentials.FSUID == fsuid &&
				expectedCredentials.GID == gid && expectedCredentials.EGID == egid && expectedCredentials.FSGID == fsgid
		}, time.Second, 10*time.Millisecond, "the credential test process was not configured") {
			return
		}

		expectedArgs := append([]string{snapshotTester}, snapshotArgs...)

		fileInfo, err := os.Stat(snapshotTester)
		if err != nil {
			t.Fatal(err)
		}
		fileStat, ok := fileInfo.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatalf("unexpected stat type %T", fileInfo.Sys())
		}

		ruleDefs := []*rules.RuleDefinition{
			{
				ID: "test_rule_replay_process_credentials",
				Expression: fmt.Sprintf(`event.source == "replay" && exec.pid == %d && exec.comm == "syscall_tester" &&
					process.uid == %d && process.euid == %d && process.fsuid == %d &&
					process.gid == %d && process.egid == %d && process.fsgid == %d`,
					cmd.Process.Pid, uid, euid, fsuid, gid, egid, fsgid),
			},
		}

		gotEvent := atomic.NewBool(false)
		test, err := newTestModule(t, nil, ruleDefs, withStaticOpts(testOpts{
			ruleMatchHandler: func(testMod *testModule, e *model.Event, r *rules.Rule) {
				assertTriggeredRule(t, r, "test_rule_replay_process_credentials")
				assert.Equal(t, model.EventSourceReplay, e.Source)
				assert.True(t, e.IsEventFromReplay())
				assert.Equal(t, uint32(model.ExecEventType), e.Type)
				assert.NotNil(t, e.ProcessCacheEntry)
				assert.Equal(t, uint64(model.ProcessCacheEntryFromSnapshot), e.ProcessContext.Source)
				assert.True(t, e.ProcessCacheEntry.IsExec)
				assert.Equal(t, uint32(cmd.Process.Pid), e.ProcessContext.Pid)
				assert.Equal(t, uint32(cmd.Process.Pid), e.ProcessContext.Tid)
				assert.Equal(t, uint32(os.Getpid()), e.ProcessContext.PPid)
				assert.Equal(t, snapshotTester, e.Exec.FileEvent.PathnameStr)
				assert.Equal(t, model.MountOriginProcfs, e.Exec.FileEvent.MountOrigin)
				assert.Equal(t, model.MountSourceSnapshot, e.Exec.FileEvent.MountSource)
				assert.Equal(t, uint64(fileStat.Ino), e.Exec.FileEvent.Inode)
				assert.Equal(t, uint32(fileStat.Uid), e.Exec.FileEvent.UID)
				assert.Equal(t, uint32(fileStat.Gid), e.Exec.FileEvent.GID)
				assertRights(t, e.Exec.FileEvent.Mode, uint16(fileStat.Mode)&0o1777)
				assert.Equal(t, expectedArgs, e.Exec.ArgsEntry.Values)
				assert.True(t, e.Exec.ForkTime.Equal(e.Exec.ExecTime))

				expectedAUID := expectedCredentials.AUID
				if parent := e.ProcessCacheEntry.Parent; parent != nil {
					parentAUID := parent.Credentials.AUID
					// Process-cache lineage currently treats an AUID of zero as
					// missing. Consequently, SetExecParent replaces a raw zero read
					// from procfs with its parent's AUID.
					if expectedAUID == 0 {
						expectedAUID = parentAUID
					}
				}
				assertFieldEqual(t, e, "process.uid", int(expectedCredentials.UID))
				assertFieldEqual(t, e, "process.euid", int(expectedCredentials.EUID))
				assertFieldEqual(t, e, "process.fsuid", int(expectedCredentials.FSUID))
				assertFieldEqual(t, e, "process.gid", int(expectedCredentials.GID))
				assertFieldEqual(t, e, "process.egid", int(expectedCredentials.EGID))
				assertFieldEqual(t, e, "process.fsgid", int(expectedCredentials.FSGID))
				assertFieldEqual(t, e, "process.auid", int(expectedAUID))
				assertFieldEqual(t, e, "process.cap_effective", int(expectedCredentials.CapEffective))
				assertFieldEqual(t, e, "process.cap_permitted", int(expectedCredentials.CapPermitted))

				assert.Equal(t, expectedCredentials.UID, e.Exec.Credentials.UID)
				assert.Equal(t, expectedCredentials.EUID, e.Exec.Credentials.EUID)
				assert.Equal(t, expectedCredentials.FSUID, e.Exec.Credentials.FSUID)
				assert.Equal(t, expectedCredentials.GID, e.Exec.Credentials.GID)
				assert.Equal(t, expectedCredentials.EGID, e.Exec.Credentials.EGID)
				assert.Equal(t, expectedCredentials.FSGID, e.Exec.Credentials.FSGID)
				assert.Equal(t, expectedAUID, e.Exec.Credentials.AUID)
				assert.Equal(t, expectedCredentials.CapEffective, e.Exec.Credentials.CapEffective)
				assert.Equal(t, expectedCredentials.CapPermitted, e.Exec.Credentials.CapPermitted)

				testMod.validateExecSchema(t, e)
				validateProcessContext(t, e)
				gotEvent.Store(true)
			},
		}))
		if err != nil {
			t.Fatal(err)
		}
		defer test.CloseTest()

		assert.Eventually(t, func() bool { return gotEvent.Load() }, 10*time.Second, 100*time.Millisecond, "didn't get the event from the process snapshot")
	})

	t.Run("container-event", func(t *testing.T) {
		ruleDefs := []*rules.RuleDefinition{
			{
				ID:         "test_rule_replay_container",
				Expression: `exec.comm in ["sleep"] && process.argv in ["123"] && process.container.id != ""`,
			},
		}

		if _, err := whichNonFatal("docker"); err != nil {
			t.Skip("Skip test where docker is unavailable")
		}

		checkKernelCompatibility(t, "broken containerd support on Suse 12", func(kv *kernel.Version) bool {
			return kv.IsSuse12Kernel()
		})

		dockerWrapper, err := newDockerCmdWrapper(t, "/tmp", "/tmp", "ubuntu", "")
		if err != nil {
			t.Fatalf("failed to create docker wrapper: %v", err)
		}

		if _, err := dockerWrapper.start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			output, err := dockerWrapper.stop()
			if err != nil {
				t.Errorf("failed to stop docker wrapper: %v\n%s", err, string(output))
			}
		})

		sleepCtx, cancel := context.WithCancel(context.Background())

		go func() {
			cmd := dockerWrapper.CommandContext(sleepCtx, "sh", []string{"-c", "sleep 123"}, nil)
			_ = cmd.Run()
		}()

		// wait a bit so that the command is running and captured by the snapshot
		time.Sleep(2 * time.Second)

		gotEvent := atomic.NewBool(false)

		test, err := newTestModule(t, nil, ruleDefs, withStaticOpts(testOpts{
			ruleMatchHandler: func(testMod *testModule, e *model.Event, r *rules.Rule) {
				assertTriggeredRule(t, r, "test_rule_replay_container")
				testMod.validateExecSchema(t, e)
				validateProcessContext(t, e)
				gotEvent.Store(true)
			},
		}))

		if err != nil {
			t.Fatal(err)
		}
		defer test.CloseTest()

		// make sure the cancel happens before the test module is closed
		defer cancel()

		assert.Eventually(t, func() bool { return gotEvent.Load() }, 10*time.Second, 100*time.Millisecond, "didn't get the event from snapshot")
	})

	t.Run("replay-event", func(t *testing.T) {
		ruleDefs := []*rules.RuleDefinition{
			{
				ID:         "test_rule_replay",
				Expression: `event.source == "replay" && exec.comm in ["sleep"]`,
			},
		}

		if _, err := whichNonFatal("docker"); err != nil {
			t.Skip("Skip test where docker is unavailable")
		}

		checkKernelCompatibility(t, "broken containerd support on Suse 12", func(kv *kernel.Version) bool {
			return kv.IsSuse12Kernel()
		})

		dockerWrapper, err := newDockerCmdWrapper(t, "/tmp", "/tmp", "ubuntu", "")
		if err != nil {
			t.Fatalf("failed to create docker wrapper: %v", err)
		}

		if _, err := dockerWrapper.start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			output, err := dockerWrapper.stop()
			if err != nil {
				t.Errorf("failed to stop docker wrapper: %v\n%s", err, string(output))
			}
		})

		var cmd *exec.Cmd
		go func() {
			cmd = dockerWrapper.Command("sh", []string{"-c", "sleep 123"}, nil)
			_ = cmd.Run()
		}()

		// wait a bit so that the command is running and captured by the snapshot
		time.Sleep(2 * time.Second)

		gotEvent := atomic.NewBool(false)

		test, err := newTestModule(t, nil, ruleDefs, withStaticOpts(testOpts{
			ruleMatchHandler: func(testMod *testModule, e *model.Event, r *rules.Rule) {
				assertTriggeredRule(t, r, "test_rule_replay")
				testMod.validateExecSchema(t, e)
				validateProcessContext(t, e)
				gotEvent.Store(true)
			},
		}))

		if err != nil {
			t.Fatal(err)
		}
		defer test.CloseTest()
		defer cmd.Cancel()

		assert.Eventually(t, func() bool { return gotEvent.Load() }, 10*time.Second, 100*time.Millisecond, "didn't get the event from replay")
	})

	t.Run("procfs-snapshot-load-module", func(t *testing.T) {
		if testEnvironment == DockerEnvironment {
			t.Skip("skipping kernel module snapshot test in docker")
		}

		// Make sure the module is loaded before the agent starts so that the
		// snapshot path picks it up. testModuleName is defined in
		// kernel_module_test.go (same package) and points at cifs by default.
		if _, err := loadModule(testModuleName); err != nil {
			t.Skipf("failed to load %s module: %v", testModuleName, err)
		}

		ruleDefs := []*rules.RuleDefinition{
			{
				ID: "test_rule_replay_load_module",
				Expression: fmt.Sprintf(
					`event.source == "replay" && load_module.name == "%s" && load_module.loaded_from_memory == false`,
					testModuleName,
				),
			},
		}

		gotEvent := atomic.NewBool(false)

		test, err := newTestModule(t, nil, ruleDefs, withStaticOpts(testOpts{
			ruleMatchHandler: func(_ *testModule, e *model.Event, r *rules.Rule) {
				assertTriggeredRule(t, r, "test_rule_replay_load_module")
				assert.Equal(t, uint64(model.ProcessCacheEntryFromUnknownLoader), e.ProcessContext.Source,
					"snapshot load_module events must be anchored on the synthetic unknown-loader PCE")
				gotEvent.Store(true)
			},
		}))
		if err != nil {
			t.Fatal(err)
		}
		defer test.CloseTest()

		assert.Eventually(t, func() bool { return gotEvent.Load() }, 10*time.Second, 100*time.Millisecond, "didn't get the load_module event from snapshot")
	})

	t.Run("procfs-snapshot-sysctl", func(t *testing.T) {
		checkKernelCompatibility(t, "missing cgroup/sysctl support", func(kv *kernel.Version) bool {
			mp, err := utils.GetCgroup2MountPoint()
			return !kv.HasCgroupSysctlSupportWithRingbuf() || err != nil || len(mp) == 0
		})

		// the value set before the module starts is only reported by the replay
		value, err := readSysctlValue("kernel/kptr_restrict")
		if err != nil {
			t.Fatalf("couldn't read kernel/kptr_restrict: %v", err)
		}
		value = strings.TrimSpace(value)

		ruleDefs := []*rules.RuleDefinition{
			{
				ID: "test_rule_replay_sysctl",
				Expression: fmt.Sprintf(
					`event.source == "replay" && sysctl.action == SYSCTL_READ && sysctl.name == "kernel/kptr_restrict" && sysctl.old_value == "%s" && sysctl.value == "%s"`,
					value, value,
				),
			},
		}

		gotEvent := atomic.NewBool(false)

		test, err := newTestModule(t, nil, ruleDefs, withStaticOpts(testOpts{
			ruleMatchHandler: func(_ *testModule, e *model.Event, r *rules.Rule) {
				assertTriggeredRule(t, r, "test_rule_replay_sysctl")
				assert.Equal(t, uint64(model.ProcessCacheEntryFromPlaceholder), e.ProcessContext.Source,
					"snapshot sysctl events must be anchored on a placeholder PCE")
				gotEvent.Store(true)
			},
		}))
		if err != nil {
			t.Fatal(err)
		}
		defer test.CloseTest()

		assert.Eventually(t, func() bool { return gotEvent.Load() }, 10*time.Second, 100*time.Millisecond, "didn't get the sysctl event from snapshot")
	})
}

// readProcSnapshotCredentials independently reads the credential fields used by
// enrichEventFromProcfs. It is intentionally based on /proc directly rather
// than gopsutil so the test detects a parsing or index-mapping regression.
func readProcSnapshotCredentials(pid uint32) (model.Credentials, error) {
	var (
		credentials                                  model.Credentials
		foundUID, foundGID, foundCapEff, foundCapPrm bool
	)

	status, err := os.ReadFile(utils.StatusPath(pid))
	if err != nil {
		return credentials, err
	}

	for _, line := range strings.Split(string(status), "\n") {
		name, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}

		switch name {
		case "Uid":
			ids, err := parseProcCredentialIDs(value)
			if err != nil {
				return credentials, fmt.Errorf("parse Uid: %w", err)
			}
			credentials.UID = ids[0]
			credentials.EUID = ids[1]
			credentials.FSUID = ids[3]
			foundUID = true
		case "Gid":
			ids, err := parseProcCredentialIDs(value)
			if err != nil {
				return credentials, fmt.Errorf("parse Gid: %w", err)
			}
			credentials.GID = ids[0]
			credentials.EGID = ids[1]
			credentials.FSGID = ids[3]
			foundGID = true
		case "CapEff":
			credentials.CapEffective, err = strconv.ParseUint(strings.TrimSpace(value), 16, 64)
			if err != nil {
				return credentials, fmt.Errorf("parse CapEff: %w", err)
			}
			foundCapEff = true
		case "CapPrm":
			credentials.CapPermitted, err = strconv.ParseUint(strings.TrimSpace(value), 16, 64)
			if err != nil {
				return credentials, fmt.Errorf("parse CapPrm: %w", err)
			}
			foundCapPrm = true
		}
	}

	if !foundUID || !foundGID || !foundCapEff || !foundCapPrm {
		return credentials, fmt.Errorf("missing credentials in %s", utils.StatusPath(pid))
	}

	loginUID, err := os.ReadFile(utils.LoginUIDPath(pid))
	if os.IsNotExist(err) {
		credentials.AUID = sharedconsts.AuditUIDUnset
		return credentials, nil
	}
	if err != nil {
		return credentials, err
	}

	auid, err := strconv.ParseUint(strings.TrimSpace(string(loginUID)), 10, 32)
	if err != nil {
		return credentials, fmt.Errorf("parse loginuid: %w", err)
	}
	credentials.AUID = uint32(auid)
	return credentials, nil
}

func parseProcCredentialIDs(value string) ([4]uint32, error) {
	var ids [4]uint32
	fields := strings.Fields(value)
	if len(fields) != len(ids) {
		return ids, fmt.Errorf("expected %d IDs, got %d", len(ids), len(fields))
	}

	for i, field := range fields {
		id, err := strconv.ParseUint(field, 10, 32)
		if err != nil {
			return ids, err
		}
		ids[i] = uint32(id)
	}
	return ids, nil
}
