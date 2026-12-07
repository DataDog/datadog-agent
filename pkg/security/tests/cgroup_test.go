// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && functionaltests

// Package tests holds tests related files
package tests

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/ebpf/kernel"
	"github.com/DataDog/datadog-agent/pkg/security/probe"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
)

type testCGroup struct {
	cgroupPath         string
	previousCGroupPath string
}

func (cg *testCGroup) enter() error {
	return os.WriteFile(cg.cgroupPath+"/cgroup.procs", []byte(strconv.Itoa(os.Getpid())), 0700)
}

func (cg *testCGroup) leave(t *testing.T) {
	if err := os.WriteFile("/sys/fs/cgroup"+cg.previousCGroupPath+"/cgroup.procs", []byte(strconv.Itoa(os.Getpid())), 0700); err != nil {
		if err := os.WriteFile("/sys/fs/cgroup/systemd"+cg.previousCGroupPath+"/cgroup.procs", []byte(strconv.Itoa(os.Getpid())), 0700); err != nil {
			t.Log(err)
			return
		}
	}
}

func (cg *testCGroup) remove(t *testing.T) {
	if err := os.Remove(cg.cgroupPath); err != nil {
		if content, err := os.ReadFile(cg.cgroupPath + "/cgroup.procs"); err == nil {
			t.Logf("Processes in cgroup: %s", string(content))
		}
	}
}

func (cg *testCGroup) create() error {
	return os.MkdirAll(cg.cgroupPath, 0700)
}

func newCGroup(name, kind string) (*testCGroup, error) {
	cgs, err := utils.GetProcControlGroups(uint32(os.Getpid()), uint32(os.Getpid()))
	if err != nil {
		return nil, err
	}

	var previousCGroupPath string
	for _, cg := range cgs {
		if len(cg.Controllers) == 1 && cg.Controllers[0] == "" {
			previousCGroupPath = cg.Path
			break
		}
		if previousCGroupPath == "" {
			previousCGroupPath = cg.Path
		} else if previousCGroupPath == "/" {
			previousCGroupPath = cg.Path
		}
		if slices.Contains(cg.Controllers, kind) || slices.Contains(cg.Controllers, "name="+kind) {
			previousCGroupPath = cg.Path
			break
		}
	}

	cgroupPath := "/sys/fs/cgroup/" + kind + "/" + name
	cg := &testCGroup{
		previousCGroupPath: previousCGroupPath,
		cgroupPath:         cgroupPath,
	}

	return cg, nil
}

