// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package sbom

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/DataDog/agent-payload/v5/sbom"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/dockeragentparams"
	scendocker "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2docker"
	awsdocker "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/docker"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
)

// X, an alpine 3.19 pulled by digest, holds a repository digest as its only
// reference, as the previous image of a tag that a newer pull moved does. The
// Agent names it by its bare repository name. Docker resolves that name to its
// latest tag, which the test gives Z, an alpine 3.20.
const (
	untaggedDigest       = "3.19@sha256:6baf43584bcb78f2e5847d1de515f23499913ac9f12bdf834811a3145eb11ca1"
	untaggedID           = "sha256:83b2b6703a620bf2e001ab57f7adc414d891787b3c59859b1b62909e48dd2242"
	untaggedDiffID       = "sha256:0b44b2151d78267ab6f2c76208c3be18688f49b2b0afd6852a9533f2cce121c5"
	untaggedOSVersion    = "3.19.9"
	untaggedMusl         = "1.2.4_git20230717-r5"
	untaggedLatestDigest = "3.20@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc"
	untaggedLatestID     = "sha256:bf8527eb54c3680e728d5b4b383a8ba730d72dae7236fbc8dff97ed6b224a731"
)

// untaggedRepository returns the repository of X and Z: the alpine repository
// of the ECR pull-through cache when the runner holds one.
func untaggedRepository() string {
	reg, _ := runner.GetProfile().ParamStore().GetWithDefault(parameters.ImagePullRegistry, "")
	if reg == "" {
		return "alpine"
	}
	return strings.SplitN(reg, ",", 2)[0] + "/dockerhub/library/alpine"
}

// TestUntaggedImageSBOM checks that the in-place scan of X lists the packages
// of X.
func (s *dockerHostSuite) TestUntaggedImageSBOM() {
	defer s.untaggedCleanup()
	base := s.untaggedSetup()
	s.untaggedAssertSBOM(base, "overlayfs", 10*time.Minute)
}

// TestZZUntaggedImageExportSBOM checks that the export of X lists the packages
// of X. The Agent restarts with the in-place scan off and with SBOMs of the
// alpine images alone, so that it exports X and Z. The ZZ prefix runs it after
// TestZZDumpAgentDiagnostics, and BaseSuite restores the suite's environment
// before the next test.
func (s *dockerHostSuite) TestZZUntaggedImageExportSBOM() {
	defer s.untaggedCleanup()
	s.untaggedSetup()
	base := s.untaggedBaseline()
	s.UpdateEnv(awsdocker.Provisioner(awsdocker.WithRunOptions(append(dockerHostRunOptions(),
		scendocker.WithAgentOptions(
			dockeragentparams.WithAgentServiceEnvVariable("DD_SBOM_CONTAINER_IMAGE_OVERLAYFS_DIRECT_SCAN", pulumi.String("false")),
			dockeragentparams.WithAgentServiceEnvVariable("DD_SBOM_CONTAINER_IMAGE_CONTAINER_EXCLUDE", pulumi.String("image:.*")),
			dockeragentparams.WithAgentServiceEnvVariable("DD_SBOM_CONTAINER_IMAGE_CONTAINER_INCLUDE", pulumi.String("image:^"+regexp.QuoteMeta(untaggedRepository()))),
		),
	)...)))
	s.Fakeintake = s.Env().FakeIntake.Client()
	defer func() {
		if s.T().Failed() {
			out, _ := s.Env().RemoteHost.Execute("docker logs datadog-agent 2>&1 | grep -iE 'sbom|trivy' | tail -100")
			s.T().Logf("SBOM logs of the Agent:\n%s", out)
		}
		s.NoError(s.Fakeintake.FlushServerAndResetAggregators())
	}()
	s.untaggedAssertSBOM(base, "tarball", 15*time.Minute)
}

