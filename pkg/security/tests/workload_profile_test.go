// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && functionaltests

// Package tests holds tests related files
package tests

import (
	"os"
	"testing"
	"time"

	"github.com/DataDog/datadog-agent/pkg/security/ebpf/kernel"
	"github.com/DataDog/datadog-agent/pkg/security/probe"
	"github.com/DataDog/datadog-agent/pkg/security/proto/api"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var _ = declareInlineConfig(TestWorkloadProfileV2DNSResponse)

func TestWorkloadProfileV2DNSResponse(t *testing.T) {
	testWorkloadProfileV2DNSResponse(t, []*rules.RuleDefinition{})
}

var _ = declareInlineConfig(TestWorkloadProfileV2DNSFullResponse)

// A rule on the response code makes the kernel send NOERROR responses on the full response path
// instead of the short one.
func TestWorkloadProfileV2DNSFullResponse(t *testing.T) {
	testWorkloadProfileV2DNSResponse(t, []*rules.RuleDefinition{{
		ID:         "test_dns_full_response",
		Expression: `dns.response.code == NOERROR && dns.question.name == "one.one.one.one"`,
	}})
}

func testWorkloadProfileV2DNSResponse(t *testing.T, ruleDefs []*rules.RuleDefinition) {
	SkipIfNotAvailable(t)

	// skip test that are about to be run on docker (to avoid trying spawning docker in docker)
	if testEnvironment == DockerEnvironment {
		t.Skip("Skip test spawning docker containers on docker")
	}
	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	checkKernelCompatibility(t, "RHEL, SLES and Oracle kernels", func(kv *kernel.Version) bool {
		// TODO: Oracle because we are missing offsets. See dns_test.go
		return kv.IsRH7Kernel() || kv.IsOracleUEKKernel() || kv.IsSLESKernel()
	})

	test, err := newTestModule(t, nil, ruleDefs, withStaticOpts(testOpts{
		enableSecurityProfile: true,
		networkIngressEnabled: true,
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	dockerInstance, err := test.StartADocker()
	if err != nil {
		t.Fatal(err)
	}
	defer dockerInstance.stop()

	cmd := dockerInstance.Command("nslookup", []string{"one.one.one.one"}, []string{})
	if _, err = cmd.CombinedOutput(); err != nil {
		t.Fatal(err)
	}

	p := test.probe.PlatformProbe.(*probe.EBPFProbe)
	tags, err := p.Resolvers.TagsResolver.ResolveWithErr(containerutils.ContainerID(dockerInstance.containerID))
	if err != nil {
		t.Fatal(err)
	}
	selector := &api.WorkloadSelectorMessage{Name: utils.GetTagValue("image_name", tags), Tag: "*"}

	// the response carries no process context, it has to be attributed to nslookup's request
	assert.Eventually(t, func() bool {
		msg, err := p.GetProfileManager().SaveSecurityProfile(&api.SecurityProfileSaveParams{Selector: selector})
		if err != nil || msg.GetError() != "" {
			return false
		}
		defer os.Remove(msg.GetFile())

		profile, err := DecodeSecurityProfile(msg.GetFile())
		if err != nil {
			return false
		}
		for _, node := range profile.ActivityTree.FindMatchingRootNodes("nslookup") {
			dnsNode, ok := node.DNSNames["one.one.one.one"]
			if !ok {
				continue
			}
			for _, req := range dnsNode.Requests {
				if req.Response != nil && len(req.Response.IPs) > 0 {
					return true
				}
			}
		}
		return false
	}, 10*time.Second, 500*time.Millisecond, "the DNS response should be recorded in nslookup's profile")
}

var _ = declareInlineConfig(TestWorkloadProfileV2OpenSymlink)

func TestWorkloadProfileV2OpenSymlink(t *testing.T) {
	SkipIfNotAvailable(t)

	if ebpfLessEnabled {
		t.Skip("Not supported on ebpfless")
	}
	if testEnvironment == DockerEnvironment {
		t.Skip("Skip test spawning docker containers on docker")
	}
	if _, err := whichNonFatal("docker"); err != nil {
		t.Skip("Skip test where docker is unavailable")
	}

	tagger := NewFakeManualTagger()
	opts := workloadProfileTestOpts(t.TempDir(), tagger)
	opts.eventSamplingOpenRateUnlimited = true

	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(opts))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	image := newWorkloadProfileImage()
	tagger.SpecifyNextSelector(&cgroupModel.WorkloadSelector{Image: image, Tag: "v1"})

	dockerInstance, err := test.StartADocker()
	if err != nil {
		t.Fatal(err)
	}
	defer dockerInstance.stop()

	setupCmd := dockerInstance.Command("sh", []string{"-c", "mkdir -p /opt/wp-symlink/target-dir /opt/wp-symlink/link-dir && echo ok > /opt/wp-symlink/target-dir/real-target.txt && ln -s /opt/wp-symlink/target-dir/real-target.txt /opt/wp-symlink/link-dir/link.txt"}, []string{})
	if out, err := setupCmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to set up overlayfs symlink: %v (%s)", err, string(out))
	}

	// Opening an overlayfs symlink in O_RDONLY triggers ovl_get_link -> -ECHILD in LOOKUP_RCU,
	// firing hook_terminate_walk on /opt/wp-symlink/link-dir before hook_vfs_open on real-target.txt.
	catCmd := dockerInstance.Command("cat", []string{"/opt/wp-symlink/link-dir/link.txt"}, []string{})
	if out, err := catCmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to read through overlayfs symlink: %v (%s)", err, string(out))
	}

	selector := cgroupModel.WorkloadSelector{Image: image, Tag: "*"}
	prof, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
		return profileDirChildren(p, "/opt/wp-symlink/target-dir")["real-target.txt"] != nil &&
			profileHasFileOpenedBy(p, "cat", "real-target.txt")
	})
	require.NoError(t, err)
	assert.False(t, profileHasFileOpenedBy(prof, "cat", "link-dir"), "terminate_walk parent directory must not remain recorded as opened by cat")
}