func TestCGroup(t *testing.T) {
	if testEnvironment == DockerEnvironment {
		t.Skip("skipping cgroup ID test in docker")
	}

	SkipIfNotAvailable(t)

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_cgroup_id",
			Expression: `open.file.path == "{{.Root}}/test-open" && process.cgroup.id =~ "*/cg1"`,
		},
		{
			ID:         "test_cgroup_systemd",
			Expression: `open.file.path == "{{.Root}}/test-open2" && process.cgroup.id == "/system.slice/cws-test.service"`,
		},
	}
	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	testCGroup, err := newCGroup("cg1", "systemd")
	if err != nil {
		t.Fatal(err)
	}

	if err := testCGroup.create(); err != nil {
		t.Fatal(err)
	}
	defer testCGroup.remove(t)

	if err := testCGroup.enter(); err != nil {
		t.Fatal(err)
	}
	defer testCGroup.leave(t)

	testFile, testFilePtr, err := test.Path("test-open")
	if err != nil {
		t.Fatal(err)
	}

	testFile2, _, err := test.Path("test-open2")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("cgroup-id", func(t *testing.T) {
		test.WaitSignalFromRule(t, func() error {
			fd, _, errno := syscall.Syscall6(syscall.SYS_OPENAT, 0, uintptr(testFilePtr), syscall.O_CREAT, 0711, 0, 0)
			if errno != 0 {
				return error(errno)
			}
			return syscall.Close(int(fd))

		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_cgroup_id")
			assertFieldEqual(t, event, "open.file.path", testFile)
			assertFieldEqual(t, event, "process.container.id", "")
			assertFieldIsOneOf(t, event, "process.cgroup.id", []string{"/cg1", "/systemd/cg1"})
			assertFieldIsOneOf(t, event, "process.cgroup.version", []int{1, 2})

			test.validateOpenSchema(t, event)
		}, "test_cgroup_id")
	})

	t.Run("systemd", func(t *testing.T) {

		checkKernelCompatibility(t, "RHEL, SLES and Oracle kernels", func(kv *kernel.Version) bool {
			// TODO(lebauce): On the systems, systemd service creation doesn't trigger a cprocs write
			return kv.IsRH7Kernel() || kv.IsOracleUEKKernel() || kv.IsSLESKernel() || kv.IsOpenSUSELeapKernel()
		})

		test.WaitSignalFromRule(t, func() error {
			serviceUnit := `[Service]
Type=oneshot
ExecStart=/usr/bin/touch ` + testFile2
			if err := os.WriteFile("/etc/systemd/system/cws-test.service", []byte(serviceUnit), 0700); err != nil {
				return err
			}
			if err := exec.Command("systemctl", "daemon-reload").Run(); err != nil {
				return err
			}
			if err := exec.Command("systemctl", "start", "cws-test").Run(); err != nil {
				return err
			}
			if err := exec.Command("systemctl", "stop", "cws-test").Run(); err != nil {
				return err
			}
			if err := os.Remove("/etc/systemd/system/cws-test.service"); err != nil {
				return err
			}
			if err := exec.Command("systemctl", "daemon-reload").Run(); err != nil {
				return err
			}
			return nil
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_cgroup_systemd")
			assertFieldEqual(t, event, "open.file.path", testFile2)
			assertFieldNotEqual(t, event, "process.cgroup.id", "")

			test.validateOpenSchema(t, event)
		}, "test_cgroup_systemd")
	})
}

// TestCGroupKubernetesPodUID validates that kubelet-shaped cgroup paths populate
// process.container.pod_uid, and that the field is serialized in CWS events.
func TestCGroupKubernetesPodUID(t *testing.T) {
	if testEnvironment == DockerEnvironment {
		t.Skip("skipping cgroup Kubernetes pod UID test in docker")
	}

	SkipIfNotAvailable(t)

	const podUID = "48d25824-cbe2-4fdc-9928-5bb49e05473d"
	const systemdPodUID = "48d25824_cbe2_4fdc_9928_5bb49e05473d"
	const podCGroupName = "kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod" + systemdPodUID + ".slice"

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_cgroup_kubernetes_pod_uid",
			Expression: `open.file.path == "{{.Root}}/test-kubernetes-pod-uid" && process.container.pod_uid == "` + podUID + `"`,
		},
	}
	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.Close()

	testCGroup, err := newCGroup(podCGroupName, "systemd")
	if err != nil {
		t.Fatal(err)
	}

	if err := testCGroup.create(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		testCGroup.remove(t)
		_ = os.Remove("/sys/fs/cgroup/systemd/kubepods.slice/kubepods-burstable.slice")
		_ = os.Remove("/sys/fs/cgroup/systemd/kubepods.slice")
	}()

	if err := testCGroup.enter(); err != nil {
		t.Fatal(err)
	}
	defer testCGroup.leave(t)

	testFile, testFilePtr, err := test.Path("test-kubernetes-pod-uid")
	if err != nil {
		t.Fatal(err)
	}

	test.WaitSignalFromRule(t, func() error {
		fd, _, errno := syscall.Syscall6(syscall.SYS_OPENAT, 0, uintptr(testFilePtr), syscall.O_CREAT, 0711, 0, 0)
		if errno != 0 {
			return error(errno)
		}
		return syscall.Close(int(fd))
	}, func(event *model.Event, rule *rules.Rule) {
		assertTriggeredRule(t, rule, "test_cgroup_kubernetes_pod_uid")
		assertFieldEqual(t, event, "open.file.path", testFile)
		assertFieldEqual(t, event, "process.container.id", "")
		assertFieldEqual(t, event, "process.container.pod_uid", podUID)

		test.validateOpenSchema(t, event)
		validateSerializedPodUID(t, test, event, podUID)
	}, "test_cgroup_kubernetes_pod_uid")
}

