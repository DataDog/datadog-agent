// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package sbom

import (
	"fmt"
	"strings"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
)

// The load test saves Z, an alpine 3.20, removes it, and loads it back.
const (
	loadDigest = "3.20@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc"
	loadID     = "sha256:bf8527eb54c3680e728d5b4b383a8ba730d72dae7236fbc8dff97ed6b224a731"
	loadTag    = "sbom-e2e-load:1"
	loadTar    = "/tmp/sbom-e2e-load.tar"
)

// loadRef returns the reference of Z: in the alpine repository of the ECR
// pull-through cache when the runner holds one.
func loadRef() string {
	reg, _ := runner.GetProfile().ParamStore().GetWithDefault(parameters.ImagePullRegistry, "")
	if reg == "" {
		return "alpine:" + loadDigest
	}
	return strings.SplitN(reg, ",", 2)[0] + "/dockerhub/library/alpine:" + loadDigest
}

// TestLoadedImageMetadata checks that the Agent collects an image that docker
// load adds.
func (s *dockerHostSuite) TestLoadedImageMetadata() {
	host := s.Env().RemoteHost
	defer func() {
		_, _ = host.Execute("rm -f " + loadTar + "; docker image rm " + loadTag)
	}()
	host.MustExecute(fmt.Sprintf("for i in 1 2 3 4 5; do docker pull -q %[1]s && break; sleep 2; done; docker image inspect %[1]s >/dev/null", loadRef()))
	if !s.loadWaitListed(true, "the Agent lists no image %s after its pull") {
		return
	}
	host.MustExecute(fmt.Sprintf("docker tag %s %s && docker save -o %s %s", loadID, loadTag, loadTar, loadTag))
	host.MustExecute("docker image rm -f " + loadID)
	if !s.loadWaitListed(false, "the Agent lists the image %s after its removal") {
		return
	}
	host.MustExecute("docker load -q -i " + loadTar)
	s.loadWaitListed(true, "the Agent lists no image %s after docker load")
}

// loadWaitListed waits for workload-list to list Z when listed holds, and to
// leave it out otherwise. It reports whether it did.
func (s *dockerHostSuite) loadWaitListed(listed bool, msg string) bool {
	return s.EventuallyWithTf(func(c *assert.CollectT) {
		out, err := s.Env().RemoteHost.Execute("docker exec datadog-agent agent workload-list")
		require.NoError(c, err, "failed to list the entities of the Agent")
		assert.Equal(c, listed, strings.Contains(out, loadID))
	}, 3*time.Minute, 5*time.Second, msg, loadID)
}
