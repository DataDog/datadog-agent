// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datasecurity

import (
	"io/fs"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/sds"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/testcommon/check"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client/agentclient"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
)

// scanEngine is what one engine's suites bring to the shared harness.
// Provisioning, with the integration the provider resolves connections from,
// stays in each suite.
type scanEngine struct {
	name string
	// checkYAML is the base datasecurity.d config; scenario sub tasks are appended to it.
	checkYAML string
	// scenarios are loaded from the engine's fixtures at package init.
	scenarios []scanScenario
	// rcScenarioDir holds the engine's Remote Config scenarios.
	rcScenarioDir string
}

// newScanEngine loads the engine's fixtures from fixtures/<name>/: the base
// datasecurity.yaml, the static scan scenarios and the Remote Config scenarios.
func newScanEngine(name string) scanEngine {
	dir := "fixtures/" + name
	checkYAML, err := fs.ReadFile(fixturesFS, dir+"/datasecurity.yaml")
	if err != nil {
		panic(dir + ": " + err.Error())
	}
	return scanEngine{
		name:          name,
		checkYAML:     string(checkYAML),
		scenarios:     loadScanScenarios(fixturesFS, dir+"/scenarios"),
		rcScenarioDir: dir + "/rc/scenarios",
	}
}

// checkConfig is the datasecurity.d config the suite deploys with the Agent.
func (e scanEngine) checkConfig() string {
	return datasecurityCheckYAML(e.checkYAML, e.scenarios)
}

// scanSuite is a provisioned static scan suite.
type scanSuite interface {
	T() *testing.T
	scanTargets() (*components.RemoteHostAgent, *components.FakeIntake)
}

// runScanScenarios runs the deployed datasecurity check once and waits for
// fakeintake to hold exactly the SDS results the engine's scenarios expect.
// A sub task failure is reported in its payload, not as a check error.
func runScanScenarios(s scanSuite, engine scanEngine) {
	t := s.T()
	agent, fakeintake := s.scanTargets()

	// The packaged check loads and runs without error. Parse the check output
	// with the shared testcommon helper — no manual struct parsing.
	out, err := agent.Client.CheckWithError(agentclient.WithArgs([]string{"datasecurity", "--json", "--delay", "1000"}))
	require.NoError(t, err, "%s: datasecurity check failed: %s", engine.name, out)
	assert.NotContains(t, out, "'group' or 'others' have rights on it")
	assert.NotContains(t, out, "no valid check found")

	data := check.ParseJSONOutput(t, []byte(out))
	require.NotEmpty(t, data, "empty check JSON: %s", out)
	assert.Equal(t, 0, data[0].Runner.TotalErrors, "datasecurity check reported errors")

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		payloads, err := fakeintake.Client().GetSDSResults()
		require.NoError(c, err)
		assertSDSResults(c, engine.scenarios, aggregatorSDSResults(payloads))
	}, 2*time.Minute, 10*time.Second)
}

// assertSDSResults matches the received payloads to each scenario's sub tasks
// and compares them.
func assertSDSResults(t require.TestingT, scenarios []scanScenario, payloads []*sds.SdsResultPayload) {
	got := sdsResultsBySubTask(payloads)
	for _, sc := range scenarios {
		for id, want := range sdsResultsBySubTask(sc.expected) {
			assertSDSResultsEqual(t, sc.name, id, want, got[id])
		}
	}
}

func aggregatorSDSResults(payloads []*aggregator.SDSResultPayload) []*sds.SdsResultPayload {
	out := make([]*sds.SdsResultPayload, 0, len(payloads))
	for _, p := range payloads {
		out = append(out, &p.SdsResultPayload)
	}
	return out
}

func sdsResultsBySubTask(payloads []*sds.SdsResultPayload) map[string][]*sds.SdsResultPayload {
	got := make(map[string][]*sds.SdsResultPayload)
	for _, p := range payloads {
		id := sdsSubTaskID(p)
		if id == "" {
			continue
		}
		got[id] = append(got[id], p)
	}
	return got
}

func sdsSubTaskID(p *sds.SdsResultPayload) string {
	results := p.GetScanResults()
	if len(results) == 0 {
		return ""
	}
	return results[0].GetScanMetadata().GetScanTaskMetadata().GetSubTaskId()
}

func assertSDSResultsEqual(t require.TestingT, scenario, id string, want, got []*sds.SdsResultPayload) {
	for _, g := range got {
		assertScanTimes(t, g)
	}
	want = comparableSDSResults(want)
	got = comparableSDSResults(got)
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

func containsSDSResult(haystack []*sds.SdsResultPayload, needle *sds.SdsResultPayload) bool {
	for _, p := range haystack {
		if proto.Equal(p, needle) {
			return true
		}
	}
	return false
}

func comparableSDSResults(in []*sds.SdsResultPayload) []*sds.SdsResultPayload {
	out := make([]*sds.SdsResultPayload, len(in))
	for i, p := range in {
		out[i] = comparableSDSResult(p)
	}
	return out
}

// assertScanTimes checks the run-dependent scan timing is reported and consistent.
func assertScanTimes(t require.TestingT, p *sds.SdsResultPayload) {
	for _, result := range p.GetScanResults() {
		meta := result.GetScanMetadata().GetScanTaskMetadata()
		require.NotNil(t, meta.GetStartedAt(), "missing started_at")
		require.NotNil(t, meta.GetEndedAt(), "missing ended_at")
		elapsed := meta.GetEndedAt().AsTime().Sub(meta.GetStartedAt().AsTime())
		assert.Equal(t, elapsed.Milliseconds(), result.GetDuration(), "duration (ms) should match ended_at - started_at")
	}
}

// comparableSDSResult is the single place that strips fields we do not assert
// (timestamp, scan timing) before proto.Equal.
func comparableSDSResult(p *sds.SdsResultPayload) *sds.SdsResultPayload {
	out := proto.Clone(p).(*sds.SdsResultPayload)
	out.Timestamp = 0
	for _, result := range out.GetScanResults() {
		result.Duration = 0
		if meta := result.GetScanMetadata().GetScanTaskMetadata(); meta != nil {
			meta.StartedAt = nil
			meta.EndedAt = nil
		}
	}
	return out
}