func validateSerializedPodUID(t *testing.T, test *testModule, event *model.Event, podUID string) {
	t.Helper()

	serializedEvent, err := test.marshalEvent(event)
	require.NoError(t, err)

	type serializedContainer struct {
		PodUID string `json:"pod_uid"`
	}
	var payload struct {
		Container *serializedContainer `json:"container"`
		Process   struct {
			Container *serializedContainer `json:"container"`
		} `json:"process"`
	}
	require.NoError(t, json.Unmarshal([]byte(serializedEvent), &payload))

	require.NotNil(t, payload.Container)
	assert.Equal(t, podUID, payload.Container.PodUID)
	require.NotNil(t, payload.Process.Container)
	assert.Equal(t, podUID, payload.Process.Container.PodUID)
}

// TestCGroupECSTaskID validates that ECS task cgroup paths populate
// process.container.ecs_task_id, and that the field is serialized in CWS events.
func TestCGroupECSTaskID(t *testing.T) {
	if testEnvironment == DockerEnvironment {
		t.Skip("skipping cgroup ECS task ID test in docker")
	}

	SkipIfNotAvailable(t)

	const ecsTaskID = "409b8b89ccd746bdb9b5e03418406d96"
	const containerID = "c40dff48f1d53c3f07a50aa12bb9ae0e58c0927dc6b1d77e3f166784722642ad"

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_cgroup_ecs_task_id",
			Expression: `open.file.path == "{{.Root}}/test-ecs-task-id" && process.container.ecs_task_id == "` + ecsTaskID + `"`,
		},
	}
	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.Close()

	testCGroup, err := newCGroup("ecs/"+ecsTaskID+"/"+containerID, "systemd")
	if err != nil {
		t.Fatal(err)
	}

	if err := testCGroup.create(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		testCGroup.remove(t)
		_ = os.Remove("/sys/fs/cgroup/systemd/ecs/" + ecsTaskID)
		_ = os.Remove("/sys/fs/cgroup/systemd/ecs")
	}()

	if err := testCGroup.enter(); err != nil {
		t.Fatal(err)
	}
	defer testCGroup.leave(t)

	testFile, testFilePtr, err := test.Path("test-ecs-task-id")
	if err != nil {
		t.Fatal(err)
	}

	test.WaitSignalFromRule(t, func() error {
		fd, _, errno := syscall.Syscall6(syscall.SYS_OPENAT, 0, uintptr(testFilePtr), syscall.O_CREAT, 0711, 0, 0)
		if errno != 0 {
			return error(errno)
		}
		return syscall.Close(int(fd))
	}, func(event *model.Event, rule *rules.Rule) {
		assertTriggeredRule(t, rule, "test_cgroup_ecs_task_id")
		assertFieldEqual(t, event, "open.file.path", testFile)
		assertFieldEqual(t, event, "process.container.id", containerID)
		assertFieldEqual(t, event, "process.container.ecs_task_id", ecsTaskID)

		test.validateOpenSchema(t, event)
		validateSerializedECSTaskID(t, test, event, ecsTaskID)
	}, "test_cgroup_ecs_task_id")
}

