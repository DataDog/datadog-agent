// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && functionaltests

// Package tests holds tests related files
package tests

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/ebpf/kernel"
	"github.com/DataDog/datadog-agent/pkg/security/probe"
	"github.com/DataDog/datadog-agent/pkg/security/proto/api"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
)

var _ = declareInlineConfig(TestSecurityProfileV2Mounts)

func TestSecurityProfileV2Mounts(t *testing.T) {
	t.Skip("skipped until the test is fixed, then it will be reintroduced")

	SkipIfNotAvailable(t)

	if testEnvironment == DockerEnvironment {
		t.Skip("Skip test spawning docker containers on docker")
	}
	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	checkKernelCompatibility(t, "RHEL, SLES and Oracle kernels", func(kv *kernel.Version) bool {
		return kv.IsRH7Kernel() || kv.IsOracleUEKKernel() || kv.IsSLESKernel()
	})

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(testOpts{
		enableSecurityProfile: true,
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	proc1Dir := filepath.Join(test.Root(), "proc1")
	if err := os.MkdirAll(proc1Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount("/proc/1", proc1Dir, "", unix.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = unix.Unmount(proc1Dir, unix.MNT_DETACH)
	}()

	dockerInstance, err := test.StartADocker()
	if err != nil {
		t.Fatal(err)
	}
	defer dockerInstance.stop()

	cmd := dockerInstance.Command("sleep", []string{"1"}, []string{})
	if _, err = cmd.CombinedOutput(); err != nil {
		t.Fatal(err)
	}

	p := test.probe.PlatformProbe.(*probe.EBPFProbe)
	tags, err := p.Resolvers.TagsResolver.ResolveWithErr(containerutils.ContainerID(dockerInstance.containerID))
	if err != nil {
		t.Fatal(err)
	}
	selector := &api.WorkloadSelectorMessage{Name: utils.GetTagValue("image_name", tags), Tag: "*"}

	// The workload never setns's, so every mount it reports lives in its base mount
	// namespace and must be flagged accordingly in the saved V2 profile.
	assert.Eventually(t, func() bool {
		msg, err := p.GetProfileManager().SaveSecurityProfile(&api.SecurityProfileSaveParams{Selector: selector})
		if err != nil || msg.GetError() != "" {
			return false
		}
		defer os.Remove(msg.GetFile())

		prof, err := DecodeSecurityProfile(msg.GetFile())
		if err != nil {
			return false
		}
		if len(prof.ActivityTree.Mounts) == 0 {
			return false
		}
		for _, mn := range prof.ActivityTree.Mounts {
			if !mn.InBaseNamespace {
				return false
			}
		}
		return true
	}, 30*time.Second, 500*time.Millisecond, "the workload mounts should be recorded in the base namespace")

	hostOnlyMount := t.TempDir()
	if err := unix.Mount("tmpfs", hostOnlyMount, "tmpfs", 0, ""); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = unix.Unmount(hostOnlyMount, unix.MNT_DETACH)
	}()

	setnsCmd := exec.Command("docker", "exec", "--privileged", dockerInstance.containerName, "nsenter", "--mount="+filepath.Join(proc1Dir, "ns/mnt"), "sleep", "1")
	if out, err := setnsCmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to nsenter host mount namespace: %v (%s)", err, string(out))
	}

	assert.Eventually(t, func() bool {
		msg, err := p.GetProfileManager().SaveSecurityProfile(&api.SecurityProfileSaveParams{Selector: selector})
		if err != nil || msg.GetError() != "" {
			return false
		}
		defer os.Remove(msg.GetFile())

		prof, err := DecodeSecurityProfile(msg.GetFile())
		if err != nil {
			return false
		}
		foundHostMount := false
		foundBaseMount := false
		for _, mn := range prof.ActivityTree.Mounts {
			if mn.MountPoint == hostOnlyMount {
				if mn.InBaseNamespace {
					return false
				}
				foundHostMount = true
			} else if mn.InBaseNamespace {
				foundBaseMount = true
			}
		}
		return foundHostMount && foundBaseMount
	}, 30*time.Second, 500*time.Millisecond, "mounts from a foreign namespace entered via setns should be seeded with base_namespace=false")
}

var _ = declareInlineConfig(TestSecurityProfileV2MountWritten)

func TestSecurityProfileV2MountWritten(t *testing.T) {
	SkipIfNotAvailable(t)

	if testEnvironment == DockerEnvironment {
		t.Skip("Skip test spawning docker containers on docker")
	}
	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	checkKernelCompatibility(t, "RHEL, SLES and Oracle kernels", func(kv *kernel.Version) bool {
		return kv.IsRH7Kernel() || kv.IsOracleUEKKernel() || kv.IsSLESKernel()
	})

	mountTmpfs := func() string {
		dir := t.TempDir()
		if err := unix.Mount("tmpfs", dir, "tmpfs", 0, ""); err != nil {
			t.Fatalf("failed to mount tmpfs at %s: %v", dir, err)
		}
		t.Cleanup(func() {
			_ = unix.Unmount(dir, unix.MNT_DETACH)
		})
		return dir
	}

	roDir := mountTmpfs()
	if err := os.WriteFile(filepath.Join(roDir, "readme"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mkdirDir := mountTmpfs()
	unlinkDir := mountTmpfs()
	if err := os.WriteFile(filepath.Join(unlinkDir, "victim"), []byte("bye\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	renameDir := mountTmpfs()
	if err := os.WriteFile(filepath.Join(renameDir, "src"), []byte("move\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	chmodDir := mountTmpfs()
	if err := os.WriteFile(filepath.Join(chmodDir, "target"), []byte("perm\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mknodDir := mountTmpfs()
	openDir := mountTmpfs()
	if err := os.WriteFile(filepath.Join(openDir, "existing"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(testOpts{
		enableSecurityProfile: true,
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	dockerInstance, err := test.startADocker([]string{
		"-v", roDir + ":/mnt/ro_only",
		"-v", mkdirDir + ":/mnt/write_mkdir",
		"-v", unlinkDir + ":/mnt/write_unlink",
		"-v", renameDir + ":/mnt/write_rename",
		"-v", chmodDir + ":/mnt/write_chmod",
		"-v", mknodDir + ":/mnt/write_mknod",
		"-v", openDir + ":/mnt/write_open",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dockerInstance.stop()

	runInContainer := func(bin string, args ...string) {
		t.Helper()
		cmd := dockerInstance.Command(bin, args, []string{})
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			t.Fatalf("command %s %v failed: %v (%s)", bin, args, runErr, string(out))
		}
	}

	// Read-only open seeds the container's mounts without marking any of the dedicated mounts as written.
	runInContainer("cat", "/mnt/ro_only/readme")

	p := test.probe.PlatformProbe.(*probe.EBPFProbe)
	tags, err := p.Resolvers.TagsResolver.ResolveWithErr(containerutils.ContainerID(dockerInstance.containerID))
	if err != nil {
		t.Fatal(err)
	}
	selector := &api.WorkloadSelectorMessage{Name: utils.GetTagValue("image_name", tags), Tag: "*"}

	expectedMounts := map[string]bool{
		"/mnt/ro_only":      false,
		"/mnt/write_mkdir":  true,
		"/mnt/write_unlink": true,
		"/mnt/write_rename": true,
		"/mnt/write_chmod":  true,
		"/mnt/write_mknod":  true,
		"/mnt/write_open":   true,
	}

	assert.Eventually(t, func() bool {
		msg, saveErr := p.GetProfileManager().SaveSecurityProfile(&api.SecurityProfileSaveParams{Selector: selector})
		if saveErr != nil || msg.GetError() != "" {
			return false
		}
		defer os.Remove(msg.GetFile())

		prof, decErr := DecodeSecurityProfile(msg.GetFile())
		if decErr != nil {
			return false
		}
		seen := make(map[string]bool)
		for _, mn := range prof.ActivityTree.Mounts {
			if _, tracked := expectedMounts[mn.MountPoint]; tracked {
				if mn.Written {
					return false
				}
				seen[mn.MountPoint] = true
			}
		}
		return len(seen) == len(expectedMounts)
	}, 30*time.Second, 500*time.Millisecond, "all test mounts should initially be seeded with written=false")

	runInContainer("sh", "-c", "rm /mnt/ro_only/nonexistent 2>/dev/null || true; cat /mnt/ro_only/readme >/dev/null")
	runInContainer("mkdir", "/mnt/write_mkdir/sub")
	runInContainer("rm", "/mnt/write_unlink/victim")
	runInContainer("mv", "/mnt/write_rename/src", "/mnt/write_rename/dst")
	runInContainer("chmod", "0600", "/mnt/write_chmod/target")
	runInContainer("mkfifo", "/mnt/write_mknod/pipe")
	runInContainer("dd", "if=/dev/zero", "of=/mnt/write_open/existing", "bs=1", "count=1", "conv=notrunc")

	assert.Eventually(t, func() bool {
		msg, saveErr := p.GetProfileManager().SaveSecurityProfile(&api.SecurityProfileSaveParams{Selector: selector})
		if saveErr != nil || msg.GetError() != "" {
			return false
		}
		defer os.Remove(msg.GetFile())

		prof, decErr := DecodeSecurityProfile(msg.GetFile())
		if decErr != nil {
			return false
		}
		counts := make(map[string]int)
		writtenByPath := make(map[string]bool)
		for _, mn := range prof.ActivityTree.Mounts {
			if _, tracked := expectedMounts[mn.MountPoint]; tracked {
				counts[mn.MountPoint]++
				writtenByPath[mn.MountPoint] = mn.Written
			}
		}
		if len(counts) != len(expectedMounts) {
			return false
		}
		for mp, wantWritten := range expectedMounts {
			if counts[mp] != 1 || writtenByPath[mp] != wantWritten {
				return false
			}
		}
		return true
	}, 30*time.Second, 500*time.Millisecond, "mutated mounts should flip to written=true while read-only mount stays written=false")
}
