// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && functionaltests

// Package tests holds tests related files
package tests

import (
	"fmt"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"

	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
)

// cgroupProfileUnitPrefix is the prefix of the transient systemd units started by TestSecurityProfileV2Cgroups
const cgroupProfileUnitPrefix = "cws-wp-cgroup"

var _ = declareInlineConfig(TestSecurityProfileV2Cgroups)

func TestSecurityProfileV2Cgroups(t *testing.T) {
	SkipIfNotAvailable(t)

	if testEnvironment == DockerEnvironment {
		t.Skip("Skip test starting systemd units in docker")
	}
	if _, err := whichNonFatal("systemd-run"); err != nil {
		t.Skip("Skip test where systemd-run is unavailable")
	}

	test, err := newTestModule(t, nil, nil, withStaticOpts(testOpts{
		enableSecurityProfile:     true,
		workloadProfileEventTypes: []string{"exec"},
		// the units of the test share a profile: their name is captured without their number
		workloadProfileCgroupPatterns: []string{`^/system\.slice/(?P<service>` + cgroupProfileUnitPrefix + `)-\d+\.service$`},
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer test.Close()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}

	// a dedicated binary per unit gives a dedicated process node per unit
	binaries := make([]string, 2)
	for i := range binaries {
		binaries[i], _, err = test.Path(fmt.Sprintf("%s-%d", cgroupProfileUnitPrefix, i))
		if err != nil {
			t.Fatal(err)
		}
		if err := copyFile(syscallTester, binaries[i], 0755); err != nil {
			t.Fatal(err)
		}
	}

	runUnit := func(i int) {
		unit := fmt.Sprintf("%s-%d", cgroupProfileUnitPrefix, i)
		cmd := exec.Command("systemd-run", "--unit="+unit, "--wait", "--collect", "--quiet", binaries[i], "check")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("couldn't run unit %s: %v (%s)", unit, err, string(out))
		}
	}

	selector := cgroupModel.WorkloadSelector{Image: cgroupProfileUnitPrefix, Tag: "*", IsCGroup: true}
	hasRootProcess := func(p *profile.Profile, path string) bool {
		for _, node := range p.ActivityTree.ProcessNodes {
			if node.Process.FileEvent.PathnameStr == path {
				return true
			}
		}
		return false
	}

	t.Run("profiles-matching-unit", func(t *testing.T) {
		runUnit(0)

		p, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
			return hasRootProcess(p, binaries[0])
		})
		if err != nil {
			t.Fatal(err)
		}
		assert.Empty(t, p.Metadata.ContainerID)

		versions := p.GetVersions()
		if assert.NotEmpty(t, versions) {
			tags, ok := p.GetVersionContextTags(versions[0])
			assert.True(t, ok)
			assert.Equal(t, cgroupProfileUnitPrefix, utils.GetTagValue("service", tags), "the service tag should hold the name captured by the pattern")
		}
	})

	t.Run("units-named-the-same-share-a-profile", func(t *testing.T) {
		runUnit(1)

		if _, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
			return hasRootProcess(p, binaries[0]) && hasRootProcess(p, binaries[1])
		}); err != nil {
			t.Fatal(err)
		}
	})
}