func validateSerializedECSTaskID(t *testing.T, test *testModule, event *model.Event, ecsTaskID string) {
	t.Helper()

	serializedEvent, err := test.marshalEvent(event)
	require.NoError(t, err)

	type serializedContainer struct {
		ECSTaskID string `json:"ecs_task_id"`
	}
	var payload struct {
		Container *serializedContainer `json:"container"`
		Process   struct {
			Container *serializedContainer `json:"container"`
		} `json:"process"`
	}
	require.NoError(t, json.Unmarshal([]byte(serializedEvent), &payload))

	require.NotNil(t, payload.Container)
	assert.Equal(t, ecsTaskID, payload.Container.ECSTaskID)
	require.NotNil(t, payload.Process.Container)
	assert.Equal(t, ecsTaskID, payload.Process.Container.ECSTaskID)
}

// TestCGroupContainerForkNoExec validates that, in ebpfless mode, a child forked
// inside a container keeps the container ID before it execs. ebpfless process
// cache entries only have a cgroup ID, no cgroup path key.
func TestCGroupContainerForkNoExec(t *testing.T) {
	SkipIfNotAvailable(t)

	if !ebpfLessEnabled {
		t.Skip("ebpfless only")
	}

	const containerID = "e7a1c3b5d9f20486a1c3e5b7d9f0e2a4c6b8d0f1e3a5c7b9d2f4e6a8c0b1d3f5"

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_cgroup_container_fork_no_exec",
			Expression: `open.file.path == "/dev/null" && process.file.name == "syscall_tester" && process.is_thread && process.container.id == "` + containerID + `"`,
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

	testCGroup, err := newCGroup("docker-"+containerID+".scope", "systemd")
	if err != nil {
		t.Fatal(err)
	}

	if err := testCGroup.create(); err != nil {
		t.Fatal(err)
	}
	defer testCGroup.remove(t)

	if err := testCGroup.enter(); err != nil {
		t.Fatal(err)
	}
	defer testCGroup.leave(t)

	test.WaitSignalFromRule(t, func() error {
		_ = exec.Command(syscallTester, "fork").Run()
		return nil
	}, func(event *model.Event, rule *rules.Rule) {
		assertTriggeredRule(t, rule, "test_cgroup_container_fork_no_exec")
		assert.False(t, event.ProcessContext.IsExec, "process shouldn't be marked as being an exec")
		assertFieldEqual(t, event, "process.container.id", containerID)

		validateSerializedContainerID(t, test, event, containerID)
	}, "test_cgroup_container_fork_no_exec")
}

func validateSerializedContainerID(t *testing.T, test *testModule, event *model.Event, containerID string) {
	t.Helper()

	serializedEvent, err := test.marshalEvent(event)
	require.NoError(t, err)

	type serializedContainer struct {
		ID string `json:"id"`
	}
	var payload struct {
		Container *serializedContainer `json:"container"`
		Process   struct {
			Container *serializedContainer `json:"container"`
		} `json:"process"`
	}
	require.NoError(t, json.Unmarshal([]byte(serializedEvent), &payload))

	require.NotNil(t, payload.Container)
	assert.Equal(t, containerID, payload.Container.ID)
	require.NotNil(t, payload.Process.Container)
	assert.Equal(t, containerID, payload.Process.Container.ID)
}

