// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package sbom

import (
	"fmt"
	"strings"
	"time"

	"github.com/DataDog/agent-payload/v5/sbom"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
)

// The retag tests move a tag from the old image, an alpine 3.19, to the new
// image, an alpine 3.20. The SBOM check sends image_tag only for a repository
// in which the image also holds a digest, so the tags live in such
// repositories: the alpine repository, from which both images are pulled by
// digest, and a local registry, to which both are pushed.
const (
	retagOldDigest = "3.19@sha256:6baf43584bcb78f2e5847d1de515f23499913ac9f12bdf834811a3145eb11ca1"
	retagOldID     = "sha256:83b2b6703a620bf2e001ab57f7adc414d891787b3c59859b1b62909e48dd2242"
	retagNewDigest = "3.20@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc"
	retagNewID     = "sha256:bf8527eb54c3680e728d5b4b383a8ba730d72dae7236fbc8dff97ed6b224a731"
	retagTag       = "sbom-e2e-retag"
	retagRegistry  = "sbom-e2e-retag-registry"
	retagRepo      = "127.0.0.1:5001/sbom-e2e-retag"
)

// retagDockerHub returns the reference of an official Docker Hub image in the
// ECR pull-through cache when the runner holds one.
func retagDockerHub(image string) string {
	reg, _ := runner.GetProfile().ParamStore().GetWithDefault(parameters.ImagePullRegistry, "")
	if reg == "" {
		return image
	}
	return strings.SplitN(reg, ",", 2)[0] + "/dockerhub/library/" + image
}

// TestRetaggedImageSBOM checks that the SBOM of an image drops a tag that
// docker tag or a pull moves to another image. Docker sends an event only for
// the image that takes the tag.
func (s *dockerHostSuite) TestRetaggedImageSBOM() {
	host := s.Env().RemoteHost
	alpine := retagDockerHub("alpine")
	defer func() {
		_, _ = host.Execute(fmt.Sprintf("docker rm -f -v %s; docker image rm %s:%s %s:moved", retagRegistry, alpine, retagTag, retagRepo))
	}()
	s.retagPull(alpine + ":" + retagOldDigest)
	s.retagPull(alpine + ":" + retagNewDigest)

	s.Run("tag", func() {
		host.MustExecute(fmt.Sprintf("docker tag %s %s:%s", retagOldID, alpine, retagTag))
		s.retagAssertMove(alpine, retagTag, func() {
			host.MustExecute(fmt.Sprintf("docker tag %s %s:%s", retagNewID, alpine, retagTag))
		})
	})

	s.Run("pull", func() {
		host.MustExecute(fmt.Sprintf("docker rm -f -v %[1]s >/dev/null 2>&1; docker run -d --name %[1]s -p 127.0.0.1:5001:5000 %[2]s", retagRegistry, retagDockerHub("registry:2.8.3@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373")))
		host.MustExecute("for i in $(seq 30); do curl -sf http://127.0.0.1:5001/v2/ >/dev/null && break; sleep 2; done; curl -sf http://127.0.0.1:5001/v2/ >/dev/null")
		s.retagPush(retagOldID)
		s.retagPush(retagNewID)
		host.MustExecute(fmt.Sprintf("docker tag %s %s:moved", retagOldID, retagRepo))
		s.retagAssertMove(retagRepo, "moved", func() {
			host.MustExecute(fmt.Sprintf("docker pull -q %s:moved", retagRepo))
		})
	})
}

// retagAssertMove waits for a successful SBOM of the old image that holds tag
// for repo, moves the tag to the new image with move, and checks that the SBOM
// of the new image takes the tag and the newest SBOM of the old image drops it.
func (s *dockerHostSuite) retagAssertMove(repo, tag string, move func()) {
	oldID, newID := repo+"@"+retagOldID, repo+"@"+retagNewID
	imageTag := "image_tag:" + tag
	if !s.EventuallyWithTf(func(c *assert.CollectT) {
		p := s.retagNewest(c, oldID)
		require.NotNilf(c, p, "no SBOM of %s yet", oldID)
		assert.Equalf(c, sbom.SBOMStatus_SUCCESS, p.Status, "the newest SBOM of %s is %v", oldID, p.Status)
		assert.Containsf(c, p.GetTags(), imageTag, "the newest SBOM of %s lacks %s", oldID, imageTag)
	}, 10*time.Minute, 10*time.Second, "no successful SBOM of %s with %s", oldID, imageTag) {
		return
	}

	base := s.retagBaseline(oldID, newID)
	move()
	if !s.EventuallyWithTf(func(c *assert.CollectT) {
		p := s.retagNewest(c, newID)
		require.NotNilf(c, p, "no SBOM of %s yet", newID)
		require.Truef(c, p.GetCollectedTime().After(base), "no SBOM of %s since the move", newID)
		assert.Containsf(c, p.GetTags(), imageTag, "the newest SBOM of %s lacks %s", newID, imageTag)
	}, 5*time.Minute, 10*time.Second, "no SBOM of %s with %s after the move", newID, imageTag) {
		return
	}
	if !s.EventuallyWithTf(func(c *assert.CollectT) {
		p := s.retagNewest(c, oldID)
		require.NotNilf(c, p, "no SBOM of %s", oldID)
		assert.NotContainsf(c, p.GetTags(), imageTag, "the newest SBOM of %s holds %s after the move", oldID, imageTag)
	}, 3*time.Minute, 10*time.Second, "%s kept %s after the move", oldID, imageTag) {
		out, _ := s.Env().RemoteHost.Execute("docker exec datadog-agent agent workload-list -v | grep -A20 " + retagOldID)
		s.T().Logf("workload-list:\n%s", out)
	}
}

// retagNewest returns the newest SBOM of id the fake intake received, or nil.
func (s *dockerHostSuite) retagNewest(c *assert.CollectT, id string) *aggregator.SBOMPayload {
	payloads, err := s.Fakeintake.FilterSBOMs(id)
	require.NoError(c, err, "failed to query the fake intake")
	var newest *aggregator.SBOMPayload
	for _, p := range payloads {
		if newest == nil || p.GetCollectedTime().After(newest.GetCollectedTime()) {
			newest = p
		}
	}
	return newest
}

// retagBaseline returns the newest time at which the fake intake received an
// SBOM of one of ids, or the zero time.
func (s *dockerHostSuite) retagBaseline(ids ...string) time.Time {
	var base time.Time
	for _, id := range ids {
		payloads, err := s.Fakeintake.FilterSBOMs(id)
		s.Require().NoError(err, "failed to query the fake intake")
		for _, p := range payloads {
			if p.GetCollectedTime().After(base) {
				base = p.GetCollectedTime()
			}
		}
	}
	return base
}

// retagPull pulls ref, and tries again when the registry fails to answer.
func (s *dockerHostSuite) retagPull(ref string) {
	s.Env().RemoteHost.MustExecute(fmt.Sprintf("for i in 1 2 3 4 5; do docker pull -q %[1]s && break; sleep 2; done; docker image inspect %[1]s >/dev/null", ref))
}

// retagPush pushes the image of id to the local registry under the moved tag,
// which gives the image a digest in the repository of the registry.
func (s *dockerHostSuite) retagPush(id string) {
	s.Env().RemoteHost.MustExecute(fmt.Sprintf("docker tag %[1]s %[2]s:moved && for i in $(seq 30); do docker push -q %[2]s:moved && break; sleep 2; done; docker image inspect -f '{{.RepoDigests}}' %[1]s | grep -q '%[2]s@'", id, retagRepo))
}
