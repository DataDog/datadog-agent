// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datasecurity

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/sds"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/testcommon/check"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client/agentclient"
)

// mysqlEngineEnabled gates every test of the suite in SetupSuite. Flip it together
// with engine-mysql in the datasecurity check's _FEATURES.
const mysqlEngineEnabled = true

// mysqlScanEnv is a host Agent plus a Dockerized MySQL server on the same VM.
type mysqlScanEnv struct {
	RemoteHost *components.RemoteHost
	Agent      *components.RemoteHostAgent
	FakeIntake *components.FakeIntake
	Docker     *components.RemoteHostDocker
}

type mysqlScanSuite struct {
	e2e.BaseSuite[mysqlScanEnv]
}

func TestMysqlScanFixtures(t *testing.T) {
	require.NotEmpty(t, datasecurityCheckYAML(mysqlDatasecurityYAML, mysqlScanScenarios))
	require.NotEmpty(t, mysqlScanScenarios)
	for _, sc := range mysqlScanScenarios {
		require.NotEmpty(t, sc.expected, sc.name)
		for _, want := range sc.expected {
			require.NotEmpty(t, sdsSubTaskID(want), sc.name)
		}
	}
}

func TestDataSecurityMysqlScan(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &mysqlScanSuite{}, e2e.WithPulumiProvisioner(
		mysqlScanProvisioner(agentparams.WithIntegration("datasecurity.d", datasecurityCheckYAML(mysqlDatasecurityYAML, mysqlScanScenarios))), nil))
}

// SetupSuite skips before BaseSuite.SetupSuite, so a disabled suite provisions nothing.
func (s *mysqlScanSuite) SetupSuite() {
	if !mysqlEngineEnabled {
		s.T().Skip("engine-mysql disabled")
	}
	s.BaseSuite.SetupSuite()
}

// TestPackagedCheckLoadsAndEmitsSDSResult expects the payloads in fixtures/mysql/scenarios:
// until the engine exists, each MySQL sub task is reported as ERROR with the
// unsupported-platform failure_reason.
func (s *mysqlScanSuite) TestPackagedCheckLoadsAndEmitsSDSResult() {
	// A sub task failure is reported in its payload, not as a check error.
	out, err := s.Env().Agent.Client.CheckWithError(agentclient.WithArgs([]string{"datasecurity", "--json", "--delay", "1000"}))
	require.NoError(s.T(), err, "datasecurity check failed: %s", out)

	data := check.ParseJSONOutput(s.T(), []byte(out))
	require.NotEmpty(s.T(), data, "empty check JSON: %s", out)
	assert.Equal(s.T(), 0, data[0].Runner.TotalErrors, "datasecurity check reported errors")

	fakeintake := s.Env().FakeIntake.Client()
	s.EventuallyWithT(func(c *assert.CollectT) {
		payloads, err := fakeintake.GetSDSResults()
		require.NoError(c, err)
		got := sdsResultsBySubTask(aggregatorSDSResults(payloads))
		for _, sc := range mysqlScanScenarios {
			for id, want := range sdsResultsBySubTask(sc.expected) {
				assertMysqlSDSResultsEqual(c, sc.name, id, want, got[id])
			}
		}
	}, 2*time.Minute, 10*time.Second)
}

// assertMysqlSDSResultsEqual is assertSDSResultsEqual without dropping failure_reason,
// which is the deterministic text the MySQL fixtures assert.
func assertMysqlSDSResultsEqual(t require.TestingT, scenario, id string, want, got []*sds.SdsResultPayload) {
	for _, g := range got {
		assertScanTimes(t, g)
	}
	want = mysqlComparableSDSResults(want)
	got = mysqlComparableSDSResults(got)
	require.NotEmpty(t, got, "missing sds-result for scenario %q sub_task %s", scenario, id)
	for _, g := range got {
		if !containsSDSResult(want, g) {
			assert.Fail(t, "unexpected sds-result",
				"scenario %s sub_task %s\ngot:\n%s", scenario, id, protojson.Format(g))
		}
	}
	for _, w := range want {
		if !containsSDSResult(got, w) {
			assert.Fail(t, "missing sds-result",
				"scenario %s sub_task %s\nwant:\n%s", scenario, id, protojson.Format(w))
		}
	}
}

// mysqlComparableSDSResults clears only the run-dependent timing fields before proto.Equal.
func mysqlComparableSDSResults(in []*sds.SdsResultPayload) []*sds.SdsResultPayload {
	out := make([]*sds.SdsResultPayload, len(in))
	for i, p := range in {
		c := proto.Clone(p).(*sds.SdsResultPayload)
		c.Timestamp = 0
		for _, result := range c.GetScanResults() {
			result.Duration = 0
			if meta := result.GetScanMetadata().GetScanTaskMetadata(); meta != nil {
				meta.StartedAt = nil
				meta.EndedAt = nil
			}
		}
		out[i] = c
	}
	return out
}