// TestCGroupPropagation validates cgroup propagation when a process is born into
// a different cgroup via CLONE_INTO_CGROUP. The "open-event" subtest checks that
// the child's open is correctly attributed to the new cgroup; the
// "cgroup-write-fallback" subtest checks that the synthesized cgroup_write
// related event fires (the real cgroup_write tracepoint can't, since
// CLONE_INTO_CGROUP bypasses cgroup.procs).
func TestCGroupPropagation(t *testing.T) {
	if testEnvironment == DockerEnvironment {
		t.Skip("skipping cgroup propagation test in docker")
	}

	SkipIfNotAvailable(t)

	checkKernelCompatibility(t, "CLONE_INTO_CGROUP requires kernel >= 5.7", func(kv *kernel.Version) bool {
		return kv.Code < kernel.Kernel5_7
	})

	if !utils.IsPureCGroupV2Available() {
		t.Skip("cgroup v2 unified hierarchy not available")
	}

	cases := []struct {
		name       string
		ruleID     string
		expression string
		cgroupName string
		fileName   string
		validate   func(t *testing.T, test *testModule, event *model.Event, rule *rules.Rule, testFile string)
	}{
		{
			name:       "open-event",
			ruleID:     "test_cgroup_propagation",
			expression: `open.file.path == "{{.Root}}/test-cgroup-propagation" && process.cgroup.id =~ "*/cg-propagation"`,
			cgroupName: "cg-propagation",
			fileName:   "test-cgroup-propagation",
			validate: func(t *testing.T, test *testModule, event *model.Event, rule *rules.Rule, testFile string) {
				assertTriggeredRule(t, rule, "test_cgroup_propagation")
				assertFieldEqual(t, event, "open.file.path", testFile)
				assertFieldIsOneOf(t, event, "process.cgroup.id", []string{"/cg-propagation", "/systemd/cg-propagation"})
				test.validateOpenSchema(t, event)
			},
		},
		{
			name:       "cgroup-write-fallback",
			ruleID:     "test_cgroup_write_on_clone",
			expression: `cgroup_write.pid != 0 && process.cgroup.id =~ "*/cg-propagation-write"`,
			cgroupName: "cg-propagation-write",
			fileName:   "test-cgroup-write-on-clone",
			validate: func(t *testing.T, _ *testModule, event *model.Event, rule *rules.Rule, _ string) {
				assertTriggeredRule(t, rule, "test_cgroup_write_on_clone")
				assertFieldIsOneOf(t, event, "process.cgroup.id", []string{"/cg-propagation-write", "/systemd/cg-propagation-write"})
				validateProcessContext(t, event)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ruleDefs := []*rules.RuleDefinition{{ID: tc.ruleID, Expression: tc.expression}}

			test, err := newTestModule(t, nil, ruleDefs)
			if err != nil {
				t.Fatal(err)
			}
			defer test.CloseTest()

			targetCGroupPath := "/sys/fs/cgroup/" + tc.cgroupName
			if err := os.MkdirAll(targetCGroupPath, 0700); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(targetCGroupPath)

			testFile, _, err := test.Path(tc.fileName)
			if err != nil {
				t.Fatal(err)
			}

			syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
			if err != nil {
				t.Fatal(err)
			}

			test.WaitSignalFromRule(t, func() error {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				return runSyscallTesterFunc(ctx, t, syscallTester, "process-clone-into-cgroup", targetCGroupPath, testFile)
			}, func(event *model.Event, rule *rules.Rule) {
				tc.validate(t, test, event, rule, testFile)
			}, tc.ruleID)
		})
	}
}