// untaggedSetup tags Z latest, then pulls X by digest. It returns the
// newest collected time of the SBOMs of X from before the pull.
func (s *dockerHostSuite) untaggedSetup() time.Time {
	host := s.Env().RemoteHost
	repo := untaggedRepository()
	_, _ = host.Execute("docker image rm -f " + untaggedID)
	s.untaggedPull(repo + ":" + untaggedLatestDigest)
	host.MustExecute("docker tag " + untaggedLatestID + " " + repo + ":latest")
	base := s.untaggedBaseline()
	s.untaggedPull(repo + ":" + untaggedDigest)
	s.Require().Equal(untaggedLatestID, strings.TrimSpace(host.MustExecute("docker image inspect -f '{{.Id}}' "+repo)), "%s should name Z", repo)
	s.Require().Equal(untaggedID+" []", strings.TrimSpace(host.MustExecute("docker image inspect -f '{{.Id}} {{.RepoTags}}' "+untaggedID)), "X should hold its repository digest alone")
	return base
}

// untaggedPull pulls ref, and tries again when the registry fails to answer.
func (s *dockerHostSuite) untaggedPull(ref string) {
	s.Env().RemoteHost.MustExecute(fmt.Sprintf("for i in 1 2 3 4 5; do docker pull -q %[1]s && break; sleep 2; done; docker image inspect %[1]s >/dev/null", ref))
}

// untaggedCleanup removes X and Z, and the latest tag with Z.
func (s *dockerHostSuite) untaggedCleanup() {
	_, _ = s.Env().RemoteHost.Execute("docker image rm -f " + untaggedID + " " + untaggedLatestID)
}

// untaggedBaseline returns the newest time at which the fake intake received
// an SBOM of X, or the zero time.
func (s *dockerHostSuite) untaggedBaseline() time.Time {
	payloads, err := s.Fakeintake.FilterSBOMs(untaggedSBOMID())
	s.Require().NoError(err, "failed to query the fake intake")
	var base time.Time
	for _, p := range payloads {
		if p.GetCollectedTime().After(base) {
			base = p.GetCollectedTime()
		}
	}
	return base
}

// untaggedAssertSBOM waits for the newest SBOM of X that method made, received
// after base, and checks that it succeeded and lists the packages of X.
func (s *dockerHostSuite) untaggedAssertSBOM(base time.Time, method string, wait time.Duration) {
	var newest *aggregator.SBOMPayload
	if !s.EventuallyWithTf(func(c *assert.CollectT) {
		payloads, err := s.Fakeintake.FilterSBOMs(untaggedSBOMID())
		require.NoError(c, err, "failed to query the fake intake")
		var found *aggregator.SBOMPayload
		for _, p := range payloads {
			if !p.GetCollectedTime().After(base) || !slices.Contains(p.GetTags(), "scan_method:"+method) {
				continue
			}
			if p.Status != sbom.SBOMStatus_SUCCESS && p.Status != sbom.SBOMStatus_FAILED {
				continue
			}
			if found == nil || p.GetCollectedTime().After(found.GetCollectedTime()) {
				found = p
			}
		}
		require.NotNilf(c, found, "no %s SBOM of %s yet", method, untaggedID)
		newest = found
	}, wait, 10*time.Second, "no %s SBOM of %s", method, untaggedID) {
		return
	}

	s.Require().Equalf(sbom.SBOMStatus_SUCCESS, newest.Status, "the %s SBOM of %s is %v: %s", method, untaggedID, newest.Status, newest.GetError())
	bom := newest.GetCyclonedx()
	comps := bom.GetComponents()
	if osComp := findOSComponent(comps); s.NotNilf(osComp, "the %s SBOM of %s holds no OS component", method, untaggedID) {
		s.Equalf(untaggedOSVersion, osComp.GetVersion(), "the %s SBOM of %s lists the OS of another image", method, untaggedID)
	}
	if musl := findComponent(comps, "musl"); s.NotNilf(musl, "the %s SBOM of %s holds no musl package", method, untaggedID) {
		s.Equalf(untaggedMusl, musl.GetVersion(), "the %s SBOM of %s lists the musl of another image", method, untaggedID)
	}
	s.Equalf([]string{untaggedDiffID}, propertyValues(metadataProperties(bom), propDiffID), "the %s SBOM of %s describes the layers of another image", method, untaggedID)
}

// untaggedSBOMID returns the ID of the SBOMs of X.
func untaggedSBOMID() string {
	return untaggedRepository() + "@" + untaggedID
}
