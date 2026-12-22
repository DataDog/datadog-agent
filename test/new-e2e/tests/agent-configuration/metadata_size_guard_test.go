// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agentconfiguration

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	scenec2 "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	"github.com/DataDog/datadog-agent/test/fakeintake/api"
)

const (
	sizeGuardMetadataRoute = "/api/v1/metadata"
	sizeGuardLimit         = 1 << 20
	// sizeGuardMarker is the first entry of the metric filter list of the Agent configuration.
	sizeGuardMarker = "custom.app.request.latency.bucket_000000"
)

// sizeGuardAgentConfig returns an Agent configuration with a metric filter list large enough that
// the inventory payload, which repeats it in several configuration layers and in the raw file,
// exceeds sizeGuardLimit, while one copy fits easily.
func sizeGuardAgentConfig() string {
	var b strings.Builder
	b.WriteString("inventories_min_interval: 10\ninventories_first_run_delay: 0\nmetric_filterlist:\n")
	for i := 0; b.Len() < sizeGuardLimit*3/10; i++ {
		fmt.Fprintf(&b, "  - custom.app.request.latency.bucket_%06d\n", i)
	}
	return b.String()
}

type metadataSizeGuardSuite struct {
	e2e.BaseSuite[environments.Host]
}

// TestMetadataSizeGuardSuite checks that the installed Agent trims its inventory payload under the
// limit an enforcing intake advertises.
func TestMetadataSizeGuardSuite(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &metadataSizeGuardSuite{}, e2e.WithProvisioner(awshost.Provisioner(
		awshost.WithRunOptions(scenec2.WithAgentOptions(agentparams.WithAgentConfig(sizeGuardAgentConfig()))),
	)))
}

// TestTrimsForEnforcingIntake checks that the inventory agent payload the intake accepts is trimmed
// of the merged layers' copy of the metric filter list. The Agent learns the limit from the first
// response it gets on the metadata route: that may be the rejection of its oversized inventory
// payload, after which it sends a trimmed one, or the response to a smaller metadata payload sent
// first, after which the inventory payload is trimmed on its first send. Both are correct, so the
// test doesn't require a rejection.
func (s *metadataSizeGuardSuite) TestTrimsForEnforcingIntake() {
	// The Agent already sends payloads, without a limit. Stop it while the limit is set and the
	// stored payloads are flushed: a payload in flight could otherwise be accepted before the limit
	// is set and stored after the flush. Once started, the Agent sends its payloads under the limit.
	s.Env().RemoteHost.MustExecute("sudo systemctl stop datadog-agent")
	fakeintake := s.Env().FakeIntake.Client()
	require.NoError(s.T(), fakeintake.ConfigureMetadataLimit(api.MetadataLimit{
		Endpoint: sizeGuardMetadataRoute, Uncompressed: sizeGuardLimit, Mode: api.MetadataLimitModeEnforce,
	}))
	require.NoError(s.T(), fakeintake.FlushServerAndResetAggregators())
	s.Env().RemoteHost.MustExecute("sudo systemctl start datadog-agent")

	assert.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		payloads, err := fakeintake.GetMetadata()
		require.NoError(c, err)
		trimmed := 0
		for _, p := range payloads {
			provided, ok := p.Metadata["provided_configuration"].(string)
			if !ok {
				continue // not an inventory agent payload
			}
			// The fakeintake rejects payloads over the limit, so every stored one must be trimmed.
			require.NotContains(c, provided, sizeGuardMarker, "an untrimmed inventory agent payload is accepted")
			file, _ := p.Metadata["file_configuration"].(string)
			require.Contains(c, file, sizeGuardMarker, "the source layer keeps the list")
			trimmed++
		}
		assert.Positive(c, trimmed, "a trimmed inventory agent payload is accepted")
	}, 3*time.Minute, 10*time.Second)
}