func TestCGroupSnapshot(t *testing.T) {
	if testEnvironment == DockerEnvironment {
		t.Skip("skipping cgroup ID test in docker")
	}

	SkipIfNotAvailable(t)

	cfs := utils.DefaultCGroupFS()

	_, cgroupContext, _, err := cfs.FindCGroupContext(uint32(os.Getpid()), uint32(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}

	testCGroup, err := newCGroup("cg2", "systemd")
	if err != nil {
		t.Fatal(err)
	}

	if err := testCGroup.create(); err != nil {
		t.Fatal(err)
	}
	defer testCGroup.remove(t)

	if err := testCGroup.enter(); err != nil {
		t.Fatal(err)
	}
	defer testCGroup.leave(t)

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	var testsuiteStats unix.Stat_t
	if err := unix.Stat(executable, &testsuiteStats); err != nil {
		t.Fatal(err)
	}

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_cgroup_snapshot",
			Expression: `open.file.path == "{{.Root}}/test-open" && process.cgroup.id != ""`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	p, ok := test.probe.PlatformProbe.(*probe.EBPFProbe)
	if !ok {
		t.Skip("not supported")
	}

	testFile, _, err := test.Path("test-open")
	if err != nil {
		t.Fatal(err)
	}

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	var syscallTesterStats unix.Stat_t
	if err := unix.Stat(syscallTester, &syscallTesterStats); err != nil {
		t.Fatal(err)
	}

	var cmd *exec.Cmd
	test.WaitSignalFromRule(t, func() error {
		cmd = exec.Command(syscallTester, "open", testFile)
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}

		return nil
	}, func(event *model.Event, rule *rules.Rule) {
		assertTriggeredRule(t, rule, "test_cgroup_snapshot")
		test.validateOpenSchema(t, event)

		testsuiteEntry := p.Resolvers.ProcessResolver.Get(uint32(os.Getpid()))
		syscallTesterEntry := p.Resolvers.ProcessResolver.Get(uint32(cmd.Process.Pid))
		assert.NotNil(t, testsuiteEntry)
		assert.NotNil(t, syscallTesterEntry)

		// Check that testsuite has changed cgroup since its start
		assert.NotEqual(t, cgroupContext.CGroupID, testsuiteEntry.CGroup.CGroupID)
		assert.Equal(t, int(testsuiteEntry.Pid), os.Getpid())

		// Check that both testsuite and syscall tester share the same cgroup
		assert.Equal(t, testsuiteEntry.CGroup.CGroupID, syscallTesterEntry.CGroup.CGroupID)
		assert.Equal(t, testsuiteEntry.CGroup.CGroupPathKey, syscallTesterEntry.CGroup.CGroupPathKey)

		// Check that we have the right cgroup inode
		cgroupFS := utils.DefaultCGroupFS()
		_, _, cgroupSysFSPath, err := cgroupFS.FindCGroupContext(uint32(os.Getpid()), uint32(os.Getpid()))
		if err != nil {
			t.Error(err)
			return
		}

		var stats unix.Stat_t
		if err := unix.Stat(cgroupSysFSPath, &stats); err != nil {
			t.Error(err)
			return
		}
		assert.Equal(t, stats.Ino, testsuiteEntry.CGroup.CGroupPathKey.Inode)

		// Check we filled the kernel maps correctly with the same values than userspace for the testsuite process
		var newEntry *model.ProcessCacheEntry
		ebpfProbe := test.probe.PlatformProbe.(*probe.EBPFProbe)
		ebpfProbe.Resolvers.ProcessResolver.ResolveFromKernelMaps(uint32(os.Getpid()), uint32(os.Getpid()), testsuiteEntry.PPid, testsuiteStats.Ino, func(entry *model.ProcessCacheEntry, _ error) {
			newEntry = entry
		})
		assert.NotNil(t, newEntry)
		if newEntry != nil {
			assert.Equal(t, stats.Ino, newEntry.CGroup.CGroupPathKey.Inode)
		}

		// Check we filled the kernel maps correctly with the same values than userspace for the syscall tester process
		newEntry = nil
		ebpfProbe.Resolvers.ProcessResolver.ResolveFromKernelMaps(syscallTesterEntry.Pid, syscallTesterEntry.Pid, syscallTesterEntry.PPid, syscallTesterStats.Ino, func(entry *model.ProcessCacheEntry, _ error) {
			newEntry = entry
		})
		assert.NotNil(t, newEntry)
		if newEntry != nil {
			assert.Equal(t, stats.Ino, newEntry.CGroup.CGroupPathKey.Inode)
		}
	}, "test_cgroup_snapshot")
}

