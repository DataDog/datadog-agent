// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package sbom

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/DataDog/agent-payload/v5/sbom"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
)

// TestPullKeepsSBOM pulls the image of the golang SBOM target, which the Agent
// has already scanned, through the ECR pull-through cache, and checks that the
// image keeps the SBOM of that scan. The pull adds the repository digest of the
// cache, so the Agent sends the SBOM again under both repositories. The
// counterpart for containerd is TestContainerImageEventsKeepSBOM.
func (s *dockerHostSuite) TestPullKeepsSBOM() {
	reg, _ := runner.GetProfile().ParamStore().GetWithDefault(parameters.ImagePullRegistry, "")
	if reg == "" {
		s.T().Skip("the pull changes the image only through the ECR pull-through cache")
	}
	idx := slices.IndexFunc(containerTargets, func(t containerTarget) bool { return t.short == "golang" })
	s.Require().NotEqual(-1, idx, "the golang SBOM target is gone")
	target := containerTargets[idx]
	repo := strings.SplitN(reg, ",", 2)[0] + "/dockerhub/library/" + target.repo
	ref := repo + "@" + target.digest
	id := target.repo + "@" + target.imageID
	pulledID := repo + "@" + target.imageID
	host := s.Env().RemoteHost

	// An earlier run on the same stack can leave SBOMs from before the
	// running Agent started, so the scan to keep is one it made.
	started, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(host.MustExecute("docker inspect -f '{{.State.StartedAt}}' datadog-agent")))
	s.Require().NoError(err, "failed to read the start time of the Agent")
	var scanned *aggregator.SBOMPayload
	if !s.EventuallyWithTf(func(c *assert.CollectT) {
		payloads, err := s.Fakeintake.FilterSBOMs(id)
		require.NoError(c, err, "failed to query the fake intake")
		var found *aggregator.SBOMPayload
		for _, p := range payloads {
			if p.Status == sbom.SBOMStatus_SUCCESS && p.GetGeneratedAt().AsTime().After(started) && (found == nil || p.GetCollectedTime().After(found.GetCollectedTime())) {
				found = p
			}
		}
		require.NotNilf(c, found, "no successful SBOM of %s from the running Agent yet", id)
		scanned = found
	}, 10*time.Minute, 10*time.Second, "no successful SBOM of %s from the running Agent", id) {
		return
	}
	generated := scanned.GetGeneratedAt().AsTime()

	// A run cut short leaves the reference of the cache, which the pull must
	// add for the image to change.
	_, _ = host.Execute("docker image rm " + ref)
	var base time.Time
	for _, sid := range []string{id, pulledID} {
		payloads, err := s.Fakeintake.FilterSBOMs(sid)
		s.Require().NoError(err, "failed to query the fake intake")
		for _, p := range payloads {
			if p.GetCollectedTime().After(base) {
				base = p.GetCollectedTime()
			}
		}
	}

	since := strings.TrimSpace(host.MustExecute("date +%s.%N"))
	defer func() {
		_, _ = host.Execute("docker image rm " + ref)
	}()
	host.MustExecute(fmt.Sprintf("for i in 1 2 3 4 5; do docker pull -q %[1]s && break; sleep 2; done; docker image inspect %[1]s >/dev/null", ref))

	if !s.EventuallyWithTf(func(c *assert.CollectT) {
		payloads, err := s.Fakeintake.FilterSBOMs(pulledID)
		require.NoError(c, err, "failed to query the fake intake")
		require.Truef(c, slices.ContainsFunc(payloads, func(p *aggregator.SBOMPayload) bool { return p.GetCollectedTime().After(base) }), "no SBOM of %s yet", pulledID)
	}, 3*time.Minute, 10*time.Second, "the Agent sent no SBOM of %s after the pull", pulledID) {
		return
	}

	// A pending SBOM, or one generated at another time, comes from a new scan.
	for _, sid := range []string{id, pulledID} {
		payloads, err := s.Fakeintake.FilterSBOMs(sid)
		s.Require().NoError(err, "failed to query the fake intake")
		for _, p := range payloads {
			if p.GetCollectedTime().After(base) && (p.Status != sbom.SBOMStatus_SUCCESS || !p.GetGeneratedAt().AsTime().Equal(generated)) {
				s.Failf("the pull started a new scan", "%s sent a %v SBOM generated at %s after the pull, where its scan dates from %s", sid, p.Status, p.GetGeneratedAt().AsTime(), generated)
			}
		}
	}

	until := strings.TrimSpace(host.MustExecute("date +%s.%N"))
	out := host.MustExecute(fmt.Sprintf("docker events --since %s --until %s --filter type=image --filter event=pull --format '{{.Actor.ID}}'", since, until))
	s.Containsf(out, ref, "Docker logged no pull of %s", ref)
}