func TestCGroupVariables(t *testing.T) {
	SkipIfNotAvailable(t)

	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	checkKernelCompatibility(t, "broken containerd support on Suse 12", func(kv *kernel.Version) bool {
		return kv.IsSuse12Kernel()
	})

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_cgroup_set_variable",
			Expression: `process.cgroup.id != "" && open.file.path == "{{.Root}}/test-open"`,
			Actions: []*rules.ActionDefinition{
				{
					Set: &rules.SetDefinition{
						Scope: "cgroup",
						Value: 1,
						Name:  "foo",
					},
				},
			},
		},
		{
			ID:         "test_cgroup_check_variable",
			Expression: `process.cgroup.id != "" && open.file.path == "{{.Root}}/test-open2" && ${cgroup.foo} == 1`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	testFile, _, err := test.Path("test-open")
	if err != nil {
		t.Fatal(err)
	}

	testFile2, _, err := test.Path("test-open2")
	if err != nil {
		t.Fatal(err)
	}

	var wrapper cmdWrapper
	if ebpfLessEnabled {
		wrapper = newStdCmdWrapper()
	} else {
		dockerWrapper, err := newDockerCmdWrapper(t, test.Root(), test.Root(), "ubuntu", "")
		if err != nil {
			t.Fatalf("failed to start docker wrapper: %v", err)
		}
		wrapper = dockerWrapper
	}

	wrapper.Run(t, "cgroup-variables", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc("touch", []string{testFile}, nil)
			return cmd.Run()
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_cgroup_set_variable")
			assertFieldEqual(t, event, "open.file.path", testFile)
			assertFieldNotEmpty(t, event, "process.cgroup.id", "cgroup id shouldn't be empty")

			test.validateOpenSchema(t, event)
		}, "test_cgroup_set_variable")

		test.WaitSignalFromRule(t, func() error {
			cmd := cmdFunc("touch", []string{testFile2}, nil)
			return cmd.Run()
		}, func(event *model.Event, rule *rules.Rule) {
			assertTriggeredRule(t, rule, "test_cgroup_check_variable")
			assertFieldEqual(t, event, "open.file.path", testFile2)
			assertFieldNotEmpty(t, event, "process.cgroup.id", "cgroup id shouldn't be empty")

			test.validateOpenSchema(t, event)
		}, "test_cgroup_check_variable")
	})
}

func TestCGroupVariablesReleased(t *testing.T) {
	SkipIfNotAvailable(t)

	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	checkKernelCompatibility(t, "broken containerd support on Suse 12", func(kv *kernel.Version) bool {
		return kv.IsSuse12Kernel()
	})

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_cgroup_set_variable",
			Expression: `process.cgroup.id != "" && open.file.path == "/tmp/test-open"`,
			Actions: []*rules.ActionDefinition{
				{
					Set: &rules.SetDefinition{
						Scope: "cgroup",
						Value: 999,
						Name:  "bar",
					},
				},
			},
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	dockerWrapper, err := newDockerCmdWrapper(t, test.Root(), test.Root(), "ubuntu", "")
	if err != nil {
		t.Fatalf("failed to create docker wrapper: %v", err)
	}
	_, err = dockerWrapper.start()
	if err != nil {
		t.Fatalf("failed to start docker wrapper: %v", err)
	}

	test.WaitSignalFromRule(t, func() error {
		return dockerWrapper.Command("touch", []string{"/tmp/test-open"}, nil).Run()
	}, func(event *model.Event, rule *rules.Rule) {
		assertTriggeredRule(t, rule, "test_cgroup_set_variable")
		assertFieldEqual(t, event, "open.file.path", "/tmp/test-open")
		assertFieldNotEmpty(t, event, "process.cgroup.id", "cgroup id shouldn't be empty")

		variables := test.ruleEngine.GetRuleSet().GetScopedVariables(rules.ScopeCGroup, "bar")
		assert.NotNil(t, variables)
		assert.Contains(t, variables, event.ProcessContext.Process.CGroup.Hash())
		variable, ok := variables[event.ProcessContext.Process.CGroup.Hash()]
		assert.True(t, ok)
		value, ok := variable.GetValue()
		assert.True(t, ok)
		assert.Equal(t, 999, value.(int))
	}, "test_cgroup_set_variable")

	_, err = dockerWrapper.stop()
	if err != nil {
		t.Fatalf("failed to stop docker wrapper: %v", err)
	}

	time.Sleep(500 * time.Millisecond) // wait just a bit of time for the cgroup to be released

	variables := test.ruleEngine.GetRuleSet().GetScopedVariables(rules.ScopeCGroup, "bar")
	assert.NotNil(t, variables)
	assert.Len(t, variables, 0)
}

func TestCGroupWriteEvent(t *testing.T) {
	SkipIfNotAvailable(t)

	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	checkKernelCompatibility(t, "broken containerd support on Suse 12", func(kv *kernel.Version) bool {
		return kv.IsSuse12Kernel()
	})

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_cgroup_write_rule",
			Expression: `cgroup_write.file.path != ""`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	dockerWrapper, err := newDockerCmdWrapper(t, test.Root(), test.Root(), "ubuntu", "")
	if err != nil {
		t.Fatalf("failed to start docker wrapper: %v", err)
	}

	testFile, _, err := test.Path("test-cgroup-write")
	if err != nil {
		t.Fatal(err)
	}

	dockerWrapper.Run(t, "cgroup-write-event", func(t *testing.T, _ wrapperType, cmdFunc func(cmd string, args []string, envs []string) *exec.Cmd) {
		err := test.getSignalFromRule(t, func() error {
			cmd := cmdFunc("touch", []string{testFile}, nil)
			return cmd.Run()
		}, func(event *model.Event, rule *rules.Rule) error {
			path := event.FieldHandlers.ResolveFilePath(event, &event.CgroupWrite.File)
			if event.CgroupWrite.Pid == uint32(dockerWrapper.pid) || !strings.Contains(path, dockerWrapper.containerID) {
				return errSkipEvent
			}
			assertTriggeredRule(t, rule, "test_cgroup_write_rule")
			validateProcessContext(t, event)
			return nil
		}, "test_cgroup_write_rule")
		if err != nil {
			t.Fatal(err)
		}
	})
}

// TestCGroupFailedWrite checks that a cgroup migration rejected by the kernel doesn't
// change the cgroup context of the process
func TestCGroupFailedWrite(t *testing.T) {
	if testEnvironment == DockerEnvironment {
		t.Skip("skipping cgroup failed write test in docker")
	}

	SkipIfNotAvailable(t)

	if _, err := os.Stat("/sys/fs/cgroup/cgroup.subtree_control"); err != nil {
		t.Skip("cgroup v2 unified hierarchy is required")
	}

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         "test_cgroup_failed_write",
			Expression: `open.file.path == "{{.Root}}/test-open-failed-write"`,
		},
	}
	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	// a cgroup with domain controllers enabled for its children can't contain processes, writing
	// to its cgroup.procs file fails with EBUSY
	parentCGroupPath := "/sys/fs/cgroup/cws-failed-write"
	if err := os.Mkdir(parentCGroupPath, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(parentCGroupPath)

	if err := os.WriteFile(parentCGroupPath+"/cgroup.subtree_control", []byte("+memory"), 0700); err != nil {
		t.Skipf("failed to enable the memory controller: %v", err)
	}

	childCGroupPath := parentCGroupPath + "/child"
	if err := os.Mkdir(childCGroupPath, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(childCGroupPath)

	testFile, testFilePtr, err := test.Path("test-open-failed-write")
	if err != nil {
		t.Fatal(err)
	}

	test.WaitSignalFromRule(t, func() error {
		if err := os.WriteFile(parentCGroupPath+"/cgroup.procs", []byte(strconv.Itoa(os.Getpid())), 0700); err == nil {
			return errors.New("cgroup write should have failed")
		}

		fd, _, errno := syscall.Syscall6(syscall.SYS_OPENAT, 0, uintptr(testFilePtr), syscall.O_CREAT, 0711, 0, 0)
		if errno != 0 {
			return error(errno)
		}
		return syscall.Close(int(fd))
	}, func(event *model.Event, rule *rules.Rule) {
		assertTriggeredRule(t, rule, "test_cgroup_failed_write")
		assertFieldEqual(t, event, "open.file.path", testFile)
		assertFieldNotEqual(t, event, "process.cgroup.id", "/cws-failed-write")
	}, "test_cgroup_failed_write")
}
